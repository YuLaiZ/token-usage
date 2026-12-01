package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/YuLaiZ/token-usage/internal/config"
)

// Antigravity 守护进程端到端：仅启用 antigravity 的配置下启动 Run，startup
// catch-up 落库初始轨迹，周期轮询跟随轨迹追加，重启实例不重复写。全部数据
// （DataDir、日志、轨迹根、实例标识）都在 t.TempDir() 下，不触碰真实用户目录
// 与真实守护进程。

// agyDEPlanLine 构造一条已定稿（DONE）的模型请求轨迹行。
func agyDEPlanLine(t *testing.T, step int, ts, model string, in, out int64) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"step_index":        step,
		"source":            "planner",
		"type":              "PLANNER_RESPONSE",
		"status":            "DONE",
		"created_at":        ts,
		"model":             model,
		"input_tokens":      in,
		"output_tokens":     out,
		"cache_read_tokens": int64(0),
		"total_tokens":      in + out,
	})
	if err != nil {
		t.Fatalf("构造轨迹行失败: %v", err)
	}
	return string(b)
}

// agyDEUserLine 构造一条用户提问轨迹行（标题兜底的来源）。
func agyDEUserLine(t *testing.T, step int, ts, text string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"step_index":   step,
		"source":       "user",
		"type":         "USER_INPUT",
		"status":       "DONE",
		"created_at":   ts,
		"content":      text,
		"total_tokens": 0,
	})
	if err != nil {
		t.Fatalf("构造轨迹行失败: %v", err)
	}
	return string(b)
}

// agyDEWriteTranscript 写会话轨迹 JSONL（行间 \n、行尾 \n）。
func agyDEWriteTranscript(t *testing.T, root, id string, lines []string) {
	t.Helper()
	path := filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	body := ""
	for _, line := range lines {
		body += line + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
}

// agyDEAppendTranscriptLine 向会话轨迹追加一行（模拟客户端续写）。
func agyDEAppendTranscriptLine(t *testing.T, root, id, line string) {
	t.Helper()
	path := filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		f.Close()
		t.Fatalf("append transcript: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
}

// agyDECountMessages 只读打开守护进程 DataDir 下的 usage.db 统计 Antigravity
// App 消息数；库未建好或表缺失时返回 -1，由等待循环继续轮询。
func agyDECountMessages(t *testing.T, dataDir string) int {
	t.Helper()
	conn, err := sql.Open("sqlite", filepath.Join(dataDir, "usage.db"))
	if err != nil {
		return -1
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE client = 'Antigravity App'`).Scan(&n); err != nil {
		return -1
	}
	return n
}

// agyDEWaitMessages 在死限内轮询直到消息数达到 want。
func agyDEWaitMessages(t *testing.T, dataDir string, want int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if got := agyDECountMessages(t, dataDir); got == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %d antigravity messages, got %d", want, agyDECountMessages(t, dataDir))
}

func TestAntigravityDaemonEndToEnd(t *testing.T) {
	home := t.TempDir()
	gemini := filepath.Join(home, ".gemini")
	appRoot := filepath.Join(gemini, "antigravity")
	// CLI/IDE 两端本用例不使用；路径必须显式指向临时下不存在的子目录，
	// 绝不留空（避免回退到真实主目录）。数据根旁的 config/projects 同样必须
	// 存在，否则采集器会回退读真实主目录。
	cliRoot := filepath.Join(home, "unused-cli")
	ideRoot := filepath.Join(home, "unused-ide")
	if err := os.MkdirAll(filepath.Join(gemini, "config", "projects"), 0o755); err != nil {
		t.Fatalf("mkdir config/projects: %v", err)
	}

	ts1 := time.Unix(1795824000, 0).UTC().Format(time.RFC3339)
	ts2 := time.Unix(1795824010, 0).UTC().Format(time.RFC3339)
	ts3 := time.Unix(1795824020, 0).UTC().Format(time.RFC3339)
	agyDEWriteTranscript(t, appRoot, "sess-daemon", []string{
		agyDEUserLine(t, 0, ts1, "守护进程场景首问"),
		agyDEPlanLine(t, 1, ts1, "gemini-3-pro", 1000, 100),
	})

	cfg := &config.Config{
		DataDir: filepath.Join(home, "data"),
		Clients: map[string]config.Client{
			"antigravity": {Enabled: true, Paths: map[string]string{
				"app_dir": appRoot,
				"cli_dir": cliRoot,
				"ide_dir": ideRoot,
			}},
		},
		Daemon: config.DaemonConfig{PollInterval: 1},
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}

	runOnce := func(instanceID string) (context.CancelFunc, <-chan error, <-chan struct{}) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		ready := make(chan struct{})
		go func() {
			done <- Run(ctx, cfg, RunOptions{
				InstanceID: instanceID,
				OnDaemonLockCommit: func() error {
					close(ready)
					return nil
				},
				OpenResources: openTestResources(t, nil),
			})
		}()
		return cancel, done, ready
	}

	cancel, done, ready := runOnce("agy-e2e-1")
	<-ready
	// startup catch-up 全扫把初始轨迹落库。
	agyDEWaitMessages(t, cfg.DataDir, 1)

	// 周期轮询（PollInterval=1s）跟随轨迹追加落库新消息。
	agyDEAppendTranscriptLine(t, appRoot, "sess-daemon",
		agyDEPlanLine(t, 2, ts2, "gemini-3-pro", 2000, 200))
	agyDEWaitMessages(t, cfg.DataDir, 2)

	cancel()
	if err := <-done; err != nil && err != context.Canceled {
		t.Fatalf("first run: %v", err)
	}

	// 重启：文件不变时不得重复写。
	cancel2, done2, ready2 := runOnce("agy-e2e-2")
	<-ready2
	time.Sleep(1500 * time.Millisecond)
	if got := agyDECountMessages(t, cfg.DataDir); got != 2 {
		t.Fatalf("restart duplicated rows: %d", got)
	}

	// 追加第三条 PR（ts3 保持时刻递增形态），验证重启后的实例继续采集。
	agyDEAppendTranscriptLine(t, appRoot, "sess-daemon",
		agyDEPlanLine(t, 3, ts3, "gemini-3-pro", 3000, 300))
	agyDEWaitMessages(t, cfg.DataDir, 3)

	cancel2()
	if err := <-done2; err != nil && err != context.Canceled {
		t.Fatalf("second run: %v", err)
	}
}
