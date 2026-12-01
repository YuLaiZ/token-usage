package db

import (
	"context"
	"fmt"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// Antigravity 跨端收敛的单元测试：同一配置 key 下 App/CLI/IDE 三端共用会话 id，
// 本轮落库端之外的同 id 旧行必须删除，否则消息双计、会话劈裂。逐项覆盖：
// 基本迁移、NOT EXISTS 会话保护、同批冲突防御、非法目标跳过、SQL 参数分块与空输入。

// antigravitySeedMessages 在指定 client 下批量造消息行（同一会话）。
func antigravitySeedMessages(t *testing.T, d *DB, client, sessionID string, ids ...string) {
	t.Helper()
	msgs := make([]model.Message, 0, len(ids))
	for _, id := range ids {
		msgs = append(msgs, model.Message{
			ID: id, SessionID: sessionID, Client: client,
			Date: "2026-11-20", TS: 1, TotalTokens: 10,
		})
	}
	if _, err := UpsertMessages(context.Background(), d, msgs); err != nil {
		t.Fatalf("seed messages %s: %v", client, err)
	}
}

// antigravitySeedSessions 在指定 client 下批量造会话行。
func antigravitySeedSessions(t *testing.T, d *DB, client string, ids ...string) {
	t.Helper()
	sessions := make([]model.Session, 0, len(ids))
	for _, id := range ids {
		sessions = append(sessions, model.Session{ID: id, Client: client, Directory: "/tmp/ag", Project: "ag"})
	}
	if _, err := UpsertSessionMeta(context.Background(), d, sessions); err != nil {
		t.Fatalf("seed sessions %s: %v", client, err)
	}
}

func antigravityMessageCount(t *testing.T, d *DB, client string) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM messages WHERE client = ?`, client).Scan(&n); err != nil {
		t.Fatalf("count messages %s: %v", client, err)
	}
	return n
}

func antigravitySessionCount(t *testing.T, d *DB, client string) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sessions WHERE client = ?`, client).Scan(&n); err != nil {
		t.Fatalf("count sessions %s: %v", client, err)
	}
	return n
}

// antigravityConvergeInTx 开一个事务执行收敛并提交，模拟调用方的同事务接线。
func antigravityConvergeInTx(t *testing.T, d *DB, messageTargets, sessionTargets []AntigravityConvergeTarget) AntigravityConvergeStats {
	t.Helper()
	ctx := context.Background()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	stats, err := ConvergeAntigravityClient(ctx, tx, messageTargets, sessionTargets, nil)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("ConvergeAntigravityClient: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return stats
}

// 基本迁移：App 下的同 id 消息与会话行全删，IDE 下同 id 行不动。
func TestConvergeAntigravityClient_MovesRowsToTargetClient(t *testing.T) {
	d := setupTestDB(t)
	antigravitySeedMessages(t, d, model.ClientAntigravityApp, "s", "m1", "m2")
	antigravitySeedMessages(t, d, model.ClientAntigravityIDE, "s", "m1", "m2")
	antigravitySeedSessions(t, d, model.ClientAntigravityApp, "s")
	antigravitySeedSessions(t, d, model.ClientAntigravityIDE, "s")

	stats := antigravityConvergeInTx(t, d,
		[]AntigravityConvergeTarget{
			{ID: "m1", TargetClient: model.ClientAntigravityIDE},
			{ID: "m2", TargetClient: model.ClientAntigravityIDE},
		},
		[]AntigravityConvergeTarget{{ID: "s", TargetClient: model.ClientAntigravityIDE}})

	if stats.MessagesDeleted != 2 || stats.SessionsDeleted != 1 {
		t.Fatalf("stats = (%d, %d), want (2, 1)", stats.MessagesDeleted, stats.SessionsDeleted)
	}
	if got := antigravityMessageCount(t, d, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("App messages = %d, want 0", got)
	}
	if got := antigravitySessionCount(t, d, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("App sessions = %d, want 0", got)
	}
	if got := antigravityMessageCount(t, d, model.ClientAntigravityIDE); got != 2 {
		t.Fatalf("IDE messages = %d, want 2", got)
	}
	if got := antigravitySessionCount(t, d, model.ClientAntigravityIDE); got != 1 {
		t.Fatalf("IDE sessions = %d, want 1", got)
	}
}

func TestConvergeAntigravityClient_PreservesEarliestValidTime(t *testing.T) {
	const source, target = model.ClientAntigravityApp, model.ClientAntigravityIDE
	const earlierDate, laterDate = "2026-11-27", "2026-11-28"
	for _, path := range []string{"upsert", "message-targets", "session-history"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			d := setupTestDB(t)
			tx, err := d.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()

			var messageTargets []AntigravityConvergeTarget
			cases := []struct {
				id              string
				oldTS, winnerTS int64
				wantTS          int64
				wantDate        string
			}{
				{id: "old-earlier", oldTS: 1000, winnerTS: 2000, wantTS: 1000, wantDate: earlierDate},
				{id: "winner-earlier", oldTS: 2000, winnerTS: 1000, wantTS: 1000, wantDate: laterDate},
				{id: "winner-unknown", oldTS: 1000, winnerTS: 0, wantTS: 1000, wantDate: earlierDate},
				{id: "old-unknown", oldTS: 0, winnerTS: 2000, wantTS: 2000, wantDate: laterDate},
				{id: "equal", oldTS: 2000, winnerTS: 2000, wantTS: 2000, wantDate: laterDate},
			}
			var messages []model.Message
			for _, tc := range cases {
				old := model.Message{ID: tc.id, SessionID: "s", Client: source, TS: tc.oldTS, Date: earlierDate}
				winner := model.Message{ID: tc.id, SessionID: "s", Client: target, TS: tc.winnerTS, Date: laterDate, TotalTokens: 99}
				if path == "upsert" {
					// 先写赢家的时间，再用同端写入验证同一时间选择条件。
					old.Client, old.TotalTokens = target, 99
					messages = append(messages, winner, old)
				} else {
					messages = append(messages, old, winner)
				}
				messageTargets = append(messageTargets, AntigravityConvergeTarget{ID: tc.id, TargetClient: target})
			}
			if _, err := UpsertMessages(ctx, tx, messages); err != nil {
				t.Fatal(err)
			}
			var stats AntigravityConvergeStats
			switch path {
			case "message-targets":
				stats, err = ConvergeAntigravityClient(ctx, tx, messageTargets, nil, nil)
			case "session-history":
				sessions := []AntigravityConvergeTarget{{ID: "s", TargetClient: target}}
				stats, err = ConvergeAntigravityClient(ctx, tx, nil, sessions, map[string]struct{}{"s": {}})
			}
			if err != nil {
				t.Fatal(err)
			}
			if path != "upsert" && stats.MessagesDeleted != int64(len(cases)) {
				t.Fatalf("应收敛 %d 条重复消息，实际删除 %d 条", len(cases), stats.MessagesDeleted)
			}
			for _, tc := range cases {
				var ts int64
				var date string
				var tokens int
				err := tx.QueryRowContext(ctx, `SELECT ts, date, total_tokens FROM messages WHERE client=? AND id=?`,
					target, tc.id).Scan(&ts, &date, &tokens)
				if err != nil || ts != tc.wantTS || date != tc.wantDate || tokens != 99 {
					t.Errorf("%s: ts/date/token=%d/%s/%d，期望 %d/%s/99: %v",
						tc.id, ts, date, tokens, tc.wantTS, tc.wantDate, err)
				}
			}
		})
	}
}

// NOT EXISTS 保护：旧端会话仍有未被收敛的消息时，会话行保留。
func TestConvergeAntigravityClient_KeepsSessionWithUnconvergedMessages(t *testing.T) {
	d := setupTestDB(t)
	antigravitySeedMessages(t, d, model.ClientAntigravityApp, "s", "m1", "m2")
	antigravitySeedSessions(t, d, model.ClientAntigravityApp, "s")

	stats := antigravityConvergeInTx(t, d,
		[]AntigravityConvergeTarget{{ID: "m1", TargetClient: model.ClientAntigravityIDE}}, nil)

	if stats.MessagesDeleted != 1 || stats.SessionsDeleted != 0 {
		t.Fatalf("stats = (%d, %d), want (1, 0)", stats.MessagesDeleted, stats.SessionsDeleted)
	}
	if got := antigravityMessageCount(t, d, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App messages = %d, want 1 (m2 保留)", got)
	}
	if got := antigravitySessionCount(t, d, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1 (仍有消息引用，保留)", got)
	}
}

// 冲突防御：同一 id 在同一批指向多个不同目标端时跳过，任何一侧都不删。
func TestConvergeAntigravityClient_SkipsConflictingTargets(t *testing.T) {
	d := setupTestDB(t)
	antigravitySeedMessages(t, d, model.ClientAntigravityApp, "s", "m1")
	antigravitySeedMessages(t, d, model.ClientAntigravityIDE, "s", "m1")
	antigravitySeedSessions(t, d, model.ClientAntigravityApp, "s")
	antigravitySeedSessions(t, d, model.ClientAntigravityIDE, "s")

	stats := antigravityConvergeInTx(t, d,
		[]AntigravityConvergeTarget{
			{ID: "m1", TargetClient: model.ClientAntigravityApp},
			{ID: "m1", TargetClient: model.ClientAntigravityIDE},
		},
		[]AntigravityConvergeTarget{
			{ID: "s", TargetClient: model.ClientAntigravityApp},
			{ID: "s", TargetClient: model.ClientAntigravityIDE},
		})

	if stats.MessagesDeleted != 0 || stats.SessionsDeleted != 0 {
		t.Fatalf("stats = (%d, %d), want (0, 0)", stats.MessagesDeleted, stats.SessionsDeleted)
	}
	if got := antigravityMessageCount(t, d, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App messages = %d, want 1", got)
	}
	if got := antigravityMessageCount(t, d, model.ClientAntigravityIDE); got != 1 {
		t.Fatalf("IDE messages = %d, want 1", got)
	}
	if got := antigravitySessionCount(t, d, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1", got)
	}
	if got := antigravitySessionCount(t, d, model.ClientAntigravityIDE); got != 1 {
		t.Fatalf("IDE sessions = %d, want 1", got)
	}
}

// 非 Antigravity 显示名作为目标端时跳过，不删任何行。
func TestConvergeAntigravityClient_SkipsNonAntigravityTargets(t *testing.T) {
	d := setupTestDB(t)
	antigravitySeedMessages(t, d, model.ClientAntigravityApp, "s", "m1")
	antigravitySeedSessions(t, d, model.ClientAntigravityApp, "s")

	stats := antigravityConvergeInTx(t, d,
		[]AntigravityConvergeTarget{{ID: "m1", TargetClient: model.ClientClaudeCode}},
		[]AntigravityConvergeTarget{{ID: "s", TargetClient: model.ClientClaudeCode}})

	if stats.MessagesDeleted != 0 || stats.SessionsDeleted != 0 {
		t.Fatalf("stats = (%d, %d), want (0, 0)", stats.MessagesDeleted, stats.SessionsDeleted)
	}
	if got := antigravityMessageCount(t, d, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App messages = %d, want 1", got)
	}
	if got := antigravitySessionCount(t, d, model.ClientAntigravityApp); got != 1 {
		t.Fatalf("App sessions = %d, want 1", got)
	}
}

// 分块无遗漏：超过两块的消息与会话目标（2500 > 2×998 / 2×997）全部删除。
func TestConvergeAntigravityClient_ChunksLargeBatches(t *testing.T) {
	d := setupTestDB(t)
	const total = 2500
	msgIDs := make([]string, 0, total)
	sessIDs := make([]string, 0, total)
	msgs := make([]model.Message, 0, total)
	sessions := make([]model.Session, 0, total)
	for i := 0; i < total; i++ {
		msgID := fmt.Sprintf("m%d", i)
		sessID := fmt.Sprintf("s%d", i)
		msgIDs = append(msgIDs, msgID)
		sessIDs = append(sessIDs, sessID)
		msgs = append(msgs, model.Message{
			ID: msgID, SessionID: sessID, Client: model.ClientAntigravityApp,
			Date: "2026-11-20", TS: 1,
		})
		sessions = append(sessions, model.Session{ID: sessID, Client: model.ClientAntigravityApp})
	}
	if _, err := UpsertMessages(context.Background(), d, msgs); err != nil {
		t.Fatalf("seed messages: %v", err)
	}
	if _, err := UpsertSessionMeta(context.Background(), d, sessions); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}
	messageTargets := make([]AntigravityConvergeTarget, 0, total)
	sessionTargets := make([]AntigravityConvergeTarget, 0, total)
	for i := 0; i < total; i++ {
		messageTargets = append(messageTargets, AntigravityConvergeTarget{
			ID: msgIDs[i], TargetClient: model.ClientAntigravityIDE})
		sessionTargets = append(sessionTargets, AntigravityConvergeTarget{
			ID: sessIDs[i], TargetClient: model.ClientAntigravityIDE})
	}

	stats := antigravityConvergeInTx(t, d, messageTargets, sessionTargets)

	if stats.MessagesDeleted != total || stats.SessionsDeleted != total {
		t.Fatalf("stats = (%d, %d), want (%d, %d)", stats.MessagesDeleted, stats.SessionsDeleted, total, total)
	}
	if got := antigravityMessageCount(t, d, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("App messages = %d, want 0", got)
	}
	if got := antigravitySessionCount(t, d, model.ClientAntigravityApp); got != 0 {
		t.Fatalf("App sessions = %d, want 0", got)
	}
	if got := antigravityMessageCount(t, d, model.ClientAntigravityIDE); got != 0 {
		t.Fatalf("IDE messages = %d, want 0（收敛只删旧行，不建行）", got)
	}
}

// 空输入与非收敛条目（空 ID、非 Antigravity 目标）→ 零删除、无错。
func TestConvergeAntigravityClient_EmptyAndInvalidTargets(t *testing.T) {
	d := setupTestDB(t)

	stats := antigravityConvergeInTx(t, d,
		[]AntigravityConvergeTarget{{ID: "", TargetClient: model.ClientAntigravityIDE}},
		[]AntigravityConvergeTarget{{ID: "", TargetClient: model.ClientAntigravityIDE}})
	if stats.MessagesDeleted != 0 || stats.SessionsDeleted != 0 {
		t.Fatalf("stats = (%d, %d), want (0, 0)", stats.MessagesDeleted, stats.SessionsDeleted)
	}

	stats = antigravityConvergeInTx(t, d, nil, nil)
	if stats.MessagesDeleted != 0 || stats.SessionsDeleted != 0 {
		t.Fatalf("stats = (%d, %d), want (0, 0)", stats.MessagesDeleted, stats.SessionsDeleted)
	}
}
