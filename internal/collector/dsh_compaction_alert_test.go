package collector

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// dshLogRecord 是断言用的日志条目轻量视图：级别、message 与属性键值。
type dshLogRecord struct {
	level   slog.Level
	message string
	attrs   map[string]string
}

// dshLogRecords 把 testLogHandler 捕获的记录转成可反复断言的快照。
func dshLogRecords(h *testLogHandler) []dshLogRecord {
	records := h.Records()
	out := make([]dshLogRecord, 0, len(records))
	for _, r := range records {
		rec := dshLogRecord{level: r.Level, message: r.Message, attrs: make(map[string]string)}
		r.Attrs(func(a slog.Attr) bool {
			rec.attrs[a.Key] = a.Value.String()
			return true
		})
		out = append(out, rec)
	}
	return out
}

// dshCountLog 统计快照中（级别, message）匹配且包含全部指定属性的条数。
func dshCountLog(records []dshLogRecord, level slog.Level, message string, want map[string]string) int {
	count := 0
	for _, rec := range records {
		if rec.level != level || rec.message != message {
			continue
		}
		matched := true
		for key, value := range want {
			if rec.attrs[key] != value {
				matched = false
				break
			}
		}
		if matched {
			count++
		}
	}
	return count
}

// dshCountLogTotal 统计快照中（级别, message）匹配的条数，不区分属性。
func dshCountLogTotal(records []dshLogRecord, level slog.Level, message string) int {
	return dshCountLog(records, level, message, nil)
}

// dshCompactionAlertLine 拼一行 compaction/summary 事件；usage 为原始 JSON 片段，
// 可故意写出不一致或非法内容来触发诊断备注。
func dshCompactionAlertLine(id string, seq, ts int64, usage string) string {
	return fmt.Sprintf(`{"type":"compaction/summary","seq":%d,"time":%d,"data":{"compactionId":%q,"usage":{%s}}}`+"\n", seq, ts, id, usage)
}

// dshAlertOrdinaryMessage 拼一条普通主对话用量消息，用于凑出有效会话或改变文件快照。
func dshAlertOrdinaryMessage(seq, ts int64) string {
	return fmt.Sprintf(`{"type":"assistant/message","seq":%d,"time":%d,"data":{"usage":{"inputTokens":100,"outputTokens":50,"totalTokens":150}}}`+"\n", seq, ts)
}

// appendDSHAlertLine 向既有会话日志追加一行（模拟日志只追加），使下一轮重解析。
func appendDSHAlertLine(t *testing.T, home, sessionID, cwd, line string) {
	t.Helper()
	path := filepath.Join(home, "sessions", dshProjectKey(cwd), sessionID, "session.v4.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open session file: %v", err)
	}
	if _, err := f.WriteString(line); err != nil {
		_ = f.Close()
		t.Fatalf("append session line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close session file: %v", err)
	}
}

// TestDSHCompactionConflictWarnDedupesAcrossCollectRounds：同一 compaction id
// 在两个会话日志中的摘要字段不同时，冲突告警首次 Warn，后续轮次（含缓存命中轮
// 与重解析轮）降为 Debug，不再重复 Warn。
func TestDSHCompactionConflictWarnDedupesAcrossCollectRounds(t *testing.T) {
	const ts int64 = 1700000000000
	const alertMsg = "conflicting dsh compaction summaries"
	home := newDSHHome(t)
	for _, session := range []struct {
		id, cwd string
		input   int
	}{
		{"session-conflict-a", "/tmp/conflict-a", 31},
		{"session-conflict-b", "/tmp/conflict-b", 41},
	} {
		content := dshHeaderJSONCwd(4, session.id, session.cwd) +
			dshAlertOrdinaryMessage(1, ts-1000) +
			fmt.Sprintf(`{"type":"compaction/summary","seq":2,"time":%d,"data":{"compactionId":"c1","usage":{"inputTokens":%d,"outputTokens":9,"cacheReadTokens":37,"cacheWriteTokens":6}}}`+"\n", ts, session.input)
		writeDSHSession(t, home, session.id, session.cwd, content, dshFixtureOpts{})
	}

	c := newDSHTestCollector(t, home)
	ctx := context.Background()

	// 第 1 轮：冲突首次出现，恰好 1 条 Warn，且不伴随 Debug。
	first := &testLogHandler{}
	if _, err := c.Collect(ctx, CollectRequest{}, slog.New(first)); err != nil {
		t.Fatalf("first collect: %v", err)
	}
	firstRecords := dshLogRecords(first)
	if got := dshCountLog(firstRecords, slog.LevelWarn, alertMsg, map[string]string{"id": "dsh:compaction:c1"}); got != 1 {
		t.Fatalf("first round conflict warns = %d, want 1", got)
	}
	if got := dshCountLogTotal(firstRecords, slog.LevelDebug, alertMsg); got != 0 {
		t.Fatalf("first round conflict debugs = %d, want 0", got)
	}

	// 第 2 轮：全部缓存命中，merge 重放冲突但必须降为 Debug。
	second := &testLogHandler{}
	if _, err := c.Collect(ctx, CollectRequest{}, slog.New(second)); err != nil {
		t.Fatalf("cached collect: %v", err)
	}
	secondRecords := dshLogRecords(second)
	if got := dshCountLogTotal(secondRecords, slog.LevelWarn, alertMsg); got != 0 {
		t.Fatalf("cached round conflict warns = %d, want 0", got)
	}
	if got := dshCountLog(secondRecords, slog.LevelDebug, alertMsg, map[string]string{"id": "dsh:compaction:c1"}); got != 1 {
		t.Fatalf("cached round conflict debugs = %d, want 1", got)
	}

	// 第 3 轮：追加普通消息改变文件快照触发重解析，去重状态跨轮生效。
	appendDSHAlertLine(t, home, "session-conflict-a", "/tmp/conflict-a", dshAlertOrdinaryMessage(3, ts+1000))
	third := &testLogHandler{}
	if _, err := c.Collect(ctx, CollectRequest{}, slog.New(third)); err != nil {
		t.Fatalf("reparsed collect: %v", err)
	}
	thirdRecords := dshLogRecords(third)
	if got := dshCountLogTotal(thirdRecords, slog.LevelWarn, alertMsg); got != 0 {
		t.Fatalf("reparsed round conflict warns = %d, want 0", got)
	}
	if got := dshCountLogTotal(thirdRecords, slog.LevelDebug, alertMsg); got != 1 {
		t.Fatalf("reparsed round conflict debugs = %d, want 1", got)
	}
}

// TestDSHCompactionDiagnosticWarnDedupesAcrossReparse：诊断备注按（原因, 日志路径）
// 首次 Warn；文件变化后的重解析轮次不再 Warn，只出 Debug，count 跟随本轮实际值。
func TestDSHCompactionDiagnosticWarnDedupesAcrossReparse(t *testing.T) {
	const ts int64 = 1700000001000
	const alertMsg = "dsh compaction summary diagnostic"
	const sessionID, cwd = "session-diag", "/tmp/diag"
	home := newDSHHome(t)
	content := dshHeaderJSONCwd(4, sessionID, cwd) +
		dshAlertOrdinaryMessage(1, ts-1000) +
		// totalTokens 与四桶之和不一致：候选照常产出，仅记 inconsistent-total。
		dshCompactionAlertLine("ok", 2, ts, `"inputTokens":31,"outputTokens":9,"cacheReadTokens":37,"cacheWriteTokens":6,"totalTokens":999`) +
		// usage 不是对象：summary 解析失败，记 invalid-summary。
		fmt.Sprintf(`{"type":"compaction/summary","seq":3,"time":%d,"data":{"compactionId":"bad","usage":42}}`+"\n", ts)
	writeDSHSession(t, home, sessionID, cwd, content, dshFixtureOpts{})
	path := filepath.Join(home, "sessions", dshProjectKey(cwd), sessionID, "session.v4.jsonl")

	c := newDSHTestCollector(t, home)
	ctx := context.Background()

	// 第 1 轮：每个（原因, 日志路径）恰好 1 条 Warn。
	first := &testLogHandler{}
	if _, err := c.Collect(ctx, CollectRequest{}, slog.New(first)); err != nil {
		t.Fatalf("first collect: %v", err)
	}
	firstRecords := dshLogRecords(first)
	for _, reason := range []string{"inconsistent-total", "invalid-summary"} {
		if got := dshCountLog(firstRecords, slog.LevelWarn, alertMsg, map[string]string{"reason": reason, "path": path}); got != 1 {
			t.Fatalf("first round %s warns = %d, want 1", reason, got)
		}
	}

	// 第 2 轮：追加普通消息触发重解析，Warn 不增加且两个原因都出现 Debug。
	appendDSHAlertLine(t, home, sessionID, cwd, dshAlertOrdinaryMessage(4, ts+1000))
	second := &testLogHandler{}
	if _, err := c.Collect(ctx, CollectRequest{}, slog.New(second)); err != nil {
		t.Fatalf("reparsed collect: %v", err)
	}
	secondRecords := dshLogRecords(second)
	for _, reason := range []string{"inconsistent-total", "invalid-summary"} {
		if got := dshCountLog(secondRecords, slog.LevelWarn, alertMsg, map[string]string{"reason": reason}); got != 0 {
			t.Fatalf("reparsed round %s warns = %d, want 0", reason, got)
		}
		if got := dshCountLog(secondRecords, slog.LevelDebug, alertMsg, map[string]string{"reason": reason, "path": path}); got != 1 {
			t.Fatalf("reparsed round %s debugs = %d, want 1", reason, got)
		}
	}

	// 第 3 轮：再追加一行新的 inconsistent-total 样本，count 随本轮实际值变为 2，仍是 Debug。
	appendDSHAlertLine(t, home, sessionID, cwd,
		dshCompactionAlertLine("ok2", 5, ts+2000, `"inputTokens":5,"totalTokens":50`))
	third := &testLogHandler{}
	if _, err := c.Collect(ctx, CollectRequest{}, slog.New(third)); err != nil {
		t.Fatalf("third collect: %v", err)
	}
	thirdRecords := dshLogRecords(third)
	if got := dshCountLog(thirdRecords, slog.LevelWarn, alertMsg, map[string]string{"reason": "inconsistent-total"}); got != 0 {
		t.Fatalf("third round inconsistent-total warns = %d, want 0", got)
	}
	if got := dshCountLog(thirdRecords, slog.LevelDebug, alertMsg, map[string]string{"reason": "inconsistent-total", "count": "2"}); got != 1 {
		t.Fatalf("third round inconsistent-total debugs(count=2) = %d, want 1", got)
	}
}

// TestDSHCompactionAlertsKeepDistinctKeysSeparate：不同 compaction id 的冲突、
// 同一诊断原因出现在不同日志路径，各自独立 Warn，互不吞掉。
func TestDSHCompactionAlertsKeepDistinctKeysSeparate(t *testing.T) {
	const ts int64 = 1700000002000
	const conflictMsg = "conflicting dsh compaction summaries"
	const diagMsg = "dsh compaction summary diagnostic"
	home := newDSHHome(t)
	conflict := func(sessionID, cwd, id string, input int) {
		t.Helper()
		content := dshHeaderJSONCwd(4, sessionID, cwd) +
			dshAlertOrdinaryMessage(1, ts-1000) +
			fmt.Sprintf(`{"type":"compaction/summary","seq":2,"time":%d,"data":{"compactionId":%q,"usage":{"inputTokens":%d,"outputTokens":9,"cacheReadTokens":37,"cacheWriteTokens":6}}}`+"\n", ts, id, input)
		writeDSHSession(t, home, sessionID, cwd, content, dshFixtureOpts{})
	}
	conflict("session-keys-a", "/tmp/keys-a", "c1", 31)
	conflict("session-keys-b", "/tmp/keys-b", "c1", 41)
	conflict("session-keys-c", "/tmp/keys-c", "c2", 31)
	conflict("session-keys-d", "/tmp/keys-d", "c2", 41)
	for _, session := range []struct {
		id, cwd string
	}{
		{"session-keys-x", "/tmp/keys-x"},
		{"session-keys-y", "/tmp/keys-y"},
	} {
		content := dshHeaderJSONCwd(4, session.id, session.cwd) +
			dshAlertOrdinaryMessage(1, ts-1000) +
			dshCompactionAlertLine("same-id", 2, ts, `"inputTokens":7,"totalTokens":70`)
		writeDSHSession(t, home, session.id, session.cwd, content, dshFixtureOpts{})
	}
	xPath := filepath.Join(home, "sessions", dshProjectKey("/tmp/keys-x"), "session-keys-x", "session.v4.jsonl")
	yPath := filepath.Join(home, "sessions", dshProjectKey("/tmp/keys-y"), "session-keys-y", "session.v4.jsonl")

	c := newDSHTestCollector(t, home)
	first := &testLogHandler{}
	if _, err := c.Collect(context.Background(), CollectRequest{}, slog.New(first)); err != nil {
		t.Fatalf("collect: %v", err)
	}
	records := dshLogRecords(first)
	for _, id := range []string{"dsh:compaction:c1", "dsh:compaction:c2"} {
		if got := dshCountLog(records, slog.LevelWarn, conflictMsg, map[string]string{"id": id}); got != 1 {
			t.Fatalf("conflict %s warns = %d, want 1", id, got)
		}
	}
	if got := dshCountLogTotal(records, slog.LevelWarn, conflictMsg); got != 2 {
		t.Fatalf("total conflict warns = %d, want 2", got)
	}
	for _, path := range []string{xPath, yPath} {
		if got := dshCountLog(records, slog.LevelWarn, diagMsg, map[string]string{"reason": "inconsistent-total", "path": path}); got != 1 {
			t.Fatalf("diagnostic warns for %s = %d, want 1", path, got)
		}
	}
}
