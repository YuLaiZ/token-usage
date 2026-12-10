package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
	"github.com/YuLaiZ/token-usage/internal/querier"
)

func TestDSHCompactionOwnership(t *testing.T) {
	const summaryTS int64 = 1700100000000
	const ordinaryTS = summaryTS + 100
	const id = "dsh:compaction:c1"
	for _, sourceFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("source-first=%t", sourceFirst), func(t *testing.T) {
			root := t.TempDir()
			dbPath := filepath.Join(root, "usage.db")
			sessions := filepath.Join(root, "sessions")
			usageDB, err := db.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = usageDB.Close() })

			source, branch := "session-z-source", "session-a-branch"
			// 压缩的源会话本身是分叉，摘要位于继承切点之后。
			sourceEvents := dshCompactionEvent("session/end-seed", 1, summaryTS-1, `{"inherited":true}`) +
				dshCompactionSummary("c1", 2, summaryTS, "deepseek-account", "source-model")
			branchEvents := dshCompactionSummary("c1", 1, summaryTS, "copy-provider", "copy-model") +
				dshCompactionEvent("session/end-seed", 2, summaryTS+1, `{"inherited":true}`) +
				dshEngineMessage(ordinaryTS, 1, 3, `{"inputTokens":150,"totalTokens":150}`)
			// 另一个完全继承的副本没有切点，也没有普通请求。
			other := "session-b-copy"
			writeDSHCompactionFixture(t, sessions, other, source, "/tmp/other",
				dshCompactionSummary("c1", 1, summaryTS, "copy-provider", "copy-model"))
			if sourceFirst {
				writeDSHCompactionFixture(t, sessions, source, "session-parent", "/tmp/source", sourceEvents)
			}
			// 只有完全继承的文件时也能补回历史摘要。
			runDSHPluginCollect(t, newDSHPluginEngineDeps(sessions), usageDB)
			if !sourceFirst {
				assertDSHCompactionRow(t, usageDB, id, other, "/tmp/other", "other", "copy-provider", "copy-model", summaryTS)
			}
			writeDSHCompactionFixture(t, sessions, branch, source, "/tmp/branch", branchEvents)
			deps := newDSHPluginEngineDeps(sessions)
			runDSHPluginCollect(t, deps, usageDB)
			if !sourceFirst {
				assertDSHCompactionRow(t, usageDB, id, other, "/tmp/other", "other", "copy-provider", "copy-model", summaryTS)
				// 后看到的副本保留已入库行，重启后源摘要仍能定稿。
				if err := usageDB.Close(); err != nil {
					t.Fatal(err)
				}
				usageDB, err = db.Open(dbPath)
				if err != nil {
					t.Fatal(err)
				}
				deps = newDSHPluginEngineDeps(sessions)
			}
			sourcePath := writeDSHCompactionFixture(t, sessions, source, "session-parent", "/tmp/source", sourceEvents)
			runDSHPluginCollect(t, deps, usageDB)
			assertDSHCompactionRow(t, usageDB, id, source, "/tmp/source", "source", "DeepSeek Account", "source-model", summaryTS)
			var first, last int64
			if err := usageDB.QueryRow(`SELECT first_ts,last_ts FROM sessions WHERE client=? AND id=?`,
				model.ClientDSH, branch).Scan(&first, &last); err != nil || first != ordinaryTS || last != ordinaryTS {
				t.Fatalf("branch range = %d..%d, err=%v, want %d", first, last, err, ordinaryTS)
			}
			if err := usageDB.QueryRow(`SELECT id FROM sessions WHERE client=? AND id=?`,
				model.ClientDSH, other).Scan(new(string)); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("other copy left an empty session: %v", err)
			}
			if err := os.Remove(sourcePath); err != nil {
				t.Fatal(err)
			}
			// 源消失后，带冲突字段的继承副本不能覆盖已确认行。
			runDSHPluginCollect(t, newDSHPluginEngineDeps(sessions), usageDB)
			assertDSHCompactionRow(t, usageDB, id, source, "/tmp/source", "source", "DeepSeek Account", "source-model", summaryTS)
			day := time.UnixMilli(summaryTS).Format(time.DateOnly)
			rows, err := querier.New(usageDB).SessionRows(context.Background(), []string{day})
			if err != nil || len(rows) != 2 {
				t.Fatalf("session rows = %+v, err=%v, want source and branch", rows, err)
			}
			wantTotals := map[string]int64{"branch": 150, "source": 83}
			for _, row := range rows {
				if row.Agg.Requests != 1 || row.Agg.TotalTokens != wantTotals[row.Project] {
					t.Fatalf("session query row = %+v, want one request and totals %v", row, wantTotals)
				}
				delete(wantTotals, row.Project)
			}
		})
	}
}

func TestDSHCompactionCollectionBoundaries(t *testing.T) {
	const ts int64 = 1700100000000
	root := t.TempDir()
	sessionID := "session-boundaries"
	events := dshEngineMessage(ts-86400000, 1, 1, `{"inputTokens":150,"totalTokens":150}`) +
		dshCompactionEvent("compaction/start", 2, ts-1, `{"compactionId":"manual","turn":null}`) +
		dshCompactionSummary("manual", 3, ts, "deepseek-account", "summary-model") +
		dshCompactionEvent("user/message", 4, ts+1, `{"shadowedTokenCount":99999}`) +
		dshCompactionEvent("compaction/end", 5, ts+2, `{"compactionId":"manual","turn":null,"error":"commit failed"}`) +
		dshCompactionEvent("compaction/start", 6, ts-1, `{"compactionId":"auto","turn":1}`) +
		dshCompactionSummary("auto", 7, ts, "deepseek-account", "summary-model") +
		dshCompactionEvent("compaction/end", 8, ts+2, `{"compactionId":"auto","turn":1}`) +
		dshCompactionEvent("compaction/summary", 9, ts, `{"usage":{"inputTokens":99}}`) +
		dshCompactionEvent("compaction/summary", 10, 0, `{"compactionId":"no-time","usage":{"inputTokens":99}}`) +
		dshCompactionEvent("compaction/summary", 11, ts, `{"compactionId":"zero","usage":{"totalTokens":999}}`) +
		dshCompactionEvent("compaction/summary", 12, ts, `{"compactionId":"no-usage"}`) +
		dshCompactionEvent("compaction/summary", 13, ts, `{"compactionId":"legacy-compaction:session-boundaries:10","model":"legacy-model","usage":{"inputTokens":4,"totalTokens":"bad","reasoningTokens":"bad"}}`)
	writeDSHCompactionFixture(t, root, sessionID, "", "/tmp/boundaries", events)
	writeDSHCompactionFixture(t, root, "session-migrated-copy", sessionID, "/tmp/migrated-copy",
		dshCompactionEvent("compaction/summary", 13, ts,
			`{"compactionId":"legacy-compaction:session-migrated-copy:10","model":"legacy-model","usage":{"inputTokens":4}}`))
	usageDB := openDSHPluginUsageDB(t)
	deps := newDSHPluginEngineDeps(root)
	day := time.UnixMilli(ts).Format(time.DateOnly)
	req := collector.CollectRequest{Dates: []string{day}}
	res := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "dsh", req, true, false)
	if err := ValidateResult("dsh", res); err != nil {
		t.Fatal(err)
	}
	if got := dshEngineDSHRowCount(t, usageDB); got != 3 {
		t.Fatalf("dated collection has %d rows, want 3 summaries", got)
	}
	for _, id := range []string{"manual", "auto"} {
		assertDSHCompactionRow(t, usageDB, "dsh:compaction:"+id, sessionID, "/tmp/boundaries", "boundaries", "DeepSeek Account", "summary-model", ts)
	}
	var provider string
	var total, reasoning int
	if err := usageDB.QueryRow(`SELECT provider,total_tokens,reasoning_tokens FROM messages WHERE client=? AND id=?`,
		model.ClientDSH, "dsh:compaction:legacy-compaction:session-boundaries:10").Scan(&provider, &total, &reasoning); err != nil ||
		provider != "" || total != 4 || reasoning != 0 {
		t.Fatalf("legacy summary = %q/%d/%d, err=%v, want empty provider, 4 total, and 0 reasoning", provider, total, reasoning, err)
	}
	runDSHPluginCollect(t, deps, usageDB)
	if got := dshEngineDSHRowCount(t, usageDB); got != 4 {
		t.Fatalf("full collection has %d rows, want 4", got)
	}
}

func dshCompactionSummary(id string, seq, ts int64, provider, modelName string) string {
	return dshCompactionEvent("compaction/summary", seq, ts, fmt.Sprintf(
		`{"compactionId":%q,"provider":%q,"model":%q,"shadowedTokenCount":99999,"usage":{"inputTokens":31,"outputTokens":9,"cacheReadTokens":37,"cacheWriteTokens":6,"reasoningTokens":5,"totalTokens":999}}`,
		id, provider, modelName))
}

func dshCompactionEvent(kind string, seq, ts int64, data string) string {
	return fmt.Sprintf("{\"type\":%q,\"seq\":%d,\"time\":%d,\"data\":%s}\n", kind, seq, ts, data)
}

func writeDSHCompactionFixture(t *testing.T, root, id, parent, cwd, events string) string {
	t.Helper()
	dir := filepath.Join(root, "--tmp-"+strings.TrimPrefix(cwd, "/tmp/")+"--", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	header := fmt.Sprintf("{\"type\":\"session\",\"version\":4,\"id\":%q,\"cwd\":%q,\"parentSession\":%q,\"isSeeded\":%t}\n",
		id, cwd, parent, parent != "")
	path := filepath.Join(dir, "session.v4.jsonl")
	if err := os.WriteFile(path, []byte(header+events), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertDSHCompactionRow(t *testing.T, usageDB *db.DB, id, session, dir, project, provider, name string, ts int64) {
	t.Helper()
	var got model.Message
	err := usageDB.QueryRow(`SELECT session_id, directory, project, provider, model, ts, date,
		input_tokens, fresh_input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, reasoning_tokens, total_tokens
		FROM messages WHERE client=? AND id=?`, model.ClientDSH, id).Scan(
		&got.SessionID, &got.Directory, &got.Project, &got.Provider, &got.Model, &got.TS, &got.Date,
		&got.InputTokens, &got.FreshInputTokens, &got.OutputTokens, &got.CacheReadTokens, &got.CacheCreateTokens,
		&got.ReasoningTokens, &got.TotalTokens)
	want := model.Message{SessionID: session, Directory: dir, Project: project, Provider: provider, Model: name,
		TS: ts, Date: time.UnixMilli(ts).Format(time.DateOnly), InputTokens: 31, FreshInputTokens: 31, OutputTokens: 9,
		CacheReadTokens: 37, CacheCreateTokens: 6, ReasoningTokens: 5, TotalTokens: 83}
	if err != nil || got != want {
		t.Fatalf("compaction %s = %+v (err=%v), want %+v", id, got, err, want)
	}
}

func TestDSHCompactionLegacyDescendantDoesNotDoubleCount(t *testing.T) {
	const ts int64 = 1700100000000
	root := t.TempDir()
	source, fork, descendant := "session-legacy-source", "session-legacy-fork", "session-legacy-descendant"
	sourceID := "legacy-compaction:" + source + ":0"
	forkID := "legacy-compaction:" + fork + ":0"
	writeDSHCompactionFixture(t, root, source, "", "/tmp/source",
		dshCompactionSummary(sourceID, 1, ts, "p", "m"))
	inherited := dshCompactionSummary(forkID, 1, ts, "p", "m") +
		dshCompactionEvent("session/end-seed", 2, ts+1, `{"inherited":true}`)
	writeDSHCompactionFixture(t, root, fork, source, "/tmp/fork", inherited)
	writeDSHCompactionFixture(t, root, descendant, fork, "/tmp/descendant",
		inherited+dshCompactionEvent("session/end-seed", 3, ts+1, `{"inherited":true}`))
	usageDB := openDSHPluginUsageDB(t)
	runDSHPluginCollect(t, newDSHPluginEngineDeps(root), usageDB)
	if got := dshEngineDSHRowCount(t, usageDB); got != 1 {
		t.Fatalf("DSH rows = %d, want one legacy summary", got)
	}
	assertDSHCompactionRow(t, usageDB, "dsh:compaction:"+sourceID, source, "/tmp/source", "source", "p", "m", ts)
}

func TestDSHCompactionOnlyFileDoesNotMaskOrdinaryRequests(t *testing.T) {
	const ts int64 = 1700100000000
	root := t.TempDir()
	summary := dshCompactionSummary("shared", 1, ts, "p", "m")
	writeDSHCompactionFixture(t, root, "session-same", "", "/tmp/a-short", summary+
		dshCompactionEvent("session/title", 2, ts+50, `{"title":"old title"}`))
	writeDSHCompactionFixture(t, root, "session-same", "", "/tmp/z-full", summary+
		dshEngineMessage(ts+100, 1, 2, `{"inputTokens":150,"totalTokens":150}`)+
		dshCompactionEvent("session/title", 3, ts+100, `{"title":"current title"}`))
	usageDB := openDSHPluginUsageDB(t)
	deps := newDSHPluginEngineDeps(root)
	for round := 0; round < 2; round++ {
		runDSHPluginCollect(t, deps, usageDB)
		var count, total int
		if err := usageDB.QueryRow(`SELECT COUNT(*), SUM(total_tokens) FROM messages WHERE client=?`,
			model.ClientDSH).Scan(&count, &total); err != nil || count != 2 || total != 233 {
			t.Fatalf("round %d ledger = %d/%d, err=%v, want 2/233", round, count, total, err)
		}
		var title, directory string
		if err := usageDB.QueryRow(`SELECT title, directory FROM sessions WHERE client=? AND id=?`,
			model.ClientDSH, "session-same").Scan(&title, &directory); err != nil || title != "current title" || directory != "/tmp/z-full" {
			t.Fatalf("round %d metadata = %q/%q, err=%v, want metadata from the full log", round, title, directory, err)
		}
	}
}

func TestDSHCompactionRejectedCopyDoesNotMarkItsDate(t *testing.T) {
	const ts int64 = 1700100000000
	const copiedTS = ts + 3*86400000
	root := t.TempDir()
	path := writeDSHCompactionFixture(t, root, "session-source", "", "/tmp/source",
		dshCompactionSummary("shared", 1, ts, "p", "m"))
	usageDB := openDSHPluginUsageDB(t)
	deps := newDSHPluginEngineDeps(root)
	runDSHPluginCollect(t, deps, usageDB)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeDSHCompactionFixture(t, root, "session-copy", "session-source", "/tmp/copy",
		dshCompactionSummary("shared", 1, copiedTS, "p", "m"))
	runDSHPluginCollect(t, deps, usageDB)

	day := time.UnixMilli(copiedTS).Format(time.DateOnly)
	err := usageDB.QueryRow(`SELECT session_count FROM collection_log WHERE source='dsh' AND date=?`, day).Scan(new(int))
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("rejected copy date has a collection_log record, err=%v", err)
	}
	writeDSHCompactionFixture(t, root, "session-later", "", "/tmp/later",
		dshEngineMessage(copiedTS, 1, 1, `{"inputTokens":150,"totalTokens":150}`))
	req := collector.CollectRequest{Dates: []string{day}}
	result := RunCollect(context.Background(), deps, usageDB, silentLogger(), io.Discard, "dsh", req, true, true)
	if err := ValidateResult("dsh", result); err != nil {
		t.Fatal(err)
	}
	var count, total int
	if err := usageDB.QueryRow(`SELECT COUNT(*), SUM(total_tokens) FROM messages WHERE client=? AND date=?`,
		model.ClientDSH, day).Scan(&count, &total); err != nil || count != 1 || total != 150 {
		t.Fatalf("later dated collection = %d/%d, err=%v, want 1/150", count, total, err)
	}
}
