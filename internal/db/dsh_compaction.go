package db

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YuLaiZ/token-usage/internal/model"
)

type DSHCompactionWrite struct {
	Accepted        bool
	PreviousSession string
	RangeChanged    bool
	Conflict        bool
}

// SaveDSHCompaction 在采集事务内补写缺失的摘要，或用源摘要定稿。
// 已有同 ID 账目时，继承副本只用于比较和诊断。
func SaveDSHCompaction(ctx context.Context, tx *sql.Tx, row model.Message, source bool) (DSHCompactionWrite, error) {
	var old model.Message
	err := tx.QueryRowContext(ctx, `SELECT session_id, date, ts, model, provider,
		directory, project, input_tokens, fresh_input_tokens, output_tokens,
		cache_read_tokens, cache_create_tokens, reasoning_tokens, total_tokens
		FROM messages WHERE client=? AND id=?`, model.ClientDSH, row.ID).Scan(
		&old.SessionID, &old.Date, &old.TS, &old.Model, &old.Provider,
		&old.Directory, &old.Project, &old.InputTokens, &old.FreshInputTokens, &old.OutputTokens,
		&old.CacheReadTokens, &old.CacheCreateTokens, &old.ReasoningTokens, &old.TotalTokens)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DSHCompactionWrite{}, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := UpsertMessages(ctx, tx, []model.Message{row}); err != nil {
			return DSHCompactionWrite{}, err
		}
		return DSHCompactionWrite{Accepted: true}, nil
	}

	result := DSHCompactionWrite{
		PreviousSession: old.SessionID,
		Conflict: old.TS != row.TS || old.Model != row.Model || old.Provider != row.Provider ||
			old.InputTokens != row.InputTokens || old.OutputTokens != row.OutputTokens ||
			old.CacheReadTokens != row.CacheReadTokens || old.CacheCreateTokens != row.CacheCreateTokens ||
			old.ReasoningTokens != row.ReasoningTokens || old.TotalTokens != row.TotalTokens,
	}
	if !source {
		return result, nil
	}
	result.Accepted = true
	result.RangeChanged = old.SessionID != row.SessionID || old.TS != row.TS
	old.ID, old.Client = row.ID, row.Client
	if old == row {
		return result, nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE messages SET session_id=?, date=?, ts=?, model=?, provider=?,
		directory=?, project=?, input_tokens=?, fresh_input_tokens=?, output_tokens=?,
		cache_read_tokens=?, cache_create_tokens=?, reasoning_tokens=?, total_tokens=?
		WHERE client=? AND id=?`,
		row.SessionID, row.Date, row.TS, row.Model, row.Provider, row.Directory, row.Project,
		row.InputTokens, row.FreshInputTokens, row.OutputTokens, row.CacheReadTokens,
		row.CacheCreateTokens, row.ReasoningTokens, row.TotalTokens, model.ClientDSH, row.ID)
	return result, err
}

// RefreshDSHCompactionSessionRange 在摘要迁移后按剩余请求更新旧会话的时间范围。
func RefreshDSHCompactionSessionRange(ctx context.Context, tx *sql.Tx, sessionID string) error {
	var first, last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MIN(ts), MAX(ts) FROM messages
		WHERE session_id=? AND client=?`, sessionID, model.ClientDSH).Scan(&first, &last); err != nil {
		return err
	}
	if !first.Valid {
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=? AND client=?`, sessionID, model.ClientDSH)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET first_ts=?, last_ts=? WHERE id=? AND client=?`,
		first.Int64, last.Int64, sessionID, model.ClientDSH)
	return err
}
