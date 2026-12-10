package collector

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// agyDTConfig 构造仅含一个客户端条目的配置，paths 为其路径表。
func agyDTConfig(paths map[string]string) *config.Config {
	return &config.Config{
		Clients: map[string]config.Client{
			"antigravity": {Enabled: true, Paths: paths},
		},
	}
}

// agyDTDefaultPaths 返回三端数据根的默认配置形态（~/ 前缀，待展开）。
func agyDTDefaultPaths() map[string]string {
	return map[string]string{
		"app_dir": "~/.gemini/antigravity",
		"cli_dir": "~/.gemini/antigravity-cli",
		"ide_dir": "~/.gemini/antigravity-ide",
	}
}

func agyDTMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("创建目录 %s 失败: %v", path, err)
	}
}

func agyDTWrite(t *testing.T, path, content string) {
	t.Helper()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建父目录 %s 失败: %v", dir, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写文件 %s 失败: %v", path, err)
	}
}

func agyDTSymlink(t *testing.T, target, link string) {
	t.Helper()
	dir := filepath.Dir(link)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建软链父目录 %s 失败: %v", dir, err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("创建软链 %s -> %s 失败: %v", link, target, err)
	}
}

// agyDTSessionLogs 在 root/brain/<id>/.system_generated/logs 下写入指定轨迹文件。
func agyDTSessionLogs(t *testing.T, root, id string, files ...string) {
	t.Helper()
	for _, name := range files {
		agyDTWrite(t, filepath.Join(root, "brain", id, ".system_generated", "logs", name), "{}\n")
	}
}

func agyDTSkipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("符号链接用例在 windows 上跳过")
	}
}

func agyDTRootPaths(roots []agyRoot) []string {
	paths := make([]string, 0, len(roots))
	for _, r := range roots {
		paths = append(paths, r.Path)
	}
	return paths
}

func agyDTAssertRoots(t *testing.T, got, want []agyRoot) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("roots = %d 个 %v, want %d 个", len(got), agyDTRootPaths(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("roots[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func agyDTDiscoverRoots(t *testing.T, cfg *config.Config, home string) []agyRoot {
	t.Helper()
	roots, err := discoverAgyRoots(cfg, home)
	if err != nil {
		t.Fatalf("发现 Antigravity 数据根: %v", err)
	}
	return roots
}

func TestAntigravityDiscoverDefaultRoots(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home := t.TempDir()
	roots := agyDTDiscoverRoots(t, agyDTConfig(agyDTDefaultPaths()), home)
	agyDTAssertRoots(t, roots, []agyRoot{
		{Path: filepath.Join(home, ".gemini", "antigravity"), Client: model.ClientAntigravityApp, Priority: agyPriorityApp},
		{Path: filepath.Join(home, ".gemini", "antigravity-cli"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIMain},
		{Path: filepath.Join(home, ".gemini", "antigravity-acp"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIACP},
		{Path: filepath.Join(home, ".gemini", "antigravity-ide"), Client: model.ClientAntigravityIDE, Priority: agyPriorityIDE},
	})

	if got := agyDTDiscoverRoots(t, nil, home); got != nil {
		t.Fatalf("nil 配置应返回 nil, got %v", agyDTRootPaths(got))
	}
	if got := agyDTDiscoverRoots(t, &config.Config{}, home); got != nil {
		t.Fatalf("缺少 antigravity 配置应返回 nil, got %v", agyDTRootPaths(got))
	}
}

func TestAntigravityDiscoverCompanionRoots(t *testing.T) {
	agyDTSkipWindows(t)
	home := t.TempDir()
	t3Home := filepath.Join(t.TempDir(), "t3home")

	agyDTMkdir(t, filepath.Join(home, ".cc-switch", "agy", "alpha", "antigravity-cli"))
	agyDTMkdir(t, filepath.Join(home, ".cc-switch", "agy", "beta", "antigravity-cli"))
	// 符号链接项与普通文件项都必须被跳过。
	agyDTSymlink(t, filepath.Join(home, ".cc-switch", "agy", "alpha"), filepath.Join(home, ".cc-switch", "agy", "linked"))
	agyDTWrite(t, filepath.Join(home, ".cc-switch", "agy", "plainfile"), "not-a-dir")
	agyDTMkdir(t, filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "inst1", "antigravity-acp"))
	agyDTMkdir(t, filepath.Join(home, ".t3", "dev", "providers", "antigravity", "inst2", "antigravity-acp"))
	agyDTMkdir(t, filepath.Join(t3Home, "userdata", "providers", "antigravity", "x", "antigravity-acp"))
	t.Setenv("T3CODE_HOME", t3Home)

	roots := agyDTDiscoverRoots(t, agyDTConfig(agyDTDefaultPaths()), home)
	agyDTAssertRoots(t, roots, []agyRoot{
		{Path: filepath.Join(home, ".gemini", "antigravity"), Client: model.ClientAntigravityApp, Priority: agyPriorityApp},
		{Path: filepath.Join(home, ".gemini", "antigravity-cli"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIMain},
		{Path: filepath.Join(home, ".gemini", "antigravity-acp"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIACP},
		{Path: filepath.Join(home, ".cc-switch", "agy", "alpha", "antigravity-cli"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLICCSwitch},
		{Path: filepath.Join(home, ".cc-switch", "agy", "beta", "antigravity-cli"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLICCSwitch},
		{Path: filepath.Join(t3Home, "userdata", "providers", "antigravity", "x", "antigravity-acp"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIT3},
		{Path: filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "inst1", "antigravity-acp"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIT3},
		{Path: filepath.Join(home, ".t3", "dev", "providers", "antigravity", "inst2", "antigravity-acp"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIT3},
		{Path: filepath.Join(home, ".gemini", "antigravity-ide"), Client: model.ClientAntigravityIDE, Priority: agyPriorityIDE},
	})
}

func TestAntigravityDiscoverT3HomeDedup(t *testing.T) {
	home := t.TempDir()
	t3 := filepath.Join(home, ".t3")
	agyDTMkdir(t, filepath.Join(t3, "userdata", "providers", "antigravity", "inst1", "antigravity-acp"))
	agyDTMkdir(t, filepath.Join(t3, "dev", "providers", "antigravity", "inst2", "antigravity-acp"))
	// T3CODE_HOME 与 home/.t3 指向同一目录：去重后实例各只出现一次。
	t.Setenv("T3CODE_HOME", t3)

	roots := agyDTDiscoverRoots(t, agyDTConfig(agyDTDefaultPaths()), home)
	var t3Roots []agyRoot
	for _, r := range roots {
		if strings.HasPrefix(r.Path, t3+string(filepath.Separator)) {
			t3Roots = append(t3Roots, r)
		}
	}
	agyDTAssertRoots(t, t3Roots, []agyRoot{
		{Path: filepath.Join(t3, "userdata", "providers", "antigravity", "inst1", "antigravity-acp"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIT3},
		{Path: filepath.Join(t3, "dev", "providers", "antigravity", "inst2", "antigravity-acp"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIT3},
	})
}

func TestAntigravityDiscoverNonDefaultCLIIsolatesCompanions(t *testing.T) {
	home := t.TempDir()
	tmp := t.TempDir()
	// home 下预置伴生目录；cli_dir 非默认时它们不应被派生。
	agyDTMkdir(t, filepath.Join(home, ".cc-switch", "agy", "alpha", "antigravity-cli"))
	agyDTMkdir(t, filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "inst1", "antigravity-acp"))
	t.Setenv("T3CODE_HOME", "")

	cfg := agyDTConfig(map[string]string{
		"app_dir": "~/.gemini/antigravity",
		"cli_dir": filepath.Join(tmp, ".gemini", "antigravity-cli"),
		"ide_dir": "~/.gemini/antigravity-ide",
	})
	roots := agyDTDiscoverRoots(t, cfg, home)
	agyDTAssertRoots(t, roots, []agyRoot{
		{Path: filepath.Join(home, ".gemini", "antigravity"), Client: model.ClientAntigravityApp, Priority: agyPriorityApp},
		{Path: filepath.Join(tmp, ".gemini", "antigravity-cli"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIMain},
		{Path: filepath.Join(tmp, ".gemini", "antigravity-acp"), Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIACP},
		{Path: filepath.Join(home, ".gemini", "antigravity-ide"), Client: model.ClientAntigravityIDE, Priority: agyPriorityIDE},
	})
}

func TestAntigravityDiscoverBackupAndDedup(t *testing.T) {
	agyDTSkipWindows(t)

	t.Run("配置直指备份目录", func(t *testing.T) {
		home := t.TempDir()
		agyDTMkdir(t, filepath.Join(home, ".gemini", "antigravity-backup"))
		roots := agyDTDiscoverRoots(t, agyDTConfig(map[string]string{
			"app_dir": "~/.gemini/antigravity-backup",
		}), home)
		if len(roots) != 0 {
			t.Fatalf("备份根应被跳过, got %v", agyDTRootPaths(roots))
		}
	})

	t.Run("软链解析到备份目录", func(t *testing.T) {
		tmp := t.TempDir()
		backup := filepath.Join(tmp, "antigravity-backup")
		agyDTMkdir(t, backup)
		agyDTSymlink(t, backup, filepath.Join(tmp, "alias"))
		roots := agyDTDiscoverRoots(t, agyDTConfig(map[string]string{
			"app_dir": filepath.Join(tmp, "alias"),
		}), t.TempDir())
		if len(roots) != 0 {
			t.Fatalf("软链解析后指向备份目录的根应被跳过, got %v", agyDTRootPaths(roots))
		}
	})

	t.Run("软链同物理目录去重", func(t *testing.T) {
		tmp := t.TempDir()
		physical := filepath.Join(tmp, "physical")
		agyDTMkdir(t, physical)
		agyDTSymlink(t, physical, filepath.Join(tmp, "link-a"))
		agyDTSymlink(t, physical, filepath.Join(tmp, "link-b"))
		roots := agyDTDiscoverRoots(t, agyDTConfig(map[string]string{
			"app_dir": filepath.Join(tmp, "link-a"),
			"ide_dir": filepath.Join(tmp, "link-b"),
		}), t.TempDir())
		agyDTAssertRoots(t, roots, []agyRoot{
			{Path: filepath.Join(tmp, "link-a"), Client: model.ClientAntigravityApp, Priority: agyPriorityApp},
		})
	})

	t.Run("空白与点路径跳过", func(t *testing.T) {
		roots := agyDTDiscoverRoots(t, agyDTConfig(map[string]string{
			"app_dir": "   ",
			"cli_dir": "",
			"ide_dir": ".",
		}), t.TempDir())
		if len(roots) != 0 {
			t.Fatalf("空白与 . 路径应跳过, got %v", agyDTRootPaths(roots))
		}
	})

	t.Run("空 cli 不派生伴生", func(t *testing.T) {
		home := t.TempDir()
		agyDTMkdir(t, filepath.Join(home, ".cc-switch", "agy", "alpha", "antigravity-cli"))
		agyDTMkdir(t, filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "inst1", "antigravity-acp"))
		t.Setenv("T3CODE_HOME", "")
		roots := agyDTDiscoverRoots(t, agyDTConfig(map[string]string{
			"app_dir": "~/.gemini/antigravity",
			"cli_dir": "",
			"ide_dir": "~/.gemini/antigravity-ide",
		}), home)
		agyDTAssertRoots(t, roots, []agyRoot{
			{Path: filepath.Join(home, ".gemini", "antigravity"), Client: model.ClientAntigravityApp, Priority: agyPriorityApp},
			{Path: filepath.Join(home, ".gemini", "antigravity-ide"), Client: model.ClientAntigravityIDE, Priority: agyPriorityIDE},
		})
	})
}

func TestAntigravityDiscoverExpandHome(t *testing.T) {
	home := "/home/u"
	cases := []struct {
		path string
		home string
		want string
	}{
		{"~/a/b", home, filepath.Join(home, "a", "b")},
		{"~", home, home},
		{"/abs", home, "/abs"},
		{"", home, ""},
		{"~/a/b", "", "~/a/b"},
	}
	for _, tc := range cases {
		if got := agyExpandHome(tc.path, tc.home); got != tc.want {
			t.Fatalf("agyExpandHome(%q, %q) = %q, want %q", tc.path, tc.home, got, tc.want)
		}
	}
}

func TestAntigravityDiscoverValidSessionID(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{"3f2b9c1a-7c2d-4e5f-8a9b-0c1d2e3f4a5b", true},
		{"tempmediaStorage", true}, // 字符规则合法；实际排除由枚举层负责
		{"abc-123", true},
		{"bad_id", false},
		{"has space", false},
		{"会话1", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := validAgySessionID(tc.id); got != tc.want {
			t.Fatalf("validAgySessionID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

func TestAntigravityDiscoverIsWithinDir(t *testing.T) {
	dir := filepath.Join("/a", "antigravity")
	cases := []struct {
		dir    string
		target string
		want   bool
	}{
		{dir, dir, true},
		{dir, filepath.Join(dir, "brain", "x"), true},
		{dir, filepath.Join("/a", "antigravity-backup"), false},
		{dir, dir + "x", false},
		{dir, filepath.Join("/b", "antigravity"), false},
	}
	for _, tc := range cases {
		if got := agyIsWithinDir(tc.dir, tc.target); got != tc.want {
			t.Fatalf("agyIsWithinDir(%q, %q) = %v, want %v", tc.dir, tc.target, got, tc.want)
		}
	}
}

func TestAntigravityDiscoverListSessionsNoBrain(t *testing.T) {
	root := t.TempDir()
	sessions, ids, errIDs, warnings, err := listAgyRootSessions(root)
	if err != nil {
		t.Fatalf("brain 不存在应无错, err = %v", err)
	}
	if len(sessions) != 0 || len(ids) != 0 || len(errIDs) != 0 || len(warnings) != 0 {
		t.Fatalf("应全部零值, sessions=%d ids=%d errIDs=%d warnings=%d",
			len(sessions), len(ids), len(errIDs), len(warnings))
	}
}

func TestAntigravityDiscoverListSessionsBrainIsFile(t *testing.T) {
	root := t.TempDir()
	agyDTWrite(t, filepath.Join(root, "brain"), "not a dir")
	_, _, _, _, err := listAgyRootSessions(root)
	if err == nil {
		t.Fatalf("brain 为普通文件应返回 error")
	}
}

func TestAntigravityDiscoverListSessionsTranscriptSelection(t *testing.T) {
	// 探测顺序与目录筛选：无轨迹目录留在 ids、非法名与非会话目录被排除。
	root := t.TempDir()
	agyDTSessionLogs(t, root, "sess-a", "transcript.jsonl")
	agyDTSessionLogs(t, root, "sess-b", "transcript_full.jsonl")
	agyDTMkdir(t, filepath.Join(root, "brain", "sess-c", ".system_generated", "logs"))
	agyDTMkdir(t, filepath.Join(root, "brain", "tempmediaStorage"))
	agyDTWrite(t, filepath.Join(root, "brain", "tempmediaStorage", "transcript.jsonl"), "{}")
	agyDTMkdir(t, filepath.Join(root, "brain", ".hidden"))
	agyDTMkdir(t, filepath.Join(root, "brain", "bad_id"))

	sessions, ids, errIDs, warnings, err := listAgyRootSessions(root)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("sessions = %d 个 %v, want 2 个", len(sessions), sessions)
	}
	if sessions[0].ID != "sess-a" ||
		!strings.HasSuffix(sessions[0].TranscriptPath, filepath.Join("logs", "transcript.jsonl")) {
		t.Fatalf("sessions[0] = %+v, want sess-a 取 transcript.jsonl", sessions[0])
	}
	if sessions[1].ID != "sess-b" ||
		!strings.HasSuffix(sessions[1].TranscriptPath, filepath.Join("logs", "transcript_full.jsonl")) {
		t.Fatalf("sessions[1] = %+v, want sess-b 取 transcript_full.jsonl", sessions[1])
	}
	if !reflect.DeepEqual(ids, []string{"sess-a", "sess-b", "sess-c"}) {
		t.Fatalf("ids = %v, want [sess-a sess-b sess-c]", ids)
	}
	if len(errIDs) != 0 || len(warnings) != 0 {
		t.Fatalf("errIDs = %v, warnings = %v, want 均为空", errIDs, warnings)
	}

	// 两个轨迹并存时取紧凑版 transcript.jsonl。
	root2 := t.TempDir()
	agyDTSessionLogs(t, root2, "sess-c", "transcript.jsonl", "transcript_full.jsonl")
	sessions2, ids2, _, _, err2 := listAgyRootSessions(root2)
	if err2 != nil {
		t.Fatalf("err = %v", err2)
	}
	if len(sessions2) != 1 || sessions2[0].ID != "sess-c" ||
		!strings.HasSuffix(sessions2[0].TranscriptPath, filepath.Join("logs", "transcript.jsonl")) {
		t.Fatalf("sessions = %v, want sess-c 取 transcript.jsonl", sessions2)
	}
	if !reflect.DeepEqual(ids2, []string{"sess-c"}) {
		t.Fatalf("ids = %v, want [sess-c]", ids2)
	}
}

func TestAntigravityDiscoverListSessionsSymlinkBounds(t *testing.T) {
	agyDTSkipWindows(t)
	root := t.TempDir()
	outside := t.TempDir() // 根外区域，模拟升级备份目录

	// 轨迹软链指向根外：不进 sessions，记一条含路径的告警。
	outLogs := filepath.Join(outside, "antigravity-backup", "brain", "sess-out", ".system_generated", "logs")
	agyDTWrite(t, filepath.Join(outLogs, "transcript.jsonl"), "{}")
	agyDTSymlink(t,
		filepath.Join(outLogs, "transcript.jsonl"),
		filepath.Join(root, "brain", "sess-out", ".system_generated", "logs", "transcript.jsonl"))

	// 轨迹软链指向根内：正常采集。
	agyDTWrite(t, filepath.Join(root, "shared", "real.jsonl"), "{}")
	agyDTSymlink(t,
		filepath.Join(root, "shared", "real.jsonl"),
		filepath.Join(root, "brain", "sess-in", ".system_generated", "logs", "transcript.jsonl"))

	// 会话目录本身是指向根内另一目录的软链：正常采集。
	agyDTWrite(t, filepath.Join(root, "store", "real-session-dir", ".system_generated", "logs", "transcript.jsonl"), "{}")
	agyDTSymlink(t,
		filepath.Join(root, "store", "real-session-dir"),
		filepath.Join(root, "brain", "sess-link"))

	sessions, ids, errIDs, warnings, err := listAgyRootSessions(root)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], filepath.Join(root, "brain", "sess-out")) {
		t.Fatalf("warnings = %v, want 恰 1 条且含越界会话路径", warnings)
	}
	if !reflect.DeepEqual(ids, []string{"sess-in", "sess-link", "sess-out"}) {
		t.Fatalf("ids = %v, want [sess-in sess-link sess-out]", ids)
	}
	if len(sessions) != 2 || sessions[0].ID != "sess-in" || sessions[1].ID != "sess-link" {
		t.Fatalf("sessions = %v, want [sess-in sess-link]", sessions)
	}
	if len(errIDs) != 0 {
		t.Fatalf("errIDs = %v, want 空", errIDs)
	}
}

func TestAntigravityDiscoverListSessionsMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	sessions, ids, errIDs, warnings, err := listAgyRootSessions(root)
	if err != nil {
		t.Fatalf("根不存在应无错, err = %v", err)
	}
	if len(sessions) != 0 || len(ids) != 0 || len(errIDs) != 0 || len(warnings) != 0 {
		t.Fatalf("应全部零值, sessions=%d ids=%d errIDs=%d warnings=%d",
			len(sessions), len(ids), len(errIDs), len(warnings))
	}
}

func TestAntigravityDiscoverListSessionsRootUnresolvable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows 把路径中间组件不是目录报作 NotExist，无法触发根解析的非 NotExist 失败路径")
	}
	// 根路径的父组件是普通文件：根解析得到非 NotExist 错误，应整轮报错。
	base := t.TempDir()
	agyDTWrite(t, filepath.Join(base, "blocker"), "not a dir")
	root := filepath.Join(base, "blocker", "antigravity")
	_, _, _, _, err := listAgyRootSessions(root)
	if err == nil {
		t.Fatalf("根解析遇非 NotExist 错误应返回 error")
	}
}

func TestAntigravityDiscoverListSessionsSessionDirStatFailed(t *testing.T) {
	agyDTSkipWindows(t)
	// 会话目录是指向「普通文件/子路径」的软链：Stat 得到非 NotExist 错误，
	// 该会话应记入 errIDs 冻结，且不进 ids。
	root := t.TempDir()
	agyDTWrite(t, filepath.Join(root, "plain"), "not a dir")
	agyDTSymlink(t, filepath.Join(root, "plain", "sub"), filepath.Join(root, "brain", "sess-x"))
	agyDTSessionLogs(t, root, "sess-ok", "transcript.jsonl")

	sessions, ids, errIDs, warnings, err := listAgyRootSessions(root)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(errIDs, []string{"sess-x"}) {
		t.Fatalf("errIDs = %v, want [sess-x]", errIDs)
	}
	if !reflect.DeepEqual(ids, []string{"sess-ok"}) {
		t.Fatalf("ids = %v, want [sess-ok]", ids)
	}
	if len(sessions) != 1 || sessions[0].ID != "sess-ok" {
		t.Fatalf("sessions = %v, want [sess-ok]", sessions)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want 空", warnings)
	}
}

func TestAntigravityDiscoverListSessionsTranscriptStatFailed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows 把路径中间组件不是目录报作 NotExist，无法触发轨迹候选的非 NotExist 失败路径")
	}
	// .system_generated 是普通文件：两个轨迹候选的 Stat 都得到非 NotExist
	// 错误，该会话应记入 errIDs 冻结且只记一次。
	root := t.TempDir()
	agyDTMkdir(t, filepath.Join(root, "brain", "sess-y"))
	agyDTWrite(t, filepath.Join(root, "brain", "sess-y", ".system_generated"), "not a dir")
	agyDTSessionLogs(t, root, "sess-ok", "transcript.jsonl")

	sessions, ids, errIDs, _, err := listAgyRootSessions(root)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(errIDs, []string{"sess-y"}) {
		t.Fatalf("errIDs = %v, want [sess-y]（同一会话只记一次）", errIDs)
	}
	if !reflect.DeepEqual(ids, []string{"sess-ok", "sess-y"}) {
		t.Fatalf("ids = %v, want [sess-ok sess-y]", ids)
	}
	if len(sessions) != 1 || sessions[0].ID != "sess-ok" {
		t.Fatalf("sessions = %v, want [sess-ok]", sessions)
	}
}

func TestAntigravityDiscoverListSessionsDanglingSessionDir(t *testing.T) {
	agyDTSkipWindows(t)
	// 悬空软链（NotExist）：仍静默跳过，不记 errIDs。
	root := t.TempDir()
	agyDTSymlink(t, filepath.Join(root, "nowhere"), filepath.Join(root, "brain", "sess-gone"))
	agyDTSessionLogs(t, root, "sess-ok", "transcript.jsonl")

	sessions, ids, errIDs, warnings, err := listAgyRootSessions(root)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(ids, []string{"sess-ok"}) {
		t.Fatalf("ids = %v, want [sess-ok]", ids)
	}
	if len(errIDs) != 0 || len(warnings) != 0 {
		t.Fatalf("errIDs = %v, warnings = %v, want 均为空", errIDs, warnings)
	}
	if len(sessions) != 1 || sessions[0].ID != "sess-ok" {
		t.Fatalf("sessions = %v, want [sess-ok]", sessions)
	}
}

func TestAntigravityDiscoverListSessionsEscapingSessionDirSymlink(t *testing.T) {
	agyDTSkipWindows(t)
	outside := t.TempDir()
	agyDTWrite(t, filepath.Join(outside, ".system_generated", "logs", "transcript.jsonl"), "{}\n")

	root := t.TempDir()
	agyDTSymlink(t, outside, filepath.Join(root, "brain", "sess-escape"))
	agyDTSessionLogs(t, root, "sess-ok", "transcript.jsonl")

	sessions, ids, errIDs, warnings, err := listAgyRootSessions(root)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(ids, []string{"sess-ok"}) {
		t.Fatalf("越界会话目录软链不得进入 ids: %v", ids)
	}
	if len(sessions) != 1 || sessions[0].ID != "sess-ok" {
		t.Fatalf("sessions = %v, want [sess-ok]", sessions)
	}
	if len(errIDs) != 0 {
		t.Fatalf("errIDs = %v, want 空", errIDs)
	}
	if len(warnings) == 0 {
		t.Fatalf("越界会话目录软链应产出 warning")
	}
}

func TestAntigravityDiscoverCompanionsWithUnavailableDirectory(t *testing.T) {
	root := t.TempDir()
	profiles := filepath.Join(root, "profiles")
	backing := filepath.Join(root, "external")
	if _, err := agyDiscoverSubDirNames(profiles); err != nil {
		t.Fatalf("an unused optional directory should be skipped: %v", err)
	}
	if err := os.Symlink(backing, profiles); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	if _, err := agyDiscoverSubDirNames(profiles); err == nil {
		t.Fatal("an unavailable companion directory must not yield an empty discovery result")
	}
	if err := os.MkdirAll(filepath.Join(backing, "profile"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := agyDiscoverSubDirNames(profiles)
	if err != nil || len(got) != 1 || got[0] != "profile" {
		t.Fatalf("companion directory recovered: profiles=%v error=%v", got, err)
	}
}
