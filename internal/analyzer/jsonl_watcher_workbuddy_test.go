// internal/analyzer/jsonl_watcher_workbuddy_test.go
package analyzer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
)

// === WorkBuddy watcher 受控路径判定 ===
//
// 注入 projects_dir 采集根后，watcher 的 .jsonl 事件与接管重枚举只放行两层
// 主会话日志与 <项目>/<会话>/subagents/agent-<hex>.jsonl；tool-results/、
// 非 agent- 前缀的三级文件、更深层路径与根外路径不再触发采集。未注入根时
// 维持「根内全部 .jsonl 放行」的兼容语义。

// newWorkBuddyWatcher 在 root 上启动一个注入 WorkBuddy 采集根的 watcher，
// 返回提交通道与停止函数。newAgentMetaWatcher 在内部就启动了 watcher，无法
// 在 Run 前注入采集根；workbuddy 的采集根经 SetWorkBuddyProjectsRoot 注入，
// 须在 Run 前调用，所以单独仿写本 helper。就绪经 signalReady seam 精确等待，
// 不用固定 sleep（避免慢 CI 下 flaky）。
func newWorkBuddyWatcher(t *testing.T, root string) (<-chan collector.CollectRequest, func()) {
	t.Helper()
	requests := make(chan collector.CollectRequest, 8)
	watcher, err := NewJSONLWatcher(
		[]string{root}, nil, "workbuddy",
		50*time.Millisecond,
		func(_ string, req collector.CollectRequest) { requests <- req },
		nil,
	)
	if err != nil {
		t.Fatalf("NewJSONLWatcher: %v", err)
	}
	// 测试的监控根即采集根：与生产装配一致，先 Abs 再注入。
	absRoot, err := filepath.Abs(root)
	if err != nil {
		t.Fatalf("Abs(%q): %v", root, err)
	}
	watcher.SetWorkBuddyProjectsRoot(absRoot)
	ready := make(chan struct{})
	watcher.signalReady = func() { close(ready) }
	// 总超时需覆盖启动重枚举与运行期的多次等待窗口（含 debounce），留足慢 CI 余量。
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	go watcher.Run(ctx)
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("watcher 未在超时内就绪")
	}
	stop := func() {
		cancel()
		watcher.Stop()
	}
	return requests, stop
}

// awaitControlledSubmissions 无序等待 expected 列出的路径全部提交。接管重
// 枚举与 .jsonl 事件的到达顺序不保证，按序逐个等待（waitForChangedFile）
// 会把先到的提交静默丢掉，连先到的非法提交也会被吞掉；收齐期间出现任何
// expected 之外的路径立即失败。窗口内容忍 expected 路径的重复提交。
func awaitControlledSubmissions(t *testing.T, requests <-chan collector.CollectRequest, timeout time.Duration, expected ...string) bool {
	t.Helper()
	want := make(map[string]bool, len(expected))
	for _, path := range expected {
		want[path] = false
	}
	pending := len(expected)
	deadline := time.After(timeout)
	for pending > 0 {
		select {
		case req := <-requests:
			if _, known := want[req.ChangedFile]; !known {
				t.Fatalf("等待受控提交期间收到非预期提交 %q", req.ChangedFile)
			}
			if !want[req.ChangedFile] {
				want[req.ChangedFile] = true
				pending--
			}
		case <-deadline:
			return false
		}
	}
	return true
}

// expectOnlyControlledRequests 断言观察窗口内不出现 expected 之外的提交：
// 任何非法提交立即失败，不再用「清空残余」静默吞掉；expected 路径的重复
// 提交（接管补采的幂等行为）被容忍。
func expectOnlyControlledRequests(t *testing.T, requests <-chan collector.CollectRequest, wait time.Duration, expected ...string) {
	t.Helper()
	allowed := make(map[string]bool, len(expected))
	for _, path := range expected {
		allowed[path] = true
	}
	deadline := time.After(wait)
	for {
		select {
		case req := <-requests:
			if !allowed[req.ChangedFile] {
				t.Fatalf("观察窗口内出现非预期提交 %q", req.ChangedFile)
			}
		case <-deadline:
			return
		}
	}
}

// collectableJSONLPath 的受控形态判定：两层主会话日志与合法子代理日志放行，
// 其他深度、非 agent- 前缀与根外路径拒绝；未注入采集根时维持根内全部放行。
func TestJSONLWatcher_WorkBuddyCollectablePath(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name        string
		path        string
		want        bool
		projectsDir string // 为空表示不注入采集根：锁定兼容语义
	}{
		{"两层主会话日志放行", filepath.Join(root, "proj", "sess.jsonl"), true, root},
		{"合法子代理日志放行", filepath.Join(root, "proj", "sess", "subagents", "agent-abc.jsonl"), true, root},
		{"subagents 下非 agent- 前缀不放行", filepath.Join(root, "proj", "sess", "subagents", "other.jsonl"), false, root},
		{"tool-results 下三级文件不放行", filepath.Join(root, "proj", "sess", "subagents", "agent-abc", "tool-results", "x.jsonl"), false, root},
		{"agent 目录直下三级文件不放行", filepath.Join(root, "proj", "sess", "subagents", "agent-abc", "x.jsonl"), false, root},
		{"主会话目录更深一层不放行", filepath.Join(root, "proj", "a", "b.jsonl"), false, root},
		{"根外路径不放行", filepath.Join(filepath.Dir(root), "outside.jsonl"), false, root},
		{"根自身不放行", root, false, root},
		{"未注入根时根内 subagents 文件维持放行", filepath.Join(root, "proj", "sess", "subagents", "other.jsonl"), true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 直接构造最小 watcher：本判定只依赖 clientName 与采集根，
			// 不触及监听后端，无需文件存在。
			w := &JSONLWatcher{clientName: "workbuddy", workBuddyProjectsDir: tc.projectsDir}
			if got := w.collectableJSONLPath(tc.path); got != tc.want {
				t.Fatalf("collectableJSONLPath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// 受控注入后，接管重枚举与运行期事件都只提交受控文件。监控根存在时首扫不
// 补采存量（startup catch-up 负责），存量形态过滤用「目录树整体移入触发动态
// 接管」驱动：接管重枚举（collectExisting）与 .jsonl 事件共用同一受控判定。
func TestJSONLWatcher_WorkBuddyUncontrolledJSONLNotSubmitted(t *testing.T) {
	root := t.TempDir()
	// 组装暂存区放在监控根之外（另一个临时目录），移入前不会收到任何监听事件。
	staging := t.TempDir()
	stagingProj := filepath.Join(staging, "proj")
	subagents := filepath.Join(stagingProj, "sess", "subagents")
	if err := os.MkdirAll(filepath.Join(subagents, "agent-abc", "tool-results"), 0o755); err != nil {
		t.Fatal(err)
	}
	mainJSONL := filepath.Join(stagingProj, "sess.jsonl")
	agentJSONL := filepath.Join(subagents, "agent-abc.jsonl")
	otherJSONL := filepath.Join(subagents, "other.jsonl")
	toolResultJSONL := filepath.Join(subagents, "agent-abc", "tool-results", "x.jsonl")
	for _, path := range []string{mainJSONL, agentJSONL, otherJSONL, toolResultJSONL} {
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	requests, stop := newWorkBuddyWatcher(t, root)
	defer stop()

	// 树整体移入监控根：移入侧只有顶层目录 Create 事件，树内文件不产生新事件，
	// 接管重枚举按受控判定补采存量。提交路径是移入后的最终路径。
	targetProj := filepath.Join(root, "proj")
	if err := os.Rename(stagingProj, targetProj); err != nil {
		t.Fatal(err)
	}
	targetMain := filepath.Join(targetProj, "sess.jsonl")
	targetAgent := filepath.Join(targetProj, "sess", "subagents", "agent-abc.jsonl")
	targetOther := filepath.Join(targetProj, "sess", "subagents", "other.jsonl")
	targetToolResult := filepath.Join(targetProj, "sess", "subagents", "agent-abc", "tool-results", "x.jsonl")

	// 接管重枚举只提交两个受控文件。两个提交的到达顺序不保证（重枚举顺序与
	// .jsonl 事件可能交错），无序收齐；等待期间出现任何其他路径（含非法形态
	// 文件）的提交立即失败，不再被按序消费静默吞掉。
	if !awaitControlledSubmissions(t, requests, 2*time.Second, targetMain, targetAgent) {
		t.Fatalf("接管重枚举应无序提交主会话日志与合法子代理日志")
	}
	// 随后观察窗内只容忍两个受控路径的幂等重复提交，非法提交立即失败。
	expectOnlyControlledRequests(t, requests, 600*time.Millisecond, targetMain, targetAgent)

	// 运行期写入非受控文件：覆盖 other.jsonl 与 tool-results 下的文件均不触发。
	if err := os.WriteFile(targetOther, []byte(`{"role":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetToolResult, []byte(`{"role":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectNoRequests(t, requests, 800*time.Millisecond)

	// 运行期新写合法子代理日志：正常触发采集，证明过滤只挡形态不符的文件。
	targetAgentDef := filepath.Join(targetProj, "sess", "subagents", "agent-def.jsonl")
	if err := os.WriteFile(targetAgentDef, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 运行期等待同样不吞非预期提交：期间任何其他路径的提交都算失败。
	if !awaitControlledSubmissions(t, requests, 800*time.Millisecond, targetAgentDef) {
		t.Fatalf("合法子代理日志的运行期写入应触发采集")
	}
}
