package db

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/YuLaiZ/token-usage/internal/model"
)

type antigravityUsageRow struct {
	id, session, date, digest string
	epoch, step               int
	ts                        int64
	nativeTime                time.Time
}

// AntigravityUsageRemoval identifies an exact request regardless of which
// client owns it after cross-client convergence.
type AntigravityUsageRemoval struct {
	ID, Session    string
	meteredCopy    bool
	promotedSource bool
}

func parseAntigravityUsageRow(row *antigravityUsageRow) bool {
	suffix, ok := strings.CutPrefix(row.id, row.session+model.AntigravityNativeUsageMarker)
	if !ok {
		return false
	}
	parts := strings.Split(suffix, ":")
	if len(parts) != 4 || len(parts[3]) != 64 {
		return false
	}
	epoch, errEpoch := strconv.Atoi(parts[0])
	step, errStep := strconv.Atoi(parts[1])
	t, errTime := time.Parse(model.AntigravityNativeUsageTimeLayout, parts[2])
	if errEpoch != nil || errStep != nil || errTime != nil || step < 0 || epoch < 0 {
		return false
	}
	row.epoch, row.step, row.nativeTime, row.digest = epoch, step, t, parts[3]
	return true
}

func antigravityMeteredSlot(session, id string) (epoch, step int, ok bool) {
	suffix, ok := strings.CutPrefix(id, session+":")
	if !ok {
		return 0, 0, false
	}
	parts := strings.Split(suffix, ":")
	if len(parts) == 7 && parts[0] == "rewind" {
		var err error
		epoch, err = strconv.Atoi(parts[1])
		if err != nil || epoch <= 0 {
			return 0, 0, false
		}
		parts = parts[2:]
	}
	if len(parts) != 5 || parts[0] != "step" || parts[2] != "at" || len(parts[4]) != 64 {
		return 0, 0, false
	}
	step, err := strconv.Atoi(parts[1])
	ts, timeErr := strconv.ParseInt(parts[3], 10, 64)
	return epoch, step, err == nil && step >= 0 && timeErr == nil && ts > 0
}

func loadAntigravityUsageRows(ctx context.Context, q dbtx, session string, nativeOnly bool) ([]antigravityUsageRow, error) {
	prefix := session + ":"
	if nativeOnly {
		prefix = session + model.AntigravityNativeUsageMarker
	}
	rows, err := q.QueryContext(ctx, "SELECT id, ts, date FROM messages"+
		" WHERE session_id = ? AND client IN (?, ?, ?) AND id >= ? AND id < ?",
		session, antigravityConvergeClients[0], antigravityConvergeClients[1], antigravityConvergeClients[2],
		prefix, prefix[:len(prefix)-1]+";")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []antigravityUsageRow
	for rows.Next() {
		row := antigravityUsageRow{session: session}
		if err := rows.Scan(&row.id, &row.ts, &row.date); err != nil {
			return nil, err
		}
		if parseAntigravityUsageRow(&row) {
			result = append(result, row)
		} else if !nativeOnly {
			if epoch, step, ok := antigravityMeteredSlot(session, row.id); ok {
				row.epoch, row.step = epoch, step
				result = append(result, row)
			}
		}
	}
	return result, rows.Err()
}

func (row antigravityUsageRow) retainedBy(proof model.AntigravityUsageEvidence, anchors []model.AntigravityUsageAnchor) bool {
	for _, anchor := range anchors {
		if row.step == anchor.StepIndex && row.epoch == anchor.Epoch && row.digest == anchor.InputDigest &&
			!row.nativeTime.Before(anchor.First) && row.nativeTime.Before(anchor.Before) &&
			(row.epoch != proof.Epoch || anchor.CoveredAtLine > 0 && anchor.CoveredAtLine < proof.FirstLine) {
			return true
		}
	}
	return false
}

func (row antigravityUsageRow) distinctFrom(session string, proof model.AntigravityUsageEvidence, anchors []model.AntigravityUsageAnchor) bool {
	if row.session != session && row.session != proof.PromotedSource {
		return false
	}
	if row.retainedBy(proof, anchors) {
		return true
	}
	// Two independently corroborated native timestamps and user inputs can
	// distinguish same-slot requests from diverged client transcripts.
	current := antigravityUsageRow{id: proof.NativeID, session: session}
	return proof.InheritedSource == "" && parseAntigravityUsageRow(&current) &&
		row.digest != current.digest && !row.nativeTime.Equal(current.nativeTime)
}

func (row antigravityUsageRow) matches(session string, proof model.AntigravityUsageEvidence) bool {
	if proof.NativeID == row.id {
		return true
	}
	if row.session == session && row.epoch == proof.AnchorEpoch && row.digest == proof.InputDigest &&
		!proof.AnchorFirst.IsZero() && !row.nativeTime.Before(proof.AnchorFirst) && row.nativeTime.Before(proof.AnchorBefore) {
		return true
	}
	if row.session != session && row.session != proof.PromotedSource && row.session != proof.InheritedSource {
		return false
	}
	target := antigravityUsageRow{id: proof.NativeID, session: session}
	return parseAntigravityUsageRow(&target) && row.step == target.step &&
		row.nativeTime.Equal(target.nativeTime) && row.digest == target.digest
}

// PlanAntigravityUsage resolves native-derived rows against incoming JSONL
// and the current ledger. The caller applies the writes and removals in q.
func PlanAntigravityUsage(ctx context.Context, q dbtx, messages []model.Message,
	evidence map[string]model.AntigravityUsageEvidence, anchors map[string][]model.AntigravityUsageAnchor,
	dates []string, full bool,
) ([]model.Message, []AntigravityUsageRemoval, error) {
	if len(evidence) == 0 {
		return messages, nil, nil
	}
	bySession := make(map[string][]antigravityUsageRow)
	needOrdinary := make(map[string]bool)
	for _, m := range messages {
		proof, ok := evidence[m.ID]
		if !ok {
			continue
		}
		if strings.HasPrefix(m.ID, m.SessionID+model.AntigravityNativeUsageMarker) {
			needOrdinary[m.SessionID] = true
			needOrdinary[proof.PromotedSource] = true
		}
	}
	load := func(session string) error {
		if session == "" {
			return nil
		}
		if _, ok := bySession[session]; ok {
			return nil
		}
		rows, err := loadAntigravityUsageRows(ctx, q, session, !needOrdinary[session])
		if err == nil {
			bySession[session] = rows
		}
		return err
	}
	claims := make(map[string]string)
	ordinary := make(map[string]map[int][]int)
	for _, m := range messages {
		proof, ok := evidence[m.ID]
		if !ok {
			continue
		}
		for _, session := range []string{m.SessionID, proof.PromotedSource, proof.InheritedSource} {
			if err := load(session); err != nil {
				return nil, nil, err
			}
		}
		if strings.HasPrefix(m.ID, m.SessionID+model.AntigravityNativeUsageMarker) {
			continue
		}
		if ordinary[m.SessionID] == nil {
			ordinary[m.SessionID] = make(map[int][]int)
		}
		ordinary[m.SessionID][proof.StepIndex] = append(ordinary[m.SessionID][proof.StepIndex], proof.Epoch)
		for _, session := range []string{m.SessionID, proof.PromotedSource} {
			for _, row := range bySession[session] {
				if row.nativeTime.IsZero() || row.step != proof.StepIndex || !row.matches(m.SessionID, proof) {
					continue
				}
				if prior, exists := claims[row.id]; !exists || prior == m.ID {
					claims[row.id] = m.ID
				} else {
					claims[row.id] = ""
				}
			}
		}
	}

	var removals []AntigravityUsageRemoval
	removed := make(map[string]bool)
	replacements := make(map[string]bool)
	keep := make([]model.Message, 0, len(messages))
	for _, m := range messages {
		proof, ok := evidence[m.ID]
		if !ok {
			keep = append(keep, m)
			continue
		}
		current := antigravityUsageRow{id: m.ID, session: m.SessionID}
		native := parseAntigravityUsageRow(&current)
		blocked := native && slices.Contains(ordinary[m.SessionID][proof.StepIndex], proof.Epoch)
		var exact, uncertain []antigravityUsageRow
		for _, session := range []string{m.SessionID, proof.PromotedSource} {
			for _, row := range bySession[session] {
				if row.step != proof.StepIndex || row.id == m.ID {
					continue
				}
				if row.nativeTime.IsZero() {
					if native && (row.session != m.SessionID || row.epoch == proof.Epoch ||
						!slices.Contains(ordinary[m.SessionID][row.step], row.epoch)) {
						blocked = true
					}
					continue
				}
				if owner := claims[row.id]; owner != "" && owner != m.ID {
					continue // Another incoming JSONL request proves the identity.
				}
				owner, claimed := claims[row.id]
				switch {
				case (!claimed || owner != "") && row.matches(m.SessionID, proof):
					exact = append(exact, row)
				case row.distinctFrom(m.SessionID, proof, anchors[m.SessionID]):
					// Independent request with the same step index.
				case row.session == m.SessionID:
					uncertain = append(uncertain, row)
				case row.session == proof.PromotedSource:
					// Across sessions only an exact match can be removed.
					blocked = true
				}
			}
		}
		if len(exact) > 1 {
			matchedSession := make(map[string]string, 2)
			for _, row := range exact {
				if prior := matchedSession[row.session]; prior != "" && row.id != prior {
					for _, candidate := range exact {
						if candidate.session == m.SessionID {
							uncertain = append(uncertain, candidate)
						}
					}
					blocked = true
					exact = nil
					break
				}
				matchedSession[row.session] = row.id
			}
		}
		if (native && (blocked || len(uncertain) > 0)) || (blocked && len(exact) == 0) {
			continue
		}
		if len(uncertain) > 0 && (!full || !proof.Stable || proof.OutsideDate) {
			continue
		}
		if proof.OutsideDate && len(exact) == 0 {
			continue
		}
		inRange := true
		for _, row := range exact {
			if row.session != m.SessionID && !full || len(dates) > 0 && !slices.Contains(dates, row.date) {
				inRange = false
				break
			}
		}
		if !inRange {
			continue
		}
		var first antigravityUsageRow
		for _, row := range exact {
			if first.ts == 0 || row.ts < first.ts {
				first = row
			}
		}
		if first.ts > 0 {
			m.TS, m.Date = first.ts, first.date
		}
		for _, row := range exact {
			replacements[row.id] = true
		}
		for _, row := range append(exact, uncertain...) {
			if !removed[row.id] {
				removals = append(removals, AntigravityUsageRemoval{
					ID: row.id, Session: row.session, promotedSource: row.session == proof.PromotedSource,
					meteredCopy: row.nativeTime.IsZero(),
				})
				removed[row.id] = true
			}
		}
		keep = append(keep, m)
	}
	// A metered fork copy and a native-derived original can have different ID
	// shapes and counters. Pair only this verified source and request.
	sourceRows := make(map[string][]antigravityUsageRow)
	for _, m := range keep {
		row := antigravityUsageRow{id: m.ID, session: m.SessionID}
		if parseAntigravityUsageRow(&row) {
			sourceRows[m.SessionID] = append(sourceRows[m.SessionID], row)
		}
	}
	filtered := keep[:0]
	for _, m := range keep {
		proof := evidence[m.ID]
		if proof.InheritedSource != "" {
			matched := ""
			ambiguous := false
			for _, rows := range [][]antigravityUsageRow{bySession[proof.InheritedSource], sourceRows[proof.InheritedSource]} {
				for _, row := range rows {
					if row.step != proof.StepIndex || row.nativeTime.IsZero() || !row.matches(m.SessionID, proof) ||
						(removed[row.id] && !replacements[row.id]) {
						continue
					}
					if matched != "" && matched != row.id {
						ambiguous = true
						break
					}
					matched = row.id
				}
			}
			if matched != "" && !ambiguous {
				removals = append(removals, AntigravityUsageRemoval{ID: m.ID, Session: m.SessionID, meteredCopy: true})
				continue
			}
		}
		filtered = append(filtered, m)
	}
	return filtered, removals, nil
}

func RemoveAntigravityUsageRows(ctx context.Context, q dbtx, rows []AntigravityUsageRemoval) error {
	for _, row := range rows {
		if row.meteredCopy {
			if _, _, ok := antigravityMeteredSlot(row.Session, row.ID); !ok {
				continue
			}
		} else if !strings.HasPrefix(row.ID, row.Session+model.AntigravityNativeUsageMarker) {
			continue
		}
		if _, err := q.ExecContext(ctx, "DELETE FROM messages WHERE session_id = ? AND id = ? AND client IN (?, ?, ?)",
			row.Session, row.ID, antigravityConvergeClients[0], antigravityConvergeClients[1], antigravityConvergeClients[2]); err != nil {
			return err
		}
		if row.promotedSource {
			for _, client := range antigravityConvergeClients {
				if err := deletePromotedSideQuestionIfEmpty(ctx, q, client, row.Session); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
