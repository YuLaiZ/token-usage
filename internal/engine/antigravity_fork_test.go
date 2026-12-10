package engine

import (
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
)

const (
	agyForkParent = "00000000-0000-4000-8000-000000000001"
	agyForkOrigin = "00000000-0000-4000-8000-000000000002"
	agyForkTarget = "00000000-0000-4000-8000-000000000003"
	agyForkOther  = "00000000-0000-4000-8000-000000000004"
)

type agyForkTestSource struct {
	id        string
	kind, cut int
}

func agyForkTestTrajectory(id string) string {
	return "1" + id[1:]
}

func agyForkTestInt(buf []byte, field, value int) []byte {
	buf = binary.AppendUvarint(buf, uint64(field<<3))
	return binary.AppendUvarint(buf, uint64(value))
}

func agyForkTestBytes(buf []byte, field int, value []byte) []byte {
	buf = binary.AppendUvarint(buf, uint64(field<<3|2))
	buf = binary.AppendUvarint(buf, uint64(len(value)))
	return append(buf, value...)
}

func agyForkTestNative(t *testing.T, root, id string, kind int, boundary time.Time, sources ...agyForkTestSource) {
	t.Helper()
	dir := filepath.Join(root, "conversations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, id+".db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE trajectory_meta (trajectory_id TEXT, cascade_id TEXT, trajectory_type INTEGER);
		CREATE TABLE parent_references (idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);
		CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB);`)
	exec("INSERT INTO trajectory_meta VALUES (?, ?, ?)", agyForkTestTrajectory(id), id, kind)
	for idx, source := range sources {
		blob := agyForkTestBytes(nil, 1, []byte(agyForkTestTrajectory(source.id)))
		blob = agyForkTestInt(blob, 2, source.cut)
		blob = agyForkTestInt(blob, 3, source.kind)
		blob = agyForkTestBytes(blob, 6, []byte(source.id))
		exec("INSERT INTO parent_references VALUES (?, ?)", idx, blob)
	}
	if len(sources) > 0 && !boundary.IsZero() {
		stamp := agyForkTestInt(nil, 1, int(boundary.Unix()))
		stamp = agyForkTestInt(stamp, 2, boundary.Nanosecond())
		exec("INSERT INTO steps VALUES (?, 101, ?)", sources[len(sources)-1].cut+1, agyForkTestBytes(nil, 1, stamp))
	}
}

func TestAntigravityIntegration_ForkLedger(t *testing.T) {
	for _, tc := range []struct {
		name        string
		offset      time.Duration
		late        bool
		noSourceDB  bool
		changedLine bool
		wantChild   int
	}{
		{name: "source_late", offset: 5 * time.Second, late: true, wantChild: 2},
		{name: "source_transcript_only_late", offset: 5 * time.Second, late: true, noSourceDB: true, wantChild: 2},
		{name: "source_transcript_only_different_line", offset: 5 * time.Second, late: true, noSourceDB: true, changedLine: true, wantChild: 3},
		{name: "boundary_same_second", offset: 500 * time.Millisecond, wantChild: 3},
		{name: "no_boundary_marker", wantChild: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agyEINewEnv(t)
			t0, _ := agyEITs(1, 0)
			t1, ms := agyEITs(1, 1)
			t2, _ := agyEITs(1, 8)
			t3, _ := agyEITs(1, 9)
			input := agyEIUserLine(t, 0, t0, "fork")
			response := agyEIPlanLine(t, 1, t1, "gemini-3-pro", 100, 7, 107)
			childLines := []string{input, response,
				agyEIPlanLine(t, 4, t2, "gemini-3-pro", 30, 2, 32),
				agyEIUserLine(t, 0, t3, "rewind"),
				agyEIPlanLine(t, 1, t3, "gemini-3-pro", 90, 5, 95)}
			agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, childLines)
			// An unrelated transcript with the same requests must never participate.
			agyEIWriteTranscript(t, env.AppRoot, agyForkOther, []string{input, response})
			var boundary time.Time
			if tc.offset > 0 {
				boundary = time.UnixMilli(ms).Add(tc.offset)
			}
			agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, boundary, agyForkTestSource{agyForkOrigin, 4, 1})
			addOrigin := func() {
				sourceResponse := response
				if tc.changedLine {
					sourceResponse = strings.Replace(response, `"source":"planner"`, `"source":"different"`, 1)
				}
				agyEIWriteTranscript(t, env.IDERoot, agyForkOrigin, []string{input, sourceResponse})
				if !tc.noSourceDB {
					agyForkTestNative(t, env.IDERoot, agyForkOrigin, 4, time.Time{})
				}
			}
			if !tc.late {
				addOrigin()
			}

			usageDB := agyEIOpenUsageDB(t)
			deps := NewDeps(env.Config())
			agyEIRunCollect(t, deps, usageDB, nil)
			if tc.late {
				if got := agyEISessionMsgCount(t, usageDB, agyForkTarget); got != 3 {
					t.Fatalf("before source arrives: fork messages = %d, want 3", got)
				}
				addOrigin()
			}
			for range 2 {
				agyEIRunCollect(t, deps, usageDB, nil)
				for id, want := range map[string]int{agyForkOrigin: 1, agyForkOther: 1, agyForkTarget: tc.wantChild} {
					if got := agyEISessionMsgCount(t, usageDB, id); got != want {
						t.Fatalf("%s: messages = %d, want %d", id, got, want)
					}
				}
			}
		})
	}
}

func TestAntigravityIntegration_PromotedSideQuestionLedger(t *testing.T) {
	for _, before := range []string{"already_duplicated", "only_source_collected", "neither_collected", "rollback_on_delete"} {
		t.Run(before, func(t *testing.T) {
			env := agyEINewEnv(t)
			usageDB := agyEIOpenUsageDB(t)
			deps := NewDeps(env.Config())
			t1, _ := agyEITs(1, 1)
			t2, _ := agyEITs(1, 2)
			t3, _ := agyEITs(1, 3)
			_, ms4 := agyEITs(1, 4)
			t5, _ := agyEITs(1, 5)

			ancestor := agyEIPlanLine(t, 1, t1, "gemini-3-pro", 100, 7, 107)
			input := agyEIUserLine(t, 3, t2, "side question")
			own := agyEIPlanLine(t, 4, t3, "gemini-3-pro", 30, 2, 32)
			newRequest := agyEIPlanLine(t, 6, t5, "gemini-3-pro", 20, 4, 24)
			agyEIWriteTranscript(t, env.AppRoot, agyForkParent, []string{ancestor})
			if before != "neither_collected" {
				agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, []string{input, own})
				agyEIRunCollect(t, deps, usageDB, nil)
				if err := os.RemoveAll(filepath.Join(env.AppRoot, "brain", agyForkOrigin)); err != nil {
					t.Fatal(err)
				}
			}
			if before == "already_duplicated" {
				agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{input, own, newRequest})
				agyEIRunCollect(t, deps, usageDB, nil)
				if got := agyEISessionMsgCount(t, usageDB, agyForkTarget); got != 2 {
					t.Fatalf("legacy target messages = %d, want 2", got)
				}
			}
			agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{input, own, newRequest})
			agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, time.UnixMilli(ms4),
				agyForkTestSource{agyForkParent, 4, 1}, agyForkTestSource{agyForkOrigin, 22, 4})

			if before == "rollback_on_delete" {
				if _, err := usageDB.Exec(`CREATE TRIGGER fail_promoted_source_delete
					BEFORE DELETE ON messages WHEN OLD.session_id = '` + agyForkOrigin + `'
					BEGIN SELECT RAISE(ABORT, 'injected fork delete failure'); END`); err != nil {
					t.Fatal(err)
				}
				res := RunCollect(context.Background(), deps, usageDB, silentLogger(), nil, "antigravity",
					collector.CollectRequest{}, false, false)
				if res.Err == nil || !strings.Contains(res.Err.Error(), "injected fork delete failure") {
					t.Fatalf("expected fork deletion failure, got %+v", res)
				}
				if source, target := agyEISessionMsgCount(t, usageDB, agyForkOrigin),
					agyEISessionMsgCount(t, usageDB, agyForkTarget); source != 1 || target != 0 {
					t.Fatalf("rollback left source=%d target=%d, want 1 and 0", source, target)
				}
				if _, err := usageDB.Exec("DROP TRIGGER fail_promoted_source_delete"); err != nil {
					t.Fatal(err)
				}
			}
			if before == "only_source_collected" {
				agyEIRunCollect(t, deps, usageDB, []string{agyEIDay1})
				if got := agyEISessionMsgCount(t, usageDB, agyForkOrigin); got != 1 {
					t.Fatalf("dated collect moved source: %d", got)
				}
				if got := agyEISessionMsgCount(t, usageDB, agyForkTarget); got != 1 {
					t.Fatalf("dated collect double counted: %d", got)
				}
			}
			for range 2 {
				agyEIRunCollect(t, deps, usageDB, nil)
				for id, want := range map[string]int{agyForkParent: 1, agyForkOrigin: 0, agyForkTarget: 2} {
					if got := agyEISessionMsgCount(t, usageDB, id); got != want {
						t.Fatalf("%s: messages = %d, want %d", id, got, want)
					}
				}
				var sum int
				if err := usageDB.QueryRow("SELECT sum(total_tokens) FROM messages WHERE session_id = ?", agyForkTarget).Scan(&sum); err != nil || sum != 56 {
					t.Fatalf("target usage = %d, err %v", sum, err)
				}
			}
		})
	}
}

func TestAntigravityIntegration_SameSecondForkProof(t *testing.T) {
	for _, tc := range []struct {
		name          string
		targetOffset  time.Duration
		errorResponse bool
		wantTotal     int
	}{
		{name: "same_native_step_before_boundary", targetOffset: 100 * time.Millisecond, wantTotal: 139},
		{name: "metered_error_before_boundary", targetOffset: 100 * time.Millisecond, errorResponse: true, wantTotal: 139},
		{name: "native_step_after_boundary", targetOffset: 700 * time.Millisecond, wantTotal: 246},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := agyEINewEnv(t)
			usageDB := agyEIOpenUsageDB(t)
			t0, _ := agyEITs(1, 0)
			t1, ms := agyEITs(1, 1)
			t2, _ := agyEITs(1, 8)
			input := agyEIUserLine(t, 0, t0, "before fork")
			copied := agyEIPlanLine(t, 1, t1, "gemini-3-pro", 100, 7, 107)
			if tc.errorResponse {
				copied = strings.Replace(copied, `"DONE"`, `"ERROR"`, 1)
			}
			own := agyEIPlanLine(t, 3, t2, "gemini-3-pro", 30, 2, 32)
			agyEIWriteTranscript(t, env.IDERoot, agyForkOrigin, []string{input, copied})
			agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{input, copied, own})
			start := time.UnixMilli(ms)
			agyForkTestNative(t, env.IDERoot, agyForkOrigin, 4, time.Time{})
			agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, start.Add(500*time.Millisecond), agyForkTestSource{agyForkOrigin, 4, 1})
			writeNativeTime := func(root, id string, created time.Time) {
				t.Helper()
				native, err := sql.Open("sqlite", filepath.Join(root, "conversations", id+".db"))
				if err != nil {
					t.Fatal(err)
				}
				defer native.Close()
				stamp := agyForkTestInt(nil, 1, int(created.Unix()))
				stamp = agyForkTestInt(stamp, 2, created.Nanosecond())
				if _, err := native.Exec("INSERT INTO steps VALUES (1, 15, ?)", agyForkTestBytes(nil, 1, stamp)); err != nil {
					t.Fatal(err)
				}
			}
			writeNativeTime(env.IDERoot, agyForkOrigin, start.Add(100*time.Millisecond))
			writeNativeTime(env.AppRoot, agyForkTarget, start.Add(tc.targetOffset))
			warm := NewDeps(env.Config())
			for _, deps := range []*Deps{warm, warm, NewDeps(env.Config())} {
				agyEIRunCollect(t, deps, usageDB, nil)
				var total int
				if err := usageDB.QueryRow("SELECT sum(total_tokens) FROM messages").Scan(&total); err != nil || total != tc.wantTotal {
					t.Fatalf("ledger total = %d, want %d, error: %v", total, tc.wantTotal, err)
				}
				if got := agyEISessionMsgCount(t, usageDB, agyForkOrigin); got != 1 {
					t.Fatalf("source messages = %d, want 1", got)
				}
			}
		})
	}
}

func TestAntigravityIntegration_PromotionWaitsForReadableRelationships(t *testing.T) {
	for _, broken := range []string{"summary_parents", "annotations_directory"} {
		t.Run(broken, func(t *testing.T) {
			env := agyEINewEnv(t)
			usageDB := agyEIOpenUsageDB(t)
			deps := NewDeps(env.Config())
			t1, _ := agyEITs(1, 1)
			_, ms := agyEITs(1, 4)
			own := agyEIPlanLine(t, 4, t1, "gemini-3-pro", 30, 2, 32)
			agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, []string{own})
			agyEIRunCollect(t, deps, usageDB, nil)
			if err := os.RemoveAll(filepath.Join(env.AppRoot, "brain", agyForkOrigin)); err != nil {
				t.Fatal(err)
			}
			agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{own})
			agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, time.UnixMilli(ms),
				agyForkTestSource{agyForkParent, 4, 1}, agyForkTestSource{agyForkOrigin, 22, 4})

			annotations := filepath.Join(env.AppRoot, "annotations")
			if broken == "summary_parents" {
				agyEISeedSummaries(t, env.AppRoot, nil)
				summary := agyEIOpenSummaryDB(t, env.AppRoot)
				if _, err := summary.Exec(`CREATE TABLE conversation_parents (child_id TEXT, parent_id TEXT);
					INSERT INTO conversation_parents VALUES ('` + agyForkOrigin + `','` + agyForkParent + `')`); err != nil {
					t.Fatal(err)
				}
				if err := summary.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(annotations, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, current := range []*Deps{deps, deps, NewDeps(env.Config())} {
				agyEIRunCollect(t, current, usageDB, nil)
				if got := agyEISessionMsgCount(t, usageDB, agyForkOrigin); got != 1 {
					t.Fatalf("incomplete relationship discovery moved the source: %d messages remain", got)
				}
			}
			if broken == "summary_parents" {
				summary := agyEIOpenSummaryDB(t, env.AppRoot)
				if _, err := summary.Exec(`ALTER TABLE conversation_parents RENAME COLUMN child_id TO conversation_id;
					DELETE FROM conversation_parents`); err != nil {
					t.Fatal(err)
				}
				if err := summary.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(annotations); err != nil {
				t.Fatal(err)
			}
			agyEIRunCollect(t, deps, usageDB, nil)
			if source, target := agyEISessionMsgCount(t, usageDB, agyForkOrigin), agyEISessionMsgCount(t, usageDB, agyForkTarget); source != 0 || target != 1 {
				t.Fatalf("after the relationship view recovered: source=%d target=%d, want 0 and 1", source, target)
			}
		})
	}
}

func TestAntigravityIntegration_ForkWithTemporarilyUnavailableSourceDB(t *testing.T) {
	env := agyEINewEnv(t)
	ledger := agyEIOpenUsageDB(t)
	deps := NewDeps(env.Config())
	ts, _ := agyEITs(1, 1)
	_, boundary := agyEITs(1, 4)
	request := agyEIPlanLine(t, 4, ts, "gemini-3-pro", 30, 2, 32)
	agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{request})
	agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, time.UnixMilli(boundary), agyForkTestSource{agyForkOrigin, 4, 4})
	agyEIWriteTranscript(t, env.IDERoot, agyForkOrigin, []string{request})
	agyForkTestNative(t, env.IDERoot, agyForkOrigin, 22, time.Time{}) // Contradicts the declared source type.

	link := filepath.Join(env.IDERoot, "conversations")
	backing := link + ".backing"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Rename(link, backing))
	if err := os.Symlink(backing, link); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	check := func(stage string, want int) {
		t.Helper()
		agyEIRunCollect(t, deps, ledger, nil)
		if got := agyEISessionMsgCount(t, ledger, agyForkTarget); got != want {
			t.Fatalf("%s: target messages=%d, want %d", stage, got, want)
		}
		if got := agyEISessionMsgCount(t, ledger, agyForkOrigin); got != 1 {
			t.Fatalf("%s: source messages=%d, want 1", stage, got)
		}
	}
	check("conflicting source DB", 1)
	must(os.Rename(backing, backing+".offline"))
	check("source directory unavailable", 1)
	must(os.Rename(backing+".offline", backing))
	check("conflicting source DB recovered", 1)
	must(os.Remove(filepath.Join(backing, agyForkOrigin+".db")))
	check("source DB genuinely absent", 0)
}
