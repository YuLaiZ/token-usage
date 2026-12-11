package collector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/YuLaiZ/token-usage/internal/model"
)

func agyStepUsageSource(metadata []byte) string {
	fields, complete := agyPBSplitFields(metadata)
	if !complete {
		return ""
	}
	var source string
	for _, ref := range fields {
		if ref.Num != 20 {
			continue
		}
		nested, complete := agyPBSplitFields(ref.Bytes)
		if ref.Wire != 2 || !complete {
			return ""
		}
		for _, field := range nested {
			if field.Num != 4 {
				continue
			}
			next := string(field.Bytes)
			if field.Wire != 2 || !agyUUID.MatchString(next) || (source != "" && source != next) {
				return ""
			}
			source = next
		}
	}
	return source
}

func decodeAgyStepUsage(metadata []byte, step agyStep) (agyStep, bool) {
	fields, complete := agyPBSplitFields(metadata)
	raw, ok := agyPBGet(fields, 9, 2)
	if !complete || !ok {
		return agyStep{}, false
	}
	fields, complete = agyPBSplitFields(raw.Bytes)
	if !complete {
		return agyStep{}, false
	}
	values := map[int]*int64{
		2: &step.InputTokens, 3: &step.OutputTokens, 4: &step.CacheWriteTokens,
		5: &step.CacheReadTokens, 9: &step.ReasoningTokens,
	}
	var response int64
	values[10] = &response
	seen := map[int]bool{}
	for _, field := range fields {
		target, known := values[field.Num]
		if !known {
			continue
		}
		if seen[field.Num] || field.Wire != 0 || field.Varint > math.MaxInt64 {
			return agyStep{}, false
		}
		seen[field.Num] = true
		*target = int64(field.Varint)
	}
	if seen[10] {
		if response > math.MaxInt64-step.ReasoningTokens {
			return agyStep{}, false
		}
		output := response + step.ReasoningTokens
		if seen[3] && step.OutputTokens != output {
			return agyStep{}, false
		}
		step.OutputTokens = output
	}
	if step.ReasoningTokens > step.OutputTokens {
		return agyStep{}, false
	}
	for _, bucket := range []int64{step.InputTokens, step.OutputTokens, step.CacheReadTokens, step.CacheWriteTokens} {
		if bucket > math.MaxInt64-step.TotalTokens {
			return agyStep{}, false
		}
		step.TotalTokens += bucket
	}
	return step, step.TotalTokens > 0
}

func loadAgyMissingUsage(ctx context.Context, db *sql.DB, session string, candidates []agyStep, infos map[int]agyNativeInfo) ([]agyEnhancedStep, error) {
	var steps []agyEnhancedStep
	for _, candidate := range candidates {
		var metadata []byte
		err := db.QueryRowContext(ctx, "SELECT metadata FROM steps WHERE idx = ? AND step_type = 15 AND status = 3", candidate.StepIndex).Scan(&metadata)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		nativeTime := agyNativeStepCreatedAt(metadata)
		source := agyStepUsageSource(metadata)
		if source == "" || !agyUsageTimeMatches(candidate, nativeTime) {
			continue
		}
		step, ok := decodeAgyStepUsage(metadata, candidate)
		if !ok {
			continue
		}
		step.MessageID = agyNativeUsageID(session, step, nativeTime)
		info := infos[step.StepIndex]
		steps = append(steps, agyEnhancedStep{
			agyStep: step, Model: agyResolveModel(agyCollectCandidateModel(step), info.Model),
			DurationMS:      estimateDurationMS(step.OutputTokens, info.LatencyMS),
			NativeCreatedAt: nativeTime, NativeUsageSource: source, IsNativeUsage: true,
		})
	}
	return steps, nil
}

func agyNativeUsageID(session string, step agyStep, nativeTime time.Time) string {
	return fmt.Sprintf("%s%s%d:%d:%s:%x", session, model.AntigravityNativeUsageMarker, step.Epoch, step.StepIndex,
		nativeTime.UTC().Format(model.AntigravityNativeUsageTimeLayout), step.InputDigest)
}

func agyUsageTimeMatches(step agyStep, nativeTime time.Time) bool {
	return !step.FirstCreatedAt.IsZero() && !nativeTime.Before(step.FirstCreatedAt) && nativeTime.Before(step.FirstCreatedBefore)
}

// agyUsageEvidence admits only a proven owner of an original native counter.
func agyUsageEvidence(id string, step agyEnhancedStep, fork agyForkMetadata, promoted, forkVerified, stable, nativeStable bool) (model.AntigravityUsageEvidence, bool) {
	proof := model.AntigravityUsageEvidence{
		StepIndex: step.StepIndex, Epoch: step.Epoch, Stable: stable && nativeStable, FirstLine: step.FirstLine,
	}
	anchor := step.agyStep
	if step.EmptyResponse != nil {
		anchor = *step.EmptyResponse
	}
	if nativeStable && fork.usageOriginKnown && !step.Pruned && agyUsageTimeMatches(anchor, step.NativeCreatedAt) {
		if step.NativeUsageSource == id &&
			(fork.source.sessionID == "" || step.StepIndex > fork.source.cut || !step.NativeCreatedAt.Before(fork.boundary)) {
			proof.NativeID = agyNativeUsageID(id, anchor, step.NativeCreatedAt)
		}
		if forkVerified && step.NativeUsageSource == fork.source.sessionID &&
			step.StepIndex > fork.lowerCut && step.StepIndex <= fork.source.cut &&
			step.NativeCreatedAt.Before(fork.boundary) {
			switch {
			case promoted:
				proof.NativeID = agyNativeUsageID(id, anchor, step.NativeCreatedAt)
				proof.PromotedSource = fork.source.sessionID
			case !step.IsNativeUsage && fork.source.kind == 4:
				proof.InheritedSource = fork.source.sessionID
				proof.NativeID = agyNativeUsageID(id, anchor, step.NativeCreatedAt)
			}
		}
	}
	if step.EmptyResponse != nil && stable {
		proof.AnchorEpoch = anchor.Epoch
		proof.AnchorFirst = anchor.FirstCreatedAt
		proof.AnchorBefore = anchor.FirstCreatedBefore
		proof.InputDigest = fmt.Sprintf("%x", anchor.InputDigest)
	}
	return proof, !step.IsNativeUsage || proof.NativeID != ""
}

func agyUsageAnchors(parsed *agyParsedTranscript) []model.AntigravityUsageAnchor {
	var anchors []model.AntigravityUsageAnchor
	for _, steps := range [][]agyStep{parsed.MissingUsage, parsed.CoveredUsage} {
		for _, step := range steps {
			anchors = append(anchors, model.AntigravityUsageAnchor{
				StepIndex: step.StepIndex, Epoch: step.Epoch, CoveredAtLine: step.CoveredAtLine,
				First: step.FirstCreatedAt, Before: step.FirstCreatedBefore,
				InputDigest: fmt.Sprintf("%x", step.InputDigest),
			})
		}
	}
	return anchors
}
