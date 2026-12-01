package collector

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// agyFXQuietLogger 返回丢弃输出的测试日志器，避免采集过程告警刷屏。
func agyFXQuietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// agyFXNewConfig 构造启用 antigravity、三根指向给定目录的配置；目录传空串
// 表示该端未配置。
func agyFXNewConfig(appDir, cliDir, ideDir string) *config.Config {
	return &config.Config{
		Clients: map[string]config.Client{
			"antigravity": {
				Enabled: true,
				Paths:   map[string]string{"app_dir": appDir, "cli_dir": cliDir, "ide_dir": ideDir},
			},
		},
	}
}

// agyFXNewRoot 在 baseDir 下建名为 name 的数据根目录并创建 brain 骨架，
// 返回根路径。目录名不得以 antigravity-cli / antigravity-backup 结尾，
// 避免触发伴生目录派生与备份目录过滤。
func agyFXNewRoot(t *testing.T, baseDir, name string) string {
	t.Helper()
	root := filepath.Join(baseDir, name)
	if err := os.MkdirAll(filepath.Join(root, "brain"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 同时建好数据根旁的全局配置目录（projects 可为空）：采集器在数据根旁
	// 找不到 config/projects 时会回退到真实主目录，测试不得触碰真实主目录。
	if err := os.MkdirAll(filepath.Join(baseDir, "config", "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

// agyFXWriteTranscriptBody 把正文原样写入会话轨迹文件（不追加换行，
// 供半行用例控制尾行形态）。
func agyFXWriteTranscriptBody(t *testing.T, root, id, body string) {
	t.Helper()
	path := filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript.jsonl")
	agyMTWriteFile(t, path, body)
}

// agyFXWriteTranscript 把多行文本写成标准 JSONL 轨迹（行间 \n、行尾 \n）。
func agyFXWriteTranscript(t *testing.T, root, id string, lines []string) {
	t.Helper()
	agyFXWriteTranscriptBody(t, root, id, strings.Join(lines, "\n")+"\n")
}

// agyFXPlanLine 构造一条 PLANNER_RESPONSE 行；total 为 nil 时不写 total_tokens。
func agyFXPlanLine(t *testing.T, step int, ts, status, model string, in, out, cacheRead, cacheWrite int64, total any) string {
	t.Helper()
	fields := map[string]any{
		"step_index":         step,
		"source":             "planner",
		"type":               "PLANNER_RESPONSE",
		"status":             status,
		"created_at":         ts,
		"model":              model,
		"input_tokens":       in,
		"output_tokens":      out,
		"cache_read_tokens":  cacheRead,
		"cache_write_tokens": cacheWrite,
	}
	if total != nil {
		fields["total_tokens"] = total
	}
	return agyTL(t, fields)
}

// agyFXSeedSummaries 在根下建会话摘要库并写入若干行（新版含 preview 列形态）。
func agyFXSeedSummaries(t *testing.T, root string, rows []agyMTSummaryRow) {
	t.Helper()
	db := agyMTCreateSummariesDB(t, filepath.Join(root, "conversation_summaries.db"), true)
	for _, row := range rows {
		agyMTInsertSummary(t, db, true, row)
	}
}

// agyFXSeedSummaryParents 在根下的会话摘要库建 conversation_parents 表并写入
// child → parent 行；摘要库尚不存在时先建一个没有摘要行的库。
func agyFXSeedSummaryParents(t *testing.T, root string, pairs ...[2]string) {
	t.Helper()
	path := filepath.Join(root, "conversation_summaries.db")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		agyMTCreateSummariesDB(t, path, true)
	}
	db, err := sql.Open("sqlite", sqliteTestURI(t, path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS conversation_parents (conversation_id text, parent_id text)`); err != nil {
		t.Fatal(err)
	}
	for _, pair := range pairs {
		if _, err := db.Exec(`INSERT INTO conversation_parents (conversation_id, parent_id) VALUES (?, ?)`, pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
}

// agyFXSeedSubagent 在父会话目录写子代理描述符文件。
func agyFXSeedSubagent(t *testing.T, root, parentID, subID, conversationID, role string) {
	t.Helper()
	path := filepath.Join(root, "brain", parentID, ".system_generated", "subagents", subID+".json")
	agyMTWriteFile(t, path, agyMTSubagentJSON(conversationID, "generic", role))
}

// agyFXSeedAnnotation 在根下写会话注解文件（用户侧重命名的标题）。
func agyFXSeedAnnotation(t *testing.T, root, id, title string) {
	t.Helper()
	agyMTWriteFile(t, filepath.Join(root, "annotations", id+".pbtxt"),
		fmt.Sprintf("title: %q\n", title))
}

// agyFXSeedAnnotationRaw 把注解 pbtxt 原文写入根下 annotations/<id>.pbtxt，
// 供需要自定义字段（如侧边提问级联）的用例使用。
func agyFXSeedAnnotationRaw(t *testing.T, root, id, content string) {
	t.Helper()
	agyMTWriteFile(t, filepath.Join(root, "annotations", id+".pbtxt"), content)
}

// agyFXFileURI 把测试目录编码成 Antigravity 写入的 file URI，盘符前保留斜杠。
func agyFXFileURI(path string) string {
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}
	return u.String()
}

// agyFXSeedProject 在 configDir/projects 下写项目定义文件。
func agyFXSeedProject(t *testing.T, configDir, id, folderURI string) {
	t.Helper()
	agyMTWriteFile(t, filepath.Join(configDir, "projects", id+".json"), agyMTProjectJSON(id, folderURI))
}

// agyFXNativeStep 伴生库一条模型请求步的测试字段：steps 表行（metadata 内
// 的 generation 引用指向 GenIdx）与对应 gen_metadata 行（档位/底层模型与
// 首字、流式毫秒）。
type agyFXNativeStep struct {
	Idx                       int
	GenIdx                    int64
	Tier, Base                string
	FirstTokenMS, StreamingMS int64
}

// agyFXSeedConversationDB 建伴生库（steps + gen_metadata 两表）并写入各步，
// 完成后 checkpoint 截断并清理 -wal/-shm，使只读打开稳定且不残留附属文件。
func agyFXSeedConversationDB(t *testing.T, path string, steps []agyFXNativeStep) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	seed, err := sql.Open("sqlite", sqliteTestURI(t, path))
	if err != nil {
		t.Fatal(err)
	}
	seed.SetMaxOpenConns(1)
	if _, err := seed.Exec(`CREATE TABLE steps (idx INTEGER NOT NULL, step_type INTEGER NOT NULL, metadata BLOB);
CREATE TABLE gen_metadata (idx INTEGER NOT NULL, data BLOB)`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	for _, s := range steps {
		if _, err := seed.Exec(`INSERT INTO steps (idx, step_type, metadata) VALUES (?, 15, ?)`,
			s.Idx, agyNTGenerationRefBytes(s.GenIdx)); err != nil {
			seed.Close()
			t.Fatal(err)
		}
		data := agyNTGenData(s.Tier, s.Base, s.FirstTokenMS, s.StreamingMS)
		if _, err := seed.Exec(`INSERT INTO gen_metadata (idx, data) VALUES (?, ?)`, s.GenIdx, data); err != nil {
			seed.Close()
			t.Fatal(err)
		}
	}
	if _, err := seed.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	if _, err := seed.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatalf("清理 %s 失败: %v", suffix, err)
		}
	}
}

// agyFXRewindLines 构造撤回重发场景的 10 行轨迹：提问(0 带模型设置)、回答(1)、
// 提问(2)、回答(3/5/7)、提问(8)、回答(9)、提问(8 撤回说明)、回答(9 重发)。
// model 为常规行内模型；lastModel 控制重发行的行内模型（撤回前后两分支均
// 已真实计费）。各步 token 与撤回实测会话一致。
func agyFXRewindLines(t *testing.T, model, lastModel string) []string {
	t.Helper()
	return []string{
		agyTLUser(t, 0, agyPTTime(0), agyPTSetting("None", "Gemini 4 Hydrogen (Low)"), false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", model, 16244, 49, 0, 0, nil),
		agyTLUser(t, 2, agyPTTime(20), "继续", false),
		agyFXPlanLine(t, 3, agyPTTime(30), "DONE", model, 2179, 162, 14195, 0, nil),
		agyFXPlanLine(t, 5, agyPTTime(40), "DONE", model, 2441, 70, 14325, 0, nil),
		agyFXPlanLine(t, 7, agyPTTime(50), "DONE", model, 2248, 37, 14717, 0, nil),
		agyTLUser(t, 8, agyPTTime(60), "这是一条准备撤回的信息", false),
		agyFXPlanLine(t, 9, agyPTTime(70), "DONE", model, 2160, 39, 14916, 0, int64(17115)),
		agyTLUser(t, 8, agyPTTime(80), "“这是一条准备撤回的信息”这条信息已经撤回", false),
		agyFXPlanLine(t, 9, agyPTTime(90), "DONE", lastModel, 2056, 31, 15027, 0, int64(17114)),
	}
}

// agyFXCountByClient 按消息 Client 分组计数。
func agyFXCountByClient(messages []model.Message) map[string]int {
	counts := make(map[string]int)
	for _, m := range messages {
		counts[m.Client]++
	}
	return counts
}

// agyFXMessageByStep 按逻辑步号键查找赢家轨迹中的消息。
func agyFXMessageByStep(messages []model.Message, id string) (model.Message, bool) {
	for _, m := range messages {
		if strings.HasPrefix(m.ID, id+":at:") {
			return m, true
		}
	}
	return model.Message{}, false
}

// agyFXSessionByID 按 ID 查会话。
func agyFXSessionByID(sessions []model.Session, id string) (model.Session, bool) {
	for _, s := range sessions {
		if s.ID == id {
			return s, true
		}
	}
	return model.Session{}, false
}
