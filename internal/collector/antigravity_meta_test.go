package collector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// agyMTSummariesSchema 含全部列的会话摘要库建表语句，对齐本机数据形态。
const agyMTSummariesSchema = `CREATE TABLE conversation_summaries (
  conversation_id text, title text NOT NULL DEFAULT "", preview text NOT NULL DEFAULT "",
  step_count integer NOT NULL DEFAULT 0, last_modified_time datetime NOT NULL, workspace_uris text NOT NULL,
  status text NOT NULL DEFAULT "", source text NOT NULL DEFAULT "", project_id text NOT NULL DEFAULT "",
  agent_name text NOT NULL DEFAULT "", parent_conversation_id text NOT NULL DEFAULT "",
  nesting_depth integer NOT NULL DEFAULT 0, last_user_input_time datetime NOT NULL)`

// agyMTCreateSummariesDB 在 path 建会话摘要库；withPreview 为 false 时模拟
// 缺 preview 列的旧版形态。
func agyMTCreateSummariesDB(t *testing.T, path string, withPreview bool) *sql.DB {
	t.Helper()
	schema := agyMTSummariesSchema
	if !withPreview {
		schema = strings.Replace(schema, `preview text NOT NULL DEFAULT "",`, ``, 1)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// agyMTSummaryRow 一行会话摘要的测试字段。
type agyMTSummaryRow struct {
	ID, Title, Preview, WorkspaceURIs, ProjectID, AgentName, ParentID string
	NestingDepth                                                      int
}

// agyMTInsertSummary 插入一行摘要；withPreview 决定是否提供 preview 列。
func agyMTInsertSummary(t *testing.T, db *sql.DB, withPreview bool, row agyMTSummaryRow) {
	t.Helper()
	var err error
	if withPreview {
		_, err = db.Exec(
			`INSERT INTO conversation_summaries
			 (conversation_id, title, preview, workspace_uris, project_id, agent_name, parent_conversation_id, nesting_depth, last_modified_time, last_user_input_time)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
			row.ID, row.Title, row.Preview, row.WorkspaceURIs, row.ProjectID, row.AgentName, row.ParentID, row.NestingDepth)
	} else {
		_, err = db.Exec(
			`INSERT INTO conversation_summaries
			 (conversation_id, title, workspace_uris, project_id, agent_name, parent_conversation_id, nesting_depth, last_modified_time, last_user_input_time)
			 VALUES (?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
			row.ID, row.Title, row.WorkspaceURIs, row.ProjectID, row.AgentName, row.ParentID, row.NestingDepth)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// agyMTWriteFile 建出父目录后写入文件。
func agyMTWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// agyMTSubagentJSON 构造一份子代理描述符 json 文本。
func agyMTSubagentJSON(conversationID, typeName, role string) string {
	return fmt.Sprintf(
		`{"conversationId":%q,"subagentDescriptor":{"typeName":%q,"role":%q},"state":"SUBAGENT_STATE_ALIVE","spawnStepIndex":4}`,
		conversationID, typeName, role)
}

// agyMTProjectJSON 构造一份含 gitFolder 的项目定义 json 文本。
func agyMTProjectJSON(id, folderURI string) string {
	return fmt.Sprintf(
		`{"id":%q,"name":"proj-%s","projectResources":{"resources":[{"gitFolder":{"folderUri":%q,"defaultBranch":"main"}}]}}`,
		id, id, folderURI)
}

func TestAntigravityMetaLoadSummariesReadsMainAndSubagentRows(t *testing.T) {
	root := t.TempDir()
	db := agyMTCreateSummariesDB(t, filepath.Join(root, "conversation_summaries.db"), true)
	agyMTInsertSummary(t, db, true, agyMTSummaryRow{
		ID:            "c5f00001",
		Title:         "Token Test Archival Session",
		Preview:       "帮我看看 token 用量",
		WorkspaceURIs: `["file:///Users/x/proj"]`,
		ProjectID:     "outside-of-project",
	})
	agyMTInsertSummary(t, db, true, agyMTSummaryRow{
		ID: "4d6c2ab4", AgentName: "self", ParentID: "d65f0000", NestingDepth: 1,
	})

	got, _, err := loadAgySummaries(context.Background(), root, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("应读到 2 行，实际 %d: %v", len(got), got)
	}
	main := got["c5f00001"]
	if main.Title != "Token Test Archival Session" || main.Preview != "帮我看看 token 用量" ||
		main.WorkspaceURIs != `["file:///Users/x/proj"]` || main.ProjectID != "outside-of-project" {
		t.Fatalf("主会话行字段不符: %+v", main)
	}
	sub := got["4d6c2ab4"]
	if sub.ParentConversationID != "d65f0000" || sub.NestingDepth != 1 || sub.AgentName != "self" {
		t.Fatalf("子代理行字段不符: %+v", sub)
	}
}

func TestAntigravityMetaLoadSummariesFallsBackWithoutPreviewColumn(t *testing.T) {
	root := t.TempDir()
	db := agyMTCreateSummariesDB(t, filepath.Join(root, "conversation_summaries.db"), false)
	agyMTInsertSummary(t, db, false, agyMTSummaryRow{ID: "legacy1", Title: "旧版会话"})

	got, _, err := loadAgySummaries(context.Background(), root, time.Millisecond)
	if err != nil {
		t.Fatalf("缺 preview 列应回退成功，实际 err=%v", err)
	}
	row, ok := got["legacy1"]
	if !ok {
		t.Fatalf("应读到 legacy1 行: %v", got)
	}
	if row.Title != "旧版会话" || row.Preview != "" {
		t.Fatalf("回退行字段不符: %+v", row)
	}
}

func TestAntigravityMetaLoadSummariesMissingFileIsNotAnError(t *testing.T) {
	got, _, err := loadAgySummaries(context.Background(), filepath.Join(t.TempDir(), "no-such-root"), time.Millisecond)
	if err != nil {
		t.Fatalf("摘要库文件不存在是常态，不应报错: %v", err)
	}
	if got != nil {
		t.Fatalf("文件不存在应返回 nil map，实际 %v", got)
	}
}

func TestAntigravityMetaLoadSummariesGarbageFileFails(t *testing.T) {
	root := t.TempDir()
	agyMTWriteFile(t, filepath.Join(root, "conversation_summaries.db"),
		"definitely not a sqlite database at all 0123456789")
	if _, _, err := loadAgySummaries(context.Background(), root, time.Millisecond); err == nil {
		t.Fatal("垃圾字节文件应返回 error")
	}
}

func TestAntigravityMetaLoadSummariesCanceledContextFails(t *testing.T) {
	root := t.TempDir()
	db := agyMTCreateSummariesDB(t, filepath.Join(root, "conversation_summaries.db"), true)
	agyMTInsertSummary(t, db, true, agyMTSummaryRow{ID: "c1"})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := loadAgySummaries(ctx, root, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 已取消应返回 context.Canceled，实际 err=%v", err)
	}
}

func TestAntigravityMetaAnnotationTitle(t *testing.T) {
	root := t.TempDir()

	// 实测全文形态：字段以两个空格分隔，单行，含嵌套消息字段。
	agyMTWriteFile(t, filepath.Join(root, "annotations", "c5f.pbtxt"),
		`title:"Token Test Archival Session"  archived:true  archival_status_timestamp:{seconds:1795774573  nanos:165859000}  last_user_view_time:{seconds:1795774573  nanos:202000000}`)
	got, err := agyAnnotationTitle(root, "c5f")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Token Test Archival Session" {
		t.Fatalf("got %q, want %q", got, "Token Test Archival Session")
	}

	// 转义解码：\" \\ \n 八进制 \101 十六进制 \x42。
	agyMTWriteFile(t, filepath.Join(root, "annotations", "esc.pbtxt"),
		`title:"line1\nline2 \"q\" \\ tail \101\x42"`)
	got, err = agyAnnotationTitle(root, "esc")
	if err != nil {
		t.Fatal(err)
	}
	if want := "line1\nline2 \"q\" \\ tail AB"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// 无 title 的文件 → "" 且不报错。
	agyMTWriteFile(t, filepath.Join(root, "annotations", "notitle.pbtxt"),
		"archived:true\nlast_user_view_time:{seconds:1  nanos:2}\nsource:\"cli\"")
	got, err = agyAnnotationTitle(root, "notitle")
	if err != nil {
		t.Fatalf("无 title 不应报错: %v", err)
	}
	if got != "" {
		t.Fatalf("无 title 应返回空串，got %q", got)
	}

	// 文件不存在 → "" 且 err=nil。
	got, err = agyAnnotationTitle(root, "missing")
	if err != nil {
		t.Fatalf("文件不存在不应报错: %v", err)
	}
	if got != "" {
		t.Fatalf("文件不存在应返回空串，got %q", got)
	}

	// 未闭合的 title 引号 → error。
	agyMTWriteFile(t, filepath.Join(root, "annotations", "broken.pbtxt"), `title:"unterminated`)
	if _, err = agyAnnotationTitle(root, "broken"); err == nil {
		t.Fatal("未闭合的 title 引号应返回 error")
	}
}

func TestAntigravityMetaLoadSubagents(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "brain")
	agyMTWriteFile(t, filepath.Join(base, "p1", ".system_generated", "subagents", "a1.json"),
		agyMTSubagentJSON("conv-a1", "self", "Test Subagent"))
	agyMTWriteFile(t, filepath.Join(base, "p1", ".system_generated", "subagents", "a2.json"),
		agyMTSubagentJSON("conv-a2", "reviewer", ""))
	agyMTWriteFile(t, filepath.Join(base, "p2", ".system_generated", "subagents", "b1.json"),
		agyMTSubagentJSON("conv-b1", "self", "Second Parent"))
	agyMTWriteFile(t, filepath.Join(base, "p2", ".system_generated", "subagents", "broken.json"),
		"{not json")

	got, warnings := loadAgySubagents(root)
	if len(got) != 3 {
		t.Fatalf("应读到 3 个描述符，实际 %d: %v", len(got), got)
	}
	a1 := got["a1"]
	if a1.ParentID != "p1" || a1.ConversationID != "conv-a1" || a1.TypeName != "self" ||
		a1.Role != "Test Subagent" || a1.SpawnStepIndex != 4 {
		t.Fatalf("a1 描述符不符: %+v", a1)
	}
	if got["a2"].ParentID != "p1" || got["a2"].TypeName != "reviewer" {
		t.Fatalf("a2 描述符不符: %+v", got["a2"])
	}
	if got["b1"].ParentID != "p2" || got["b1"].Role != "Second Parent" {
		t.Fatalf("b1 描述符不符: %+v", got["b1"])
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "broken.json") {
		t.Fatalf("应有且仅有含 broken.json 路径的 warning: %v", warnings)
	}
}

func TestAntigravityMetaLoadSubagentsMissingBrain(t *testing.T) {
	got, warnings := loadAgySubagents(t.TempDir())
	if len(got) != 0 {
		t.Fatalf("brain 不存在应返回空 map，实际 %v", got)
	}
	if len(warnings) != 0 {
		t.Fatalf("brain 不存在不应有 warning，实际 %v", warnings)
	}
}

// 会话目录本身是软链时仍要能读到其子代理描述符（与 brain 枚举对会话目录
// 的口径一致）。
func TestAntigravityMetaLoadSubagentsSymlinkedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows 创建软链需要特权")
	}
	root := t.TempDir()
	real := filepath.Join(root, "real-parent")
	agyMTWriteFile(t, filepath.Join(real, ".system_generated", "subagents", "s1.json"),
		agyMTSubagentJSON("conv-s1", "self", "Linked"))
	if err := os.MkdirAll(filepath.Join(root, "brain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(root, "brain", "linked-parent")); err != nil {
		t.Skipf("无法创建软链: %v", err)
	}

	got, warnings := loadAgySubagents(root)
	if got["s1"].ParentID != "linked-parent" || got["s1"].Role != "Linked" {
		t.Fatalf("软链父目录下的描述符应被读到: %+v", got)
	}
	if len(warnings) != 0 {
		t.Fatalf("不应有 warning: %v", warnings)
	}
}

func TestAntigravityMetaLoadProjectDirs(t *testing.T) {
	gemini := t.TempDir()
	agyMTWriteFile(t, filepath.Join(gemini, "projects", "p1.json"), agyMTProjectJSON("uuid-1", "file:///tmp/projA"))
	agyMTWriteFile(t, filepath.Join(gemini, "projects", "sidecar.json"),
		`{"id":"uuid-side","name":"swarm/swarm_board","projectResources":{}}`)
	agyMTWriteFile(t, filepath.Join(gemini, "projects", "nores.json"),
		`{"id":"uuid-nores","name":"x","projectResources":{"resources":[{"other":1}]}}`)
	agyMTWriteFile(t, filepath.Join(gemini, "projects", "broken.json"), "{oops")

	got, warnings := loadAgyProjectDirs(gemini)
	if got["uuid-1"] != filepath.Clean("/tmp/projA") {
		t.Fatalf("uuid-1 应映射到 /tmp/projA，实际 %v", got)
	}
	if len(got) != 1 {
		t.Fatalf("sidecar 与无 gitFolder 项目不得进 map，实际 %v", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "broken.json") {
		t.Fatalf("应有且仅有含 broken.json 路径的 warning: %v", warnings)
	}
}

func TestAntigravityMetaLoadProjectDirsMissingDir(t *testing.T) {
	got, warnings := loadAgyProjectDirs(filepath.Join(t.TempDir(), "no-config"))
	if len(got) != 0 {
		t.Fatalf("目录不存在应返回空 map，实际 %v", got)
	}
	if len(warnings) != 0 {
		t.Fatalf("目录不存在不应有 warning，实际 %v", warnings)
	}
}

func TestAntigravityMetaFileURIToPath(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"POSIX URI", "file:///Users/x/proj", filepath.Clean("/Users/x/proj")},
		{"Windows 盘符", "file:///C:/Users/x", `C:\Users\x`},
		{"百分号解码", "file:///a%20b/c", filepath.Clean("/a b/c")},
	} {
		got, ok := agyFileURIToPath(tc.raw)
		if !ok || got != tc.want {
			t.Fatalf("%s: got (%q, %v), want (%q, true)", tc.name, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"https://x", "file://host/share", ""} {
		if got, ok := agyFileURIToPath(bad); ok {
			t.Fatalf("%q 应解析失败，got %q", bad, got)
		}
	}
}

func TestAntigravityMetaWorkspaceFromURIs(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"JSON 数组", `["file:///a/b"]`, filepath.Clean("/a/b")},
		{"空串", "", ""},
		{"跳过非法项取首个 file URI", `["https://x","file:///c/d"]`, filepath.Clean("/c/d")},
		{"非 JSON", "not json", ""},
	} {
		if got := agyWorkspaceFromURIs(tc.raw); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestAntigravityMetaInheritDirectory(t *testing.T) {
	// 自身空、父有 → 直接继承父目录。
	got := agyInheritDirectory("c",
		func(string) string { return "P" },
		func(id string) string {
			if id == "P" {
				return "/P"
			}
			return ""
		})
	if got != "/P" {
		t.Fatalf("应继承父目录，got %q", got)
	}

	// 祖父才有 → 逐级向上命中祖父目录。
	parents := map[string]string{"c": "P", "P": "G"}
	dirs := map[string]string{"G": "/G"}
	got = agyInheritDirectory("c",
		func(id string) string { return parents[id] },
		func(id string) string { return dirs[id] })
	if got != "/G" {
		t.Fatalf("应继承祖父目录，got %q", got)
	}

	// 环（a→b→a）且都空 → 返回空且不死循环。
	ring := map[string]string{"a": "b", "b": "a"}
	got = agyInheritDirectory("a",
		func(id string) string { return ring[id] },
		func(string) string { return "" })
	if got != "" {
		t.Fatalf("环且都空应返回空串，got %q", got)
	}

	// 恰好 16 跳可达 → 命中；17 跳 → 停止返回空。
	chain := map[string]string{"c": "p1"}
	for i := 1; i < 17; i++ {
		chain[fmt.Sprintf("p%d", i)] = fmt.Sprintf("p%d", i+1)
	}
	deepDirs := map[string]string{"p16": "/deep"}
	got = agyInheritDirectory("c",
		func(id string) string { return chain[id] },
		func(id string) string { return deepDirs[id] })
	if got != "/deep" {
		t.Fatalf("16 跳内应可继承，got %q", got)
	}
	got = agyInheritDirectory("c",
		func(id string) string { return chain[id] },
		func(id string) string {
			if id == "p17" {
				return "/beyond"
			}
			return ""
		})
	if got != "" {
		t.Fatalf("超过 16 跳应返回空串，got %q", got)
	}
}

func TestAntigravityMetaParentID(t *testing.T) {
	sub := agySubagentDescriptor{ParentID: "descriptor-parent"}
	if got := agyMetaParentID(agySummary{ParentConversationID: "summary-parent"}, sub); got != "summary-parent" {
		t.Fatalf("应优先采用摘要里的父会话，实际 %q", got)
	}
	if got := agyMetaParentID(agySummary{}, sub); got != "descriptor-parent" {
		t.Fatalf("摘要没有父关系时应回退描述符，实际 %q", got)
	}
}

func TestAntigravityMetaSelfDirectory(t *testing.T) {
	projectPath, workspacePath := filepath.Clean("/tmp/projA"), filepath.Clean("/tmp/projB")
	dirs := map[string]string{"pid": projectPath, "outside-of-project": "/must/not/be/consulted"}
	for _, tc := range []struct {
		summary agySummary
		want    string
	}{
		{summary: agySummary{ProjectID: "pid"}, want: projectPath},
		{summary: agySummary{ProjectID: "pid", WorkspaceURIs: `["file:///tmp/projB"]`}, want: workspacePath},
		{summary: agySummary{ProjectID: "outside-of-project"}},
	} {
		if got := agyMetaSelfDirectory(tc.summary, dirs); got != tc.want {
			t.Errorf("工作区目录 = %q，期望 %q，摘要 %+v", got, tc.want, tc.summary)
		}
	}
}

func TestAntigravityMetaTitleChain(t *testing.T) {
	for _, tc := range []struct {
		summary                  agySummary
		sub                      agySubagentDescriptor
		isSubagent               bool
		annotation, prompt, want string
	}{
		{summary: agySummary{Title: "Summary Title"}, annotation: "User Renamed", want: "User Renamed"},
		{sub: agySubagentDescriptor{Role: "Role", TypeName: "Type"}, isSubagent: true, want: "Role"},
		{sub: agySubagentDescriptor{TypeName: "Type"}, isSubagent: true, want: "Type"},
		{summary: agySummary{AgentName: "Agent"}, isSubagent: true, want: "Agent"},
		{summary: agySummary{Preview: "帮我查一下\n用量明细"}, want: "帮我查一下 用量明细"},
		{prompt: "First Prompt Fallback", want: "First Prompt Fallback"},
		{},
	} {
		if got := agyMetaResolveTitle(tc.summary, tc.sub, tc.isSubagent, tc.annotation, tc.prompt); got != tc.want {
			t.Errorf("标题 = %q，期望 %q，输入 %+v", got, tc.want, tc)
		}
	}
}

// 用例：通用字段访问器区分字符串、消息（花括号与尖括号）与标量，嵌套消息内
// 的字段不冒充顶层；访问者返回 false 即停止；未闭合字符串报错。
func TestAntigravityMetaWalkFields(t *testing.T) {
	type field struct {
		name, value, body string
		isString          bool
	}
	walk := func(text, stopAt string) ([]field, error) {
		var got []field
		err := agyMetaWalkFields(text, func(name, value string, isString bool, body string) bool {
			got = append(got, field{name, value, body, isString})
			return name != stopAt
		})
		return got, err
	}
	text := `a:"one" b:{ x:"in-b" c:< y:"in-c" > } d:true e:123 f:'single'`
	got, err := walk(text, "")
	if err != nil {
		t.Fatalf("应遍历成功: %v", err)
	}
	want := []field{
		{"a", "one", "", true},
		{"b", "", ` x:"in-b" c:< y:"in-c" > `, false},
		{"d", "true", "", false},
		{"e", "123", "", false},
		{"f", "single", "", true},
	}
	if len(got) != len(want) {
		t.Fatalf("顶层字段数 = %d，期望 %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("字段[%d] = %+v，期望 %+v", i, got[i], want[i])
		}
	}
	if got, err = walk(text, "b"); err != nil || len(got) != 2 {
		t.Fatalf("访问者返回 false 后应停止: fields=%+v err=%v", got, err)
	}
	if _, err = walk(`a:"unterminated`, ""); err == nil {
		t.Fatal("字符串未闭合应报错")
	}
}

// 用例：父会话注解的侧边提问级联按真实字段形态解析——字段顺序、嵌套消息、
// map 条目都不影响结果；同文件的 title 字段不受侧问字段干扰。
func TestAntigravityMetaParseSideQuestions(t *testing.T) {
	const realShape = `title:"Review M1 Token Usage Code"  last_user_view_time:{seconds:1796028593  nanos:892000000}  side_question_cascade_ids:"ea62ec18-b254-46da-86c3-ede681a6de38"  side_question_titles:{key:"ea62ec18-b254-46da-86c3-ede681a6de38"  value:"Hydrogen Model Selection Guide"}  plan_execute:true`
	got, err := agyMetaParseSideQuestions(realShape)
	if err != nil {
		t.Fatalf("真实形态应解析成功: %v", err)
	}
	want := []agySideQuestion{{ID: "ea62ec18-b254-46da-86c3-ede681a6de38", Title: "Hydrogen Model Selection Guide"}}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("侧问解析 = %+v，期望 %+v", got, want)
	}
	if title, err := agyMetaParseAnnotationTitle(realShape); err != nil || title != "Review M1 Token Usage Code" {
		t.Fatalf("侧问字段不应干扰标题解析: title=%q err=%v", title, err)
	}

	t.Run("多个侧问、乱序与尖括号形态的标题表", func(t *testing.T) {
		got, err := agyMetaParseSideQuestions(
			`side_question_titles:{value:"Second"  key:"id-b"} ` +
				`side_question_cascade_ids:"id-a" ` +
				`side_question_cascade_ids:" id-b " ` +
				`side_question_titles:<key:"id-a"  value:"\"First \"Quoted\""> ` +
				`side_question_cascade_ids:"id-c"`)
		if err != nil {
			t.Fatalf("应解析成功: %v", err)
		}
		want := []agySideQuestion{
			{ID: "id-a", Title: `"First "Quoted"`},
			{ID: "id-b", Title: "Second"},
			{ID: "id-c"},
		}
		if len(got) != len(want) {
			t.Fatalf("侧问数 = %d，期望 %d: %+v", len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("侧问[%d] = %+v，期望 %+v", i, got[i], want[i])
			}
		}
	})

	t.Run("只在标题表出现的ID不建关系", func(t *testing.T) {
		got, err := agyMetaParseSideQuestions(`side_question_titles:{key:"id-z"  value:"Only In Map"}`)
		if err != nil || len(got) != 0 {
			t.Fatalf("不应建关系: got=%+v err=%v", got, err)
		}
	})

	t.Run("无侧问字段", func(t *testing.T) {
		got, err := agyMetaParseSideQuestions("title:\"Plain\"\nplan_execute:true\n")
		if err != nil || len(got) != 0 {
			t.Fatalf("不应有侧问: got=%+v err=%v", got, err)
		}
	})

	t.Run("嵌套消息内的同名字段不算顶层", func(t *testing.T) {
		got, err := agyMetaParseSideQuestions(`wrapper:{side_question_cascade_ids:"inner"}`)
		if err != nil || len(got) != 0 {
			t.Fatalf("嵌套字段不应被当作顶层: got=%+v err=%v", got, err)
		}
	})

	t.Run("未闭合字符串报错", func(t *testing.T) {
		for _, text := range []string{
			`side_question_cascade_ids:"never closed`,
			`side_question_titles:{key:"k"  value:"never closed}`,
		} {
			if _, err := agyMetaParseSideQuestions(text); err == nil {
				t.Fatalf("字符串未闭合应报错: %q", text)
			}
		}
	})
}

// 用例：侧边提问加载以注解文件名为父会话；annotations 目录不存在静默；损坏的
// 注解告警但不影响其他注解；自指 ID、非 pbtxt 文件与同名目录跳过。
func TestAntigravityMetaLoadSideQuestions(t *testing.T) {
	root := t.TempDir()
	got, warnings := loadAgySideQuestions(root)
	if len(got) != 0 || len(warnings) != 0 {
		t.Fatalf("无 annotations 目录应静默返回空: got=%+v warnings=%v", got, warnings)
	}
	agyFXSeedAnnotationRaw(t, root, "parent-1",
		`title:"P1" side_question_cascade_ids:"q1" side_question_titles:{key:"q1"  value:"Q One"} side_question_cascade_ids:"q2"`)
	agyFXSeedAnnotationRaw(t, root, "parent-2", `side_question_cascade_ids:"q3" side_question_cascade_ids:"parent-2"`)
	agyFXSeedAnnotationRaw(t, root, "parent-3", `side_question_cascade_ids:"q4" side_question_titles:{key:"q4"  value:"never closed`)
	agyFXSeedAnnotationRaw(t, root, "parent-4", `side_question_cascade_ids:"q5"`)
	if err := os.Remove(filepath.Join(root, "annotations", "parent-4.pbtxt")); err != nil {
		t.Fatal(err)
	}
	agyMTWriteFile(t, filepath.Join(root, "annotations", "notes.txt"), `side_question_cascade_ids:"q9"`)
	if err := os.Mkdir(filepath.Join(root, "annotations", "dir.pbtxt"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, warnings = loadAgySideQuestions(root)
	want := map[string]agySubagentDescriptor{
		"q1": {ConversationID: "q1", ParentID: "parent-1", SideQuestionTitle: "Q One"},
		"q2": {ConversationID: "q2", ParentID: "parent-1"},
		"q3": {ConversationID: "q3", ParentID: "parent-2"},
	}
	if len(got) != len(want) {
		t.Fatalf("侧问表 = %+v，期望 %+v", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Fatalf("侧问 %s = %+v，期望 %+v", id, got[id], w)
		}
	}
	if len(warnings) != 1 {
		t.Fatalf("损坏注解应恰好产生 1 条告警（已删除的注解静默）: %v", warnings)
	}
}

// 用例：conversation_parents 表不存在视为无此来源；任一列为 NULL、为空或自指
// 的行跳过，两端空白被裁剪。
func TestAntigravityMetaScanParents(t *testing.T) {
	db := agyMTCreateSummariesDB(t, filepath.Join(t.TempDir(), "summaries.db"), true)
	got, err := agyMetaScanParents(context.Background(), db)
	if err != nil || got != nil {
		t.Fatalf("表不存在应返回 (nil, nil): got=%v err=%v", got, err)
	}
	if _, err := db.Exec(`CREATE TABLE conversation_parents (conversation_id text, parent_id text);
INSERT INTO conversation_parents VALUES ('c1', 'p1'), ('c2', NULL), (NULL, 'p2'), ('c3', ''), ('c4', 'c4'), (' c5 ', ' p5 ')`); err != nil {
		t.Fatal(err)
	}
	got, err = agyMetaScanParents(context.Background(), db)
	if err != nil {
		t.Fatalf("应读取成功: %v", err)
	}
	want := map[string]string{"c1": "p1", "c5": "p5"}
	if len(got) != len(want) || got["c1"] != "p1" || got["c5"] != "p5" {
		t.Fatalf("父关系表 = %v，期望 %v", got, want)
	}
}

// 用例：摘要加载把 conversation_parents 并入结果——行内 parent_conversation_id
// 优先、为空时回填、没有摘要行的会话得到仅含父关系的条目；旧版库无该表时
// 无告警；该表结构异常时只告警、不影响摘要行。
func TestAntigravityMetaSummariesMergeParents(t *testing.T) {
	root := t.TempDir()
	db := agyMTCreateSummariesDB(t, filepath.Join(root, "conversation_summaries.db"), true)
	agyMTInsertSummary(t, db, true, agyMTSummaryRow{ID: "inline", ParentID: "p-inline"})
	agyMTInsertSummary(t, db, true, agyMTSummaryRow{ID: "backfill"})
	agyMTInsertSummary(t, db, true, agyMTSummaryRow{ID: "orphan"})
	agyFXSeedSummaryParents(t, root,
		[2]string{"inline", "p-table"}, [2]string{"backfill", "p-table"}, [2]string{"side-only", "p-table"})

	got, warnings, err := loadAgySummaries(context.Background(), root, time.Millisecond)
	if err != nil {
		t.Fatalf("加载应成功: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("不应有告警: %v", warnings)
	}
	if len(got) != 4 {
		t.Fatalf("条目数 = %d，期望 4: %+v", len(got), got)
	}
	if p := got["inline"].ParentConversationID; p != "p-inline" {
		t.Fatalf("行内父关系应优先: %q", p)
	}
	if p := got["backfill"].ParentConversationID; p != "p-table" {
		t.Fatalf("行内为空时应由 conversation_parents 回填: %q", p)
	}
	if p := got["orphan"].ParentConversationID; p != "" {
		t.Fatalf("两处都无父关系的会话不应有父: %q", p)
	}
	if s := got["side-only"]; s != (agySummary{ConversationID: "side-only", ParentConversationID: "p-table"}) {
		t.Fatalf("无摘要行的会话应得到仅含父关系的条目: %+v", s)
	}

	t.Run("旧版库无该表", func(t *testing.T) {
		legacy := t.TempDir()
		agyFXSeedSummaries(t, legacy, []agyMTSummaryRow{{ID: "only"}})
		got, warnings, err := loadAgySummaries(context.Background(), legacy, time.Millisecond)
		if err != nil || len(warnings) != 0 || len(got) != 1 {
			t.Fatalf("无 conversation_parents 表应静默: got=%+v warnings=%v err=%v", got, warnings, err)
		}
	})

	t.Run("该表结构异常只告警", func(t *testing.T) {
		broken := t.TempDir()
		agyFXSeedSummaries(t, broken, []agyMTSummaryRow{{ID: "kept"}})
		ldb := agyMTCreateSummariesDB(t, filepath.Join(broken, "unused.db"), true)
		_ = ldb
		other, err := sql.Open("sqlite", sqliteTestURI(t, filepath.Join(broken, "conversation_summaries.db")))
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if _, err := other.Exec(`CREATE TABLE conversation_parents (child text, parent text)`); err != nil {
			t.Fatal(err)
		}
		got, warnings, err := loadAgySummaries(context.Background(), broken, time.Millisecond)
		if err != nil {
			t.Fatalf("结构异常不应使摘要加载失败: %v", err)
		}
		if len(warnings) != 1 {
			t.Fatalf("结构异常应恰好产生 1 条告警: %v", warnings)
		}
		if len(got) != 1 || got["kept"].ConversationID != "kept" {
			t.Fatalf("摘要行应完整保留: %+v", got)
		}
	})
}

// 用例：侧边提问标题只对派生会话生效且优先于摘要标题，自身注解的重命名仍
// 最优先；侧问没有标题时按既有链回退。
func TestAntigravityMetaSideQuestionTitle(t *testing.T) {
	for _, tc := range []struct {
		isSubagent                                        bool
		sideTitle, summaryTitle, annotation, prompt, want string
	}{
		{isSubagent: true, sideTitle: "Hydrogen Guide", summaryTitle: "Auto Summary Title", want: "Hydrogen Guide"},
		{isSubagent: true, prompt: "First Prompt Fallback", want: "First Prompt Fallback"},
		{isSubagent: true, sideTitle: "Hydrogen Guide", annotation: "User Renamed", want: "User Renamed"},
		{sideTitle: "Must Not Apply"},
	} {
		summary := agySummary{Title: tc.summaryTitle}
		sub := agySubagentDescriptor{SideQuestionTitle: tc.sideTitle}
		if got := agyMetaResolveTitle(summary, sub, tc.isSubagent, tc.annotation, tc.prompt); got != tc.want {
			t.Errorf("侧问标题 = %q，期望 %q，输入 %+v", got, tc.want, tc)
		}
	}
}

// 用例：摘要列出现 NULL 时整表读取不失败并回填零值，同库非 NULL 行照常读出，
// conversation_id 为 NULL 的行仍按空串跳过。扩展列集（带 preview 列）与旧版
// 基础列集（无 preview 列，走回退查询）各验一遍。
func TestAntigravityMetaScanSummariesToleratesNullColumns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withPreview bool
	}{
		{"扩展列集", true},
		{"基础列集", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// 宽松建表（不带 NOT NULL），允许各列出现 NULL；基础列集去掉了
			// preview 列，触发旧版回退查询。
			schema := `CREATE TABLE conversation_summaries (conversation_id text, title text, preview text, workspace_uris text, project_id text, agent_name text, parent_conversation_id text, nesting_depth integer)`
			if !tc.withPreview {
				schema = strings.Replace(schema, " preview text,", "", 1)
			}
			if _, err := db.Exec(schema); err != nil {
				t.Fatal(err)
			}
			insert := func(withPreviewValues, legacyValues string) {
				t.Helper()
				query := `INSERT INTO conversation_summaries (conversation_id, title, preview, workspace_uris, project_id, agent_name, parent_conversation_id, nesting_depth) VALUES `
				if !tc.withPreview {
					query = `INSERT INTO conversation_summaries (conversation_id, title, workspace_uris, project_id, agent_name, parent_conversation_id, nesting_depth) VALUES `
				}
				values := withPreviewValues
				if !tc.withPreview {
					values = legacyValues
				}
				if _, err := db.Exec(query + values); err != nil {
					t.Fatal(err)
				}
			}
			insert(`(NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`,
				`(NULL, NULL, NULL, NULL, NULL, NULL, NULL)`)
			insert(`('nullrest', NULL, NULL, NULL, NULL, NULL, NULL, NULL)`,
				`('nullrest', NULL, NULL, NULL, NULL, NULL, NULL)`)
			insert(`('nonnull', '标题', '预览', '["file:///tmp/n"]', 'pid', 'self', 'p1', 2)`,
				`('nonnull', '标题', '["file:///tmp/n"]', 'pid', 'self', 'p1', 2)`)

			got, _, err := loadAgySummaries(context.Background(), root, time.Millisecond)
			if err != nil {
				t.Fatalf("含 NULL 行不应使摘要加载失败: %v", err)
			}
			if len(got) != 2 {
				t.Fatalf("conversation_id 为 NULL 的行应跳过，应读到 2 行，实际 %d: %v", len(got), got)
			}
			if s := got["nullrest"]; s != (agySummary{ConversationID: "nullrest"}) {
				t.Fatalf("NULL 列应回填零值: %+v", s)
			}
			wantPreview := "预览"
			if !tc.withPreview {
				wantPreview = ""
			}
			s := got["nonnull"]
			if s.ConversationID != "nonnull" || s.Title != "标题" || s.Preview != wantPreview ||
				s.WorkspaceURIs != `["file:///tmp/n"]` || s.ProjectID != "pid" ||
				s.AgentName != "self" || s.ParentConversationID != "p1" || s.NestingDepth != 2 {
				t.Fatalf("非 NULL 行字段不符: %+v", s)
			}
		})
	}
}

// 用例：省略冒号的嵌套消息（name {…} / name <…>）按消息体字段访问、消息体
// 不冒充字符串值，其后的顶层字段继续被识别；带冒号路径与残缺字段容错不变。
func TestAntigravityMetaWalkFieldsBareMessageValue(t *testing.T) {
	type field struct {
		name, value, body string
		isString          bool
	}
	collect := func(text string) ([]field, error) {
		var got []field
		err := agyMetaWalkFields(text, func(name, value string, isString bool, body string) bool {
			got = append(got, field{name, value, body, isString})
			return true
		})
		return got, err
	}

	// 花括号省略冒号：消息体整体交给访问者，其后顶层字符串字段继续识别。
	got, err := collect(`side_question_titles { key:"id"  value:"t" }  title:"Main"`)
	if err != nil {
		t.Fatalf("应遍历成功: %v", err)
	}
	want := []field{
		{"side_question_titles", "", ` key:"id"  value:"t" `, false},
		{"title", "Main", "", true},
	}
	if len(got) != len(want) {
		t.Fatalf("顶层字段数 = %d，期望 %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("字段[%d] = %+v，期望 %+v", i, got[i], want[i])
		}
	}

	// 尖括号省略冒号同样走消息体分支。
	got, err = collect(`wrapper< x:1 > d:true`)
	if err != nil {
		t.Fatalf("应遍历成功: %v", err)
	}
	if len(got) != 2 || got[0] != (field{"wrapper", "", " x:1 ", false}) || got[1] != (field{"d", "true", "", false}) {
		t.Fatalf("尖括号省略冒号形态不符: %+v", got)
	}

	// 带冒号路径行为不变（对照）。
	got, err = collect(`a:"one" b:{ x:"in" }`)
	if err != nil {
		t.Fatalf("应遍历成功: %v", err)
	}
	if len(got) != 2 || got[0] != (field{"a", "one", "", true}) || got[1] != (field{"b", "", ` x:"in" `, false}) {
		t.Fatalf("带冒号路径不符: %+v", got)
	}

	// 残缺字段容错不变：字段名后跟标识符仍跳到行尾。
	got, err = collect("foo bar: 1\nnext:\"v\"")
	if err != nil {
		t.Fatalf("应遍历成功: %v", err)
	}
	if len(got) != 1 || got[0] != (field{"next", "v", "", true}) {
		t.Fatalf("残缺字段应跳过行尾且后续字段不受影响: %+v", got)
	}

	// 省略冒号的消息体不会误当成 title：注解标题解析只认顶层字符串字段。
	if title, err := agyMetaParseAnnotationTitle(`titles { key:"Fake" }  title:"Real"`); err != nil || title != "Real" {
		t.Fatalf("消息体不应误当 title: title=%q err=%v", title, err)
	}
}

func TestAntigravityMetaPbtxtCommentsSemicolonAndUnclosedMessage(t *testing.T) {
	// # 行注释中的 title 不得误识别，分号分隔符应正常跳过。
	pbtxt := "# title: \"Commented\"\narchived: true; # trailing comment\ntitle: \"Actual\";\n"
	title, err := agyMetaParseAnnotationTitle(pbtxt)
	if err != nil || title != "Actual" {
		t.Fatalf("带注释与分号的 pbtxt 解析失败: title=%q err=%v", title, err)
	}
	// 未闭合消息体应返回错误，而非静默截断。
	if _, err := agyMetaParseSideQuestions(`side_question_titles: { key:"a" value:"b"`); err == nil {
		t.Fatal("未闭合消息体应返回错误")
	}
}

func TestAntigravityMetaPbtxtCommentInsideMessage(t *testing.T) {
	pbtxt := `side_question_cascade_ids: "child"
side_question_titles: {
	# 左花括号 { 和未配对引号 " 都属于注释
	key: "child"
	value: "Side question"
}`
	questions, err := agyMetaParseSideQuestions(pbtxt)
	if err != nil || len(questions) != 1 || questions[0] != (agySideQuestion{ID: "child", Title: "Side question"}) {
		t.Fatalf("消息体注释不应影响侧边提问: questions=%+v err=%v", questions, err)
	}
}

func TestAntigravityMetaSubagentsEscapingSessionDirSymlink(t *testing.T) {
	agyDTSkipWindows(t)
	outside := t.TempDir()
	agyMTWriteFile(t, filepath.Join(outside, ".system_generated", "subagents", "sub-out.json"),
		`{"conversationId":"sub-out","subagentDescriptor":{"typeName":"t","role":"r"}}`)

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "brain"), 0o755); err != nil {
		t.Fatal(err)
	}
	agyDTSymlink(t, outside, filepath.Join(root, "brain", "parent-escape"))

	subs, warnings := loadAgySubagents(root)
	if len(subs) != 0 {
		t.Fatalf("越界软链目录中的子代理不得被读取: %+v", subs)
	}
	if len(warnings) == 0 {
		t.Fatal("越界软链目录应产出 warning")
	}
}

func TestAntigravityUnavailableRelationshipLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links may require elevated privileges")
	}
	for _, name := range []string{"conversation_summaries.db", "annotations", "annotations/parent.pbtxt"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "offline"), path); err != nil {
				t.Fatal(err)
			}
			var warnings []string
			if name == "conversation_summaries.db" {
				var err error
				_, warnings, err = loadAgySummaries(context.Background(), root, time.Millisecond)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				_, warnings = loadAgySideQuestions(root)
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0], path) {
				t.Fatalf("unavailable link %s: warnings=%v, want one warning for this path", path, warnings)
			}
		})
	}
}

func TestAntigravityForkSourceAbsenceRequiresAvailableDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links may require elevated privileges")
	}
	for _, name := range []string{"root", "brain", "conversations", "parent_of_root"} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "root")
			path := filepath.Join(root, name)
			switch name {
			case "root":
				path = root
			case "parent_of_root":
				path = filepath.Join(parent, "linked")
				root = filepath.Join(path, "nested", "root")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			states := []agyCollectRootState{{root: agyRoot{Path: root}}}
			if !agyForkSourceAbsent(states, "source") {
				t.Fatal("a genuinely absent path should not block confirmation")
			}
			backing := filepath.Join(parent, "offline")
			if err := os.Symlink(backing, path); err != nil {
				t.Fatal(err)
			}
			if agyForkSourceAbsent(states, "source") {
				t.Fatal("an unavailable directory is not proof the source disappeared")
			}
			if err := os.Mkdir(backing, 0o755); err != nil {
				t.Fatal(err)
			}
			if !agyForkSourceAbsent(states, "source") {
				t.Fatal("confirmation should resume after the directory comes back")
			}
		})
	}
}
