package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
	"github.com/YuLaiZ/token-usage/internal/querier"
)

func TestGeminiG10LedgerAndRetry(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GEMINI_CLI_HOME", "")
	root := filepath.Join(home, ".gemini", "tmp")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "session-2026-10-02T20-00-43e9a052.json")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	usageDB, err := db.Open(filepath.Join(home, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()

	deps := NewDeps(&config.Config{Clients: map[string]config.Client{"gemini": {Enabled: true}}})
	ts := time.Date(2026, 10, 2, 20, 0, 0, 0, time.UTC)
	date := ts.Local().Format(time.DateOnly)
	otherDate := ts.AddDate(0, 0, 7).Local().Format(time.DateOnly)
	write("{broken")
	if res := RunCollect(ctx, deps, usageDB, nil, nil, "gemini", collector.CollectRequest{}, true, false); res.Err == nil {
		t.Fatal("损坏整文件应记录采集失败")
	}
	filter := db.ErrorFilter{Source: "gemini", Type: "error", Unresolved: true}
	history, err := db.GetErrorsContext(ctx, usageDB, filter)
	if err != nil || len(history) != 1 || !strings.HasPrefix(history[0].Message, "gemini ") {
		t.Fatalf("全量采集错误 = %+v，err=%v", history, err)
	}
	// 模拟另一轮失败登记在无会话的日期，确保成功后按来源结案。
	if err := db.RecordError(ctx, usageDB, otherDate, "gemini", "gemini read: temporary failure", ""); err != nil {
		t.Fatal(err)
	}

	write(`{"sessionId":"ledger","startTime":"2026-10-02T20:00:00Z","messages":[
	  {"id":"a","type":"gemini","model":"gemini-2.5-pro","tokens":{"input":100,"cached":25,"output":12,"thoughts":8,"tool":5,"total":125}},
	  {"id":"b","type":"gemini","tokens":{"input":75,"cached":25,"output":12,"thoughts":8,"tool":5,"total":125}}
	]}`)
	if res := RunCollect(ctx, deps, usageDB, nil, nil, "gemini", collector.CollectRequest{Dates: []string{otherDate}}, true, false); !res.Complete() {
		t.Fatalf("按日采集失败: %+v", res)
	}
	if errs, err := db.GetErrorsContext(ctx, usageDB, filter); err != nil || len(errs) != 2 {
		t.Fatalf("按日成功应保留全量错误: %+v，err=%v", errs, err)
	}
	if err := RunRetryWithDepsContext(ctx, deps, usageDB, "gemini", nil, nil); err != nil {
		t.Fatal(err)
	}
	if errs, err := db.GetErrorsContext(ctx, usageDB, filter); err != nil || len(errs) != 0 {
		t.Fatalf("全量重试后仍有未解决的错误: %+v，err=%v", errs, err)
	}

	check := func() {
		t.Helper()
		q := querier.New(usageDB)
		snapshot, err := q.ScanRange(ctx, []string{date}, []querier.AggSpec{{
			Name: "gemini", Kind: querier.AggDimension, Dimensions: []string{"client", "provider"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		want := querier.GroupAggregate{Requests: 2, FreshInput: 160, OutputTokens: 24, CacheRead: 50, Reasoning: 16, TotalTokens: 250}
		if got := snapshot.Totals().GroupAggregate; got != want {
			t.Fatalf("SQLite 用量聚合 = %+v，期望 %+v", got, want)
		}
		clientReport, err := q.ByClient(ctx, []string{date})
		if err != nil || !strings.Contains(clientReport, model.ClientGeminiCLI) {
			t.Fatalf("按客户端查询未返回 Gemini CLI: %q，err=%v", clientReport, err)
		}
	}
	check()
	if res := RunCollect(ctx, deps, usageDB, nil, nil, "gemini", collector.CollectRequest{}, true, false); !res.Complete() {
		t.Fatalf("重复采集失败: %+v", res)
	}
	check()
}
