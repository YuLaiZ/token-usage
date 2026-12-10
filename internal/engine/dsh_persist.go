package engine

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// applyDSHPersistPlan 在写事务内执行 DSH 的零值撤销：
// 先按请求日期范围删除，再只读检查是否仍有同 ID 行（日期不符的残留），
// 有则告警；最后交给随后的 UpsertMessages 写入本轮消息。
func applyDSHPersistPlan(
	ctx context.Context,
	tx *sql.Tx,
	plan []collector.DSHObsoleteMessage,
	dates []string,
	log *slog.Logger,
) error {
	// 落库名是显示名，不是配置 key（engine 传入的 client 是 dsh）。
	client := model.ClientDSH
	if len(plan) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(plan))
	ids := make([]string, 0, len(plan))
	for _, item := range plan {
		if _, ok := seen[item.ID]; ok {
			continue
		}
		seen[item.ID] = struct{}{}
		ids = append(ids, item.ID)
	}
	if _, err := db.DeleteMessagesByClientAndIDs(ctx, tx, client, dates, ids); err != nil {
		return fmt.Errorf("delete dsh obsolete messages: %w", err)
	}
	remaining, err := db.FindMessageIDsByClient(ctx, tx, client, ids)
	if err != nil {
		return fmt.Errorf("check dsh obsolete residual: %w", err)
	}
	if log != nil {
		for id, date := range remaining {
			log.Warn("dsh obsolete message still present after delete",
				"id", id, "db_date", date, "request_dates", dates)
		}
	}
	return nil
}

// persistDSHCompactions 按归属规则写摘要，再更新获选会话及迁出会话的元数据。
func persistDSHCompactions(
	ctx context.Context, tx *sql.Tx, deps *Deps, collected *collector.CollectResult, accepted []model.Message, log *slog.Logger,
) ([]model.Message, error) {
	if len(collected.DSHCompactions) == 0 {
		return accepted, nil
	}
	var sessions []model.Session
	refreshRanges := make(map[string]struct{})
	for _, message := range collected.Messages {
		compaction, ok := collected.DSHCompactions[message.ID]
		if !ok {
			continue
		}
		write, err := db.SaveDSHCompaction(ctx, tx, message, !compaction.Inherited)
		if err != nil {
			return nil, err
		}
		if write.Conflict && log != nil {
			// 冲突告警按（id, accepted）在 Deps 生命周期内去重：继承副本每轮
			// 写事务都重放，首 Warn 后续降为 Debug，避免守护进程轮次刷屏。
			deps.reportDSHCompactionAlert(log,
				dshPersistAlertKey{id: message.ID, accepted: write.Accepted},
				"dsh compaction summary differs from saved usage",
				"id", message.ID, "session", message.SessionID,
				"saved_session", write.PreviousSession, "accepted", write.Accepted)
		}
		if write.Accepted {
			sessions = append(sessions, compaction.Session)
			accepted = append(accepted, message)
		}
		if write.RangeChanged {
			refreshRanges[write.PreviousSession] = struct{}{}
		}
	}
	if _, err := db.UpsertSessionMeta(ctx, tx, sessions); err != nil {
		return nil, err
	}
	for id := range refreshRanges {
		if err := db.RefreshDSHCompactionSessionRange(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	return accepted, nil
}
