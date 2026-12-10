package db

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// Antigravity 三端共用配置 key "antigravity"，同一会话可能先在 App 端产生、
// 后在 CLI/IDE 端续写。messages 主键为 (client,id)、sessions 主键为 (id,client)，
// 不删旧端同 id 行会导致消息双计与会话劈裂；本文件提供调用方写事务内的收敛删除。
var antigravityConvergeClients = []string{
	model.ClientAntigravityApp,
	model.ClientAntigravityCLI,
	model.ClientAntigravityIDE,
}

// AntigravityConvergeTarget 一条需要收敛到 TargetClient 的行 ID。
type AntigravityConvergeTarget struct {
	ID           string
	TargetClient string
}

// AntigravityConvergeStats 收敛统计（供调用方记日志观察规模）。
type AntigravityConvergeStats struct {
	MessagesDeleted int64
	SessionsDeleted int64
}

const (
	// 收敛语句最多额外绑定来源端与赢家端。
	antigravityConvergeChunkIDs = upsertMaxSQLParams - 2
)

// isAntigravityConvergeClient 报告 client 是否为 Antigravity 三端显示名之一。
func isAntigravityConvergeClient(client string) bool {
	for _, c := range antigravityConvergeClients {
		if c == client {
			return true
		}
	}
	return false
}

// antigravityOtherClients 返回除 target 外的另两个 Antigravity 显示名（固定顺序）。
func antigravityOtherClients(target string) []string {
	others := make([]string, 0, 2)
	for _, c := range antigravityConvergeClients {
		if c != target {
			others = append(others, c)
		}
	}
	return others
}

// groupAntigravityTargets 把收敛目标按目标端分组（id 各归一个目标端）。
// 空 ID、目标端不是 Antigravity 显示名的条目跳过；同一 ID 在批内指向多个
// 不同目标端属冲突，防御性跳过（不删任何行），避免两个目标端互相删除。
func groupAntigravityTargets(targets []AntigravityConvergeTarget) map[string][]string {
	owner := make(map[string]string, len(targets))
	conflicts := make(map[string]struct{})
	for _, t := range targets {
		if t.ID == "" || !isAntigravityConvergeClient(t.TargetClient) {
			continue
		}
		if prior, ok := owner[t.ID]; ok {
			if prior != t.TargetClient {
				conflicts[t.ID] = struct{}{}
			}
			continue
		}
		owner[t.ID] = t.TargetClient
	}
	groups := make(map[string][]string)
	for id, target := range owner {
		if _, ok := conflicts[id]; ok {
			continue
		}
		groups[target] = append(groups[target], id)
	}
	return groups
}

// ConvergeAntigravityClient 在调用方的事务内清理旧端的同 ID 副本，并将
// migrateSessions 中会话已入库的独有消息迁到赢家。按日采集时不传迁移目标。
func ConvergeAntigravityClient(ctx context.Context, q dbtx, messageTargets, sessionTargets []AntigravityConvergeTarget, migrateSessions map[string]struct{}) (AntigravityConvergeStats, error) {
	var stats AntigravityConvergeStats
	msgGroups := groupAntigravityTargets(messageTargets)
	sessGroups := groupAntigravityTargets(sessionTargets)

	// 消息先于会话删除：会话行的 NOT EXISTS 保护检查旧端 messages 引用，
	// 本轮目标内的消息删干净后，无残留引用的旧端会话行才能安全删除。
	for _, target := range antigravityConvergeClients {
		ids := msgGroups[target]
		for _, other := range antigravityOtherClients(target) {
			for start := 0; start < len(ids); start += antigravityConvergeChunkIDs {
				end := min(start+antigravityConvergeChunkIDs, len(ids))
				if err := deleteAntigravityMessageCopies(ctx, q, ids[start:end], other, target, &stats); err != nil {
					return stats, err
				}
			}
		}
	}
	for _, target := range antigravityConvergeClients {
		ids := sessGroups[target]
		var migrateIDs []string
		for _, id := range ids {
			if _, ok := migrateSessions[id]; ok {
				migrateIDs = append(migrateIDs, id)
			}
		}
		for _, other := range antigravityOtherClients(target) {
			for start := 0; start < len(migrateIDs); start += antigravityConvergeChunkIDs {
				end := min(start+antigravityConvergeChunkIDs, len(migrateIDs))
				if err := migrateAntigravityMessages(ctx, q, migrateIDs[start:end], other, target, &stats); err != nil {
					return stats, err
				}
			}
			for start := 0; start < len(ids); start += antigravityConvergeChunkIDs {
				end := min(start+antigravityConvergeChunkIDs, len(ids))
				if err := deleteAntigravitySessions(ctx, q, ids[start:end], other, &stats); err != nil {
					return stats, err
				}
			}
		}
	}
	return stats, nil
}

// preserveAntigravityMessageTimes 在移除同 ID 副本前保留最早计费时间及对应日期。
func preserveAntigravityMessageTimes(ctx context.Context, q dbtx, scope string, args []any) error {
	_, err := q.ExecContext(ctx, `UPDATE messages
		SET (ts, date) = (excluded.ts, excluded.date)
		FROM messages AS excluded
		WHERE excluded.client = ? AND messages.client = ?
		  AND messages.id = excluded.id AND messages.session_id = excluded.session_id
		  AND (`+antigravityMessageEarlierTime+`) AND `+scope, args...)
	if err != nil {
		return fmt.Errorf("保留 Antigravity 消息的计费时间和日期失败: %w", err)
	}
	return nil
}

// deleteAntigravityMessageCopies 按本轮已写入的消息 ID 收敛旧端副本。
func deleteAntigravityMessageCopies(ctx context.Context, q dbtx, ids []string, source, target string, stats *AntigravityConvergeStats) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+2)
	args = append(args, source, target)
	for _, id := range ids {
		args = append(args, id)
	}
	if err := preserveAntigravityMessageTimes(ctx, q, "excluded.id IN ("+placeholders+")", args); err != nil {
		return err
	}

	deleteArgs := append(args[:1], args[2:]...)
	result, err := q.ExecContext(ctx, `DELETE FROM messages WHERE client = ? AND id IN (`+placeholders+`)`, deleteArgs...)
	if err != nil {
		return fmt.Errorf("删除旧 Antigravity 端重复消息失败: %w", err)
	}
	if n, err := result.RowsAffected(); err == nil {
		stats.MessagesDeleted += n
	}
	return nil
}

// migrateAntigravityMessages 迁移完整会话的既有历史。赢家中已有同 ID 的行
// 优先；只有赢家已接收的同会话重复行才会从旧端删除。
func migrateAntigravityMessages(ctx context.Context, q dbtx, ids []string, source, target string, stats *AntigravityConvergeStats) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]interface{}, 0, len(ids)+2)
	args = append(args, source, target)
	for _, id := range ids {
		args = append(args, id)
	}
	if _, err := q.ExecContext(ctx, `UPDATE messages AS old
		SET client = winner.client, directory = winner.directory, project = winner.project,
		    agent_parent_id = COALESCE(NULLIF(winner.agent_parent_id, ''), old.agent_parent_id)
		FROM sessions AS winner
		WHERE old.client = ? AND winner.client = ? AND winner.id = old.session_id
		  AND old.session_id IN (`+placeholders+`)
		  AND NOT EXISTS (SELECT 1 FROM messages AS existing
		                  WHERE existing.client = winner.client AND existing.id = old.id)`, args...); err != nil {
		return fmt.Errorf("迁移旧 Antigravity 端消息失败: %w", err)
	}

	if err := preserveAntigravityMessageTimes(ctx, q, "excluded.session_id IN ("+placeholders+")", args); err != nil {
		return err
	}
	result, err := q.ExecContext(ctx, `DELETE FROM messages AS old
		WHERE old.client = ?
		  AND EXISTS (SELECT 1 FROM messages AS existing
		              WHERE existing.client = ? AND existing.id = old.id AND existing.session_id = old.session_id)
		  AND old.session_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return fmt.Errorf("删除旧 Antigravity 端重复消息失败: %w", err)
	}
	if n, err := result.RowsAffected(); err == nil {
		stats.MessagesDeleted += n
	}
	return nil
}

// deleteAntigravitySessions 保留旧端仍有消息引用的会话，避免产生孤儿消息。
func deleteAntigravitySessions(ctx context.Context, q dbtx, ids []string, client string, stats *AntigravityConvergeStats) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+2)
	args = append(args, client)
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, client)
	result, err := q.ExecContext(ctx, `DELETE FROM sessions WHERE client = ? AND id IN (`+placeholders+`)
		AND NOT EXISTS (SELECT 1 FROM messages WHERE messages.client = ? AND messages.session_id = sessions.id)`, args...)
	if err != nil {
		return fmt.Errorf("删除旧 Antigravity 端会话失败: %w", err)
	}
	if n, err := result.RowsAffected(); err == nil {
		stats.SessionsDeleted += n
	}
	return nil
}

// ConvergeAntigravityForks pares only the two exact ledger requests named by a
// proven fork. Both rows must exist before deleting either one.
func ConvergeAntigravityForks(ctx context.Context, q dbtx, copies []model.AntigravityForkCopy, dates []string, fullScan bool) (map[AntigravityConvergeTarget]struct{}, error) {
	removed := make(map[AntigravityConvergeTarget]struct{})
	for _, copy := range copies {
		if !isAntigravityConvergeClient(copy.Client) || copy.SessionID == copy.SourceSession {
			continue
		}
		sourceClient, err := matchAntigravityForkSource(ctx, q, copy, dates)
		if err != nil {
			return nil, err
		}
		if sourceClient == "" {
			continue
		}
		loser := AntigravityConvergeTarget{ID: copy.MessageID, TargetClient: copy.Client}
		session := copy.SessionID
		move := copy.Promoted && fullScan
		if move {
			loser = AntigravityConvergeTarget{ID: copy.SourceMessage, TargetClient: sourceClient}
			session = copy.SourceSession
		}
		if _, err := q.ExecContext(ctx, `DELETE FROM messages WHERE client = ? AND id = ? AND session_id = ?`,
			loser.TargetClient, loser.ID, session); err != nil {
			return nil, err
		}
		removed[loser] = struct{}{}
		if move {
			if err := deletePromotedSideQuestionIfEmpty(ctx, q, sourceClient, session); err != nil {
				return nil, err
			}
		}
	}
	return removed, nil
}

func matchAntigravityForkSource(ctx context.Context, q dbtx, copy model.AntigravityForkCopy, dates []string) (string, error) {
	// A source without a live winner must match uniquely across the three clients.
	// When a winner exists, the earlier cross-client convergence made it authoritative.
	const query = `
		SELECT source.client, target.date,
		       source.ts = target.ts AND source.date = target.date AND source.model = target.model
		       AND source.input_tokens = target.input_tokens AND source.fresh_input_tokens = target.fresh_input_tokens
		       AND source.output_tokens = target.output_tokens AND source.cache_read_tokens = target.cache_read_tokens
		       AND source.cache_create_tokens = target.cache_create_tokens AND source.reasoning_tokens = target.reasoning_tokens
		       AND source.total_tokens = target.total_tokens
		FROM messages AS target
		JOIN messages AS source ON source.id = ? AND source.session_id = ?
		WHERE target.client = ? AND target.id = ? AND target.session_id = ?
		  AND (? = '' OR source.client = ?)
		  AND source.client IN (?, ?, ?)
		LIMIT 2`
	rows, err := q.QueryContext(ctx, query, copy.SourceMessage, copy.SourceSession,
		copy.Client, copy.MessageID, copy.SessionID, copy.SourceClient, copy.SourceClient,
		model.ClientAntigravityApp, model.ClientAntigravityCLI, model.ClientAntigravityIDE)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", rows.Err()
	}
	var client, date string
	var sameUsage bool
	if err := rows.Scan(&client, &date, &sameUsage); err != nil {
		return "", err
	}
	if rows.Next() || !sameUsage || (len(dates) > 0 && !slices.Contains(dates, date)) {
		return "", nil
	}
	return client, rows.Err()
}

func deletePromotedSideQuestionIfEmpty(ctx context.Context, q dbtx, client, id string) error {
	_, err := q.ExecContext(ctx, `DELETE FROM sessions WHERE client = ? AND id = ?
		AND NOT EXISTS (SELECT 1 FROM messages WHERE client = ? AND session_id = ?)
		AND NOT EXISTS (SELECT 1 FROM sessions WHERE client IN (?, ?, ?) AND (agent_parent_id = ? OR parent_id = ?))
		AND NOT EXISTS (SELECT 1 FROM messages WHERE client IN (?, ?, ?) AND agent_parent_id = ?)`,
		client, id, client, id,
		model.ClientAntigravityApp, model.ClientAntigravityCLI, model.ClientAntigravityIDE, id, id,
		model.ClientAntigravityApp, model.ClientAntigravityCLI, model.ClientAntigravityIDE, id)
	return err
}
