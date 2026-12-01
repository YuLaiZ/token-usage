package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// Antigravity 跨端收敛的 engine 接线测试：同一配置 key "antigravity" 下 App/CLI/IDE
// 三端共用会话 id，本轮落库端确定后，旧端的同 id 历史行必须在本轮写事务内删除，
// 否则消息双计、会话劈裂。用桩采集器走真实 RunCollect/persistClientBatch 链路。

// stubAntigravityCollector 是注入 NewDepsWithCollectors 的采集器桩：按调用次序
// 弹出预设 CollectResult（耗尽后返回零值），并记录每次收到的请求供断言。
type stubAntigravityCollector struct {
	name     string
	results  []collector.CollectResult
	requests []collector.CollectRequest
}

func (s *stubAntigravityCollector) Name() string          { return s.name }
func (s *stubAntigravityCollector) SyncSources() []string { return nil }
func (s *stubAntigravityCollector) Collect(_ context.Context, req collector.CollectRequest, _ *slog.Logger) (collector.CollectResult, error) {
	s.requests = append(s.requests, req)
	var res collector.CollectResult
	if len(s.results) > 0 {
		res = s.results[0]
		s.results = s.results[1:]
	}
	return res, nil
}

func antigravityEngineDB(t *testing.T) *db.DB {
	t.Helper()
	usageDB, err := db.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { usageDB.Close() })
	return usageDB
}

func antigravityStubMessage(id, sessionID, client, date string) model.Message {
	return model.Message{ID: id, SessionID: sessionID, Client: client, Date: date, TS: 1, TotalTokens: 100}
}

func antigravityEngineMessageCount(t *testing.T, usageDB *db.DB, client string) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(`SELECT COUNT(*) FROM messages WHERE client = ?`, client).Scan(&n); err != nil {
		t.Fatalf("count messages %s: %v", client, err)
	}
	return n
}

func antigravityEngineSessionCount(t *testing.T, usageDB *db.DB, client string) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(`SELECT COUNT(*) FROM sessions WHERE client = ?`, client).Scan(&n); err != nil {
		t.Fatalf("count sessions %s: %v", client, err)
	}
	return n
}

func antigravityEngineTotalMessages(t *testing.T, usageDB *db.DB) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil {
		t.Fatalf("count all messages: %v", err)
	}
	return n
}

// antigravityErrorResolved 查询指定 message 的结案状态（0 未结案 / 1 已结案）。
func antigravityErrorResolved(t *testing.T, usageDB *db.DB, message string) int {
	t.Helper()
	var n int
	if err := usageDB.QueryRow(
		`SELECT resolved FROM collection_errors WHERE message = ?`, message).Scan(&n); err != nil {
		t.Fatalf("query error %q: %v", message, err)
	}
	return n
}

// 全量轮迁移：轮 1 App 产出行；轮 2 同 id 全量转 IDE → App 旧行全删，无双计。
func TestAntigravityConverge_FullRoundMigratesHistory(t *testing.T) {
	usageDB := antigravityEngineDB(t)
	stub := &stubAntigravityCollector{name: "antigravity", results: []collector.CollectResult{
		{
			Messages: []model.Message{
				antigravityStubMessage("m1", "s", model.ClientAntigravityApp, "2026-11-19"),
				antigravityStubMessage("m2", "s", model.ClientAntigravityApp, "2026-11-19"),
			},
			Sessions: []model.Session{{ID: "s", Client: model.ClientAntigravityApp}},
		},
		{
			Messages: []model.Message{
				antigravityStubMessage("m1", "s", model.ClientAntigravityIDE, "2026-11-19"),
				antigravityStubMessage("m2", "s", model.ClientAntigravityIDE, "2026-11-19"),
				antigravityStubMessage("m3", "s", model.ClientAntigravityIDE, "2026-11-20"),
				antigravityStubMessage("m4", "s", model.ClientAntigravityIDE, "2026-11-20"),
			},
			Sessions: []model.Session{{ID: "s", Client: model.ClientAntigravityIDE}},
		},
	}}
	cfg := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true},
	}}
	deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
	ctx := context.Background()
	run := func() {
		t.Helper()
		res := RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
			collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
		if err := ValidateResult("antigravity", res); err != nil {
			t.Fatalf("RunCollect: %v", err)
		}
	}

	run()
	if got := antigravityEngineMessageCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("round1 App messages = %d, want 2", got)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("round1 App sessions = %d, want 1", got)
	}

	run()
	if got := antigravityEngineMessageCount(t, usageDB, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("round2 App messages = %d, want 0（旧端同 id 行收敛删除）", got)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("round2 App sessions = %d, want 0", got)
	}
	if got := antigravityEngineMessageCount(t, usageDB, model.ClientAntigravityIDE); got != 4 {
		t.Fatalf("round2 IDE messages = %d, want 4", got)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityIDE); got != 1 {
		t.Fatalf("round2 IDE sessions = %d, want 1", got)
	}
	if got := antigravityEngineTotalMessages(t, usageDB); got != 4 {
		t.Fatalf("total messages = %d, want 4（不双计）", got)
	}
}

// 按日轮迁移：消息目标不限日期，按日轮同样收敛旧行；会话行按 NOT EXISTS 保护。
func TestAntigravityConverge_DateRoundMigratesMessages(t *testing.T) {
	usageDB := antigravityEngineDB(t)
	stub := &stubAntigravityCollector{name: "antigravity", results: []collector.CollectResult{
		{
			Messages: []model.Message{
				antigravityStubMessage("m1", "sKeep", model.ClientAntigravityApp, "2026-11-19"),
				antigravityStubMessage("m2", "sKeep", model.ClientAntigravityApp, "2026-11-19"),
				antigravityStubMessage("m3", "sKeep", model.ClientAntigravityApp, "2026-11-20"),
				antigravityStubMessage("m4", "sKeep", model.ClientAntigravityApp, "2026-11-20"),
			},
			Sessions: []model.Session{{ID: "sKeep", Client: model.ClientAntigravityApp}},
		},
		{
			Messages: []model.Message{
				antigravityStubMessage("m3", "sKeep", model.ClientAntigravityIDE, "2026-11-20"),
				antigravityStubMessage("m4", "sKeep", model.ClientAntigravityIDE, "2026-11-20"),
			},
			Sessions: []model.Session{{ID: "sKeep", Client: model.ClientAntigravityIDE}},
		},
	}}
	cfg := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true},
	}}
	deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
	ctx := context.Background()

	res := RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if err := ValidateResult("antigravity", res); err != nil {
		t.Fatalf("round1 RunCollect: %v", err)
	}
	res = RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient, Dates: []string{"2026-11-20"}}, true, false)
	if err := ValidateResult("antigravity", res); err != nil {
		t.Fatalf("round2 RunCollect: %v", err)
	}

	if got := antigravityEngineMessageCount(t, usageDB, model.ClientAntigravityApp); got != 2 {
		t.Fatalf("App messages = %d, want 2（目标内的 m3/m4 收敛删除，m1/m2 保留）", got)
	}
	if got := antigravityEngineMessageCount(t, usageDB, model.ClientAntigravityIDE); got != 2 {
		t.Fatalf("IDE messages = %d, want 2", got)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1（仍有未收敛消息引用，保留）", got)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityIDE); got != 1 {
		t.Fatalf("IDE sessions = %d, want 1", got)
	}
}

// SessionRelations 轮（无消息）的会话收敛：旧端会话无消息引用则删除、
// 仍有消息引用则保留。
func TestAntigravityConverge_SessionRelationsRound(t *testing.T) {
	usageDB := antigravityEngineDB(t)
	stub := &stubAntigravityCollector{name: "antigravity", results: []collector.CollectResult{
		{
			Messages: []model.Message{
				antigravityStubMessage("mHeld", "sHeld", model.ClientAntigravityApp, "2026-11-19"),
			},
			Sessions: []model.Session{
				{ID: "sHeld", Client: model.ClientAntigravityApp},
				{ID: "sFree", Client: model.ClientAntigravityApp},
			},
		},
		{
			SessionRelations: []model.Session{
				{ID: "sHeld", Client: model.ClientAntigravityIDE, AgentParentID: "p"},
				{ID: "sFree", Client: model.ClientAntigravityIDE, AgentParentID: "p"},
			},
		},
	}}
	cfg := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true},
	}}
	deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
	ctx := context.Background()

	res := RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if err := ValidateResult("antigravity", res); err != nil {
		t.Fatalf("round1 RunCollect: %v", err)
	}
	res = RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient, Dates: []string{"2026-11-21"}}, true, false)
	if err := ValidateResult("antigravity", res); err != nil {
		t.Fatalf("round2 RunCollect: %v", err)
	}

	var parentID string
	if err := usageDB.QueryRow(
		`SELECT agent_parent_id FROM sessions WHERE client = ? AND id = 'sFree'`,
		model.ClientAntigravityIDE).Scan(&parentID); err != nil {
		t.Fatalf("query sFree(IDE): %v", err)
	}
	if parentID != "p" {
		t.Fatalf("sFree(IDE) agent_parent_id = %q, want p", parentID)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1（sFree 已删、sHeld 因 mHeld 引用保留）", got)
	}
	var heldCount int
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM sessions WHERE client = ? AND id = 'sHeld'`,
		model.ClientAntigravityApp).Scan(&heldCount); err != nil {
		t.Fatalf("query sHeld(App): %v", err)
	}
	if heldCount != 1 {
		t.Fatalf("sHeld(App) rows = %d, want 1（仍有消息引用，保留）", heldCount)
	}
	var freeCount int
	if err := usageDB.QueryRow(
		`SELECT COUNT(*) FROM sessions WHERE client = ? AND id = 'sFree'`,
		model.ClientAntigravityApp).Scan(&freeCount); err != nil {
		t.Fatalf("query sFree(App): %v", err)
	}
	if freeCount != 0 {
		t.Fatalf("sFree(App) rows = %d, want 0（无消息引用，删除）", freeCount)
	}
}

// SessionMetaUpdates 是 UPDATE-only 通道（未建行），不得作为收敛目标：
// 预置 App 旧行后仅返回 SessionMetaUpdates，旧行必须原样保留。
func TestAntigravityConverge_SessionMetaUpdatesDoNotConverge(t *testing.T) {
	usageDB := antigravityEngineDB(t)
	stub := &stubAntigravityCollector{name: "antigravity", results: []collector.CollectResult{
		{
			Messages: []model.Message{
				antigravityStubMessage("m1", "s", model.ClientAntigravityApp, "2026-11-19"),
			},
			Sessions: []model.Session{{ID: "s", Client: model.ClientAntigravityApp}},
		},
		{
			SessionMetaUpdates: []model.Session{{ID: "s", Client: model.ClientAntigravityIDE, Title: "t"}},
		},
	}}
	cfg := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true},
	}}
	deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
	ctx := context.Background()

	res := RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if err := ValidateResult("antigravity", res); err != nil {
		t.Fatalf("round1 RunCollect: %v", err)
	}
	res = RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if err := ValidateResult("antigravity", res); err != nil {
		t.Fatalf("round2 RunCollect: %v", err)
	}

	if got := antigravityEngineMessageCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App messages = %d, want 1（SessionMetaUpdates 不触发收敛）", got)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1", got)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityIDE); got != 0 {
		t.Fatalf("IDE sessions = %d, want 0（UPDATE-only 不建行）", got)
	}
}

// 收敛按配置 key 门控：非 antigravity 客户端即使产出 Antigravity 显示名数据也不触发。
func TestAntigravityConverge_GatedByClientKey(t *testing.T) {
	usageDB := antigravityEngineDB(t)
	stub := &stubAntigravityCollector{name: "dsh", results: []collector.CollectResult{
		{
			Messages: []model.Message{
				antigravityStubMessage("m1", "s", model.ClientAntigravityApp, "2026-11-19"),
			},
			Sessions: []model.Session{{ID: "s", Client: model.ClientAntigravityApp}},
		},
	}}
	cfg := &config.Config{Clients: map[string]config.Client{
		"dsh": {Enabled: true},
	}}
	deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
	ctx := context.Background()

	res := RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "dsh",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if err := ValidateResult("dsh", res); err != nil {
		t.Fatalf("RunCollect: %v", err)
	}

	if got := antigravityEngineMessageCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App messages = %d, want 1（未做任何删除）", got)
	}
	if got := antigravityEngineSessionCount(t, usageDB, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1（未做任何删除）", got)
	}
}

// 无日期完整成功轮按固定前缀结案守护轮登记的瞬态错误；不触碰其他 message
// 与 monitor 事件。
func TestAntigravityConverge_NoDateFullRoundResolvesErrors(t *testing.T) {
	usageDB := antigravityEngineDB(t)
	stub := &stubAntigravityCollector{name: "antigravity", results: []collector.CollectResult{
		{
			Messages: []model.Message{
				antigravityStubMessage("m1", "s", model.ClientAntigravityIDE, "2026-11-19"),
			},
			Sessions: []model.Session{{ID: "s", Client: model.ClientAntigravityIDE}},
		},
	}}
	cfg := &config.Config{Clients: map[string]config.Client{
		"antigravity": {Enabled: true},
	}}
	deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
	ctx := context.Background()
	if err := db.RecordErrorsByDate(ctx, usageDB, []string{"2026-11-29"}, "antigravity", "antigravity read: boom", ""); err != nil {
		t.Fatalf("seed read error: %v", err)
	}
	if err := db.RecordErrorsByDate(ctx, usageDB, []string{"2026-11-29"}, "antigravity", "antigravity write: boom", ""); err != nil {
		t.Fatalf("seed write error: %v", err)
	}
	if err := db.RecordErrorsByDate(ctx, usageDB, []string{"2026-11-29"}, "antigravity", "other read: x", ""); err != nil {
		t.Fatalf("seed other error: %v", err)
	}
	if err := db.RecordMonitorError(ctx, usageDB, "2026-11-29", "antigravity", "monitor interrupted",
		db.MonitorErrorDetail{InstanceID: "i1", Kind: "failed", OccurredAt: "2026-11-29T00:00:00Z", Source: "antigravity"}); err != nil {
		t.Fatalf("seed monitor error: %v", err)
	}

	res := RunCollect(ctx, deps, usageDB, silentLogger(), io.Discard, "antigravity",
		collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
	if err := ValidateResult("antigravity", res); err != nil {
		t.Fatalf("RunCollect: %v", err)
	}

	if got := antigravityErrorResolved(t, usageDB, "antigravity read: boom"); got != 1 {
		t.Fatalf("read error resolved = %d, want 1", got)
	}
	if got := antigravityErrorResolved(t, usageDB, "antigravity write: boom"); got != 1 {
		t.Fatalf("write error resolved = %d, want 1", got)
	}
	if got := antigravityErrorResolved(t, usageDB, "other read: x"); got != 0 {
		t.Fatalf("other error resolved = %d, want 0", got)
	}
	var monitorResolved int
	if err := usageDB.QueryRow(
		`SELECT resolved FROM collection_errors WHERE error_type = 'monitor' AND source = 'antigravity'`).Scan(&monitorResolved); err != nil {
		t.Fatalf("query monitor error: %v", err)
	}
	if monitorResolved != 0 {
		t.Fatalf("monitor resolved = %d, want 0", monitorResolved)
	}
}

// 有日期轮与 PartialErr 轮都不做前缀结案。
func TestAntigravityConverge_NoResolveOnDateRoundOrPartialRound(t *testing.T) {
	seed := func(t *testing.T, usageDB *db.DB) {
		t.Helper()
		ctx := context.Background()
		if err := db.RecordErrorsByDate(ctx, usageDB, []string{"2026-11-29"}, "antigravity", "antigravity read: boom", ""); err != nil {
			t.Fatalf("seed error: %v", err)
		}
	}

	t.Run("date round", func(t *testing.T) {
		usageDB := antigravityEngineDB(t)
		seed(t, usageDB)
		stub := &stubAntigravityCollector{name: "antigravity", results: []collector.CollectResult{
			{Messages: []model.Message{
				antigravityStubMessage("m1", "s", model.ClientAntigravityIDE, "2026-11-29"),
			}},
		}}
		cfg := &config.Config{Clients: map[string]config.Client{
			"antigravity": {Enabled: true},
		}}
		deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
		res := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "antigravity",
			collector.CollectRequest{Source: collector.CollectSourceClient, Dates: []string{"2026-11-29"}}, true, false)
		if err := ValidateResult("antigravity", res); err != nil {
			t.Fatalf("RunCollect: %v", err)
		}
		if got := antigravityErrorResolved(t, usageDB, "antigravity read: boom"); got != 0 {
			t.Fatalf("resolved = %d, want 0（有日期轮不按前缀结案）", got)
		}
	})

	t.Run("partial round", func(t *testing.T) {
		usageDB := antigravityEngineDB(t)
		seed(t, usageDB)
		stub := &stubAntigravityCollector{name: "antigravity", results: []collector.CollectResult{
			{
				Messages: []model.Message{
					antigravityStubMessage("m1", "s", model.ClientAntigravityIDE, "2026-11-19"),
				},
				PartialErr: errors.New("boom"),
			},
		}}
		cfg := &config.Config{Clients: map[string]config.Client{
			"antigravity": {Enabled: true},
		}}
		deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
		res := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "antigravity",
			collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
		if res.Err == nil {
			t.Fatalf("partial round must surface PartialErr")
		}
		if got := antigravityErrorResolved(t, usageDB, "antigravity read: boom"); got != 0 {
			t.Fatalf("resolved = %d, want 0（PartialErr 轮不按前缀结案）", got)
		}
	})
}

// unknownClientError 的中英文支持列表都含 antigravity。
func TestUnknownClientErrorListsAntigravity(t *testing.T) {
	msg := unknownClientError("foo").Error()
	// ui.Bi 拼接为 "en / zh"，两个语言段各出现一次支持列表。
	if got := strings.Count(msg, "antigravity"); got != 2 {
		t.Fatalf("unknownClientError mentions antigravity %d times, want 2: %s", got, msg)
	}
}
