package collector

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
)

func TestFilterDSHMessagesDoesNotMutateInput(t *testing.T) {
	day1 := tsMsToDate(1700000000000)
	messages := []parsedMessage{
		{SessionID: "a", FirstSeenTS: 1700000000000},
		{SessionID: "b", FirstSeenTS: 1600000000000},
	}
	filtered := filterDSHMessages(messages, []string{day1})
	if len(filtered) != 1 || filtered[0].SessionID != "a" {
		t.Fatalf("filtered = %+v", filtered)
	}
	if len(messages) != 2 {
		t.Fatalf("input mutated: %+v", messages)
	}
	if len(filterDSHMessages(messages, nil)) != 2 {
		t.Fatalf("empty dates must mean full set")
	}
}

func TestFilterDSHObsoleteDoesNotMutateInput(t *testing.T) {
	day1 := tsMsToDate(1700000000000)
	items := []parsedObsolete{
		{ID: "a", TS: 1700000000000},
		{ID: "b", TS: 1600000000000},
	}
	filtered := filterDSHObsolete(items, []string{day1})
	if len(filtered) != 1 || filtered[0].ID != "a" {
		t.Fatalf("filtered = %+v", filtered)
	}
	if len(items) != 2 {
		t.Fatalf("input mutated: %+v", items)
	}
}

func TestDSHCacheHitAndInvalidate(t *testing.T) {
	requireFileIdentity(t)
	snapshotOfFile := fsident.SnapshotOfFile
	var snapshotCalls int
	// DSH 读前取一次快照，解析成功后再取一次。缓存命中只取读前快照。
	fsident.SnapshotOfFile = func(path string) model.FileSnapshot {
		snapshotCalls++
		return snapshotOfFile(path)
	}
	t.Cleanup(func() { fsident.SnapshotOfFile = snapshotOfFile })

	const sessionID, cwd = "session-cache", "/tmp/c"
	home := newDSHHome(t)
	first := dshHeaderJSONCwd(4, sessionID, cwd) +
		`{"type":"assistant/message","seq":1,"time":1700000000000,"data":{"turn":1,"step":1,"usage":` + dshUsage100 + `,"message":{"id":"m1","source":{"provider":"p","model":"m"}}}}` + "\n"
	writeDSHSession(t, home, sessionID, cwd, first, dshFixtureOpts{})

	collector := newDSHTestCollector(t, home)
	collect := func(phase string) CollectResult {
		t.Helper()
		snapshotCalls = 0
		result, err := collector.Collect(context.Background(), CollectRequest{}, nil)
		if err != nil || result.PartialErr != nil {
			t.Fatalf("%s: err=%v partialErr=%v", phase, err, result.PartialErr)
		}
		return result
	}

	r1 := collect("first collect")
	if len(r1.Messages) != 1 || snapshotCalls != 2 {
		t.Fatalf("first collect: messages=%d snapshots=%d, want 1 message and 2 snapshots", len(r1.Messages), snapshotCalls)
	}

	beforeAppend := collect("unchanged before append")
	if snapshotCalls != 1 || !slices.Equal(beforeAppend.Messages, r1.Messages) {
		t.Fatalf("before append: snapshots=%d messages=%+v, want a cache hit with %+v", snapshotCalls, beforeAppend.Messages, r1.Messages)
	}

	path := filepath.Join(home, "sessions", dshProjectKey(cwd), sessionID, "session.v4.jsonl")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	added := `{"type":"assistant/message","seq":2,"time":1700000001000,"data":{"turn":1,"step":2,"usage":` + dshUsage250 + `,"message":{"id":"m2","source":{"provider":"p","model":"m"}}}}` + "\n"
	_, writeErr := file.WriteString(added)
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("append session log: write=%v close=%v", writeErr, closeErr)
	}

	r2 := collect("after append")
	if len(r2.Messages) != 2 || r2.Messages[1].TS != 1700000001000 || r2.Messages[1].TotalTokens != 250 {
		t.Fatalf("after append: messages=%+v, want two messages including the appended 250-token message", r2.Messages)
	}
	if snapshotCalls != 2 {
		t.Fatalf("after append: snapshots=%d, want 2 for a reread", snapshotCalls)
	}

	r3 := collect("unchanged file")
	if snapshotCalls != 1 {
		t.Fatalf("unchanged file: snapshots=%d, want 1 for a cache hit", snapshotCalls)
	}
	if !slices.Equal(r3.Messages, r2.Messages) {
		t.Fatalf("cache hit: messages=%+v, want %+v", r3.Messages, r2.Messages)
	}
	if len(r2.FileStatuses) != 1 || !slices.Equal(r3.FileStatuses, r2.FileStatuses) {
		t.Fatalf("cache hit: file statuses=%+v, want the status from the preceding scan (%+v)", r3.FileStatuses, r2.FileStatuses)
	}
}

func TestDSHCollectDateFilter(t *testing.T) {
	home := newDSHHome(t)
	day1 := int64(1700000000000)
	day2 := day1 + 24*3600*1000
	content := dshHeaderJSONCwd(4, "session-date", "/tmp/d") +
		`{"type":"assistant/message","seq":1,"time":` + itoa64(day1) + `,"data":{"turn":1,"step":1,"usage":` + dshUsage100 + `,"message":{"id":"m1","source":{"provider":"p","model":"m"}}}}` + "\n" +
		`{"type":"assistant/message","seq":2,"time":` + itoa64(day2) + `,"data":{"turn":1,"step":2,"usage":` + dshUsage250 + `,"message":{"id":"m2","source":{"provider":"p","model":"m"}}}}` + "\n"
	writeDSHSession(t, home, "session-date", "/tmp/d", content, dshFixtureOpts{})

	collector := newDSHTestCollector(t, home)
	all, err := collector.Collect(context.Background(), CollectRequest{}, nil)
	if err != nil || len(all.Messages) != 2 || len(all.Sessions) != 1 {
		t.Fatalf("all: messages=%d sessions=%d err=%v", len(all.Messages), len(all.Sessions), err)
	}

	filtered, err := collector.Collect(context.Background(), CollectRequest{Dates: []string{tsMsToDate(day1)}}, nil)
	if err != nil {
		t.Fatalf("filtered collect: %v", err)
	}
	if len(filtered.Messages) != 1 || filtered.Messages[0].TS != day1 {
		t.Fatalf("filtered messages = %+v", filtered.Messages)
	}
	if len(filtered.Sessions) != 1 {
		t.Fatalf("sessions must not be date-filtered: %+v", filtered.Sessions)
	}
}

func TestDSHCollectConcurrent(t *testing.T) {
	home := newDSHHome(t)
	writeDSHSession(t, home, "session-a", "/tmp/a", dshSessionWithMessage("session-a", "/tmp/a"), dshFixtureOpts{})
	collector := newDSHTestCollector(t, home)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := collector.Collect(context.Background(), CollectRequest{}, nil); err != nil {
				t.Errorf("concurrent collect: %v", err)
			}
		}()
	}
	wg.Wait()
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	negative := n < 0
	if negative {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if negative {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
