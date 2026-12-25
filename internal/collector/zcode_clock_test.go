package collector

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// 本文件覆盖 ZCode collector 的「系统时钟回拨后增量游标恢复」行为：用 SetNowFunc
// 注入固定时钟，确定性复现「先在未来采集、再把时钟拨回」场景。口径：completed_at
// 与 cursor.Value 均为毫秒 int64；回拨判定为 cursor.Value > now（严格大于），恢复
// 动作是退回零值游标做一次幂等重扫，游标推进只用 <= now 的行。

// insertZCodeClockUsage 按时钟回拨测试的统一模板插入一行 completed model_usage。
func insertZCodeClockUsage(t *testing.T, dbPath, id string, completedAt int64) {
	t.Helper()
	insertZCodeUsage(t, dbPath, zcodeUsageRow{
		id: id, sessionID: "sess-1", model: "M", provider: "p1", status: "completed",
		startedAt: completedAt, completedAt: completedAt,
		input: 100, inputSet: true, output: 10, outputSet: true,
		computedTotal: 110, computedTotalSet: true,
	})
}

// minutesMS 把分钟数换算成毫秒：day1MS 返回毫秒时间戳，而 time.Duration 是纳秒，
// 相加前必须先换算单位，否则时间点会被推到多年以后。
func minutesMS(n int64) int64 { return n * int64(time.Minute/time.Millisecond) }

// TestZCodeCollector_FutureCursorRewindsAndRecovers 核心闭环：13:00 采集把游标推进到
// r1 后把时钟拨回 12:06，持久化游标(13:00) > now → 恰好一条 Warn 并退回零值幂等重扫
// （r1、r2 都产出），游标只用 <= now 的 r2 重建；下一轮不再告警，r1 照常产出但不推进游标。
func TestZCodeCollector_FutureCursorRewindsAndRecovers(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "db.sqlite")
	createTestZCodeDB(t, dbPath)
	insertZCodeSession(t, dbPath, zcodeSessionRow{id: "sess-1", directory: "/p"})

	tsFuture := day1MS(13)
	tsRewound := day1MS(12) + minutesMS(5)
	nowFuture := day1MS(13) + minutesMS(30)
	nowRewound := day1MS(12) + minutesMS(6)

	insertZCodeClockUsage(t, dbPath, "r1", tsFuture)
	c := newTestZCodeCollector(t, dbPath)

	// 步骤 A：时钟在 tsFuture 之后，零值游标增量采集 → 产出 r1，游标推进到 r1。
	c.SetNowFunc(func() time.Time { return time.UnixMilli(nowFuture) })
	rA, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors:     map[string]model.SyncCursor{SyncSourceZCodeModelUsage: {}},
	}, slog.Default())
	if err != nil {
		t.Fatalf("步骤 A Collect 失败: %v", err)
	}
	if _, ok := msgByID(rA.Messages)["r1"]; !ok {
		t.Fatalf("步骤 A 应产出 r1，实际 %d 条消息", len(rA.Messages))
	}
	wantA := model.SyncCursor{Value: tsFuture, ID: "r1"}
	gotA, ok := rA.NextCursors[SyncSourceZCodeModelUsage]
	if !ok {
		t.Fatalf("步骤 A 增量模式应设置 NextCursors[%s]", SyncSourceZCodeModelUsage)
	}
	if gotA != wantA {
		t.Errorf("步骤 A NextCursor = {%d,%q}, want {%d,%q}", gotA.Value, gotA.ID, wantA.Value, wantA.ID)
	}

	// 步骤 B：插入 12:05 的 r2 后把时钟拨回 12:06 → 游标(13:00) > now，恰好一条
	// Warn，退回零值重扫 r1+r2，游标只用 <= now 的 r2 重建。
	insertZCodeClockUsage(t, dbPath, "r2", tsRewound)
	c.SetNowFunc(func() time.Time { return time.UnixMilli(nowRewound) })
	hB := &warnCaptureHandler{}
	rB, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors:     map[string]model.SyncCursor{SyncSourceZCodeModelUsage: {Value: tsFuture, ID: "r1"}},
	}, slog.New(hB))
	if err != nil {
		t.Fatalf("步骤 B Collect 失败: %v", err)
	}
	msgsB := msgByID(rB.Messages)
	if _, ok := msgsB["r1"]; !ok {
		t.Errorf("步骤 B 幂等重扫应重新产出 r1，实际 %d 条消息", len(rB.Messages))
	}
	if _, ok := msgsB["r2"]; !ok {
		t.Errorf("步骤 B 应产出回拨期间写入的 r2，实际 %d 条消息", len(rB.Messages))
	}
	wantB := model.SyncCursor{Value: tsRewound, ID: "r2"}
	gotB, ok := rB.NextCursors[SyncSourceZCodeModelUsage]
	if !ok {
		t.Fatalf("步骤 B 增量模式应设置 NextCursors[%s]", SyncSourceZCodeModelUsage)
	}
	if gotB != wantB {
		t.Errorf("步骤 B NextCursor = {%d,%q}, want {%d,%q}（只用 <= now 的行推进）",
			gotB.Value, gotB.ID, wantB.Value, wantB.ID)
	}
	if len(hB.records) != 1 {
		t.Fatalf("步骤 B 应恰好 1 条 Warn，实际 %d 条", len(hB.records))
	}
	const wantWarnMsg = "ZCode cursor ahead of system clock, rewinding for idempotent full rescan"
	if hB.records[0].Message != wantWarnMsg {
		t.Errorf("步骤 B Warn Message = %q, want %q", hB.records[0].Message, wantWarnMsg)
	}
	attrs := map[string]slog.Value{}
	hB.records[0].Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value; return true })
	if len(attrs) != 5 {
		t.Errorf("步骤 B Warn 属性数 = %d, want 5: %v", len(attrs), attrs)
	}
	if v := attrs["client"]; v.String() != "zcode" {
		t.Errorf("步骤 B Warn client = %v, want zcode", v)
	}
	if v := attrs["source"]; v.String() != SyncSourceZCodeModelUsage {
		t.Errorf("步骤 B Warn source = %v, want %s", v, SyncSourceZCodeModelUsage)
	}
	if v := attrs["cursor_value"]; v.Int64() != tsFuture {
		t.Errorf("步骤 B Warn cursor_value = %v, want %d", v, tsFuture)
	}
	if v := attrs["cursor_id"]; v.String() != "r1" {
		t.Errorf("步骤 B Warn cursor_id = %v, want r1", v)
	}
	if v := attrs["now"]; v.Int64() != nowRewound {
		t.Errorf("步骤 B Warn now = %v, want %d", v, nowRewound)
	}

	// 步骤 C：游标已重建为 {12:05,r2}（<= now）→ 不再告警；r1(13:00 > now) 照常
	// 产出但不得把游标推回未来。
	hC := &warnCaptureHandler{}
	rC, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors:     map[string]model.SyncCursor{SyncSourceZCodeModelUsage: {Value: tsRewound, ID: "r2"}},
	}, slog.New(hC))
	if err != nil {
		t.Fatalf("步骤 C Collect 失败: %v", err)
	}
	msgsC := msgByID(rC.Messages)
	if _, ok := msgsC["r1"]; !ok {
		t.Errorf("步骤 C 应重读未来行 r1，实际 %d 条消息", len(rC.Messages))
	}
	if _, ok := msgsC["r2"]; ok {
		t.Errorf("步骤 C 游标已越过 r2，不应重复产出，实际 %d 条消息", len(rC.Messages))
	}
	wantC := model.SyncCursor{Value: tsRewound, ID: "r2"}
	gotC, ok := rC.NextCursors[SyncSourceZCodeModelUsage]
	if !ok {
		t.Fatalf("步骤 C 增量模式应设置 NextCursors[%s]", SyncSourceZCodeModelUsage)
	}
	if gotC != wantC {
		t.Errorf("步骤 C NextCursor = {%d,%q}, want 保持 {%d,%q}（r1 > now 不推进）",
			gotC.Value, gotC.ID, wantC.Value, wantC.ID)
	}
	if len(hC.records) != 0 {
		t.Fatalf("步骤 C 游标已恢复，不应告警，实际 %d 条 Warn", len(hC.records))
	}
}

// TestZCodeCollector_FutureCursorRewindToZeroWhenNoRowsAtOrBeforeNow：回拨后库中没有
// 任何 <= now 的行时，重扫无可推进的行 → NextCursor 归零 {0,""}，engine 写回即清掉
// 未来游标；未来行 r1 照常产出，并告警一次。
func TestZCodeCollector_FutureCursorRewindToZeroWhenNoRowsAtOrBeforeNow(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "db.sqlite")
	createTestZCodeDB(t, dbPath)
	insertZCodeSession(t, dbPath, zcodeSessionRow{id: "sess-1", directory: "/p"})

	tsFuture := day1MS(13)
	insertZCodeClockUsage(t, dbPath, "r1", tsFuture)

	// 第一次：时钟在 r1 之后 → 游标推进到 r1（复现未来游标的来源）。
	c := newTestZCodeCollector(t, dbPath)
	c.SetNowFunc(func() time.Time { return time.UnixMilli(tsFuture + minutesMS(1)) })
	rFirst, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors:     map[string]model.SyncCursor{SyncSourceZCodeModelUsage: {}},
	}, slog.Default())
	if err != nil {
		t.Fatalf("第一次 Collect 失败: %v", err)
	}
	wantFirst := model.SyncCursor{Value: tsFuture, ID: "r1"}
	gotFirst, ok := rFirst.NextCursors[SyncSourceZCodeModelUsage]
	if !ok || gotFirst != wantFirst {
		t.Fatalf("第一次 NextCursor = {%d,%q} (ok=%v), want {%d,r1}", gotFirst.Value, gotFirst.ID, ok, tsFuture)
	}

	// 第二次：时钟拨回 12:00，库中没有任何 <= now 的行 → 告警一次、产出 r1、游标归零。
	c.SetNowFunc(func() time.Time { return time.UnixMilli(day1MS(12)) })
	h := &warnCaptureHandler{}
	rSecond, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors:     map[string]model.SyncCursor{SyncSourceZCodeModelUsage: {Value: tsFuture, ID: "r1"}},
	}, slog.New(h))
	if err != nil {
		t.Fatalf("回拨后 Collect 失败: %v", err)
	}
	if _, ok := msgByID(rSecond.Messages)["r1"]; !ok {
		t.Errorf("重扫应照常产出未来行 r1，实际 %d 条消息", len(rSecond.Messages))
	}
	got, ok := rSecond.NextCursors[SyncSourceZCodeModelUsage]
	if !ok {
		t.Fatalf("增量模式应设置 NextCursors[%s]", SyncSourceZCodeModelUsage)
	}
	if got != (model.SyncCursor{}) {
		t.Errorf("无任何 <= now 的行时 NextCursor 应归零，实际 {%d,%q}", got.Value, got.ID)
	}
	if len(h.records) != 1 {
		t.Fatalf("应恰好 1 条 Warn，实际 %d 条", len(h.records))
	}
}

// TestZCodeCollector_FutureRowsDoNotAdvanceCursorWithoutRewind：正常路径（cursor <= now）
// 与未来行共存——不告警、不重扫；未来行照常产出消息，但不推进游标。
func TestZCodeCollector_FutureRowsDoNotAdvanceCursorWithoutRewind(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "db.sqlite")
	createTestZCodeDB(t, dbPath)
	insertZCodeSession(t, dbPath, zcodeSessionRow{id: "sess-1", directory: "/p"})

	tsOld := day1MS(12) + minutesMS(1)
	tsFuture := day1MS(13)
	now := day1MS(12) + minutesMS(10)
	insertZCodeClockUsage(t, dbPath, "a-old", tsOld)
	insertZCodeClockUsage(t, dbPath, "z-future", tsFuture)

	c := newTestZCodeCollector(t, dbPath)
	c.SetNowFunc(func() time.Time { return time.UnixMilli(now) })
	h := &warnCaptureHandler{}
	r, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors:     map[string]model.SyncCursor{SyncSourceZCodeModelUsage: {Value: tsOld, ID: "a-old"}},
	}, slog.New(h))
	if err != nil {
		t.Fatalf("Collect 失败: %v", err)
	}
	if _, ok := msgByID(r.Messages)["z-future"]; !ok {
		t.Errorf("未来行 z-future 应照常产出消息，实际 %d 条", len(r.Messages))
	}
	want := model.SyncCursor{Value: tsOld, ID: "a-old"}
	got, ok := r.NextCursors[SyncSourceZCodeModelUsage]
	if !ok {
		t.Fatalf("增量模式应设置 NextCursors[%s]", SyncSourceZCodeModelUsage)
	}
	if got != want {
		t.Errorf("未来行不得推进游标: got {%d,%q}, want 保持 {%d,%q}", got.Value, got.ID, want.Value, want.ID)
	}
	if len(h.records) != 0 {
		t.Fatalf("cursor.Value <= now 属正常路径，不应告警，实际 %d 条 Warn", len(h.records))
	}
}

// TestZCodeCollector_NonIncrementalIgnoresFutureCursor：全量模式（Incremental=false）
// 不读增量游标——Cursors 里即使放了超过系统时钟的游标，也不告警、不设置
// NextCursors，消息全量产出。
func TestZCodeCollector_NonIncrementalIgnoresFutureCursor(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "db.sqlite")
	createTestZCodeDB(t, dbPath)
	insertZCodeSession(t, dbPath, zcodeSessionRow{id: "sess-1", directory: "/p"})

	insertZCodeClockUsage(t, dbPath, "r1", day1MS(13))

	c := newTestZCodeCollector(t, dbPath)
	// 时钟拨到比数据行更早：若全量模式误做游标回拨检测，day1MS(20) > now 必然告警，
	// 本测试即失败。
	c.SetNowFunc(func() time.Time { return time.UnixMilli(day1MS(8)) })
	h := &warnCaptureHandler{}
	r, err := c.Collect(context.Background(), CollectRequest{
		Incremental: false,
		Cursors:     map[string]model.SyncCursor{SyncSourceZCodeModelUsage: {Value: day1MS(20), ID: "zzz-future"}},
	}, slog.New(h))
	if err != nil {
		t.Fatalf("Collect 失败: %v", err)
	}
	if _, ok := msgByID(r.Messages)["r1"]; !ok {
		t.Errorf("全量模式应产出 r1，实际 %d 条消息", len(r.Messages))
	}
	if len(r.NextCursors) != 0 {
		t.Errorf("全量模式不应设置 NextCursors，实际 %d 项", len(r.NextCursors))
	}
	if len(h.records) != 0 {
		t.Fatalf("全量模式不做游标回拨检测，不应告警，实际 %d 条 Warn", len(h.records))
	}
}
