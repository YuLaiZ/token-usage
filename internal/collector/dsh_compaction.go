package collector

import (
	"encoding/json"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/YuLaiZ/token-usage/internal/model"
)

type dshCompactionCandidate struct {
	id        string
	message   parsedMessage
	inherited bool
}

func (r *parsedResult) addCompaction(event dshEvent, inherited bool) {
	var data struct {
		ID string `json:"compactionId"`
		dshSource
		Usage *struct {
			dshUsage
			Total     json.RawMessage `json:"totalTokens"`
			Reasoning json.RawMessage `json:"reasoningTokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(event.Data, &data); err != nil {
		r.noteCompaction("invalid-summary")
		return
	}
	if data.Usage == nil {
		return
	}
	usage := data.Usage.dshUsage
	var total int64
	for _, count := range [...]int64{usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens} {
		if count < 0 || count > math.MaxInt64-total {
			r.noteCompaction("invalid-token-count")
			return
		}
		total += count
	}
	if total == 0 {
		return
	}
	if strings.TrimSpace(data.ID) == "" {
		r.noteCompaction("missing-compaction-id")
		return
	}
	// 旧格式独立迁移源与分叉时，可能给同一继承事件生成不同 ID。
	// 再次分叉会原样复制已生成的 ID，单凭继承记录无法认定它来自真正的源。
	if inherited && strings.HasPrefix(data.ID, "legacy-compaction:") {
		r.noteCompaction("ambiguous-inherited-legacy-id")
		return
	}
	if event.Time <= 0 || time.UnixMilli(event.Time).Year() > 9999 {
		r.noteCompaction("invalid-time")
		return
	}
	if raw := data.Usage.Total; len(raw) > 0 {
		var reported *int64
		if err := json.Unmarshal(raw, &reported); err != nil || reported != nil && *reported != total {
			r.noteCompaction("inconsistent-total")
		}
	}
	if raw := data.Usage.Reasoning; len(raw) > 0 {
		if err := json.Unmarshal(raw, &usage.ReasoningTokens); err != nil || usage.ReasoningTokens < 0 {
			r.noteCompaction("invalid-reasoning-count")
			usage.ReasoningTokens = 0
		}
	}
	r.Compactions = append(r.Compactions, dshCompactionCandidate{
		id:        "dsh:compaction:" + data.ID,
		inherited: inherited,
		message: parsedMessage{
			FirstSeenTS:      event.Time,
			Model:            data.Model,
			Provider:         data.Provider,
			InputTokens:      usage.InputTokens,
			OutputTokens:     usage.OutputTokens,
			CacheReadTokens:  usage.CacheReadTokens,
			CacheWriteTokens: usage.CacheWriteTokens,
			ReasoningTokens:  usage.ReasoningTokens,
			TotalTokens:      total,
		},
	})
}

func (r *parsedResult) noteCompaction(reason string) {
	if r.CompactionNotes == nil {
		r.CompactionNotes = make(map[string]int)
	}
	r.CompactionNotes[reason]++
}

type dshCompactionWinner struct {
	candidate dshCompactionCandidate
	session   model.Session
}

// mergeDSHCompactions 按压缩 ID 归并各日志的摘要候选：字段不同的同 ID 候选
// 记冲突告警（采集器实例内去重，首 Warn 后续 Debug），并按继承优先、
// 会话 ID 兜底保留赢家。
func (c *DSHCollector) mergeDSHCompactions(winners map[string]dshCompactionWinner, candidates []dshCompactionCandidate, session model.Session, log *slog.Logger) {
	for _, candidate := range candidates {
		old, found := winners[candidate.id]
		if found && old.candidate.message != candidate.message {
			c.reportCompactionAlert(log,
				dshCompactionAlertKey{reason: dshCompactionAlertConflict, id: candidate.id},
				"conflicting dsh compaction summaries",
				"id", candidate.id, "session", session.ID, "other_session", old.session.ID)
		}
		if !found || old.candidate.inherited && !candidate.inherited ||
			old.candidate.inherited == candidate.inherited && session.ID < old.session.ID {
			winners[candidate.id] = dshCompactionWinner{candidate: candidate, session: session}
		}
	}
}

func appendDSHCompactions(result *CollectResult, winners map[string]dshCompactionWinner, dates []string) {
	if len(winners) == 0 {
		return
	}
	sessions := make(map[string]model.Session, len(result.Sessions))
	for _, session := range result.Sessions {
		sessions[session.ID] = session
	}
	for _, id := range slices.Sorted(maps.Keys(winners)) {
		winner := winners[id]
		session, found := sessions[winner.session.ID]
		if !found {
			session = winner.session
		}
		message := winner.candidate.message
		message.SessionID, message.Directory, message.Project = session.ID, session.Directory, session.Project
		row := toModelMessage(message)
		if len(dates) != 0 && !slices.Contains(dates, row.Date) {
			continue
		}
		row.ID = id
		session.FirstTS, session.LastTS = row.TS, row.TS
		result.Messages = append(result.Messages, row)
		if result.DSHCompactions == nil {
			result.DSHCompactions = make(map[string]DSHCompaction)
		}
		result.DSHCompactions[id] = DSHCompaction{Session: session, Inherited: winner.candidate.inherited}
	}
}
