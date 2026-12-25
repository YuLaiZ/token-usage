package collector

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// ===== 系统时钟回拨后增量游标恢复（OpenCode V1 / V2 布局）=====
//
// 被测合同（opencode.go / opencode_v2.go）：
//   1. Incremental 且持久化 message 游标 > 当前时钟（严格大于）→ 打一条
//      Warn，游标起点退回零值做一次幂等全量重扫；
//   2. 游标推进只认 time_updated <= now 的行：仍落在未来的行照常产出
//      Message，但不把游标推回未来；
//   3. 重扫后没有任何 <= now 的行时 NextCursor 为零值 {Value:0, ID:""}；
//   4. event（rowid）与 layout（0/1/2）游标不是时间型，不参与判定也不被改写。

// ocFixedClock 返回注入 SetNowFunc 的固定时钟（毫秒时间戳）。
func ocFixedClock(ms int64) func() time.Time {
	return func() time.Time { return time.UnixMilli(ms) }
}

// assertOCNoWarn 断言未产生任何 Warn 及以上级别日志。
func assertOCNoWarn(t *testing.T, h *warnCaptureHandler) {
	t.Helper()
	if len(h.records) != 0 {
		t.Fatalf("不应产生 Warn，实际 %d 条: %v", len(h.records), h.records)
	}
}

// assertOCRewindWarn 断言恰好一条「未来游标回拨」Warn，Message 与 5 个属性
// （client/source/cursor_value/cursor_id/now）精确匹配。
func assertOCRewindWarn(t *testing.T, h *warnCaptureHandler, cursorValue int64, cursorID string, now int64) {
	t.Helper()
	if len(h.records) != 1 {
		t.Fatalf("期望恰好 1 条 Warn，实际 %d 条: %v", len(h.records), h.records)
	}
	const wantMsg = "OpenCode message cursor ahead of system clock, rewinding for idempotent full rescan"
	rec := h.records[0]
	if rec.Message != wantMsg {
		t.Fatalf("Warn Message = %q, want %q", rec.Message, wantMsg)
	}
	got := make(map[string]slog.Value)
	rec.Attrs(func(a slog.Attr) bool {
		got[a.Key] = a.Value
		return true
	})
	if len(got) != 5 {
		t.Fatalf("Warn 属性数 = %d, want 5: %v", len(got), got)
	}
	if v, ok := got["client"]; !ok || v.String() != "opencode" {
		t.Fatalf("Warn client = %v, want opencode", got["client"])
	}
	if v, ok := got["source"]; !ok || v.String() != SyncSourceOpenCodeMessage {
		t.Fatalf("Warn source = %v, want %q", got["source"], SyncSourceOpenCodeMessage)
	}
	if v, ok := got["cursor_value"]; !ok || v.Int64() != cursorValue {
		t.Fatalf("Warn cursor_value = %v, want %d", got["cursor_value"], cursorValue)
	}
	if v, ok := got["cursor_id"]; !ok || v.String() != cursorID {
		t.Fatalf("Warn cursor_id = %v, want %q", got["cursor_id"], cursorID)
	}
	if v, ok := got["now"]; !ok || v.Int64() != now {
		t.Fatalf("Warn now = %v, want %d", got["now"], now)
	}
}

// V1-1：完整回拨-恢复闭环。未来采集推进游标到 13:00 → 时钟拨回后新写入的
// 12:05 行低于旧游标 → 触发回拨告警与零值重扫，补回 12:05 行并把游标重建为
// {12:05,"m-rewound"}；event rowid 游标保持不变、V1×V1 增量轮不重写布局标记；
// 恢复后下一轮 0 告警。
func TestOpenCodeCollector_FutureMessageCursorRewindsAndRecovers(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "opencode.db")
	createTestOpenCodeDB(t, dbPath)
	insertOCSession(t, dbPath, ocSessionRow{
		id: "sess-1", directory: "/proj/a", title: "T1",
		model: `{"id":"m1","providerID":"anthropic"}`,
	})
	futureTS := ocDateMS(2026, 7, 1, 13, 0)
	insertOCMessage(t, dbPath, ocMessageRow{id: "m-future", sessionID: "sess-1", timeUpdated: futureTS,
		info: ocCompletedInfo("m-future", "sess-1", "m1", "anthropic", futureTS, 100, 60, 40)})
	// 让 event 游标非零：验证 rowid 游标不受时钟影响。
	insertOCEvent(t, dbPath, ocEventRow{id: "evt-1", aggregateID: "sess-1", eventType: "message.updated.1",
		info: ocCompletedInfo("m-future", "sess-1", "m1", "anthropic", futureTS, 100, 60, 40)})

	c := newTestOpenCodeCollector(t, dbPath, "../../testdata")
	c.SetNowFunc(ocFixedClock(ocDateMS(2026, 7, 1, 13, 30)))

	// 第 1 轮：Cursors 全零，正常采集 m-future；message 游标推进到 13:00，
	// event 游标推进到 high-water rowid=1，首轮 ""×V1 写布局标记 V1。
	res1 := ocCollect(t, c, CollectRequest{Incremental: true})
	if _, ok := ocMsgsByID(res1.Messages)["m-future"]; !ok {
		t.Fatalf("第 1 轮应采集 m-future: %v", ocSortedTS(res1.Messages))
	}
	wantMsgCursor := model.SyncCursor{Value: futureTS, ID: "m-future"}
	if got := res1.NextCursors[SyncSourceOpenCodeMessage]; got != wantMsgCursor {
		t.Fatalf("第 1 轮 message cursor = %+v, want %+v", got, wantMsgCursor)
	}
	wantEvtCursor := model.SyncCursor{Value: 1, ID: "evt-1"}
	if got := res1.NextCursors[SyncSourceOpenCodeEvent]; got != wantEvtCursor {
		t.Fatalf("第 1 轮 event cursor = %+v, want high-water %+v（rowid=1）", got, wantEvtCursor)
	}
	if got := res1.NextCursors[SyncSourceOpenCodeLayout].Value; got != ocLayoutMarkV1 {
		t.Fatalf("第 1 轮 layout mark = %d, want %d（零标记 ×V1 首轮写标记）", got, ocLayoutMarkV1)
	}

	// 第 2 轮：插回拨期间写入的行，时钟拨回 12:06。持久化游标(13:00) > now
	// → 回拨告警 + 游标退回零值幂等重扫。
	rewoundTS := ocDateMS(2026, 7, 1, 12, 5)
	insertOCMessage(t, dbPath, ocMessageRow{id: "m-rewound", sessionID: "sess-1", timeUpdated: rewoundTS,
		info: ocCompletedInfo("m-rewound", "sess-1", "m1", "anthropic", rewoundTS, 200, 120, 80)})
	nowTS := ocDateMS(2026, 7, 1, 12, 6)
	c.SetNowFunc(ocFixedClock(nowTS))
	h := &warnCaptureHandler{}
	res2, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors: map[string]model.SyncCursor{
			SyncSourceOpenCodeMessage: res1.NextCursors[SyncSourceOpenCodeMessage],
			SyncSourceOpenCodeEvent:   res1.NextCursors[SyncSourceOpenCodeEvent],
			SyncSourceOpenCodeLayout:  res1.NextCursors[SyncSourceOpenCodeLayout],
		},
	}, slog.New(h))
	if err != nil {
		t.Fatalf("第 2 轮 Collect 失败: %v", err)
	}
	byID2 := ocMsgsByID(res2.Messages)
	if _, ok := byID2["m-future"]; !ok {
		t.Fatalf("重扫应再次产出 m-future: %v", ocSortedTS(res2.Messages))
	}
	if _, ok := byID2["m-rewound"]; !ok {
		t.Fatalf("重扫应补回回拨期间写入的 m-rewound: %v", ocSortedTS(res2.Messages))
	}
	wantRewound := model.SyncCursor{Value: rewoundTS, ID: "m-rewound"}
	if got := res2.NextCursors[SyncSourceOpenCodeMessage]; got != wantRewound {
		t.Fatalf("第 2 轮 message cursor = %+v, want %+v（只用 <= now 的行推进）", got, wantRewound)
	}
	// event（rowid）游标不是时间型，保持输入值不参与回拨判定。
	if got := res2.NextCursors[SyncSourceOpenCodeEvent]; got != res1.NextCursors[SyncSourceOpenCodeEvent] {
		t.Fatalf("第 2 轮 event cursor = %+v, want 保持 %+v", got, res1.NextCursors[SyncSourceOpenCodeEvent])
	}
	// V1×V1 增量轮不重写布局标记。
	if _, ok := res2.NextCursors[SyncSourceOpenCodeLayout]; ok {
		t.Fatalf("V1×V1 增量轮不应重写布局标记")
	}
	assertOCRewindWarn(t, h, futureTS, "m-future", nowTS)

	// 第 3 轮：游标已回到 12:05，后续增量正常：仍捕获未来的 m-future（游标
	// 不被其推进）、不重复 m-rewound，且无告警。
	h2 := &warnCaptureHandler{}
	res3, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors: map[string]model.SyncCursor{
			SyncSourceOpenCodeMessage: res2.NextCursors[SyncSourceOpenCodeMessage],
			SyncSourceOpenCodeEvent:   res2.NextCursors[SyncSourceOpenCodeEvent],
			SyncSourceOpenCodeLayout:  {Value: ocLayoutMarkV1},
		},
	}, slog.New(h2))
	if err != nil {
		t.Fatalf("第 3 轮 Collect 失败: %v", err)
	}
	byID3 := ocMsgsByID(res3.Messages)
	if _, ok := byID3["m-future"]; !ok {
		t.Fatalf("第 3 轮仍应增量捕获未来的 m-future: %v", ocSortedTS(res3.Messages))
	}
	if _, ok := byID3["m-rewound"]; ok {
		t.Fatalf("第 3 轮不应重复捕获 m-rewound: %v", ocSortedTS(res3.Messages))
	}
	if got := res3.NextCursors[SyncSourceOpenCodeMessage]; got != wantRewound {
		t.Fatalf("第 3 轮 message cursor = %+v, want 保持 %+v", got, wantRewound)
	}
	assertOCNoWarn(t, h2)
}

// V1-2：回拨后库中没有任何 <= now 的行——重扫照常产出未来行，但游标退回
// 零值 {Value:0, ID:""}，并打恰好一条回拨告警。
func TestOpenCodeCollector_FutureMessageCursorRewindToZeroWhenNoRowsAtOrBeforeNow(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "opencode.db")
	createTestOpenCodeDB(t, dbPath)
	insertOCSession(t, dbPath, ocSessionRow{
		id: "sess-1", directory: "/proj/a", title: "T1",
		model: `{"id":"m1","providerID":"anthropic"}`,
	})
	futureTS := ocDateMS(2026, 7, 1, 13, 0)
	insertOCMessage(t, dbPath, ocMessageRow{id: "m-future", sessionID: "sess-1", timeUpdated: futureTS,
		info: ocCompletedInfo("m-future", "sess-1", "m1", "anthropic", futureTS, 100, 60, 40)})

	c := newTestOpenCodeCollector(t, dbPath, "../../testdata")
	c.SetNowFunc(ocFixedClock(ocDateMS(2026, 7, 1, 13, 1)))
	res1 := ocCollect(t, c, CollectRequest{Incremental: true})
	wantMsgCursor := model.SyncCursor{Value: futureTS, ID: "m-future"}
	if got := res1.NextCursors[SyncSourceOpenCodeMessage]; got != wantMsgCursor {
		t.Fatalf("第 1 轮 message cursor = %+v, want %+v", got, wantMsgCursor)
	}

	nowTS := ocDateMS(2026, 7, 1, 12, 0)
	c.SetNowFunc(ocFixedClock(nowTS))
	h := &warnCaptureHandler{}
	res2, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors:     res1.NextCursors,
	}, slog.New(h))
	if err != nil {
		t.Fatalf("回拨轮 Collect 失败: %v", err)
	}
	if _, ok := ocMsgsByID(res2.Messages)["m-future"]; !ok {
		t.Fatalf("重扫仍应产出 m-future: %v", ocSortedTS(res2.Messages))
	}
	if got := res2.NextCursors[SyncSourceOpenCodeMessage]; got != (model.SyncCursor{}) {
		t.Fatalf("message cursor = %+v, want 零值（无任何 <= now 的行）", got)
	}
	assertOCRewindWarn(t, h, futureTS, "m-future", nowTS)
}

// V1-3：正常增量（cursor <= now）遇到未来行——不触发回拨告警，未来行照常
// 产出消息，但游标保持输入值不被推进。
func TestOpenCodeCollector_FutureRowsDoNotAdvanceMessageCursorWithoutRewind(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "opencode.db")
	createTestOpenCodeDB(t, dbPath)
	insertOCSession(t, dbPath, ocSessionRow{
		id: "sess-1", directory: "/proj/a", title: "T1",
		model: `{"id":"m1","providerID":"anthropic"}`,
	})
	oldTS := ocDateMS(2026, 7, 1, 12, 1)
	insertOCMessage(t, dbPath, ocMessageRow{id: "a-old", sessionID: "sess-1", timeUpdated: oldTS,
		info: ocCompletedInfo("a-old", "sess-1", "m1", "anthropic", oldTS, 10, 6, 4)})
	futureTS := ocDateMS(2026, 7, 1, 13, 0)
	insertOCMessage(t, dbPath, ocMessageRow{id: "z-future", sessionID: "sess-1", timeUpdated: futureTS,
		info: ocCompletedInfo("z-future", "sess-1", "m1", "anthropic", futureTS, 20, 12, 8)})

	c := newTestOpenCodeCollector(t, dbPath, "../../testdata")
	c.SetNowFunc(ocFixedClock(ocDateMS(2026, 7, 1, 12, 10)))
	h := &warnCaptureHandler{}
	res, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors: map[string]model.SyncCursor{
			SyncSourceOpenCodeMessage: {Value: oldTS, ID: "a-old"},
			SyncSourceOpenCodeLayout:  {Value: ocLayoutMarkV1},
		},
	}, slog.New(h))
	if err != nil {
		t.Fatalf("Collect 失败: %v", err)
	}
	if _, ok := ocMsgsByID(res.Messages)["z-future"]; !ok {
		t.Fatalf("未来行应照常产出: %v", ocSortedTS(res.Messages))
	}
	want := model.SyncCursor{Value: oldTS, ID: "a-old"}
	if got := res.NextCursors[SyncSourceOpenCodeMessage]; got != want {
		t.Fatalf("message cursor = %+v, want 保持 %+v（未来行不推进游标）", got, want)
	}
	assertOCNoWarn(t, h)
}

// V2-1：纯 V2 库（仅 session_v2 + session_message，无 event 表）的回拨-恢复
// 闭环。""×V2 兜底轮建立游标后，回拨触发 V2×V2 正常增量的零值重扫与告警，
// 游标重建为 {12:05,"v2-rewound"} 且不重写布局标记。
func TestOpenCodeV2_NoEventTable_FutureMessageCursorRewindsAndRecovers(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "opencode.db")
	if err := mkdirAllForTest(filepath.Dir(dbPath)); err != nil {
		t.Fatal(err)
	}
	// ocV2TablesDDL 仅含 session_v2 + session_message 两表，天然没有 event 表。
	if err := execTestDB(t, dbPath, ocV2TablesDDL); err != nil {
		t.Fatal(err)
	}
	insertOCSessionV2(t, dbPath, ocSessionV2Row{id: "s2", directory: "/proj/v2", title: "V2T"})
	futureTS := ocDateMS(2026, 7, 1, 13, 0)
	insertOCV2Message(t, dbPath, ocV2MessageRow{id: "v2-future", sessionID: "s2",
		timeCreated: futureTS, timeUpdated: futureTS, msgType: "assistant",
		data: ocV2AssistantData("v2-future", "s2", futureTS, futureTS, 100, 100, 0, 0, 0, 0, "")})

	c := newTestOpenCodeCollector(t, dbPath, "../../testdata")
	c.SetNowFunc(ocFixedClock(ocDateMS(2026, 7, 1, 13, 30)))

	// 第 1 轮：""×V2 兜底轮：游标重建为 13:00、布局标记 V2。
	res1 := ocCollect(t, c, CollectRequest{Incremental: true})
	if _, ok := ocMsgsByID(res1.Messages)["v2-future"]; !ok {
		t.Fatalf("第 1 轮应采集 v2-future: %v", ocSortedTS(res1.Messages))
	}
	wantMsgCursor := model.SyncCursor{Value: futureTS, ID: "v2-future"}
	if got := res1.NextCursors[SyncSourceOpenCodeMessage]; got != wantMsgCursor {
		t.Fatalf("第 1 轮 message cursor = %+v, want %+v", got, wantMsgCursor)
	}
	if got := res1.NextCursors[SyncSourceOpenCodeLayout].Value; got != ocLayoutMarkV2 {
		t.Fatalf("第 1 轮 layout mark = %d, want %d（零标记 ×V2 兜底轮写标记）", got, ocLayoutMarkV2)
	}

	// 第 2 轮：插回拨期间写入的行，时钟拨回 12:06。V2×V2 正常增量触发回拨。
	rewoundTS := ocDateMS(2026, 7, 1, 12, 5)
	insertOCV2Message(t, dbPath, ocV2MessageRow{id: "v2-rewound", sessionID: "s2",
		timeCreated: rewoundTS, timeUpdated: rewoundTS, msgType: "assistant",
		data: ocV2AssistantData("v2-rewound", "s2", rewoundTS, rewoundTS, 200, 120, 80, 0, 0, 0, "")})
	nowTS := ocDateMS(2026, 7, 1, 12, 6)
	c.SetNowFunc(ocFixedClock(nowTS))
	h := &warnCaptureHandler{}
	res2, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors: map[string]model.SyncCursor{
			SyncSourceOpenCodeMessage: res1.NextCursors[SyncSourceOpenCodeMessage],
			SyncSourceOpenCodeLayout:  res1.NextCursors[SyncSourceOpenCodeLayout],
		},
	}, slog.New(h))
	if err != nil {
		t.Fatalf("第 2 轮 Collect 失败: %v", err)
	}
	byID2 := ocMsgsByID(res2.Messages)
	if _, ok := byID2["v2-future"]; !ok {
		t.Fatalf("重扫应再次产出 v2-future: %v", ocSortedTS(res2.Messages))
	}
	if _, ok := byID2["v2-rewound"]; !ok {
		t.Fatalf("重扫应补回回拨期间写入的 v2-rewound: %v", ocSortedTS(res2.Messages))
	}
	wantRewound := model.SyncCursor{Value: rewoundTS, ID: "v2-rewound"}
	if got := res2.NextCursors[SyncSourceOpenCodeMessage]; got != wantRewound {
		t.Fatalf("第 2 轮 message cursor = %+v, want %+v（只用 <= now 的行推进）", got, wantRewound)
	}
	if _, ok := res2.NextCursors[SyncSourceOpenCodeLayout]; ok {
		t.Fatalf("V2×V2 增量轮不应重写布局标记")
	}
	assertOCRewindWarn(t, h, futureTS, "v2-future", nowTS)

	// 第 3 轮：恢复后正常增量：捕获未来的 v2-future、不重复 v2-rewound、
	// 游标保持、0 告警。
	h2 := &warnCaptureHandler{}
	res3, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors: map[string]model.SyncCursor{
			SyncSourceOpenCodeMessage: res2.NextCursors[SyncSourceOpenCodeMessage],
			SyncSourceOpenCodeLayout:  {Value: ocLayoutMarkV2},
		},
	}, slog.New(h2))
	if err != nil {
		t.Fatalf("第 3 轮 Collect 失败: %v", err)
	}
	byID3 := ocMsgsByID(res3.Messages)
	if _, ok := byID3["v2-future"]; !ok {
		t.Fatalf("第 3 轮仍应增量捕获未来的 v2-future: %v", ocSortedTS(res3.Messages))
	}
	if _, ok := byID3["v2-rewound"]; ok {
		t.Fatalf("第 3 轮不应重复捕获 v2-rewound: %v", ocSortedTS(res3.Messages))
	}
	if got := res3.NextCursors[SyncSourceOpenCodeMessage]; got != wantRewound {
		t.Fatalf("第 3 轮 message cursor = %+v, want 保持 %+v", got, wantRewound)
	}
	assertOCNoWarn(t, h2)
}

// V2-2：纯 V2 库回拨后没有任何 <= now 的行——重扫产出未来行、游标退回
// 零值，并打恰好一条回拨告警。
func TestOpenCodeV2_NoEventTable_FutureCursorRewindToZeroWhenNoRowsAtOrBeforeNow(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "opencode.db")
	if err := mkdirAllForTest(filepath.Dir(dbPath)); err != nil {
		t.Fatal(err)
	}
	if err := execTestDB(t, dbPath, ocV2TablesDDL); err != nil {
		t.Fatal(err)
	}
	insertOCSessionV2(t, dbPath, ocSessionV2Row{id: "s2"})
	futureTS := ocDateMS(2026, 7, 1, 13, 0)
	insertOCV2Message(t, dbPath, ocV2MessageRow{id: "v2-future", sessionID: "s2",
		timeCreated: futureTS, timeUpdated: futureTS, msgType: "assistant",
		data: ocV2AssistantData("v2-future", "s2", futureTS, futureTS, 100, 100, 0, 0, 0, 0, "")})

	c := newTestOpenCodeCollector(t, dbPath, "../../testdata")
	c.SetNowFunc(ocFixedClock(ocDateMS(2026, 7, 1, 13, 1)))
	res1 := ocCollect(t, c, CollectRequest{Incremental: true})
	wantMsgCursor := model.SyncCursor{Value: futureTS, ID: "v2-future"}
	if got := res1.NextCursors[SyncSourceOpenCodeMessage]; got != wantMsgCursor {
		t.Fatalf("第 1 轮 message cursor = %+v, want %+v", got, wantMsgCursor)
	}
	if got := res1.NextCursors[SyncSourceOpenCodeLayout].Value; got != ocLayoutMarkV2 {
		t.Fatalf("第 1 轮 layout mark = %d, want %d", got, ocLayoutMarkV2)
	}

	nowTS := ocDateMS(2026, 7, 1, 12, 0)
	c.SetNowFunc(ocFixedClock(nowTS))
	h := &warnCaptureHandler{}
	res2, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors: map[string]model.SyncCursor{
			SyncSourceOpenCodeMessage: res1.NextCursors[SyncSourceOpenCodeMessage],
			SyncSourceOpenCodeLayout:  res1.NextCursors[SyncSourceOpenCodeLayout],
		},
	}, slog.New(h))
	if err != nil {
		t.Fatalf("回拨轮 Collect 失败: %v", err)
	}
	if _, ok := ocMsgsByID(res2.Messages)["v2-future"]; !ok {
		t.Fatalf("重扫仍应产出 v2-future: %v", ocSortedTS(res2.Messages))
	}
	if got := res2.NextCursors[SyncSourceOpenCodeMessage]; got != (model.SyncCursor{}) {
		t.Fatalf("message cursor = %+v, want 零值（无任何 <= now 的行）", got)
	}
	assertOCRewindWarn(t, h, futureTS, "v2-future", nowTS)
}

// V2-3：布局兜底轮与未来游标叠加——混合库（V1 表 + V2 表）+ V1 标记 + 未来
// 持久化游标触发 V1×V2 兜底全量；兜底重建的游标同样只统计 <= now 的行，
// 13:00 的未来行被排除在游标之外。
func TestOpenCodeV2_LayoutFallbackSweepWithFutureCursorCountsOnlyRowsAtOrBeforeNow(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "opencode.db")
	createTestOpenCodeDB(t, dbPath)
	if err := execTestDB(t, dbPath, ocV2TablesDDL); err != nil {
		t.Fatalf("创建 V2 表失败: %v", err)
	}
	insertOCSessionV2(t, dbPath, ocSessionV2Row{id: "s2"})
	pastTS := ocDateMS(2026, 7, 1, 12, 0)
	insertOCV2Message(t, dbPath, ocV2MessageRow{id: "v2-past", sessionID: "s2",
		timeCreated: pastTS, timeUpdated: pastTS, msgType: "assistant",
		data: ocV2AssistantData("v2-past", "s2", pastTS, pastTS, 10, 10, 0, 0, 0, 0, "")})
	farTS := ocDateMS(2026, 7, 1, 13, 0)
	insertOCV2Message(t, dbPath, ocV2MessageRow{id: "v2-far", sessionID: "s2",
		timeCreated: farTS, timeUpdated: farTS, msgType: "assistant",
		data: ocV2AssistantData("v2-far", "s2", farTS, farTS, 20, 20, 0, 0, 0, 0, "")})

	nowTS := ocDateMS(2026, 7, 1, 12, 6)
	c := newTestOpenCodeCollector(t, dbPath, "../../testdata")
	c.SetNowFunc(ocFixedClock(nowTS))
	h := &warnCaptureHandler{}
	// 标记 V1 + 源库已是 V2 → V1×V2 兜底轮；游标 13:30 > now → 回拨告警。
	res, err := c.Collect(context.Background(), CollectRequest{
		Incremental: true,
		Cursors: map[string]model.SyncCursor{
			SyncSourceOpenCodeMessage: {Value: ocDateMS(2026, 7, 1, 13, 30), ID: "old-future"},
			SyncSourceOpenCodeLayout:  {Value: ocLayoutMarkV1},
		},
	}, slog.New(h))
	if err != nil {
		t.Fatalf("Collect 失败: %v", err)
	}
	byID := ocMsgsByID(res.Messages)
	if _, ok := byID["v2-past"]; !ok {
		t.Fatalf("兜底轮应采集 v2-past: %v", ocSortedTS(res.Messages))
	}
	if _, ok := byID["v2-far"]; !ok {
		t.Fatalf("兜底轮应采集 v2-far: %v", ocSortedTS(res.Messages))
	}
	wantPast := model.SyncCursor{Value: pastTS, ID: "v2-past"}
	if got := res.NextCursors[SyncSourceOpenCodeMessage]; got != wantPast {
		t.Fatalf("message cursor = %+v, want %+v（兜底重建也只用 <= now 的行）", got, wantPast)
	}
	if got := res.NextCursors[SyncSourceOpenCodeLayout].Value; got != ocLayoutMarkV2 {
		t.Fatalf("layout mark = %d, want %d（V1×V2 兜底后标记 V2）", got, ocLayoutMarkV2)
	}
	assertOCRewindWarn(t, h, ocDateMS(2026, 7, 1, 13, 30), "old-future", nowTS)
}
