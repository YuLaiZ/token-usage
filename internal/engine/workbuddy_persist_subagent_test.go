package engine

import (
	"context"
	"io"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
)

const (
	wbSubAgentSessionID = "agent-sid-0001"
	wbSubAgentParentID  = "parent-0001"
)

// wbSubAgentRow 构造子代理会话的消息行：带父关系，目录与 project 自洽。
func wbSubAgentRow(id, client, parentID string, ts, total int64) model.Message {
	return model.Message{ID: id, SessionID: wbSubAgentSessionID, AgentParentID: parentID, Client: client,
		Date: "2026-07-15", TS: ts, Directory: "/Users/test/WorkBuddy/app", Project: "app", TotalTokens: total}
}

// wbSubAgentSession 构造子代理会话行：agent_parent_id 为父会话，parent_id（fork
// 语义）为空。
func wbSubAgentSession(client, parentID string) model.Session {
	return model.Session{ID: wbSubAgentSessionID, Client: client, Directory: "/Users/test/WorkBuddy/app", Project: "app",
		Title: "子代理 · 任务", AgentParentID: parentID, FirstTS: 1000, LastTS: 2000}
}

// wbSubAgentPlan 构造子代理会话的目标归属计划（继承父会话 client）。
func wbSubAgentPlan(client, parentID string) collector.WorkBuddySessionPlan {
	return collector.WorkBuddySessionPlan{SessionID: wbSubAgentSessionID, Client: client, Playground: false,
		Project: "app", Directory: "/Users/test/WorkBuddy/app", Title: "子代理 · 任务", HasJSONL: true,
		AgentParentID: parentID, FirstTS: 1000, LastTS: 2000}
}

// wbRunWorkBuddy 以固定采集结果跑一轮 WorkBuddy 采集（完整无日期复核形态）。
func wbRunWorkBuddy(t *testing.T, usageDB *db.DB, res collector.CollectResult) {
	t.Helper()
	c := fixedResultCollector("workbuddy", res)
	result := RunCollect(context.Background(), testDeps(true, c), usageDB,
		collectTestLogger(), io.Discard, "workbuddy", collector.CollectRequest{}, true, false)
	if !result.Complete() {
		t.Fatalf("采集应成功: %+v", result)
	}
}

// wbAssertAgentParents 断言子代理会话全部消息行与会话行的 agent_parent_id 等于
// want、parent_id 为空、client 等于 wantClient，且消息行数等于 wantMsgs。
func wbAssertAgentParents(t *testing.T, usageDB *db.DB, wantParent, wantClient string, wantMsgs int) {
	t.Helper()
	rows, err := usageDB.QueryContext(context.Background(),
		`SELECT id, client, agent_parent_id FROM messages WHERE session_id=? ORDER BY id`, wbSubAgentSessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id, client, parent string
		if err := rows.Scan(&id, &client, &parent); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if parent != wantParent {
			t.Errorf("消息 %s agent_parent_id = %q, want %q", id, parent, wantParent)
		}
		if client != wantClient {
			t.Errorf("消息 %s client = %q, want %q", id, client, wantClient)
		}
	}
	if len(ids) != wantMsgs {
		t.Errorf("消息行数 = %d (%v), want %d", len(ids), ids, wantMsgs)
	}
	var client, parent, forkParent, title string
	if err := usageDB.QueryRowContext(context.Background(),
		`SELECT client, agent_parent_id, parent_id, title FROM sessions WHERE id=?`, wbSubAgentSessionID).
		Scan(&client, &parent, &forkParent, &title); err != nil {
		t.Fatalf("读取子代理会话行失败: %v", err)
	}
	if parent != wantParent {
		t.Errorf("会话行 agent_parent_id = %q, want %q", parent, wantParent)
	}
	if forkParent != "" {
		t.Errorf("会话行 parent_id（fork 语义）= %q, want 空", forkParent)
	}
	if client != wantClient {
		t.Errorf("会话行 client = %q, want %q", client, wantClient)
	}
	if title != "子代理 · 任务" {
		t.Errorf("会话行 title = %q, want 子代理标题", title)
	}
}

// 子代理会话的父关系在首次落库、幂等重放与家族重归属（删行重写）后都保持：
// messages 与 sessions 的 agent_parent_id 均不被合并清空，parent_id 保持为空。
func TestWorkBuddyPersist_SubAgentParentIDPersistedAndKept(t *testing.T) {
	usageDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()

	messages := []model.Message{
		wbSubAgentRow("a-1", model.ClientWorkBuddy, wbSubAgentParentID, 1000, 10),
		wbSubAgentRow("a-2", model.ClientWorkBuddy, wbSubAgentParentID, 2000, 20),
	}
	first := collector.CollectResult{
		Messages:       messages,
		Sessions:       []model.Session{wbSubAgentSession(model.ClientWorkBuddy, wbSubAgentParentID)},
		WorkBuddyPlans: []collector.WorkBuddySessionPlan{wbSubAgentPlan(model.ClientWorkBuddy, wbSubAgentParentID)},
	}
	// 第一轮：首次落库。
	wbRunWorkBuddy(t, usageDB, first)
	wbAssertAgentParents(t, usageDB, wbSubAgentParentID, model.ClientWorkBuddy, 2)
	// 第二轮：幂等重放，父关系不变、消息数不增。
	wbRunWorkBuddy(t, usageDB, first)
	wbAssertAgentParents(t, usageDB, wbSubAgentParentID, model.ClientWorkBuddy, 2)

	// 第三轮：父会话改为 expert，子代理 client 随之继承——家族合并把普通
	// WorkBuddy 行删后按目标 client 重写，父关系必须随之保留。
	expert := model.WorkBuddyExpertClientKey("exp-1")
	rekeyed := collector.CollectResult{
		WorkBuddyPlans: []collector.WorkBuddySessionPlan{wbSubAgentPlan(expert, wbSubAgentParentID)},
	}
	wbRunWorkBuddy(t, usageDB, rekeyed)
	wbAssertAgentParents(t, usageDB, wbSubAgentParentID, expert, 2)
	var stray int
	if err := usageDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM sessions WHERE id=? AND client<>?`, wbSubAgentSessionID, expert).Scan(&stray); err != nil {
		t.Fatal(err)
	}
	if stray != 0 {
		t.Errorf("普通 client 会话行残留 %d 行", stray)
	}
}

// 存量子代理行缺父关系时，带父关系的计划经合并判定有差异而删行重写补齐
// （本轮不给消息，证明补齐来自合并路径而非消息 upsert）。
func TestWorkBuddyPersist_SubAgentParentIDBackfilled(t *testing.T) {
	usageDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()

	if _, err := db.UpsertMessages(context.Background(), usageDB, []model.Message{
		wbSubAgentRow("a-1", model.ClientWorkBuddy, "", 1000, 10),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertSessionMeta(context.Background(), usageDB, []model.Session{
		wbSubAgentSession(model.ClientWorkBuddy, ""),
	}); err != nil {
		t.Fatal(err)
	}

	wbRunWorkBuddy(t, usageDB, collector.CollectResult{
		WorkBuddyPlans: []collector.WorkBuddySessionPlan{wbSubAgentPlan(model.ClientWorkBuddy, wbSubAgentParentID)},
	})
	wbAssertAgentParents(t, usageDB, wbSubAgentParentID, model.ClientWorkBuddy, 1)
}

// mergeWorkBuddySession 在计划无父关系（仅历史刷新形态）时保留历史行已有的
// 父关系：目标侧会话行优先，其次任一会话行，再次消息行；主会话全空保持为空。
func TestWorkBuddyMergeWorkBuddySession_KeepsHistoricalAgentParent(t *testing.T) {
	plan := wbSubAgentPlan(model.ClientWorkBuddy, "")
	plan.HasJSONL = false
	msgRows := []model.Message{wbSubAgentRow("a-1", model.ClientWorkBuddy, wbSubAgentParentID, 1000, 10)}

	// 仅消息行携带父关系 → 会话行与消息行都取到。
	merge := mergeWorkBuddySession(plan, msgRows, nil)
	if len(merge.messages) != 1 || merge.messages[0].AgentParentID != wbSubAgentParentID ||
		merge.session.AgentParentID != wbSubAgentParentID {
		t.Errorf("历史消息父关系未保留: msg=%+v session=%+v", merge.messages, merge.session)
	}
	// 会话行携带父关系、消息行为空 → 会话行取到。
	expert := model.WorkBuddyExpertClientKey("exp-1")
	merge = mergeWorkBuddySession(plan, nil, []model.Session{wbSubAgentSession(expert, wbSubAgentParentID)})
	if merge.session.AgentParentID != wbSubAgentParentID {
		t.Errorf("历史会话父关系未保留: %+v", merge.session)
	}
	// 主会话：历史全空 → 合并结果为空，不会被误填。
	mainPlan := wbPlan("parent-0001", model.ClientWorkBuddy, "app", "父会话", "/Users/test/WorkBuddy/app", false)
	merge = mergeWorkBuddySession(mainPlan, []model.Message{wbRow("p-1", "parent-0001", model.ClientWorkBuddy, 1000, 10)},
		[]model.Session{{ID: "parent-0001", Client: model.ClientWorkBuddy, Directory: "/Users/test/WorkBuddy/app", Project: "app", Title: "父会话"}})
	if merge.messages[0].AgentParentID != "" || merge.session.AgentParentID != "" {
		t.Errorf("主会话父关系应为空: msg=%+v session=%+v", merge.messages, merge.session)
	}
}

// 相等判定纳入 AgentParentID：父关系不同即视为有差异，触发删行重写修复。
func TestWorkBuddyPersistEqual_IncludesAgentParentID(t *testing.T) {
	if workBuddyMessageEqual(model.Message{AgentParentID: "a"}, model.Message{AgentParentID: "b"}) {
		t.Error("消息 agent_parent_id 不同应判定为不相等")
	}
	if workBuddySessionEqual(model.Session{AgentParentID: "a"}, model.Session{AgentParentID: ""}) {
		t.Error("会话 agent_parent_id 不同应判定为不相等")
	}
}

// 计划无父关系（主会话/仅历史刷新）而库行已有父关系时：合并保留历史父关系，
// verify 的校验基准与合并语义一致，不得把保留值反向判为残留而导致写轮失败。
func TestWorkBuddyPersist_MainSessionKeepsHistoricalAgentParentWhenPlanEmpty(t *testing.T) {
	usageDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()
	ctx := context.Background()

	legacy := []model.Message{{ID: "m1", SessionID: "parent-0001", AgentParentID: "legacy-parent",
		Client: model.ClientWorkBuddy, Date: "2026-07-15", TS: 1000, Directory: "/Users/test/WorkBuddy/app",
		Project: "app", TotalTokens: 10}}
	if _, err := db.UpsertMessages(ctx, usageDB, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertSessionMeta(ctx, usageDB, []model.Session{{ID: "parent-0001", Client: model.ClientWorkBuddy,
		AgentParentID: "legacy-parent", Directory: "/Users/test/WorkBuddy/app", Project: "app", Title: "t", FirstTS: 1000, LastTS: 1000}}); err != nil {
		t.Fatal(err)
	}

	// 主会话计划不带父关系，且本轮不产消息：合并须保留历史父关系并通过 verify。
	wbRunWorkBuddy(t, usageDB, collector.CollectResult{
		WorkBuddyPlans: []collector.WorkBuddySessionPlan{wbPlan("parent-0001", model.ClientWorkBuddy, "app", "t", "/Users/test/WorkBuddy/app", false)},
	})
	var msgParent, sessParent string
	if err := usageDB.QueryRowContext(ctx, `SELECT agent_parent_id FROM messages WHERE id='m1'`).Scan(&msgParent); err != nil {
		t.Fatal(err)
	}
	if err := usageDB.QueryRowContext(ctx, `SELECT agent_parent_id FROM sessions WHERE id='parent-0001'`).Scan(&sessParent); err != nil {
		t.Fatal(err)
	}
	if msgParent != "legacy-parent" || sessParent != "legacy-parent" {
		t.Errorf("历史父关系应保留: msg=%q sess=%q", msgParent, sessParent)
	}
}
