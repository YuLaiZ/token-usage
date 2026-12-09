// internal/analyzer/sqlite_poller.go
package analyzer

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
)

// SQLitePoller 定时轮询 SQLite 数据库变化。
// request 是固定采集请求，由构造期确定（client 源 Incremental；router 源 Source=router），
// mtime 仅做变化检测——检测到变化后原样上报 request，不再将 mtime 转日期。
type SQLitePoller struct {
	dbPath          string
	clientName      string
	request         collector.CollectRequest
	interval        time.Duration
	submit          MonitorSubmitFunc // 向 Analyzer 上报请求（不直接持有 ExecuteFunc）
	logger          *slog.Logger
	lastFingerprint string
	expandGlob      bool
	// stateDir 非空时指纹不盯单个文件或 glob，而是每 tick 经采集侧发现函数
	// 枚举状态根目录（根目录与 sqlite/ 子目录）下的全部状态库，覆盖子目录
	// 库及其 -wal；与 dbPath/expandGlob 指纹互斥。
	stateDir string
	// submitOnEmpty 启用「库集合从非空变为空时提交一次」：空集合同样要让采
	// 集侧跑一轮以收敛状态；持续为空指纹不变，不重复提交。仅配合 stateDir
	// 发现函数使用，其余 poller 文件消失时只更新基线、不提交。
	submitOnEmpty bool
	// lastPresent 记录上一 tick 库集合是否非空，配合 submitOnEmpty 识别
	// 「从非空变为空」的转换沿。
	lastPresent bool
	// alwaysSubmit 是周期提交模式：每个 tick 无条件上报 request，不依赖文件
	// 指纹变化。用于 Codex 标题索引的同步——MonitorSubmitFunc 无错误回传，
	// 变化触发模式下「提交失败 + 文件不再变化」会永久失去重试；周期提交使
	// 上一次失败在下一周期自然重试（同步侧幂等收敛，固定周期开销可忽略）。
	alwaysSubmit bool
	signalReady  func() // Analyzer 预置的就绪回调（记录初始 mtime 后调用恰好一次）
	readyOnce    sync.Once
	stopOnce     sync.Once
	stopCh       chan struct{}
}

// NewSQLitePoller 创建 SQLite 轮询器。
// submit 是 Analyzer 注入的 MonitorSubmitFunc：poller 只产生 (client, req) 并调用它，
// 不直接持有 ExecuteFunc（采集执行与 gate/mutex 由 Analyzer.Submit 统一负责）。
// request 携带固定采集语义（Incremental / Source=router），运行期原样透传给 submit。
// signalReady 由 Analyzer 在注册时设置（每个 monitor 一个，sync.Once 保护），
// 本构造函数不接收测试专用 onReady 参数。
func NewSQLitePoller(dbPath, clientName string, request collector.CollectRequest,
	interval time.Duration, submit MonitorSubmitFunc, logger *slog.Logger) *SQLitePoller {
	return newSQLitePoller(dbPath, clientName, request, interval, submit, logger, false)
}

func newSQLiteGlobPoller(dbPattern, clientName string, request collector.CollectRequest,
	interval time.Duration, submit MonitorSubmitFunc, logger *slog.Logger) *SQLitePoller {
	return newSQLitePoller(dbPattern, clientName, request, interval, submit, logger, true)
}

// newSQLiteStateDirPoller 创建经状态目录发现的 Codex 状态库轮询器：每 tick 由
// 采集侧发现函数枚举状态根目录（根目录与 sqlite/ 子目录）两层的 state_*.sqlite，
// 指纹覆盖全部库及其 -wal；并启用「从非空变为空提交一次」。
func newSQLiteStateDirPoller(stateDir, clientName string, request collector.CollectRequest,
	interval time.Duration, submit MonitorSubmitFunc, logger *slog.Logger) *SQLitePoller {
	p := newSQLitePoller(stateDir, clientName, request, interval, submit, logger, false)
	p.stateDir = stateDir
	p.submitOnEmpty = true
	return p
}

func newSQLitePoller(dbPath, clientName string, request collector.CollectRequest,
	interval time.Duration, submit MonitorSubmitFunc, logger *slog.Logger, expandGlob bool) *SQLitePoller {
	if logger == nil {
		logger = slog.Default()
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	p := &SQLitePoller{
		dbPath:     dbPath,
		clientName: clientName,
		request:    request,
		interval:   interval,
		submit:     submit,
		logger:     logger.With("component", "sqlite_poller", "client", clientName),
		expandGlob: expandGlob,
		stopCh:     make(chan struct{}),
	}
	return p
}

// Run 启动轮询
func (p *SQLitePoller) Run(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	// 初始记录文件集合指纹与集合是否非空。dbPath 可以是精确路径、glob 模式
	// （每次 tick 重新展开，覆盖运行后新增的文件）或状态根目录（经发现函数
	// 枚举两层目录）；初始 present 是「从非空变为空」判定的起点。初始发现是否
	// 完整不参与判定：基线只固定指纹与 present，完整性由后续 tick 的变化分支
	// 消费。alwaysSubmit 模式不消费指纹（每 tick 无条件提交），仍记录以保持
	// 行为一致。
	p.lastFingerprint, p.lastPresent, _ = p.fingerprint()
	p.logger.Info("starting poller", "db", p.dbPath, "interval", p.interval)

	// 就绪信号：记录初始 mtime 后恰好一次。readyOnce 保证重复调用不重复扣减
	// Analyzer 的 readyWg（不重复 close readyCh / panic）。
	p.readyOnce.Do(func() {
		if p.signalReady != nil {
			p.signalReady()
		}
	})

	for {
		select {
		case <-ctx.Done():
			p.logger.Info("poller stopped")
			return
		case <-p.stopCh:
			p.logger.Info("poller stopped")
			return
		case <-ticker.C:
			if p.alwaysSubmit {
				// 周期提交：有界周期轮询（方案语义），失败在下一周期重试，
				// 属预期心跳，降 Debug。
				p.logger.Debug("periodic submit", "request", p.request)
				p.submit(p.clientName, p.request)
				continue
			}
			fingerprint, present, complete := p.fingerprint()
			if fingerprint != p.lastFingerprint {
				p.lastFingerprint = fingerprint
				if !present {
					if !complete {
						// 不完整发现（固定子目录层无法枚举）且根目录层没有库：
						// 不能确认集合为空——子目录里可能仍有库。只更新指纹基
						// 线，不提交、不动 lastPresent，不消耗「从非空变为空」
						// 的一次性触发。
						//
						// 走一遍：唯一的库在子目录 → 子目录暂不可枚举（指纹
						// 带不完整前缀，present=false，lastPresent 仍为 true）→
						// 库在恢复前被移走 → 子目录恢复可读，完整空发现（指纹
						// 为空串，与带前缀的指纹不同）→ 进入变化分支，complete
						// 且 lastPresent → 提交恰一次，采集侧据此把已见库集合
						// 收敛为空。若不完整轮被当作空集合，那一轮的指纹同样
						// 是空串，真正的空发现到来时指纹不再变化、不再提交，已
						// 见集合里永远留着旧路径。
						p.logger.Debug("database discovery incomplete, deferring empty-set decision", "request", p.request)
						continue
					}
					if p.submitOnEmpty && p.lastPresent {
						// 库集合从非空变为空：仍提交一次，让采集侧跑一轮空
						// 集合请求以收敛状态；之后持续为空指纹不变，不再重
						// 复提交，集合重新非空时按指纹变化恢复提交。
						p.lastPresent = false
						p.logger.Debug("database set became empty, triggering collection", "request", p.request)
						p.submit(p.clientName, p.request)
					}
					// 文件删除只更新基线；等同一路径重新出现时再触发采集。
					continue
				}
				// 文件集合指纹只做变化检测：检测到变化后原样上报构造期 request，
				// 增量/路由语义由 request 携带，sync cursor 由 collector 内部维护。
				// 变化触发是活跃源的每个 tick 必然事件，属预期心跳，降 Debug 保留排查轨迹。
				p.logger.Debug("database changed, triggering collection", "request", p.request)
				p.submit(p.clientName, p.request)
			}
			if present {
				p.lastPresent = true
			}
		}
	}
}

// Stop 停止轮询（可安全多次调用）
func (p *SQLitePoller) Stop() {
	p.stopOnce.Do(func() {
		close(p.stopCh)
	})
}

// fingerprint 返回当前库集合的指纹、集合是否非空（present）以及发现是否完整
// （complete）。只有状态目录发现型 poller 会产生不完整发现：子目录层无法枚举
// 时 present 以实际 Stat 到的文件为准、complete 为 false，由 Run 决定如何处置；
// 精确路径与 glob 的枚举没有部分结果，complete 恒为 true。
func (p *SQLitePoller) fingerprint() (fingerprint string, present bool, complete bool) {
	if p.stateDir != "" {
		return getSQLiteStateDirFingerprint(p.stateDir)
	}
	fingerprint, present = getSQLiteFingerprintMode(p.dbPath, p.expandGlob)
	return fingerprint, present, true
}

// GetSQLiteMtime 获取 SQLite 文件的有效 mtime
// WAL 模式下需要同时检查 -wal 文件
func GetSQLiteMtime(dbPath string) int64 {
	var latest int64
	for _, candidate := range []string{dbPath, dbPath + "-wal"} {
		if mtime := getFileMtime(candidate); mtime > latest {
			latest = mtime
		}
	}
	return latest
}

// getSQLiteFingerprint 返回当前匹配文件集合（含各自 -wal）的稳定元数据指纹。
// 与单纯比较 “mtime 变大” 相比，它能识别：
//   - 文件删除后重新创建；
//   - 原子替换成 mtime 更早的文件；
//   - glob 下运行期新增/删除 state DB。
//
// 不读取数据库内容，避免轮询大型 DB 的额外 IO。精确路径额外纳入父目录 mtime，
// 从而识别相同大小和 mtime 的原子替换，同时避免 FileInfo.Sys() 中访问时间变化
// 反过来让采集读取持续触发轮询。
func getSQLiteFingerprint(dbPath string) (fingerprint string, present bool) {
	return getSQLiteFingerprintMode(dbPath, strings.ContainsAny(dbPath, "*?["))
}

func getSQLiteFingerprintMode(dbPath string, expandGlob bool) (fingerprint string, present bool) {
	paths := []string{dbPath}
	if expandGlob {
		paths = expandSQLitePaths(dbPath)
	}
	return getSQLitePathsFingerprint(paths, nil)
}

// sqliteStateDBDiscover 是状态目录指纹枚举状态库的入口，生产恒为
// collector.DiscoverCodexStateDBs；仅供测试替换以构造「子目录存在但无法枚举」
// 的不完整发现（该形态依赖目录权限，在以 root 运行的容器里无法复现）。
var sqliteStateDBDiscover = collector.DiscoverCodexStateDBs

// sqliteIncompleteFingerprintPrefix 是不完整发现指纹的固定前缀。不完整发现的
// 指纹必须与任何完整发现的指纹都不同：子目录层无法枚举且根目录层没有库时部分
// 指纹为空串，不加前缀就与「完整空发现」完全相同，poller 会把不完整轮当作空
// 集合处理，之后真正的空发现到来时指纹不再变化、不再提交。
const sqliteIncompleteFingerprintPrefix = "incomplete:"

// getSQLiteStateDirFingerprint 经采集侧发现函数枚举状态根目录（根目录与
// sqlite/ 子目录）两层的全部状态库，对每个库及其 -wal 取指纹。指纹路径取库
// 的真实路径（符号链接解析后；未携带时回退枚举路径）：根目录库是指向子目录
// 真实文件的链接时，其 -wal 在目标文件旁，按链接路径拼会漏掉它。
//
// complete 表示发现是否完整。发现失败（如状态根目录不存在或无法访问）与
// 「目录不存在」语义一致：无指纹、不存在且 complete 为 true——这类失败没有
// 部分结果可供区分，沿用以空集合为基线的既有行为。子目录层无法枚举的不完整
// 发现（IncompleteErr 非 nil）则 complete 为 false：仍按已确认的库计算部分
// 指纹并加固定前缀，即使根目录层没有库也得到非空、可与任何完整发现区分的
// 指纹；present 以实际 Stat 到的文件为准——根目录库还在时 present 为 true，
// 指纹变化触发一次提交让采集侧跑一轮部分失败，之后稳定不重复。
func getSQLiteStateDirFingerprint(stateDir string) (fingerprint string, present bool, complete bool) {
	discovery, err := sqliteStateDBDiscover(stateDir)
	if err != nil {
		return "", false, true
	}
	paths := make([]string, 0, len(discovery.DBs))
	for _, db := range discovery.DBs {
		path := db.RealPath
		if path == "" {
			path = db.Path
		}
		paths = append(paths, path)
	}
	fingerprint, present = getSQLitePathsFingerprint(paths, nil)
	if discovery.IncompleteErr != nil {
		return sqliteIncompleteFingerprintPrefix + fingerprint, present, false
	}
	return fingerprint, present, true
}

func getSQLitePathsFingerprint(paths, extraDirs []string) (fingerprint string, present bool) {
	var b strings.Builder
	parentDirs := make(map[string]struct{})
	for _, dir := range extraDirs {
		parentDirs[dir] = struct{}{}
	}
	for _, path := range paths {
		parentDirs[filepath.Dir(path)] = struct{}{}
		for _, candidate := range []string{path, path + "-wal"} {
			info, err := os.Stat(candidate)
			if err != nil {
				continue
			}
			present = true
			_, _ = fmt.Fprintf(
				&b,
				"%q:%d:%d:%s\n",
				candidate,
				info.ModTime().UnixNano(),
				info.Size(),
				info.Mode(),
			)
		}
	}
	dirs := make([]string, 0, len(parentDirs))
	for dir := range parentDirs {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err == nil {
			_, _ = fmt.Fprintf(&b, "dir:%q:%d:%s\n", dir, info.ModTime().UnixNano(), info.Mode())
		}
	}
	return b.String(), present
}

func expandSQLitePaths(dbPath string) []string {
	if !strings.ContainsAny(dbPath, "*?[") {
		return []string{dbPath}
	}
	paths, err := filepath.Glob(dbPath)
	if err != nil {
		return nil
	}
	sort.Strings(paths)
	return paths
}

// getFileMtime 获取文件修改时间
func getFileMtime(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.ModTime().UnixNano()
}
