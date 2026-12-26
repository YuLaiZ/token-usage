package db

import (
	"context"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// 家族查询必须读出 agent_parent_id：家族合并是删行重写，不读出就会把子代理
// 会话的父关系清空。主会话行读出为空串。
func TestWorkBuddyFamily_ReadsAgentParentID(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()

	if _, err := UpsertMessages(ctx, d, []model.Message{
		{ID: "a-1", SessionID: "agent-1", Client: model.ClientWorkBuddy, AgentParentID: "parent-1", TS: 1000, Date: "2026-07-15", TotalTokens: 10},
		{ID: "p-1", SessionID: "parent-1", Client: model.ClientWorkBuddy, TS: 1000, Date: "2026-07-15", TotalTokens: 20},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpsertSessionMeta(ctx, d, []model.Session{
		{ID: "agent-1", Client: model.ClientWorkBuddy, AgentParentID: "parent-1", Title: "子代理 · 任务"},
		{ID: "parent-1", Client: model.ClientWorkBuddy, Title: "父会话"},
	}); err != nil {
		t.Fatal(err)
	}

	msgs, err := WorkBuddyFamilyMessages(ctx, d, []string{"agent-1", "parent-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("家族消息行数 = %d, want 2", len(msgs))
	}
	for _, m := range msgs {
		want := ""
		if m.SessionID == "agent-1" {
			want = "parent-1"
		}
		if m.AgentParentID != want {
			t.Errorf("消息 %s agent_parent_id = %q, want %q", m.ID, m.AgentParentID, want)
		}
	}
	sess, err := WorkBuddyFamilySessions(ctx, d, []string{"agent-1", "parent-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(sess) != 2 {
		t.Fatalf("家族会话行数 = %d, want 2", len(sess))
	}
	for _, s := range sess {
		want := ""
		if s.ID == "agent-1" {
			want = "parent-1"
		}
		if s.AgentParentID != want {
			t.Errorf("会话 %s agent_parent_id = %q, want %q", s.ID, s.AgentParentID, want)
		}
		if s.ParentID != "" {
			t.Errorf("会话 %s parent_id（fork 语义）= %q, want 空", s.ID, s.ParentID)
		}
	}
}
