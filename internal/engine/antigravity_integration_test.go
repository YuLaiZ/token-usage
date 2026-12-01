package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// Antigravity 采集器的 engine 装配与落库集成测试：真实 AntigravityCollector 经
// NewDeps → RunCollect → persistClientBatch 链路写入临时 usage.db，直接用 SQL
// 断言 messages/sessions/collection_errors 的最终形态。夹具（agyEI 前缀）在本
// 文件内自包含，全部数据位于 t.TempDir()，绝不触碰真实用户目录。

const (
	agyEIDay1 = "2026-11-27"
	agyEIDay2 = "2026-11-28"
)

// agyEIEnv 一个测试环境的目录布局：App/IDE 两个数据根都在临时 .gemini 下共享
// 同一份全局配置目录；CLI 端在测试中不使用，指向不存在的子目录（显式赋值、
// 绝不留空，避免回退到真实主目录）。
type agyEIEnv struct {
	Tmp       string
	AppRoot   string
	CLIRoot   string
	IDERoot   string
	ConfigDir string
}

func agyEINewEnv(t *testing.T) *agyEIEnv {
	t.Helper()
	tmp := t.TempDir()
	gemini := filepath.Join(tmp, ".gemini")
	env := &agyEIEnv{
		Tmp:       tmp,
		AppRoot:   filepath.Join(gemini, "antigravity"),
		CLIRoot:   filepath.Join(gemini, "unused-cli"),
		IDERoot:   filepath.Join(gemini, "antigravity-ide"),
		ConfigDir: filepath.Join(gemini, "config"),
	}
	// config/projects 必须存在：采集器在数据根旁找不到 projects 时会回退读
	// 真实主目录，测试必须避免。projects 可为空目录。
	if err := os.MkdirAll(filepath.Join(env.ConfigDir, "projects"), 0o755); err != nil {
		t.Fatalf("mkdir config/projects: %v", err)
	}
	return env
}

// Config 构造仅启用 antigravity 的配置，三端路径全部显式指向临时目录。
func (env *agyEIEnv) Config() *config.Config {
	return &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true, Paths: map[string]string{
			"app_dir": env.AppRoot,
			"cli_dir": env.CLIRoot,
			"ide_dir": env.IDERoot,
		}},
	}}
}

// agyEITs 返回第 day 天（1 → agyEIDay1）08:00 加 offsetSec 后的时刻，
// 分别为轨迹 created_at 用的 RFC3339 串与毫秒值。
func agyEITs(day, offsetSec int) (string, int64) {
	tm := time.Date(2026, 11, 26+day, 8, 0, 0, 0, time.Local).
		Add(time.Duration(offsetSec) * time.Second)
	return tm.Format(time.RFC3339), tm.UnixMilli()
}

// agyEILine 把字段编码为一行 JSON 轨迹文本。
func agyEILine(t *testing.T, fields map[string]any) string {
	t.Helper()
	b, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("构造轨迹行失败: %v", err)
	}
	return string(b)
}

// agyEIUserLine 构造一条用户提问行（标题兜底的来源）。
func agyEIUserLine(t *testing.T, step int, ts, text string) string {
	t.Helper()
	return agyEILine(t, map[string]any{
		"step_index":   step,
		"source":       "user",
		"type":         "USER_INPUT",
		"status":       "DONE",
		"created_at":   ts,
		"content":      text,
		"total_tokens": 0,
	})
}

// agyEIPlanLine 构造一条已定稿（DONE）的模型请求行。
func agyEIPlanLine(t *testing.T, step int, ts, model string, in, out, total int64) string {
	t.Helper()
	return agyEILine(t, map[string]any{
		"step_index":         step,
		"source":             "planner",
		"type":               "PLANNER_RESPONSE",
		"status":             "DONE",
		"created_at":         ts,
		"model":              model,
		"input_tokens":       in,
		"output_tokens":      out,
		"cache_read_tokens":  int64(0),
		"cache_write_tokens": int64(0),
		"total_tokens":       total,
	})
}

// agyEIWriteTranscript 把多行文本写成标准 JSONL 轨迹（行间 \n、行尾 \n）。
func agyEIWriteTranscript(t *testing.T, root, id string, lines []string) {
	t.Helper()
	path := filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
}

// agyEISummaryRow 会话摘要库一行的测试字段。
type agyEISummaryRow struct {
	ID            string
	Title         string
	WorkspaceURIs string
	ProjectID     string
	ParentID      string
	NestingDepth  int
}

// agyEISummariesSchema 会话摘要库建表语句，对齐客户端落盘形态（含全部列）。
const agyEISummariesSchema = `CREATE TABLE conversation_summaries (
  conversation_id text, title text NOT NULL DEFAULT "", preview text NOT NULL DEFAULT "",
  step_count integer NOT NULL DEFAULT 0, last_modified_time datetime NOT NULL, workspace_uris text NOT NULL,
  status text NOT NULL DEFAULT "", source text NOT NULL DEFAULT "", project_id text NOT NULL DEFAULT "",
  agent_name text NOT NULL DEFAULT "", parent_conversation_id text NOT NULL DEFAULT "",
  nesting_depth integer NOT NULL DEFAULT 0, last_user_input_time datetime NOT NULL)`

// agyEIOpenSummaryDB 打开根下会话摘要库的独立连接（用完即关，不留句柄）。
func agyEIOpenSummaryDB(t *testing.T, root string) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatalf("open summaries db: %v", err)
	}
	return conn
}

// agyEISeedSummaries 在根下建会话摘要库并写入若干行。
func agyEISeedSummaries(t *testing.T, root string, rows []agyEISummaryRow) {
	t.Helper()
	conn := agyEIOpenSummaryDB(t, root)
	defer conn.Close()
	if _, err := conn.Exec(agyEISummariesSchema); err != nil {
		t.Fatalf("create summaries db: %v", err)
	}
	for _, r := range rows {
		_, err := conn.Exec(`INSERT INTO conversation_summaries
			(conversation_id, title, preview, workspace_uris, project_id, agent_name, parent_conversation_id, nesting_depth, last_modified_time, last_user_input_time)
			VALUES (?, ?, '', ?, ?, '', ?, ?, datetime('now'), datetime('now'))`,
			r.ID, r.Title, r.WorkspaceURIs, r.ProjectID, r.ParentID, r.NestingDepth)
		if err != nil {
			t.Fatalf("insert summary %s: %v", r.ID, err)
		}
	}
}

// agyEIRebuildSummaries 删除旧文件后重建根下摘要库，保证库内容被整体替换，
// 不依赖旧文件的形态与历史状态。
func agyEIRebuildSummaries(t *testing.T, root string, rows []agyEISummaryRow) {
	t.Helper()
	agyEIRemoveSummariesDB(t, root)
	agyEISeedSummaries(t, root, rows)
}

// agyEISeedAnnotation 在根下写会话注解文件（用户侧重命名的标题）。
func agyEISeedAnnotation(t *testing.T, root, id, title string) {
	t.Helper()
	path := filepath.Join(root, "annotations", id+".pbtxt")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir annotations: %v", err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("title: %q\n", title)), 0o644); err != nil {
		t.Fatalf("write annotation: %v", err)
	}
}

// agyEIClobberSummariesDB 把根下摘要库覆写为垃圾字节（模拟库损坏），并清理
// 可能残留的附属文件。
func agyEIClobberSummariesDB(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "conversation_summaries.db")
	if err := os.WriteFile(path, []byte("this is not a sqlite database"), 0o644); err != nil {
		t.Fatalf("clobber summaries db: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatalf("清理 %s 失败: %v", suffix, err)
		}
	}
}

// agyEIRemoveSummariesDB 删除根下摘要库及其附属文件（故障恢复）。
func agyEIRemoveSummariesDB(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "conversation_summaries.db")
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s: %v", p, err)
		}
	}
}

// agyEIOpenUsageDB 打开临时 usage.db（进程内独立临时目录，与环境目录隔离）。
func agyEIOpenUsageDB(t *testing.T) *db.DB {
	t.Helper()
	usageDB, err := db.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { usageDB.Close() })
	return usageDB
}

// agyEIRunCollect 走真实 RunCollect 采集 antigravity 并校验结果完整。
func agyEIRunCollect(t *testing.T, deps *Deps, usageDB *db.DB, dates []string) Result {
	t.Helper()
	res := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient, Dates: dates}, true, false)
	if !res.Matched {
		t.Fatalf("RunCollect 未匹配到已注册的 antigravity 采集器")
	}
	if err := ValidateResult("antigravity", res); err != nil {
		t.Fatalf("RunCollect(dates=%v): %v", dates, err)
	}
	return res
}

func agyEIMsgCount(t *testing.T, usageDB *db.DB, client string) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(`SELECT COUNT(*) FROM messages WHERE client = ?`, client).Scan(&n); err != nil {
		t.Fatalf("count messages %s: %v", client, err)
	}
	return n
}

func agyEISessionCount(t *testing.T, usageDB *db.DB, client string) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(`SELECT COUNT(*) FROM sessions WHERE client = ?`, client).Scan(&n); err != nil {
		t.Fatalf("count sessions %s: %v", client, err)
	}
	return n
}

func agyEISessionMsgCount(t *testing.T, usageDB *db.DB, sessionID string) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&n); err != nil {
		t.Fatalf("count messages of %s: %v", sessionID, err)
	}
	return n
}

func agyEITotalMessages(t *testing.T, usageDB *db.DB) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil {
		t.Fatalf("count all messages: %v", err)
	}
	return n
}

// agyEIMsgSnapshot 返回某 client 全部消息的稳定内容指纹（按 id 排序的
// id|input|fresh|total 串），用于幂等断言。
func agyEIMsgSnapshot(t *testing.T, usageDB *db.DB, client string) string {
	t.Helper()
	rows, err := usageDB.Query(
		`SELECT id, input_tokens, fresh_input_tokens, total_tokens FROM messages
		 WHERE client = ? ORDER BY id`, client)
	if err != nil {
		t.Fatalf("query messages: %v", err)
	}
	defer rows.Close()
	var sb strings.Builder
	for rows.Next() {
		var id string
		var in, fresh, total int64
		if err := rows.Scan(&id, &in, &fresh, &total); err != nil {
			t.Fatalf("scan message: %v", err)
		}
		fmt.Fprintf(&sb, "%s|%d|%d|%d\n", id, in, fresh, total)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate messages: %v", err)
	}
	return sb.String()
}

func agyEISessionField(t *testing.T, usageDB *db.DB, client, id, column string) string {
	t.Helper()
	var v string
	if err := usageDB.QueryRow(
		fmt.Sprintf(`SELECT %s FROM sessions WHERE client = ? AND id = ?`, column),
		client, id).Scan(&v); err != nil {
		t.Fatalf("query sessions.%s of %s/%s: %v", column, client, id, err)
	}
	return v
}

// agyEIUnresolvedErrorCount 统计 antigravity 来源、尚未结案的采集错误数。
func agyEIUnresolvedErrorCount(t *testing.T, usageDB *db.DB) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM collection_errors WHERE source = 'antigravity' AND error_type = 'error' AND resolved = 0`).Scan(&n); err != nil {
		t.Fatalf("count unresolved errors: %v", err)
	}
	return n
}

// 基础落库与幂等：2 条 PR 落到 Antigravity App，provider/token/会话元数据正确；
// 同一 Deps（采集器缓存命中）与换新 Deps 重采均不改变消息数与内容。
func TestAntigravityIntegration_BasicPersistAndIdempotency(t *testing.T) {
	env := agyEINewEnv(t)
	ts0, ms0 := agyEITs(1, 0)
	ts1, _ := agyEITs(1, 10)
	ts2, ms2 := agyEITs(1, 20)
	agyEIWriteTranscript(t, env.AppRoot, "sess-basic", []string{
		agyEIUserLine(t, 0, ts0, "帮我看看今天的用量"),
		agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100),
		agyEIPlanLine(t, 2, ts2, "gemini-3-pro", 2000, 200, 2200),
	})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	run := func(d *Deps) {
		t.Helper()
		agyEIRunCollect(t, d, usageDB, nil)
	}

	run(deps)
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("App messages = %d, want 2", got)
	}
	var providers int
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE client = ? AND provider <> 'Google'`,
		model.ClientAntigravityApp).Scan(&providers); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if providers != 0 {
		t.Fatalf("非 Google provider 行 = %d, want 0", providers)
	}
	var badFresh int
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE client = ? AND fresh_input_tokens <> input_tokens`,
		model.ClientAntigravityApp).Scan(&badFresh); err != nil {
		t.Fatalf("count fresh mismatch: %v", err)
	}
	if badFresh != 0 {
		t.Fatalf("fresh_input_tokens != input_tokens 的行 = %d, want 0", badFresh)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1", got)
	}
	if got := agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-basic", "title"); got != "帮我看看今天的用量" {
		t.Fatalf("session title = %q, want 轨迹首条提问", got)
	}
	var firstTS, lastTS int64
	if err := usageDB.QueryRow(
		`SELECT first_ts, last_ts FROM sessions WHERE client = ? AND id = ?`,
		model.ClientAntigravityApp, "sess-basic").Scan(&firstTS, &lastTS); err != nil {
		t.Fatalf("query session ts: %v", err)
	}
	if firstTS != ms0 || lastTS != ms2 {
		t.Fatalf("session ts = (%d, %d), want (%d, %d)", firstTS, lastTS, ms0, ms2)
	}

	snapshot := agyEIMsgSnapshot(t, usageDB, model.ClientAntigravityApp)

	// 同一 Deps 二次采集：采集器缓存命中，结果必须逐字段一致。
	run(deps)
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("second run messages = %d, want 2（缓存命中不重复写）", got)
	}
	if got := agyEIMsgSnapshot(t, usageDB, model.ClientAntigravityApp); got != snapshot {
		t.Fatalf("second run changed content:\n%s\nwant:\n%s", got, snapshot)
	}

	// 换新 Deps（全新缓存）再采：仍幂等。
	run(NewDeps(env.Config()))
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("third run messages = %d, want 2", got)
	}
	if got := agyEIMsgSnapshot(t, usageDB, model.ClientAntigravityApp); got != snapshot {
		t.Fatalf("third run changed content:\n%s\nwant:\n%s", got, snapshot)
	}
}

// 跨端续写迁移·全量轮：IDE 端的同 id 会话副本步数更多、成为唯一赢家，App 端
// 旧副本的消息与会话行在同一写事务内收敛删除，总计不双计。
func TestAntigravityIntegration_FullRoundCrossDeviceMigration(t *testing.T) {
	env := agyEINewEnv(t)
	ts1, _ := agyEITs(1, 0)
	ts2, _ := agyEITs(1, 10)
	ts3, _ := agyEITs(2, 0)
	ts4, _ := agyEITs(2, 10)
	plan := func(t *testing.T, step int, ts string) string {
		t.Helper()
		return agyEIPlanLine(t, step, ts, "gemini-3-pro", 1000, 100, 1100)
	}
	agyEIWriteTranscript(t, env.AppRoot, "sess-mig", []string{
		agyEIUserLine(t, 0, ts1, "App 端开始"),
		plan(t, 1, ts1),
		plan(t, 2, ts2),
	})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("round1 App messages = %d, want 2", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("round1 App sessions = %d, want 1", got)
	}

	// IDE 端续写出同 id 会话的完整轨迹（m1..m4）。
	agyEIWriteTranscript(t, env.IDERoot, "sess-mig", []string{
		agyEIUserLine(t, 0, ts1, "App 端开始"),
		plan(t, 1, ts1),
		plan(t, 2, ts2),
		plan(t, 3, ts3),
		plan(t, 4, ts4),
	})
	agyEIRunCollect(t, deps, usageDB, nil)

	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityIDE); got != 4 {
		t.Fatalf("round2 IDE messages = %d, want 4", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityIDE); got != 1 {
		t.Fatalf("round2 IDE sessions = %d, want 1", got)
	}
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("round2 App messages = %d, want 0（旧端同 id 行收敛删除）", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("round2 App sessions = %d, want 0", got)
	}
	if got := agyEITotalMessages(t, usageDB); got != 4 {
		t.Fatalf("total messages = %d, want 4（不双计）", got)
	}
}

// 跨端续写迁移·按日轮：按日轮只收敛本轮目标内的消息 id；不在目标内的其他
// 日期旧行保留（按日补采不得删除其他日期数据，否则跨端会话的历史凭空消失），
// 待下一次全量轮收敛。旧端会话行因仍被其日期的消息引用而保留。
func TestAntigravityIntegration_DateRoundCrossDeviceMigration(t *testing.T) {
	env := agyEINewEnv(t)
	ts1, _ := agyEITs(1, 0)
	ts2, _ := agyEITs(1, 10)
	ts3, _ := agyEITs(2, 0)
	ts4, _ := agyEITs(2, 10)
	plan := func(t *testing.T, step int, ts string) string {
		t.Helper()
		return agyEIPlanLine(t, step, ts, "gemini-3-pro", 1000, 100, 1100)
	}
	agyEIWriteTranscript(t, env.AppRoot, "sess-mig", []string{
		agyEIUserLine(t, 0, ts1, "App 端开始"),
		plan(t, 1, ts1),
		plan(t, 2, ts2),
	})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)

	agyEIWriteTranscript(t, env.IDERoot, "sess-mig", []string{
		agyEIUserLine(t, 0, ts1, "App 端开始"),
		plan(t, 1, ts1),
		plan(t, 2, ts2),
		plan(t, 3, ts3),
		plan(t, 4, ts4),
	})
	agyEIRunCollect(t, deps, usageDB, []string{agyEIDay2})

	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityIDE); got != 2 {
		t.Fatalf("IDE messages = %d, want 2（仅 d2 的 step3/4）", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityIDE); got != 1 {
		t.Fatalf("IDE sessions = %d, want 1", got)
	}
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("App messages = %d, want 2（目标外的 d1 旧行保留，不随按日轮删除）", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1（仍有 d1 消息引用，保留）", got)
	}
	if got := agyEITotalMessages(t, usageDB); got != 4 {
		t.Fatalf("total messages = %d, want 4", got)
	}

	// 后续全量轮把剩余日期一并收敛到 IDE。
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityIDE); got != 4 {
		t.Fatalf("full round IDE messages = %d, want 4", got)
	}
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("full round App messages = %d, want 0", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("full round App sessions = %d, want 0", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityIDE); got != 1 {
		t.Fatalf("full round IDE sessions = %d, want 1", got)
	}
}

// 摘要库故障冻结与自动结案：App 根摘要库损坏时，同会话在所有根的副本都冻结
// （错误登记后 resolved=0）；故障恢复后的无日期全量轮把会话归回 App 并按固定
// 前缀结案先前错误；恢复后的有日期轮不结案。
func TestAntigravityIntegration_SummaryDBFailureFreezeAndResolve(t *testing.T) {
	env := agyEINewEnv(t)
	ts1, _ := agyEITs(1, 0)
	ts2, _ := agyEITs(1, 10)
	tsOther, _ := agyEITs(2, 0)
	agyEIWriteTranscript(t, env.AppRoot, "sess-x", []string{
		agyEIUserLine(t, 0, ts1, "故障冻结场景"),
		agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100),
		agyEIPlanLine(t, 2, ts2, "gemini-3-pro", 2000, 200, 2200),
	})
	// IDE 根的同会话旧副本（步数少，正常轮下 App 是赢家）。
	agyEIWriteTranscript(t, env.IDERoot, "sess-x", []string{
		agyEIUserLine(t, 0, ts1, "故障冻结场景"),
		agyEIPlanLine(t, 1, tsOther, "gemini-3-pro", 1000, 100, 1100),
	})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	ctx := context.Background()

	// 阶段 A：摘要库损坏。PartialErr 轮的结果校验必然失败，这里手动断言错误
	// 形态而不走 agyEIRunCollect。
	agyEIClobberSummariesDB(t, env.AppRoot)
	res := RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if res.Err == nil {
		t.Fatalf("摘要库故障轮必须上报错误")
	}
	if got := agyEISessionMsgCount(t, usageDB, "sess-x"); got != 0 {
		t.Fatalf("frozen session messages = %d, want 0（两端副本均冻结）", got)
	}
	if got := agyEIUnresolvedErrorCount(t, usageDB); got == 0 {
		t.Fatalf("故障轮必须登记 source='antigravity' 且未结案的错误")
	}

	// 阶段 B：恢复摘要库，无日期全量轮收敛回 App 并结案先前错误。
	agyEIRemoveSummariesDB(t, env.AppRoot)
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("recovered App messages = %d, want 2", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("recovered App sessions = %d, want 1", got)
	}
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityIDE); got != 0 {
		t.Fatalf("recovered IDE messages = %d, want 0", got)
	}
	if got := agyEIUnresolvedErrorCount(t, usageDB); got != 0 {
		t.Fatalf("无日期完整成功轮后未结案错误 = %d, want 0", got)
	}

	// 阶段 C：再次故障（有日期轮登记错误）。
	agyEIClobberSummariesDB(t, env.AppRoot)
	res = RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient, Dates: []string{agyEIDay1}}, true, false)
	if res.Err == nil {
		t.Fatalf("再次故障轮必须上报错误")
	}
	unresolvedAfterC := agyEIUnresolvedErrorCount(t, usageDB)
	if unresolvedAfterC == 0 {
		t.Fatalf("按日故障轮必须登记未结案错误")
	}

	// 阶段 D：恢复后跑另一日期的成功轮——按日期结案只覆盖 d2，d1 登记的
	// 错误必须保持未结案（有日期轮不做前缀结案）。
	agyEIRemoveSummariesDB(t, env.AppRoot)
	agyEIRunCollect(t, deps, usageDB, []string{agyEIDay2})
	if got := agyEIUnresolvedErrorCount(t, usageDB); got != unresolvedAfterC {
		t.Fatalf("有日期成功轮后未结案错误 = %d, want %d（不得结案）", got, unresolvedAfterC)
	}
}

func TestAntigravityIntegration_SummaryDBAndSessionDirFailureFreeze(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("会话目录故障夹具需要创建符号链接")
	}
	env := agyEINewEnv(t)
	ts, _ := agyEITs(1, 0)
	first := agyEIPlanLine(t, 1, ts, "gemini-3-pro", 1000, 250, 1250)
	second := agyEIPlanLine(t, 2, ts, "gemini-3-pro", 2000, 250, 2250)
	agyEIWriteTranscript(t, env.AppRoot, "sess-x", []string{first, second})
	agyEIWriteTranscript(t, env.IDERoot, "sess-x", []string{first})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)

	// 会话名仍可枚举，但自指软链使目录 Stat 失败。
	sessionDir := filepath.Join(env.AppRoot, "brain", "sess-x")
	if err := os.Rename(sessionDir, filepath.Join(env.Tmp, "original-session")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sessionDir, sessionDir); err != nil {
		t.Fatal(err)
	}
	agyEIClobberSummariesDB(t, env.AppRoot)
	agyEIWriteTranscript(t, env.IDERoot, "sess-healthy", []string{first})

	res := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if res.Err == nil {
		t.Fatal("组合故障应登记为部分失败")
	}
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Errorf("App 消息数 = %d，冻结应保留已有的 2 条", got)
	}
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityIDE); got != 1 {
		t.Errorf("IDE 消息数 = %d，只应写入无关的健康会话", got)
	}
	if got := agyEISessionMsgCount(t, usageDB, "sess-healthy"); got != 1 {
		t.Errorf("健康会话消息数 = %d，期望 1", got)
	}
}

func TestAntigravityIntegration_DirectParentFallbackFreezesChild(t *testing.T) {
	env := agyEINewEnv(t)
	ts, _ := agyEITs(1, 0)
	first := agyEIPlanLine(t, 1, ts, "gemini-3-pro", 1000, 250, 1250)
	second := agyEIPlanLine(t, 2, ts, "gemini-3-pro", 2000, 250, 2250)
	agyEIWriteTranscript(t, env.AppRoot, "sess-child", []string{first})
	agyEISeedSummaries(t, env.AppRoot, []agyEISummaryRow{{ID: "sess-child", ParentID: "sess-parent"}})
	// IDE 副本续写后胜出，但直接父关系只记在 App 副本。
	agyEIWriteTranscript(t, env.IDERoot, "sess-child", []string{first, second})
	agyEIWriteTranscript(t, env.CLIRoot, "sess-parent", []string{first})
	agyEIClobberSummariesDB(t, env.CLIRoot)

	usageDB := agyEIOpenUsageDB(t)
	res := RunCollect(context.Background(), NewDeps(env.Config()), usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if res.Err == nil {
		t.Fatal("直接父会话所在根的摘要库故障应登记为部分失败")
	}
	if got := agyEISessionMsgCount(t, usageDB, "sess-child"); got != 0 {
		t.Errorf("子会话消息数 = %d，直接父会话故障时应冻结", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityIDE); got != 0 {
		t.Errorf("IDE 会话数 = %d，冻结的子会话不应建行", got)
	}
}

// 晚到摘要与用户改名：轨迹不变时标题经采集器缓存命中的元数据更新通道逐级
// 刷新（轨迹首问 → 摘要标题 → 注解改名），消息数不变。
func TestAntigravityIntegration_LateSummaryAndAnnotationTitleRefresh(t *testing.T) {
	env := agyEINewEnv(t)
	ts0, _ := agyEITs(1, 0)
	ts1, _ := agyEITs(1, 10)
	ts2, _ := agyEITs(1, 20)
	agyEIWriteTranscript(t, env.AppRoot, "sess-title", []string{
		agyEIUserLine(t, 0, ts0, "轨迹里的首条提问"),
		agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100),
		agyEIPlanLine(t, 2, ts2, "gemini-3-pro", 2000, 200, 2200),
	})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	title := func() string {
		t.Helper()
		return agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-title", "title")
	}
	count := func() int {
		t.Helper()
		return agyEIMsgCount(t, usageDB, model.ClientAntigravityApp)
	}

	agyEIRunCollect(t, deps, usageDB, nil)
	if got := title(); got != "轨迹里的首条提问" {
		t.Fatalf("round1 title = %q, want 轨迹首条提问", got)
	}

	// 补建摘要库（轨迹不变 → 缓存命中），标题走元数据更新通道刷新。
	agyEISeedSummaries(t, env.AppRoot, []agyEISummaryRow{{ID: "sess-title", Title: "From Summary"}})
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := title(); got != "From Summary" {
		t.Fatalf("round2 title = %q, want From Summary", got)
	}
	if got := count(); got != 2 {
		t.Fatalf("round2 messages = %d, want 2（标题刷新不动消息）", got)
	}

	// 用户在 UI 改名（注解），优先级最高。
	agyEISeedAnnotation(t, env.AppRoot, "sess-title", "From Annotation")
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := title(); got != "From Annotation" {
		t.Fatalf("round3 title = %q, want From Annotation", got)
	}
	if got := count(); got != 2 {
		t.Fatalf("round3 messages = %d, want 2", got)
	}
}

// 解绑工作区清空同步：摘要的工作区绑定清空后，全量轮把 sessions 与该会话
// 全部消息的 directory/project 一并清空，不得残留旧项目名。
func TestAntigravityIntegration_UnbindWorkspaceClearsAttribution(t *testing.T) {
	env := agyEINewEnv(t)
	projPath := filepath.Join(env.Tmp, "workspace with spaces", "proj")
	uri := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(projPath), "/")}
	workspaceURIs, err := json.Marshal([]string{uri.String()})
	if err != nil {
		t.Fatal(err)
	}
	ts0, _ := agyEITs(1, 0)
	ts1, _ := agyEITs(1, 10)
	agyEIWriteTranscript(t, env.AppRoot, "sess-ws", []string{
		agyEIUserLine(t, 0, ts0, "工作区归属场景"),
		agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100),
	})
	agyEISeedSummaries(t, env.AppRoot, []agyEISummaryRow{{
		ID:            "sess-ws",
		WorkspaceURIs: string(workspaceURIs),
	}})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)

	if got := agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-ws", "directory"); got != projPath {
		t.Fatalf("round1 session directory = %q, want %q", got, projPath)
	}
	if got := agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-ws", "project"); got != "proj" {
		t.Fatalf("round1 session project = %q, want proj", got)
	}
	var attributed int
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE client = ? AND session_id = ? AND directory <> '' AND project <> ''`,
		model.ClientAntigravityApp, "sess-ws").Scan(&attributed); err != nil {
		t.Fatalf("count attributed messages: %v", err)
	}
	if attributed != 1 {
		t.Fatalf("round1 attributed messages = %d, want 1", attributed)
	}

	// 轮 2：摘要改为未绑定项目（轨迹不变），归属必须两表同步清空。
	agyEIRebuildSummaries(t, env.AppRoot, []agyEISummaryRow{{ID: "sess-ws", ProjectID: "outside-of-project"}})
	agyEIRunCollect(t, deps, usageDB, nil)

	if got := agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-ws", "directory"); got != "" {
		t.Fatalf("round2 session directory = %q, want 空", got)
	}
	if got := agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-ws", "project"); got != "" {
		t.Fatalf("round2 session project = %q, want 空", got)
	}
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE client = ? AND session_id = ? AND (directory <> '' OR project <> '')`,
		model.ClientAntigravityApp, "sess-ws").Scan(&attributed); err != nil {
		t.Fatalf("count residual attribution: %v", err)
	}
	if attributed != 0 {
		t.Fatalf("round2 残留旧项目归属的消息 = %d, want 0", attributed)
	}
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("round2 messages = %d, want 1（清空归属不删消息）", got)
	}
}

// 采集后摘要库立即可写：守护采集器的只读连接必须真正释放。探针若以
// Row.Err() 收尾（成功时它不关闭底层 Rows，连接滞留在使用中），库关闭后
// 连接残留共享读锁，本用例的无 busy_timeout 写连接在默认回滚日志模式下会
// 立即报 database is locked。这里刻意不重建摘要库文件，直接在采集轮之后用
// 独立写连接改标题，再经下一轮（轨迹不变、缓存命中）确认新标题落库。
func TestAntigravityIntegration_SummaryDBWritableRightAfterCollect(t *testing.T) {
	env := agyEINewEnv(t)
	ts0, _ := agyEITs(1, 0)
	ts1, _ := agyEITs(1, 10)
	ts2, _ := agyEITs(1, 20)
	agyEIWriteTranscript(t, env.AppRoot, "sess-writable", []string{
		agyEIUserLine(t, 0, ts0, "摘要库可写性场景"),
		agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100),
		agyEIPlanLine(t, 2, ts2, "gemini-3-pro", 2000, 200, 2200),
	})
	// agyEISeedSummaries 用默认连接建库（回滚日志模式、无 busy_timeout），
	// 任何残留读锁都会让下方 UPDATE 立即失败而非静默等待。
	agyEISeedSummaries(t, env.AppRoot, []agyEISummaryRow{{ID: "sess-writable", Title: "T1"}})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("round1 messages = %d, want 2", got)
	}
	if got := agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-writable", "title"); got != "T1" {
		t.Fatalf("round1 title = %q, want T1", got)
	}

	// 不删库重建，直接写：采集轮结束后库必须立即可写。
	conn := agyEIOpenSummaryDB(t, env.AppRoot)
	defer conn.Close()
	if _, err := conn.Exec(
		`UPDATE conversation_summaries SET title = 'T2' WHERE conversation_id = 'sess-writable'`); err != nil {
		t.Fatalf("采集轮之后摘要库必须可写: %v", err)
	}

	// 轨迹不变、缓存命中的下一轮把新标题经元数据更新通道带入库。
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-writable", "title"); got != "T2" {
		t.Fatalf("round2 title = %q, want T2", got)
	}
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("round2 messages = %d, want 2", got)
	}
}

// 按日轮不建孤儿行：只采子代理当日（d2）时，父会话（消息在 d1）不得建行，
// 但子代理行的父关系必须就位；随后按日补齐父会话、再全量复核，结果与逐步
// 一致。
func TestAntigravityIntegration_DateRoundNoOrphanParentRow(t *testing.T) {
	env := agyEINewEnv(t)
	ts1, _ := agyEITs(1, 0)
	ts2, _ := agyEITs(1, 10)
	ts3, _ := agyEITs(2, 0)
	ts4, _ := agyEITs(2, 10)
	agyEIWriteTranscript(t, env.AppRoot, "sess-parent", []string{
		agyEIUserLine(t, 0, ts1, "父会话提问"),
		agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100),
		agyEIPlanLine(t, 2, ts2, "gemini-3-pro", 2000, 200, 2200),
	})
	agyEIWriteTranscript(t, env.AppRoot, "sess-child", []string{
		agyEIUserLine(t, 0, ts3, "子代理提问"),
		agyEIPlanLine(t, 1, ts3, "gemini-3-pro", 500, 50, 550),
		agyEIPlanLine(t, 2, ts4, "gemini-3-pro", 600, 60, 660),
	})
	agyEISeedSummaries(t, env.AppRoot, []agyEISummaryRow{{
		ID: "sess-child", ParentID: "sess-parent", NestingDepth: 1,
	}})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	appSessionExists := func(id string) int {
		t.Helper()
		var n int
		if err := usageDB.QueryRow(
			`SELECT COUNT(*) FROM sessions WHERE client = ? AND id = ?`,
			model.ClientAntigravityApp, id).Scan(&n); err != nil {
			t.Fatalf("count session %s: %v", id, err)
		}
		return n
	}
	childParent := func() string {
		t.Helper()
		return agyEISessionField(t, usageDB, model.ClientAntigravityApp, "sess-child", "agent_parent_id")
	}

	// 只跑子代理当日：子代理落库且父关系就位，父会话不建孤儿行。
	agyEIRunCollect(t, deps, usageDB, []string{agyEIDay2})
	if got := agyEISessionMsgCount(t, usageDB, "sess-child"); got != 2 {
		t.Fatalf("d2 child messages = %d, want 2", got)
	}
	if got := agyEISessionMsgCount(t, usageDB, "sess-parent"); got != 0 {
		t.Fatalf("d2 parent messages = %d, want 0", got)
	}
	if got := appSessionExists("sess-child"); got != 1 {
		t.Fatalf("d2 child session rows = %d, want 1", got)
	}
	if got := appSessionExists("sess-parent"); got != 0 {
		t.Fatalf("d2 parent session rows = %d, want 0（无当日消息不建孤儿行）", got)
	}
	if got := childParent(); got != "sess-parent" {
		t.Fatalf("child agent_parent_id = %q, want sess-parent", got)
	}

	// 补齐父会话当日：父行出现，父链关系保持。
	agyEIRunCollect(t, deps, usageDB, []string{agyEIDay1})
	if got := appSessionExists("sess-parent"); got != 1 {
		t.Fatalf("d1 parent session rows = %d, want 1", got)
	}
	if got := childParent(); got != "sess-parent" {
		t.Fatalf("d1 child agent_parent_id = %q, want sess-parent", got)
	}

	// 全量复核：与逐步结果一致。
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := agyEITotalMessages(t, usageDB); got != 4 {
		t.Fatalf("full round total messages = %d, want 4", got)
	}
	if got := agyEISessionCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("full round App sessions = %d, want 2", got)
	}
	if got := childParent(); got != "sess-parent" {
		t.Fatalf("full round child agent_parent_id = %q, want sess-parent", got)
	}
}

// 撤回会话重采幂等：撤回前后两个分支的请求都已真实计费、全部落库（含被
// 剪枝的旧分支步 9），重复采集不重复计数。
func TestAntigravityIntegration_RewindResampleIdempotent(t *testing.T) {
	env := agyEINewEnv(t)
	line := func(off int) (string, int64) { return agyEITs(1, off) }
	ts0, _ := line(0)
	ts10, _ := line(10)
	ts20, _ := line(20)
	ts30, _ := line(30)
	ts40, _ := line(40)
	ts50, _ := line(50)
	ts60, _ := line(60)
	ts70, _ := line(70)
	ts80, _ := line(80)
	ts90, _ := line(90)
	plan := func(t *testing.T, step int, ts string) string {
		t.Helper()
		return agyEIPlanLine(t, step, ts, "gemini-3-pro", 2000, 100, 2100)
	}
	agyEIWriteTranscript(t, env.AppRoot, "sess-rewind", []string{
		agyEIUserLine(t, 0, ts0, "撤回场景初始提问"),
		plan(t, 1, ts10),
		agyEIUserLine(t, 2, ts20, "继续"),
		plan(t, 3, ts30),
		plan(t, 5, ts40),
		plan(t, 7, ts50),
		agyEIUserLine(t, 8, ts60, "这是一条准备撤回的信息"),
		plan(t, 9, ts70),
		agyEIUserLine(t, 8, ts80, "“这是一条准备撤回的信息”这条信息已经撤回"),
		plan(t, 9, ts90),
	})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)
	agyEIRunCollect(t, deps, usageDB, nil)

	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp); got != 6 {
		t.Fatalf("messages = %d, want 6（撤回前后两个分支全部计入，重采不重复）", got)
	}
	var step9 int
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE client = ?
		AND (id LIKE 'sess-rewind:step:9:at:%' OR id LIKE 'sess-rewind:rewind:1:step:9:at:%')`,
		model.ClientAntigravityApp).Scan(&step9); err != nil {
		t.Fatalf("count step9 rows: %v", err)
	}
	if step9 != 2 {
		t.Fatalf("step 9 rows = %d, want 2（两个纪元的 step 9 都在库）", step9)
	}
}

func TestAntigravityIntegration_RetryReplaysFailedDateScope(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dates []string
		want  int
	}{
		{name: "full scan", want: 2},
		{name: "single date", dates: []string{agyEIDay1}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agyEINewEnv(t)
			ts1, _ := agyEITs(1, 0)
			ts2, _ := agyEITs(2, 0)
			agyEIWriteTranscript(t, env.AppRoot, "sess-retry", []string{
				agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100),
				agyEIPlanLine(t, 3, ts2, "gemini-3-pro", 2000, 100, 2100),
			})

			usageDB := agyEIOpenUsageDB(t)
			deps := NewDeps(env.Config())
			ctx := context.Background()
			agyEIClobberSummariesDB(t, env.AppRoot)
			result := RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
				collector.CollectRequest{Dates: tc.dates}, true, false)
			if result.Err == nil || agyEIUnresolvedErrorCount(t, usageDB) != 1 {
				t.Fatalf("故障采集必须登记错误: %+v", result)
			}
			agyEIRemoveSummariesDB(t, env.AppRoot)

			if err := RunRetryWithDepsContext(ctx, deps, usageDB, "antigravity", silentLogger(), io.Discard); err != nil {
				t.Fatalf("重试失败: %v", err)
			}
			if got := agyEISessionMsgCount(t, usageDB, "sess-retry"); got != tc.want {
				t.Fatalf("重试应补采原请求范围: messages=%d want %d", got, tc.want)
			}
			if got := agyEIUnresolvedErrorCount(t, usageDB); got != 0 {
				t.Fatalf("补采成功后仍有 %d 条错误未结案", got)
			}
		})
	}
}

func TestAntigravityIntegration_CompanionEnumerationFailureKeepsOwner(t *testing.T) {
	env := agyEINewEnv(t)
	t.Setenv("HOME", env.Tmp)
	t.Setenv("USERPROFILE", env.Tmp)
	t.Setenv("T3CODE_HOME", "")
	env.CLIRoot = filepath.Join(env.Tmp, ".gemini", "antigravity-cli")
	profiles := filepath.Join(env.Tmp, ".cc-switch", "agy")
	companion := filepath.Join(profiles, "profile", "antigravity-cli")
	ts1, _ := agyEITs(1, 0)
	ts2, _ := agyEITs(2, 0)
	first := agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100)
	agyEIWriteTranscript(t, env.AppRoot, "sess-companion", []string{first})
	agyEIWriteTranscript(t, companion, "sess-companion", []string{
		first, agyEIPlanLine(t, 3, ts2, "gemini-3-pro", 2000, 100, 2100),
	})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := agyEIMsgCount(t, usageDB, model.ClientAntigravityCLI); got != 2 {
		t.Fatalf("夹具初始应有两条 CLI 请求，got %d", got)
	}

	if err := os.Rename(profiles, profiles+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profiles, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{}, true, false)
	cli := agyEIMsgCount(t, usageDB, model.ClientAntigravityCLI)
	app := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp)
	if result.Err == nil || cli != 2 || app != 0 {
		t.Fatalf("伴生目录枚举失败应中止本轮并保留归属: err=%v CLI=%d App=%d", result.Err, cli, app)
	}
}

func TestAntigravityIntegration_FullRoundKeepsDivergentHistory(t *testing.T) {
	env := agyEINewEnv(t)
	ts1, ms1 := agyEITs(1, 0)
	ts2, ms2 := agyEITs(1, 10)
	ts3, ms3 := agyEITs(2, 0)
	ts4, ms4 := agyEITs(2, 10)
	const id = "sess-divergent"
	first := agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100)
	agyEIWriteTranscript(t, env.AppRoot, id, []string{
		first, agyEIPlanLine(t, 3, ts2, "gemini-3-pro", 2000, 100, 2100),
	})

	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)
	agyEIWriteTranscript(t, env.IDERoot, id, []string{
		first, agyEIPlanLine(t, 5, ts3, "gemini-3-pro", 3000, 100, 3100),
		agyEIPlanLine(t, 7, ts4, "gemini-3-pro", 4000, 100, 4100),
	})
	// 旧端重复消息已开始清理时中断历史迁移，验证新写入与旧端清理一起回滚。
	if _, err := usageDB.Exec(fmt.Sprintf(`CREATE TRIGGER fail_antigravity_history_move
		BEFORE UPDATE OF client ON messages
		WHEN OLD.session_id = 'sess-divergent' AND OLD.ts = %d
		BEGIN SELECT RAISE(ABORT, 'test history move failure'); END`, ms2)); err != nil {
		t.Fatal(err)
	}
	failed := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{}, false, false)
	if failed.Err == nil || !strings.Contains(failed.Err.Error(), "test history move failure") {
		t.Fatalf("迁移故障未到达写入链路: %+v", failed)
	}
	if app, ide := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp),
		agyEIMsgCount(t, usageDB, model.ClientAntigravityIDE); app != 2 || ide != 0 {
		t.Fatalf("迁移失败后应保留旧端并回滚赢家端写入，App=%d IDE=%d", app, ide)
	}
	if _, err := usageDB.Exec("DROP TRIGGER fail_antigravity_history_move"); err != nil {
		t.Fatal(err)
	}

	want := []struct {
		slot          string
		ts, in, total int64
	}{
		{slot: "step:1", ts: ms1, in: 1000, total: 1100},
		{slot: "step:3", ts: ms2, in: 2000, total: 2100},
		{slot: "step:5", ts: ms3, in: 3000, total: 3100},
		{slot: "step:7", ts: ms4, in: 4000, total: 4100},
	}
	for round := 1; round <= 2; round++ {
		agyEIRunCollect(t, deps, usageDB, nil)
		lines := strings.Split(strings.TrimSuffix(agyEIMsgSnapshot(t, usageDB, model.ClientAntigravityIDE), "\n"), "\n")
		if len(lines) != len(want) {
			t.Fatalf("全量轮 %d 应在赢家端保留四条不同的请求，实际 %v", round, lines)
		}
		for i, row := range want {
			prefix := fmt.Sprintf("%s:%s:at:%d:", id, row.slot, row.ts)
			suffix := fmt.Sprintf("|%d|%d|%d", row.in, row.in, row.total)
			if !strings.HasPrefix(lines[i], prefix) || !strings.HasSuffix(lines[i], suffix) {
				t.Errorf("全量轮 %d 请求 %s 的 ID 或用量不符，实际 %s", round, row.slot, lines[i])
			}
		}
		if msgs, sessions := agyEIMsgCount(t, usageDB, model.ClientAntigravityApp),
			agyEISessionCount(t, usageDB, model.ClientAntigravityApp); msgs != 0 || sessions != 0 {
			t.Fatalf("全量轮 %d 后旧端仍有 %d 条请求、%d 条会话", round, msgs, sessions)
		}
		if got := agyEISessionCount(t, usageDB, model.ClientAntigravityIDE); got != 1 {
			t.Fatalf("全量轮 %d 后赢家端应仅有一条会话，got %d", round, got)
		}
	}
}

func TestAntigravityIntegration_CrossRootWinnerKeepsParentAndProject(t *testing.T) {
	env := agyEINewEnv(t)
	ts1, _ := agyEITs(1, 0)
	ts2, _ := agyEITs(2, 0)
	const parent, child = "sess-parent", "sess-child"
	first := agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100, 1100)
	agyEIWriteTranscript(t, env.AppRoot, parent, []string{first})
	agyEIWriteTranscript(t, env.AppRoot, child, []string{first})
	agyEISeedSummaries(t, env.AppRoot, []agyEISummaryRow{
		{ID: parent, WorkspaceURIs: `["file:///repo/family"]`},
		{ID: child, ParentID: parent},
	})
	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usageDB, nil)

	agyEIWriteTranscript(t, env.IDERoot, child, []string{
		first, agyEIPlanLine(t, 3, ts2, "gemini-3-pro", 2000, 100, 2100),
	})
	agyEIRunCollect(t, deps, usageDB, nil)
	if got := agyEISessionField(t, usageDB, model.ClientAntigravityIDE, child, "agent_parent_id"); got != parent {
		t.Fatalf("赢家端应保留父关系，got %q", got)
	}
	if got := agyEISessionField(t, usageDB, model.ClientAntigravityIDE, child, "project"); got != "family" {
		t.Fatalf("赢家端应继承父项目，got %q", got)
	}
	var n int
	if err := usageDB.QueryRow(`SELECT COUNT(*) FROM messages
		WHERE client=? AND session_id=? AND agent_parent_id=? AND project='family'`,
		model.ClientAntigravityIDE, child, parent).Scan(&n); err != nil || n != 2 {
		t.Fatalf("赢家端两条消息应具有父关系和项目: n=%d err=%v", n, err)
	}
}

func TestAntigravityIntegration_CrossDeviceRequestsCanReuseStep(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ideModel  string
		idePrompt string
		ideOffset time.Duration
	}{
		{name: "different-model", ideModel: "gemini-3-flash", idePrompt: "App prompt"},
		{name: "different-input", ideModel: "gemini-3-pro", idePrompt: "IDE prompt"},
		{name: "different-submillisecond-time", ideModel: "gemini-3-pro", idePrompt: "App prompt", ideOffset: time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agyEINewEnv(t)
			const id = "sess-reused-step"
			ts1, _ := agyEITs(1, 0)
			at := time.Date(2026, 11, 27, 8, 0, 10, 0, time.Local)
			ts2 := at.Format(time.RFC3339Nano)
			ts3 := at.Add(tc.ideOffset).Format(time.RFC3339Nano)
			ts4, _ := agyEITs(2, 10)
			shared := agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 100, 50, 150)
			appInput := agyEIUserLine(t, 2, ts2, "App prompt")
			appRequest := agyEIPlanLine(t, 3, ts2, "gemini-3-pro", 200, 50, 250)
			agyEIWriteTranscript(t, env.AppRoot, id, []string{shared, appInput, appRequest})
			usageDB := agyEIOpenUsageDB(t)
			deps := NewDeps(env.Config())
			agyEIRunCollect(t, deps, usageDB, nil)
			var appID string
			if err := usageDB.QueryRow(`SELECT id FROM messages WHERE session_id=? AND total_tokens=250`, id).
				Scan(&appID); err != nil {
				t.Fatal(err)
			}
			agyEIWriteTranscript(t, env.IDERoot, id, []string{
				shared, agyEIUserLine(t, 2, ts2, tc.idePrompt),
				agyEIPlanLine(t, 3, ts3, tc.ideModel, 250, 50, 300),
				agyEIPlanLine(t, 5, ts4, tc.ideModel, 400, 100, 500),
			})

			assertLedger := func(wantClient string, wantCount, wantTotal int) {
				t.Helper()
				var count, distinct, total int
				err := usageDB.QueryRow(
					`SELECT COUNT(*), COUNT(DISTINCT id), SUM(total_tokens) FROM messages WHERE session_id=?`, id,
				).Scan(&count, &distinct, &total)
				if err != nil || count != wantCount || distinct != wantCount || total != wantTotal {
					t.Fatalf("请求数=%d 不同 ID=%d token=%d，期望 %d 个不同请求、%d token: %v",
						count, distinct, total, wantCount, wantTotal, err)
				}
				var client string
				var ts int64
				var tokens int
				err = usageDB.QueryRow(`SELECT client, ts, total_tokens FROM messages WHERE id=?`, appID).
					Scan(&client, &ts, &tokens)
				if err != nil || client != wantClient || ts != at.UnixMilli() || tokens != 250 {
					t.Fatalf("旧端独有请求应保留 250 token 与原始时间，归属 %s，实际 %s/%d/%d: %v",
						wantClient, client, ts, tokens, err)
				}
			}

			agyEIRunCollect(t, deps, usageDB, []string{agyEIDay2})
			assertLedger(model.ClientAntigravityApp, 3, 900)
			agyEIRunCollect(t, deps, usageDB, []string{agyEIDay1})
			assertLedger(model.ClientAntigravityApp, 4, 1200)
			for range 2 {
				agyEIRunCollect(t, deps, usageDB, nil)
				assertLedger(model.ClientAntigravityIDE, 4, 1200)
				if got := agyEISessionCount(t, usageDB, model.ClientAntigravityApp); got != 0 {
					t.Fatalf("全量收敛后旧端会话数应为 0，实际 %d", got)
				}
			}

			// App 再次成为赢家，共享请求和已迁走的 App 请求各只计一次。
			ts5, _ := agyEITs(2, 20)
			ts6, _ := agyEITs(2, 30)
			agyEIWriteTranscript(t, env.AppRoot, id, []string{
				shared, appInput, appRequest,
				agyEIPlanLine(t, 5, ts5, "gemini-3-pro", 60, 40, 100),
				agyEIPlanLine(t, 7, ts6, "gemini-3-pro", 60, 40, 100),
			})
			agyEIRunCollect(t, deps, usageDB, nil)
			assertLedger(model.ClientAntigravityApp, 6, 1400)
			if got := agyEISessionCount(t, usageDB, model.ClientAntigravityIDE); got != 0 {
				t.Fatalf("切回 App 后 IDE 会话数应为 0，实际 %d", got)
			}
		})
	}
}

func TestAntigravityIntegration_CrossMidnightCounterRevision(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dates []string
	}{
		{name: "full"},
		{name: "dated", dates: []string{agyEIDay1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agyEINewEnv(t)
			const session = "sess-counter-rewrite"
			at := time.Date(2026, 11, 27, 23, 59, 59, 0, time.Local)
			initial := agyEIPlanLine(t, 1, at.Format(time.RFC3339), "gemini-3-pro", 100, 50, 150)
			revised := agyEIPlanLine(t, 1, at.Add(2*time.Second).Format(time.RFC3339), "gemini-3-pro", 300, 50, 350)
			agyEIWriteTranscript(t, env.AppRoot, session, []string{initial})
			usageDB := agyEIOpenUsageDB(t)
			deps := NewDeps(env.Config())
			agyEIRunCollect(t, deps, usageDB, tc.dates)
			var originalID string
			if err := usageDB.QueryRow(`SELECT id FROM messages WHERE session_id=?`, session).Scan(&originalID); err != nil {
				t.Fatal(err)
			}

			assertRequest := func(wantClient string, wantTokens int) {
				t.Helper()
				if got := agyEISessionMsgCount(t, usageDB, session); got != 1 {
					t.Fatalf("同一请求只应入账一次，实际 %d 条", got)
				}
				var id, client, date string
				var ts int64
				var tokens int
				err := usageDB.QueryRow(`SELECT id, client, date, ts, total_tokens FROM messages WHERE session_id=?`, session).
					Scan(&id, &client, &date, &ts, &tokens)
				if err != nil || id != originalID || client != wantClient || date != agyEIDay1 ||
					ts != at.UnixMilli() || tokens != wantTokens {
					t.Fatalf("请求应保留原 ID、时间与日期，归属 %s 且计 %d token，实际 %q %s %s %d %d: %v",
						wantClient, wantTokens, id, client, date, ts, tokens, err)
				}
			}

			agyEIWriteTranscript(t, env.IDERoot, session, []string{initial, revised})
			agyEIRunCollect(t, deps, usageDB, []string{agyEIDay2})
			assertRequest(model.ClientAntigravityApp, 150)
			for range 2 {
				agyEIRunCollect(t, deps, usageDB, tc.dates)
				assertRequest(model.ClientAntigravityIDE, 350)
			}
		})
	}
}

func TestAntigravityIntegration_CrossRootSubagentTitle(t *testing.T) {
	for _, tc := range []struct {
		name, role, typeName, title string
	}{
		{name: "role", role: "Review agent", typeName: "Reviewer", title: "Review agent"},
		{name: "type-name", typeName: "Reviewer", title: "Reviewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agyEINewEnv(t)
			const parent, child = "sess-parent", "sess-subagent"
			ts1, _ := agyEITs(1, 0)
			ts2, _ := agyEITs(2, 0)
			first := agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 100, 50, 150)
			agyEIWriteTranscript(t, env.AppRoot, parent, []string{first})
			agyEIWriteTranscript(t, env.AppRoot, child, []string{first})
			dir := filepath.Join(env.AppRoot, "brain", parent, ".system_generated", "subagents")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			descriptor := fmt.Sprintf(`{"conversationId":%q,"subagentDescriptor":{"role":%q,"typeName":%q}}`,
				child, tc.role, tc.typeName)
			if err := os.WriteFile(filepath.Join(dir, child+".json"), []byte(descriptor), 0o644); err != nil {
				t.Fatal(err)
			}
			usageDB := agyEIOpenUsageDB(t)
			deps := NewDeps(env.Config())
			agyEIRunCollect(t, deps, usageDB, nil)

			agyEIWriteTranscript(t, env.IDERoot, child, []string{
				first, agyEIPlanLine(t, 3, ts2, "gemini-3-pro", 200, 50, 250),
			})
			agyEIRunCollect(t, deps, usageDB, nil)
			if got := agyEISessionField(t, usageDB, model.ClientAntigravityIDE, child, "agent_parent_id"); got != parent {
				t.Errorf("子代理父会话 = %q，期望 %q", got, parent)
			}
			if got := agyEISessionField(t, usageDB, model.ClientAntigravityIDE, child, "title"); got != tc.title {
				t.Errorf("子代理标题 = %q，期望 %q", got, tc.title)
			}
		})
	}
}

func TestAntigravityIntegration_CrossRootSideQuestion(t *testing.T) {
	for _, scenario := range []string{"healthy", "metadata-only-parent", "summary-failure", "transcript-failure"} {
		t.Run(scenario, func(t *testing.T) {
			env := agyEINewEnv(t)
			const parent, child = "sess-side-parent", "sess-side-child"
			ts, _ := agyEITs(1, 0)
			request := agyEIPlanLine(t, 1, ts, "gemini-3-pro", 200, 50, 250)
			annotations := filepath.Join(env.AppRoot, "annotations")
			if err := os.MkdirAll(annotations, 0o755); err != nil {
				t.Fatal(err)
			}
			if scenario != "metadata-only-parent" {
				agyEIWriteTranscript(t, env.AppRoot, parent, []string{request})
			}
			agyEISeedSummaries(t, env.AppRoot, []agyEISummaryRow{
				{ID: parent, WorkspaceURIs: `["file:///repo/family"]`},
			})
			note := fmt.Sprintf("side_question_cascade_ids: %q\nside_question_titles: { key: %q value: %q }\n",
				child, child, "Side Question Title")
			if err := os.WriteFile(filepath.Join(annotations, parent+".pbtxt"), []byte(note), 0o644); err != nil {
				t.Fatal(err)
			}
			agyEIWriteTranscript(t, env.IDERoot, child, []string{agyEIUserLine(t, 0, ts, "Prompt fallback"), request})
			usageDB := agyEIOpenUsageDB(t)
			deps := NewDeps(env.Config())

			switch scenario {
			case "summary-failure":
				agyEIClobberSummariesDB(t, env.AppRoot)
			case "transcript-failure":
				if runtime.GOOS == "windows" {
					t.Skip("此夹具使用 Unix 的非目录路径探测错误")
				}
				logs := filepath.Join(env.AppRoot, "brain", parent, ".system_generated", "logs")
				if err := os.Rename(logs, logs+"-saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(logs, []byte("not a directory"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if scenario == "summary-failure" || scenario == "transcript-failure" {
				result := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "antigravity",
					collector.CollectRequest{}, true, false)
				if n := agyEISessionMsgCount(t, usageDB, child); result.Err == nil || n != 0 {
					t.Fatalf("父会话故障应冻结跨根侧问，err=%v 侧问消息数=%d", result.Err, n)
				}
				return
			}

			agyEIRunCollect(t, deps, usageDB, nil)
			for column, want := range map[string]string{"agent_parent_id": parent, "title": "Side Question Title", "project": "family"} {
				if got := agyEISessionField(t, usageDB, model.ClientAntigravityIDE, child, column); got != want {
					t.Errorf("侧问 %s = %q，期望 %q", column, got, want)
				}
			}
		})
	}
}

func TestAntigravityIntegration_ChildFollowsWinningParentWorkspace(t *testing.T) {
	env := agyEINewEnv(t)
	const parent, child = "sess-moving-parent", "sess-moving-child"
	ts1, _ := agyEITs(1, 0)
	ts2, _ := agyEITs(2, 0)
	first := agyEIPlanLine(t, 1, ts1, "gemini-3-pro", 200, 50, 250)
	agyEIWriteTranscript(t, env.AppRoot, parent, []string{first})
	agyEIWriteTranscript(t, env.AppRoot, child, []string{first})
	agyEISeedSummaries(t, env.AppRoot, []agyEISummaryRow{
		{ID: parent, WorkspaceURIs: `["file:///repo/old"]`},
		{ID: child, ParentID: parent},
	})
	usageDB := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	assertProject := func(want string) {
		t.Helper()
		if got := agyEISessionField(t, usageDB, model.ClientAntigravityApp, child, "project"); got != want {
			t.Errorf("子会话归属项目为 %q，期望 %q", got, want)
		}
		var got string
		if err := usageDB.QueryRow(`SELECT project FROM messages WHERE client=? AND session_id=?`,
			model.ClientAntigravityApp, child).Scan(&got); err != nil || got != want {
			t.Errorf("子会话消息归属项目为 %q，期望 %q: %v", got, want, err)
		}
	}
	agyEIRunCollect(t, deps, usageDB, nil)
	assertProject("old")

	agyEIWriteTranscript(t, env.IDERoot, parent, []string{
		first, agyEIPlanLine(t, 3, ts2, "gemini-3-pro", 200, 50, 250),
	})
	agyEISeedSummaries(t, env.IDERoot, []agyEISummaryRow{{ID: parent, WorkspaceURIs: `["file:///repo/new"]`}})
	agyEIRunCollect(t, deps, usageDB, nil)
	assertProject("new")

	agyEIRebuildSummaries(t, env.IDERoot, []agyEISummaryRow{{ID: parent, ProjectID: "outside-of-project"}})
	agyEIRunCollect(t, deps, usageDB, nil)
	assertProject("")
}
