package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// dshEnginePluginRecord 拼一行插件用量记录：外层 ignorable 为真，data 携带
// usage 与可选的轮次、路由字段。
func dshEnginePluginRecord(pluginType string, seq, ts int64, data string) string {
	return `{"type":"` + pluginType + `","seq":` + itoa64Engine(seq) + `,"time":` + itoa64Engine(ts) +
		`,"ignorable":true,"data":` + data + `}` + "\n"
}

// dshPluginEngineFixtureContent 构造一份含主对话与两条插件记录的会话日志。
// withPlugins 为 false 时去掉插件记录，得到与不识别插件记录的旧采集器等价
// 的输入。插件记录 seq 接在主对话消息之后，身份不与主对话行冲突。
func dshPluginEngineFixtureContent(day1, day2 int64, withPlugins bool) string {
	content := `{"type":"session","version":4,"id":"session-engine","createdAt":1,"cwd":"/tmp/engine","isSeeded":false,"delegationDepth":0}` + "\n" +
		dshEngineMessage(day1, 1, 1, `{"inputTokens":100,"outputTokens":50,"totalTokens":150}`) +
		dshEngineMessage(day2, 1, 2, `{"inputTokens":200,"outputTokens":60,"totalTokens":260}`)
	if !withPlugins {
		return content
	}
	return content +
		dshEnginePluginRecord("plugin:test-quip/quip", 3, day1+30_000,
			`{"turn":1,"step":1,"usage":{"inputTokens":11,"outputTokens":7,"totalTokens":18},"request":{"provider":"deepseek","model":"glm-5.3-flash"}}`) +
		dshEnginePluginRecord("plugin:test-coder/patch", 4, day2+30_000,
			`{"usage":{"inputTokens":21,"outputTokens":13},"message":{"source":{"kind":"model","provider":"openai","model":"gpt-x"}}}`)
}

// appendDSHPluginFixtureLine 向既有会话日志追加一行（模拟日志只追加）。
func appendDSHPluginFixtureLine(t *testing.T, sessions, line string) {
	t.Helper()
	path := filepath.Join(sessions, "--tmp-engine--", "session-engine", "session.v4.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	if _, err := f.WriteString(line); err != nil {
		_ = f.Close()
		t.Fatalf("append fixture: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close fixture: %v", err)
	}
}

// newDSHPluginEngineDeps 用临时会话根装配引擎依赖。
func newDSHPluginEngineDeps(sessions string) *Deps {
	cfg := &config.Config{Clients: map[string]config.Client{
		"dsh": {Enabled: true, Paths: map[string]string{"sessions_dir": sessions}},
	}}
	return NewDeps(cfg)
}

// openDSHPluginUsageDB 打开一个独立的临时 usage 库，测试结束时关闭。
func openDSHPluginUsageDB(t *testing.T) *db.DB {
	t.Helper()
	usageDB, err := db.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = usageDB.Close() })
	return usageDB
}

// runDSHPluginCollect 走真实 RunCollect 全量采集并校验结果。
func runDSHPluginCollect(t *testing.T, deps *Deps, usageDB *db.DB) {
	t.Helper()
	res := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "dsh",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if err := ValidateResult("dsh", res); err != nil {
		t.Fatalf("RunCollect: %v", err)
	}
}

// dshEngineDSHRowCount 统计库内 DSH 全部行数。
func dshEngineDSHRowCount(t *testing.T, usageDB *db.DB) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE client = ?`, model.ClientDSH).Scan(&n); err != nil {
		t.Fatalf("count dsh rows: %v", err)
	}
	return n
}

// dshPluginRowSnapshot 是库内插件行（id 含 :plugin: 标记）的行数与各 token
// 列求和，用来断言重复采集、撤销与旧结果回写都不改动这些行。
type dshPluginRowSnapshot struct {
	Rows              int64
	InputTokens       int64
	OutputTokens      int64
	CacheReadTokens   int64
	CacheCreateTokens int64
	ReasoningTokens   int64
	TotalTokens       int64
}

// snapshotDSHPluginRows 读取当前插件行的行数与 token 求和。
func snapshotDSHPluginRows(t *testing.T, usageDB *db.DB) dshPluginRowSnapshot {
	t.Helper()
	const query = `SELECT COUNT(*), ` +
		`COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), ` +
		`COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_create_tokens),0), ` +
		`COALESCE(SUM(reasoning_tokens),0), COALESCE(SUM(total_tokens),0) ` +
		`FROM messages WHERE client = ? AND id LIKE '%:plugin:%'`
	var snap dshPluginRowSnapshot
	if err := usageDB.QueryRow(query, model.ClientDSH).Scan(&snap.Rows, &snap.InputTokens,
		&snap.OutputTokens, &snap.CacheReadTokens, &snap.CacheCreateTokens,
		&snap.ReasoningTokens, &snap.TotalTokens); err != nil {
		t.Fatalf("snapshot plugin rows: %v", err)
	}
	return snap
}

// checkDSHPluginRowSnapshot 比对两份插件行快照，不一致时整份报出。
func checkDSHPluginRowSnapshot(t *testing.T, got, want dshPluginRowSnapshot) {
	t.Helper()
	if got != want {
		t.Fatalf("plugin rows changed: got %+v, want %+v", got, want)
	}
}

// dshPluginRowValues 是一条插件行的三个核心 token 列。
type dshPluginRowValues struct {
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
}

// dshPluginRowsByID 逐行读取插件行的 token 值，用于数值不变断言。
func dshPluginRowsByID(t *testing.T, usageDB *db.DB) map[string]dshPluginRowValues {
	t.Helper()
	rows, err := usageDB.Query(
		`SELECT id, input_tokens, output_tokens, total_tokens FROM messages WHERE client = ? AND id LIKE '%:plugin:%'`,
		model.ClientDSH)
	if err != nil {
		t.Fatalf("query plugin rows: %v", err)
	}
	defer rows.Close()
	out := make(map[string]dshPluginRowValues)
	for rows.Next() {
		var id string
		var v dshPluginRowValues
		if err := rows.Scan(&id, &v.InputTokens, &v.OutputTokens, &v.TotalTokens); err != nil {
			t.Fatalf("scan plugin row: %v", err)
		}
		out[id] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate plugin rows: %v", err)
	}
	return out
}

// TestDSHRunCollectPluginRowsIdempotent 走真实 RunCollect 采集两遍：
// 主对话与插件行首次各就各位，第二遍后插件行行数与各 token 列求和不变。
func TestDSHRunCollectPluginRowsIdempotent(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "sessions")
	day1 := time.Date(2026, 10, 19, 12, 0, 0, 0, time.Local).UnixMilli()
	day2 := time.Date(2026, 10, 20, 12, 0, 0, 0, time.Local).UnixMilli()
	writeDSHEngineFixture(t, sessions, dshPluginEngineFixtureContent(day1, day2, true))

	usageDB := openDSHPluginUsageDB(t)
	deps := newDSHPluginEngineDeps(sessions)

	runDSHPluginCollect(t, deps, usageDB)
	if got := dshEngineDSHRowCount(t, usageDB); got != 4 {
		t.Fatalf("first run dsh rows = %d, want 4 (2 main + 2 plugin)", got)
	}
	// 两条插件记录的期望值：quip 行 11/7/18；patch 行 totalTokens 缺省取四项之和。
	want := dshPluginRowSnapshot{
		Rows:        2,
		InputTokens: 32, OutputTokens: 20, TotalTokens: 52,
	}
	checkDSHPluginRowSnapshot(t, snapshotDSHPluginRows(t, usageDB), want)

	runDSHPluginCollect(t, deps, usageDB)
	if got := dshEngineDSHRowCount(t, usageDB); got != 4 {
		t.Fatalf("second run dsh rows = %d, want 4 (idempotent)", got)
	}
	checkDSHPluginRowSnapshot(t, snapshotDSHPluginRows(t, usageDB), want)
}

// TestDSHPluginRowsKeptAfterObsoletePlanDeletesMainRow 主对话槽位先非零、
// 最终归零产生撤销计划：执行后主对话行被删除，插件行原样保留。
func TestDSHPluginRowsKeptAfterObsoletePlanDeletesMainRow(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "sessions")
	day1 := time.Date(2026, 10, 19, 12, 0, 0, 0, time.Local).UnixMilli()
	day2 := time.Date(2026, 10, 20, 12, 0, 0, 0, time.Local).UnixMilli()
	writeDSHEngineFixture(t, sessions, dshPluginEngineFixtureContent(day1, day2, true))

	usageDB := openDSHPluginUsageDB(t)
	deps := newDSHPluginEngineDeps(sessions)

	runDSHPluginCollect(t, deps, usageDB)
	if got := dshEngineDSHRowCount(t, usageDB); got != 4 {
		t.Fatalf("initial dsh rows = %d, want 4", got)
	}
	before := snapshotDSHPluginRows(t, usageDB)

	// 槽位 (1,1) 追加最终 0 用量：本轮采集应携带撤销计划删除该主对话行。
	appendDSHPluginFixtureLine(t, sessions,
		dshEngineMessage(day1, 1, 1, `{"inputTokens":0,"outputTokens":0,"totalTokens":0}`))
	runDSHPluginCollect(t, deps, usageDB)

	if got := dshEngineDSHRowCount(t, usageDB); got != 3 {
		t.Fatalf("after obsolete run dsh rows = %d, want 3 (main row removed)", got)
	}
	remaining, err := db.FindMessageIDsByClient(context.Background(), usageDB, model.ClientDSH,
		[]string{"session-engine:1:1:0"})
	if err != nil {
		t.Fatalf("find main row: %v", err)
	}
	if _, ok := remaining["session-engine:1:1:0"]; ok {
		t.Fatalf("obsolete main row still present: %v", remaining)
	}
	checkDSHPluginRowSnapshot(t, snapshotDSHPluginRows(t, usageDB), before)
}

// TestDSHPluginRowsKeptWhenRecollectHasNoPluginRows 模拟回退到旧二进制：
// 对去掉插件记录的同一会话重新采集，把不含插件行的结果按 RunCollect 的
// 落库路径（persistClientBatch）再写一遍，库里的插件行不被删除、数值不变。
func TestDSHPluginRowsKeptWhenRecollectHasNoPluginRows(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "sessions")
	day1 := time.Date(2026, 10, 19, 12, 0, 0, 0, time.Local).UnixMilli()
	day2 := time.Date(2026, 10, 20, 12, 0, 0, 0, time.Local).UnixMilli()
	writeDSHEngineFixture(t, sessions, dshPluginEngineFixtureContent(day1, day2, true))

	usageDB := openDSHPluginUsageDB(t)
	runDSHPluginCollect(t, newDSHPluginEngineDeps(sessions), usageDB)
	if got := dshEngineDSHRowCount(t, usageDB); got != 4 {
		t.Fatalf("initial dsh rows = %d, want 4", got)
	}
	before := dshPluginRowsByID(t, usageDB)
	if len(before) != 2 {
		t.Fatalf("initial plugin rows = %d, want 2", len(before))
	}

	// 覆写会话文件去掉插件记录；不识别插件记录的旧采集器对原文件的产出与
	// 这份输入等价。
	writeDSHEngineFixture(t, sessions, dshPluginEngineFixtureContent(day1, day2, false))
	cfg := &config.Config{Clients: map[string]config.Client{
		"dsh": {Enabled: true, Paths: map[string]string{"sessions_dir": sessions}},
	}}
	collected, err := collector.NewDSHCollector(cfg).Collect(
		context.Background(), collector.CollectRequest{}, silentLogger())
	if err != nil {
		t.Fatalf("collect without plugin records: %v", err)
	}
	// 守卫：这份结果确实不含插件行，也没有把主对话行误报为撤销候选。
	if len(collected.Messages) != 2 {
		t.Fatalf("no-plugin collect messages = %d, want 2", len(collected.Messages))
	}
	for _, message := range collected.Messages {
		if strings.Contains(message.ID, ":plugin:") {
			t.Fatalf("no-plugin collect unexpectedly produced plugin row %q", message.ID)
		}
	}
	if len(collected.DSHObsolete) != 0 {
		t.Fatalf("no-plugin collect unexpectedly produced obsolete plan %v", collected.DSHObsolete)
	}

	// 与 RunCollect 相同的落库路径：persistClientBatch 把这份结果再写一遍。
	if err := persistClientBatch(context.Background(), nil, usageDB, "dsh", collector.CollectRequest{},
		&collected, false, collector.RouterCollectResult{}, nil, nil, silentLogger()); err != nil {
		t.Fatalf("persist no-plugin batch: %v", err)
	}

	after := dshPluginRowsByID(t, usageDB)
	if len(after) != len(before) {
		t.Fatalf("plugin rows after old-style persist = %d, want %d", len(after), len(before))
	}
	for id, want := range before {
		got, ok := after[id]
		if !ok {
			t.Fatalf("plugin row %q removed by old-style persist", id)
		}
		if got != want {
			t.Fatalf("plugin row %q changed: got %+v, want %+v", id, got, want)
		}
	}
	if got := dshEngineDSHRowCount(t, usageDB); got != 4 {
		t.Fatalf("dsh rows after old-style persist = %d, want 4", got)
	}
}

// TestDSHPluginRowsAndOtherClientRowsIndependent 其他 client 的行与插件行互
// 不影响：同 ID 的其他 client 行不被插件行 upsert 覆盖、不被撤销计划删除；
// 撤销计划删除主对话行后插件行也原样保留。
func TestDSHPluginRowsAndOtherClientRowsIndependent(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "sessions")
	day1 := time.Date(2026, 10, 19, 12, 0, 0, 0, time.Local).UnixMilli()
	day2 := time.Date(2026, 10, 20, 12, 0, 0, 0, time.Local).UnixMilli()
	writeDSHEngineFixture(t, sessions, dshPluginEngineFixtureContent(day1, day2, true))

	usageDB := openDSHPluginUsageDB(t)
	deps := newDSHPluginEngineDeps(sessions)
	ctx := context.Background()

	runDSHPluginCollect(t, deps, usageDB)
	const pluginRowID = "session-engine:plugin:test-quip/quip:3"
	const otherClient = model.ClientClaudeCode
	if _, err := db.UpsertMessages(ctx, usageDB, []model.Message{
		{ID: pluginRowID, SessionID: "session-engine", Client: otherClient,
			Date: "2026-10-19", TS: day1, InputTokens: 999, TotalTokens: 999},
	}); err != nil {
		t.Fatalf("seed other client row: %v", err)
	}

	// 再采一遍：upsert 按 (client, id) 生效，不得改写其他 client 的同名行。
	runDSHPluginCollect(t, deps, usageDB)
	otherInput, otherTotal := queryDSHPluginOtherClientTokens(t, usageDB, otherClient, pluginRowID)
	if otherInput != 999 || otherTotal != 999 {
		t.Fatalf("other client row overwritten: input=%d total=%d", otherInput, otherTotal)
	}
	before := snapshotDSHPluginRows(t, usageDB)

	// 主对话槽位归零触发撤销计划：只删主对话行，插件行与其他 client 行都不动。
	appendDSHPluginFixtureLine(t, sessions,
		dshEngineMessage(day1, 1, 1, `{"inputTokens":0,"outputTokens":0,"totalTokens":0}`))
	runDSHPluginCollect(t, deps, usageDB)

	remaining, err := db.FindMessageIDsByClient(ctx, usageDB, model.ClientDSH,
		[]string{"session-engine:1:1:0"})
	if err != nil {
		t.Fatalf("find main row: %v", err)
	}
	if _, ok := remaining["session-engine:1:1:0"]; ok {
		t.Fatalf("obsolete main row still present: %v", remaining)
	}
	otherInput, otherTotal = queryDSHPluginOtherClientTokens(t, usageDB, otherClient, pluginRowID)
	if otherInput != 999 || otherTotal != 999 {
		t.Fatalf("other client row touched by obsolete plan: input=%d total=%d", otherInput, otherTotal)
	}
	checkDSHPluginRowSnapshot(t, snapshotDSHPluginRows(t, usageDB), before)
}

// queryDSHPluginOtherClientTokens 读取其他 client 同名行的两个 token 列。
func queryDSHPluginOtherClientTokens(t *testing.T, usageDB *db.DB, client, id string) (int64, int64) {
	t.Helper()
	var input, total int64
	if err := usageDB.QueryRow(
		`SELECT input_tokens, total_tokens FROM messages WHERE client = ? AND id = ?`,
		client, id).Scan(&input, &total); err != nil {
		t.Fatalf("query other client row: %v", err)
	}
	return input, total
}
