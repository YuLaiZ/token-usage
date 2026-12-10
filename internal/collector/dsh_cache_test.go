package collector

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// TestDSHPluginCacheHitKeepsPluginRowsAcrossAppends 验证含插件行会话的缓存行为:
// 首次采集产出主对话与一条插件行;文件未变时命中缓存,结果逐字段一致;
// 向会话追加一条新的插件记录后指纹变化、重新解析并多出一条插件行,
// 原有插件行保持不变;再次采集命中缓存,结果与上一轮一致。
// 缓存命中以「读文件前只取一次快照」为证据,不是只要求结果相等。
func TestDSHPluginCacheHitKeepsPluginRowsAcrossAppends(t *testing.T) {
	requireFileIdentity(t)
	snapshotOfFile := fsident.SnapshotOfFile
	var snapshotCalls int
	// DSH 读前取一次快照,解析成功后再取一次。缓存命中只取读前快照。
	fsident.SnapshotOfFile = func(path string) model.FileSnapshot {
		snapshotCalls++
		return snapshotOfFile(path)
	}
	t.Cleanup(func() { fsident.SnapshotOfFile = snapshotOfFile })

	const sessionID, cwd = "session-plugin-cache", "/tmp/plugin-cache"
	home := newDSHHome(t)
	content := dshHeaderJSONCwd(4, sessionID, cwd) +
		`{"type":"assistant/message","seq":1,"time":1700000000000,"data":{"turn":1,"step":1,"usage":` + dshUsage100 + `,"message":{"id":"m1","source":{"provider":"deepseek-account","model":"deepseek-v3.2"}}}}` + "\n" +
		dshPluginRecordLine("plugin:dsh-quip/quip", 2, 1700000005000,
			`{"turn":1,"step":2,"usage":{"inputTokens":12,"outputTokens":3,"totalTokens":15},"message":{"source":{"kind":"model","provider":"deepseek-account","model":"deepseek-v3.2"}}}`)
	writeDSHSession(t, home, sessionID, cwd, content, dshFixtureOpts{})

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

	const firstPluginID = sessionID + ":plugin:dsh-quip/quip:2"
	r1 := collect("first collect")
	if snapshotCalls != 2 {
		t.Fatalf("first collect: snapshots=%d, want 2 (read + post-parse)", snapshotCalls)
	}
	if len(r1.Messages) != 2 {
		t.Fatalf("first collect: messages=%d, want main row + plugin row: %+v", len(r1.Messages), r1.Messages)
	}
	var plugin model.Message
	var found bool
	for _, message := range r1.Messages {
		if message.ID == firstPluginID {
			plugin, found = message, true
			break
		}
	}
	if !found {
		t.Fatalf("first collect: plugin row %q missing: %+v", firstPluginID, r1.Messages)
	}
	if plugin.TotalTokens != 15 || plugin.TS != 1700000005000 {
		t.Fatalf("first collect: plugin row = %+v, want total 15 at its record time", plugin)
	}
	if plugin.Provider != "DeepSeek Account" || plugin.Model != "deepseek-v3.2" {
		t.Fatalf("first collect: plugin route = %q/%q, want the display-mapped deepseek route", plugin.Provider, plugin.Model)
	}

	r2 := collect("unchanged file")
	if snapshotCalls != 1 {
		t.Fatalf("unchanged file: snapshots=%d, want 1 for a cache hit", snapshotCalls)
	}
	if !slices.Equal(r2.Messages, r1.Messages) {
		t.Fatalf("cache hit: messages=%+v, want %+v", r2.Messages, r1.Messages)
	}

	path := filepath.Join(home, "sessions", dshProjectKey(cwd), sessionID, "session.v4.jsonl")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.WriteString(dshPluginRecordLine("plugin:dsh-quip/quip", 3, 1700000010000,
		`{"turn":1,"step":3,"usage":{"inputTokens":20,"outputTokens":4,"totalTokens":24},"message":{"source":{"kind":"model","provider":"deepseek-account","model":"deepseek-v3.2"}}}`))
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("append session log: write=%v close=%v", writeErr, closeErr)
	}

	const secondPluginID = sessionID + ":plugin:dsh-quip/quip:3"
	r3 := collect("after append")
	if snapshotCalls != 2 {
		t.Fatalf("after append: snapshots=%d, want 2 for a reread", snapshotCalls)
	}
	if len(r3.Messages) != 3 {
		t.Fatalf("after append: messages=%+v, want main row + two plugin rows", r3.Messages)
	}
	if r3.Messages[1] != r1.Messages[1] {
		t.Fatalf("after append: existing plugin row changed: %+v vs %+v", r3.Messages[1], r1.Messages[1])
	}
	if r3.Messages[2].ID != secondPluginID || r3.Messages[2].TotalTokens != 24 {
		t.Fatalf("after append: appended plugin row = %+v, want %q with total 24", r3.Messages[2], secondPluginID)
	}

	r4 := collect("unchanged file again")
	if snapshotCalls != 1 {
		t.Fatalf("unchanged file again: snapshots=%d, want 1 for a cache hit", snapshotCalls)
	}
	if !slices.Equal(r4.Messages, r3.Messages) {
		t.Fatalf("cache hit: messages=%+v, want %+v", r4.Messages, r3.Messages)
	}
	if len(r3.FileStatuses) != 1 || !slices.Equal(r4.FileStatuses, r3.FileStatuses) {
		t.Fatalf("cache hit: file statuses=%+v, want the status from the preceding scan (%+v)", r4.FileStatuses, r3.FileStatuses)
	}
}

// TestDSHPluginCacheHitSuppressesAnomalyWarns 验证缓存命中不再重放插件告警:
// 首次采集对一条不完整记录出一条 Warn;文件未变的下一轮采集命中缓存
// (只取读前快照、不重解析),该 Warn 不再出现,也不产生任何插件日志。
func TestDSHPluginCacheHitSuppressesAnomalyWarns(t *testing.T) {
	requireFileIdentity(t)
	snapshotOfFile := fsident.SnapshotOfFile
	var snapshotCalls int
	// DSH 读前取一次快照,解析成功后再取一次。缓存命中只取读前快照。
	fsident.SnapshotOfFile = func(path string) model.FileSnapshot {
		snapshotCalls++
		return snapshotOfFile(path)
	}
	t.Cleanup(func() { fsident.SnapshotOfFile = snapshotOfFile })

	const sessionID, cwd = "session-plugin-warn-cache", "/tmp/plugin-warn"
	home := newDSHHome(t)
	content := dshHeaderJSONCwd(4, sessionID, cwd) +
		`{"type":"assistant/message","seq":1,"time":1700000000000,"data":{"turn":1,"step":1,"usage":` + dshUsage100 + `,"message":{"id":"m1","source":{"provider":"p","model":"m"}}}}` + "\n" +
		dshPluginRecordLine("plugin:dsh-quip/quip", 2, 1700000005000, `{"turn":1,"step":2,"usage":{"inputTokens":10}}`)
	writeDSHSession(t, home, sessionID, cwd, content, dshFixtureOpts{})

	collector := newDSHTestCollector(t, home)

	snapshotCalls = 0
	first := &testLogHandler{}
	r1, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(first))
	if err != nil || r1.PartialErr != nil {
		t.Fatalf("first collect: err=%v partialErr=%v", err, r1.PartialErr)
	}
	if snapshotCalls != 2 {
		t.Fatalf("first collect: snapshots=%d, want 2 (read + post-parse)", snapshotCalls)
	}
	if got := dshPluginWarnCount(dshPluginLogNotes(t, first), "plugin:dsh-quip/quip", dshPluginNoteIncomplete); got != 1 {
		t.Fatalf("first collect: incomplete warns = %d, want 1", got)
	}
	if len(r1.Messages) != 1 {
		t.Fatalf("first collect: messages=%d, want only the main row (an incomplete record produces no row)", len(r1.Messages))
	}

	snapshotCalls = 0
	second := &testLogHandler{}
	r2, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(second))
	if err != nil || r2.PartialErr != nil {
		t.Fatalf("second collect: err=%v partialErr=%v", err, r2.PartialErr)
	}
	if snapshotCalls != 1 {
		t.Fatalf("second collect: snapshots=%d, want 1 for a cache hit (no reparse)", snapshotCalls)
	}
	if notes := dshPluginLogNotes(t, second); len(notes) != 0 {
		t.Fatalf("cache hit must not replay plugin logs, got %+v", notes)
	}
	if !slices.Equal(r2.Messages, r1.Messages) {
		t.Fatalf("cache hit: messages=%+v, want %+v", r2.Messages, r1.Messages)
	}
}

func TestDSHCompactionAppendZstdFrameAndCache(t *testing.T) {
	requireFileIdentity(t)
	snapshotOfFile := fsident.SnapshotOfFile
	var snapshots int
	fsident.SnapshotOfFile = func(path string) model.FileSnapshot {
		snapshots++
		return snapshotOfFile(path)
	}
	t.Cleanup(func() { fsident.SnapshotOfFile = snapshotOfFile })

	const id, cwd = "session-compact", "/tmp/compact"
	root := newDSHHome(t)
	writeDSHSession(t, root, id, cwd, dshHeaderJSONCwd(4, id, cwd), dshFixtureOpts{Compression: "zstd"})
	c := newDSHTestCollector(t, root)
	collect := func(changed string, wantRows, wantSnapshots int) CollectResult {
		t.Helper()
		snapshots = 0
		got, err := c.Collect(context.Background(), CollectRequest{ChangedFile: changed}, nil)
		if err != nil || got.PartialErr != nil || len(got.Messages) != wantRows || snapshots != wantSnapshots {
			t.Fatalf("collect: rows=%d snapshots=%d err=%v partial=%v, want %d rows and %d snapshots",
				len(got.Messages), snapshots, err, got.PartialErr, wantRows, wantSnapshots)
		}
		return got
	}
	collect("", 0, 2)

	path := filepath.Join(root, "sessions", dshProjectKey(cwd), id, "session.v4.jsonl.zstd")
	frame := encodeDSHFrames(t, `{"type":"compaction/summary","seq":1,"time":1700000000000,"data":{"compactionId":"c1","usage":{"inputTokens":31,"outputTokens":9,"cacheReadTokens":37,"cacheWriteTokens":6}}}`+"\n", 1)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.Write(frame)
	if closeErr := f.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("append frame: write=%v close=%v", writeErr, closeErr)
	}
	reparsed := collect(path, 1, 2)
	cached := collect(path, 1, 1)
	if reparsed.Messages[0].TotalTokens != 83 || !slices.Equal(reparsed.Messages, cached.Messages) ||
		cached.DSHCompactions["dsh:compaction:c1"].Session.ID != id {
		t.Fatalf("reparsed=%+v cached=%+v", reparsed, cached)
	}
}

func TestDSHCompactionFromDuplicateSessionFile(t *testing.T) {
	requireFileIdentity(t)
	const id, shortCwd, fullCwd = "session-duplicate", "/tmp/a-short", "/tmp/z-full"
	root := newDSHHome(t)
	fullPath := filepath.Join(root, "sessions", dshProjectKey(fullCwd), id, "session.v4.jsonl")
	snapshotOfFile := fsident.SnapshotOfFile
	var fullSnapshots int
	fsident.SnapshotOfFile = func(path string) model.FileSnapshot {
		if path == fullPath {
			fullSnapshots++
		}
		return snapshotOfFile(path)
	}
	t.Cleanup(func() { fsident.SnapshotOfFile = snapshotOfFile })

	ordinary := `{"type":"assistant/message","seq":1,"time":1700000000000,"data":` +
		dshMessageJSON(1, 1, `{"inputTokens":100,"outputTokens":50}`, "p", "m") + "}" + "\n"
	summary := `{"type":"compaction/summary","seq":2,"time":1700000001000,"data":{"compactionId":"c1","usage":{"inputTokens":31,"outputTokens":9,"cacheReadTokens":37,"cacheWriteTokens":6}}}` + "\n"
	writeDSHSession(t, root, id, fullCwd, dshHeaderJSONCwd(4, id, fullCwd)+ordinary+summary, dshFixtureOpts{})
	warm := newDSHTestCollector(t, root)
	baseline, err := warm.Collect(context.Background(), CollectRequest{}, nil)
	if err != nil || baseline.PartialErr != nil || len(baseline.Messages) != 2 || fullSnapshots != 2 {
		t.Fatalf("prime cache: result=%+v snapshots=%d err=%v", baseline, fullSnapshots, err)
	}
	writeDSHSession(t, root, id, shortCwd, dshHeaderJSONCwd(4, id, shortCwd)+ordinary, dshFixtureOpts{})

	for _, tc := range []struct {
		name          string
		c             *DSHCollector
		wantSnapshots int
	}{
		{"cold", newDSHTestCollector(t, root), 2},
		{"cached", warm, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fullSnapshots = 0
			result, err := tc.c.Collect(context.Background(), CollectRequest{}, nil)
			if err != nil || result.PartialErr == nil || !strings.Contains(result.PartialErr.Error(), "duplicate session id") {
				t.Fatalf("collect: err=%v partial=%v, want duplicate session diagnostic", err, result.PartialErr)
			}
			if fullSnapshots != tc.wantSnapshots {
				t.Fatalf("full file snapshots = %d, want %d", fullSnapshots, tc.wantSnapshots)
			}
			if len(result.Messages) != 2 || result.Messages[0].TotalTokens != 150 ||
				result.Messages[1].ID != "dsh:compaction:c1" || result.Messages[1].TotalTokens != 83 {
				t.Fatalf("messages = %+v, want a 150-token request and an 83-token summary", result.Messages)
			}
		})
	}
}
