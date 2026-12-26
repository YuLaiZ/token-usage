package collector

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// writeWBSubAgentFile 在 projectsDir 下构造 <project>/<parent>/subagents/<name>
// 文件并返回其路径；name 可含更深的相对路径（如 agent-xxx/tool-results/x.jsonl），
// 用于构造不应采集的深层布局。
func writeWBSubAgentFile(t *testing.T, projectsDir, project, parent, name, content string) string {
	t.Helper()
	path := filepath.Join(projectsDir, project, parent, "subagents", filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("创建子代理目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("写入子代理文件失败: %v", err)
	}
	return path
}

// wbAgentUsageLine 生成一条带 usage 的 assistant 行：sessionId 与 cwd 显式给出，
// totalTokens 取 input+output。
func wbAgentUsageLine(id string, ts int64, sessionID, model string, in, out, cache int64) string {
	return fmt.Sprintf(`{"id":%q,"timestamp":%d,"role":"assistant","sessionId":%q,"cwd":"/Users/test/WorkBuddy/app","providerData":{"model":%q,"usage":{"inputTokens":%d,"outputTokens":%d,"totalTokens":%d,"inputTokensDetails":[{"cached_tokens":%d}],"outputTokensDetails":[{"reasoning_tokens":0}]}}}`+"\n",
		id, ts, sessionID, model, in, out, in+out, cache)
}

// wbUserBlockLine 生成一条 user 行，content 为 input_text 内容块数组（实测形态）。
func wbUserBlockLine(id string, ts int64, sessionID, text string) string {
	return fmt.Sprintf(`{"id":%q,"timestamp":%d,"type":"message","role":"user","sessionId":%q,"cwd":"/Users/test/WorkBuddy/app","content":[{"type":"input_text","text":%q}]}`+"\n",
		id, ts, sessionID, text)
}

// wbUserStringLine 生成一条 user 行，content 为纯字符串形态。
func wbUserStringLine(id string, ts int64, sessionID, text string) string {
	return fmt.Sprintf(`{"id":%q,"timestamp":%d,"type":"message","role":"user","sessionId":%q,"cwd":"/Users/test/WorkBuddy/app","content":%q}`+"\n",
		id, ts, sessionID, text)
}

// wbMessagesBySession 把消息按 session id 分组（断言辅助）。
func wbMessagesBySession(msgs []model.Message) map[string][]model.Message {
	out := make(map[string][]model.Message)
	for _, m := range msgs {
		out[m.SessionID] = append(out[m.SessionID], m)
	}
	return out
}

// wbSessionByID 在会话行中按 ID 查找，找不到返回 nil。
func wbSessionByID(sessions []model.Session, id string) *model.Session {
	for i := range sessions {
		if sessions[i].ID == id {
			return &sessions[i]
		}
	}
	return nil
}

// TestWorkBuddyCollector_SubAgentFiles 覆盖子代理日志（<项目>/<父会话>/subagents/
// agent-*.jsonl）的受控采集：独立会话行、父关系、归属继承、标题回退、暂缓与
// 非法布局过滤，以及 ChangedFile 入口的同一套路径校验。
func TestWorkBuddyCollector_SubAgentFiles(t *testing.T) {
	const (
		project    = "Users-test-WorkBuddy-app"
		parent     = "parent-0001"
		agentSID   = "agent-sid-0001"
		parentCwd  = "/Users/test/WorkBuddy/app"
		usageModel = "deepseek-v4-flash"
	)
	base := wbTS(2025, 6, 8)
	// 父会话带 expert：验证子代理继承父计划的 client（而非普通 WorkBuddy）。
	parentMetas := []workbuddyMetaRow{{
		id: parent, cwd: parentCwd, title: wbPtr("父会话标题"),
		playground: wbPtr(0), expertID: wbPtr("exp-1"),
	}}
	parentJSONL := wbAgentUsageLine("p-1", base, parent, usageModel, 100, 50, 0)
	agentJSONL := func(sessionID string) string {
		return wbUserBlockLine("u-1", base-1000, sessionID, "  分析  数据集\n\n 并生成 报告 ") +
			wbAgentUsageLine("a-1", base+60000, sessionID, usageModel, 1000, 500, 800) +
			wbAgentUsageLine("a-2", base+120000, sessionID, usageModel, 2000, 800, 1500)
	}
	// newAgentEnv 构造「父会话主日志 + 一个子代理日志」环境并返回子代理路径。
	newAgentEnv := func(metas []workbuddyMetaRow, parentID, file, content string) (*wbTestEnv, string) {
		t.Helper()
		env := newWBTestEnv(t, metas, map[string]string{project + "/" + parent: parentJSONL})
		return env, writeWBSubAgentFile(t, env.projectsDir, project, parentID, file, content)
	}

	t.Run("正常采集：独立会话行并继承父会话归属", func(t *testing.T) {
		env, _ := newAgentEnv(parentMetas, parent, "agent-aaaa.jsonl", agentJSONL(agentSID))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil {
			t.Fatalf("Collect 失败: %v", err)
		}
		if result.PartialErr != nil {
			t.Fatalf("合法子代理不应产生 PartialErr: %v", result.PartialErr)
		}
		bySession := wbMessagesBySession(result.Messages)
		if len(bySession[parent]) != 1 {
			t.Fatalf("父会话消息数 = %d, want 1（父会话行不受影响）", len(bySession[parent]))
		}
		if m := bySession[parent][0]; m.AgentParentID != "" {
			t.Errorf("主会话消息 AgentParentID = %q, want 空", m.AgentParentID)
		}
		agentMsgs := bySession[agentSID]
		if len(agentMsgs) != 2 {
			t.Fatalf("子代理消息数 = %d, want 2（按会话分组 %+v）", len(agentMsgs), bySession)
		}
		wantClient := model.WorkBuddyExpertClientKey("exp-1")
		for _, m := range agentMsgs {
			if m.AgentParentID != parent {
				t.Errorf("子代理消息 %s AgentParentID = %q, want %q", m.ID, m.AgentParentID, parent)
			}
			if m.Client != wantClient {
				t.Errorf("子代理消息 %s Client = %q, want 继承父会话 %q", m.ID, m.Client, wantClient)
			}
			if m.Project != "app" {
				t.Errorf("子代理消息 %s Project = %q, want app（继承父会话）", m.ID, m.Project)
			}
			// 消息级 directory 仍取 JSONL 行内 cwd。
			if m.Directory != parentCwd {
				t.Errorf("子代理消息 %s Directory = %q, want 行内 cwd %q", m.ID, m.Directory, parentCwd)
			}
		}
		agentSess := wbSessionByID(result.Sessions, agentSID)
		if agentSess == nil {
			t.Fatalf("缺少子代理会话行 %s, sessions=%+v", agentSID, result.Sessions)
		}
		if agentSess.AgentParentID != parent {
			t.Errorf("子代理会话 AgentParentID = %q, want %q", agentSess.AgentParentID, parent)
		}
		if agentSess.ParentID != "" {
			t.Errorf("子代理会话 parent_id（fork 语义）= %q, want 空", agentSess.ParentID)
		}
		if agentSess.Client != wantClient || agentSess.Project != "app" || agentSess.Directory != parentCwd {
			t.Errorf("子代理会话归属 = client %q / project %q / directory %q, want %q / app / %q",
				agentSess.Client, agentSess.Project, agentSess.Directory, wantClient, parentCwd)
		}
		if want := "子代理 · 分析 数据集 并生成 报告"; agentSess.Title != want {
			t.Errorf("子代理标题 = %q, want %q（首条 user 文本折叠空白加前缀）", agentSess.Title, want)
		}
		if agentSess.FirstTS != base+60000 || agentSess.LastTS != base+120000 {
			t.Errorf("子代理会话时间区间 = [%d, %d], want [%d, %d]", agentSess.FirstTS, agentSess.LastTS, base+60000, base+120000)
		}
		// 全量计划同时覆盖父会话与子代理会话，子代理计划携带父关系。
		plans := make(map[string]WorkBuddySessionPlan)
		for _, p := range result.WorkBuddyPlans {
			plans[p.SessionID] = p
		}
		if len(plans) != 2 {
			t.Fatalf("计划数 = %d, want 2: %+v", len(plans), result.WorkBuddyPlans)
		}
		if p := plans[agentSID]; p.AgentParentID != parent || p.Client != wantClient || p.Title != agentSess.Title {
			t.Errorf("子代理计划 = %+v, want 父关系 %q 且与会话行同值", p, parent)
		}
		if p := plans[parent]; p.AgentParentID != "" {
			t.Errorf("主会话计划 AgentParentID = %q, want 空", p.AgentParentID)
		}
	})

	t.Run("行内无 sessionId 兜底文件名", func(t *testing.T) {
		// 全文件不带 sessionId：会话 ID 兜底为文件名去 .jsonl。
		content := wbUserBlockLine("u-1", base-1000, "", "任务") +
			wbAgentUsageLine("a-1", base+60000, "", usageModel, 1000, 500, 800)
		env, _ := newAgentEnv(parentMetas, parent, "agent-bbbb.jsonl", content)

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil || result.PartialErr != nil {
			t.Fatalf("Collect err=%v partial=%v, want 均为空", err, result.PartialErr)
		}
		msgs := wbMessagesBySession(result.Messages)["agent-bbbb"]
		if len(msgs) != 1 || msgs[0].AgentParentID != parent {
			t.Fatalf("子代理消息 = %+v, want 1 条且会话 ID 为文件名 agent-bbbb、父关系 %q", wbMessagesBySession(result.Messages), parent)
		}
		if s := wbSessionByID(result.Sessions, "agent-bbbb"); s == nil || s.AgentParentID != parent {
			t.Fatalf("会话行 = %+v, want 含带父关系 %q 的 agent-bbbb", result.Sessions, parent)
		}
	})

	t.Run("无 user 消息兜底标题", func(t *testing.T) {
		env, _ := newAgentEnv(parentMetas, parent, "agent-cccc.jsonl",
			wbAgentUsageLine("a-1", base+60000, agentSID, usageModel, 1000, 500, 800))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil || result.PartialErr != nil {
			t.Fatalf("Collect err=%v partial=%v, want 均为空", err, result.PartialErr)
		}
		s := wbSessionByID(result.Sessions, agentSID)
		if s == nil || s.Title != "子代理 · agent-cccc" {
			t.Fatalf("无 user 消息的子代理会话 = %+v, want 标题 %q", s, "子代理 · agent-cccc")
		}
	})

	t.Run("user 消息 content 为字符串形态同样提取", func(t *testing.T) {
		env, _ := newAgentEnv(parentMetas, parent, "agent-dddd.jsonl",
			wbUserStringLine("u-1", base-1000, agentSID, "字符串形态任务")+
				wbAgentUsageLine("a-1", base+60000, agentSID, usageModel, 1000, 500, 800))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil || result.PartialErr != nil {
			t.Fatalf("Collect err=%v partial=%v, want 均为空", err, result.PartialErr)
		}
		s := wbSessionByID(result.Sessions, agentSID)
		if s == nil || s.Title != "子代理 · 字符串形态任务" {
			t.Fatalf("字符串形态 user 消息的子代理会话 = %+v, want 标题 %q", s, "子代理 · 字符串形态任务")
		}
	})

	t.Run("标题按既有会话标题显示宽度上限截断", func(t *testing.T) {
		long := strings.Repeat("ab", 80) // 160 列，超过 100 列上限
		env, _ := newAgentEnv(parentMetas, parent, "agent-eeee.jsonl",
			wbUserStringLine("u-1", base-1000, agentSID, long)+
				wbAgentUsageLine("a-1", base+60000, agentSID, usageModel, 1000, 500, 800))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil || result.PartialErr != nil {
			t.Fatalf("Collect err=%v partial=%v, want 均为空", err, result.PartialErr)
		}
		s := wbSessionByID(result.Sessions, agentSID)
		want := "子代理 · " + strings.Repeat("ab", 50)
		if s == nil || s.Title != want {
			t.Fatalf("超长标题 = %+v, want 截断到 100 列: %q", s, want)
		}
	})

	t.Run("父会话元数据缺失整组暂缓", func(t *testing.T) {
		env, _ := newAgentEnv(parentMetas, "ghost-parent", "agent-aaaa.jsonl", agentJSONL(agentSID))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil {
			t.Fatalf("单组暂缓不应整体失败: %v", err)
		}
		if result.PartialErr == nil || !strings.Contains(result.PartialErr.Error(), WorkBuddyMetadataErrPrefix) {
			t.Fatalf("父会话未登记应经 PartialErr 携带固定片段报告, got %v", result.PartialErr)
		}
		if len(wbMessagesBySession(result.Messages)[agentSID]) != 0 {
			t.Errorf("暂缓的子代理不应产出消息: %+v", result.Messages)
		}
		if s := wbSessionByID(result.Sessions, agentSID); s != nil {
			t.Errorf("暂缓的子代理不应产会话行: %+v", s)
		}
		for _, p := range result.WorkBuddyPlans {
			if p.SessionID == agentSID {
				t.Errorf("暂缓的子代理不应进入计划: %+v", p)
			}
		}
		if len(wbMessagesBySession(result.Messages)[parent]) != 1 {
			t.Errorf("其他有效会话应正常产出, got %+v", result.Messages)
		}
	})

	t.Run("非法三级 other.jsonl 不采且不报错", func(t *testing.T) {
		env, _ := newAgentEnv(parentMetas, parent, "other.jsonl",
			wbAgentUsageLine("x-other", base+60000, "other-sid", usageModel, 1000, 500, 800))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil || result.PartialErr != nil {
			t.Fatalf("非法三级文件不应报错, err=%v partial=%v", err, result.PartialErr)
		}
		if len(wbMessagesBySession(result.Messages)["other-sid"]) != 0 {
			t.Errorf("非 agent- 前缀的三级文件不应被采集: %+v", result.Messages)
		}
	})

	t.Run("深层 tool-results 不采且不报错", func(t *testing.T) {
		content := wbAgentUsageLine("x-deep", base+60000, "deep-sid", usageModel, 1000, 500, 800)
		env, _ := newAgentEnv(parentMetas, parent, "agent-aaaa/tool-results/x.jsonl", content)
		// 合法子代理同目录并存：受控进入只收本层 agent-*.jsonl。
		writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-aaaa.jsonl", agentJSONL(agentSID))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil || result.PartialErr != nil {
			t.Fatalf("深层文件不应报错, err=%v partial=%v", err, result.PartialErr)
		}
		if len(wbMessagesBySession(result.Messages)["deep-sid"]) != 0 {
			t.Errorf("tool-results 下的深层文件不应被采集: %+v", result.Messages)
		}
		if len(wbMessagesBySession(result.Messages)[agentSID]) != 2 {
			t.Errorf("同目录合法子代理应正常采集, got %+v", result.Messages)
		}
	})

	t.Run("ChangedFile 指向子代理只采该文件", func(t *testing.T) {
		env, agentPath := newAgentEnv(parentMetas, parent, "agent-aaaa.jsonl", agentJSONL(agentSID))
		writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-ffff.jsonl", agentJSONL("agent-sid-ffff"))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(),
			CollectRequest{ChangedFile: agentPath}, slog.Default())
		if err != nil || result.PartialErr != nil {
			t.Fatalf("ChangedFile 子代理 err=%v partial=%v, want 均为空", err, result.PartialErr)
		}
		bySession := wbMessagesBySession(result.Messages)
		if len(bySession) != 1 || len(bySession[agentSID]) != 2 {
			t.Fatalf("ChangedFile 应只采目标子代理, got %+v", result.Messages)
		}
		if bySession[agentSID][0].AgentParentID != parent {
			t.Errorf("ChangedFile 子代理消息 AgentParentID = %q, want %q", bySession[agentSID][0].AgentParentID, parent)
		}
		if len(result.WorkBuddyPlans) != 1 || result.WorkBuddyPlans[0].SessionID != agentSID {
			t.Errorf("ChangedFile 计划 = %+v, want 仅 %s", result.WorkBuddyPlans, agentSID)
		}
		s := wbSessionByID(result.Sessions, agentSID)
		if len(result.Sessions) != 1 || s == nil || s.AgentParentID != parent {
			t.Errorf("ChangedFile 会话行 = %+v, want 仅带父关系 %q 的 %s", result.Sessions, parent, agentSID)
		}
	})

	t.Run("ChangedFile 指向非法路径返回空结果且不报错", func(t *testing.T) {
		// 两种非法路径真实存在且带用量：校验靠路径形态，而非文件是否存在。
		_, other := newAgentEnv(parentMetas, parent, "other.jsonl",
			wbAgentUsageLine("x-other", base+60000, "other-sid", usageModel, 1000, 500, 800))
		env, _ := newAgentEnv(parentMetas, parent, "agent-aaaa.jsonl", agentJSONL(agentSID))
		writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-aaaa/tool-results/x.jsonl",
			wbAgentUsageLine("x-deep", base+60000, "deep-sid", usageModel, 1000, 500, 800))
		outside := filepath.Join(t.TempDir(), "agent-outside.jsonl")
		if err := os.WriteFile(outside, []byte(agentJSONL(agentSID)), 0644); err != nil {
			t.Fatal(err)
		}
		for name, path := range map[string]string{
			"非 agent- 前缀":     other,
			"tool-results 深层": filepath.Join(env.projectsDir, project, parent, "subagents", "agent-aaaa", "tool-results", "x.jsonl"),
			"一段":              filepath.Join(env.projectsDir, "sess.jsonl"),
			"五段":              filepath.Join(env.projectsDir, project, parent, "subagents", "agent-aaaa", "x.jsonl"),
			"根外":              outside,
		} {
			t.Run(name, func(t *testing.T) {
				result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(),
					CollectRequest{ChangedFile: path}, slog.Default())
				if err != nil {
					t.Fatalf("非法 ChangedFile 不应报错: %v", err)
				}
				if result.PartialErr != nil {
					t.Fatalf("非法 ChangedFile 不应计入 PartialErr: %v", result.PartialErr)
				}
				if len(result.Messages) != 0 || len(result.Sessions) != 0 || len(result.WorkBuddyPlans) != 0 || len(result.FileStatuses) != 0 {
					t.Fatalf("非法 ChangedFile 应返回空结果, got %+v", result)
				}
			})
		}
	})

	t.Run("ChangedFile 指向已删除父会话暂缓", func(t *testing.T) {
		metas := append([]workbuddyMetaRow(nil), parentMetas...)
		metas = append(metas, workbuddyMetaRow{id: "del-parent", cwd: parentCwd, title: wbPtr("已删除"), playground: wbPtr(0), deleted: true})
		env, agentPath := newAgentEnv(metas, "del-parent", "agent-aaaa.jsonl", agentJSONL(agentSID))

		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(),
			CollectRequest{ChangedFile: agentPath}, slog.Default())
		if err != nil {
			t.Fatalf("父会话已删除属单组暂缓，不应整体失败: %v", err)
		}
		if result.PartialErr == nil || !strings.Contains(result.PartialErr.Error(), WorkBuddyMetadataErrPrefix) ||
			!strings.Contains(result.PartialErr.Error(), "父会话 del-parent") {
			t.Fatalf("已删除父会话应经 PartialErr 报告并点名父会话, got %v", result.PartialErr)
		}
		if len(result.Messages) != 0 || len(result.Sessions) != 0 || len(result.WorkBuddyPlans) != 0 {
			t.Fatalf("暂缓不应产出任何行, got %+v / %+v / %+v", result.Messages, result.Sessions, result.WorkBuddyPlans)
		}
	})
}

// TestWorkBuddySubAgentPath 锁定子代理日志的受控路径识别：只有恰好四段且文件名
// 以 agent- 开头的路径合法；更深层、非 agent- 前缀、三段与两层主会话都不匹配。
// 同时锁定共用的 WorkBuddyCollectableJSONLPath：两层主会话与合法子代理放行，
// 其余（含根外路径）一律不放行。
func TestWorkBuddySubAgentPath(t *testing.T) {
	for _, tc := range []struct {
		rel         string
		wantProject string
		wantParent  string
		collectable bool // 作为 projects_dir 下的绝对路径时是否放行
		wantOK      bool
		skipAbs     bool // rel 本身是绝对路径时放行断言无意义，跳过
	}{
		{rel: "proj/sess-1/subagents/agent-abc.jsonl", wantProject: "proj", wantParent: "sess-1", wantOK: true, collectable: true},
		{rel: "proj/sess-1/subagents/agent-abc/tool-results/x.jsonl", wantOK: false, collectable: false},
		{rel: "proj/sess-1/subagents/other.jsonl", wantOK: false, collectable: false},
		{rel: "proj/sess-1/subagents/agent-abc/x.jsonl", wantOK: false, collectable: false},
		{rel: "proj/subagents/agent-abc.jsonl", wantOK: false, collectable: false},
		{rel: "proj/sess-1.jsonl", wantOK: false, collectable: true},
		{rel: "subagents/sess-1/agent-abc.jsonl", wantOK: false, collectable: false},
		{rel: "proj/sess-1/subagents/agent-.jsonl", wantOK: false, collectable: false},
		{rel: "proj/sess-1/subagents/agent-abc", wantOK: false, collectable: false},
		{rel: "", wantOK: false, collectable: false},
		{rel: ".", wantOK: false, collectable: false},
		{rel: "../proj/sess-1/subagents/agent-abc.jsonl", wantOK: false, collectable: false},
		{rel: "/proj/sess-1/subagents/agent-abc.jsonl", wantOK: false, skipAbs: true},
	} {
		t.Run(tc.rel, func(t *testing.T) {
			project, parent, ok := workBuddySubAgentPath(tc.rel)
			if ok != tc.wantOK || project != tc.wantProject || parent != tc.wantParent {
				t.Errorf("workBuddySubAgentPath(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.rel, project, parent, ok, tc.wantProject, tc.wantParent, tc.wantOK)
			}
			if tc.skipAbs {
				return
			}
			root := t.TempDir()
			abs := filepath.Join(root, filepath.FromSlash(tc.rel))
			if got := WorkBuddyCollectableJSONLPath(root, abs); got != tc.collectable {
				t.Errorf("WorkBuddyCollectableJSONLPath(root, %q) = %v, want %v", tc.rel, got, tc.collectable)
			}
			// 根自身与空路径不放行。
			if WorkBuddyCollectableJSONLPath(root, root) || WorkBuddyCollectableJSONLPath(root, "") || WorkBuddyCollectableJSONLPath("", abs) {
				t.Errorf("根自身、空路径或空 projects_dir 不应放行: rel=%q", tc.rel)
			}
		})
	}

	// 判定不依赖文件是否存在：只看路径形态（ChangedFile 可能指向尚未落盘的路径）。
	root := t.TempDir()
	if !WorkBuddyCollectableJSONLPath(root, filepath.Join(root, "proj", "sess", "subagents", "agent-x.jsonl")) {
		t.Fatal("不存在的合法子代理路径也应按形态放行")
	}
	// 相对路径配置：两侧统一 Abs 后判定。
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if !WorkBuddyCollectableJSONLPath(".", filepath.Join(wd, "proj", "sess.jsonl")) ||
		WorkBuddyCollectableJSONLPath(".", filepath.Join(wd, "proj", "sess", "subagents", "other.jsonl")) {
		t.Fatal("相对形态的 projects_dir 应按 Abs 形态判定")
	}
}

// 子代理行内 sessionId 撞上主会话文件名时，两份文件按同一会话汇总但目标矛盾
// （父关系不同）：整会话暂缓并经 PartialErr 报告，不按文件顺序静默覆盖。
func TestWorkBuddyCollector_SubAgentSessionIDCollisionDefers(t *testing.T) {
	const (
		project   = "Users-test-WorkBuddy-app"
		parent    = "parent-0001"
		victim    = "parent-0002" // 主会话 ID，被子代理行内 sessionId 撞上
		parentCwd = "/Users/test/WorkBuddy/app"
	)
	base := wbTS(2025, 6, 8)
	usage := func(sid string) string {
		return wbAgentUsageLine("m-"+sid, base, sid, "deepseek-v4-flash", 100, 50, 0)
	}
	// 主会话的 client/directory/project/title 与子代理计划完全一致（标题刻意
	// 设为子代理的无 user 兜底标题），使目标矛盾只来自父关系。
	metas := []workbuddyMetaRow{
		{id: parent, cwd: parentCwd, title: wbPtr("父会话"), playground: wbPtr(0)},
		{id: victim, cwd: parentCwd, title: wbPtr("子代理 · agent-zzz"), playground: wbPtr(0)},
	}
	env := newWBTestEnv(t, metas, map[string]string{
		project + "/" + victim: usage(victim),
	})
	writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-zzz.jsonl", usage(victim))

	result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
	if err != nil {
		t.Fatalf("整会话暂缓不应整体失败: %v", err)
	}
	if result.PartialErr == nil || !strings.Contains(result.PartialErr.Error(), WorkBuddyMetadataErrPrefix) ||
		!strings.Contains(result.PartialErr.Error(), victim) {
		t.Fatalf("目标矛盾应经 PartialErr 报告并点名会话, got %v", result.PartialErr)
	}
	for _, m := range result.Messages {
		if m.SessionID == victim {
			t.Errorf("暂缓会话不应产出消息: %+v", m)
		}
	}
	for _, s := range result.Sessions {
		if s.ID == victim {
			t.Errorf("暂缓会话不应产会话行: %+v", s)
		}
	}
	for _, p := range result.WorkBuddyPlans {
		if p.SessionID == victim {
			t.Errorf("暂缓会话不应进入计划: %+v", p)
		}
	}
}

// TestWorkBuddyCollector_SubAgentIdentityCollisionDefers 覆盖子代理会话身份
// 冲突在两种入口下的完整语义（评审复现的 ChangedFile 增量缺口在此锁定）：
// 最终 sessionID 撞源库主会话（有效、自身父/自指、已删除，无论本轮是否缺失
// 被撞主会话的日志）与同一文件多个不同非空 sessionId，都按既有冲突语义整组
// 暂缓并经 PartialErr 报告，不以主会话 ID 产出任何行、不混写。
func TestWorkBuddyCollector_SubAgentIdentityCollisionDefers(t *testing.T) {
	const (
		project    = "Users-test-WorkBuddy-app"
		parent     = "parent-0001"
		parentCwd  = "/Users/test/WorkBuddy/app"
		usageModel = "deepseek-v4-flash"
	)
	base := wbTS(2025, 6, 8)
	parentMetas := []workbuddyMetaRow{
		{id: parent, cwd: parentCwd, title: wbPtr("父会话"), playground: wbPtr(0)},
	}
	parentJSONL := wbAgentUsageLine("p-1", base, parent, usageModel, 100, 50, 0)

	// expectDeferred 断言「该会话整组暂缓」：PartialErr 带固定前缀并点名 sid，
	// sid 的消息/会话行/计划一概不产出；otherID 非空时断言该会话正常产出、
	// 不被牵连。
	expectDeferred := func(t *testing.T, result CollectResult, sid, otherID string) {
		t.Helper()
		if result.PartialErr == nil || !strings.Contains(result.PartialErr.Error(), WorkBuddyMetadataErrPrefix) ||
			!strings.Contains(result.PartialErr.Error(), sid) {
			t.Fatalf("身份冲突应经 PartialErr 报告并点名会话 %s, got %v", sid, result.PartialErr)
		}
		if len(wbMessagesBySession(result.Messages)[sid]) != 0 {
			t.Errorf("暂缓会话不应产出消息: %+v", result.Messages)
		}
		if s := wbSessionByID(result.Sessions, sid); s != nil {
			t.Errorf("暂缓会话不应产会话行: %+v", s)
		}
		for _, p := range result.WorkBuddyPlans {
			if p.SessionID == sid {
				t.Errorf("暂缓会话不应进入计划: %+v", p)
			}
		}
		if otherID != "" && len(wbMessagesBySession(result.Messages)[otherID]) == 0 {
			t.Errorf("其他有效会话不应被牵连: %+v", result.Messages)
		}
	}

	runAll := func(t *testing.T, env *wbTestEnv) CollectResult {
		t.Helper()
		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
		if err != nil {
			t.Fatalf("整组暂缓不应整体失败: %v", err)
		}
		return result
	}
	runChanged := func(t *testing.T, env *wbTestEnv, changedFile string) CollectResult {
		t.Helper()
		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(),
			CollectRequest{ChangedFile: changedFile}, slog.Default())
		if err != nil {
			t.Fatalf("整组暂缓不应整体失败: %v", err)
		}
		return result
	}

	t.Run("ChangedFile 撞有效主会话暂缓", func(t *testing.T) {
		victim := "victim-0002"
		metas := append(parentMetas, workbuddyMetaRow{id: victim, cwd: parentCwd, title: wbPtr("受害主会话"), playground: wbPtr(0)})
		env := newWBTestEnv(t, metas, map[string]string{project + "/" + parent: parentJSONL})
		agentPath := writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-zzz.jsonl",
			wbAgentUsageLine("a-1", base+60000, victim, usageModel, 1000, 500, 800))

		expectDeferred(t, runChanged(t, env, agentPath), victim, "")
	})

	t.Run("ChangedFile 撞自身父会话（自指）暂缓", func(t *testing.T) {
		env := newWBTestEnv(t, parentMetas, map[string]string{project + "/" + parent: parentJSONL})
		agentPath := writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-zzz.jsonl",
			wbAgentUsageLine("a-1", base+60000, parent, usageModel, 1000, 500, 800))

		expectDeferred(t, runChanged(t, env, agentPath), parent, "")
	})

	t.Run("全扫缺失被撞主日志暂缓", func(t *testing.T) {
		// victim 在源库登记但本轮无主日志文件：修复前子代理会以 victim 身份
		// 产出（污染主会话），修复后与全扫完整场景同判暂缓。
		victim := "victim-0003"
		metas := append(parentMetas, workbuddyMetaRow{id: victim, cwd: parentCwd, title: wbPtr("无日志主会话"), playground: wbPtr(0)})
		env := newWBTestEnv(t, metas, map[string]string{project + "/" + parent: parentJSONL})
		writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-yyy.jsonl",
			wbAgentUsageLine("a-1", base+60000, victim, usageModel, 1000, 500, 800))

		expectDeferred(t, runAll(t, env), victim, parent)
	})

	t.Run("撞已删除主会话暂缓", func(t *testing.T) {
		delID := "deleted-0004"
		metas := append(parentMetas, workbuddyMetaRow{id: delID, cwd: parentCwd, title: wbPtr("已删除"), playground: wbPtr(0), deleted: true})
		env := newWBTestEnv(t, metas, map[string]string{project + "/" + parent: parentJSONL})
		agentPath := writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-www.jsonl",
			wbAgentUsageLine("a-1", base+60000, delID, usageModel, 1000, 500, 800))

		expectDeferred(t, runChanged(t, env, agentPath), delID, "")
	})

	t.Run("同一文件多个不同 sessionId 暂缓不混写", func(t *testing.T) {
		// 行内先后出现两个不同非空 sessionId：不按首个归属混写，整组暂缓；
		// 全扫与 ChangedFile 同判。
		content := wbAgentUsageLine("a-1", base+60000, "sid-A", usageModel, 1000, 500, 800) +
			wbAgentUsageLine("a-2", base+120000, "sid-B", usageModel, 2000, 600, 0)
		for _, mode := range []string{"全扫", "ChangedFile"} {
			t.Run(mode, func(t *testing.T) {
				env := newWBTestEnv(t, parentMetas, map[string]string{project + "/" + parent: parentJSONL})
				agentPath := writeWBSubAgentFile(t, env.projectsDir, project, parent, "agent-mmm.jsonl", content)
				var result CollectResult
				if mode == "全扫" {
					result = runAll(t, env)
				} else {
					result = runChanged(t, env, agentPath)
				}
				if result.PartialErr == nil || !strings.Contains(result.PartialErr.Error(), "多个不同 sessionId") {
					t.Fatalf("多 sessionId 应经 PartialErr 报告, got %v", result.PartialErr)
				}
				bySession := wbMessagesBySession(result.Messages)
				if len(bySession["sid-A"]) != 0 || len(bySession["sid-B"]) != 0 {
					t.Fatalf("两个身份都不应混写产出, got %+v", result.Messages)
				}
				if wbSessionByID(result.Sessions, "sid-A") != nil || wbSessionByID(result.Sessions, "sid-B") != nil {
					t.Errorf("暂缓子代理不应产会话行: %+v", result.Sessions)
				}
				for _, p := range result.WorkBuddyPlans {
					if p.SessionID == "sid-A" || p.SessionID == "sid-B" {
						t.Errorf("暂缓子代理不应进入计划: %+v", p)
					}
				}
				// 全扫下父会话不受子代理暂缓牵连；ChangedFile 只采该暂缓子
				// 文件，应无任何产出。
				if mode == "全扫" {
					if len(bySession[parent]) != 1 {
						t.Errorf("父会话不应被牵连, got %+v", result.Messages)
					}
				} else if len(result.Messages) != 0 || len(result.Sessions) != 0 || len(result.WorkBuddyPlans) != 0 {
					t.Errorf("增量只采暂缓子文件时应无任何产出, got %+v / %+v / %+v", result.Messages, result.Sessions, result.WorkBuddyPlans)
				}
			})
		}
	})
}

// TestWorkBuddyCollector_FullScanIncludesSubagentsProject 锁定全扫与 watcher、
// ChangedFile 的同口径：一级项目目录名恰为 subagents 时不再跳过——其两层文件
// 是合法主会话日志，子代理受控进入由同一 path 判定放行；ChangedFile 增量对
// 两种文件同样只采目标文件。
func TestWorkBuddyCollector_FullScanIncludesSubagentsProject(t *testing.T) {
	const (
		parent   = "sess-0002"
		agentSID = "agent-sid-subproj"
	)
	base := wbTS(2025, 6, 8)
	env := newWBTestEnv(t, defaultWBMetas("sess-0001", parent), map[string]string{
		// 一级项目目录名恰为 subagents：两层文件是合法主会话日志。
		"subagents/sess-0001": wbAgentUsageLine("m-1", base, "sess-0001", "deepseek-v4-flash", 100, 50, 0),
	})
	// 同一「项目」下会话目录的受控子代理日志（四段路径，与常规布局同判）。
	writeWBSubAgentFile(t, env.projectsDir, "subagents", parent, "agent-abcd.jsonl",
		wbUserBlockLine("u-1", base-1000, agentSID, "任务")+
			wbAgentUsageLine("a-1", base+60000, agentSID, "deepseek-v4-flash", 1000, 500, 800))

	mainPath := filepath.Join(env.projectsDir, "subagents", "sess-0001.jsonl")
	agentPath := filepath.Join(env.projectsDir, "subagents", parent, "subagents", "agent-abcd.jsonl")
	// watcher 与 ChangedFile 的共用判定先放行（全扫口径必须与之一致）。
	if !WorkBuddyCollectableJSONLPath(env.projectsDir, mainPath) ||
		!WorkBuddyCollectableJSONLPath(env.projectsDir, agentPath) {
		t.Fatalf("watcher/ChangedFile 判定应放行一级 subagents 项目下的两层主会话与子代理日志")
	}

	result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(), CollectRequest{}, slog.Default())
	if err != nil || result.PartialErr != nil {
		t.Fatalf("全扫 err=%v partial=%v, want 均为空", err, result.PartialErr)
	}
	bySession := wbMessagesBySession(result.Messages)
	if len(bySession["sess-0001"]) != 1 {
		t.Errorf("一级 subagents 项目的主会话应被全扫枚举, got %+v", result.Messages)
	}
	if len(bySession[agentSID]) != 1 || bySession[agentSID][0].AgentParentID != parent {
		t.Errorf("一级 subagents 项目下的子代理应受控采集, got %+v", result.Messages)
	}
	if s := wbSessionByID(result.Sessions, agentSID); s == nil || s.AgentParentID != parent {
		t.Errorf("子代理会话行 = %+v, want 含父关系 %q", result.Sessions, parent)
	}
	// 全量计划覆盖两个触达会话与仅历史的 sess-0002（无主日志文件）。
	if len(result.WorkBuddyPlans) != 3 {
		t.Errorf("计划数 = %d, want 3（主会话、子代理、仅历史会话）: %+v", len(result.WorkBuddyPlans), result.WorkBuddyPlans)
	}

	// ChangedFile 同口径：分别增量触发两个文件，各自只采目标文件。
	changed := func(path, sid string) {
		t.Helper()
		result, err := NewWorkBuddyCollector(env.cfg()).Collect(context.Background(),
			CollectRequest{ChangedFile: path}, slog.Default())
		if err != nil || result.PartialErr != nil {
			t.Fatalf("ChangedFile err=%v partial=%v, want 均为空", err, result.PartialErr)
		}
		msgs := wbMessagesBySession(result.Messages)
		if len(msgs[sid]) == 0 || len(result.Messages) != len(msgs[sid]) {
			t.Errorf("ChangedFile %s 应只采目标文件, got %+v", path, result.Messages)
		}
	}
	changed(mainPath, "sess-0001")
	changed(agentPath, agentSID)
}
