package collector

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/YuLaiZ/token-usage/internal/model"
)

var agyUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

type agyForkSource struct {
	sessionID    string
	trajectoryID string
	kind         int
	cut          int
}

type agyForkMetadata struct {
	trajectoryID     string
	kind             int
	source           agyForkSource
	lowerCut         int
	boundary         time.Time
	usageOriginKnown bool
}

func decodeAgyForkSource(data []byte) (agyForkSource, bool) {
	f, complete := agyPBSplitFields(data)
	if !complete {
		return agyForkSource{}, false
	}
	trajectory, _ := agyPBGet(f, 1, 2)
	cut, haveCut := agyPBGet(f, 2, 0)
	kind, _ := agyPBGet(f, 3, 0)
	session, _ := agyPBGet(f, 6, 2)
	source := agyForkSource{string(session.Bytes), string(trajectory.Bytes), int(kind.Varint), int(cut.Varint)}
	return source, haveCut && cut.Varint < math.MaxInt32 && (kind.Varint == 4 || kind.Varint == 22) &&
		agyUUID.MatchString(source.sessionID) && agyUUID.MatchString(source.trajectoryID)
}

func loadAgyForkMetadata(ctx context.Context, db *sql.DB, id string) (agyForkMetadata, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return agyForkMetadata{}, err
	}
	defer tx.Rollback()
	var supported bool
	err = tx.QueryRowContext(ctx, `SELECT count(*) = 2 FROM sqlite_schema
		WHERE type = 'table' AND name IN ('trajectory_meta', 'parent_references')`).Scan(&supported)
	if err != nil || !supported {
		return agyForkMetadata{}, err
	}
	meta := agyForkMetadata{lowerCut: -1}
	var trajectories int
	err = tx.QueryRowContext(ctx, `SELECT trajectory_id, trajectory_type, (SELECT count(*) FROM trajectory_meta)
		FROM trajectory_meta WHERE cascade_id = ?`, id).Scan(&meta.trajectoryID, &meta.kind, &trajectories)
	if errors.Is(err, sql.ErrNoRows) {
		return agyForkMetadata{}, nil
	}
	if err != nil {
		return agyForkMetadata{}, err
	}
	if trajectories != 1 || !agyUUID.MatchString(meta.trajectoryID) {
		return agyForkMetadata{}, nil
	}
	if meta.kind != 4 {
		meta.usageOriginKnown = meta.kind == 22
		return meta, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT idx, data FROM parent_references ORDER BY idx DESC LIMIT 3")
	if err != nil {
		return meta, err
	}
	var sources []agyForkSource
	previousIdx := -1
	for rows.Next() {
		var idx int
		var blob []byte
		if err := rows.Scan(&idx, &blob); err != nil {
			_ = rows.Close()
			return meta, err
		}
		source, ok := decodeAgyForkSource(blob)
		if !ok || idx < 0 || (previousIdx >= 0 && idx != previousIdx-1) ||
			source.sessionID == id || source.trajectoryID == meta.trajectoryID {
			_ = rows.Close()
			return meta, nil
		}
		sources = append(sources, source)
		previousIdx = idx
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return meta, err
	}
	if len(sources) == 0 {
		meta.usageOriginKnown = true
		return meta, nil
	}
	if previousIdx != 0 {
		return meta, nil
	}
	switch len(sources) {
	case 1:
		if sources[0].kind != 4 {
			return meta, nil
		}
	case 2:
		if sources[1].kind != 4 || sources[1].cut >= sources[0].cut ||
			sources[1].sessionID == sources[0].sessionID || sources[1].trajectoryID == sources[0].trajectoryID {
			return meta, nil
		}
		meta.lowerCut = sources[1].cut
	default:
		return meta, nil
	}
	direct := sources[0]
	var payload []byte
	err = tx.QueryRowContext(ctx, "SELECT metadata FROM steps WHERE idx = ? AND step_type = 101", direct.cut+1).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return meta, nil
	}
	if err != nil {
		return meta, err
	}
	boundary := agyNativeStepCreatedAt(payload)
	if boundary.IsZero() {
		return meta, nil
	}
	meta.source = direct
	meta.usageOriginKnown = true
	meta.boundary = boundary
	return meta, nil
}

func agyForkSourceAbsent(states []agyCollectRootState, id string) bool {
	for _, state := range states {
		if _, ok := state.summaries[id]; ok {
			return false
		}
		if _, ok := state.subagents[id]; ok {
			return false
		}
		for _, relative := range []string{filepath.Join("brain", id), filepath.Join("conversations", id+".db")} {
			if !agyPathAbsent(filepath.Join(state.root.Path, relative)) {
				return false
			}
		}
	}
	return true
}

type agyForkOrigin struct {
	client         string
	promoted       bool
	transcriptOnly bool
	steps          map[string]*agyEnhancedStep
}

func (meta agyForkMetadata) copyForStep(step agyEnhancedStep, client, session string, origin agyForkOrigin) (model.AntigravityForkCopy, bool) {
	if meta.source.sessionID == "" || step.StepIndex <= meta.lowerCut || step.StepIndex > meta.source.cut ||
		step.FirstCreatedAt.IsZero() || !step.FirstCreatedAt.Before(meta.boundary) {
		return model.AntigravityForkCopy{}, false
	}
	suffix, ok := strings.CutPrefix(step.MessageID, session+":")
	if !ok {
		return model.AntigravityForkCopy{}, false
	}
	sourceMessage := meta.source.sessionID + ":" + suffix
	overlapsBoundary := step.FirstCreatedBefore.After(meta.boundary)
	if origin.transcriptOnly || overlapsBoundary {
		source := origin.steps[sourceMessage]
		if source == nil || source.FirstLineDigest != step.FirstLineDigest {
			return model.AntigravityForkCopy{}, false
		}
		if overlapsBoundary && !step.sameNativeRequestBefore(*source, meta.boundary) {
			return model.AntigravityForkCopy{}, false
		}
	}
	return model.AntigravityForkCopy{
		Client: client, SessionID: session, MessageID: step.MessageID,
		SourceClient: origin.client, SourceSession: meta.source.sessionID,
		SourceMessage: sourceMessage, Promoted: origin.promoted,
	}, true
}

func (step agyEnhancedStep) sameNativeRequestBefore(source agyEnhancedStep, boundary time.Time) bool {
	// A native row is keyed only by step index. Use it only while both requests
	// still own the slot, and check that its timestamp agrees with the JSONL row.
	t := step.NativeCreatedAt
	return !step.Pruned && !source.Pruned && !t.IsZero() && t.Equal(source.NativeCreatedAt) &&
		!t.Before(step.FirstCreatedAt) && t.Before(step.FirstCreatedBefore) && t.Before(boundary)
}

// The timestamp can be truncated in JSONL. Use the exclusive end of its precision
// interval so a same-second request after the boundary cannot look inherited.
func agyCreatedBefore(raw string, created time.Time) time.Time {
	unit := time.Second
	if pos := strings.IndexAny(raw, ".,"); pos >= 0 {
		fraction := raw[pos+1:]
		for i := 0; i < len(fraction) && i < 9 && fraction[i] >= '0' && fraction[i] <= '9'; i++ {
			unit /= 10
		}
	}
	return created.Add(unit)
}
