package engine

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
)

func agyUsageTestNative(t *testing.T, root, id string) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite", filepath.Join(root, "conversations", id+".db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Exec("ALTER TABLE steps ADD COLUMN status INTEGER"); err != nil {
		t.Fatal(err)
	}
	return conn
}

func agyUsageTestCounter(t *testing.T, db *sql.DB, idx int, created, source string) {
	t.Helper()
	stamp, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		t.Fatal(err)
	}
	ts := agyForkTestInt(nil, 1, int(stamp.Unix()))
	ts = agyForkTestInt(ts, 2, stamp.Nanosecond())
	buckets := agyForkTestInt(nil, 2, 60)
	buckets = agyForkTestInt(buckets, 3, 7)
	buckets = agyForkTestInt(buckets, 4, 8)
	buckets = agyForkTestInt(buckets, 5, 20)
	buckets = agyForkTestInt(buckets, 9, 2)
	buckets = agyForkTestInt(buckets, 10, 5)
	ref := agyForkTestInt(nil, 3, 7)
	ref = agyForkTestBytes(ref, 4, []byte(source))
	meta := agyForkTestBytes(nil, 1, ts)
	meta = agyForkTestBytes(meta, 9, buckets)
	meta = agyForkTestBytes(meta, 20, ref)
	if _, err := db.Exec("INSERT OR REPLACE INTO steps (idx,step_type,metadata,status) VALUES (?,15,?,3)", idx, meta); err != nil {
		t.Fatal(err)
	}
}

func agyCheckUsageRow(t *testing.T, usage *db.DB, session string, wantNative bool, wantTS, wantTotal int64) {
	t.Helper()
	var id string
	var ts, total, in, out, read, write, reason int64
	if err := usage.QueryRow("SELECT id,ts,total_tokens,input_tokens,output_tokens,cache_read_tokens,cache_create_tokens,reasoning_tokens FROM messages WHERE session_id = ?", session).
		Scan(&id, &ts, &total, &in, &out, &read, &write, &reason); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(id, ":native-usage:v1:") != wantNative || ts != wantTS || total != wantTotal {
		t.Fatalf("unexpected ledger row %q at %d with %d tokens", id, ts, total)
	}
	if wantNative && (in != 60 || out != 7 || read != 20 || write != 8 || reason != 2) {
		t.Fatalf("wrong native buckets: %d %d %d %d %d", in, out, read, write, reason)
	}
}

func TestAntigravityIntegration_MissingUsage(t *testing.T) {
	for _, variant := range []string{"append", "rewrite", "ambiguous-rewrite"} {
		t.Run(variant, func(t *testing.T) {
			env := agyEINewEnv(t)
			usage := agyEIOpenUsageDB(t)
			first, _ := agyEITs(1, 0)
			response, responseTS := agyEITs(1, 1)
			changed, changedTS := agyEITs(2, 5)
			input := agyEIUserLine(t, 0, first, "first request")
			empty := agyEILine(t, map[string]any{
				"step_index": 1, "created_at": response, "model": "gemini-3-pro",
				"type": "PLANNER_RESPONSE", "status": "DONE",
			})
			agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, []string{input, empty})
			deps := NewDeps(env.Config())
			agyEIRunCollect(t, deps, usage, nil)
			if n := agyEITotalMessages(t, usage); n != 0 {
				t.Fatalf("without native counter got %d messages", n)
			}
			agyForkTestNative(t, env.AppRoot, agyForkOrigin, 4, time.Time{})
			native := agyUsageTestNative(t, env.AppRoot, agyForkOrigin)
			if _, err := native.Exec("PRAGMA journal_mode = WAL; PRAGMA wal_autocheckpoint = 0"); err != nil {
				t.Fatal(err)
			}
			agyUsageTestCounter(t, native, 1, response, agyForkTarget)
			agyEIRunCollect(t, deps, usage, nil)
			if n := agyEITotalMessages(t, usage); n != 0 {
				t.Fatalf("counter with foreign source was imported: %d", n)
			}
			agyUsageTestCounter(t, native, 1, response, agyForkOrigin)
			wal := filepath.Join(env.AppRoot, "conversations", agyForkOrigin+".db-wal")
			if info, err := os.Stat(wal); err != nil || info.Size() == 0 {
				t.Fatalf("fixture needs a live WAL: %v", err)
			}
			agyEIRunCollect(t, deps, usage, nil)
			agyEIRunCollect(t, deps, usage, nil)
			agyCheckUsageRow(t, usage, agyForkOrigin, true, responseTS, 95)

			lines := []string{input}
			lateTime, wantTS := changed, responseTS
			switch variant {
			case "append":
				lines = append(lines, empty)
				// Retained anchor suffices even if the companion is unavailable.
				if err := native.Close(); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(env.AppRoot, "conversations", agyForkOrigin+".db")); err != nil {
					t.Fatal(err)
				}
			case "rewrite":
				lateTime = response
			case "ambiguous-rewrite":
				wantTS = changedTS
			}
			lines = append(lines, agyEIPlanLine(t, 1, lateTime, "gemini-3-flash", 25, 5, 30))
			agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
			if variant == "append" {
				_, err := usage.Exec("CREATE TRIGGER reject_native_removal BEFORE DELETE ON messages " +
					"WHEN old.id LIKE '%:native-usage:v1:%' BEGIN SELECT RAISE(ABORT,'reject removal'); END")
				if err != nil {
					t.Fatal(err)
				}
				res := RunCollect(context.Background(), deps, usage, silentLogger(), io.Discard, "antigravity",
					collector.CollectRequest{Source: collector.CollectSourceClient}, true, false)
				if ValidateResult("antigravity", res) == nil || agyEITotalMessages(t, usage) != 1 {
					t.Fatalf("replacement did not roll back: %+v", res)
				}
				agyCheckUsageRow(t, usage, agyForkOrigin, true, responseTS, 95)
				if _, err := usage.Exec("DROP TRIGGER reject_native_removal"); err != nil {
					t.Fatal(err)
				}
				agyEIRunCollect(t, NewDeps(env.Config()), usage, []string{agyEIDay1})
			} else {
				agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
			}
			agyCheckUsageRow(t, usage, agyForkOrigin, false, wantTS, 30)
			agyEIRunCollect(t, deps, usage, nil)
			if n := agyEITotalMessages(t, usage); n != 1 {
				t.Fatalf("JSONL correction left %d messages", n)
			}
		})
	}
}

func TestAntigravityIntegration_MissingUsagePromotion(t *testing.T) {
	t.Run("uncollected", func(t *testing.T) { testAntigravityMissingUsagePromotion(t, false) })
	t.Run("already supplemented", func(t *testing.T) { testAntigravityMissingUsagePromotion(t, true) })
}

func testAntigravityMissingUsagePromotion(t *testing.T, priorLedger bool) {
	t.Helper()
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	inputTime, _ := agyEITs(1, 0)
	response, responseTS := agyEITs(1, 5)
	boundary := time.UnixMilli(responseTS).Add(3 * time.Second)
	lines := []string{
		agyEIUserLine(t, 4, inputTime, "side question"),
		agyEIPlanLine(t, 5, response, "gemini-3-pro", 0, 0, 0),
	}
	deps := NewDeps(env.Config())
	if priorLedger {
		agyForkTestNative(t, env.AppRoot, agyForkOrigin, 22, time.Time{},
			agyForkTestSource{agyForkParent, 4, 3})
		prior := agyUsageTestNative(t, env.AppRoot, agyForkOrigin)
		agyUsageTestCounter(t, prior, 5, response, agyForkOrigin)
		agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
		agyEIRunCollect(t, deps, usage, nil)
		agyCheckUsageRow(t, usage, agyForkOrigin, true, responseTS, 95)
		if err := prior.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(env.AppRoot, "brain", agyForkOrigin), filepath.Join(env.Tmp, "old-side-question")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(env.AppRoot, "conversations", agyForkOrigin+".db")); err != nil {
			t.Fatal(err)
		}
	}
	agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, boundary,
		agyForkTestSource{agyForkParent, 4, 3}, agyForkTestSource{agyForkOrigin, 22, 5})
	native := agyUsageTestNative(t, env.AppRoot, agyForkTarget)
	agyUsageTestCounter(t, native, 5, response, agyForkOrigin)
	agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, lines)
	agyEIRunCollect(t, deps, usage, nil)
	agyCheckUsageRow(t, usage, agyForkTarget, true, responseTS, 95)
	var oldSessions int
	if err := usage.QueryRow("SELECT count(*) FROM sessions WHERE id = ?", agyForkOrigin).Scan(&oldSessions); err != nil || oldSessions != 0 {
		t.Fatalf("obsolete side-question session count: %d (%v)", oldSessions, err)
	}
	if n := agyEITotalMessages(t, usage); n != 1 {
		t.Fatalf("promotion made %d messages", n)
	}
}

func TestAntigravityIntegration_MissingUsageDoesNotChangeWinner(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	snapshot := fsident.SnapshotOfFile
	fsident.SnapshotOfFile = func(path string) model.FileSnapshot {
		snap := snapshot(path)
		snap.Identity = path
		return snap
	}
	t.Cleanup(func() { fsident.SnapshotOfFile = snapshot })
	first, _ := agyEITs(1, 0)
	second, _ := agyEITs(1, 1)
	third, _ := agyEITs(1, 2)
	common := agyEIPlanLine(t, 1, first, "gemini-3-pro", 10, 1, 11)
	empty := agyEIPlanLine(t, 2, second, "gemini-3-pro", 0, 0, 0)
	appOnly := agyEIPlanLine(t, 3, third, "gemini-3-pro", 0, 0, 0)
	ideOnly := agyEIPlanLine(t, 3, third, "gemini-3-pro", 20, 2, 22)
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, []string{common, empty, appOnly})
	agyForkTestNative(t, env.AppRoot, agyForkOrigin, 4, time.Time{})
	native := agyUsageTestNative(t, env.AppRoot, agyForkOrigin)
	agyUsageTestCounter(t, native, 2, second, agyForkOrigin)
	agyUsageTestCounter(t, native, 3, third, agyForkOrigin)
	cfg := env.Config()
	agy := collector.NewAntigravityCollector(cfg)
	deps := NewDepsWithCollectors(cfg, []collector.Collector{agy}, nil)
	agyEIRunCollect(t, deps, usage, nil)
	if n := agyEIMsgCount(t, usage, model.ClientAntigravityApp); n != 3 {
		t.Fatalf("expected App 1 JSONL + 2 native, got %d", n)
	}
	res, err := agy.Collect(context.Background(), collector.CollectRequest{}, silentLogger())
	if err != nil || len(res.Messages) != 3 || len(res.FileStatuses) != 0 {
		t.Fatalf("expected hot cache, got %d messages, %d files, %v", len(res.Messages), len(res.FileStatuses), err)
	}
	agyEIWriteTranscript(t, env.IDERoot, agyForkOrigin, []string{common, ideOnly, empty})
	agyForkTestNative(t, env.IDERoot, agyForkOrigin, 4, time.Time{})
	native = agyUsageTestNative(t, env.IDERoot, agyForkOrigin)
	agyUsageTestCounter(t, native, 2, second, agyForkOrigin)
	for range 2 {
		res, err := agy.Collect(context.Background(), collector.CollectRequest{}, silentLogger())
		if err != nil || len(res.Messages) != 3 {
			t.Fatalf("expected IDE winner with 3 messages, got %+v: %v", res.Messages, err)
		}
		for _, m := range res.Messages {
			if m.Client != model.ClientAntigravityIDE {
				t.Fatalf("hot App won by counting supplemental rows: %+v", m)
			}
		}
	}
}

func TestAntigravityIntegration_MissingUsageRewind(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 0)
	older, olderTS := agyEITs(1, 1)
	newer, _ := agyEITs(1, 3)
	lines := []string{
		agyEIUserLine(t, 0, first, "first request"),
		agyEIPlanLine(t, 1, older, "gemini-3-pro", 0, 0, 0),
	}
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyForkTestNative(t, env.AppRoot, agyForkOrigin, 4, time.Time{})
	native := agyUsageTestNative(t, env.AppRoot, agyForkOrigin)
	agyUsageTestCounter(t, native, 1, older, agyForkOrigin)
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, true, olderTS, 95)
	lines = append(lines, agyEIUserLine(t, 0, newer, "second request"),
		agyEIPlanLine(t, 1, newer, "gemini-3-flash", 18, 2, 20))
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyUsageTestCounter(t, native, 1, newer, agyForkOrigin)
	agyEIRunCollect(t, deps, usage, nil)
	var total int
	if err := usage.QueryRow("SELECT sum(total_tokens) FROM messages").Scan(&total); err != nil {
		t.Fatal(err)
	}
	if n := agyEITotalMessages(t, usage); n != 2 || total != 115 {
		t.Fatalf("rewind lost a verified request: count %d, total %d", n, total)
	}
	freshLedger := agyEIOpenUsageDB(t)
	agyEIRunCollect(t, NewDeps(env.Config()), freshLedger, nil)
	if n := agyEITotalMessages(t, freshLedger); n != 1 {
		t.Fatalf("fresh scan borrowed the reused slot: %d messages", n)
	}
}

func TestAntigravityIntegration_MissingUsageOrdinaryFork(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 0)
	response, responseTS := agyEITs(1, 1)
	boundary := time.UnixMilli(responseTS).Add(3 * time.Second)
	input := agyEIUserLine(t, 0, first, "shared request")
	empty := agyEIPlanLine(t, 1, response, "gemini-3-pro", 0, 0, 0)
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, []string{input, empty})
	agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{input, empty})
	agyForkTestNative(t, env.AppRoot, agyForkOrigin, 4, time.Time{})
	agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, boundary, agyForkTestSource{agyForkOrigin, 4, 1})
	for _, id := range []string{agyForkOrigin, agyForkTarget} {
		native := agyUsageTestNative(t, env.AppRoot, id)
		agyUsageTestCounter(t, native, 1, response, agyForkOrigin)
	}
	deps := NewDeps(env.Config())
	agyEIRunCollect(t, deps, usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, true, responseTS, 95)
	agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{
		input, empty, agyEIPlanLine(t, 1, response, "gemini-3-pro", 40, 4, 44),
	})
	agyEIRunCollect(t, deps, usage, nil)
	if n := agyEITotalMessages(t, usage); n != 1 {
		t.Fatalf("inherited late JSONL duplicated the source request: %d", n)
	}
}
