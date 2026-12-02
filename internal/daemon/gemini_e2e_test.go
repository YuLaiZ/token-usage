package daemon

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/model"
	"github.com/YuLaiZ/token-usage/internal/runmeta"
)

func TestGeminiG10DaemonEndToEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GEMINI_CLI_HOME", home)
	project := filepath.Join(home, ".gemini", "tmp", "checkout")
	path := filepath.Join(project, "chats", "session-2026-10-02T20-00-43e9a052.jsonl")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(path, `{"sessionId":"43e9a052-5d91-4d49-90af-ed1ede51bb92","projectHash":"checkout","startTime":"2026-10-02T20:00:00Z"}
{"id":"u","type":"user","content":[{"text":"What changed in checkout?"}]}
{"id":"m1","type":"gemini","timestamp":"2026-10-02T20:00:02.124Z","model":"gemini-2.5-pro","tokens":{"input":80,"output":12,"cached":20,"thoughts":5,"tool":3,"total":100}}
`)
	cfg := &config.Config{
		DataDir: filepath.Join(home, "data"),
		Clients: map[string]config.Client{"gemini": {Enabled: true}},
		Daemon:  config.DaemonConfig{PollInterval: 3600},
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(cfg config.Config, instanceID string) func() {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		var runErr error
		go func() {
			defer close(done)
			runErr = Run(ctx, &cfg, RunOptions{InstanceID: instanceID, OpenResources: openTestResources(t, nil)})
		}()
		stop := func() {
			t.Helper()
			cancel()
			select {
			case <-done:
				if runErr != nil && !errors.Is(runErr, context.Canceled) {
					t.Errorf("daemon %s: %v", instanceID, runErr)
				}
			case <-time.After(10 * time.Second):
				t.Errorf("daemon %s 退出超时", instanceID)
			}
		}
		t.Cleanup(stop)
		if st := waitForRuntimeStateCatchUp(t, runmeta.StatePath(cfg.DataDir), phaseSucceeded, 10*time.Second); st == nil {
			t.Fatal("启动补采没有完成")
		}
		return stop
	}

	conn, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	type ledger struct {
		count, total   int64
		title, project string
	}
	read := func() (ledger, error) {
		var got ledger
		err := conn.QueryRow(`SELECT COUNT(m.id), COALESCE(SUM(m.total_tokens), 0),
		       COALESCE(MAX(s.title), ''), COALESCE(MAX(m.project), '')
			FROM messages m JOIN sessions s ON s.client = m.client AND s.id = m.session_id
			WHERE m.client = ? AND m.provider = 'Google'`, model.ClientGeminiCLI).
			Scan(&got.count, &got.total, &got.title, &got.project)
		return got, err
	}
	initial := ledger{1, 100, "What changed in checkout?", ""}
	stop := run(*cfg, "gemini-startup")
	if got, err := read(); err != nil || got != initial {
		t.Fatalf("启动补采得到 %+v, err=%v，期望 %+v", got, err, initial)
	}
	stop()

	cfg.Daemon.PollInterval = 1
	run(*cfg, "gemini-poll")
	if got, err := read(); err != nil || got != initial {
		t.Fatalf("重启补采应幂等，得到 %+v, err=%v", got, err)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString(`{"id":"m1","type":"gemini","timestamp":"2026-10-03T20:00:00Z","model":"gemini-2.5-pro","tokens":{"input":83,"output":12,"cached":20,"thoughts":5,"tool":3,"total":103}}
{"$rewindTo":"u"}
{"id":"m2","type":"gemini","timestamp":"2026-10-02T20:00:03Z","tokens":{"input":8,"output":5,"total":13}}
{"$set":{"summary":"Checkout follow-up"}}
`)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	wait := func(want ledger) {
		t.Helper()
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) {
			if got, err := read(); err == nil && got == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		got, err := read()
		t.Fatalf("周期采集得到 %+v, err=%v，期望 %+v", got, err, want)
	}
	wait(ledger{2, 116, "Checkout follow-up", ""})
	write(filepath.Join(project, ".project_root"), "/workspace/relocated\n")
	wait(ledger{2, 116, "Checkout follow-up", "relocated"})
	var correctedDate string
	newDate := time.Date(2026, 10, 3, 20, 0, 0, 0, time.UTC).Local().Format(time.DateOnly)
	if err := conn.QueryRow(`SELECT date FROM messages WHERE client = ? AND id = ?`,
		model.ClientGeminiCLI, "43e9a052-5d91-4d49-90af-ed1ede51bb92:m1").Scan(&correctedDate); err != nil || correctedDate != newDate {
		t.Fatalf("同 ID 消息日期 = %q, err=%v，期望 %q", correctedDate, err, newDate)
	}
	var outdated int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM messages WHERE client = ? AND project <> 'relocated'`,
		model.ClientGeminiCLI).Scan(&outdated); err != nil || outdated != 0 {
		t.Fatalf("历史请求仍有旧项目归属: %d，err=%v", outdated, err)
	}
}
