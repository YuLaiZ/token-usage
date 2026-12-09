package engine

// Codex 状态库两层布局（state_dir 根目录与 sqlite/ 固定子目录并存）的 engine 级
// 验收测试：全部以 :memory: 用量库走真实 RunCollect，覆盖
//   - 全局 thread 游标与已见状态库集合经 sync_state 实际持久化、新见库的一次性
//     全量补扫、补扫记录不使游标回退、重叠 thread 的存量标题不被陈旧副本覆盖；
//   - daemon 启动 catch-up 的真实两步顺序（先 state 增量、后 rollout 全扫）：首次
//     启动与重启（重启时 rollout 被跳过门命中，直接断言跳过计数）；
//   - 补扫点查失败轮次暂缓补扫会话产出、跨请求跳过被登记的 rollout、恢复轮以
//     更可信库的 cwd 首写消息，以及来源库消失后的标记解除；
//   - 唯一子目录库消失时已见集合收敛为 "[]"（与无记录可区分），同名库放回后
//     再次补扫而非被游标跳过。
//
// collector 包的测试夹具（createStateDBWithThreads / writeRollout 等）未导出，
// 本文件按同一 threads 表结构与 rollout 形态独立重建。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// ===== 夹具 =====

// codexBackfillThread 是测试侧的一条 state DB threads 记录。updatedAtMS 为 nil 时
// 该列写入 NULL：真实 Codex 库该列可空，而增量查询直接比较该列，NULL 的 thread
// 只有新见库的全量补扫才能读到。
type codexBackfillThread struct {
	id          string
	rolloutPath string
	cwd         string
	title       string
	createdAtMS int64
	updatedAtMS *int64
}

func codexBackfillMS(v int64) *int64 { return &v }

// codexBackfillEnv 是 Codex 状态根目录的两层布局（根目录库与 sqlite/ 固定子目录
// 库）加 sessions_dir；库文件内容由各用例按需写入，根目录无库时发现结果只含
// 子目录库。
type codexBackfillEnv struct {
	stateDir    string
	sessionsDir string
	rootDB      string
	subDB       string
}

func newCodexBackfillEnv(t *testing.T) codexBackfillEnv {
	t.Helper()
	tmp := t.TempDir()
	env := codexBackfillEnv{
		stateDir:    filepath.Join(tmp, "state"),
		sessionsDir: filepath.Join(tmp, "sessions"),
		rootDB:      filepath.Join(tmp, "state", "state_5.sqlite"),
		subDB:       filepath.Join(tmp, "state", "sqlite", "state_5.sqlite"),
	}
	for _, dir := range []string{env.stateDir, filepath.Dir(env.subDB), env.sessionsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	return env
}

func (e codexBackfillEnv) rolloutPath(sessionID string) string {
	return filepath.Join(e.sessionsDir, "rollout-"+sessionID+".jsonl")
}

// config 构造指向本布局的 Codex 客户端配置。
func (e codexBackfillEnv) config() *config.Config {
	return &config.Config{Clients: map[string]config.Client{
		"codex": {Enabled: true, Paths: map[string]string{
			"state_dir": e.stateDir, "sessions_dir": e.sessionsDir,
		}},
	}}
}

// deps 装配只含 Codex collector 的采集依赖；每次调用都新建 collector 实例——
// 待校验标记是实例内状态，守护进程重启会重建实例。
func (e codexBackfillEnv) deps() *Deps {
	cfg := e.config()
	return NewDepsWithCollectors(cfg, []collector.Collector{collector.NewCodexCollector(cfg)}, nil)
}

// createCodexBackfillStateDB 在 dbPath 建库并写入 threads（表结构与真实 Codex
// 状态库的 threads 列一致，可空列保持可空）。库已存在时追加或替换同 id 记录。
func createCodexBackfillStateDB(t *testing.T, dbPath string, threads []codexBackfillThread) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(dbPath), err)
	}
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open state DB %s: %v", dbPath, err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`CREATE TABLE IF NOT EXISTS threads (
		id TEXT PRIMARY KEY,
		rollout_path TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL DEFAULT 0,
		source TEXT NOT NULL DEFAULT '',
		model_provider TEXT NOT NULL DEFAULT '',
		cwd TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL DEFAULT '',
		tokens_used INTEGER NOT NULL DEFAULT 0,
		archived INTEGER NOT NULL DEFAULT 0,
		first_user_message TEXT NOT NULL DEFAULT '',
		model TEXT,
		thread_source TEXT,
		agent_role TEXT,
		created_at_ms INTEGER,
		updated_at_ms INTEGER
	)`); err != nil {
		t.Fatalf("create threads table: %v", err)
	}
	for _, th := range threads {
		var updatedAtMS any
		if th.updatedAtMS != nil {
			updatedAtMS = *th.updatedAtMS
		}
		if _, err := conn.Exec(`INSERT OR REPLACE INTO threads
			(id, rollout_path, source, cwd, title, created_at_ms, updated_at_ms)
			VALUES (?,?,?,?,?,?,?)`,
			th.id, th.rolloutPath, "cli", th.cwd, th.title, th.createdAtMS, updatedAtMS); err != nil {
			t.Fatalf("insert thread %s: %v", th.id, err)
		}
	}
}

// setCodexBackfillDBMtime 设置库新鲜度：主文件必设，同名 -wal 存在时一并设置
// （新鲜度取两者较大值）。
func setCodexBackfillDBMtime(t *testing.T, dbPath string, mtime time.Time) {
	t.Helper()
	if err := os.Chtimes(dbPath, mtime, mtime); err != nil {
		t.Fatalf("chtimes %s: %v", dbPath, err)
	}
	if wal := dbPath + "-wal"; codexBackfillFileExists(wal) {
		if err := os.Chtimes(wal, mtime, mtime); err != nil {
			t.Fatalf("chtimes %s: %v", wal, err)
		}
	}
}

func codexBackfillFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// codexBackfillRolloutMsg 是 rollout 中的一条 assistant 消息（各自跟随一个非零
// token_count 事件，事件时间比消息晚 1 秒）。
type codexBackfillRolloutMsg struct {
	id          string
	totalTokens int64
	at          time.Time
}

// writeCodexBackfillRollout 写最小 rollout JSONL：session_meta（cwd 取参数）+
// turn_context + 每条消息一组 response_item(assistant) 与 token_count。返回每条
// 消息落库时的毫秒时间戳（取 token_count 事件时间），供预置消息对齐。
func writeCodexBackfillRollout(t *testing.T, path, sessionID, cwd, modelName string,
	startedAt time.Time, msgs []codexBackfillRolloutMsg) map[string]int64 {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, `{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"source":"cli","originator":"codex-tui","cwd":%q}}`+"\n",
		startedAt.Format(time.RFC3339Nano), sessionID, cwd)
	fmt.Fprintf(&b, `{"timestamp":%q,"type":"turn_context","payload":{"model":%q}}`+"\n",
		startedAt.Add(30*time.Second).Format(time.RFC3339Nano), modelName)
	msgTS := make(map[string]int64, len(msgs))
	for _, m := range msgs {
		tokenAt := m.at.Add(time.Second)
		fmt.Fprintf(&b, `{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"assistant","id":%q}}`+"\n",
			m.at.Format(time.RFC3339Nano), m.id)
		fmt.Fprintf(&b, `{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":30,"output_tokens":20,"reasoning_output_tokens":5,"total_tokens":%d}}}}`+"\n",
			tokenAt.Format(time.RFC3339Nano), m.totalTokens)
		msgTS[m.id] = tokenAt.UnixMilli()
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write rollout %s: %v", path, err)
	}
	return msgTS
}

// codexBackfillMsgID 是 rollout 中某条 assistant 消息落库的 messages.id 形态
// （每条消息只带一个 token_count 时序号为 0）。
func codexBackfillMsgID(msgID string) string { return msgID + "#0" }

func openCodexBackfillUsageDB(t *testing.T) *db.DB {
	t.Helper()
	usageDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = usageDB.Close() })
	return usageDB
}

// codexBackfillRun 执行一次 Codex 采集请求；handler 非 nil 时用其捕获日志
// （门命中跳过计数、新见库补扫心跳都只打 Debug 日志，engine 结果结构不含）。
func codexBackfillRun(deps *Deps, usageDB *db.DB, handler *levelCaptureHandler,
	req collector.CollectRequest) Result {
	logger := collectTestLogger()
	if handler != nil {
		logger = slog.New(handler)
	}
	req.Source = collector.CollectSourceClient
	return RunCollect(context.Background(), deps, usageDB, logger, io.Discard, "codex", req, false, false)
}

func codexBackfillIncremental(deps *Deps, usageDB *db.DB, handler *levelCaptureHandler) Result {
	return codexBackfillRun(deps, usageDB, handler, collector.CollectRequest{Incremental: true})
}

func codexBackfillScan(deps *Deps, usageDB *db.DB, handler *levelCaptureHandler) Result {
	return codexBackfillRun(deps, usageDB, handler, collector.CollectRequest{ScanExistingJSONL: true})
}

// codexBackfillCatchUp 按 daemon 启动 catch-up 对 Codex 的真实顺序串行提交两个
// 请求：先 state 增量（Incremental），再 rollout 全扫（ScanExistingJSONL）。顺序
// 与 internal/daemon/startup.go 的 catchUpRequestsFor("codex") 一致；该函数未导出，
// engine 包无法直接调用，这里按同一契约构造（增量失败不阻断第二步）。
func codexBackfillCatchUp(deps *Deps, usageDB *db.DB, incremental, scan *levelCaptureHandler) (Result, Result) {
	first := codexBackfillIncremental(deps, usageDB, incremental)
	second := codexBackfillScan(deps, usageDB, scan)
	return first, second
}

// backfilledDBCount 统计 Debug 日志 "Codex newly discovered state DB backfilled"
// 中 db_path 等于 path 的记录数（collector 每对一个新见库做全量补扫打一条）。
func (h *levelCaptureHandler) backfilledDBCount(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level != slog.LevelDebug || r.Message != "Codex newly discovered state DB backfilled" {
			continue
		}
		matched := false
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "db_path" {
				// slog 把 string 参数归一为 KindString，Any() 取出为 string。
				gotPath, _ := a.Value.Any().(string)
				matched = gotPath == path
				return false
			}
			return true
		})
		if matched {
			n++
		}
	}
	return n
}

// ===== 断言辅助 =====

func codexBackfillAssertComplete(t *testing.T, stage string, res Result) {
	t.Helper()
	if !res.Complete() {
		t.Fatalf("%s: 采集未完整成功: %+v", stage, res)
	}
}

func codexBackfillAssertFailed(t *testing.T, stage string, res Result) {
	t.Helper()
	if res.Err == nil || res.Complete() {
		t.Fatalf("%s: 采集应返回失败, got %+v", stage, res)
	}
}

// codexBackfillQueryCursor 读取 sync_state 中 Codex 某 source 的持久化游标；
// 行不存在时 ok=false。
func codexBackfillQueryCursor(t *testing.T, usageDB *db.DB, source string) (model.SyncCursor, bool) {
	t.Helper()
	var c model.SyncCursor
	err := usageDB.QueryRow(
		`SELECT cursor_value, cursor_id FROM sync_state WHERE client='codex' AND source=?`, source).Scan(&c.Value, &c.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.SyncCursor{}, false
	}
	if err != nil {
		t.Fatalf("查询 sync_state %s: %v", source, err)
	}
	return c, true
}

// codexBackfillAssertState 断言持久化的全局 thread 游标恰为 {value,id}。
func codexBackfillAssertState(t *testing.T, usageDB *db.DB, value int64, id string) {
	t.Helper()
	c, ok := codexBackfillQueryCursor(t, usageDB, collector.SyncSourceCodexState)
	if !ok || c.Value != value || c.ID != id {
		t.Fatalf("sync_state.codex_state = {%d,%q}（有记录=%v）, want {%d,%q}", c.Value, c.ID, ok, value, id)
	}
}

// codexBackfillEncodeSeenSet 按 collector 的编码规则把已见库集合编为排序 JSON 数组；
// 空集合编为 "[]"（已持久化的空集合，与无记录的空字符串可区分）。
func codexBackfillEncodeSeenSet(t *testing.T, paths ...string) string {
	t.Helper()
	sorted := make([]string, 0, len(paths))
	sorted = append(sorted, paths...)
	slices.Sort(sorted)
	b, err := json.Marshal(sorted)
	if err != nil {
		t.Fatalf("marshal seen set: %v", err)
	}
	return string(b)
}

// codexBackfillAssertSeen 断言持久化的已见库集合（cursor_id 为排序 JSON 数组，
// cursor_value 恒 0）恰为 want；不给 want 即断言编码为 "[]"。
func codexBackfillAssertSeen(t *testing.T, usageDB *db.DB, want ...string) {
	t.Helper()
	c, ok := codexBackfillQueryCursor(t, usageDB, collector.SyncSourceCodexStateDBs)
	if !ok {
		t.Fatalf("sync_state 缺少 %s 行", collector.SyncSourceCodexStateDBs)
	}
	wantJSON := codexBackfillEncodeSeenSet(t, want...)
	if c.ID != wantJSON || c.Value != 0 {
		t.Fatalf("sync_state.codex_state_dbs = {value:%d, id:%s}, want {value:0, id:%s}", c.Value, c.ID, wantJSON)
	}
}

// codexBackfillMessageTotals 返回 Codex 消息行数与 token 总量。
func codexBackfillMessageTotals(t *testing.T, usageDB *db.DB) (count, total int64) {
	t.Helper()
	if err := usageDB.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(total_tokens),0) FROM messages WHERE client IN (?,?)`,
		model.ClientCodexCLI, model.ClientCodexApp).Scan(&count, &total); err != nil {
		t.Fatal(err)
	}
	return count, total
}

// codexBackfillMessagesBySession 返回每个会话已入库的 Codex 消息条数。
func codexBackfillMessagesBySession(t *testing.T, usageDB *db.DB) map[string]int64 {
	t.Helper()
	rows, err := usageDB.Query(
		`SELECT session_id, COUNT(*) FROM messages WHERE client IN (?,?) GROUP BY session_id`,
		model.ClientCodexCLI, model.ClientCodexApp)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			t.Fatal(err)
		}
		out[id] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func codexBackfillAssertMessagesBySession(t *testing.T, usageDB *db.DB, want map[string]int64) {
	t.Helper()
	got := codexBackfillMessagesBySession(t, usageDB)
	if len(got) != len(want) {
		t.Fatalf("messages 按会话条数 = %v, want %v", got, want)
	}
	for id, n := range want {
		if got[id] != n {
			t.Fatalf("messages 按会话条数 = %v, want %v", got, want)
		}
	}
}

// codexBackfillMessageDirectory 返回某条消息的 directory；未入库时 ok=false。
func codexBackfillMessageDirectory(t *testing.T, usageDB *db.DB, id string) (string, bool) {
	t.Helper()
	var dir string
	err := usageDB.QueryRow(
		`SELECT directory FROM messages WHERE id=? AND client IN (?,?)`,
		id, model.ClientCodexCLI, model.ClientCodexApp).Scan(&dir)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatalf("查询 messages %s: %v", id, err)
	}
	return dir, true
}

func codexBackfillAssertMessageAbsent(t *testing.T, usageDB *db.DB, id string) {
	t.Helper()
	if dir, ok := codexBackfillMessageDirectory(t, usageDB, id); ok {
		t.Fatalf("messages %s 不应入库, got directory=%q", id, dir)
	}
}

func codexBackfillAssertMessageDirectory(t *testing.T, usageDB *db.DB, id, want string) {
	t.Helper()
	dir, ok := codexBackfillMessageDirectory(t, usageDB, id)
	if !ok || dir != want {
		t.Fatalf("messages %s.directory = %q（有记录=%v）, want %q", id, dir, ok, want)
	}
}

// codexBackfillAssertSessionTS 断言某会话行的时间范围。
func codexBackfillAssertSessionTS(t *testing.T, usageDB *db.DB, id string, first, last int64) {
	t.Helper()
	var gotFirst, gotLast int64
	if err := usageDB.QueryRow(
		`SELECT first_ts, last_ts FROM sessions WHERE id=? AND client=?`, id, model.ClientCodexCLI).Scan(&gotFirst, &gotLast); err != nil {
		t.Fatalf("读取 sessions %s: %v", id, err)
	}
	if gotFirst != first || gotLast != last {
		t.Fatalf("sessions %s 时间范围 = [%d,%d], want [%d,%d]", id, gotFirst, gotLast, first, last)
	}
}

// codexBackfillIdentityAvailable 报告当前文件系统是否提供可靠的文件实体标识；
// 不可用时跳过门禁用（每次全读、不写门记录），门相关断言前提不成立。
func codexBackfillIdentityAvailable(path string) bool {
	return fsident.Valid(fsident.SnapshotOfFile(path))
}

// codexBackfillAssertScanLog 断言启动跳过门的门记录含（want=true）或不含
// （want=false）某 rollout 路径。
func codexBackfillAssertScanLog(t *testing.T, usageDB *db.DB, path string, want bool) {
	t.Helper()
	logs, err := db.GetFileScanLogs(context.Background(), usageDB, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := logs[path]; ok != want {
		t.Fatalf("门记录含 %s = %v, want %v（全部记录: %+v）", path, ok, want, logs)
	}
}

// ===== 文件操作夹具 =====

// replaceCodexBackfillFileWithGarbage 用非 SQLite 内容覆盖文件（库在查询阶段不可
// 读；发现阶段只看文件形态仍会把它纳入），返回原内容供恢复。
func replaceCodexBackfillFileWithGarbage(t *testing.T, path string) []byte {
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

func restoreCodexBackfillFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("restore %s: %v", path, err)
	}
}

// moveCodexBackfillFileAway 把文件改名为 path+".moved"（不匹配 state_*.sqlite，
// 发现结果不再含它），返回改名后的路径。
func moveCodexBackfillFileAway(t *testing.T, path string) string {
	t.Helper()
	moved := path + ".moved"
	if err := os.Rename(path, moved); err != nil {
		t.Fatalf("move %s away: %v", path, err)
	}
	return moved
}

func moveCodexBackfillFileBack(t *testing.T, moved, path string) {
	t.Helper()
	if err := os.Rename(moved, path); err != nil {
		t.Fatalf("move %s back: %v", moved, err)
	}
}

// ===== 已见集合与游标的持久化、新见库补扫 =====

// 根目录库先推进游标，子目录库随后出现：新见库被全量补扫一次（含 updated_at_ms
// 为 NULL 的 thread），重叠 thread 只产出一次且存量标题不被陈旧副本覆盖，全局
// 游标不回退，已见集合经 sync_state 实际写入两库；连续多轮结果不变。子目录库
// 被移走后集合剔除其路径，同名库带旧时间戳放回后再次补扫而非被游标跳过。
func TestCodexStateDBBackfill_EnginePersistsCursorAndSeenSet(t *testing.T) {
	env := newCodexBackfillEnv(t)
	started := time.Date(2026, 7, 8, 3, 0, 0, 0, time.UTC)
	for _, id := range []string{"R", "U", "N"} {
		writeCodexBackfillRollout(t, env.rolloutPath(id), id, "/tmp/a", "gpt-5.4", started,
			[]codexBackfillRolloutMsg{{id: "msg-" + id, totalTokens: 120, at: started}})
	}

	// 首轮只有根目录库：R 入库（native 标题「新」），游标与已见集合持久化。
	createCodexBackfillStateDB(t, env.rootDB, []codexBackfillThread{
		{id: "R", rolloutPath: env.rolloutPath("R"), cwd: "/tmp/a", title: "新", updatedAtMS: codexBackfillMS(2000)},
	})
	setCodexBackfillDBMtime(t, env.rootDB, time.Now().Add(-time.Hour))
	deps := env.deps()
	usageDB := openCodexBackfillUsageDB(t)

	for round := 1; round <= 2; round++ {
		codexBackfillAssertComplete(t, fmt.Sprintf("根目录库第 %d 轮", round),
			codexBackfillIncremental(deps, usageDB, nil))
		codexBackfillAssertState(t, usageDB, 2000, "R")
		codexBackfillAssertSeen(t, usageDB, env.rootDB)
		codexBackfillAssertMessagesBySession(t, usageDB, map[string]int64{"R": 1})
		if title, src := engineSessionTitle(t, usageDB, "R"); title != "新" || src != model.TitleSourceNative {
			t.Fatalf("第 %d 轮后 R 标题 = (%q,%q), want (新,native)", round, title, src)
		}
	}

	// 子目录库加入：独有 U、updated_at_ms 为 NULL 的独有 N，以及与根库重叠的 R
	//（陈旧副本，标题「旧」）。根目录库是更新的一份，重叠 thread 的元数据由它提供。
	createCodexBackfillStateDB(t, env.subDB, []codexBackfillThread{
		{id: "U", rolloutPath: env.rolloutPath("U"), cwd: "/tmp/b", title: "独有 U", updatedAtMS: codexBackfillMS(1000)},
		{id: "N", rolloutPath: env.rolloutPath("N"), cwd: "/tmp/b", title: "独有 N"},
		{id: "R", rolloutPath: env.rolloutPath("R"), cwd: "/tmp/a", title: "旧", updatedAtMS: codexBackfillMS(2000)},
	})
	setCodexBackfillDBMtime(t, env.subDB, time.Now().Add(-2*time.Hour))

	for round := 1; round <= 3; round++ {
		handler := &levelCaptureHandler{}
		codexBackfillAssertComplete(t, fmt.Sprintf("子目录库加入后第 %d 轮", round),
			codexBackfillIncremental(deps, usageDB, handler))
		count, total := codexBackfillMessageTotals(t, usageDB)
		if count != 3 || total != 360 {
			t.Fatalf("第 %d 轮后 messages = (%d 行, %d tokens), want (3, 360)", round, count, total)
		}
		// R 只出现一次；U 与 NULL 的 N 都补到。
		codexBackfillAssertMessagesBySession(t, usageDB, map[string]int64{"R": 1, "U": 1, "N": 1})
		if title, src := engineSessionTitle(t, usageDB, "R"); title != "新" || src != model.TitleSourceNative {
			t.Fatalf("第 %d 轮后 R 标题 = (%q,%q), want (新,native)：存量标题不得被陈旧库覆盖", round, title, src)
		}
		// 补扫记录早于或等于游标，全局游标不回退；集合含两库。
		codexBackfillAssertState(t, usageDB, 2000, "R")
		codexBackfillAssertSeen(t, usageDB, env.rootDB, env.subDB)
		// 只在首次发现那一轮补扫一次，之后按已见库走增量。
		wantBackfill := 0
		if round == 1 {
			wantBackfill = 1
		}
		if n := handler.backfilledDBCount(env.subDB); n != wantBackfill {
			t.Fatalf("第 %d 轮对子目录库的补扫次数 = %d, want %d", round, n, wantBackfill)
		}
	}

	// 子目录库被移走：成功发现的轮次按本轮发现结果收敛集合（剔除其路径），
	// 全局游标不变，已入库的历史消息不受影响。
	moved := moveCodexBackfillFileAway(t, env.subDB)
	codexBackfillAssertComplete(t, "子目录库移走后", codexBackfillIncremental(deps, usageDB, nil))
	codexBackfillAssertSeen(t, usageDB, env.rootDB)
	codexBackfillAssertState(t, usageDB, 2000, "R")
	codexBackfillAssertMessagesBySession(t, usageDB, map[string]int64{"R": 1, "U": 1, "N": 1})

	// 同名库带旧时间戳放回：它已不在集合中，再次全量补扫而非被游标跳过；产出
	// 经 upsert 幂等吸收，行数、token 与标题不变。
	moveCodexBackfillFileBack(t, moved, env.subDB)
	setCodexBackfillDBMtime(t, env.subDB, time.Now().Add(-2*time.Hour))
	handler := &levelCaptureHandler{}
	codexBackfillAssertComplete(t, "子目录库放回后", codexBackfillIncremental(deps, usageDB, handler))
	if n := handler.backfilledDBCount(env.subDB); n != 1 {
		t.Fatalf("放回同名库应再次补扫, 补扫次数 = %d, want 1", n)
	}
	codexBackfillAssertSeen(t, usageDB, env.rootDB, env.subDB)
	codexBackfillAssertState(t, usageDB, 2000, "R")
	if count, total := codexBackfillMessageTotals(t, usageDB); count != 3 || total != 360 {
		t.Fatalf("放回后 messages = (%d 行, %d tokens), want (3, 360)", count, total)
	}
	if title, src := engineSessionTitle(t, usageDB, "R"); title != "新" || src != model.TitleSourceNative {
		t.Fatalf("放回后 R 标题 = (%q,%q), want (新,native)", title, src)
	}
}

// ===== daemon 启动 catch-up 两步串行 =====

// codexBackfillStartupFixture 是两库并存、rollout 均在 sessions_dir 下的启动夹具：
// 根目录库 {R}、子目录库 {U}，各 rollout 含两条消息。state 时间与 rollout 事件
// 范围交错——created_at 早于 rollout 首事件，updated_at 落在 rollout 范围内但
// 早于末事件——使会话时间范围并集的两端各来自一方，能区分「只取 state」
// 「只取 rollout」与「并集」。
type codexBackfillStartupFixture struct {
	env                          codexBackfillEnv
	rolloutR, rolloutU           string
	stateCreatedR, stateUpdatedR int64
	stateCreatedU, stateUpdatedU int64
	rolloutFirstR, rolloutLastR  int64
	rolloutFirstU, rolloutLastU  int64
}

func newCodexBackfillStartupFixture(t *testing.T) *codexBackfillStartupFixture {
	t.Helper()
	env := newCodexBackfillEnv(t)
	f := &codexBackfillStartupFixture{
		env:      env,
		rolloutR: env.rolloutPath("R"),
		rolloutU: env.rolloutPath("U"),
	}
	started := time.Date(2026, 7, 8, 3, 0, 0, 0, time.UTC)
	tsR := writeCodexBackfillRollout(t, f.rolloutR, "R", "/tmp/a", "gpt-5.4", started, []codexBackfillRolloutMsg{
		{id: "msg-r1", totalTokens: 120, at: started},
		{id: "msg-r2", totalTokens: 120, at: started.Add(5 * time.Minute)},
	})
	tsU := writeCodexBackfillRollout(t, f.rolloutU, "U", "/tmp/b", "gpt-5.4", started, []codexBackfillRolloutMsg{
		{id: "msg-u1", totalTokens: 120, at: started.Add(10 * time.Second)},
		{id: "msg-u2", totalTokens: 120, at: started.Add(6 * time.Minute)},
	})
	f.rolloutFirstR, f.rolloutLastR = tsR["msg-r1"], tsR["msg-r2"]
	f.rolloutFirstU, f.rolloutLastU = tsU["msg-u1"], tsU["msg-u2"]
	f.stateCreatedR = started.Add(-time.Hour).UnixMilli()
	f.stateUpdatedR = started.Add(40 * time.Second).UnixMilli()
	f.stateCreatedU = started.Add(-2 * time.Hour).UnixMilli()
	f.stateUpdatedU = started.Add(30 * time.Second).UnixMilli()
	// 夹具自检：并集的起点来自 state、终点来自 rollout。
	if !(f.stateCreatedR < f.rolloutFirstR && f.stateUpdatedR < f.rolloutLastR &&
		f.stateCreatedU < f.rolloutFirstU && f.stateUpdatedU < f.rolloutLastU &&
		f.stateUpdatedR > f.rolloutFirstR && f.stateUpdatedU > f.rolloutFirstU) {
		t.Fatalf("夹具时间需交错: R state [%d,%d] rollout [%d,%d]; U state [%d,%d] rollout [%d,%d]",
			f.stateCreatedR, f.stateUpdatedR, f.rolloutFirstR, f.rolloutLastR,
			f.stateCreatedU, f.stateUpdatedU, f.rolloutFirstU, f.rolloutLastU)
	}

	createCodexBackfillStateDB(t, env.rootDB, []codexBackfillThread{{
		id: "R", rolloutPath: f.rolloutR, cwd: "/tmp/a", title: "新 R",
		createdAtMS: f.stateCreatedR, updatedAtMS: codexBackfillMS(f.stateUpdatedR),
	}})
	createCodexBackfillStateDB(t, env.subDB, []codexBackfillThread{{
		id: "U", rolloutPath: f.rolloutU, cwd: "/tmp/b", title: "独有 U",
		createdAtMS: f.stateCreatedU, updatedAtMS: codexBackfillMS(f.stateUpdatedU),
	}})
	now := time.Now()
	setCodexBackfillDBMtime(t, env.rootDB, now.Add(-time.Hour))
	setCodexBackfillDBMtime(t, env.subDB, now.Add(-2*time.Hour))
	return f
}

func (f *codexBackfillStartupFixture) wantFirstR() int64 {
	return min(f.stateCreatedR, f.rolloutFirstR)
}
func (f *codexBackfillStartupFixture) wantLastR() int64 { return max(f.stateUpdatedR, f.rolloutLastR) }
func (f *codexBackfillStartupFixture) wantFirstU() int64 {
	return min(f.stateCreatedU, f.rolloutFirstU)
}
func (f *codexBackfillStartupFixture) wantLastU() int64 { return max(f.stateUpdatedU, f.rolloutLastU) }

// codexBackfillAssertStartupTitles 断言两库 thread 的标题均为 state 提供的 native 标题。
func codexBackfillAssertStartupTitles(t *testing.T, usageDB *db.DB) {
	t.Helper()
	for id, want := range map[string]string{"R": "新 R", "U": "独有 U"} {
		if title, src := engineSessionTitle(t, usageDB, id); title != want || src != model.TitleSourceNative {
			t.Fatalf("%s 标题 = (%q,%q), want (%q,native)", id, title, src, want)
		}
	}
}

// 空用量库首次启动、两库并存，按真实顺序提交两步：第一步后两库 thread 的消息
// 已入库且标题为 native；第二步后消息不重复，会话时间范围成为 state 时间与
// rollout 事件范围的并集，标题保持第一步的值。
func TestCodexStateDBBackfill_StartupCatchUpFirstLaunchTwoDBs(t *testing.T) {
	f := newCodexBackfillStartupFixture(t)
	deps := f.env.deps()
	usageDB := openCodexBackfillUsageDB(t)

	// 第一步：state 增量。
	codexBackfillAssertComplete(t, "启动第一步 state 增量", codexBackfillIncremental(deps, usageDB, nil))
	codexBackfillAssertMessagesBySession(t, usageDB, map[string]int64{"R": 2, "U": 2})
	codexBackfillAssertStartupTitles(t, usageDB)
	// 此时会话时间范围只来自 state。
	codexBackfillAssertSessionTS(t, usageDB, "R", f.stateCreatedR, f.stateUpdatedR)
	codexBackfillAssertSessionTS(t, usageDB, "U", f.stateCreatedU, f.stateUpdatedU)
	codexBackfillAssertState(t, usageDB, f.stateUpdatedR, "R")
	codexBackfillAssertSeen(t, usageDB, f.env.rootDB, f.env.subDB)

	// 第二步：rollout 全扫。
	codexBackfillAssertComplete(t, "启动第二步 rollout 全扫", codexBackfillScan(deps, usageDB, nil))
	codexBackfillAssertMessagesBySession(t, usageDB, map[string]int64{"R": 2, "U": 2})
	if count, total := codexBackfillMessageTotals(t, usageDB); count != 4 || total != 480 {
		t.Fatalf("第二步后 messages = (%d 行, %d tokens), want (4, 480)", count, total)
	}
	// 并集：起点仍为 state 的 created_at，终点被 rollout 末事件推后。
	codexBackfillAssertSessionTS(t, usageDB, "R", f.wantFirstR(), f.wantLastR())
	codexBackfillAssertSessionTS(t, usageDB, "U", f.wantFirstU(), f.wantLastU())
	if f.wantLastR() != f.rolloutLastR || f.wantFirstR() != f.stateCreatedR {
		t.Fatalf("夹具应使并集两端各来自一方: first=%d(last state %d) last=%d(rollout %d)",
			f.wantFirstR(), f.stateCreatedR, f.wantLastR(), f.rolloutLastR)
	}
	codexBackfillAssertStartupTitles(t, usageDB)
	codexBackfillAssertState(t, usageDB, f.stateUpdatedR, "R")
	// 第二步为两个 rollout 写入门记录（文件系统提供可靠实体标识时）。
	if codexBackfillIdentityAvailable(f.rolloutR) {
		codexBackfillAssertScanLog(t, usageDB, f.rolloutR, true)
		codexBackfillAssertScanLog(t, usageDB, f.rolloutU, true)
	}
}

// 守护：两步顺序反向（先全扫后增量）同样不重复入库——「不重复」由 messages
// 主键与 upsert 幂等保证，不依赖顺序；验收以真实顺序的形态为准。
func TestCodexStateDBBackfill_StartupCatchUpReversedOrderDoesNotDuplicate(t *testing.T) {
	f := newCodexBackfillStartupFixture(t)
	deps := f.env.deps()
	usageDB := openCodexBackfillUsageDB(t)

	codexBackfillAssertComplete(t, "反向第一步 rollout 全扫", codexBackfillScan(deps, usageDB, nil))
	codexBackfillAssertComplete(t, "反向第二步 state 增量", codexBackfillIncremental(deps, usageDB, nil))
	codexBackfillAssertMessagesBySession(t, usageDB, map[string]int64{"R": 2, "U": 2})
	if count, total := codexBackfillMessageTotals(t, usageDB); count != 4 || total != 480 {
		t.Fatalf("反向顺序后 messages = (%d 行, %d tokens), want (4, 480)", count, total)
	}
	codexBackfillAssertStartupTitles(t, usageDB)
	codexBackfillAssertState(t, usageDB, f.stateUpdatedR, "R")
	codexBackfillAssertSeen(t, usageDB, f.env.rootDB, f.env.subDB)
}

// 重启：同一用量库先跑一次完整启动流程生成跳过门记录，再用新 collector 实例
// 按真实顺序提交两步——在全扫那次 RunCollect 内直接断言门命中跳过数等于
// rollout 文件数（仅断言行数不变无法区分跳过与幂等重读），且消息、标题与
// 持久化游标均不变。
func TestCodexStateDBBackfill_StartupCatchUpRestartSkipsUnchangedRollouts(t *testing.T) {
	requireGateIdentityEnv(t)
	f := newCodexBackfillStartupFixture(t)
	usageDB := openCodexBackfillUsageDB(t)
	msgQuery := `SELECT id,session_id,ts,directory,project,total_tokens FROM messages ORDER BY id`

	// 前置：完整启动流程，门记录已生成。
	firstInc, firstScan := codexBackfillCatchUp(f.env.deps(), usageDB, nil, nil)
	codexBackfillAssertComplete(t, "首次启动 state 增量", firstInc)
	codexBackfillAssertComplete(t, "首次启动 rollout 全扫", firstScan)
	codexBackfillAssertScanLog(t, usageDB, f.rolloutR, true)
	codexBackfillAssertScanLog(t, usageDB, f.rolloutU, true)
	beforeMsgs := dumpRows(t, usageDB, msgQuery)
	beforeTitleR, _ := engineSessionTitle(t, usageDB, "R")
	beforeTitleU, _ := engineSessionTitle(t, usageDB, "U")
	beforeState, _ := codexBackfillQueryCursor(t, usageDB, collector.SyncSourceCodexState)

	// 重启：新 collector 实例、同一用量库，按真实顺序再提交两步。
	restarted := f.env.deps()
	incHandler, scanHandler := &levelCaptureHandler{}, &levelCaptureHandler{}
	incRes, scanRes := codexBackfillCatchUp(restarted, usageDB, incHandler, scanHandler)
	codexBackfillAssertComplete(t, "重启 state 增量", incRes)
	codexBackfillAssertComplete(t, "重启 rollout 全扫", scanRes)

	// 直接断言跳过：全扫那次 RunCollect 内门命中跳过数等于 rollout 文件数。
	if n := scanHandler.gateSkippedCount(); n != 2 {
		t.Fatalf("重启全扫门命中跳过数 = %d, want 2（rollout 文件数）", n)
	}
	// 增量请求不经过跳过门，不得出现该日志。
	if n := incHandler.gateSkippedCount(); n != -1 {
		t.Fatalf("增量请求不应出现门命中跳过日志, got %d", n)
	}

	if after := dumpRows(t, usageDB, msgQuery); after != beforeMsgs {
		t.Fatalf("重启后 messages 应不变:\nbefore:\n%s\nafter:\n%s", beforeMsgs, after)
	}
	if title, _ := engineSessionTitle(t, usageDB, "R"); title != beforeTitleR {
		t.Fatalf("重启后 R 标题 = %q, want %q", title, beforeTitleR)
	}
	if title, _ := engineSessionTitle(t, usageDB, "U"); title != beforeTitleU {
		t.Fatalf("重启后 U 标题 = %q, want %q", title, beforeTitleU)
	}
	if after, ok := codexBackfillQueryCursor(t, usageDB, collector.SyncSourceCodexState); !ok || after != beforeState {
		t.Fatalf("重启后 codex_state = %+v（有记录=%v）, want %+v", after, ok, beforeState)
	}
}

// ===== 补扫点查失败：跨请求暂缓、启动 JSONL 扫描与恢复 =====

// codexBackfillLookupFailureFixture 是「两库同 thread、不同 cwd」夹具：根目录库
// {R@2000, cwd=/new, 标题「新」} 较新，rollout 的 session_meta.cwd=/jsonl，含
// 两条 assistant 消息 m1、m2；已见集合只含根目录库、游标 {2000,R}；R 已按根库
// 入库但只写 m1。子目录库 {R@2000, cwd=/old, 标题「旧」} 由失败轮放入。
type codexBackfillLookupFailureFixture struct {
	env                codexBackfillEnv
	deps               *Deps
	usageDB            *db.DB
	rolloutR, rolloutJ string
	// rolloutROld 非空时子目录库登记的是另一份内容相同的 rollout（同一 thread 在
	// 两库登记两份不同磁盘文件的形态，见 newCodexBackfillLookupFailureTwoRolloutFixture）；
	// 为空时两库登记同一路径。
	rolloutROld string
	// rootSiblingDB 非空时是根目录下的第二个已见库（登记与根目录库相同的 R 记录）：
	// 失败轮破坏它来制造点查失败，根目录库保持可读，见 brokenDB。
	rootSiblingDB string
	m1TS, m2TS    int64
}

// codexBackfillLookupFailureStarted 是该夹具 rollout 的 session_meta 时间；同一 thread
// 的多份 rollout 必须从同一时间起算，消息 ts 才完全相同。
var codexBackfillLookupFailureStarted = time.Date(2026, 7, 8, 3, 0, 0, 0, time.UTC)

func newCodexBackfillLookupFailureFixture(t *testing.T) *codexBackfillLookupFailureFixture {
	t.Helper()
	f := newCodexBackfillLookupFailureFixtureAtCursor(t, model.SyncCursor{Value: 2000, ID: "R"})
	// 对照轮：普通增量查不到 R（游标已在其复合键上），m2 保持未入库。
	codexBackfillAssertComplete(t, "对照轮", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertMessageAbsent(t, f.usageDB, codexBackfillMsgID("m2"))
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 1})
	return f
}

// newCodexBackfillLookupFailureFixtureAtCursor 建立上述夹具，全局游标预置为 state
// （已见集合只含根目录库）。游标早于 R 时根目录库的增量结果含 R，失败轮里根库
// 登记的那份 rollout 在补扫之前就进入合并。
func newCodexBackfillLookupFailureFixtureAtCursor(t *testing.T, state model.SyncCursor) *codexBackfillLookupFailureFixture {
	t.Helper()
	env := newCodexBackfillEnv(t)
	f := &codexBackfillLookupFailureFixture{
		env:      env,
		rolloutR: env.rolloutPath("R"),
		rolloutJ: env.rolloutPath("J"),
	}
	started := codexBackfillLookupFailureStarted
	msgTS := writeCodexBackfillRollout(t, f.rolloutR, "R", "/jsonl", "gpt-5.4", started, []codexBackfillRolloutMsg{
		{id: "m1", totalTokens: 120, at: started},
		{id: "m2", totalTokens: 120, at: started.Add(5 * time.Minute)},
	})
	f.m1TS, f.m2TS = msgTS["m1"], msgTS["m2"]
	// 同目录另放一个不在任何库的 JSONL 会话 J：验证其他 rollout 照常采集。
	writeCodexBackfillRollout(t, f.rolloutJ, "J", "/jsonl-j", "gpt-5.4", started,
		[]codexBackfillRolloutMsg{{id: "msg-j", totalTokens: 120, at: started}})

	createCodexBackfillStateDB(t, env.rootDB, []codexBackfillThread{{
		id: "R", rolloutPath: f.rolloutR, cwd: "/new", title: "新", updatedAtMS: codexBackfillMS(2000),
	}})
	setCodexBackfillDBMtime(t, env.rootDB, time.Now().Add(-time.Hour))

	f.deps = env.deps()
	f.usageDB = openCodexBackfillUsageDB(t)
	ctx := context.Background()
	// 预置同步状态：全局游标为 state，已见集合只含根目录库。
	if err := db.SetSyncCursors(ctx, f.usageDB, "codex", map[string]model.SyncCursor{
		collector.SyncSourceCodexState:    state,
		collector.SyncSourceCodexStateDBs: {ID: codexBackfillEncodeSeenSet(t, env.rootDB)},
	}); err != nil {
		t.Fatal(err)
	}
	// 按根目录库把 R 入库，但只写 m1：留一条未入库消息，才能暴露 JSONL 路径
	// 抢先写入与「消息归属首写后同 ts 不再更新」。
	if _, err := db.UpsertMessages(ctx, f.usageDB, []model.Message{{
		ID: codexBackfillMsgID("m1"), SessionID: "R", Client: model.ClientCodexCLI,
		Date: time.UnixMilli(f.m1TS).Format("2006-01-02"), TS: f.m1TS,
		Model: "gpt-5.4", Provider: "OpenAI",
		Directory: "/new", Project: collector.ProjectBase("/new"),
		InputTokens: 100, FreshInputTokens: 70, OutputTokens: 20, CacheReadTokens: 30,
		ReasoningTokens: 5, TotalTokens: 120,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertSessionMeta(ctx, f.usageDB, []model.Session{{
		ID: "R", Client: model.ClientCodexCLI, Directory: "/new", Project: collector.ProjectBase("/new"),
		Title: "新", TitleSource: model.TitleSourceNative, FirstTS: 1000, LastTS: 2000,
	}}); err != nil {
		t.Fatal(err)
	}
	return f
}

// subRolloutPath 返回失败轮放入的子目录库所登记的 rollout 路径。
func (f *codexBackfillLookupFailureFixture) subRolloutPath() string {
	if f.rolloutROld != "" {
		return f.rolloutROld
	}
	return f.rolloutR
}

// newCodexBackfillLookupFailureTwoRolloutFixture 在上述夹具上增加同一 thread 的第二
// 份 rollout：根目录库仍登记 rolloutR，失败轮放入的子目录库登记 rolloutROld——两份
// 是不同的磁盘文件，但 session id、消息 id、消息 ts 与 tokens 完全相同（cwd 同为
// /jsonl）。
//
// 全局游标预置为早于 R，已见集合另含根目录下的第二个库（登记同一条 R 记录）：
// 失败轮破坏的是第二个库，根目录库保持可读，其增量结果才会带入它登记的那份
// rollout——只登记补扫库记录时漏掉的正是这一份。因此不跑「普通增量查不到 R」
// 的对照轮。
func newCodexBackfillLookupFailureTwoRolloutFixture(t *testing.T) *codexBackfillLookupFailureFixture {
	t.Helper()
	return newCodexBackfillLookupFailureTwoRolloutFixtureAtCursor(t, model.SyncCursor{Value: 1000})
}

// newCodexBackfillLookupFailureTwoRolloutFixtureAtCursor 与上同，但全局游标由调用方
// 指定：游标已在 R 的复合键上时，两个已见库的增量查询都成功却返回 0 行，根目录库
// 登记的那份 rollout 不进入失败轮的任何记录——待校验标记只能按 thread 登记。
func newCodexBackfillLookupFailureTwoRolloutFixtureAtCursor(t *testing.T, state model.SyncCursor) *codexBackfillLookupFailureFixture {
	t.Helper()
	f := newCodexBackfillLookupFailureFixtureAtCursor(t, state)
	f.rolloutROld = f.env.rolloutPath("R-copy")
	writeCodexBackfillRollout(t, f.rolloutROld, "R", "/jsonl", "gpt-5.4", codexBackfillLookupFailureStarted, []codexBackfillRolloutMsg{
		{id: "m1", totalTokens: 120, at: codexBackfillLookupFailureStarted},
		{id: "m2", totalTokens: 120, at: codexBackfillLookupFailureStarted.Add(5 * time.Minute)},
	})
	f.rootSiblingDB = filepath.Join(f.env.stateDir, "state_6.sqlite")
	createCodexBackfillStateDB(t, f.rootSiblingDB, []codexBackfillThread{{
		id: "R", rolloutPath: f.rolloutR, cwd: "/new", title: "新", updatedAtMS: codexBackfillMS(2000),
	}})
	setCodexBackfillDBMtime(t, f.rootSiblingDB, time.Now().Add(-3*time.Hour))
	if err := db.SetSyncCursors(context.Background(), f.usageDB, "codex", map[string]model.SyncCursor{
		collector.SyncSourceCodexStateDBs: {ID: codexBackfillEncodeSeenSet(t, f.env.rootDB, f.rootSiblingDB)},
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// brokenDB 返回失败轮要破坏的已见库：默认根目录库；有第二个已见库时破坏它。
func (f *codexBackfillLookupFailureFixture) brokenDB() string {
	if f.rootSiblingDB != "" {
		return f.rootSiblingDB
	}
	return f.env.rootDB
}

// breakRootDBAndRunFailingRound 构造失败轮：放入新见的子目录库（同 thread、同
// updated_at_ms、cwd /old、标题「旧」，登记 subRolloutPath），并在请求发出前把
// brokenDB 的已见库替换为非 SQLite 内容。该库的增量查询失败只按库降级，对补扫 id
// 的点查失败才使本轮补扫命中的 thread 暂缓产出，并按该 thread 本轮各路记录里的
// 全部 rollout 真实路径登记待校验。默认破坏根目录库：其增量查询本就无结果（游标
// 已在 R 上），与「仅点查阶段不可读」的产出与状态变化完全一致；有第二个已见库
// 时破坏它，根目录库的增量结果保持可用。返回被破坏库的原内容供恢复。
func (f *codexBackfillLookupFailureFixture) breakRootDBAndRunFailingRound(t *testing.T) []byte {
	t.Helper()
	createCodexBackfillStateDB(t, f.env.subDB, []codexBackfillThread{{
		id: "R", rolloutPath: f.subRolloutPath(), cwd: "/old", title: "旧", updatedAtMS: codexBackfillMS(2000),
	}})
	setCodexBackfillDBMtime(t, f.env.subDB, time.Now().Add(-2*time.Hour))
	orig := replaceCodexBackfillFileWithGarbage(t, f.brokenDB())
	codexBackfillAssertFailed(t, "点查失败轮", codexBackfillIncremental(f.deps, f.usageDB, nil))
	return orig
}

// 点查失败轮返回失败且不改动任何既有行与两行同步状态；紧接着的启动 rollout
// 全扫跳过被登记的 rollout（未入库的 m2 不被 JSONL 路径抢先写入），同目录其他
// 会话照常入库；根库恢复后点查成功，m2 以根库 cwd 首次写入、标题为根库版本；
// 标记解除后全扫实际读取该 rollout（门记录新增），消息归属不变；再跑一轮不变。
func TestCodexStateDBBackfill_LookupFailureDefersBackfillAndRecovers(t *testing.T) {
	f := newCodexBackfillLookupFailureFixture(t)
	msgQuery := `SELECT id,session_id,ts,directory,project,total_tokens FROM messages ORDER BY id`
	sessionQuery := `SELECT id,directory,project,title,title_source FROM sessions WHERE id='R'`
	beforeMsgs := dumpRows(t, f.usageDB, msgQuery)
	beforeSession := dumpRows(t, f.usageDB, sessionQuery)

	// 失败轮。
	rootOrig := f.breakRootDBAndRunFailingRound(t)
	if after := dumpRows(t, f.usageDB, msgQuery); after != beforeMsgs {
		t.Fatalf("失败轮不得改动 R 的消息:\nbefore:\n%s\nafter:\n%s", beforeMsgs, after)
	}
	if after := dumpRows(t, f.usageDB, sessionQuery); after != beforeSession {
		t.Fatalf("失败轮不得改动 R 的会话行:\nbefore:\n%s\nafter:\n%s", beforeSession, after)
	}
	codexBackfillAssertState(t, f.usageDB, 2000, "R")
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB)

	// 中间步：启动流程的第二步（rollout 全扫）在增量失败后仍会执行。
	codexBackfillAssertComplete(t, "失败后的启动全扫", codexBackfillScan(f.deps, f.usageDB, nil))
	codexBackfillAssertMessageAbsent(t, f.usageDB, codexBackfillMsgID("m2"))
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 1, "J": 1})
	if after := dumpRows(t, f.usageDB, sessionQuery); after != beforeSession {
		t.Fatalf("中间步不得改动 R 的会话行:\nbefore:\n%s\nafter:\n%s", beforeSession, after)
	}
	if codexBackfillIdentityAvailable(f.rolloutR) {
		// R 的 rollout 被跳过且不留门记录；J 被实际读取并写门记录。
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutR, false)
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutJ, true)
	}

	// 恢复轮：根库还原为较新的一份，点查成功，补扫会话处理完，标记解除。
	restoreCodexBackfillFile(t, f.env.rootDB, rootOrig)
	setCodexBackfillDBMtime(t, f.env.rootDB, time.Now().Add(-time.Hour))
	codexBackfillAssertComplete(t, "恢复轮", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	if title, src := engineSessionTitle(t, f.usageDB, "R"); title != "新" || src != model.TitleSourceNative {
		t.Fatalf("恢复轮后 R 标题 = (%q,%q), want (新,native)", title, src)
	}
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 2, "J": 1})
	codexBackfillAssertState(t, f.usageDB, 2000, "R")
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB, f.env.subDB)

	// 解除标记的证据：再次全扫，R 的 rollout 被实际读取而非跳过；消息归属仍为
	// /new（同 ts 保留首写）。会话目录按既有 JSONL 语义变为 rollout 自带 cwd，
	// 不属本断言对象。
	scanHandler := &levelCaptureHandler{}
	codexBackfillAssertComplete(t, "解除标记后的全扫", codexBackfillScan(f.deps, f.usageDB, scanHandler))
	if codexBackfillIdentityAvailable(f.rolloutR) {
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutR, true)
		// 只有 J 门命中；R 不在跳过之列。
		if n := scanHandler.gateSkippedCount(); n != 1 {
			t.Fatalf("解除标记后全扫门命中跳过数 = %d, want 1（仅 J；R 被实际读取）", n)
		}
	} else {
		t.Log("当前文件系统不提供可靠文件实体标识：门记录证据不可用，R 被读取以消息归属与门日志缺省为准")
	}
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
	afterMsgs := dumpRows(t, f.usageDB, msgQuery)
	afterState, _ := codexBackfillQueryCursor(t, f.usageDB, collector.SyncSourceCodexState)

	// 再跑一轮（增量 + 全扫）结果不变。
	codexBackfillAssertComplete(t, "再跑增量", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertComplete(t, "再跑全扫", codexBackfillScan(f.deps, f.usageDB, nil))
	if again := dumpRows(t, f.usageDB, msgQuery); again != afterMsgs {
		t.Fatalf("再跑一轮 messages 应不变:\nbefore:\n%s\nafter:\n%s", afterMsgs, again)
	}
	if state, ok := codexBackfillQueryCursor(t, f.usageDB, collector.SyncSourceCodexState); !ok || state != afterState {
		t.Fatalf("再跑一轮 codex_state = %+v, want %+v", state, afterState)
	}
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB, f.env.subDB)
}

// 同一 thread 在两库登记两份不同的 rollout 文件（内容相同）：失败轮的待校验登记
// 覆盖两份路径——根目录库增量结果带入的那份与补扫库登记的那份——启动全扫两份都
// 跳过（未入库的 m2 不会被任一份以 rollout 自带 cwd 抢先写入）；恢复轮点查成功后
// m2 以根库 cwd /new 首写，且两份路径的标记一并解除——之后的启动全扫两份 rollout
// 都被实际读取（门记录出现、不在门命中跳过之列），未胜出的那份不会一直被跳过。
func TestCodexStateDBBackfill_LookupFailureMarksEveryRolloutOfThreadAndRecovers(t *testing.T) {
	f := newCodexBackfillLookupFailureTwoRolloutFixture(t)
	msgQuery := `SELECT id,session_id,ts,directory,project,total_tokens FROM messages ORDER BY id`
	sessionQuery := `SELECT id,directory,project,title,title_source FROM sessions WHERE id='R'`
	beforeMsgs := dumpRows(t, f.usageDB, msgQuery)
	beforeSession := dumpRows(t, f.usageDB, sessionQuery)

	// 失败轮：产出全部暂缓，R 的消息、会话行与两行同步状态都不变。
	siblingOrig := f.breakRootDBAndRunFailingRound(t)
	if after := dumpRows(t, f.usageDB, msgQuery); after != beforeMsgs {
		t.Fatalf("失败轮不得改动 R 的消息:\nbefore:\n%s\nafter:\n%s", beforeMsgs, after)
	}
	if after := dumpRows(t, f.usageDB, sessionQuery); after != beforeSession {
		t.Fatalf("失败轮不得改动 R 的会话行:\nbefore:\n%s\nafter:\n%s", beforeSession, after)
	}
	codexBackfillAssertState(t, f.usageDB, 1000, "")
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB, f.rootSiblingDB)

	// 启动流程第二步（rollout 全扫）：两份 rollout 都跳过，m2 仍未入库、m1 归属
	// 不变，同目录的 J 照常入库。
	codexBackfillAssertComplete(t, "失败后的启动全扫", codexBackfillScan(f.deps, f.usageDB, nil))
	codexBackfillAssertMessageAbsent(t, f.usageDB, codexBackfillMsgID("m2"))
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 1, "J": 1})
	if after := dumpRows(t, f.usageDB, sessionQuery); after != beforeSession {
		t.Fatalf("中间步不得改动 R 的会话行:\nbefore:\n%s\nafter:\n%s", beforeSession, after)
	}
	if codexBackfillIdentityAvailable(f.rolloutR) {
		// 两份 R rollout 都被跳过且不留门记录；J 被实际读取并写门记录。
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutR, false)
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutROld, false)
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutJ, true)
	}

	// 恢复轮：被破坏的第二个已见库还原，点查成功，R 胜出根目录库（库新鲜度最高），
	// m2 以 /new 首写；游标推进到 R，已见集合纳入三库。
	restoreCodexBackfillFile(t, f.rootSiblingDB, siblingOrig)
	setCodexBackfillDBMtime(t, f.rootSiblingDB, time.Now().Add(-3*time.Hour))
	codexBackfillAssertComplete(t, "恢复轮", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	if title, src := engineSessionTitle(t, f.usageDB, "R"); title != "新" || src != model.TitleSourceNative {
		t.Fatalf("恢复轮后 R 标题 = (%q,%q), want (新,native)", title, src)
	}
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 2, "J": 1})
	codexBackfillAssertState(t, f.usageDB, 2000, "R")
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB, f.rootSiblingDB, f.env.subDB)

	// 解除标记的证据：再次全扫，两份 rollout 都被实际读取而非跳过（未胜出的那份
	// 不残留标记）；消息归属仍为 /new（同 ts 保留首写）。会话目录按既有 JSONL
	// 语义变为 rollout 自带 cwd，不属本断言对象。
	scanHandler := &levelCaptureHandler{}
	codexBackfillAssertComplete(t, "解除标记后的全扫", codexBackfillScan(f.deps, f.usageDB, scanHandler))
	if codexBackfillIdentityAvailable(f.rolloutR) {
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutR, true)
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutROld, true)
		// 只有 J 门命中；两份 R rollout 都不在跳过之列。
		if n := scanHandler.gateSkippedCount(); n != 1 {
			t.Fatalf("解除标记后全扫门命中跳过数 = %d, want 1（仅 J；两份 R rollout 被实际读取）", n)
		}
	} else {
		t.Log("当前文件系统不提供可靠文件实体标识：门记录证据不可用，两份 R rollout 被读取以消息归属与门日志缺省为准")
	}
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 2, "J": 1})
}

// 已见库的增量查询成功、但 thread 等于游标（增量返回 0 行）时，它登记的那份 rollout
// 不在失败轮的任何记录中、无法登记路径；标记按 thread 登记后，启动全扫对这份未登记
// 的 rollout 在解析后按 rollout 自身声明的 session id 整文件暂缓——未入库的 m2 不会被
// 以 rollout 自带 cwd 抢先写入、m1 归属不变、J 照常、两份 R rollout 都不留门记录；
// 恢复轮点查成功取回该记录，m2 以根库 cwd /new 首写；标记解除后全扫两份 rollout 都
// 被实际读取。
func TestCodexStateDBBackfill_LookupFailureDefersUnregisteredRolloutByThreadAndRecovers(t *testing.T) {
	f := newCodexBackfillLookupFailureTwoRolloutFixtureAtCursor(t, model.SyncCursor{Value: 2000, ID: "R"})
	msgQuery := `SELECT id,session_id,ts,directory,project,total_tokens FROM messages ORDER BY id`
	sessionQuery := `SELECT id,directory,project,title,title_source FROM sessions WHERE id='R'`
	beforeMsgs := dumpRows(t, f.usageDB, msgQuery)
	beforeSession := dumpRows(t, f.usageDB, sessionQuery)

	// 失败轮：根目录库增量 0 行、第二个已见库增量 0 行且点查不可读；产出全部暂缓，
	// R 的消息、会话行与两行同步状态都不变。
	siblingOrig := f.breakRootDBAndRunFailingRound(t)
	if after := dumpRows(t, f.usageDB, msgQuery); after != beforeMsgs {
		t.Fatalf("失败轮不得改动 R 的消息:\nbefore:\n%s\nafter:\n%s", beforeMsgs, after)
	}
	if after := dumpRows(t, f.usageDB, sessionQuery); after != beforeSession {
		t.Fatalf("失败轮不得改动 R 的会话行:\nbefore:\n%s\nafter:\n%s", beforeSession, after)
	}
	codexBackfillAssertState(t, f.usageDB, 2000, "R")
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB, f.rootSiblingDB)

	// 启动流程第二步（rollout 全扫）：根目录库登记的那份路径不在索引中，解析后按
	// 所属 thread 整文件暂缓；补扫库登记的那份按路径跳过。m2 仍未入库、m1 归属不变，
	// 同目录的 J 照常入库。
	codexBackfillAssertComplete(t, "失败后的启动全扫", codexBackfillScan(f.deps, f.usageDB, nil))
	codexBackfillAssertMessageAbsent(t, f.usageDB, codexBackfillMsgID("m2"))
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 1, "J": 1})
	if after := dumpRows(t, f.usageDB, sessionQuery); after != beforeSession {
		t.Fatalf("中间步不得改动 R 的会话行:\nbefore:\n%s\nafter:\n%s", beforeSession, after)
	}
	if codexBackfillIdentityAvailable(f.rolloutR) {
		// 两份 R rollout 都被跳过且不留门记录；J 被实际读取并写门记录。
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutR, false)
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutROld, false)
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutJ, true)
	}

	// 恢复轮：被破坏的第二个已见库还原，点查成功取回根目录库登记的记录，R 胜出根
	// 目录库（库新鲜度最高），m2 以 /new 首写；游标不变（已在 R 上），已见集合纳入三库。
	restoreCodexBackfillFile(t, f.rootSiblingDB, siblingOrig)
	setCodexBackfillDBMtime(t, f.rootSiblingDB, time.Now().Add(-3*time.Hour))
	codexBackfillAssertComplete(t, "恢复轮", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	if title, src := engineSessionTitle(t, f.usageDB, "R"); title != "新" || src != model.TitleSourceNative {
		t.Fatalf("恢复轮后 R 标题 = (%q,%q), want (新,native)", title, src)
	}
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 2, "J": 1})
	codexBackfillAssertState(t, f.usageDB, 2000, "R")
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB, f.rootSiblingDB, f.env.subDB)

	// 解除标记的证据：再次全扫，两份 rollout 都被实际读取而非跳过；消息归属仍为
	// /new（同 ts 保留首写）。会话目录按既有 JSONL 语义变为 rollout 自带 cwd，不属
	// 本断言对象。
	scanHandler := &levelCaptureHandler{}
	codexBackfillAssertComplete(t, "解除标记后的全扫", codexBackfillScan(f.deps, f.usageDB, scanHandler))
	if codexBackfillIdentityAvailable(f.rolloutR) {
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutR, true)
		codexBackfillAssertScanLog(t, f.usageDB, f.rolloutROld, true)
		// 只有 J 门命中；两份 R rollout 都不在跳过之列。
		if n := scanHandler.gateSkippedCount(); n != 1 {
			t.Fatalf("解除标记后全扫门命中跳过数 = %d, want 1（仅 J；两份 R rollout 被实际读取）", n)
		}
	} else {
		t.Log("当前文件系统不提供可靠文件实体标识：门记录证据不可用，两份 R rollout 被读取以消息归属与门日志缺省为准")
	}
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 2, "J": 1})
}

// 待校验标记的退出条件「来源库消失」：失败轮后把子目录库移走（rollout 仍在），
// 下一次增量成功发现（结果不含子目录库）即解除标记，随后的全扫按 rollout 自带
// cwd 采到 m2；对照：该次发现失败（根目录库也不可读）则标记保留，全扫仍跳过。
func TestCodexStateDBBackfill_LookupFailureMarkClearsWhenSourceDBDisappears(t *testing.T) {
	t.Run("successful discovery clears the mark", func(t *testing.T) {
		f := newCodexBackfillLookupFailureFixture(t)
		rootOrig := f.breakRootDBAndRunFailingRound(t)

		// 失败轮后把子目录库移走（R 的 rollout 仍在磁盘上），根目录库恢复可读。
		moveCodexBackfillFileAway(t, f.env.subDB)
		restoreCodexBackfillFile(t, f.env.rootDB, rootOrig)
		setCodexBackfillDBMtime(t, f.env.rootDB, time.Now().Add(-time.Hour))
		// 成功发现：触发登记的来源库已不在发现结果中，标记解除；集合收敛为只剩根目录库。
		codexBackfillAssertComplete(t, "来源库消失后的增量", codexBackfillIncremental(f.deps, f.usageDB, nil))
		codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB)
		codexBackfillAssertState(t, f.usageDB, 2000, "R")
		codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")

		// 后续全扫保留根库写入的消息归属。
		codexBackfillAssertComplete(t, "标记解除后的全扫", codexBackfillScan(f.deps, f.usageDB, nil))
		codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
		codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
		codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 2, "J": 1})
	})

	t.Run("failed discovery keeps the mark", func(t *testing.T) {
		f := newCodexBackfillLookupFailureFixture(t)
		f.breakRootDBAndRunFailingRound(t)
		moveCodexBackfillFileAway(t, f.env.subDB)
		// 根目录库也不可读：本轮唯一发现的库查询失败，来源状态不明，标记保留。
		codexBackfillAssertFailed(t, "发现失败的增量", codexBackfillIncremental(f.deps, f.usageDB, nil))
		codexBackfillAssertState(t, f.usageDB, 2000, "R")
		codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB)

		codexBackfillAssertComplete(t, "标记保留期间的全扫", codexBackfillScan(f.deps, f.usageDB, nil))
		codexBackfillAssertMessageAbsent(t, f.usageDB, codexBackfillMsgID("m2"))
		codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m1"), "/new")
		codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 1, "J": 1})
	})
}

// ===== 唯一子目录库消失与放回 =====

// codexBackfillOnlySubdirFixture：只有 <state_dir>/sqlite/state_5.sqlite（含一条
// 独有 thread S），已跑到已见集合为 [子目录库]、游标 {1000,S}；另备一条更早于
// 游标的独有 thread S-old 的 rollout，供放回时写入同名库。
type codexBackfillOnlySubdirFixture struct {
	env         codexBackfillEnv
	deps        *Deps
	usageDB     *db.DB
	rolloutSOld string
}

func newCodexBackfillOnlySubdirFixture(t *testing.T) *codexBackfillOnlySubdirFixture {
	t.Helper()
	env := newCodexBackfillEnv(t)
	f := &codexBackfillOnlySubdirFixture{env: env, rolloutSOld: env.rolloutPath("S-old")}
	started := time.Date(2026, 7, 8, 3, 0, 0, 0, time.UTC)
	for _, id := range []string{"S", "S-old"} {
		writeCodexBackfillRollout(t, env.rolloutPath(id), id, "/tmp/b", "gpt-5.4", started,
			[]codexBackfillRolloutMsg{{id: "msg-" + id, totalTokens: 120, at: started}})
	}
	createCodexBackfillStateDB(t, env.subDB, []codexBackfillThread{{
		id: "S", rolloutPath: env.rolloutPath("S"), cwd: "/tmp/b", title: "独有 S", updatedAtMS: codexBackfillMS(1000),
	}})
	setCodexBackfillDBMtime(t, env.subDB, time.Now().Add(-2*time.Hour))

	f.deps = env.deps()
	f.usageDB = openCodexBackfillUsageDB(t)
	codexBackfillAssertComplete(t, "前置首轮", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertState(t, f.usageDB, 1000, "S")
	codexBackfillAssertSeen(t, f.usageDB, env.subDB)
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"S": 1})
	return f
}

// returnSubdirDBWithStaleThread 把移走的同名库放回并追加一条独有 thread S-old
// （updated_at_ms 早于全局游标），库新鲜度仍为旧时间戳。
func (f *codexBackfillOnlySubdirFixture) returnSubdirDBWithStaleThread(t *testing.T, moved string) {
	t.Helper()
	moveCodexBackfillFileBack(t, moved, f.env.subDB)
	createCodexBackfillStateDB(t, f.env.subDB, []codexBackfillThread{{
		id: "S-old", rolloutPath: f.rolloutSOld, cwd: "/tmp/b", title: "独有 S-old", updatedAtMS: codexBackfillMS(500),
	}})
	setCodexBackfillDBMtime(t, f.env.subDB, time.Now().Add(-2*time.Hour))
}

// 唯一子目录库移走后增量轮把已见集合写成 "[]"（而非保持旧集合），全局游标不变；
// 同名库带旧时间戳放回后被当作新见库补扫（早于游标的独有 thread 入库），集合
// 回到 [子目录库]。对照：若移走时 cursor_id 保持旧集合（模拟未写 "[]"），放回
// 后被游标跳过不补扫——锁定 "[]" 与无记录/旧集合的区分是必要的。
func TestCodexStateDBBackfill_OnlySubdirDBRemovedAndRestored(t *testing.T) {
	t.Run("removal persists empty set and return is backfilled", func(t *testing.T) {
		f := newCodexBackfillOnlySubdirFixture(t)
		moved := moveCodexBackfillFileAway(t, f.env.subDB)

		codexBackfillAssertComplete(t, "唯一库移走后", codexBackfillIncremental(f.deps, f.usageDB, nil))
		codexBackfillAssertSeen(t, f.usageDB)
		codexBackfillAssertState(t, f.usageDB, 1000, "S")
		codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"S": 1})

		f.returnSubdirDBWithStaleThread(t, moved)
		handler := &levelCaptureHandler{}
		codexBackfillAssertComplete(t, "同名库放回后", codexBackfillIncremental(f.deps, f.usageDB, handler))
		codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"S": 1, "S-old": 1})
		if n := handler.backfilledDBCount(f.env.subDB); n != 1 {
			t.Fatalf("放回的库应被当作新见库补扫, 补扫次数 = %d, want 1", n)
		}
		codexBackfillAssertSeen(t, f.usageDB, f.env.subDB)
		codexBackfillAssertState(t, f.usageDB, 1000, "S")
	})

	t.Run("stale seen set makes returned DB skip backfill", func(t *testing.T) {
		f := newCodexBackfillOnlySubdirFixture(t)
		moved := moveCodexBackfillFileAway(t, f.env.subDB)
		codexBackfillAssertComplete(t, "唯一库移走后", codexBackfillIncremental(f.deps, f.usageDB, nil))
		// 对照前提：移走轮确实写了 "[]"。
		codexBackfillAssertSeen(t, f.usageDB)

		// 模拟移走时未写 "[]"：把 cursor_id 手工保持为旧集合再放回。
		if _, err := f.usageDB.Exec(
			`UPDATE sync_state SET cursor_id=? WHERE client='codex' AND source=?`,
			codexBackfillEncodeSeenSet(t, f.env.subDB), collector.SyncSourceCodexStateDBs); err != nil {
			t.Fatal(err)
		}
		f.returnSubdirDBWithStaleThread(t, moved)
		handler := &levelCaptureHandler{}
		codexBackfillAssertComplete(t, "旧集合下放回", codexBackfillIncremental(f.deps, f.usageDB, handler))
		// 被当作已见库走增量查询：早于游标的 S-old 被游标跳过，不补扫。
		codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"S": 1})
		if n := handler.backfilledDBCount(f.env.subDB); n != 0 {
			t.Fatalf("旧集合下放回应被游标跳过, 补扫次数 = %d, want 0", n)
		}
		codexBackfillAssertSeen(t, f.usageDB, f.env.subDB)
		codexBackfillAssertState(t, f.usageDB, 1000, "S")

		// 正向对照：同一布局下把集合改为 "[]"，放回的库即被补扫。
		if _, err := f.usageDB.Exec(
			`UPDATE sync_state SET cursor_id='[]' WHERE client='codex' AND source=?`,
			collector.SyncSourceCodexStateDBs); err != nil {
			t.Fatal(err)
		}
		handler = &levelCaptureHandler{}
		codexBackfillAssertComplete(t, "空集合下放回", codexBackfillIncremental(f.deps, f.usageDB, handler))
		codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"S": 1, "S-old": 1})
		if n := handler.backfilledDBCount(f.env.subDB); n != 1 {
			t.Fatalf("空集合下放回的库应被补扫, 补扫次数 = %d, want 1", n)
		}
		codexBackfillAssertSeen(t, f.usageDB, f.env.subDB)
	})
}

func TestCodexStateDBBackfill_SourceDBNoLongerContainsMarkedThread(t *testing.T) {
	f := newCodexBackfillLookupFailureFixtureAtCursor(t, model.SyncCursor{Value: 1000})
	orig := f.breakRootDBAndRunFailingRound(t)
	restoreCodexBackfillFile(t, f.env.rootDB, orig)
	moveCodexBackfillFileAway(t, f.env.subDB)
	createCodexBackfillStateDB(t, f.env.subDB, nil)

	pathP := f.env.rolloutPath("P")
	writeCodexBackfillRollout(t, pathP, "P", "/jsonl", "gpt-5.4", codexBackfillLookupFailureStarted,
		[]codexBackfillRolloutMsg{{id: "msg-p", totalTokens: 120, at: codexBackfillLookupFailureStarted}})
	createCodexBackfillStateDB(t, f.env.rootDB, []codexBackfillThread{{
		id: "P", rolloutPath: pathP, cwd: "/later", updatedAtMS: codexBackfillMS(4000),
	}})
	codexBackfillAssertMessageAbsent(t, f.usageDB, codexBackfillMsgID("m2"))
	codexBackfillAssertComplete(t, "有效来源库已无 R", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"R": 2, "P": 1})
	codexBackfillAssertState(t, f.usageDB, 4000, "P")
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB, f.env.subDB)

	started := codexBackfillLookupFailureStarted
	writeCodexBackfillRollout(t, f.rolloutR, "R", "/jsonl", "gpt-5.4", started, []codexBackfillRolloutMsg{
		{id: "m1", totalTokens: 120, at: started},
		{id: "m2", totalTokens: 120, at: started.Add(5 * time.Minute)},
		{id: "m3", totalTokens: 120, at: started.Add(10 * time.Minute)},
	})
	codexBackfillAssertComplete(t, "标记解除后的 ChangedFile",
		codexBackfillRun(f.deps, f.usageDB, nil, collector.CollectRequest{ChangedFile: f.rolloutR}))
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m3"), "/jsonl")
	codexBackfillAssertMessageDirectory(t, f.usageDB, codexBackfillMsgID("m2"), "/new")
	codexBackfillAssertState(t, f.usageDB, 4000, "P")
}

func TestCodexStateDBBackfill_MarkedThreadRecoveryAtCursor(t *testing.T) {
	for _, tc := range []struct {
		name           string
		keepRootThread bool
	}{
		{"seen root still has R", true},
		{"all state DBs have removed R", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexBackfillLookupFailureFixtureAtCursor(t, model.SyncCursor{Value: 2000, ID: "R"})
			orig := f.breakRootDBAndRunFailingRound(t)
			moveCodexBackfillFileAway(t, f.env.subDB)
			createCodexBackfillStateDB(t, f.env.subDB, nil)
			if tc.keepRootThread {
				restoreCodexBackfillFile(t, f.env.rootDB, orig)
			} else {
				moveCodexBackfillFileAway(t, f.env.rootDB)
				createCodexBackfillStateDB(t, f.env.rootDB, nil)
			}
			id := codexBackfillMsgID("m2")
			codexBackfillAssertMessageAbsent(t, f.usageDB, id)
			codexBackfillAssertComplete(t, "游标处的恢复轮", codexBackfillIncremental(f.deps, f.usageDB, nil))
			codexBackfillAssertState(t, f.usageDB, 2000, "R")
			codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB, f.env.subDB)

			wantDirectory := "/jsonl"
			if tc.keepRootThread {
				wantDirectory = "/new"
				codexBackfillAssertMessageDirectory(t, f.usageDB, id, wantDirectory)
			} else {
				codexBackfillAssertMessageAbsent(t, f.usageDB, id)
			}
			codexBackfillAssertComplete(t, "恢复后的全扫", codexBackfillScan(f.deps, f.usageDB, nil))
			codexBackfillAssertMessageDirectory(t, f.usageDB, id, wantDirectory)
		})
	}
}

func TestCodexStateDBBackfill_DanglingRootAliasClearsSeenSet(t *testing.T) {
	f := newCodexBackfillOnlySubdirFixture(t)
	if err := os.Symlink(f.env.subDB, f.env.rootDB); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	codexBackfillAssertComplete(t, "链接与目标都存在", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB)
	moved := moveCodexBackfillFileAway(t, f.env.subDB)

	codexBackfillAssertComplete(t, "只剩悬空链接", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertSeen(t, f.usageDB)
	codexBackfillAssertState(t, f.usageDB, 1000, "S")

	f.returnSubdirDBWithStaleThread(t, moved)
	codexBackfillAssertComplete(t, "链接目标重现", codexBackfillIncremental(f.deps, f.usageDB, nil))
	codexBackfillAssertSeen(t, f.usageDB, f.env.rootDB)
	codexBackfillAssertState(t, f.usageDB, 1000, "S")
	codexBackfillAssertMessagesBySession(t, f.usageDB, map[string]int64{"S": 1, "S-old": 1})
}
