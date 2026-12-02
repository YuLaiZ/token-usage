package collector

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
)

func geminiTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GEMINI_CLI_HOME", "")
	return home
}

func geminiTestWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func geminiTestCollector(path string) *GeminiCollector {
	return NewGeminiCollector(&config.Config{Clients: map[string]config.Client{
		"gemini": {Enabled: true, Paths: map[string]string{"data_dir": path}},
	}})
}

func geminiTestCollect(t *testing.T, c *GeminiCollector, dates ...string) CollectResult {
	t.Helper()
	result, err := c.Collect(context.Background(), CollectRequest{Dates: dates}, nil)
	if err != nil || result.PartialErr != nil {
		t.Fatalf("采集失败: %v，部分失败: %v", err, result.PartialErr)
	}
	return result
}

func TestGeminiG01LegacyConversation(t *testing.T) {
	root := geminiTestHome(t)
	path := filepath.Join(root, "session-2025-04-02T10-00-a3cb743b.json")
	geminiTestWrite(t, path, `{
	  "sessionId": "a3cb743b-fc1a-41af-b20b-0424aec54bc3",
	  "projectHash": "3a7bd3e2360a3d29eea436fcfb7e44c735d117c42d1c1835420b6b9942dd4f1b",
	  "startTime": "2025-04-02T10:00:00-07:00", "lastUpdated": "2025-04-04T10:00:00-07:00",
	  "summary": "  Audit the checkout flow  ", "kind": "main",
	  "directories": ["/workspace/checkout"],
	  "messages": [
	    {"id":"u1","timestamp":"2025-04-02T10:00:01-07:00","type":"user","content":"Audit the request flow"},
	    {"id":"m1","timestamp":"2025-04-02T10:00:03.123456789-07:00","type":"gemini","content":"Reading files","model":"gemini-2.5-pro","tokens":{"input":40,"output":7,"cached":3,"thoughts":4,"tool":2,"total":53}},
	    {"id":"i1","type":"info","content":"A tool has finished"},
	    {"id":"m1","timestamp":"2025-04-02T10:00:03.123456789-07:00","type":"gemini","model":"gemini-2.5-pro","tokens":{"input":50,"output":7,"cached":3,"thoughts":4,"tool":2,"total":63}},
	    {"type":"gemini","content":[{"text":"Here is the result"}],"tokens":{"input":8,"output":7,"total":15}},
	    {"id":"legacy","type":"assistant","timestamp":"invalid","tokens":{"input":2,"output":1}},
	    {"id":"shell","type":"gemini","tokens":null}
	  ]
	}`)
	c := geminiTestCollector(root)
	got := geminiTestCollect(t, c)
	if len(got.Sessions) != 1 || len(got.Messages) != 3 {
		t.Fatalf("会话数=%d 消息=%+v", len(got.Sessions), got.Messages)
	}
	s := got.Sessions[0]
	first := time.Date(2025, 4, 2, 17, 0, 3, 123456789, time.UTC)
	last := time.Date(2025, 4, 4, 17, 0, 0, 0, time.UTC)
	if s.Title != "Audit the checkout flow" || s.Directory != "/workspace/checkout" ||
		s.Project != "checkout" || s.Client != "Gemini CLI" || s.FirstTS != first.UnixMilli() || s.LastTS != last.UnixMilli() {
		t.Fatalf("会话元数据 = %+v", s)
	}
	m := got.Messages[0]
	if m.ID != s.ID+":m1" || m.Model != "gemini-2.5-pro" || m.Provider != "Google" ||
		m.Date != first.Local().Format(time.DateOnly) || m.TS != first.UnixMilli() || m.TotalTokens != 63 ||
		m.FreshInputTokens != 49 || m.InputTokens != 52 || m.OutputTokens != 7 || m.CacheReadTokens != 3 ||
		m.CacheCreateTokens != 0 || m.ReasoningTokens != 4 || m.DurationMS != 0 {
		t.Fatalf("模型请求 = %+v", m)
	}
	if m := got.Messages[1]; m.ID != s.ID+":idx:4" || m.Model != "gemini-2.5-pro" || m.TS != last.UnixMilli() {
		t.Fatalf("缺省 ID、模型与时间 = %+v", m)
	}
	if m := got.Messages[2]; m.ID != s.ID+":legacy" || m.TotalTokens != 3 || m.TS != last.UnixMilli() {
		t.Fatalf("旧版有用量的 assistant = %+v", m)
	}
	if filtered := geminiTestCollect(t, c, first.Local().Format(time.DateOnly)); !slices.Equal(filtered.Messages, got.Messages[:1]) {
		t.Fatalf("本地日期过滤得到 %+v", filtered.Messages)
	}
}

func TestGeminiG02G03G06AppendLog(t *testing.T) {
	root := geminiTestHome(t)
	path := filepath.Join(root, "checkout", "chats", "session-2026-10-02T20-00-43e9a052.jsonl")
	geminiTestWrite(t, path, `{"sessionId":"43e9a052-5d91-4d49-90af-ed1ede51bb92","projectHash":"checkout","startTime":"2026-10-02T20:00:00.010Z","kind":"main","directories":["/workspace/old"]}
{"id":"blank","type":"user","content":[{"text":"  "}]}
{"id":"u1","timestamp":"2026-10-02T20:00:01.000Z","type":"user","content":[{"text":"Find the mismatch"},{"inlineData":{"mimeType":"image/png","data":"AA=="}},{"text":"in checkout"}]}
{"id":"m1","timestamp":"2026-10-02T20:00:02.000Z","type":"gemini","content":[{"text":"I will inspect the tests"}],"model":"gemini-3-pro-preview","tokens":null}
{"id":"m1","timestamp":"2026-10-02T20:00:02.000Z","type":"gemini","content":[{"text":"I will inspect the tests"}],"model":"gemini-3-pro-preview","tokens":{"input":50,"output":10,"cached":20,"thoughts":5,"tool":7,"total":72},"toolCalls":[{"id":"tc1","name":"read_file","args":{"file_path":"checkout_test.go"},"status":"success","timestamp":"2026-10-02T20:00:02.000Z"}]}
{"$patch":{"id":"m1","toolCalls":[{"id":"tc1","result":[{"text":"test source"}]}],"tokens":{"total":999}}}
{"$rewindTo":"u1"}
{"id":"u2","timestamp":"2026-10-02T20:00:03.000Z","type":"user","content":"Try again"}
{"id":"m2","timestamp":"2026-10-02T20:00:04.000Z","type":"gemini","tokens":{"input":10,"output":3,"total":13}}
{"$set":{"messages":[{"id":"m2","timestamp":"2026-10-02T20:00:04.000Z","type":"gemini","model":"gemini-3-flash-preview","tokens":{"input":18,"output":7,"total":25}}],"summary":"Draft","directories":["/workspace/new"],"kind":"subagent"}}
{"$set":{"summary":"Checkout mismatch","lastUpdated":"2026-10-03T20:00:05.000Z"}}
{"id":"m3","type":"gemini","tokens":{"promptTokenCount":5,"candidatesTokenCount":2}}
`)
	got := geminiTestCollect(t, geminiTestCollector(root))
	if len(got.Messages) != 3 || len(got.Sessions) != 1 {
		t.Fatalf("撤回与重写后: %+v", got)
	}
	s := got.Sessions[0]
	if s.Project != "new" || s.Directory != "/workspace/new" || s.Title != "Checkout mismatch" ||
		s.LastTS != time.Date(2026, 10, 3, 20, 0, 5, 0, time.UTC).UnixMilli() {
		t.Fatalf("元数据更新错误: %+v", s)
	}
	for i, want := range []struct {
		id, model string
		total     int64
	}{{"m1", "gemini-3-pro-preview", 72}, {"m2", "gemini-3-flash-preview", 25}, {"m3", "gemini-3-flash-preview", 7}} {
		m := got.Messages[i]
		if m.ID != s.ID+":"+want.id || m.Model != want.model || m.TotalTokens != want.total || m.Project != "new" {
			t.Errorf("消息 %d = %+v，期望 %+v", i, m, want)
		}
	}
}

func TestGeminiG04G05TokenBuckets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tokens map[string]int64
		want   [6]int64 // input, fresh, output, cached, reasoning, total
	}{
		{"包含缓存", map[string]int64{"input": 100, "output": 12, "cached": 25, "thoughts": 8, "tool": 5, "total": 125}, [6]int64{105, 80, 12, 25, 8, 125}},
		{"未包含缓存", map[string]int64{"input": 75, "output": 12, "cached": 25, "thoughts": 8, "tool": 5, "total": 125}, [6]int64{105, 80, 12, 25, 8, 125}},
		{"缺失总量", map[string]int64{"prompt": 100, "candidates": 12, "cached_tokens": 25, "reasoning": 8, "tool_tokens": 5}, [6]int64{105, 80, 12, 25, 8, 125}},
		{"缺失总量且输入小于缓存", map[string]int64{"input_tokens": 10, "completion_tokens": 12, "cached_tokens": 25, "thoughts_tokens": 8, "tool_tokens": 5}, [6]int64{40, 15, 12, 25, 8, 60}},
		{"API 字段", map[string]int64{"promptTokenCount": 100, "candidatesTokenCount": 12, "cachedContentTokenCount": 25, "thoughtsTokenCount": 8, "toolUsePromptTokenCount": 5, "totalTokenCount": 125}, [6]int64{105, 80, 12, 25, 8, 125}},
		{"snake case", map[string]int64{"input_tokens": 100, "output_tokens": 12, "cached_tokens": 25, "reasoning_tokens": 8, "tool_tokens": 5, "total_tokens": 125}, [6]int64{105, 80, 12, 25, 8, 125}},
		{"仅思考和工具", map[string]int64{"thoughts": 8, "tool": 5}, [6]int64{5, 5, 0, 0, 8, 13}},
		{"总量不匹配", map[string]int64{"input": 100, "cached": 25, "total": 10}, [6]int64{125, 100, 0, 25, 0, 125}},
		{"仅总量", map[string]int64{"total": 7}, [6]int64{0, 0, 0, 0, 0, 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := geminiTokenUsage(tc.tokens)
			got := [6]int64{m.InputTokens, m.FreshInputTokens, m.OutputTokens, m.CacheReadTokens, m.ReasoningTokens, m.TotalTokens}
			if got != tc.want || m.CacheCreateTokens != 0 || m.DurationMS != 0 {
				t.Errorf("token 桶 = %v，期望 %v", got, tc.want)
			}
		})
	}
}

func TestGeminiG07ProjectFallbacks(t *testing.T) {
	root := filepath.Join(geminiTestHome(t), "tmp")
	hash := strings.Repeat("a", 64)
	projects := filepath.Join(filepath.Dir(root), "projects.json")
	geminiTestWrite(t, projects, `{"projects":{"/map/mapped":"slug","/map/ignored":"marker"}}`)
	geminiTestWrite(t, filepath.Join(root, "marker", ".project_root"), "  /workspace/from-marker\n")
	for _, tc := range []struct{ slug, file, directories string }{
		{"marker", "chats/record.json", `["/fallback/ignored"]`},
		{"slug", "session-direct.json", `["/fallback/from-session"]`},
		{"directories", "chats/session-user.json", `["/workspace/from-session","/ignored"]`},
		{hash, "chats/session-hash.json", `[]`},
	} {
		geminiTestWrite(t, filepath.Join(root, tc.slug, filepath.FromSlash(tc.file)), fmt.Sprintf(
			`{"sessionId":%q,"projectHash":%q,"directories":%s,"messages":[{"type":"gemini","id":"m","tokens":{"output":2}}]}`, tc.slug, tc.slug, tc.directories))
	}
	c := geminiTestCollector(root)
	verify := func(wants map[string][2]string) {
		t.Helper()
		got := geminiTestCollect(t, c)
		if len(got.Sessions) != len(wants) || len(got.Messages) != len(wants) {
			t.Fatalf("项目夹具结果: %+v", got)
		}
		for _, s := range got.Sessions {
			if want, ok := wants[s.ID]; !ok || [2]string{s.Directory, s.Project} != want {
				t.Errorf("项目归属: %+v，期望 %v", s, want)
			}
		}
		for _, m := range got.Messages {
			if [2]string{m.Directory, m.Project} != wants[m.SessionID] || m.Model != "unknown" {
				t.Errorf("请求归属或模型: %+v", m)
			}
		}
	}
	wants := map[string][2]string{
		"marker": {"/workspace/from-marker", "from-marker"}, "slug": {"/map/mapped", "mapped"},
		"directories": {"/workspace/from-session", "from-session"}, hash: {"", ""},
	}
	verify(wants)
	geminiTestWrite(t, projects, "{bad projects")
	wants["slug"] = [2]string{"/fallback/from-session", "from-session"}
	verify(wants)
}

func TestGeminiG08SessionFilteringAndBadLines(t *testing.T) {
	home := geminiTestHome(t)
	root := filepath.Join(home, "tmp")
	chats := filepath.Join(root, "project", "chats")
	geminiTestWrite(t, filepath.Join(chats, "logs.json"), "intentionally invalid")
	geminiTestWrite(t, filepath.Join(chats, "other.json"), " \n [1,2,3]")
	geminiTestWrite(t, filepath.Join(chats, "empty.json"), " \n")
	geminiTestWrite(t, filepath.Join(chats, "empty.jsonl"), "")
	geminiTestWrite(t, filepath.Join(chats, "data.txt"), "not a session")
	geminiTestWrite(t, filepath.Join(chats, "nested.json", "session-in-directory.json"), "must not read")
	geminiTestWrite(t, filepath.Join(root, "not-a-session.json"), "must not parse")
	geminiTestWrite(t, filepath.Join(chats, "shell.json"), `{"sessionId":"shell","messages":[{"type":"gemini","tokens":{"input":0}}]}`)
	path := filepath.Join(chats, "session-good.jsonl")
	geminiTestWrite(t, path, `{"sessionId":"good"}
{"id":"u","type":"user","content":[{"text":"`+strings.Repeat("测", 100)+`"}]}
{"id":"long","type":"gemini","tokens":{"output":3},"toolCalls":[{"id":"t","result":[{"text":"`+strings.Repeat("x", 2*1024*1024)+`"}]}]}
{"broken
{"$patch":{"id":"m","toolCalls":[{"id":"t","result":[{"text":"`+strings.Repeat("x", maxJSONLLineSize)+`"}]}]}}
{"id":"m","type":"gemini","tokens":{"output":2}}
`)
	mtime := time.Date(2026, 2, 6, 10, 15, 20, 0, time.UTC)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(home, "tmp-backup", "chats", "session-outside.json")
	geminiTestWrite(t, outside, `{"sessionId":"outside","messages":[{"type":"gemini","tokens":{"input":50}}]}`)
	if runtime.GOOS != "windows" {
		for link, target := range map[string]string{
			filepath.Join(chats, "session-escape.json"):     outside,
			filepath.Join(root, "outside-project"):          filepath.Dir(filepath.Dir(outside)),
			filepath.Join(root, "linked-chats", "chats"):    filepath.Dir(outside),
			filepath.Join(root, "project", ".project_root"): outside,
		} {
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := geminiTestCollect(t, geminiTestCollector(root))
	if len(got.Messages) != 2 || len(got.Sessions) != 1 || got.Messages[0].ID != "good:long" ||
		got.Messages[0].TotalTokens != 3 || got.Messages[1].ID != "good:m" || got.Messages[1].TS != mtime.UnixMilli() || got.Sessions[0].Title != strings.Repeat("测", 80) ||
		got.Sessions[0].Directory != "" {
		t.Fatalf("文件过滤或 mtime／标题兜底: %+v", got)
	}
	if len(got.FileStatuses) != 5 {
		t.Fatalf("只有 5 个文件应进入解析: %+v", got.FileStatuses)
	}
	for _, status := range got.FileStatuses {
		if filepath.Base(status.Path) == "session-good.jsonl" &&
			(status.BadLines != 1 || status.FirstBadLine != 4 || status.OversizedLines != 1 || status.FullyParsed()) {
			t.Fatalf("坏行或超限状态: %+v", status)
		}
	}
}

func TestGeminiG09CollectorHomePrecedence(t *testing.T) {
	home := geminiTestHome(t)
	cliHome := t.TempDir()
	explicit := t.TempDir()
	defaultRoot := filepath.Join(home, ".gemini", "tmp")
	envRoot := filepath.Join(cliHome, ".gemini", "tmp")
	fallback := filepath.Join(cliHome, "tmp")
	write := func(root, id string) {
		geminiTestWrite(t, filepath.Join(root, "session-2026-10-02-a.json"), fmt.Sprintf(
			`{"sessionId":%q,"startTime":"2026-10-02T00:00:00Z","messages":[{"id":"r","type":"gemini","tokens":{"total":2}}]}`, id))
	}
	verify := func(path, id string) {
		t.Helper()
		got := geminiTestCollect(t, geminiTestCollector(path))
		wantTS := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC).UnixMilli()
		if len(got.Messages) != 1 || got.Messages[0].SessionID != id || got.Messages[0].TS != wantTS {
			t.Errorf("路径 %q 得到 %+v，期望会话 %s", path, got.Messages, id)
		}
	}
	write(defaultRoot, "default")
	verify("~/.gemini/tmp", "default")
	write(fallback, "fallback")
	t.Setenv("GEMINI_CLI_HOME", cliHome)
	verify("~/.gemini/tmp", "fallback")
	write(envRoot, "env")
	verify("", "env")
	verify(defaultRoot, "env")
	write(explicit, "explicit")
	verify(explicit, "explicit")
}

func TestGeminiG10CacheHitAndInvalidation(t *testing.T) {
	root := filepath.Join(geminiTestHome(t), "tmp")
	requireFileIdentity(t)
	snapshot := fsident.SnapshotOfFile
	snapshots := 0
	fsident.SnapshotOfFile = func(path string) model.FileSnapshot {
		snapshots++
		return snapshot(path)
	}
	t.Cleanup(func() { fsident.SnapshotOfFile = snapshot })

	path := filepath.Join(root, "checkout", "chats", "session-2026-10-02.jsonl")
	content := `{"sessionId":"cache","startTime":"2026-10-02T00:00:00Z"}
{"id":"m1","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":13,"output":2}}
`
	geminiTestWrite(t, path, content)
	c := geminiTestCollector(root)
	first := geminiTestCollect(t, c)
	if snapshots != 2 || len(first.Messages) != 1 || first.Messages[0].TotalTokens != 15 {
		t.Fatalf("首次应读取文件，快照数=%d 消息=%+v", snapshots, first.Messages)
	}
	snapshots = 0
	second := geminiTestCollect(t, c)
	if snapshots != 1 || !slices.Equal(second.Messages, first.Messages) {
		t.Fatalf("未变文件应命中且返回原结果，快照数=%d 消息=%+v", snapshots, second.Messages)
	}
	snapshots = 0
	geminiTestWrite(t, filepath.Join(root, "checkout", ".project_root"), "/workspace/relocated\n")
	withProject := geminiTestCollect(t, c)
	if snapshots != 1 || len(withProject.Messages) != 1 || withProject.Messages[0].Project != "relocated" {
		t.Fatalf("外部元数据变化应保留会话缓存，快照数=%d 消息=%+v", snapshots, withProject.Messages)
	}
	snapshots = 0
	geminiTestWrite(t, path, content+`{"$set":{"summary":"Updated plan"}}
{"id":"m2","type":"gemini","tokens":{"input":32,"output":3}}
`)
	updated := geminiTestCollect(t, c)
	if snapshots != 2 || len(updated.Messages) != 2 || updated.Sessions[0].Title != "Updated plan" ||
		updated.Messages[1].TotalTokens != 35 || updated.Messages[1].Model != "gemini-2.5-flash" {
		t.Fatalf("变更应失效重读，快照数=%d 结果=%+v", snapshots, updated)
	}
}
