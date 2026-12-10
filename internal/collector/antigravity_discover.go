package collector

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// 同一会话可能在多个数据根出现副本（例如客户端的升级向导会把旧数据根整目录
// 拷贝成新数据根），Priority 是跨根裁决的固定优先级：越大越优先，与目录当前
// 是否存在无关。App 官方主目录最可信，CLI 主目录次之，CLI 的各类伴生目录
// （ACP 伴生、多账号工具、多实例环境）依次递减，IDE 目录兜底。
const (
	agyPriorityApp         = 50
	agyPriorityCLIMain     = 40
	agyPriorityCLIACP      = 30
	agyPriorityCLICCSwitch = 20
	agyPriorityCLIT3       = 10
	agyPriorityIDE         = 0
)

// agyRoot 是一个 Antigravity 数据根目录（单个产品表面的 <app_data_dir>）。
// 三端内部布局同构，发现层只定位根并标注归属，不深入内部结构。
type agyRoot struct {
	Path     string // 清理后的路径（展开 ~ 后 filepath.Clean；未解析符号链接）
	Client   string // model.ClientAntigravityApp / ClientAntigravityCLI / ClientAntigravityIDE
	Priority int    // 同会话多副本裁决的固定优先级，越大越优先
}

// agySessionFile 是一个会话在某个数据根下定位到的轨迹文件。
type agySessionFile struct {
	ID             string // 会话目录名，即会话 ID
	TranscriptPath string // 选中的轨迹文件路径（未解析符号链接的形态）
}

// discoverAgyRoots 按确定性顺序构建候选数据根列表：
// 显式配置三根 → CLI 伴生目录 → 备份目录过滤与按真实路径去重。
// home 为用户主目录（调用方传 os.UserHomeDir()，测试可注入临时目录）。
// cfg 为 nil 或没有 "antigravity" 配置时返回 nil。
func discoverAgyRoots(cfg *config.Config, home string) ([]agyRoot, error) {
	clientCfg, ok := cfg.ClientConfig("antigravity")
	if !ok || clientCfg == nil {
		return nil, nil
	}
	appDir := agyDiscoverNormalize(clientCfg.Paths["app_dir"], home)
	cliDir := agyDiscoverNormalize(clientCfg.Paths["cli_dir"], home)
	ideDir := agyDiscoverNormalize(clientCfg.Paths["ide_dir"], home)

	var roots []agyRoot
	if agyDiscoverUsable(appDir) {
		roots = append(roots, agyRoot{Path: appDir, Client: model.ClientAntigravityApp, Priority: agyPriorityApp})
	}
	if agyDiscoverUsable(cliDir) {
		roots = append(roots, agyRoot{Path: cliDir, Client: model.ClientAntigravityCLI, Priority: agyPriorityCLIMain})
		companions, err := agyDiscoverCLICompanions(cliDir, home)
		if err != nil {
			return nil, err
		}
		roots = append(roots, companions...)
	}
	if agyDiscoverUsable(ideDir) {
		roots = append(roots, agyRoot{Path: ideDir, Client: model.ClientAntigravityIDE, Priority: agyPriorityIDE})
	}
	return agyDiscoverFilterAndDedupe(roots), nil
}

// agyExpandHome 展开路径的前导 "~"（"~" 与 "~/" 两种形态）。
// home 为空或路径不以 ~ 开头时原样返回。
func agyExpandHome(path, home string) string {
	if home == "" || path == "" {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

// agyDiscoverNormalize 把配置里的根路径归一为可比对的 Clean 形态：
// 展开 ~ → 去首尾空白 → filepath.Clean。空白与 "." 经归一后视为未配置。
func agyDiscoverNormalize(path, home string) string {
	return filepath.Clean(strings.TrimSpace(agyExpandHome(path, home)))
}

// agyDiscoverUsable 报告归一后的路径是否可作为数据根参与枚举。
func agyDiscoverUsable(path string) bool {
	return path != "" && path != "."
}

// agyDiscoverCLICompanions 派生 CLI 主目录之外的伴生数据根，归属全部记为 CLI：
//   - 与 cli_dir 同层的 antigravity-acp 伴生目录（ACP 运行方式写在自己名下）；
//   - 仅当 cli_dir 是默认主目录时，追加多账号工具与多实例环境的目录，
//     避免用户把 cli_dir 指到别处时误扫到 home 下的无关安装。
func agyDiscoverCLICompanions(cliDir, home string) ([]agyRoot, error) {
	var roots []agyRoot
	if filepath.Base(cliDir) == "antigravity-cli" {
		roots = append(roots, agyRoot{
			Path:     filepath.Join(filepath.Dir(cliDir), "antigravity-acp"),
			Client:   model.ClientAntigravityCLI,
			Priority: agyPriorityCLIACP,
		})
	}
	// 伴生扫描只在默认主目录下进行；测试传临时 home 时不会碰真实主目录。
	if cliDir != filepath.Join(home, ".gemini", "antigravity-cli") {
		return roots, nil
	}
	ccSwitchRoot := filepath.Join(home, ".cc-switch", "agy")
	profiles, err := agyDiscoverSubDirNames(ccSwitchRoot)
	if err != nil {
		return nil, err
	}
	for _, name := range profiles {
		roots = append(roots, agyRoot{
			Path:     filepath.Join(ccSwitchRoot, name, "antigravity-cli"),
			Client:   model.ClientAntigravityCLI,
			Priority: agyPriorityCLICCSwitch,
		})
	}
	for _, t3Home := range agyDiscoverT3Homes(home) {
		for _, sub := range []string{"userdata", "dev"} {
			providerRoot := filepath.Join(t3Home, sub, "providers", "antigravity")
			instances, err := agyDiscoverSubDirNames(providerRoot)
			if err != nil {
				return nil, err
			}
			for _, name := range instances {
				roots = append(roots, agyRoot{
					Path:     filepath.Join(providerRoot, name, "antigravity-acp"),
					Client:   model.ClientAntigravityCLI,
					Priority: agyPriorityCLIT3,
				})
			}
		}
	}
	return roots, nil
}

// agyDiscoverT3Homes 返回多实例环境的主目录候选：环境变量优先，默认 ~/.t3 兜底，
// 各自 Clean 后按首次出现去重，保证同一目录不会被两路重复派生。
func agyDiscoverT3Homes(home string) []string {
	var homes []string
	seen := make(map[string]bool)
	add := func(p string) {
		p = filepath.Clean(p)
		if p == "" || p == "." || seen[p] {
			return
		}
		seen[p] = true
		homes = append(homes, p)
	}
	if env := strings.TrimSpace(os.Getenv("T3CODE_HOME")); env != "" {
		add(env)
	}
	if home != "" {
		add(filepath.Join(home, ".t3"))
	}
	return homes
}

// Lstat reports a missing child both when it is absent and when an ancestor
// is a dangling symbolic link. Check up to the first reachable directory.
func agyPathAbsent(path string) bool {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err == nil {
			return info.IsDir()
		}
		if !errors.Is(err, os.ErrNotExist) || dir == filepath.Dir(dir) {
			return false
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
}

// agyDiscoverSubDirNames 枚举直接子目录。不存在表示未安装；枚举故障时无法
// 确认该根是否含有更完整的副本，必须交给调用方中止本轮裁决。
func agyDiscoverSubDirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) && agyPathAbsent(dir) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 Antigravity CLI 伴生目录失败 %s: %w", dir, err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

// agyDiscoverIsBackupRoot 报告一个候选根是否为升级备份目录：候选名本身或其
// 解析后的真实目录名为 antigravity-backup 都算——备份是升级向导留下的整目录
// 副本，与正式数据根同前缀，严禁扫描（重复计数且可能被覆盖回滚）。
// 候选不存在时只按名字判断。
func agyDiscoverIsBackupRoot(path string) bool {
	const backupDirName = "antigravity-backup"
	if filepath.Base(path) == backupDirName {
		return true
	}
	if real, err := filepath.EvalSymlinks(path); err == nil && filepath.Base(real) == backupDirName {
		return true
	}
	return false
}

// agyDiscoverFilterAndDedupe 对候选根做安全过滤与去重，保持构造顺序：
//   - 跳过升级备份目录（候选名或解析后的真实名命中）；
//   - 按 EvalSymlinks 结果去重：解析成功的根以真实路径为键，解析失败（尚未
//     创建）的根以清理后路径为键，同一物理目录只保留首次出现者。
func agyDiscoverFilterAndDedupe(roots []agyRoot) []agyRoot {
	var out []agyRoot
	seen := make(map[string]bool)
	for _, r := range roots {
		if agyDiscoverIsBackupRoot(r.Path) {
			continue
		}
		key := r.Path
		if real, err := filepath.EvalSymlinks(r.Path); err == nil {
			key = real
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

// validAgySessionID 报告一个目录名是否可作为会话 ID：非空且仅含 ASCII 字母、
// 数字与 '-'。这里只做字符规则；固定非会话目录的排除由枚举层负责。
func validAgySessionID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-':
		default:
			return false
		}
	}
	return true
}

// agyIsWithinDir 报告 target 是否位于 dir 之内（含相等）。二者都应是已经过
// EvalSymlinks 与 Clean 的路径。前缀比较必须带上分隔符，否则同名前缀目录
// （如 antigravity 与 antigravity-backup）会被误判为在界内。
func agyIsWithinDir(dir, target string) bool {
	if dir == target {
		return true
	}
	return strings.HasPrefix(target, dir+string(filepath.Separator))
}

// listAgyRootSessions 单层枚举 <root>/brain 下的合法会话目录并定位轨迹文件，
// 绝不进入 chunks/，也不递归更深层目录。返回值：
//   - sessions：有可用轨迹文件的会话；
//   - ids：brain 下全部合法 <id> 目录名（不论是否有轨迹文件，供故障时整组
//     冻结用），按目录名升序；
//   - errIDs：轨迹路径探测遇非 NotExist I/O 错误的 <id>（会话目录状态、
//     轨迹候选与轨迹软链解析无法确认时均记入）；
//   - warnings：越界软链等按路径的告警文案。
//
// <root>/brain 不存在 → 全部零值且 err=nil（用户只装三端中的任意一端是常态）；
// brain 存在但枚举失败（如 brain 是普通文件）→ 返回 error 由调用方整轮报错；
// 根本身不存在 → 视为无此根，零值返回；根解析遇其他错误 → 与 brain 枚举
// 失败同样整轮报错。
func listAgyRootSessions(root string) (sessions []agySessionFile, ids []string, errIDs []string, warnings []string, err error) {
	realRoot, rerr := filepath.EvalSymlinks(root)
	if rerr != nil {
		if errors.Is(rerr, fs.ErrNotExist) {
			// 根不存在：该端没有可用数据，零值是常态而非错误。
			return nil, nil, nil, nil, nil
		}
		// 无法确认该根的会话集合时不能只让本根缺席：其他根的同会话旧副本
		// 会趁缺席篡位，与 brain 枚举失败同样整轮报错。
		return nil, nil, nil, nil, fmt.Errorf("解析 Antigravity 数据根失败 %s: %w", root, rerr)
	}
	brainDir := filepath.Join(root, "brain")
	entries, derr := os.ReadDir(brainDir)
	if derr != nil {
		if errors.Is(derr, fs.ErrNotExist) {
			return nil, nil, nil, nil, nil
		}
		return nil, nil, nil, nil, fmt.Errorf("读取 Antigravity brain 目录失败 %s: %w", brainDir, derr)
	}

	// addErrID 把会话记入故障集合：同一会话可能多处探测失败，只记一次。
	addErrID := func(id string) {
		for _, e := range errIDs {
			if e == id {
				return
			}
		}
		errIDs = append(errIDs, id)
	}

	for _, entry := range entries {
		// 只收目录形态的条目；会话目录本身也可能是指向根内目录的软链
		// （DirEntry 对软链 IsDir 为 false），跟随后用 Stat 确认。
		if !entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 {
			continue
		}
		id := entry.Name()
		// tempmediaStorage 是 brain 下的固定非会话目录：名字符合字符规则，
		// 但不是会话，即便里面出现同名轨迹文件也不按会话枚举。
		if id == "tempmediaStorage" || !validAgySessionID(id) {
			continue
		}
		sessionDir := filepath.Join(brainDir, id)
		fi, serr := os.Stat(sessionDir)
		if serr != nil {
			if !errors.Is(serr, fs.ErrNotExist) {
				// 目录状态无法确认：按轨迹故障冻结，防止其他根的同会话副本
				// 把该会话当成无轨迹而篡位。
				addErrID(id)
			}
			continue // 悬空软链等：不是可用目录
		}
		if !fi.IsDir() {
			continue
		}
		// 会话目录本身可能是软链，解析真实路径后必须落在数据根内，防止
		// 根外目录混入 ids 或元数据扫描。
		realSessionDir, serr := filepath.EvalSymlinks(sessionDir)
		if serr != nil {
			if !errors.Is(serr, fs.ErrNotExist) {
				addErrID(id)
			}
			continue
		}
		if !agyIsWithinDir(realRoot, realSessionDir) {
			warnings = append(warnings, fmt.Sprintf(
				"会话 %s 的目录解析后越出数据根 %s: %s", id, realRoot, sessionDir))
			continue
		}
		ids = append(ids, id)

		// 轨迹探测顺序：紧凑版优先，缺失时回退完整版；两者皆无则该会话
		// 留在 ids、不进 sessions。任一候选探测遇非 NotExist I/O 错误时
		// 立即冻结并中止探测，避免回退读另一候选文件。
		logsDir := filepath.Join(sessionDir, ".system_generated", "logs")
		transcript := ""
		for _, name := range []string{"transcript.jsonl", "transcript_full.jsonl"} {
			p := filepath.Join(logsDir, name)
			fi, serr := os.Stat(p)
			if serr != nil {
				if !errors.Is(serr, fs.ErrNotExist) {
					// 候选存在性无法确认：按轨迹故障冻结，防止其他根副本篡位。
					addErrID(id)
					break
				}
				continue
			}
			if fi.Mode().IsRegular() {
				transcript = p
				break
			}
		}
		if transcript == "" {
			continue
		}

		// 路径边界：轨迹文件可能是软链，解析到真实路径后必须落在数据根内，
		// 防止升级备份等根外副本经软链混入采集。悬空软链（NotExist）按无
		// 轨迹处理；其他 I/O 错误单独上报供调用方整组冻结。
		realTarget, terr := filepath.EvalSymlinks(transcript)
		if terr != nil {
			if !errors.Is(terr, fs.ErrNotExist) {
				addErrID(id)
			}
			continue
		}
		if !agyIsWithinDir(realRoot, realTarget) {
			warnings = append(warnings, fmt.Sprintf(
				"会话 %s 的轨迹文件解析后越出数据根 %s: %s", id, realRoot, transcript))
			continue
		}
		sessions = append(sessions, agySessionFile{ID: id, TranscriptPath: transcript})
	}
	sort.Strings(ids)
	sort.Strings(errIDs)
	return sessions, ids, errIDs, warnings, nil
}
