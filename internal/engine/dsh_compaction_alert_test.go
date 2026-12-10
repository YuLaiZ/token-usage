package engine

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// dshPersistConflictCount 统计落库冲突告警在指定级别的条数。
// levelCaptureHandler 的字段在同包测试内直接访问，遍历时按其约定加锁。
func dshPersistConflictCount(h *levelCaptureHandler, level slog.Level) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == level && r.Message == "dsh compaction summary differs from saved usage" {
			n++
		}
	}
	return n
}

// dshPersistConflictRecords 统计指定级别下、属性键值完全匹配 want 的落库
// 冲突告警条数：级别与 message 只能锁定告警族，id/accepted/session/
// saved_session 等属性才是告警内容的契约。want 为空时退化为仅按级别计数。
func dshPersistConflictRecords(h *levelCaptureHandler, level slog.Level, want map[string]string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level != level || r.Message != "dsh compaction summary differs from saved usage" {
			continue
		}
		attrs := map[string]string{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		matched := true
		for k, v := range want {
			if attrs[k] != v {
				matched = false
				break
			}
		}
		if matched {
			n++
		}
	}
	return n
}

// dshPersistConflictFixture 库内已有自有摘要行（token 31），本轮继承副本
// token 不同：SaveDSHCompaction 判 Conflict 且 !Accepted。
func dshPersistConflictFixture(id string) *collector.CollectResult {
	row := model.Message{
		ID: id, SessionID: "session-" + id + "-copy", Client: model.ClientDSH,
		Date: "2026-10-19", TS: 1700000000000,
		InputTokens: 41, FreshInputTokens: 41, OutputTokens: 9, TotalTokens: 83,
	}
	return &collector.CollectResult{
		Messages: []model.Message{row},
		DSHCompactions: map[string]collector.DSHCompaction{
			id: {Session: model.Session{ID: row.SessionID, Client: model.ClientDSH}, Inherited: true},
		},
	}
}

// dshPersistConflictSourceFixture 同 ID 的自有（非继承）摘要副本：字段不同
// 时 SaveDSHCompaction 判 Conflict 且 Accepted=true（允许覆盖已入库行）。
func dshPersistConflictSourceFixture(id string) *collector.CollectResult {
	return dshPersistConflictSourceFixtureTokens(id, 55)
}

// dshPersistConflictSourceFixtureTokens 同 dshPersistConflictSourceFixture，
// 但 inputTokens 可调：用于构造与库内现有行内容再次不同的自有副本。
func dshPersistConflictSourceFixtureTokens(id string, inputTokens int64) *collector.CollectResult {
	row := model.Message{
		ID: id, SessionID: "session-" + id + "-source", Client: model.ClientDSH,
		Date: "2026-10-19", TS: 1700000000000,
		InputTokens: inputTokens, FreshInputTokens: inputTokens, OutputTokens: 9, TotalTokens: 83,
	}
	return &collector.CollectResult{
		Messages: []model.Message{row},
		DSHCompactions: map[string]collector.DSHCompaction{
			id: {Session: model.Session{ID: row.SessionID, Client: model.ClientDSH}, Inherited: false},
		},
	}
}

// mergeConflictBatch 合并三类摘要副本为一次落库批次。
func mergeConflictBatch(parts []*collector.CollectResult) *collector.CollectResult {
	batch := &collector.CollectResult{DSHCompactions: map[string]collector.DSHCompaction{}}
	for _, part := range parts {
		batch.Messages = append(batch.Messages, part.Messages...)
		for id, compaction := range part.DSHCompactions {
			batch.DSHCompactions[id] = compaction
		}
	}
	return batch
}

// TestDSHPersistCompactionConflictWarnDedupesPerDeps：同一 *Deps 下连续两轮
// 落库同 ID 摘要冲突，第 1 轮恰好 3 条 Warn，第 2 轮降为 Debug；
// (id, accepted) 不同的组合各自独立 Warn。
func TestDSHPersistCompactionConflictWarnDedupesPerDeps(t *testing.T) {
	ctx := context.Background()
	usageDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()

	// 三个不同的自有摘要行：c1/c2 供继承副本产生 accepted=false 冲突，
	// c3 供自有副本产生 accepted=true 冲突，证明两个维度互不吞掉。
	if _, err := db.UpsertMessages(ctx, usageDB, []model.Message{
		{ID: "dsh:compaction:c1", SessionID: "s1", Client: model.ClientDSH, Date: "2026-10-19", TS: 1700000000000, InputTokens: 31, TotalTokens: 83},
		{ID: "dsh:compaction:c2", SessionID: "s2", Client: model.ClientDSH, Date: "2026-10-19", TS: 1700000000000, InputTokens: 31, TotalTokens: 83},
		{ID: "dsh:compaction:c3", SessionID: "s3", Client: model.ClientDSH, Date: "2026-10-19", TS: 1700000000000, InputTokens: 31, TotalTokens: 83},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	deps := NewDeps(nil)
	log := slog.New(&levelCaptureHandler{})
	handler := log.Handler().(*levelCaptureHandler)

	firstBatch := mergeConflictBatch([]*collector.CollectResult{
		dshPersistConflictFixture("dsh:compaction:c1"),
		dshPersistConflictFixture("dsh:compaction:c2"),
		dshPersistConflictSourceFixture("dsh:compaction:c3"),
	})
	if err := persistClientBatch(ctx, deps, usageDB, "dsh", collector.CollectRequest{}, firstBatch,
		false, collector.RouterCollectResult{}, nil, nil, log); err != nil {
		t.Fatalf("first persist: %v", err)
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 3 {
		t.Fatalf("first round conflict warns = %d, want 3 (c1/c2 inherited + c3 source)", got)
	}
	if got := dshPersistConflictCount(handler, slog.LevelDebug); got != 0 {
		t.Fatalf("first round conflict debugs = %d, want 0", got)
	}
	// 3 条 Warn 各自带完整属性：id/accepted 标识处置结果，session 是采集
	// 副本会话，saved_session 是库内预置行会话，取值与夹具逐项一致。
	for _, w := range []struct {
		id, session, savedSession, accepted string
	}{
		{"dsh:compaction:c1", "session-dsh:compaction:c1-copy", "s1", "false"},
		{"dsh:compaction:c2", "session-dsh:compaction:c2-copy", "s2", "false"},
		{"dsh:compaction:c3", "session-dsh:compaction:c3-source", "s3", "true"},
	} {
		if got := dshPersistConflictRecords(handler, slog.LevelWarn, map[string]string{
			"id": w.id, "session": w.session, "saved_session": w.savedSession, "accepted": w.accepted,
		}); got != 1 {
			t.Fatalf("first round warn attrs (id=%s accepted=%s) count = %d, want 1", w.id, w.accepted, got)
		}
	}

	// 第二轮同一个 deps：继承副本冲突重放但只出 Debug；c3 已被上一轮
	// 覆盖成相同字段，本轮不再判冲突、不产生新告警。
	secondBatch := mergeConflictBatch([]*collector.CollectResult{
		dshPersistConflictFixture("dsh:compaction:c1"),
		dshPersistConflictFixture("dsh:compaction:c2"),
		dshPersistConflictSourceFixture("dsh:compaction:c3"),
	})
	if err := persistClientBatch(ctx, deps, usageDB, "dsh", collector.CollectRequest{}, secondBatch,
		false, collector.RouterCollectResult{}, nil, nil, log); err != nil {
		t.Fatalf("second persist: %v", err)
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 3 {
		t.Fatalf("cumulative conflict warns after second round = %d, want still 3", got)
	}
	if got := dshPersistConflictCount(handler, slog.LevelDebug); got != 2 {
		t.Fatalf("second round conflict debugs = %d, want exactly 2 (c1/c2 replayed conflicts)", got)
	}
	// 降档后的 Debug 属性与首轮 Warn 完全一致：库内行未被继承副本覆盖，
	// saved_session 仍为预置行会话；键（id, true）本轮无新告警。
	for _, w := range []struct {
		id, session, savedSession string
	}{
		{"dsh:compaction:c1", "session-dsh:compaction:c1-copy", "s1"},
		{"dsh:compaction:c2", "session-dsh:compaction:c2-copy", "s2"},
	} {
		if got := dshPersistConflictRecords(handler, slog.LevelDebug, map[string]string{
			"id": w.id, "session": w.session, "saved_session": w.savedSession, "accepted": "false",
		}); got != 1 {
			t.Fatalf("second round debug attrs (id=%s) count = %d, want 1", w.id, got)
		}
	}
	if got := dshPersistConflictRecords(handler, slog.LevelDebug, map[string]string{"accepted": "true"}); got != 0 {
		t.Fatalf("second round debugs with accepted=true = %d, want 0", got)
	}
}

// TestDSHPersistCompactionConflictWarnWithoutDepsNotDeduped：deps 为 nil 时
// 保持旧行为，每轮落库都各出一条 Warn（不去重）。
func TestDSHPersistCompactionConflictWarnWithoutDepsNotDeduped(t *testing.T) {
	ctx := context.Background()
	usageDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()
	if _, err := db.UpsertMessages(ctx, usageDB, []model.Message{
		{ID: "dsh:compaction:c1", SessionID: "s1", Client: model.ClientDSH, Date: "2026-10-19", TS: 1700000000000, InputTokens: 31, TotalTokens: 83},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	log := slog.New(&levelCaptureHandler{})
	handler := log.Handler().(*levelCaptureHandler)
	for i := 0; i < 2; i++ {
		if err := persistClientBatch(ctx, nil, usageDB, "dsh", collector.CollectRequest{},
			dshPersistConflictFixture("dsh:compaction:c1"), false, collector.RouterCollectResult{}, nil, nil, log); err != nil {
			t.Fatalf("round %d persist: %v", i+1, err)
		}
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 2 {
		t.Fatalf("nil deps conflict warns = %d, want 2 (legacy behavior, no dedupe)", got)
	}
}

// dshRunCollectStub 是注入 RunCollect 的最小桩：Name 固定为 dsh、
// SyncSources 为空（无增量游标），Collect 每轮返回同一份会产生
// 「继承副本 vs 库内自有行」冲突的结果，calls 记录被触发的轮数。
type dshRunCollectStub struct {
	result collector.CollectResult
	calls  int
}

func (s *dshRunCollectStub) Name() string          { return "dsh" }
func (s *dshRunCollectStub) SyncSources() []string { return nil }

func (s *dshRunCollectStub) Collect(_ context.Context, _ collector.CollectRequest, _ *slog.Logger) (collector.CollectResult, error) {
	s.calls++
	return s.result, nil
}

// TestDSHPersistCompactionConflictWarnDedupesViaRunCollect 锁定生产接线：
// 守护进程与 collect 命令的真实路径是 RunCollect → persistClientBatch(deps)，
// 本用例经 RunCollect 用同一个 *Deps 连续两轮落库冲突批次。若有人把
// RunCollect 里传给 persistClientBatch 的 deps 改回 nil，去重会静默失效，
// 本用例会以「累计 Warn 增长」失败。
func TestDSHPersistCompactionConflictWarnDedupesViaRunCollect(t *testing.T) {
	ctx := context.Background()
	usageDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()

	const id = "dsh:compaction:rc1"
	if _, err := db.UpsertMessages(ctx, usageDB, []model.Message{
		{ID: id, SessionID: "s-rc", Client: model.ClientDSH, Date: "2026-10-19", TS: 1700000000000, InputTokens: 31, TotalTokens: 83},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	stub := &dshRunCollectStub{result: *dshPersistConflictFixture(id)}
	cfg := &config.Config{Clients: map[string]config.Client{
		"dsh": {Enabled: true},
	}}
	deps := NewDepsWithCollectors(cfg, []collector.Collector{stub}, nil)
	log := slog.New(&levelCaptureHandler{})
	handler := log.Handler().(*levelCaptureHandler)

	// 第 1 轮：冲突首次落库，恰好 1 条 Warn。
	res := RunCollect(ctx, deps, usageDB, log, io.Discard, "dsh",
		collector.CollectRequest{Source: collector.CollectSourceClient}, false, false)
	if err := ValidateResult("dsh", res); err != nil {
		t.Fatalf("first RunCollect: %v", err)
	}
	if stub.calls != 1 {
		t.Fatalf("first round collect calls = %d, want 1", stub.calls)
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 1 {
		t.Fatalf("first round conflict warns = %d, want 1", got)
	}

	// 第 2 轮：同一个 deps 重放同批次，冲突重放但必须降为 Debug。
	res = RunCollect(ctx, deps, usageDB, log, io.Discard, "dsh",
		collector.CollectRequest{Source: collector.CollectSourceClient}, false, false)
	if err := ValidateResult("dsh", res); err != nil {
		t.Fatalf("second RunCollect: %v", err)
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 1 {
		t.Fatalf("cumulative conflict warns after second round = %d, want still 1", got)
	}
	if got := dshPersistConflictCount(handler, slog.LevelDebug); got < 1 {
		t.Fatalf("second round conflict debugs = %d, want at least 1", got)
	}
}

// TestDSHPersistCompactionConflictWarnRespectsAcceptedFlip 证明 accepted 是
// 独立的去重维度：同一 id 的继承副本（accepted=false，仅诊断）与自有副本
// （accepted=true，接受并覆盖库内行）是两种处置结果，各占一个去重键，
// 各自 Warn，互不吞掉。
func TestDSHPersistCompactionConflictWarnRespectsAcceptedFlip(t *testing.T) {
	ctx := context.Background()
	usageDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()

	const id = "dsh:compaction:flip"
	if _, err := db.UpsertMessages(ctx, usageDB, []model.Message{
		{ID: id, SessionID: "s-flip", Client: model.ClientDSH, Date: "2026-10-19", TS: 1700000000000, InputTokens: 31, TotalTokens: 83},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	deps := NewDeps(nil)
	log := slog.New(&levelCaptureHandler{})
	handler := log.Handler().(*levelCaptureHandler)

	// 第 1 轮：继承副本字段不同 → Conflict 且 accepted=false，首 Warn。
	if err := persistClientBatch(ctx, deps, usageDB, "dsh", collector.CollectRequest{},
		dshPersistConflictFixture(id), false, collector.RouterCollectResult{}, nil, nil, log); err != nil {
		t.Fatalf("inherited persist: %v", err)
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 1 {
		t.Fatalf("after inherited round warns = %d, want 1", got)
	}

	// 第 2 轮：自有副本字段不同 → Conflict 且 accepted=true（覆盖库内行）。
	// (id, true) 与 (id, false) 是不同键，必须再 Warn 一次而不是降 Debug。
	if err := persistClientBatch(ctx, deps, usageDB, "dsh", collector.CollectRequest{},
		dshPersistConflictSourceFixture(id), false, collector.RouterCollectResult{}, nil, nil, log); err != nil {
		t.Fatalf("source persist: %v", err)
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 2 {
		t.Fatalf("after accepted flip warns = %d, want 2 (accepted=true is a distinct key)", got)
	}

	// 第 3 轮：重放第 2 轮批次。库内行已被第 2 轮覆盖为相同字段，
	// SaveDSHCompaction 不再判 Conflict，本轮既无新 Warn 也无 Debug；
	// 即便未来覆盖语义变化再次判 Conflict，两个键都已登记过 Warn，
	// 只会降为 Debug，Warn 总数不增。
	if err := persistClientBatch(ctx, deps, usageDB, "dsh", collector.CollectRequest{},
		dshPersistConflictSourceFixture(id), false, collector.RouterCollectResult{}, nil, nil, log); err != nil {
		t.Fatalf("replay persist: %v", err)
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 2 {
		t.Fatalf("cumulative warns after replay = %d, want still 2", got)
	}

	// 第 4 轮：换成内容仍不同的自有副本（token 66）→ 再次 Conflict 且
	// accepted=true；键（id, true）已登记过 Warn，本轮必须降为 Debug，
	// 同时库内行被覆盖为 token 66 的内容（saved_session 即覆盖后的会话）。
	if err := persistClientBatch(ctx, deps, usageDB, "dsh", collector.CollectRequest{},
		dshPersistConflictSourceFixtureTokens(id, 66), false, collector.RouterCollectResult{}, nil, nil, log); err != nil {
		t.Fatalf("second source persist: %v", err)
	}
	if got := dshPersistConflictCount(handler, slog.LevelWarn); got != 2 {
		t.Fatalf("cumulative warns after second source conflict = %d, want still 2 (key already warned)", got)
	}
	if got := dshPersistConflictRecords(handler, slog.LevelDebug, map[string]string{
		"id": id, "accepted": "true",
		"session": "session-" + id + "-source", "saved_session": "session-" + id + "-source",
	}); got != 1 {
		t.Fatalf("second source conflict debugs (id=%s accepted=true) = %d, want 1", id, got)
	}
}
