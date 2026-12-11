package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAntigravityReviewLateTerminalAfterNextPrompt(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 57598)
	old, oldMS := agyEITs(1, 57599)
	late, lateMS := agyEITs(1, 57601)
	next, _ := agyEITs(1, 57600)
	lines := []string{
		agyEIUserLine(t, 0, first, "first"),
		agyEIPlanLine(t, 1, old, "gemini-3-pro", 0, 0, 0),
	}
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyForkTestNative(t, env.AppRoot, agyForkOrigin, 4, time.Time{})
	agyUsageTestCounter(t, agyUsageTestNative(t, env.AppRoot, agyForkOrigin), 1, old, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, true, oldMS, 95)
	lines = append(lines, agyEIUserLine(t, 2, next, "next"), agyEIPlanLine(t, 1, late, "gemini-3-flash", 25, 5, 30))
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, []string{agyEIDay1})
	var ts, total int64
	var date string
	if err := usage.QueryRow("SELECT ts, date, total_tokens FROM messages").Scan(&ts, &date, &total); err != nil {
		t.Fatal(err)
	}
	t.Logf("day scan: total=%d date=%s ts=%d", total, date, ts)
	if ts != oldMS || total != 30 {
		t.Errorf("day scan did not finalize original request")
	}
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	if err := usage.QueryRow("SELECT ts, date, total_tokens FROM messages").Scan(&ts, &date, &total); err != nil {
		t.Fatal(err)
	}
	t.Logf("full scan: total=%d date=%s ts=%d (display ts=%d)", total, date, ts, lateMS)
	if ts != oldMS || total != 30 {
		t.Errorf("full scan moved billing time")
	}
}

func TestAntigravityReviewCoveredSlotWithoutMeteredEpoch(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 0)
	old, oldMS := agyEITs(1, 1)
	next, _ := agyEITs(1, 2)
	late, _ := agyEITs(1, 3)
	lines := []string{agyEIUserLine(t, 0, first, "first"), agyEIPlanLine(t, 3, old, "gemini-3-pro", 0, 0, 0)}
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyForkTestNative(t, env.AppRoot, agyForkOrigin, 4, time.Time{})
	native := agyUsageTestNative(t, env.AppRoot, agyForkOrigin)
	agyUsageTestCounter(t, native, 3, old, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, true, oldMS, 95)
	lines = append(lines, agyEIUserLine(t, 2, next, "first"), agyEIPlanLine(t, 3, late, "gemini-3-flash", 18, 2, 20))
	agyUsageTestCounter(t, native, 3, late, agyForkOrigin)
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	var count, total int
	if err := usage.QueryRow("SELECT count(*),sum(total_tokens) FROM messages").Scan(&count, &total); err != nil {
		t.Fatal(err)
	}
	t.Logf("covered slot: count=%d tokens=%d", count, total)
	if count != 2 || total != 115 {
		t.Errorf("covered old request was mistaken for overlap")
	}
}

func TestAntigravityReviewExistingOrdinaryAcrossRoots(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 0)
	original, originalMS := agyEITs(1, 1)
	second, _ := agyEITs(1, 2)
	third, _ := agyEITs(1, 3)
	input := agyEIUserLine(t, 0, first, "shared")
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, []string{input, agyEIPlanLine(t, 1, original, "gemini-3-pro", 25, 5, 30)})
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, false, originalMS, 30)
	agyEIWriteTranscript(t, env.IDERoot, agyForkOrigin, []string{input, agyEIPlanLine(t, 1, original, "gemini-3-pro", 0, 0, 0), agyEIPlanLine(t, 2, second, "gemini-3-pro", 3, 2, 5), agyEIPlanLine(t, 3, third, "gemini-3-pro", 3, 2, 5)})
	agyForkTestNative(t, env.IDERoot, agyForkOrigin, 4, time.Time{})
	agyUsageTestCounter(t, agyUsageTestNative(t, env.IDERoot, agyForkOrigin), 1, original, agyForkOrigin)
	for i := 1; i <= 2; i++ {
		agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
		var count, total, native, ide int
		if err := usage.QueryRow("SELECT count(*), sum(total_tokens), sum(id LIKE '%:native-usage:v1:%'), sum(client LIKE '%IDE') FROM messages").Scan(&count, &total, &native, &ide); err != nil {
			t.Fatal(err)
		}
		t.Logf("round %d: count=%d tokens=%d native=%d IDE=%d", i, count, total, native, ide)
		if count != 3 || total != 40 || native != 0 || ide != 3 {
			t.Errorf("existing ordinary ledger did not converge")
		}
	}
}

func TestAntigravityReviewPreviouslyStoredForkCopy(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 0)
	response, responseMS := agyEITs(1, 1)
	input := agyEIUserLine(t, 0, first, "shared")
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, []string{input, agyEIPlanLine(t, 1, response, "gemini-3-pro", 0, 0, 0)})
	agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{input, agyEIPlanLine(t, 1, response, "gemini-3-pro", 25, 5, 30)})
	agyForkTestNative(t, env.AppRoot, agyForkOrigin, 4, time.Time{})
	agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, time.UnixMilli(responseMS).Add(3*time.Second), agyForkTestSource{agyForkOrigin, 4, 1})
	source := agyUsageTestNative(t, env.AppRoot, agyForkOrigin)
	agyUsageTestCounter(t, agyUsageTestNative(t, env.AppRoot, agyForkTarget), 1, response, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	agyCheckUsageRow(t, usage, agyForkTarget, false, responseMS, 30)
	agyUsageTestCounter(t, source, 1, response, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, true, responseMS, 95)
	var count, total int
	if err := usage.QueryRow("SELECT count(*),sum(total_tokens) FROM messages").Scan(&count, &total); err != nil {
		t.Fatal(err)
	}
	t.Logf("count=%d tokens=%d", count, total)
	if count != 1 || total != 95 {
		t.Errorf("verified fork copy stayed in ledger")
	}
}

func TestAntigravityReviewPromotedWithExistingOrdinary(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 0)
	response, responseMS := agyEITs(1, 5)
	input := agyEIUserLine(t, 4, first, "side question")
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, []string{input, agyEIPlanLine(t, 5, response, "gemini-3-pro", 25, 5, 30)})
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, false, responseMS, 30)
	if err := os.Rename(filepath.Join(env.AppRoot, "brain", agyForkOrigin), filepath.Join(env.Tmp, "original-side-question")); err != nil {
		t.Fatal(err)
	}
	agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{input, agyEIPlanLine(t, 5, response, "gemini-3-pro", 0, 0, 0)})
	agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, time.UnixMilli(responseMS).Add(3*time.Second),
		agyForkTestSource{agyForkParent, 4, 3}, agyForkTestSource{agyForkOrigin, 22, 5})
	agyUsageTestCounter(t, agyUsageTestNative(t, env.AppRoot, agyForkTarget), 5, response, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	var count, total int
	if err := usage.QueryRow("SELECT count(*),sum(total_tokens) FROM messages").Scan(&count, &total); err != nil {
		t.Fatal(err)
	}
	t.Logf("count=%d tokens=%d", count, total)
	if count != 1 || total != 30 {
		t.Errorf("promotion added a second charge to an already-metered request")
	}
}

func TestAntigravityReviewConflictingOrigin(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	response, responseMS := agyEITs(1, 5)
	agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, []string{agyEIPlanLine(t, 1, response, "gemini-3-pro", 0, 0, 0)})
	agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, time.Time{})
	native := agyUsageTestNative(t, env.AppRoot, agyForkTarget)
	agyUsageTestCounter(t, native, 1, response, agyForkTarget)
	otherRef := agyForkTestBytes(nil, 4, []byte(agyForkOrigin))
	var payload []byte
	if err := native.QueryRow("SELECT metadata FROM steps WHERE idx=1").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if _, err := native.Exec("UPDATE steps SET metadata=? WHERE idx=1", agyForkTestBytes(payload, 20, otherRef)); err != nil {
		t.Fatal(err)
	}
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	if n := agyEITotalMessages(t, usage); n != 0 {
		agyCheckUsageRow(t, usage, agyForkTarget, true, responseMS, 95)
		t.Errorf("conflicting source evidence was imported: %d row, 95 tokens", n)
	}
}

func TestAntigravityIndependentPromotedRewind(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 0)
	old, oldMS := agyEITs(1, 1)
	rewind, _ := agyEITs(1, 2)
	next, nextMS := agyEITs(1, 3)
	late, _ := agyEITs(1, 6)
	lines := []string{agyEIUserLine(t, 4, first, "first"), agyEIPlanLine(t, 5, old, "gemini-3-pro", 0, 0, 0)}
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyForkTestNative(t, env.AppRoot, agyForkOrigin, 22, time.Time{}, agyForkTestSource{agyForkParent, 4, 3})
	conn := agyUsageTestNative(t, env.AppRoot, agyForkOrigin)
	agyUsageTestCounter(t, conn, 5, old, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, true, oldMS, 95)
	lines = append(lines, agyEIUserLine(t, 4, rewind, "second"), agyEIPlanLine(t, 5, next, "gemini-3-pro", 0, 0, 0))
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyUsageTestCounter(t, conn, 5, next, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	if n := agyEITotalMessages(t, usage); n != 2 {
		t.Fatalf("before promotion got %d rows", n)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(env.AppRoot, "brain", agyForkOrigin), filepath.Join(env.Tmp, "retired")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(env.AppRoot, "conversations", agyForkOrigin+".db")); err != nil {
		t.Fatal(err)
	}
	agyEIWriteTranscript(t, env.AppRoot, agyForkTarget, append(lines, agyEIPlanLine(t, 5, late, "gemini-3-flash", 25, 5, 30)))
	agyForkTestNative(t, env.AppRoot, agyForkTarget, 4, time.UnixMilli(nextMS).Add(time.Second), agyForkTestSource{agyForkParent, 4, 3}, agyForkTestSource{agyForkOrigin, 22, 5})
	agyUsageTestCounter(t, agyUsageTestNative(t, env.AppRoot, agyForkTarget), 5, next, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	var n, total int
	if err := usage.QueryRow("SELECT count(*),sum(total_tokens) FROM messages").Scan(&n, &total); err != nil {
		t.Fatal(err)
	}
	if n != 2 || total != 125 {
		t.Errorf("got %d rows, %d tokens; want 2, 125", n, total)
	}
	agyCheckUsageRow(t, usage, agyForkTarget, false, nextMS, 30)
}

func TestAntigravityReviewCoveredSlotTwoNative(t *testing.T) {
	env := agyEINewEnv(t)
	usage := agyEIOpenUsageDB(t)
	first, _ := agyEITs(1, 0)
	old, oldMS := agyEITs(1, 1)
	next, _ := agyEITs(1, 2)
	late, _ := agyEITs(1, 3)
	lines := []string{agyEIUserLine(t, 0, first, "first"), agyEIPlanLine(t, 3, old, "gemini-3-pro", 0, 0, 0)}
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyForkTestNative(t, env.AppRoot, agyForkOrigin, 4, time.Time{})
	native := agyUsageTestNative(t, env.AppRoot, agyForkOrigin)
	agyUsageTestCounter(t, native, 3, old, agyForkOrigin)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	agyCheckUsageRow(t, usage, agyForkOrigin, true, oldMS, 95)
	lines = append(lines, agyEIUserLine(t, 2, next, "first"), agyEIPlanLine(t, 3, late, "gemini-3-pro", 0, 0, 0))
	agyUsageTestCounter(t, native, 3, late, agyForkOrigin)
	agyEIWriteTranscript(t, env.AppRoot, agyForkOrigin, lines)
	agyEIRunCollect(t, NewDeps(env.Config()), usage, nil)
	var count, total int
	if err := usage.QueryRow("SELECT count(*),sum(total_tokens) FROM messages").Scan(&count, &total); err != nil {
		t.Fatal(err)
	}
	t.Logf("covered slot: count=%d tokens=%d", count, total)
	if count != 2 || total != 190 {
		t.Errorf("covered old request was mistaken for overlap")
	}
}
