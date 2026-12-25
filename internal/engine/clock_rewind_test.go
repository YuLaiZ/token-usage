package engine

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// 系统时钟回拨后的时间型游标恢复（engine 级验收）：真实 collector 走完整
// GetSyncCursors → Collect → persistClientBatch → SetSyncCursors 链路，验证
// sync_state 不再卡在未来、回拨窗口内的新行被幂等重扫补齐、messages 行数与
// SUM(total_tokens) 精确守恒。
//
// 作用域：仅时间型游标源 zcode_model_usage 与 opencode_message（V1/V2 主源）。
// 非时间型游标单独断言不受影响：opencode_event（rowid）按 rowid 正常推进，
// opencode_layout（0/1/2）按布局三态逻辑写入，二者都不参与未来判定。
//
// 三条入口（与生产装配一致）：
//   - incremental_poll：daemon 周期轮询（analyzer sqlite poller 固定 {Incremental:true}）；
//   - daemon_catch_up：daemon 重启 catch-up（catchUpRequestsFor 的 {Source:client, Incremental:true}）；
//   - full_rescan_then_incremental：全量补采（Dates nil）不触碰游标（engine 设计不变式），
//     其后的首轮增量负责修复未来游标。

// fakeClock 是可拨动的固定时钟：先停在未来采集，再拨回 T_now 模拟系统时钟回拨。
type fakeClock struct{ now time.Time }

func (f *fakeClock) Now() time.Time { return f.now }

// 各 collector 的未来游标告警消息（与 collector 实现同文本）。
const (
	clockRewindZCodeWarn    = "ZCode cursor ahead of system clock, rewinding for idempotent full rescan"
	clockRewindOpenCodeWarn = "OpenCode message cursor ahead of system clock, rewinding for idempotent full rescan"
)

// clockRewindEntries 是会触发游标修复的两条增量入口。
var clockRewindEntries = []struct {
	name string
	req  collector.CollectRequest
}{
	{"incremental_poll", collector.CollectRequest{Incremental: true}},
	{"daemon_catch_up", collector.CollectRequest{Source: collector.CollectSourceClient, Incremental: true}},
}

// 回拨剧本时间轴（本地时区 2026-07-01，毫秒）：
//
//	T_future=13:00 回拨前写入（游标被推到这里，时钟停在 13:30）；
//	时钟拨回 12:00，T_rewound=12:05 在回拨窗口内写入（< now 且 < T_future）；
//	T_now=12:06 轮询：只把起点钳到 now 会跳过 T_rewound，必须归零重扫才能补齐。
type clockRewindTimeline struct {
	tsFuture   int64
	tsRewound  int64
	nowFuture  time.Time
	nowRewound time.Time
}

func newClockRewindTimeline() clockRewindTimeline {
	return clockRewindTimeline{
		tsFuture:   ocLayoutMSAt(2026, 7, 1, 13, 0),
		tsRewound:  ocLayoutMSAt(2026, 7, 1, 12, 5),
		nowFuture:  time.Date(2026, 7, 1, 13, 30, 0, 0, time.Local),
		nowRewound: time.Date(2026, 7, 1, 12, 6, 0, 0, time.Local),
	}
}

// clockRewindUsageDB 打开独立目标库并注册关闭。
func clockRewindUsageDB(t *testing.T) *db.DB {
	t.Helper()
	usageDB, err := db.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = usageDB.Close() })
	return usageDB
}

func clockRewindRun(t *testing.T, usageDB *db.DB, deps *Deps, client string,
	req collector.CollectRequest, h *levelCaptureHandler) Result {
	t.Helper()
	return RunCollect(context.Background(), deps, usageDB, slog.New(h), io.Discard, client, req, false, false)
}

func clockRewindCursor(t *testing.T, usageDB *db.DB, client, source string) model.SyncCursor {
	t.Helper()
	cursors, err := db.GetSyncCursors(context.Background(), usageDB, client, []string{source})
	if err != nil {
		t.Fatal(err)
	}
	return cursors[source]
}

// clockRewindStats 返回 client 已入库消息行数与 SUM(total_tokens)（守恒断言）。
func clockRewindStats(t *testing.T, usageDB *db.DB, client string) (count, sum int64) {
	t.Helper()
	if err := usageDB.QueryRow(`SELECT COUNT(*), COALESCE(SUM(total_tokens),0) FROM messages WHERE client=?`,
		client).Scan(&count, &sum); err != nil {
		t.Fatal(err)
	}
	return count, sum
}

// clockRewindWarnCount 统计指定 Warn 消息的出现次数（回拨告警只允许修复轮 1 次）。
func clockRewindWarnCount(h *levelCaptureHandler, message string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == slog.LevelWarn && r.Message == message {
			n++
		}
	}
	return n
}

func clockRewindAssertStats(t *testing.T, usageDB *db.DB, client string, wantCount, wantSum int64, stage string) {
	t.Helper()
	count, sum := clockRewindStats(t, usageDB, client)
	if count != wantCount || sum != wantSum {
		t.Fatalf("%s: messages count/sum = %d/%d, want %d/%d（不得漏采或重账）", stage, count, sum, wantCount, wantSum)
	}
}

func clockRewindAssertCursor(t *testing.T, usageDB *db.DB, client, source string, want model.SyncCursor, stage string) {
	t.Helper()
	got := clockRewindCursor(t, usageDB, client, source)
	if got != want {
		t.Fatalf("%s: %s 游标 = {%d,%q}, want {%d,%q}", stage, source, got.Value, got.ID, want.Value, want.ID)
	}
}

// ===== ZCode =====

// clockRewindZCodeDDL 与 collector 包 createTestZCodeDB 同构（跨包无法引用 _test.go helper）。
const clockRewindZCodeDDL = `
	CREATE TABLE session (
		id TEXT PRIMARY KEY,
		parent_id TEXT NOT NULL DEFAULT '',
		directory TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL DEFAULT '',
		time_created INTEGER NOT NULL DEFAULT 0,
		time_updated INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE model_usage (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		model_id TEXT NOT NULL,
		provider_id TEXT NOT NULL,
		status TEXT NOT NULL,
		started_at INTEGER NOT NULL,
		completed_at INTEGER,
		input_tokens INTEGER,
		output_tokens INTEGER,
		reasoning_tokens INTEGER,
		cache_creation_input_tokens INTEGER,
		cache_read_input_tokens INTEGER,
		provider_total_tokens INTEGER,
		computed_total_tokens INTEGER
	);`

func clockRewindZCodeEnv(t *testing.T, dbPath string) (*db.DB, *Deps, *collector.ZCodeCollector) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	ocFixtureExec(t, dbPath, clockRewindZCodeDDL)
	ocFixtureExec(t, dbPath, `INSERT INTO session (id, directory, title) VALUES ('sess-1', '/p', 'S')`)
	t.Setenv("HOME", t.TempDir())
	usageDB := clockRewindUsageDB(t)
	c := collector.NewZCodeCollector(&config.Config{Clients: map[string]config.Client{
		"zcode": {Enabled: true, Paths: map[string]string{"db": dbPath}},
	}})
	return usageDB, testDeps(true, c), c
}

// clockRewindZCodeInsert 插入一行 completed model_usage（input=total, computed_total=total）。
func clockRewindZCodeInsert(t *testing.T, dbPath, id string, ts, total int64) {
	t.Helper()
	ocFixtureExec(t, dbPath, `INSERT INTO model_usage
		(id, session_id, model_id, provider_id, status, started_at, completed_at,
		 input_tokens, output_tokens, reasoning_tokens, cache_creation_input_tokens,
		 cache_read_input_tokens, provider_total_tokens, computed_total_tokens)
		VALUES (?, 'sess-1', 'm1', 'p1', 'completed', ?, ?, ?, 0, 0, 0, 0, NULL, ?)`,
		id, ts, ts, total, total)
}

// TestClockRewind_ZCode 覆盖两条增量入口：未来采集 → 拨回 → 窗口内新行 → 修复轮。
func TestClockRewind_ZCode(t *testing.T) {
	for _, entry := range clockRewindEntries {
		t.Run(entry.name, func(t *testing.T) {
			tl := newClockRewindTimeline()
			dbPath := filepath.Join(t.TempDir(), "db.sqlite")
			usageDB, deps, c := clockRewindZCodeEnv(t, dbPath)
			clock := &fakeClock{now: tl.nowFuture}
			c.SetNowFunc(clock.Now)

			// 回拨前：在未来采集，游标被推到 T_future。
			clockRewindZCodeInsert(t, dbPath, "r-future", tl.tsFuture, 100)
			clockRewindRun(t, usageDB, deps, "zcode", collector.CollectRequest{Incremental: true}, &levelCaptureHandler{})
			clockRewindAssertCursor(t, usageDB, "zcode", collector.SyncSourceZCodeModelUsage,
				model.SyncCursor{Value: tl.tsFuture, ID: "r-future"}, "回拨前")

			// 时钟拨回，回拨窗口内写入新行（< now 且 < T_future）。
			clock.now = tl.nowRewound
			clockRewindZCodeInsert(t, dbPath, "r-rewound", tl.tsRewound, 200)

			// 修复轮：归零重扫补齐，游标只用 <= now 的行推进。
			hFix := &levelCaptureHandler{}
			if res := clockRewindRun(t, usageDB, deps, "zcode", entry.req, hFix); !res.Complete() {
				t.Fatalf("修复轮 result = %+v", res)
			}
			clockRewindAssertStats(t, usageDB, model.ClientZCode, 2, 300, "修复轮")
			clockRewindAssertCursor(t, usageDB, "zcode", collector.SyncSourceZCodeModelUsage,
				model.SyncCursor{Value: tl.tsRewound, ID: "r-rewound"}, "修复轮")
			if n := clockRewindWarnCount(hFix, clockRewindZCodeWarn); n != 1 {
				t.Fatalf("修复轮回拨告警 = %d 次, want 1", n)
			}

			// 再次轮询：T_future 行被重读但幂等不重账、不推进、不再告警。
			hAgain := &levelCaptureHandler{}
			if res := clockRewindRun(t, usageDB, deps, "zcode", entry.req, hAgain); !res.Complete() {
				t.Fatalf("再次轮询 result = %+v", res)
			}
			clockRewindAssertStats(t, usageDB, model.ClientZCode, 2, 300, "再次轮询")
			clockRewindAssertCursor(t, usageDB, "zcode", collector.SyncSourceZCodeModelUsage,
				model.SyncCursor{Value: tl.tsRewound, ID: "r-rewound"}, "再次轮询")
			if n := clockRewindWarnCount(hAgain, clockRewindZCodeWarn); n != 0 {
				t.Fatalf("再次轮询回拨告警 = %d 次, want 0", n)
			}
		})
	}
}

// TestClockRewind_ZCodeFullRescanThenIncremental：全量补采（Dates nil）把窗口内
// 新行采出且不重账，但按设计不触碰游标；其后的首轮增量修复未来游标。
func TestClockRewind_ZCodeFullRescanThenIncremental(t *testing.T) {
	tl := newClockRewindTimeline()
	dbPath := filepath.Join(t.TempDir(), "db.sqlite")
	usageDB, deps, c := clockRewindZCodeEnv(t, dbPath)
	clock := &fakeClock{now: tl.nowFuture}
	c.SetNowFunc(clock.Now)

	clockRewindZCodeInsert(t, dbPath, "r-future", tl.tsFuture, 100)
	clockRewindRun(t, usageDB, deps, "zcode", collector.CollectRequest{Incremental: true}, &levelCaptureHandler{})
	clock.now = tl.nowRewound
	clockRewindZCodeInsert(t, dbPath, "r-rewound", tl.tsRewound, 200)

	// 全量补采：消息全部采出、守恒；游标保持（全量不加载也不写回）。
	hFull := &levelCaptureHandler{}
	if res := clockRewindRun(t, usageDB, deps, "zcode", collector.CollectRequest{Dates: nil}, hFull); !res.Complete() {
		t.Fatalf("全量补采 result = %+v", res)
	}
	clockRewindAssertStats(t, usageDB, model.ClientZCode, 2, 300, "全量补采")
	clockRewindAssertCursor(t, usageDB, "zcode", collector.SyncSourceZCodeModelUsage,
		model.SyncCursor{Value: tl.tsFuture, ID: "r-future"}, "全量补采（不触碰游标）")
	if n := clockRewindWarnCount(hFull, clockRewindZCodeWarn); n != 0 {
		t.Fatalf("全量补采不应触发游标告警, got %d", n)
	}

	// 全量后的首轮增量：检测未来游标并修复。
	hFix := &levelCaptureHandler{}
	if res := clockRewindRun(t, usageDB, deps, "zcode", collector.CollectRequest{Incremental: true}, hFix); !res.Complete() {
		t.Fatalf("全量后增量 result = %+v", res)
	}
	clockRewindAssertStats(t, usageDB, model.ClientZCode, 2, 300, "全量后增量")
	clockRewindAssertCursor(t, usageDB, "zcode", collector.SyncSourceZCodeModelUsage,
		model.SyncCursor{Value: tl.tsRewound, ID: "r-rewound"}, "全量后增量")
	if n := clockRewindWarnCount(hFix, clockRewindZCodeWarn); n != 1 {
		t.Fatalf("全量后增量回拨告警 = %d 次, want 1", n)
	}
}

// ===== OpenCode =====

func clockRewindOpenCodeEnv(t *testing.T, dbPath string) (*db.DB, *Deps, *collector.OpenCodeCollector) {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // 隔离 ~/.cache/opencode 的 provider 映射
	usageDB := clockRewindUsageDB(t)
	c := collector.NewOpenCodeCollector(&config.Config{Clients: map[string]config.Client{
		"opencode": {Enabled: true, Paths: map[string]string{"db": dbPath}},
	}})
	return usageDB, testDeps(true, c), c
}

// TestClockRewind_OpenCodeV1（有 event 表）：message 时间游标回拨恢复；同时断言
// opencode_event（rowid）按 rowid 正常推进、opencode_layout 标记不被改写。
func TestClockRewind_OpenCodeV1(t *testing.T) {
	for _, entry := range clockRewindEntries {
		t.Run(entry.name, func(t *testing.T) {
			tl := newClockRewindTimeline()
			dbPath := filepath.Join(t.TempDir(), "opencode.db")
			ocFixtureCreateV1(t, dbPath)
			ocFixtureInsertSession(t, dbPath, "sess-1", "/p", "T")
			usageDB, deps, c := clockRewindOpenCodeEnv(t, dbPath)
			clock := &fakeClock{now: tl.nowFuture}
			c.SetNowFunc(clock.Now)

			// 回拨前：message 主源 + event 补偿源各一行，在未来采集。
			ocFixtureV1Message(t, dbPath, "m-future", "sess-1", tl.tsFuture, 100, 100, 0)
			ocFixtureEvent(t, dbPath, "m-future", "sess-1", tl.tsFuture, 100, 100, 0)
			clockRewindRun(t, usageDB, deps, "opencode", collector.CollectRequest{Incremental: true}, &levelCaptureHandler{})
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeMessage,
				model.SyncCursor{Value: tl.tsFuture, ID: "m-future"}, "回拨前")
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeEvent,
				model.SyncCursor{Value: 1, ID: "ev-m-future"}, "回拨前")
			if mark := clockRewindCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeLayout).Value; mark != 1 {
				t.Fatalf("回拨前 layout mark = %d, want 1（V1）", mark)
			}

			// 拨回 + 回拨窗口内新行（message 与 event 各一条）。
			clock.now = tl.nowRewound
			ocFixtureV1Message(t, dbPath, "m-rewound", "sess-1", tl.tsRewound, 200, 200, 0)
			ocFixtureEvent(t, dbPath, "m-rewound", "sess-1", tl.tsRewound, 200, 200, 0)

			// 修复轮。
			hFix := &levelCaptureHandler{}
			if res := clockRewindRun(t, usageDB, deps, "opencode", entry.req, hFix); !res.Complete() {
				t.Fatalf("修复轮 result = %+v", res)
			}
			clockRewindAssertStats(t, usageDB, model.ClientOpenCode, 2, 300, "修复轮")
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeMessage,
				model.SyncCursor{Value: tl.tsRewound, ID: "m-rewound"}, "修复轮")
			// event 游标是 rowid：不受时钟回拨钳制，按 rowid 正常推进到新 event。
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeEvent,
				model.SyncCursor{Value: 2, ID: "ev-m-rewound"}, "修复轮")
			// 布局标记（0/1/2）不受回拨影响：V1×V1 不重写。
			if mark := clockRewindCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeLayout).Value; mark != 1 {
				t.Fatalf("修复轮 layout mark = %d, want 1（不被回拨改写）", mark)
			}
			if n := clockRewindWarnCount(hFix, clockRewindOpenCodeWarn); n != 1 {
				t.Fatalf("修复轮回拨告警 = %d 次, want 1", n)
			}

			// 再次轮询：守恒、游标不变、不告警。
			hAgain := &levelCaptureHandler{}
			if res := clockRewindRun(t, usageDB, deps, "opencode", entry.req, hAgain); !res.Complete() {
				t.Fatalf("再次轮询 result = %+v", res)
			}
			clockRewindAssertStats(t, usageDB, model.ClientOpenCode, 2, 300, "再次轮询")
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeMessage,
				model.SyncCursor{Value: tl.tsRewound, ID: "m-rewound"}, "再次轮询")
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeEvent,
				model.SyncCursor{Value: 2, ID: "ev-m-rewound"}, "再次轮询")
			if n := clockRewindWarnCount(hAgain, clockRewindOpenCodeWarn); n != 0 {
				t.Fatalf("再次轮询回拨告警 = %d 次, want 0", n)
			}
		})
	}
}

// clockRewindOpenCodeV2Source 构造纯 V2 源库：仅 session_v2 + session_message，
// 无 V1 三表（天然无 event 表，补偿源停更，主源是唯一正确性来源）。
func clockRewindOpenCodeV2Source(t *testing.T, dbPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	ocFixtureExec(t, dbPath, ocLayoutV2DDL)
	ocFixtureInsertSessionV2(t, dbPath, "sess-1", "/p", "T")
}

// TestClockRewind_OpenCodeV2（无 event 表）：V2 主源时间游标回拨恢复。
func TestClockRewind_OpenCodeV2(t *testing.T) {
	for _, entry := range clockRewindEntries {
		t.Run(entry.name, func(t *testing.T) {
			tl := newClockRewindTimeline()
			dbPath := filepath.Join(t.TempDir(), "opencode.db")
			clockRewindOpenCodeV2Source(t, dbPath)
			usageDB, deps, c := clockRewindOpenCodeEnv(t, dbPath)
			clock := &fakeClock{now: tl.nowFuture}
			c.SetNowFunc(clock.Now)

			// 回拨前：""×V2 兜底轮全量重建，游标落在 T_future，标记 V2。
			ocFixtureV2Message(t, dbPath, "v2-future", "sess-1", tl.tsFuture, 100)
			clockRewindRun(t, usageDB, deps, "opencode", collector.CollectRequest{Incremental: true}, &levelCaptureHandler{})
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeMessage,
				model.SyncCursor{Value: tl.tsFuture, ID: "v2-future"}, "回拨前")
			if mark := clockRewindCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeLayout).Value; mark != 2 {
				t.Fatalf("回拨前 layout mark = %d, want 2（V2）", mark)
			}

			clock.now = tl.nowRewound
			ocFixtureV2Message(t, dbPath, "v2-rewound", "sess-1", tl.tsRewound, 200)

			hFix := &levelCaptureHandler{}
			if res := clockRewindRun(t, usageDB, deps, "opencode", entry.req, hFix); !res.Complete() {
				t.Fatalf("修复轮 result = %+v", res)
			}
			clockRewindAssertStats(t, usageDB, model.ClientOpenCode, 2, 300, "修复轮")
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeMessage,
				model.SyncCursor{Value: tl.tsRewound, ID: "v2-rewound"}, "修复轮")
			// 布局标记保持 V2：V2×V2 正常增量不重写，回拨也不触碰。
			if mark := clockRewindCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeLayout).Value; mark != 2 {
				t.Fatalf("修复轮 layout mark = %d, want 2（不被回拨改写）", mark)
			}
			if n := clockRewindWarnCount(hFix, clockRewindOpenCodeWarn); n != 1 {
				t.Fatalf("修复轮回拨告警 = %d 次, want 1", n)
			}

			hAgain := &levelCaptureHandler{}
			if res := clockRewindRun(t, usageDB, deps, "opencode", entry.req, hAgain); !res.Complete() {
				t.Fatalf("再次轮询 result = %+v", res)
			}
			clockRewindAssertStats(t, usageDB, model.ClientOpenCode, 2, 300, "再次轮询")
			clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeMessage,
				model.SyncCursor{Value: tl.tsRewound, ID: "v2-rewound"}, "再次轮询")
			if n := clockRewindWarnCount(hAgain, clockRewindOpenCodeWarn); n != 0 {
				t.Fatalf("再次轮询回拨告警 = %d 次, want 0", n)
			}
		})
	}
}

// TestClockRewind_OpenCodeFullRescanThenIncremental：V2（无 event 表）全量补采
// 不触碰游标，其后首轮增量修复。
func TestClockRewind_OpenCodeFullRescanThenIncremental(t *testing.T) {
	tl := newClockRewindTimeline()
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	clockRewindOpenCodeV2Source(t, dbPath)
	usageDB, deps, c := clockRewindOpenCodeEnv(t, dbPath)
	clock := &fakeClock{now: tl.nowFuture}
	c.SetNowFunc(clock.Now)

	ocFixtureV2Message(t, dbPath, "v2-future", "sess-1", tl.tsFuture, 100)
	clockRewindRun(t, usageDB, deps, "opencode", collector.CollectRequest{Incremental: true}, &levelCaptureHandler{})
	clock.now = tl.nowRewound
	ocFixtureV2Message(t, dbPath, "v2-rewound", "sess-1", tl.tsRewound, 200)

	hFull := &levelCaptureHandler{}
	if res := clockRewindRun(t, usageDB, deps, "opencode", collector.CollectRequest{Dates: nil}, hFull); !res.Complete() {
		t.Fatalf("全量补采 result = %+v", res)
	}
	clockRewindAssertStats(t, usageDB, model.ClientOpenCode, 2, 300, "全量补采")
	clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeMessage,
		model.SyncCursor{Value: tl.tsFuture, ID: "v2-future"}, "全量补采（不触碰游标）")
	if n := clockRewindWarnCount(hFull, clockRewindOpenCodeWarn); n != 0 {
		t.Fatalf("全量补采不应触发游标告警, got %d", n)
	}

	hFix := &levelCaptureHandler{}
	if res := clockRewindRun(t, usageDB, deps, "opencode", collector.CollectRequest{Incremental: true}, hFix); !res.Complete() {
		t.Fatalf("全量后增量 result = %+v", res)
	}
	clockRewindAssertStats(t, usageDB, model.ClientOpenCode, 2, 300, "全量后增量")
	clockRewindAssertCursor(t, usageDB, "opencode", collector.SyncSourceOpenCodeMessage,
		model.SyncCursor{Value: tl.tsRewound, ID: "v2-rewound"}, "全量后增量")
	if n := clockRewindWarnCount(hFix, clockRewindOpenCodeWarn); n != 1 {
		t.Fatalf("全量后增量回拨告警 = %d 次, want 1", n)
	}
}
