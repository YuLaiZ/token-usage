package cli

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectAllAntigravityMissingUsage(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "antigravity")
	data := filepath.Join(dir, "usage")
	home := setupHomeConfig(t, fmt.Sprintf("data_dir = %q\n[clients.antigravity]\nenabled = true\n[clients.antigravity.paths]\napp_dir = %q\ncli_dir = %q\nide_dir = %q\n",
		data, app, filepath.Join(dir, "unused-cli"), filepath.Join(dir, "unused-ide")))
	const id = "00000000-0000-4000-8000-000000000001"
	logs := filepath.Join(app, "brain", id, ".system_generated", "logs")
	for _, dir := range []string{data, logs, filepath.Join(dir, "config", "projects"), filepath.Join(app, "conversations")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	trace := strings.Join([]string{
		"{\"step_index\":1,\"type\":\"PLANNER_RESPONSE\",\"status\":\"DONE\",\"created_at\":\"2026-11-28T00:00:00Z\",\"input_tokens\":20}",
		"{\"step_index\":2,\"type\":\"PLANNER_RESPONSE\",\"status\":\"DONE\",\"created_at\":\"2026-11-28T00:00:01Z\"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(logs, "transcript.jsonl"), []byte(trace), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		if err, out, stderr := executeRootWithHome(t, home, "collect", "all", "--client", "antigravity"); err != nil {
			t.Fatalf("collect all: %v\n%s\n%s", err, out, stderr)
		}
	}
	run()
	usage, err := sql.Open("sqlite", filepath.Join(data, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer usage.Close()
	assertUsage := func(wantCount, wantTokens int) int {
		t.Helper()
		var count, tokens, schema int
		if err := usage.QueryRow("SELECT count(*),sum(total_tokens) FROM messages").Scan(&count, &tokens); err != nil {
			t.Fatal(err)
		}
		if count != wantCount || tokens != wantTokens {
			t.Fatalf("want (%d, %d), got (%d, %d)", wantCount, wantTokens, count, tokens)
		}
		if err := usage.QueryRow("PRAGMA user_version").Scan(&schema); err != nil {
			t.Fatal(err)
		}
		return schema
	}
	version := assertUsage(1, 20)
	native, err := sql.Open("sqlite", filepath.Join(app, "conversations", id+".db"))
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	for _, statement := range []string{
		"CREATE TABLE trajectory_meta (trajectory_id TEXT, cascade_id TEXT, trajectory_type INTEGER)",
		"CREATE TABLE parent_references (idx INTEGER PRIMARY KEY, data BLOB)",
		"CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, metadata BLOB)",
		"CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB)",
	} {
		if _, err := native.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := native.Exec("INSERT INTO trajectory_meta VALUES (?, ?, 4)", "1"+id[1:], id); err != nil {
		t.Fatal(err)
	}
	meta := binary.AppendUvarint([]byte{8}, 1795824001)
	meta = append([]byte{10, byte(len(meta))}, meta...)
	meta = append(meta, 74, 4, 16, 60, 24, 7)
	meta = binary.AppendUvarint(meta, 20<<3|2)
	meta = append(meta, byte(len(id)+2), 34, byte(len(id)))
	meta = append(meta, id...)
	if _, err := native.Exec("INSERT INTO steps VALUES (2, 15, 3, ?)", meta); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		run()
		if after := assertUsage(2, 87); after != version {
			t.Fatalf("schema version changed from %d to %d", version, after)
		}
	}
}
