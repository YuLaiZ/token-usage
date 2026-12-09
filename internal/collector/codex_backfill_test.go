package collector

import (
	"context"
	"database/sql"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// ===== 已见状态库集合的持久化编解码 =====

// 编码结果是与输入顺序无关的排序 JSON 数组；空集合与 nil 都编码为 "[]"，
// 不能退化成空字符串（空字符串是「从未持久化」的标记）。
func TestCodexStateDBSet_EncodeSortsAndEmptyIsJSONArray(t *testing.T) {
	if got := encodeStateDBSet(nil); got != "[]" {
		t.Errorf("encodeStateDBSet(nil) = %q, want \"[]\"", got)
	}
	if got := encodeStateDBSet([]string{}); got != "[]" {
		t.Errorf("encodeStateDBSet(empty) = %q, want \"[]\"", got)
	}
	got := encodeStateDBSet([]string{"/s/state_6.sqlite", "/s/sqlite/state_5.sqlite", "/s/state_5.sqlite"})
	want := `["/s/sqlite/state_5.sqlite","/s/state_5.sqlite","/s/state_6.sqlite"]`
	if got != want {
		t.Errorf("encodeStateDBSet = %s, want %s", got, want)
	}
	if again := encodeStateDBSet([]string{"/s/state_5.sqlite", "/s/state_6.sqlite", "/s/sqlite/state_5.sqlite"}); again != got {
		t.Errorf("encodeStateDBSet depends on input order: %s vs %s", again, got)
	}
}

// 空字符串是无记录（触发首次初始化）；"[]" 是已持久化的空集合（所有发现都算
// 新见）；非法 JSON 视同无记录且不返回中断性结果，只把解码错误交给调用方打日志。
func TestCodexStateDBSet_DecodeDistinguishesUnsetFromEmpty(t *testing.T) {
	set, recorded, err := decodeStateDBSet("")
	if err != nil || recorded || len(set) != 0 {
		t.Errorf("decode(\"\") = (%v, %v, %v), want (empty, false, nil)", set, recorded, err)
	}

	set, recorded, err = decodeStateDBSet("[]")
	if err != nil || !recorded || len(set) != 0 {
		t.Errorf("decode(\"[]\") = (%v, %v, %v), want (empty, true, nil)", set, recorded, err)
	}

	encoded := encodeStateDBSet([]string{"/s/state_5.sqlite", "/s/sqlite/state_5.sqlite"})
	set, recorded, err = decodeStateDBSet(encoded)
	if err != nil || !recorded {
		t.Fatalf("decode(%s) = (%v, %v), want recorded without error", encoded, recorded, err)
	}
	for _, p := range []string{"/s/state_5.sqlite", "/s/sqlite/state_5.sqlite"} {
		if _, ok := set[p]; !ok {
			t.Errorf("decoded set missing %s: %v", p, set)
		}
	}
	if len(set) != 2 {
		t.Errorf("decoded set size = %d, want 2", len(set))
	}

	for _, bad := range []string{"not json", "{\"a\":1}", "null", "[1,2]"} {
		set, recorded, err = decodeStateDBSet(bad)
		if err == nil {
			t.Errorf("decode(%q) error = nil, want decode error", bad)
		}
		if recorded || len(set) != 0 {
			t.Errorf("decode(%q) = (%v, %v), want (empty, false) when unparsable", bad, set, recorded)
		}
	}
}

// ===== 按 id 点查 =====

// 分块边界：不足一块、恰好一块、多出一条各自的块数与块长。
func TestSplitCodexThreadIDChunks(t *testing.T) {
	if got := splitCodexThreadIDChunks(nil, 500); len(got) != 0 {
		t.Errorf("split(nil) = %v, want no chunks", got)
	}
	ids := sequentialIDs(1001)
	got := splitCodexThreadIDChunks(ids, 500)
	if len(got) != 3 || len(got[0]) != 500 || len(got[1]) != 500 || len(got[2]) != 1 {
		t.Fatalf("split(1001) = block sizes %v, want [500 500 1]", chunkSizes(got))
	}
	if got[2][0] != ids[1000] {
		t.Errorf("last chunk starts with %q, want %q (order preserved)", got[2][0], ids[1000])
	}
	got = splitCodexThreadIDChunks(ids[:500], 500)
	if len(got) != 1 || len(got[0]) != 500 {
		t.Fatalf("split(500) = block sizes %v, want [500]", chunkSizes(got))
	}
	// 空 id 被丢弃，不计入任何块。
	got = splitCodexThreadIDChunks([]string{"", "a", "", "b"}, 500)
	if len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("split with empty ids = block sizes %v, want one chunk of 2", chunkSizes(got))
	}
}

// sequentialIDs 生成 n 个非空递增 id。
func sequentialIDs(n int) []string {
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, "thread-"+strconv.Itoa(i))
	}
	return ids
}

func chunkSizes(chunks [][]string) []int {
	sizes := make([]int, len(chunks))
	for i, c := range chunks {
		sizes[i] = len(c)
	}
	return sizes
}

// 超过单块上限的 id 集合分多块查询后合并，不触发 SQLite 占位符上限，
// 结果完整；空 id 不触碰库；任一块查询失败整体返回错误。
func TestReadThreadsByIDs_ChunksLargeIDSet(t *testing.T) {
	stateDir := t.TempDir()
	ids := sequentialIDs(1001)
	threads := make([]codexThread, 0, len(ids))
	for i, id := range ids {
		threads = append(threads, codexThread{ID: id, Cwd: "/x", UpdatedAtMS: int64(i)})
	}
	createStateDBWithThreads(t, stateDir, threads)
	dbPath := filepath.Join(stateDir, "state_5.sqlite")

	got, err := readThreadsByIDs(context.Background(), dbPath, ids)
	if err != nil {
		t.Fatalf("readThreadsByIDs: %v", err)
	}
	if len(got) != len(ids) {
		t.Fatalf("read %d threads, want %d", len(got), len(ids))
	}

	got, err = readThreadsByIDs(context.Background(), dbPath, nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("readThreadsByIDs(nil) = (%v, %v), want (empty, nil)", got, err)
	}

	if _, err := readThreadsByIDs(context.Background(), filepath.Join(stateDir, "missing.sqlite"), ids); err == nil {
		t.Fatal("unreadable DB must return error")
	}
}

// ===== 游标只前进 =====

// 增量轮以输入游标为起点：首条记录早于当前游标时不替换，晚于时才替换。
func TestAdvanceCodexCursor_DoesNotReplaceWithEarlierRecord(t *testing.T) {
	current := model.SyncCursor{Value: 2000, ID: "R"}

	got, has := advanceCodexCursor(current, true, codexThread{ID: "U", UpdatedAtMS: 1000})
	if got != current || !has {
		t.Errorf("earlier record: got {%d,%q} has=%v, want keep {%d,%q}", got.Value, got.ID, has, current.Value, current.ID)
	}

	got, has = advanceCodexCursor(current, true, codexThread{ID: "R", UpdatedAtMS: 2000})
	if got != current || !has {
		t.Errorf("equal record: got {%d,%q} has=%v, want keep {%d,%q}", got.Value, got.ID, has, current.Value, current.ID)
	}

	got, has = advanceCodexCursor(current, true, codexThread{ID: "S", UpdatedAtMS: 2000})
	if got != (model.SyncCursor{Value: 2000, ID: "S"}) || !has {
		t.Errorf("same ms larger id: got {%d,%q} has=%v, want {2000,S}", got.Value, got.ID, has)
	}

	got, has = advanceCodexCursor(current, true, codexThread{ID: "A", UpdatedAtMS: 3000})
	if got != (model.SyncCursor{Value: 3000, ID: "A"}) || !has {
		t.Errorf("later record: got {%d,%q} has=%v, want {3000,A}", got.Value, got.ID, has)
	}
}

// ===== 同步源 =====

// Codex 声明两个同步源：全局 thread 游标与已见状态库集合。
func TestCodexCollector_SyncSourcesIncludeSeenStateDBSet(t *testing.T) {
	want := []string{SyncSourceCodexState, SyncSourceCodexStateDBs}
	got := NewCodexCollector(nil).SyncSources()
	if len(got) != len(want) {
		t.Fatalf("SyncSources() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("SyncSources()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if SyncSourceCodexStateDBs != "codex_state_dbs" {
		t.Errorf("SyncSourceCodexStateDBs = %q, want codex_state_dbs", SyncSourceCodexStateDBs)
	}
}

// ===== 增量补扫、已见集合与待校验标记 =====

// codexRolloutPathFor 返回 sessions_dir 下指定会话的 rollout 路径。
func codexRolloutPathFor(sessionsDir, sessionID string) string {
	return filepath.Join(sessionsDir, "rollout-"+sessionID+".jsonl")
}

// codexWriteThreadRollout 写一条 thread 对应的 rollout（单条消息），返回路径。
func codexWriteThreadRollout(t *testing.T, sessionsDir, sessionID string) string {
	t.Helper()
	path := codexRolloutPathFor(sessionsDir, sessionID)
	writeRollout(t, path, sessionID, "gpt-5.4", "msg-"+sessionID)
	return path
}

// codexSeenCursor 构造已见状态库集合的持久化游标（JSON 数组存在 cursor_id）。
func codexSeenCursor(paths ...string) model.SyncCursor {
	return model.SyncCursor{ID: encodeStateDBSet(paths)}
}

// codexCollectIncremental 以给定全局游标与已见集合执行一次增量采集。seenCursor 为
// nil 表示调用方没有已见集合记录（首次初始化）。
func codexCollectIncremental(t *testing.T, c *CodexCollector, state model.SyncCursor, seenCursor *model.SyncCursor) CollectResult {
	t.Helper()
	cursors := map[string]model.SyncCursor{SyncSourceCodexState: state}
	if seenCursor != nil {
		cursors[SyncSourceCodexStateDBs] = *seenCursor
	}
	result, err := c.Collect(context.Background(), CollectRequest{Incremental: true, Cursors: cursors}, slog.Default())
	if err != nil {
		t.Fatalf("incremental Collect failed: %v", err)
	}
	return result
}

// codexMessageSessionIDSet 统计消息按会话 id 的条数。
func codexMessageSessionIDSet(msgs []model.Message) map[string]int {
	out := make(map[string]int, len(msgs))
	for _, m := range msgs {
		out[m.SessionID]++
	}
	return out
}

// codexSessionIDSet 统计会话行按 id 的条数。
func codexSessionIDSet(sessions []model.Session) map[string]int {
	out := make(map[string]int, len(sessions))
	for _, s := range sessions {
		out[s.ID]++
	}
	return out
}

// codexStatusPaths 返回逐文件状态的路径集合。
func codexStatusPaths(result CollectResult) map[string]int {
	out := make(map[string]int, len(result.FileStatuses))
	for _, fs := range result.FileStatuses {
		out[fs.Path]++
	}
	return out
}

func codexAssertCursor(t *testing.T, result CollectResult, value int64, id string) {
	t.Helper()
	nc, ok := result.NextCursors[SyncSourceCodexState]
	if !ok || nc.Value != value || nc.ID != id {
		t.Errorf("NextCursors[codex_state] = {%d,%q} (present=%v), want {%d,%q}", nc.Value, nc.ID, ok, value, id)
	}
}

// codexAssertSeenSet 断言已见集合游标恰为 want 的编码（cursor_value 恒 0）。
func codexAssertSeenSet(t *testing.T, result CollectResult, want ...string) {
	t.Helper()
	got, ok := result.NextCursors[SyncSourceCodexStateDBs]
	if !ok {
		t.Fatalf("NextCursors lacks %s", SyncSourceCodexStateDBs)
	}
	if wantID := encodeStateDBSet(want); got.ID != wantID {
		t.Errorf("NextCursors[%s].ID = %s, want %s", SyncSourceCodexStateDBs, got.ID, wantID)
	}
	if got.Value != 0 {
		t.Errorf("NextCursors[%s].Value = %d, want 0", SyncSourceCodexStateDBs, got.Value)
	}
}

// replaceFileWithGarbage 用非 SQLite 内容覆盖文件（模拟库在查询阶段不可读），
// 返回原内容供恢复。
func replaceFileWithGarbage(t *testing.T, path string) []byte {
	t.Helper()
	orig, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte("this is not a sqlite database\n"), 0o644); err != nil {
		t.Fatalf("overwrite %s: %v", path, err)
	}
	return orig
}

func restoreFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("restore %s: %v", path, err)
	}
}

// moveFileAway 把文件改名为 path+".moved"（保留内容），返回改名后的路径。
func moveFileAway(t *testing.T, path string) string {
	t.Helper()
	moved := path + ".moved"
	if err := os.Rename(path, moved); err != nil {
		t.Fatalf("move %s away: %v", path, err)
	}
	return moved
}

func moveFileBack(t *testing.T, moved, path string) {
	t.Helper()
	if err := os.Rename(moved, path); err != nil {
		t.Fatalf("move %s back: %v", moved, err)
	}
}

// nullifyThreadUpdatedAtMS 直接把某 thread 的 updated_at_ms 写成 NULL。
func nullifyThreadUpdatedAtMS(t *testing.T, dbPath, id string) {
	t.Helper()
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open state DB: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`UPDATE threads SET updated_at_ms=NULL WHERE id=?`, id); err != nil {
		t.Fatalf("nullify updated_at_ms: %v", err)
	}
}

// pendingVerifySources 读取某 rollout 所属 thread 当前登记的待校验来源库集合（加锁
// 快照）；该 rollout 不在路径索引中时返回空集合。
func pendingVerifySources(c *CodexCollector, rolloutPath string) map[string]struct{} {
	c.pendingVerifyMu.Lock()
	defer c.pendingVerifyMu.Unlock()
	out := make(map[string]struct{})
	threadID := c.pendingVerifyByPath[rolloutPath]
	if entry := c.pendingVerify[threadID]; entry != nil {
		for k := range entry.sources {
			out[k] = struct{}{}
		}
	}
	return out
}

// pendingVerifyThreadRollouts 读取某 thread 当前登记的待校验 rollout 真实路径集合（加锁
// 快照）；该 thread 没有标记时返回空集合。
func pendingVerifyThreadRollouts(c *CodexCollector, threadID string) map[string]struct{} {
	c.pendingVerifyMu.Lock()
	defer c.pendingVerifyMu.Unlock()
	out := make(map[string]struct{})
	if entry := c.pendingVerify[threadID]; entry != nil {
		for k := range entry.rollouts {
			out[k] = struct{}{}
		}
	}
	return out
}

// codexSubagentRolloutContent 是只产出会话关系的中间层子代理 rollout：仅一条
// session_meta 声明父会话，没有任何 token 消息。
const codexSubagentRolloutContent = `{"timestamp":"2026-11-05T08:00:00Z","type":"session_meta","payload":{"id":"child","parent_thread_id":"root","thread_source":"subagent"}}
`

// codexWriteSiblingRollouts 为同一 thread 写两份内容完全相同的 rollout（不同文件、
// 同 assistant 消息 id / ts / tokens，session_meta.cwd 均为 /tmp），返回根目录库
// 登记的那份与子目录库登记的那份。
func codexWriteSiblingRollouts(t *testing.T, sessionsDir, sessionID, msgID string) (rootPath, subPath string) {
	t.Helper()
	rootPath = filepath.Join(sessionsDir, "rollout-"+sessionID+"-root.jsonl")
	subPath = filepath.Join(sessionsDir, "rollout-"+sessionID+"-sub.jsonl")
	writeRollout(t, rootPath, sessionID, "gpt-5.4", msgID)
	writeRollout(t, subPath, sessionID, "gpt-5.4", msgID)
	return rootPath, subPath
}

// 新出现的子目录库被全量补扫一次：独有 thread 补到；与已见库重叠的 thread 只
// 产出一次且标题仍取已见库（根目录）版本，不被陈旧副本覆盖；全局游标不回退；
// 已见集合纳入两库。之后两轮不再重复产出。
func TestCodexCollector_NewStateDBBackfilledWithoutTitleRegression(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	rolloutU := codexWriteThreadRollout(t, sessionsDir, "U")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", Title: "新", UpdatedAtMS: 2000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	// 根目录库是仍在活跃写入的那份（子目录库稍后出现且更旧），相等时间戳的
	// 重叠 thread 元数据由它提供。
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))

	// 首轮：尚无已见集合记录，根目录库登记为已见，游标推进到 {2000,R}。
	first := codexCollectIncremental(t, collector, model.SyncCursor{}, nil)
	if len(first.Messages) != 1 || first.Messages[0].SessionID != "R" {
		t.Fatalf("first round messages = %+v, want exactly one for R", first.Messages)
	}
	codexAssertCursor(t, first, 2000, "R")
	codexAssertSeenSet(t, first, rootDB)

	// 子目录库出现：独有 U@1000，以及与根库重叠的 R@2000（标题「旧」）。
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "U", RolloutPath: rolloutU, Cwd: "/tmp/b", Source: "cli", Title: "独有会话", UpdatedAtMS: 1000},
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", Title: "旧", UpdatedAtMS: 2000},
	})
	setCodexStateDBMtime(t, subDB, time.Now().Add(-2*time.Hour))
	seen := first.NextCursors[SyncSourceCodexStateDBs]
	backfill := codexCollectIncremental(t, collector, model.SyncCursor{Value: 2000, ID: "R"}, &seen)

	msgs := codexMessageSessionIDSet(backfill.Messages)
	if msgs["R"] != 1 {
		t.Errorf("R produced %d messages, want exactly 1 (merged across DBs)", msgs["R"])
	}
	if msgs["U"] != 1 {
		t.Errorf("U produced %d messages, want 1 (backfilled from new DB)", msgs["U"])
	}
	sessions := codexSessionIDSet(backfill.Sessions)
	if sessions["R"] != 1 || sessions["U"] != 1 || len(backfill.Sessions) != 2 {
		t.Errorf("sessions = %+v, want exactly R and U", backfill.Sessions)
	}
	titles := codexTitlesByID(t, backfill.Sessions)
	assertCodexTitle(t, titles, "R", "新", model.TitleSourceNative)
	assertCodexTitle(t, titles, "U", "独有会话", model.TitleSourceNative)
	codexAssertCursor(t, backfill, 2000, "R")
	codexAssertSeenSet(t, backfill, rootDB, subDB)

	// 再跑两轮：子目录库已登记为已见，无新 thread，不重复产出，游标与集合不变。
	seen = backfill.NextCursors[SyncSourceCodexStateDBs]
	for round := 2; round <= 3; round++ {
		again := codexCollectIncremental(t, collector, model.SyncCursor{Value: 2000, ID: "R"}, &seen)
		if len(again.Messages) != 0 || len(again.Sessions) != 0 {
			t.Errorf("round %d produced %+v / %+v, want nothing new", round, again.Messages, again.Sessions)
		}
		codexAssertCursor(t, again, 2000, "R")
		codexAssertSeenSet(t, again, rootDB, subDB)
	}
}

// 本轮只有早于游标的补扫记录时，输出游标等于输入（补扫不使游标回退）。
func TestCodexCollector_BackfillOnlyRecordsDoNotRegressCursor(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	rolloutU := codexWriteThreadRollout(t, sessionsDir, "U")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 2000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "U", RolloutPath: rolloutU, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))

	seen := codexSeenCursor(rootDB)
	result := codexCollectIncremental(t, collector, model.SyncCursor{Value: 2000, ID: "R"}, &seen)
	msgs := codexMessageSessionIDSet(result.Messages)
	if msgs["U"] != 1 || len(result.Messages) != 1 {
		t.Errorf("messages = %+v, want exactly one for U", result.Messages)
	}
	codexAssertCursor(t, result, 2000, "R")
}

// 新见库的全量补扫覆盖 updated_at_ms 为 NULL 的 thread；同一库用零游标增量查询
// 查不到它（两种查询形态的差异被锁定，防止补扫被改回增量查询）。
func TestCodexCollector_BackfillFullQueryIncludesNullUpdatedAt(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	rolloutN := codexWriteThreadRollout(t, sessionsDir, "N")
	rolloutU := codexWriteThreadRollout(t, sessionsDir, "U")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 2000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "N", RolloutPath: rolloutN, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
		{ID: "U", RolloutPath: rolloutU, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
	})
	nullifyThreadUpdatedAtMS(t, subDB, "N")

	// 对照：零游标增量查询直接比较 updated_at_ms 列，NULL 的 thread 不返回。
	inc, err := readThreadsIncremental(context.Background(), subDB, model.SyncCursor{})
	if err != nil {
		t.Fatalf("readThreadsIncremental: %v", err)
	}
	for _, th := range inc {
		if th.ID == "N" {
			t.Fatalf("zero-cursor incremental query must not return NULL updated_at_ms thread: %+v", inc)
		}
	}
	full, err := readThreads(context.Background(), subDB)
	if err != nil {
		t.Fatalf("readThreads: %v", err)
	}
	foundN := false
	for _, th := range full {
		if th.ID == "N" {
			foundN = true
		}
	}
	if !foundN {
		t.Fatalf("full query must return NULL updated_at_ms thread: %+v", full)
	}

	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	seen := codexSeenCursor(rootDB)
	result := codexCollectIncremental(t, collector, model.SyncCursor{Value: 2000, ID: "R"}, &seen)
	msgs := codexMessageSessionIDSet(result.Messages)
	if msgs["N"] != 1 || msgs["U"] != 1 {
		t.Errorf("messages by session = %v, want N=1 and U=1", msgs)
	}
	if msgs["R"] != 0 {
		t.Errorf("R must not be re-produced by backfill round: %v", msgs)
	}
	codexAssertCursor(t, result, 2000, "R")
}

// 成功轮按本轮发现结果收敛已见集合：被移走的库从集合剔除；同名库带旧时间戳放回
// 后再次补扫而非被游标跳过；移走轮若同时出现部分失败则集合保持原值（不写游标）。
func TestCodexCollector_SeenStateDBSetDropsMovedAwayDB(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	rolloutU := codexWriteThreadRollout(t, sessionsDir, "U")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 2000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "U", RolloutPath: rolloutU, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	in := model.SyncCursor{Value: 2000, ID: "R"}
	seen := codexSeenCursor(rootDB, subDB)

	// 移走子目录库：成功发现后集合剔除其路径，游标保持输入。
	moved := moveFileAway(t, subDB)
	afterMove := codexCollectIncremental(t, collector, in, &seen)
	codexAssertSeenSet(t, afterMove, rootDB)
	codexAssertCursor(t, afterMove, 2000, "R")

	// 放回同名库（内容不变、时间戳早于游标）：已不在集合中，再次补扫其独有 thread。
	moveFileBack(t, moved, subDB)
	seenAfterMove := afterMove.NextCursors[SyncSourceCodexStateDBs]
	back := codexCollectIncremental(t, collector, in, &seenAfterMove)
	if msgs := codexMessageSessionIDSet(back.Messages); msgs["U"] != 1 {
		t.Errorf("restored DB must be backfilled again, messages by session = %v", msgs)
	}
	codexAssertSeenSet(t, back, rootDB, subDB)

	// 移走轮同时出现部分失败（根库有一条 rollout 指向目录的 thread）：集合保持
	// 原值。不用已删除的 rollout 构造——确认不存在的 rollout 现在按「无 rollout」
	// 结案，不再产生部分失败。
	moveFileAway(t, subDB)
	dirRollout := filepath.Join(sessionsDir, "rollout-dir.jsonl")
	if err := os.Mkdir(dirRollout, 0o755); err != nil {
		t.Fatalf("mkdir fake rollout dir: %v", err)
	}
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 2000},
		{ID: "thread-bad", RolloutPath: dirRollout, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 3000},
	})
	partial := codexCollectIncremental(t, collector, model.SyncCursor{}, &seen)
	if partial.PartialErr == nil {
		t.Fatal("moved-away round with a broken rollout must be partial")
	}
	if _, ok := partial.NextCursors[SyncSourceCodexStateDBs]; ok {
		t.Errorf("partial round must not write seen set, got %q", partial.NextCursors[SyncSourceCodexStateDBs].ID)
	}
}

// 增量轮成功枚举到零个候选（唯一库被移走，或 state_dir 不存在）时写 "[]"、游标
// 保持输入、无消息；按日期请求零库仍返回空结果且不携带 NextCursors。
func TestCodexCollector_NoStateDBsPersistsEmptySeenSet(t *testing.T) {
	in := model.SyncCursor{Value: 2000, ID: "R"}

	t.Run("only db moved away", func(t *testing.T) {
		stateDir, sessionsDir, rootDB, _ := codexTwoDBFixture(t)
		rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
		createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
			{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 2000},
		})
		collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
		first := codexCollectIncremental(t, collector, model.SyncCursor{}, nil)
		seen := first.NextCursors[SyncSourceCodexStateDBs]

		moveFileAway(t, rootDB)
		result := codexCollectIncremental(t, collector, in, &seen)
		if len(result.Messages) != 0 || len(result.Sessions) != 0 || result.PartialErr != nil {
			t.Errorf("empty discovery must produce nothing: %+v / %+v / %v", result.Messages, result.Sessions, result.PartialErr)
		}
		codexAssertSeenSet(t, result)
		codexAssertCursor(t, result, 2000, "R")
	})

	t.Run("state dir missing", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "missing-state")
		cfg := &config.Config{Clients: map[string]config.Client{
			"codex": {Enabled: true, Paths: map[string]string{
				"state_dir": stateDir, "sessions_dir": filepath.Join(t.TempDir(), "sessions"),
			}},
		}}
		collector := NewCodexCollector(cfg)
		for _, seen := range []*model.SyncCursor{nil, func() *model.SyncCursor { c := codexSeenCursor("/old/state_5.sqlite"); return &c }()} {
			result := codexCollectIncremental(t, collector, in, seen)
			if len(result.Messages) != 0 || result.PartialErr != nil {
				t.Errorf("missing state_dir must produce nothing: %+v / %v", result.Messages, result.PartialErr)
			}
			codexAssertSeenSet(t, result)
			codexAssertCursor(t, result, 2000, "R")
		}
	})

	t.Run("dates mode unchanged", func(t *testing.T) {
		stateDir, sessionsDir, _, _ := codexTwoDBFixture(t)
		collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
		result, err := collector.Collect(context.Background(), CollectRequest{Dates: []string{}}, slog.Default())
		if err != nil {
			t.Fatalf("Collect failed: %v", err)
		}
		if len(result.NextCursors) != 0 || len(result.Messages) != 0 || result.PartialErr != nil {
			t.Errorf("dates mode with no DB must stay an empty result: %+v", result)
		}
	})
}

// 已见集合记录为 "[]" 时所有发现都算新见：根目录库也被全量补扫，早于游标的
// thread 被补到。记录为空字符串（无记录）时根目录库视为已被旧游标覆盖，同样条件
// 的 thread 不出现。非法 JSON 视同无记录且不报错。
func TestCodexCollector_SeenStateDBSetRecordedEmptyBackfillsRootDB(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	rolloutO := codexWriteThreadRollout(t, sessionsDir, "O")
	rolloutS := codexWriteThreadRollout(t, sessionsDir, "S")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 2000},
		{ID: "O", RolloutPath: rolloutO, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 1000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "S", RolloutPath: rolloutS, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	in := model.SyncCursor{Value: 2000, ID: "R"}

	// 无记录：根目录库视为已见，只补扫子目录库。
	unset := codexCollectIncremental(t, collector, in, nil)
	msgs := codexMessageSessionIDSet(unset.Messages)
	if msgs["S"] != 1 || msgs["O"] != 0 || len(unset.Messages) != 1 {
		t.Errorf("unset record: messages by session = %v, want only S", msgs)
	}

	// "[]"：已持久化的空集合，根目录库也是新见——早于游标的 O 经全量补扫出现
	//（等于游标的 R 也会被全量查询返回并幂等重采，不在断言范围）。
	empty := codexSeenCursor()
	emptyResult := codexCollectIncremental(t, collector, in, &empty)
	msgs = codexMessageSessionIDSet(emptyResult.Messages)
	if msgs["S"] != 1 || msgs["O"] != 1 {
		t.Errorf("persisted empty set: messages by session = %v, want O and S present", msgs)
	}
	codexAssertSeenSet(t, emptyResult, rootDB, subDB)

	// 非法 JSON：视同无记录，不报错。
	bad := model.SyncCursor{ID: "not json"}
	badResult := codexCollectIncremental(t, collector, in, &bad)
	msgs = codexMessageSessionIDSet(badResult.Messages)
	if msgs["S"] != 1 || msgs["O"] != 0 || badResult.PartialErr != nil {
		t.Errorf("unparsable record: messages by session = %v, partial=%v, want only S", msgs, badResult.PartialErr)
	}
	codexAssertCursor(t, badResult, 2000, "R")
}

// 首轮（无已见集合记录）两库并存：根目录库视为已被旧游标覆盖、继续增量；只有
// 子目录库全量补扫。根目录库中早于游标的独有 thread 与 updated_at_ms 为 NULL 的
// thread 都不出现，子目录库同样条件的 thread 出现。
func TestCodexCollector_FirstRunTreatsRootDBsAsSeenAndBackfillsSubdir(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	rolloutO := codexWriteThreadRollout(t, sessionsDir, "O")
	rolloutN := codexWriteThreadRollout(t, sessionsDir, "N")
	rolloutS := codexWriteThreadRollout(t, sessionsDir, "S")
	rolloutSN := codexWriteThreadRollout(t, sessionsDir, "SN")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 2000},
		{ID: "O", RolloutPath: rolloutO, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 1000},
		{ID: "N", RolloutPath: rolloutN, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 1000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "S", RolloutPath: rolloutS, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
		{ID: "SN", RolloutPath: rolloutSN, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
	})
	nullifyThreadUpdatedAtMS(t, rootDB, "N")
	nullifyThreadUpdatedAtMS(t, subDB, "SN")
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))

	result := codexCollectIncremental(t, collector, model.SyncCursor{Value: 2000, ID: "R"}, nil)
	msgs := codexMessageSessionIDSet(result.Messages)
	if msgs["S"] != 1 || msgs["SN"] != 1 {
		t.Errorf("subdir DB threads must be backfilled, messages by session = %v", msgs)
	}
	if msgs["O"] != 0 || msgs["N"] != 0 || msgs["R"] != 0 {
		t.Errorf("root DB must stay on incremental query, messages by session = %v", msgs)
	}
	codexAssertSeenSet(t, result, rootDB, subDB)
	codexAssertCursor(t, result, 2000, "R")
}

// 补扫命中的 id 向已见库点查：已见库中早于游标、不在本轮增量结果中的记录经点查
// 进入合并并凭库新鲜度胜出；调换两库新鲜度后胜出方改变。
func TestCodexCollector_PointLookupParticipatesInMerge(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", Title: "新", UpdatedAtMS: 1000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", Title: "旧", UpdatedAtMS: 1000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	in := model.SyncCursor{Value: 2000, ID: "Z"}
	seen := codexSeenCursor(rootDB)
	older := time.Now().Add(-2 * time.Hour)
	newer := time.Now().Add(-time.Hour)

	for _, tc := range []struct {
		name         string
		root, sub    time.Time
		wantRootWins bool
	}{
		{"root db fresher", newer, older, true},
		{"subdir db fresher", older, newer, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCodexStateDBMtime(t, rootDB, tc.root)
			setCodexStateDBMtime(t, subDB, tc.sub)
			result := codexCollectIncremental(t, collector, in, &seen)
			msgs := codexMessageSessionIDSet(result.Messages)
			if msgs["R"] != 1 || len(result.Messages) != 1 {
				t.Fatalf("messages = %+v, want exactly one for R (via point lookup)", result.Messages)
			}
			want := "旧"
			if tc.wantRootWins {
				want = "新"
			}
			assertCodexTitle(t, codexTitlesByID(t, result.Sessions), "R", want, model.TitleSourceNative)
			codexAssertCursor(t, result, 2000, "Z")
		})
	}
}

// 补扫库自身查询失败：按库降级（PartialErr），已见库的普通增量照常产出，本轮不写
// 游标与已见集合。
func TestCodexCollector_BackfillDBQueryFailureIsPartial(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 3000},
	})
	// 子目录库不是 SQLite 文件：发现阶段只看文件形态，查询阶段才失败。
	if err := os.WriteFile(subDB, []byte("this is not a sqlite database\n"), 0o644); err != nil {
		t.Fatalf("write fake state DB: %v", err)
	}
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))

	seen := codexSeenCursor(rootDB)
	result := codexCollectIncremental(t, collector, model.SyncCursor{}, &seen)
	if result.PartialErr == nil {
		t.Fatal("unreadable backfill DB must be reported as partial")
	}
	if len(result.NextCursors) != 0 {
		t.Errorf("partial round must not write cursors, got %+v", result.NextCursors)
	}
	if msgs := codexMessageSessionIDSet(result.Messages); msgs["R"] != 1 {
		t.Errorf("ordinary incremental output must be kept, messages by session = %v", msgs)
	}
}

// 点查阶段已见库不可读：该库降级并入 PartialErr，本轮补扫命中的 thread——包括与
// 已见库重叠、同在普通增量结果中的 R——的消息、会话、会话关系一律不产出（无法
// 区分哪些 id 真正重叠），不在补扫库的普通增量 thread 照常产出；被暂缓的 rollout
// 登记为待校验，来源为触发它的补扫库；点查成功的恢复轮处理完这些会话后登记清除。
func TestCodexCollector_PointLookupFailureDefersBackfillOutput(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutP := codexWriteThreadRollout(t, sessionsDir, "P")
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	rolloutU := codexWriteThreadRollout(t, sessionsDir, "U")
	rolloutX := codexWriteThreadRollout(t, sessionsDir, "X")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "P", RolloutPath: rolloutP, Cwd: "/plain", Source: "cli", UpdatedAtMS: 3000},
		{ID: "R", RolloutPath: rolloutR, Cwd: "/new", Source: "cli", Title: "新", UpdatedAtMS: 3000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/old", Source: "cli", Title: "旧", UpdatedAtMS: 3000},
		{ID: "U", RolloutPath: rolloutU, Cwd: "/old", Source: "cli", Title: "补扫独有", UpdatedAtMS: 1000},
		{ID: "X", RolloutPath: rolloutX, Cwd: "/old", Source: "cli", Title: "补扫独有二", UpdatedAtMS: 1000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))

	var orig []byte
	codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
	t.Cleanup(func() { codexAfterBackfillQueryHook = nil })

	seen := codexSeenCursor(rootDB)
	failed := codexCollectIncremental(t, collector, model.SyncCursor{}, &seen)
	if failed.PartialErr == nil {
		t.Fatal("point lookup failure must be reported as partial")
	}
	if len(failed.NextCursors) != 0 {
		t.Errorf("partial round must not write cursors, got %+v", failed.NextCursors)
	}
	if msgs := codexMessageSessionIDSet(failed.Messages); msgs["P"] != 1 || len(failed.Messages) != 1 {
		t.Errorf("messages by session = %v, want only the ordinary incremental P", msgs)
	}
	if sessions := codexSessionIDSet(failed.Sessions); sessions["P"] != 1 || len(failed.Sessions) != 1 {
		t.Errorf("sessions = %+v, want only the ordinary incremental P", failed.Sessions)
	}
	for _, rel := range failed.SessionRelations {
		if rel.ID == "R" || rel.ID == "U" || rel.ID == "X" {
			t.Errorf("deferred backfill thread %s must not produce session relations", rel.ID)
		}
	}
	for _, marked := range []string{rolloutR, rolloutU, rolloutX} {
		if sources := pendingVerifySources(collector, marked); len(sources) != 1 {
			t.Errorf("pending verify sources for %s = %v, want the backfill DB", marked, sources)
		}
	}
	if sources := pendingVerifySources(collector, rolloutP); len(sources) != 0 {
		t.Errorf("ordinary incremental rollout must not be marked, got %v", sources)
	}
	sources := pendingVerifySources(collector, rolloutU)
	if _, ok := sources[subDB]; !ok || len(sources) != 1 {
		t.Errorf("pending verify sources for U = %v, want only %s", sources, subDB)
	}
	if sources := pendingVerifySources(collector, rolloutX); len(sources) != 1 {
		t.Errorf("pending verify sources for X = %v, want the backfill DB", sources)
	}

	// 恢复轮：根库可读、点查成功，补扫会话被处理，登记清除，集合与游标写入。
	restoreFile(t, rootDB, orig)
	codexAfterBackfillQueryHook = nil
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	setCodexStateDBMtime(t, subDB, time.Now().Add(-2*time.Hour))
	recovered := codexCollectIncremental(t, collector, model.SyncCursor{}, &seen)
	if recovered.PartialErr != nil {
		t.Fatalf("recovered round must succeed: %v", recovered.PartialErr)
	}
	msgs := codexMessageSessionIDSet(recovered.Messages)
	for _, id := range []string{"P", "R", "U", "X"} {
		if msgs[id] != 1 {
			t.Errorf("recovered messages by session = %v, want %s exactly once", msgs, id)
		}
	}
	assertCodexTitle(t, codexTitlesByID(t, recovered.Sessions), "R", "新", model.TitleSourceNative)
	codexAssertSeenSet(t, recovered, rootDB, subDB)
	for _, cleared := range []string{rolloutR, rolloutU, rolloutX} {
		if sources := pendingVerifySources(collector, cleared); len(sources) != 0 {
			t.Errorf("pending verify mark for %s must be cleared after recovery, got %v", cleared, sources)
		}
	}
}

// 同一 thread 在两库登记的是两份不同的 rollout 文件（内容相同）时，点查失败轮的
// 待校验登记必须覆盖该 thread 本轮各路记录里的全部 rollout 路径，而不只是补扫库
// 记录里的那一份：已见库增量结果里的另一份路径若未登记，随后的 JSONL 全扫与
// ChangedFile 会抢先解析它并以 rollout 自带 cwd 首写消息，恢复轮无法纠正。恢复轮
// 点查成功处理完该会话后，两份路径的标记必须一并解除——只解除胜出记录那条，未
// 胜出的路径会一直被 ChangedFile 跳过。
func TestCodexCollector_PointLookupFailureMarksEveryRolloutPathOfThread(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	// 根目录库登记 B、子目录库登记 A；两份是不同文件但内容完全相同（同 assistant
	// 消息 id / ts / tokens），session_meta.cwd 均为 /tmp。
	rolloutB := filepath.Join(sessionsDir, "rollout-R-root.jsonl")
	rolloutA := filepath.Join(sessionsDir, "rollout-R-sub.jsonl")
	rolloutJ := codexWriteThreadRollout(t, sessionsDir, "J")
	writeRollout(t, rolloutB, "R", "gpt-5.4", "msg-R")
	writeRollout(t, rolloutA, "R", "gpt-5.4", "msg-R")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutB, Cwd: "/new", Source: "cli", Title: "新", UpdatedAtMS: 2000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "R", RolloutPath: rolloutA, Cwd: "/old", Source: "cli", Title: "旧", UpdatedAtMS: 2000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	setCodexStateDBMtime(t, subDB, time.Now().Add(-2*time.Hour))

	var orig []byte
	codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
	t.Cleanup(func() { codexAfterBackfillQueryHook = nil })

	// 游标早于 R：根目录库的增量结果已含 R→B，该路径在补扫之前进入合并；补扫
	// 取回 R→A 后向根目录库点查失败。
	seen := codexSeenCursor(rootDB)
	failed := codexCollectIncremental(t, collector, model.SyncCursor{Value: 1000}, &seen)
	if failed.PartialErr == nil {
		t.Fatal("point lookup failure must be reported as partial")
	}
	if msgs := codexMessageSessionIDSet(failed.Messages); len(failed.Messages) != 0 {
		t.Errorf("deferred thread must not be produced, messages by session = %v", msgs)
	}
	if len(failed.Sessions) != 0 || len(failed.FileStatuses) != 0 {
		t.Errorf("deferred thread must not produce sessions or file statuses, got %+v / %+v", failed.Sessions, failed.FileStatuses)
	}
	for _, marked := range []string{rolloutA, rolloutB} {
		sources := pendingVerifySources(collector, marked)
		if _, ok := sources[subDB]; !ok || len(sources) != 1 {
			t.Errorf("pending verify sources for %s = %v, want only the backfill DB %s", marked, sources, subDB)
		}
	}

	// 启动全扫：A、B 都被跳过且不留文件状态；同目录的 J 照常。
	scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if paths := codexStatusPaths(scan); paths[rolloutA] != 0 || paths[rolloutB] != 0 || paths[rolloutJ] != 1 {
		t.Errorf("scan file statuses = %v, want J present and both R rollouts absent", paths)
	}
	if msgs := codexMessageSessionIDSet(scan.Messages); msgs["R"] != 0 || msgs["J"] != 1 {
		t.Errorf("scan messages by session = %v, want J present and R absent", msgs)
	}
	if sessions := codexSessionIDSet(scan.Sessions); sessions["R"] != 0 {
		t.Errorf("scan sessions = %+v, want R absent", scan.Sessions)
	}

	// ChangedFile：两份路径都跳过（无错误、无产出）。
	for _, marked := range []string{rolloutA, rolloutB} {
		skipped, err := collector.Collect(context.Background(), CollectRequest{ChangedFile: marked}, slog.Default())
		if err != nil {
			t.Fatalf("changed-file on marked rollout %s must not fail: %v", marked, err)
		}
		if len(skipped.Messages) != 0 || len(skipped.Sessions) != 0 || len(skipped.FileStatuses) != 0 {
			t.Errorf("marked rollout %s must be skipped entirely, got %+v", marked, skipped)
		}
	}

	// 恢复轮：根目录库可读、点查成功，R 胜出根目录库，消息以 state cwd /new 首写；
	// 该 thread 两份路径的标记一并解除。
	restoreFile(t, rootDB, orig)
	codexAfterBackfillQueryHook = nil
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	recovered := codexCollectIncremental(t, collector, model.SyncCursor{Value: 1000}, &seen)
	if recovered.PartialErr != nil {
		t.Fatalf("recovered round must succeed: %v", recovered.PartialErr)
	}
	if msgs := codexMessageSessionIDSet(recovered.Messages); msgs["R"] != 1 || len(recovered.Messages) != 1 {
		t.Fatalf("recovered messages by session = %v, want exactly one for R", msgs)
	}
	if dir := recovered.Messages[0].Directory; dir != "/new" {
		t.Errorf("recovered R message directory = %q, want the winning state cwd /new", dir)
	}
	for _, cleared := range []string{rolloutA, rolloutB} {
		if sources := pendingVerifySources(collector, cleared); len(sources) != 0 {
			t.Errorf("pending verify mark for %s must be cleared after recovery, got %v", cleared, sources)
		}
	}

	// 标记解除后两份路径都不再被 ChangedFile 跳过。
	for _, unmarked := range []string{rolloutA, rolloutB} {
		kept, err := collector.Collect(context.Background(), CollectRequest{ChangedFile: unmarked}, slog.Default())
		if err != nil {
			t.Fatalf("changed-file on unmarked rollout %s failed: %v", unmarked, err)
		}
		if msgs := codexMessageSessionIDSet(kept.Messages); msgs["R"] != 1 {
			t.Errorf("changed-file on %s must read the rollout again, messages by session = %v", unmarked, msgs)
		}
	}
}

// 待校验标记跨请求生效：点查失败轮之后，rollout 全扫跳过被登记的 rollout（不产出
// 文件状态、消息、会话），同目录其他 rollout 照常；ChangedFile 同样跳过；点查
// 成功的恢复轮处理完该会话后标记清除，全扫不再跳过。
func TestCodexCollector_PendingVerifyMarkSkipsJSONLCollection(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	rolloutU := codexWriteThreadRollout(t, sessionsDir, "U")
	rolloutJ := codexWriteThreadRollout(t, sessionsDir, "J")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 3000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "U", RolloutPath: rolloutU, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))

	var orig []byte
	codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
	t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
	seen := codexSeenCursor(rootDB)
	if failed := codexCollectIncremental(t, collector, model.SyncCursor{}, &seen); failed.PartialErr == nil {
		t.Fatal("point lookup failure must be reported as partial")
	}
	if sources := pendingVerifySources(collector, rolloutU); len(sources) != 1 {
		t.Fatalf("U rollout must be marked pending verify, got %v", sources)
	}

	// 全扫：J 照常入库，U 被跳过且不留文件状态。
	scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if paths := codexStatusPaths(scan); paths[rolloutU] != 0 || paths[rolloutJ] != 1 {
		t.Errorf("scan file statuses = %v, want J present and U absent", paths)
	}
	if msgs := codexMessageSessionIDSet(scan.Messages); msgs["U"] != 0 || msgs["J"] != 1 {
		t.Errorf("scan messages by session = %v, want J present and U absent", msgs)
	}
	if sessions := codexSessionIDSet(scan.Sessions); sessions["U"] != 0 {
		t.Errorf("scan sessions = %+v, want U absent", scan.Sessions)
	}

	// ChangedFile：被登记路径跳过（无错误、无产出），未登记路径照常。
	skipped, err := collector.Collect(context.Background(), CollectRequest{ChangedFile: rolloutU}, slog.Default())
	if err != nil {
		t.Fatalf("changed-file on marked rollout must not fail: %v", err)
	}
	if len(skipped.Messages) != 0 || len(skipped.Sessions) != 0 || len(skipped.FileStatuses) != 0 {
		t.Errorf("marked rollout must be skipped entirely, got %+v", skipped)
	}
	kept, err := collector.Collect(context.Background(), CollectRequest{ChangedFile: rolloutJ}, slog.Default())
	if err != nil {
		t.Fatalf("changed-file on unmarked rollout failed: %v", err)
	}
	if len(kept.Messages) != 1 {
		t.Errorf("unmarked rollout messages = %d, want 1", len(kept.Messages))
	}

	// 恢复轮：根库可读、点查成功，补扫会话被处理，标记清除。
	restoreFile(t, rootDB, orig)
	codexAfterBackfillQueryHook = nil
	recovered := codexCollectIncremental(t, collector, model.SyncCursor{}, &seen)
	if recovered.PartialErr != nil {
		t.Fatalf("recovered round must succeed: %v", recovered.PartialErr)
	}
	if msgs := codexMessageSessionIDSet(recovered.Messages); msgs["U"] != 1 {
		t.Errorf("recovered messages by session = %v, want U", msgs)
	}
	if sources := pendingVerifySources(collector, rolloutU); len(sources) != 0 {
		t.Fatalf("mark must be cleared after recovery, got %v", sources)
	}

	// 标记清除后全扫重新读取该 rollout。
	scanAgain, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
	if err != nil {
		t.Fatalf("scan after recovery failed: %v", err)
	}
	if paths := codexStatusPaths(scanAgain); paths[rolloutU] != 1 {
		t.Errorf("scan after recovery file statuses = %v, want U present", paths)
	}
	if msgs := codexMessageSessionIDSet(scanAgain.Messages); msgs["U"] != 1 {
		t.Errorf("scan after recovery messages by session = %v, want U", msgs)
	}
}

// 待校验标记的登记、消费与清理在并发访问下无数据竞争（thread 级命中与路径索引
// 命中两个读取面都在登记与清理同时进行时被访问）。
func TestCodexCollector_PendingVerifyConcurrentAccess(t *testing.T) {
	collector := NewCodexCollector(codexTwoDBConfig(t.TempDir(), t.TempDir()))
	// 登记时按真实路径解析 rollout，路径索引只收磁盘上存在的文件。
	rolloutPath := filepath.Join(t.TempDir(), "rollout-X.jsonl")
	writeRollout(t, rolloutPath, "X", "gpt-5.4", "msg-X")
	sources := map[string]struct{}{"/db": {}}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			collector.markPendingVerify("X", []string{rolloutPath}, sources)
			collector.reconcilePendingVerify(nil, []StateDBInfo{{Path: "/db"}})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			collector.pendingVerifyHit(rolloutPath)
			collector.pendingVerifyThreadHit("X")
		}
	}()
	wg.Wait()
}

// 待校验标记的退出条件「来源库消失」：登记后移走补扫库，下一次成功发现的增量轮
// 解除标记（rollout 恢复走 JSONL 采集）；同一轮若已见库也不可读（发现失败）则
// 标记保留；同一 rollout 多个来源只移走一个时仍保留，全部移走才解除。
func TestCodexCollector_PendingVerifyClearedWhenSourceDBDisappears(t *testing.T) {
	// register 执行一次点查失败轮，使 subDB 中唯一 thread 的 rollout 被登记。
	register := func(t *testing.T) (*CodexCollector, string, string, []byte) {
		stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
		rolloutY := codexWriteThreadRollout(t, sessionsDir, "Y")
		rolloutX := codexWriteThreadRollout(t, sessionsDir, "X")
		createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
			{ID: "Y", RolloutPath: rolloutY, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 3000},
		})
		createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
			{ID: "X", RolloutPath: rolloutX, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
		})
		collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
		var orig []byte
		codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
		t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
		seen := codexSeenCursor(rootDB)
		if failed := codexCollectIncremental(t, collector, model.SyncCursor{Value: 3000, ID: "Y"}, &seen); failed.PartialErr == nil {
			t.Fatal("point lookup failure must be reported as partial")
		}
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 1 {
			t.Fatalf("X rollout must be marked, got %v", sources)
		}
		return collector, rootDB, subDB, orig
	}

	t.Run("successful discovery clears mark", func(t *testing.T) {
		collector, rootDB, subDB, orig := register(t)
		rolloutX := codexRolloutPathFor(collector.sessionsDir, "X")
		moveFileAway(t, subDB)
		restoreFile(t, rootDB, orig)
		codexAfterBackfillQueryHook = nil

		seen := codexSeenCursor(rootDB)
		result := codexCollectIncremental(t, collector, model.SyncCursor{Value: 3000, ID: "Y"}, &seen)
		if result.PartialErr != nil {
			t.Fatalf("successful discovery must not be partial: %v", result.PartialErr)
		}
		codexAssertSeenSet(t, result, rootDB)
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 0 {
			t.Fatalf("mark must be cleared once its source DB is gone, got %v", sources)
		}
		scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if paths := codexStatusPaths(scan); paths[rolloutX] != 1 {
			t.Errorf("scan file statuses = %v, want X rollout read again", paths)
		}
		if msgs := codexMessageSessionIDSet(scan.Messages); msgs["X"] != 1 {
			t.Errorf("scan messages by session = %v, want X collected via JSONL", msgs)
		}
	})

	t.Run("failed discovery keeps mark", func(t *testing.T) {
		collector, _, subDB, _ := register(t)
		rolloutX := codexRolloutPathFor(collector.sessionsDir, "X")
		moveFileAway(t, subDB)
		codexAfterBackfillQueryHook = nil
		// 根库仍是不可读内容：本轮唯一发现的库查询失败，属于发现失败的轮次。

		seen := codexSeenCursor(collector.stateDir + "/state_5.sqlite")
		cursors := map[string]model.SyncCursor{SyncSourceCodexState: {Value: 3000, ID: "Y"}, SyncSourceCodexStateDBs: seen}
		if _, err := collector.Collect(context.Background(), CollectRequest{Incremental: true, Cursors: cursors}, slog.Default()); err == nil {
			t.Fatal("round whose only DB is unreadable must fail")
		}
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 1 {
			t.Fatalf("mark must survive a failed discovery, got %v", sources)
		}
		scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if paths := codexStatusPaths(scan); paths[rolloutX] != 0 {
			t.Errorf("scan file statuses = %v, want X rollout still skipped", paths)
		}
	})

	t.Run("multiple sources cleared only when all gone", func(t *testing.T) {
		stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
		root6DB := filepath.Join(stateDir, "state_6.sqlite")
		rolloutY := codexWriteThreadRollout(t, sessionsDir, "Y")
		rolloutX := codexWriteThreadRollout(t, sessionsDir, "X")
		// 根目录两个库：state_5（已见）与 state_6（新见）；子目录库也是新见。
		// 两个新见库登记同一 thread X。
		createStateDBWithThreads(t, stateDir, []codexThread{
			{ID: "X", RolloutPath: rolloutX, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
		})
		if err := os.Rename(rootDB, root6DB); err != nil {
			t.Fatalf("rename: %v", err)
		}
		createStateDBWithThreads(t, stateDir, []codexThread{
			{ID: "Y", RolloutPath: rolloutY, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 3000},
		})
		createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
			{ID: "X", RolloutPath: rolloutX, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
		})
		collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
		var orig []byte
		codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
		t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
		in := model.SyncCursor{Value: 3000, ID: "Y"}
		seen := codexSeenCursor(rootDB)
		if failed := codexCollectIncremental(t, collector, in, &seen); failed.PartialErr == nil {
			t.Fatal("point lookup failure must be reported as partial")
		}
		sources := pendingVerifySources(collector, rolloutX)
		if len(sources) != 2 {
			t.Fatalf("X must be marked by both backfill DBs, got %v", sources)
		}

		// 只移走 state_6；子目录库此时已在集合中（不再补扫），成功发现后标记保留。
		restoreFile(t, rootDB, orig)
		codexAfterBackfillQueryHook = nil
		moveFileAway(t, root6DB)
		both := codexSeenCursor(rootDB, subDB)
		kept := codexCollectIncremental(t, collector, in, &both)
		if kept.PartialErr != nil {
			t.Fatalf("round must succeed: %v", kept.PartialErr)
		}
		codexAssertSeenSet(t, kept, rootDB, subDB)
		sources = pendingVerifySources(collector, rolloutX)
		if _, ok := sources[subDB]; !ok || len(sources) != 1 {
			t.Fatalf("mark must keep the remaining source, got %v", sources)
		}
		scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if paths := codexStatusPaths(scan); paths[rolloutX] != 0 {
			t.Errorf("scan file statuses = %v, want X rollout still skipped while one source remains", paths)
		}

		// 再移走子目录库：来源全部消失，标记解除。
		moveFileAway(t, subDB)
		cleared := codexCollectIncremental(t, collector, in, &both)
		codexAssertSeenSet(t, cleared, rootDB)
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 0 {
			t.Fatalf("mark must be cleared once every source is gone, got %v", sources)
		}
		scan, err = collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if paths := codexStatusPaths(scan); paths[rolloutX] != 1 {
			t.Errorf("scan file statuses = %v, want X rollout read again", paths)
		}
	})
}

// 新见库返回超过单块上限的 id 时点查分多块执行：无占位符上限错误，全部 thread
// 进入合并（游标推进到其最大复合键），本轮完整成功并写入已见集合。
func TestCodexCollector_BackfillChunksLargeIDSet(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	ids := sequentialIDs(501)
	threads := make([]codexThread, 0, len(ids))
	for i, id := range ids {
		// 不登记 rollout：补扫与点查只验证查询与合并，不触发文件解析。
		threads = append(threads, codexThread{ID: id, Cwd: "/x", UpdatedAtMS: int64(i)})
	}
	createStateDBWithThreads(t, filepath.Dir(rootDB), threads)
	createStateDBWithThreads(t, filepath.Dir(subDB), threads)
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))

	seen := codexSeenCursor(rootDB)
	result := codexCollectIncremental(t, collector, model.SyncCursor{}, &seen)
	if result.PartialErr != nil {
		t.Fatalf("chunked point lookup must succeed: %v", result.PartialErr)
	}
	if len(result.FileStatuses) != 0 || len(result.Messages) != 0 {
		t.Errorf("threads without rollout must not be parsed: %+v", result.FileStatuses)
	}
	codexAssertCursor(t, result, 500, "thread-500")
	codexAssertSeenSet(t, result, rootDB, subDB)
}

// 待校验标记的来源库所在 sqlite/ 子目录「确认不存在」（整个子目录被移走）与
// 「存在但无法枚举」必须区分：前者是完整发现，已见集合剔除该库、标记解除；
// 后者发现不完整，根目录库照常产出，但游标与已见集合都不写（子目录库仍在
// 磁盘上，不能被剔除）、标记原样保留、JSONL 全扫继续跳过；子目录恢复可读后
// 集合与游标正常推进。
func TestCodexCollector_SubdirUnreadableKeepsSeenSetAndPendingVerify(t *testing.T) {
	// register 先执行一次点查失败轮：子目录库新见补扫、根库点查不可读，使 X
	// 的 rollout 登记来源为子目录库的待校验标记；返回时根库仍是不可读内容。
	register := func(t *testing.T) (*CodexCollector, string, string, string, []byte) {
		stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
		rolloutY := codexWriteThreadRollout(t, sessionsDir, "Y")
		rolloutP := codexWriteThreadRollout(t, sessionsDir, "P")
		rolloutX := codexWriteThreadRollout(t, sessionsDir, "X")
		createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
			{ID: "Y", RolloutPath: rolloutY, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 3000},
			{ID: "P", RolloutPath: rolloutP, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 4000},
		})
		createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
			{ID: "X", RolloutPath: rolloutX, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1000},
		})
		collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
		var orig []byte
		codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
		t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
		seen := codexSeenCursor(rootDB)
		if failed := codexCollectIncremental(t, collector, model.SyncCursor{Value: 3000, ID: "Y"}, &seen); failed.PartialErr == nil {
			t.Fatal("point lookup failure must be reported as partial")
		}
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 1 {
			t.Fatalf("X rollout must be marked, got %v", sources)
		}
		return collector, rootDB, subDB, rolloutX, orig
	}
	in := model.SyncCursor{Value: 3000, ID: "Y"}

	t.Run("unreadable subdir keeps seen set and mark", func(t *testing.T) {
		collector, rootDB, subDB, rolloutX, orig := register(t)
		restoreFile(t, rootDB, orig)
		codexAfterBackfillQueryHook = nil
		seen := codexSeenCursor(rootDB, subDB)

		restore := codexInjectReadDirFailure(t, filepath.Dir(subDB), fs.ErrPermission)
		incomplete := codexCollectIncremental(t, collector, in, &seen)
		restore()
		if incomplete.PartialErr == nil {
			t.Fatal("incomplete discovery must be reported as partial")
		}
		if len(incomplete.NextCursors) != 0 {
			t.Errorf("incomplete round must not write cursors, got %+v", incomplete.NextCursors)
		}
		if msgs := codexMessageSessionIDSet(incomplete.Messages); msgs["P"] != 1 || len(incomplete.Messages) != 1 {
			t.Errorf("messages by session = %v, want the root DB's thread newer than the cursor only", msgs)
		}
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 1 {
			t.Fatalf("mark must survive an incomplete round, got %v", sources)
		}
		scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if paths := codexStatusPaths(scan); paths[rolloutX] != 0 {
			t.Errorf("scan file statuses = %v, want X rollout still skipped", paths)
		}

		// 子目录恢复可读：完整发现，集合更新为两库，游标推进到本轮最晚 thread。
		recovered := codexCollectIncremental(t, collector, in, &seen)
		if recovered.PartialErr != nil {
			t.Fatalf("recovered round must succeed: %v", recovered.PartialErr)
		}
		codexAssertSeenSet(t, recovered, rootDB, subDB)
		codexAssertCursor(t, recovered, 4000, "P")
	})

	t.Run("moved away subdir drops seen set entry and mark", func(t *testing.T) {
		collector, rootDB, subDB, rolloutX, orig := register(t)
		sqliteDir := filepath.Dir(subDB)
		if err := os.Rename(sqliteDir, sqliteDir+".moved"); err != nil {
			t.Fatalf("move sqlite subdir away: %v", err)
		}
		restoreFile(t, rootDB, orig)
		codexAfterBackfillQueryHook = nil

		seen := codexSeenCursor(rootDB, subDB)
		complete := codexCollectIncremental(t, collector, in, &seen)
		if complete.PartialErr != nil {
			t.Fatalf("confirmed absence is a complete round: %v", complete.PartialErr)
		}
		codexAssertSeenSet(t, complete, rootDB)
		codexAssertCursor(t, complete, 4000, "P")
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 0 {
			t.Fatalf("mark must be cleared once its source DB is confirmed gone, got %v", sources)
		}
		scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if paths := codexStatusPaths(scan); paths[rolloutX] != 1 {
			t.Errorf("scan file statuses = %v, want X rollout read again", paths)
		}
	})

	// 根目录层已无库、子目录层又无法枚举：这是「不知道还有没有库」，不是
	// 「确认零候选」——不得写空集合并解除标记。
	t.Run("no root db and unreadable subdir keeps everything", func(t *testing.T) {
		collector, rootDB, subDB, rolloutX, _ := register(t)
		codexAfterBackfillQueryHook = nil
		moveFileAway(t, rootDB)
		seen := codexSeenCursor(rootDB, subDB)

		restore := codexInjectReadDirFailure(t, filepath.Dir(subDB), fs.ErrPermission)
		result := codexCollectIncremental(t, collector, in, &seen)
		restore()
		if result.PartialErr == nil {
			t.Fatal("incomplete discovery without any root DB must be reported as partial")
		}
		if len(result.NextCursors) != 0 {
			t.Errorf("incomplete round must not write cursors, got %+v", result.NextCursors)
		}
		if len(result.Messages) != 0 {
			t.Errorf("messages = %+v, want none without a readable root DB", result.Messages)
		}
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 1 {
			t.Fatalf("mark must survive, got %v", sources)
		}
		scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if paths := codexStatusPaths(scan); paths[rolloutX] != 0 {
			t.Errorf("scan file statuses = %v, want X rollout still skipped", paths)
		}
	})

	t.Run("no root db and moved away subdir writes empty seen set", func(t *testing.T) {
		collector, rootDB, subDB, rolloutX, _ := register(t)
		codexAfterBackfillQueryHook = nil
		moveFileAway(t, rootDB)
		sqliteDir := filepath.Dir(subDB)
		if err := os.Rename(sqliteDir, sqliteDir+".moved"); err != nil {
			t.Fatalf("move sqlite subdir away: %v", err)
		}
		seen := codexSeenCursor(rootDB, subDB)

		result := codexCollectIncremental(t, collector, in, &seen)
		if result.PartialErr != nil {
			t.Fatalf("confirmed empty discovery is a complete round: %v", result.PartialErr)
		}
		codexAssertSeenSet(t, result)
		codexAssertCursor(t, result, in.Value, in.ID)
		if sources := pendingVerifySources(collector, rolloutX); len(sources) != 0 {
			t.Fatalf("mark must be cleared on confirmed empty discovery, got %v", sources)
		}
		scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if paths := codexStatusPaths(scan); paths[rolloutX] != 1 {
			t.Errorf("scan file statuses = %v, want X rollout read again", paths)
		}
	})
}

// sqlite/ 存在但无法枚举时，标题元数据读取按部分结果降级：根目录库的标题
// 照常返回，并携带不完整错误供调用方告警；子目录恢复可读后返回两库结果。
func TestReadCodexStateThreadMeta_SubdirUnreadableReturnsRootTitles(t *testing.T) {
	stateDir, _, rootDB, subDB := codexTwoDBFixture(t)
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", Cwd: "/tmp/a", Source: "cli", Title: "根库标题", UpdatedAtMS: 1000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "U", Cwd: "/tmp/b", Source: "cli", Title: "子库标题", UpdatedAtMS: 1000},
	})

	restore := codexInjectReadDirFailure(t, filepath.Dir(subDB), fs.ErrPermission)
	metas, err := ReadCodexStateThreadMeta(context.Background(), stateDir, slog.Default())
	restore()
	if err == nil {
		t.Fatal("incomplete discovery must be reported")
	}
	if metas["R"].Title != "根库标题" {
		t.Errorf("root DB title = %q, want %q", metas["R"].Title, "根库标题")
	}
	if _, ok := metas["U"]; ok {
		t.Errorf("subdir DB must not be read while unreadable, got %+v", metas["U"])
	}

	metas, err = ReadCodexStateThreadMeta(context.Background(), stateDir, slog.Default())
	if err != nil {
		t.Fatalf("readable subdir must not report error: %v", err)
	}
	if metas["U"].Title != "子库标题" || metas["R"].Title != "根库标题" {
		t.Errorf("titles after recovery = %+v, want both DBs", metas)
	}
}

// 已见库的增量查询成功、但 thread 等于或早于游标而不在增量结果里时，它登记的另一份
// rollout 路径不在失败轮的任何记录中、无法登记：标记必须按 thread 登记而不能只按
// 路径。随后的 rollout 全扫对已登记路径按路径跳过，对未登记的另一份副本在解析后按
// rollout 自身声明的 session id 识别并整文件暂缓（不留文件状态、不产出消息与会话）；
// ChangedFile 同样。恢复轮点查成功取回已见库的记录，thread 胜出已见库并以它的 cwd
// 写入消息；标记解除后两份路径都不再跳过。
func TestCodexCollector_PointLookupFailureWithUnregisteredRolloutDefersJSONLByThread(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutB, rolloutA := codexWriteSiblingRollouts(t, sessionsDir, "R", "msg-R")
	rolloutJ := codexWriteThreadRollout(t, sessionsDir, "J")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutB, Cwd: "/new", Source: "cli", Title: "新", UpdatedAtMS: 2000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "R", RolloutPath: rolloutA, Cwd: "/old", Source: "cli", Title: "旧", UpdatedAtMS: 2000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	setCodexStateDBMtime(t, subDB, time.Now().Add(-2*time.Hour))

	var orig []byte
	codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
	t.Cleanup(func() { codexAfterBackfillQueryHook = nil })

	// 游标已在 R 的复合键上：根目录库的增量查询成功但返回 0 行，它登记的 B 不进入
	// 本轮任何记录；补扫取回 R→A 后向根目录库点查失败。
	seen := codexSeenCursor(rootDB)
	in := model.SyncCursor{Value: 2000, ID: "R"}
	failed := codexCollectIncremental(t, collector, in, &seen)
	if failed.PartialErr == nil {
		t.Fatal("point lookup failure must be reported as partial")
	}
	if len(failed.NextCursors) != 0 {
		t.Errorf("partial round must not write cursors, got %+v", failed.NextCursors)
	}
	if len(failed.Messages) != 0 || len(failed.Sessions) != 0 || len(failed.FileStatuses) != 0 || len(failed.SessionRelations) != 0 {
		t.Errorf("deferred thread must not be produced, got %+v", failed)
	}
	// 标记按 thread 登记：路径索引只含补扫库登记的 A，B 不在任何记录里、无从登记。
	if !collector.pendingVerifyThreadHit("R") {
		t.Fatal("R must be marked pending verify by thread")
	}
	rollouts := pendingVerifyThreadRollouts(collector, "R")
	if _, ok := rollouts[rolloutA]; !ok || len(rollouts) != 1 {
		t.Errorf("pending verify rollouts of R = %v, want only the backfill DB's copy %s", rollouts, rolloutA)
	}
	sources := pendingVerifySources(collector, rolloutA)
	if _, ok := sources[subDB]; !ok || len(sources) != 1 {
		t.Errorf("pending verify sources for A = %v, want only the backfill DB %s", sources, subDB)
	}
	if collector.pendingVerifyHit(rolloutB) {
		t.Errorf("unregistered copy %s must not be in the path index", rolloutB)
	}

	// 启动全扫：A 按路径跳过；B 路径未命中、解析后按所属 thread 丢弃——两份都不留
	// 文件状态、不产出；同目录的 J 照常。
	scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if paths := codexStatusPaths(scan); paths[rolloutA] != 0 || paths[rolloutB] != 0 || paths[rolloutJ] != 1 {
		t.Errorf("scan file statuses = %v, want J present and both R rollouts absent", paths)
	}
	if msgs := codexMessageSessionIDSet(scan.Messages); msgs["R"] != 0 || msgs["J"] != 1 {
		t.Errorf("scan messages by session = %v, want J present and R absent", msgs)
	}
	if sessions := codexSessionIDSet(scan.Sessions); sessions["R"] != 0 {
		t.Errorf("scan sessions = %+v, want R absent", scan.Sessions)
	}
	for _, rel := range scan.SessionRelations {
		if rel.ID == "R" {
			t.Errorf("scan must not produce session relations for R, got %+v", rel)
		}
	}

	// ChangedFile：未登记的 B 同样解析后丢弃（无错误、无产出）。
	dropped, err := collector.Collect(context.Background(), CollectRequest{ChangedFile: rolloutB}, slog.Default())
	if err != nil {
		t.Fatalf("changed-file on unregistered copy must not fail: %v", err)
	}
	if len(dropped.Messages) != 0 || len(dropped.Sessions) != 0 || len(dropped.FileStatuses) != 0 || len(dropped.SessionRelations) != 0 {
		t.Errorf("unregistered copy must be dropped entirely, got %+v", dropped)
	}

	// 恢复轮：根目录库可读、点查成功取回 R→B，R 胜出根目录库，消息以其 cwd /new 首写；
	// 标记解除。
	restoreFile(t, rootDB, orig)
	codexAfterBackfillQueryHook = nil
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	recovered := codexCollectIncremental(t, collector, in, &seen)
	if recovered.PartialErr != nil {
		t.Fatalf("recovered round must succeed: %v", recovered.PartialErr)
	}
	if msgs := codexMessageSessionIDSet(recovered.Messages); msgs["R"] != 1 || len(recovered.Messages) != 1 {
		t.Fatalf("recovered messages by session = %v, want exactly one for R", msgs)
	}
	if dir := recovered.Messages[0].Directory; dir != "/new" {
		t.Errorf("recovered R message directory = %q, want the winning state cwd /new", dir)
	}
	codexAssertCursor(t, recovered, 2000, "R")
	codexAssertSeenSet(t, recovered, rootDB, subDB)
	if collector.pendingVerifyThreadHit("R") {
		t.Fatal("mark must be cleared after recovery")
	}

	// 标记解除后两份路径都不再被 ChangedFile 跳过。
	for _, unmarked := range []string{rolloutA, rolloutB} {
		kept, err := collector.Collect(context.Background(), CollectRequest{ChangedFile: unmarked}, slog.Default())
		if err != nil {
			t.Fatalf("changed-file on unmarked rollout %s failed: %v", unmarked, err)
		}
		if msgs := codexMessageSessionIDSet(kept.Messages); msgs["R"] != 1 {
			t.Errorf("changed-file on %s must read the rollout again, messages by session = %v", unmarked, msgs)
		}
	}
}

// 点查失败轮登记标记后，紧接着的一轮发现不完整（sqlite/ 子目录无法枚举）：本轮没有
// 新见库、没有补扫，根目录库的增量把该 thread 当普通增量带回——它必须继续暂缓（不
// 产出、不推进游标），否则会以根目录库的 cwd 写入消息并固定首写归属，而完整恢复轮
// 裁定胜出的是另一库；同轮与标记无关的根目录库 thread 照常产出。本轮不写游标与
// 集合、标记保留；完整恢复轮补扫并点查成功后，thread 以胜出库的 cwd 首写，标记解除。
func TestCodexCollector_IncompleteDiscoveryKeepsMarkedThreadDeferred(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutB, rolloutA := codexWriteSiblingRollouts(t, sessionsDir, "R", "msg-R")
	rolloutP := codexWriteThreadRollout(t, sessionsDir, "P")
	// 子目录库的库新鲜度更高：完整轮合并时它胜出，消息应以其 cwd /new 写入。
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutB, Cwd: "/old", Source: "cli", Title: "旧", UpdatedAtMS: 2000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "R", RolloutPath: rolloutA, Cwd: "/new", Source: "cli", Title: "新", UpdatedAtMS: 2000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-2*time.Hour))
	setCodexStateDBMtime(t, subDB, time.Now().Add(-time.Hour))

	var orig []byte
	codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
	t.Cleanup(func() { codexAfterBackfillQueryHook = nil })

	seen := codexSeenCursor(rootDB)
	in := model.SyncCursor{Value: 1000}

	// 失败轮：根目录库增量带回 R→B，补扫取回 R→A 后点查失败，R 暂缓并按 thread 登记。
	failed := codexCollectIncremental(t, collector, in, &seen)
	if failed.PartialErr == nil {
		t.Fatal("point lookup failure must be reported as partial")
	}
	if len(failed.Messages) != 0 || len(failed.FileStatuses) != 0 {
		t.Errorf("deferred thread must not be produced, got %+v", failed)
	}
	if !collector.pendingVerifyThreadHit("R") {
		t.Fatal("R must be marked pending verify")
	}

	// 根目录库恢复可读并追加一条它独有的 thread P；子目录层无法枚举，本轮发现不完整
	// ——没有新见库、没有补扫，R 只来自根目录库的增量结果。
	restoreFile(t, rootDB, orig)
	codexAfterBackfillQueryHook = nil
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "P", RolloutPath: rolloutP, Cwd: "/old", Source: "cli", UpdatedAtMS: 1500},
	})
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-2*time.Hour))

	restore := codexInjectReadDirFailure(t, filepath.Dir(subDB), fs.ErrPermission)
	incomplete := codexCollectIncremental(t, collector, in, &seen)
	restore()
	if incomplete.PartialErr == nil {
		t.Fatal("incomplete discovery must be reported as partial")
	}
	if len(incomplete.NextCursors) != 0 {
		t.Errorf("incomplete round must not write cursors, got %+v", incomplete.NextCursors)
	}
	if msgs := codexMessageSessionIDSet(incomplete.Messages); msgs["R"] != 0 || msgs["P"] != 1 || len(incomplete.Messages) != 1 {
		t.Errorf("incomplete round messages by session = %v, want only P", msgs)
	}
	if sessions := codexSessionIDSet(incomplete.Sessions); sessions["R"] != 0 || sessions["P"] != 1 {
		t.Errorf("incomplete round sessions = %+v, want only P", incomplete.Sessions)
	}
	if paths := codexStatusPaths(incomplete); paths[rolloutB] != 0 || paths[rolloutP] != 1 {
		t.Errorf("incomplete round file statuses = %v, want P present and R's rollout absent", paths)
	}
	if !collector.pendingVerifyThreadHit("R") {
		t.Fatal("mark must survive an incomplete round")
	}

	// 完整恢复轮：子目录库新见补扫、点查成功，R 胜出库新鲜度更高的子目录库，消息以
	// /new 首写；游标推进到 R，标记解除。
	recovered := codexCollectIncremental(t, collector, in, &seen)
	if recovered.PartialErr != nil {
		t.Fatalf("recovered round must succeed: %v", recovered.PartialErr)
	}
	msgs := codexMessageSessionIDSet(recovered.Messages)
	if msgs["R"] != 1 || msgs["P"] != 1 {
		t.Errorf("recovered messages by session = %v, want R and P exactly once", msgs)
	}
	for _, m := range recovered.Messages {
		if m.SessionID == "R" && m.Directory != "/new" {
			t.Errorf("recovered R message directory = %q, want the winning state cwd /new", m.Directory)
		}
	}
	codexAssertCursor(t, recovered, 2000, "R")
	codexAssertSeenSet(t, recovered, rootDB, subDB)
	if collector.pendingVerifyThreadHit("R") {
		t.Fatal("mark must be cleared after recovery")
	}
}

// 只产出会话关系（无消息、仅 session_meta 声明父关系）的中间层子代理 rollout：其所属
// thread 带待校验标记、而该文件路径未被登记时，全扫与 ChangedFile 都在解析后按本文件
// 自身的 session id 识别并整文件丢弃——不会把父会话 id 误当作本文件 id 而放行。
func TestCodexCollector_PendingVerifyThreadHitDropsSubagentRolloutByThreadID(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	subB := filepath.Join(sessionsDir, "rollout-child-root.jsonl")
	subA := filepath.Join(sessionsDir, "rollout-child-sub.jsonl")
	for _, p := range []string{subB, subA} {
		if err := os.WriteFile(p, []byte(codexSubagentRolloutContent), 0o644); err != nil {
			t.Fatalf("write subagent rollout %s: %v", p, err)
		}
	}
	rolloutJ := codexWriteThreadRollout(t, sessionsDir, "J")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "child", RolloutPath: subB, Cwd: "/new", Source: "cli", ThreadSource: "subagent", UpdatedAtMS: 2000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "child", RolloutPath: subA, Cwd: "/old", Source: "cli", ThreadSource: "subagent", UpdatedAtMS: 2000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	setCodexStateDBMtime(t, subDB, time.Now().Add(-2*time.Hour))

	// 对照：无标记时 ChangedFile 对根目录库登记的那份产出一条会话关系（ID 是本文件
	// 的 child，父会话在 AgentParentID）。
	before, err := collector.Collect(context.Background(), CollectRequest{ChangedFile: subB}, slog.Default())
	if err != nil {
		t.Fatalf("changed-file before marking failed: %v", err)
	}
	if len(before.SessionRelations) != 1 || before.SessionRelations[0].ID != "child" || before.SessionRelations[0].AgentParentID != "root" {
		t.Fatalf("subagent rollout must yield one relation (child→root) before marking, got %+v", before.SessionRelations)
	}

	codexAfterBackfillQueryHook = func() { replaceFileWithGarbage(t, rootDB) }
	t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
	seen := codexSeenCursor(rootDB)
	if failed := codexCollectIncremental(t, collector, model.SyncCursor{Value: 2000, ID: "child"}, &seen); failed.PartialErr == nil {
		t.Fatal("point lookup failure must be reported as partial")
	}
	if !collector.pendingVerifyThreadHit("child") {
		t.Fatal("child must be marked pending verify")
	}

	// 全扫：A 按路径跳过；B 解析后按本文件 session id 丢弃，会话关系不产出；J 照常。
	scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if paths := codexStatusPaths(scan); paths[subA] != 0 || paths[subB] != 0 || paths[rolloutJ] != 1 {
		t.Errorf("scan file statuses = %v, want J present and both subagent rollouts absent", paths)
	}
	if len(scan.SessionRelations) != 0 {
		t.Errorf("scan must not produce the marked thread's relation, got %+v", scan.SessionRelations)
	}
	dropped, err := collector.Collect(context.Background(), CollectRequest{ChangedFile: subB}, slog.Default())
	if err != nil {
		t.Fatalf("changed-file on unregistered subagent rollout must not fail: %v", err)
	}
	if len(dropped.SessionRelations) != 0 || len(dropped.FileStatuses) != 0 {
		t.Errorf("unregistered subagent rollout must be dropped entirely, got %+v", dropped)
	}
}

// 待校验标记的退出条件「来源库消失」与解析阶段的关系：来源库被移走后的完整发现轮，
// 该 thread 的全部补扫来源已不在发现结果中——不再有补扫记录可校验，它以本轮普通增量
// 的记录（唯一来源）照常处理：产出、推进游标、记为已处理，轮末标记解除；这样它不会
// 因被跳过而错过游标（同轮有更晚 thread 时，之后的增量不再带回它）。对照：来源库只是
// 不可读而非移走（发现不完整）时来源是否消失无法确认，该 thread 仍暂缓、不产出。
func TestCodexCollector_SourceDBDisappearsCompleteRoundProcessesMarkedThread(t *testing.T) {
	// register 先执行一次点查失败轮：根目录库已见（登记 R，cwd /new），子目录库新见
	// 登记同一 R（cwd /old）；根库点查不可读，R 的标记来源为子目录库。返回时根库仍是
	// 不可读内容。
	register := func(t *testing.T) (*CodexCollector, string, string, []byte) {
		stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
		rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
		codexWriteThreadRollout(t, sessionsDir, "P")
		createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
			{ID: "R", RolloutPath: rolloutR, Cwd: "/new", Source: "cli", UpdatedAtMS: 2000},
		})
		createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
			{ID: "R", RolloutPath: rolloutR, Cwd: "/old", Source: "cli", UpdatedAtMS: 2000},
		})
		collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
		var orig []byte
		codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
		t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
		seen := codexSeenCursor(rootDB)
		if failed := codexCollectIncremental(t, collector, model.SyncCursor{Value: 1000}, &seen); failed.PartialErr == nil {
			t.Fatal("point lookup failure must be reported as partial")
		}
		if !collector.pendingVerifyThreadHit("R") {
			t.Fatal("R must be marked pending verify")
		}
		return collector, rootDB, subDB, orig
	}
	// addLaterThread 在根目录库追加一条更晚于游标的独有 thread P，使本轮增量同时带回
	// R 与 P：P 会把游标推到 R 之后。
	addLaterThread := func(t *testing.T, collector *CodexCollector, rootDB string, orig []byte) {
		t.Helper()
		restoreFile(t, rootDB, orig)
		codexAfterBackfillQueryHook = nil
		createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
			{ID: "P", RolloutPath: codexRolloutPathFor(collector.sessionsDir, "P"), Cwd: "/new", Source: "cli", UpdatedAtMS: 3000},
		})
	}
	in := model.SyncCursor{Value: 1000}

	t.Run("moved away source is processed in the complete round", func(t *testing.T) {
		collector, rootDB, subDB, orig := register(t)
		moveFileAway(t, subDB)
		addLaterThread(t, collector, rootDB, orig)
		seen := codexSeenCursor(rootDB)

		result := codexCollectIncremental(t, collector, in, &seen)
		if result.PartialErr != nil {
			t.Fatalf("complete round must succeed: %v", result.PartialErr)
		}
		msgs := codexMessageSessionIDSet(result.Messages)
		if msgs["R"] != 1 || msgs["P"] != 1 || len(result.Messages) != 2 {
			t.Errorf("messages by session = %v, want R and P exactly once", msgs)
		}
		for _, m := range result.Messages {
			if m.SessionID == "R" && m.Directory != "/new" {
				t.Errorf("R message directory = %q, want its only remaining source DB's cwd /new", m.Directory)
			}
		}
		// R 已处理完：游标推过它，下一轮增量不再带回。
		codexAssertCursor(t, result, 3000, "P")
		codexAssertSeenSet(t, result, rootDB)
		if collector.pendingVerifyThreadHit("R") {
			t.Fatal("mark must be cleared once the thread is processed")
		}
		next := codexCollectIncremental(t, collector, model.SyncCursor{Value: 3000, ID: "P"},
			&model.SyncCursor{ID: encodeStateDBSet([]string{rootDB})})
		if msgs := codexMessageSessionIDSet(next.Messages); len(next.Messages) != 0 {
			t.Errorf("next round messages by session = %v, want none (R already handled)", msgs)
		}
	})

	t.Run("recovery point lookup failure keeps the thread deferred", func(t *testing.T) {
		collector, rootDB, subDB, orig := register(t)
		moveFileAway(t, subDB)
		addLaterThread(t, collector, rootDB, orig)
		codexAfterBackfillQueryHook = func() { replaceFileWithGarbage(t, rootDB) }
		seen := codexSeenCursor(rootDB)

		result := codexCollectIncremental(t, collector, model.SyncCursor{Value: 2000, ID: "R"}, &seen)
		if result.PartialErr == nil || len(result.NextCursors) != 0 {
			t.Fatalf("failed recovery lookup: error = %v, cursors = %v", result.PartialErr, result.NextCursors)
		}
		if msgs := codexMessageSessionIDSet(result.Messages); len(msgs) != 1 || msgs["P"] != 1 {
			t.Errorf("messages = %v, want only P", msgs)
		}
		if !collector.pendingVerifyThreadHit("R") {
			t.Fatal("R must stay deferred after recovery lookup fails")
		}
	})

	t.Run("unreadable source keeps the thread deferred", func(t *testing.T) {
		collector, rootDB, subDB, orig := register(t)
		addLaterThread(t, collector, rootDB, orig)
		seen := codexSeenCursor(rootDB)

		restore := codexInjectReadDirFailure(t, filepath.Dir(subDB), fs.ErrPermission)
		result := codexCollectIncremental(t, collector, in, &seen)
		restore()
		if result.PartialErr == nil {
			t.Fatal("incomplete discovery must be reported as partial")
		}
		if len(result.NextCursors) != 0 {
			t.Errorf("incomplete round must not write cursors, got %+v", result.NextCursors)
		}
		if msgs := codexMessageSessionIDSet(result.Messages); msgs["R"] != 0 || msgs["P"] != 1 || len(result.Messages) != 1 {
			t.Errorf("incomplete round messages by session = %v, want only P", msgs)
		}
		if !collector.pendingVerifyThreadHit("R") {
			t.Fatal("mark must survive an incomplete round")
		}
	})
}

// 新见库补扫命中带待校验标记的 thread、而本轮没有已见库（没有点查对象）时，补扫记录
// 就是该 thread 的全部来源、没有需要校验的比较对象：thread 照常处理并解除标记，不会
// 因为没有点查而被一直暂缓。
func TestCodexCollector_BackfillWithoutSeenDBProcessesMarkedThread(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/new", Source: "cli", UpdatedAtMS: 2000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "R", RolloutPath: rolloutR, Cwd: "/old", Source: "cli", UpdatedAtMS: 2000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	setCodexStateDBMtime(t, subDB, time.Now().Add(-2*time.Hour))

	codexAfterBackfillQueryHook = func() { replaceFileWithGarbage(t, rootDB) }
	t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
	seen := codexSeenCursor(rootDB)
	in := model.SyncCursor{Value: 2000, ID: "R"}
	if failed := codexCollectIncremental(t, collector, in, &seen); failed.PartialErr == nil {
		t.Fatal("point lookup failure must be reported as partial")
	}
	if !collector.pendingVerifyThreadHit("R") {
		t.Fatal("R must be marked pending verify")
	}

	// 已见库被移走：本轮只剩新见的子目录库，补扫命中 R 但没有已见库可点查。
	codexAfterBackfillQueryHook = nil
	moveFileAway(t, rootDB)
	result := codexCollectIncremental(t, collector, in, &seen)
	if result.PartialErr != nil {
		t.Fatalf("round without any seen DB must succeed: %v", result.PartialErr)
	}
	if msgs := codexMessageSessionIDSet(result.Messages); msgs["R"] != 1 || len(result.Messages) != 1 {
		t.Fatalf("messages by session = %v, want R exactly once via backfill", msgs)
	}
	if dir := result.Messages[0].Directory; dir != "/old" {
		t.Errorf("R message directory = %q, want the only source DB's cwd /old", dir)
	}
	codexAssertSeenSet(t, result, subDB)
	codexAssertCursor(t, result, 2000, "R")
	if collector.pendingVerifyThreadHit("R") {
		t.Fatal("mark must be cleared once the thread is processed")
	}
	if sources := pendingVerifySources(collector, rolloutR); len(sources) != 0 {
		t.Errorf("path index must be cleared, got %v", sources)
	}
}

func TestCodexCollector_OtherNewDBCannotVerifyMarkedThread(t *testing.T) {
	for _, unavailable := range []string{"enumeration failed", "query failed"} {
		t.Run(unavailable, func(t *testing.T) {
			stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
			rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
			rolloutP := codexWriteThreadRollout(t, sessionsDir, "P")
			createStateDBWithThreads(t, stateDir, nil)
			createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
				{ID: "R", RolloutPath: rolloutR, Cwd: "/new", Source: "cli", UpdatedAtMS: 2000},
			})
			c := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
			var orig []byte
			codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
			t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
			in, seen := model.SyncCursor{Value: 2000, ID: "R"}, codexSeenCursor(rootDB)
			failed := codexCollectIncremental(t, c, in, &seen)
			if failed.PartialErr == nil || !c.pendingVerifyThreadHit("R") {
				t.Fatalf("point lookup failure must mark R, partial error = %v", failed.PartialErr)
			}
			codexAfterBackfillQueryHook = nil
			restoreFile(t, rootDB, orig)
			otherDB := filepath.Join(stateDir, "state_6.sqlite")
			moved := moveFileAway(t, rootDB)
			createStateDBWithThreads(t, stateDir, []codexThread{
				{ID: "R", RolloutPath: rolloutR, Cwd: "/old", Source: "cli", UpdatedAtMS: 2000},
				{ID: "P", RolloutPath: rolloutP, Cwd: "/later", Source: "cli", UpdatedAtMS: 4000},
			})
			moveFileBack(t, rootDB, otherDB)
			moveFileBack(t, moved, rootDB)
			setCodexStateDBMtime(t, otherDB, time.Now().Add(-2*time.Hour))

			var restore func()
			if unavailable == "enumeration failed" {
				restore = codexInjectReadDirFailure(t, filepath.Dir(subDB), fs.ErrPermission)
			} else {
				subOrig := replaceFileWithGarbage(t, subDB)
				restore = func() { restoreFile(t, subDB, subOrig) }
			}
			partial := codexCollectIncremental(t, c, in, &seen)
			restore()
			if partial.PartialErr == nil || len(partial.NextCursors) != 0 {
				t.Fatalf("partial round: error = %v, cursors = %v", partial.PartialErr, partial.NextCursors)
			}
			if msgs := codexMessageSessionIDSet(partial.Messages); len(msgs) != 1 || msgs["P"] != 1 {
				t.Errorf("partial round messages = %v, want only P", msgs)
			}
			if !c.pendingVerifyThreadHit("R") {
				t.Fatal("mark must survive until its source is verified")
			}
			recovered := codexCollectIncremental(t, c, in, &seen)
			if recovered.PartialErr != nil {
				t.Fatalf("recovery failed: %v", recovered.PartialErr)
			}
			if msgs := codexMessageSessionIDSet(recovered.Messages); len(msgs) != 2 || msgs["R"] != 1 || msgs["P"] != 1 {
				t.Fatalf("recovered messages = %v, want R and P", msgs)
			}
			for _, m := range recovered.Messages {
				if m.SessionID == "R" && (m.Directory != "/new" || m.Project != "new") {
					t.Errorf("R attribution = %q / %q, want /new / new", m.Directory, m.Project)
				}
			}
			codexAssertCursor(t, recovered, 4000, "P")
			codexAssertSeenSet(t, recovered, rootDB, otherDB, subDB)
			if c.pendingVerifyThreadHit("R") {
				t.Fatal("mark must clear after recovery")
			}
		})
	}
}

func TestCodexCollector_DanglingSubdirDBDoesNotBlockRoot(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	createStateDBWithThreads(t, stateDir, []codexThread{
		{ID: "R", RolloutPath: codexWriteThreadRollout(t, sessionsDir, "R"), Source: "cli", UpdatedAtMS: 2000},
	})
	if err := os.Symlink(filepath.Join(stateDir, "missing.sqlite"), subDB); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	c := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	r := codexCollectIncremental(t, c, model.SyncCursor{}, nil)
	if r.PartialErr != nil || len(r.Messages) != 1 {
		t.Fatalf("healthy root should be collected: partial error = %v, messages = %v", r.PartialErr, r.Messages)
	}
	codexAssertCursor(t, r, 2000, "R")
	codexAssertSeenSet(t, r, rootDB)
}

func TestCodexCollector_UnknownCandidateStateKeepsSeenSet(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	createStateDBWithThreads(t, stateDir, []codexThread{
		{ID: "R", RolloutPath: codexWriteThreadRollout(t, sessionsDir, "R"), Source: "cli", UpdatedAtMS: 2000},
	})
	// 循环链接使 Stat 返回非 ENOENT，且无需依赖测试进程的权限。
	if err := os.Symlink(filepath.Base(subDB), subDB); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	c := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	seen := codexSeenCursor(rootDB, subDB)
	r := codexCollectIncremental(t, c, model.SyncCursor{}, &seen)
	if r.PartialErr == nil || len(r.NextCursors) != 0 {
		t.Fatalf("unknown candidate state: partial error = %v, cursors = %v", r.PartialErr, r.NextCursors)
	}
	if msgs := codexMessageSessionIDSet(r.Messages); len(msgs) != 1 || msgs["R"] != 1 {
		t.Fatalf("messages = %v, want healthy root's R", msgs)
	}
}

// codexCollectIncrementalWithLogger 与 codexCollectIncremental 相同，但把采集日志
// 交给调用方提供的 handler，供断言本轮产生（或未产生）哪些日志。
func codexCollectIncrementalWithLogger(t *testing.T, c *CodexCollector, state model.SyncCursor,
	seenCursor *model.SyncCursor, logger *slog.Logger) CollectResult {
	t.Helper()
	cursors := map[string]model.SyncCursor{SyncSourceCodexState: state}
	if seenCursor != nil {
		cursors[SyncSourceCodexStateDBs] = *seenCursor
	}
	result, err := c.Collect(context.Background(), CollectRequest{Incremental: true, Cursors: cursors}, logger)
	if err != nil {
		t.Fatalf("incremental Collect failed: %v", err)
	}
	return result
}

// codexLogAttrValue 返回日志记录中指定 key 的属性值（字符串化）。
func codexLogAttrValue(record slog.Record, key string) (string, bool) {
	var got string
	found := false
	record.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			got, found = a.Value.String(), true
			return false
		}
		return true
	})
	return got, found
}

// 新见库中 rollout 已被删除的历史 thread 不得卡死已见集合与全局游标：stat 确认
// 不存在（errors.Is(err, os.ErrNotExist)）时按「无 rollout」结案——记录 Info、
// 记为已处理并推进游标，本轮照常采集其余 thread、写入已见集合与游标。该 thread
// 被游标越过后再不被增量命中：下一轮不再全量重扫该库、无重复产出、不再产生任何
// 日志。修复前每一轮都因同一坏记录计入部分失败，已见集合与游标永不写入，机制被
// 单条记录永久卡死。
func TestCodexCollector_MissingRolloutClosesThreadAndAdvancesCursor(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	rolloutS := codexWriteThreadRollout(t, sessionsDir, "S")
	rolloutA := codexWriteThreadRollout(t, sessionsDir, "A")
	// B 的 rollout 不写盘：state 中的陈旧记录指向已被用户或 Codex 清理的文件。
	rolloutB := codexRolloutPathFor(sessionsDir, "B")
	createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
		{ID: "S", RolloutPath: rolloutS, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 1000},
	})
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "A", RolloutPath: rolloutA, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 1500},
		{ID: "B", RolloutPath: rolloutB, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 2000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	setCodexStateDBMtime(t, subDB, time.Now().Add(-2*time.Hour))

	// 第 1 轮：无已见集合记录，根目录库视为已见、子目录库新见补扫。A 采集、B 结案，
	// 游标推进到全轮最大复合键 {2000,B}（不早于 A 的 1500 与 B 的 2000），已见集合
	// 纳入两库。结案日志是 Info 而非部分失败 Warn。
	handler1 := &testLogHandler{}
	first := codexCollectIncrementalWithLogger(t, collector, model.SyncCursor{Value: 1000, ID: "S"}, nil, slog.New(handler1))
	if first.PartialErr != nil {
		t.Fatalf("first round must succeed despite B's missing rollout: %v", first.PartialErr)
	}
	if msgs := codexMessageSessionIDSet(first.Messages); msgs["A"] != 1 || msgs["B"] != 0 || len(first.Messages) != 1 {
		t.Errorf("first round messages by session = %v, want exactly A", msgs)
	}
	codexAssertCursor(t, first, 2000, "B")
	codexAssertSeenSet(t, first, rootDB, subDB)
	if handler1.HasMessage("Codex rollout_path access failed") {
		t.Errorf("missing rollout must not be reported as an access failure, got %v", handler1.Messages())
	}
	const closeLog = "Codex rollout_path no longer exists, skipped"
	closed := false
	for _, rec := range handler1.Records() {
		if rec.Level != slog.LevelInfo || rec.Message != closeLog {
			continue
		}
		closed = true
		if path, ok := codexLogAttrValue(rec, "rollout_path"); !ok || path != rolloutB {
			t.Errorf("close log rollout_path = %q (present=%v), want %q", path, ok, rolloutB)
		}
		if id, ok := codexLogAttrValue(rec, "thread_id"); !ok || id != "B" {
			t.Errorf("close log thread_id = %q (present=%v), want B", id, ok)
		}
	}
	if !closed {
		t.Errorf("missing rollout must close its thread with an Info log, got %v", handler1.Messages())
	}

	// 第 2 轮：两库均已见，B 已被游标越过——不再全量重扫新见库，无重复消息，
	// B 不再产生任何日志。
	seen := first.NextCursors[SyncSourceCodexStateDBs]
	handler2 := &testLogHandler{}
	second := codexCollectIncrementalWithLogger(t, collector, first.NextCursors[SyncSourceCodexState], &seen, slog.New(handler2))
	if second.PartialErr != nil {
		t.Fatalf("second round must succeed: %v", second.PartialErr)
	}
	if len(second.Messages) != 0 || len(second.Sessions) != 0 {
		t.Errorf("second round produced %+v / %+v, want nothing new", second.Messages, second.Sessions)
	}
	codexAssertCursor(t, second, 2000, "B")
	codexAssertSeenSet(t, second, rootDB, subDB)
	if handler2.HasMessage("Codex newly discovered state DB backfilled") {
		t.Errorf("second round must not re-backfill the now-seen DB, got %v", handler2.Messages())
	}
	if handler2.HasMessage("Codex rollout_path") {
		t.Errorf("second round must not log anything for B, got %v", handler2.Messages())
	}
}

// 对照（保留阻断）：rollout 路径存在但不是普通文件，或 stat 返回非 ErrNotExist
// 错误（父目录无遍历权限）时，仍计入部分失败、不写游标与已见集合；同轮健康
// thread 照常产出。权限用例在 root 或 Windows（chmod 不产生 stat 错误）下跳过。
func TestCodexCollector_BadRolloutStillBlocksCursors(t *testing.T) {
	// register 建立两库布局：已见根库含健康 R@1000，新见子目录库含坏路径 thread。
	register := func(t *testing.T, badPath string) (*CodexCollector, string) {
		t.Helper()
		stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
		rolloutR := codexWriteThreadRollout(t, sessionsDir, "R")
		createStateDBWithThreads(t, filepath.Dir(rootDB), []codexThread{
			{ID: "R", RolloutPath: rolloutR, Cwd: "/tmp/a", Source: "cli", UpdatedAtMS: 1000},
		})
		createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
			{ID: "X", RolloutPath: badPath, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 2000},
		})
		return NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir)), rootDB
	}
	assertBlocked := func(t *testing.T, result CollectResult) {
		t.Helper()
		if result.PartialErr == nil {
			t.Fatal("broken rollout must keep the round partial")
		}
		if len(result.NextCursors) != 0 {
			t.Errorf("partial round must not write cursors, got %+v", result.NextCursors)
		}
		if msgs := codexMessageSessionIDSet(result.Messages); msgs["R"] != 1 || len(result.Messages) != 1 {
			t.Errorf("messages by session = %v, want only healthy R", msgs)
		}
	}

	t.Run("not a regular file", func(t *testing.T) {
		_, sessionsDir, _, _ := codexTwoDBFixture(t)
		dirRollout := filepath.Join(sessionsDir, "rollout-X.jsonl")
		if err := os.Mkdir(dirRollout, 0o755); err != nil {
			t.Fatalf("mkdir fake rollout dir: %v", err)
		}
		collector, rootDB := register(t, dirRollout)
		seen := codexSeenCursor(rootDB)
		assertBlocked(t, codexCollectIncremental(t, collector, model.SyncCursor{}, &seen))
	})

	t.Run("stat error other than not-exist", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod cannot produce a stat permission error in this environment")
		}
		_, sessionsDir, _, _ := codexTwoDBFixture(t)
		lockedDir := filepath.Join(sessionsDir, "locked")
		if err := os.Mkdir(lockedDir, 0o755); err != nil {
			t.Fatalf("mkdir locked dir: %v", err)
		}
		rolloutX := filepath.Join(lockedDir, "rollout-X.jsonl")
		collector, rootDB := register(t, rolloutX)
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatalf("chmod locked dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })
		seen := codexSeenCursor(rootDB)
		assertBlocked(t, codexCollectIncremental(t, collector, model.SyncCursor{}, &seen))
	})
}

// 点查失败轮把 thread B 登记为待校验后，B 的 rollout 又被删除：结案分支必须把
// B 记入 processed，轮末收敛才会解除它的待校验标记；若结案不登记，标记会残留
// 到进程重启，之后恢复的 rollout 在 state 与 JSONL 两条采集路径都被持续拦截。
// 本用例锁定「rollout 确认不存在 → 结案登记 processed → 轮末收敛解除待校验
// 标记」这一链路，并用 JSONL 全扫验证标记解除后的实际采集效果。
func TestCodexCollector_MissingRolloutClosesThreadAndClearsPendingVerify(t *testing.T) {
	stateDir, sessionsDir, rootDB, subDB := codexTwoDBFixture(t)
	// B 的 rollout 初始存在：点查失败轮才能把该路径登记进待校验索引。根库保持
	// 空表：点查只针对补扫出的 B，失败与否都只由已见库的可读性决定。
	createStateDBWithThreads(t, filepath.Dir(rootDB), nil)
	rolloutB := codexWriteThreadRollout(t, sessionsDir, "B")
	rolloutOrig, err := os.ReadFile(rolloutB)
	if err != nil {
		t.Fatalf("read rollout B: %v", err)
	}
	createStateDBWithThreads(t, filepath.Dir(subDB), []codexThread{
		{ID: "B", RolloutPath: rolloutB, Cwd: "/tmp/b", Source: "cli", UpdatedAtMS: 2000},
	})
	collector := NewCodexCollector(codexTwoDBConfig(stateDir, sessionsDir))

	// 第 1 轮：已见集合只含根库，子目录库新见补扫出 B；点查阶段已见库不可读，
	// B 被登记为待校验，产出暂缓，游标与已见集合不写。
	var orig []byte
	codexAfterBackfillQueryHook = func() { orig = replaceFileWithGarbage(t, rootDB) }
	t.Cleanup(func() { codexAfterBackfillQueryHook = nil })
	seen := codexSeenCursor(rootDB)
	failed := codexCollectIncremental(t, collector, model.SyncCursor{}, &seen)
	if failed.PartialErr == nil {
		t.Fatal("point lookup failure must be reported as partial")
	}
	if len(failed.NextCursors) != 0 {
		t.Errorf("partial round must not write cursors, got %+v", failed.NextCursors)
	}
	if !collector.pendingVerifyThreadHit("B") {
		t.Fatal("thread B must be marked pending verify after the failed round")
	}
	if !collector.pendingVerifyHit(rolloutB) {
		t.Errorf("rollout %s must be indexed for pending verify", rolloutB)
	}

	// 第 2 轮：已见库恢复可读、点查成功，而 B 的 rollout 已被删除——按「无
	// rollout」结案并登记 processed，轮末收敛解除 B 的待校验标记；游标推进到 B，
	// 已见集合纳入两库。
	restoreFile(t, rootDB, orig)
	codexAfterBackfillQueryHook = nil
	setCodexStateDBMtime(t, rootDB, time.Now().Add(-time.Hour))
	setCodexStateDBMtime(t, subDB, time.Now().Add(-2*time.Hour))
	if err := os.Remove(rolloutB); err != nil {
		t.Fatalf("remove rollout B: %v", err)
	}
	handler := &testLogHandler{}
	closed := codexCollectIncrementalWithLogger(t, collector, model.SyncCursor{}, &seen, slog.New(handler))
	if closed.PartialErr != nil {
		t.Fatalf("closing round must succeed despite missing rollout B: %v", closed.PartialErr)
	}
	const closeLog = "Codex rollout_path no longer exists, skipped"
	closeCount := 0
	for _, rec := range handler.Records() {
		if rec.Level != slog.LevelInfo || rec.Message != closeLog {
			continue
		}
		closeCount++
		if id, ok := codexLogAttrValue(rec, "thread_id"); !ok || id != "B" {
			t.Errorf("close log thread_id = %q (present=%v), want B", id, ok)
		}
	}
	if closeCount != 1 {
		t.Errorf("closing round must log exactly one close Info, got %d (%v)", closeCount, handler.Messages())
	}
	if collector.pendingVerifyThreadHit("B") {
		t.Error("thread B must no longer be marked pending verify after the closing round")
	}
	if collector.pendingVerifyHit(rolloutB) {
		t.Errorf("rollout %s must be dropped from the pending verify index", rolloutB)
	}
	collector.pendingVerifyMu.Lock()
	_, stillMarked := collector.pendingVerify["B"]
	collector.pendingVerifyMu.Unlock()
	if stillMarked {
		t.Error("pendingVerify must not contain B after the closing round")
	}
	if len(closed.Messages) != 0 {
		t.Errorf("closing round must not produce messages, got %v", codexMessageSessionIDSet(closed.Messages))
	}
	codexAssertCursor(t, closed, 2000, "B")
	codexAssertSeenSet(t, closed, rootDB, subDB)

	// 第 3 轮：B 的 rollout 按原内容恢复。标记已解除，JSONL 全扫必须正常采集 B。
	if err := os.WriteFile(rolloutB, rolloutOrig, 0o644); err != nil {
		t.Fatalf("restore rollout B: %v", err)
	}
	scan, err := collector.Collect(context.Background(), CollectRequest{ScanExistingJSONL: true}, slog.Default())
	if err != nil {
		t.Fatalf("JSONL scan failed: %v", err)
	}
	if scan.PartialErr != nil {
		t.Fatalf("JSONL scan must not fail: %v", scan.PartialErr)
	}
	if msgs := codexMessageSessionIDSet(scan.Messages); msgs["B"] != 1 {
		t.Errorf("scan messages by session = %v, want B collected exactly once after the mark is cleared", msgs)
	}
}
