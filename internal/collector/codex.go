package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
	_ "modernc.org/sqlite"
)

// CodexCollector 从 Codex state DB（会话元数据 + rollout_path）和 rollout JSONL
// （逐消息 last_token_usage）采集消息级 token。
//
// 四种请求模式：
//   - ChangedFile：只解析该 rollout；fallback metadata 为空，由 session_meta 提供
//     ID/client/cwd/ParentID/source/originator。
//   - ScanExistingJSONL：递归扫描 sessions_dir 与同级 archived_sessions，不依赖 state DB。
//   - CLI Dates：读取全部 state thread，按每个 rollout 的 Message.Date 过滤。
//   - Incremental：已被采集覆盖过的 state DB（已见集合）使用 (updated_at_ms,id)
//     条件查询变更 threads；集合之外新发现的 DB 做一次全量补扫，并把补扫命中的
//     id 向已见库点查取回记录一起合并。仅扫描合并后返回的 rollout_path；
//     NextCursor 为输入游标与所有合并 thread 复合键的最大值（只前进），已见集合
//     按本轮发现结果更新。
type CodexCollector struct {
	cfg         *config.Config
	stateDir    string
	sessionsDir string
	// pendingVerify 是「待校验」thread 集合（键为 thread id，值见 pendingVerifyEntry），
	// pendingVerifyByPath 是其 rollout 真实路径 → thread id 的反向索引。补扫记录向
	// 已见库点查失败的轮次无法裁定重叠 thread 的元数据归属，此时若 JSONL 路径
	// （启动全扫、watcher）先解析该 thread 的任一 rollout，会以 rollout 自带的 cwd
	// 抢先写入消息并固定首写归属，恢复轮无法纠正；因此跨请求暂缓，直到点查成功
	// 的轮次处理完该 thread、或成功的发现确认来源库已全部消失。
	//
	// 标记按 thread 而不是按路径：失败轮只能登记本轮各路记录里出现过的 rollout
	// 路径，已见库中等于或早于游标的记录不在增量结果里，它登记的另一份路径无从
	// 登记——JSONL 路径解析出所属 thread 后还必须按 thread 再判断一次，路径索引
	// 只是解析前的快速命中手段。实例级可变状态，由 pendingVerifyMu 保护。
	pendingVerify       map[string]*pendingVerifyEntry
	pendingVerifyByPath map[string]string
	pendingVerifyMu     sync.Mutex
}

// pendingVerifyEntry 是一个待校验 thread：跨库点查校验尚未完成，其全部产出暂缓，
// 直到点查成功的轮次处理完它。
type pendingVerifyEntry struct {
	rollouts map[string]struct{} // 已知 rollout 真实路径（JSONL 采集解析前按路径快速命中）
	sources  map[string]struct{} // 触发登记的补扫库路径（「来源库消失」退出条件）
}

func NewCodexCollector(cfg *config.Config) *CodexCollector {
	stateDir := ""
	sessionsDir := ""

	if cfg != nil {
		if clientCfg, ok := cfg.ClientConfig("codex"); ok {
			stateDir = clientCfg.Paths["state_dir"]
			sessionsDir = clientCfg.Paths["sessions_dir"]
		}
	}
	// 默认路径由 runtimecfg.ResolveEffectiveConfig 在装配期回填（effective config），此处不再补 local 默认。
	return &CodexCollector{
		cfg:                 cfg,
		stateDir:            stateDir,
		sessionsDir:         sessionsDir,
		pendingVerify:       make(map[string]*pendingVerifyEntry),
		pendingVerifyByPath: make(map[string]string),
	}
}

func (c *CodexCollector) Name() string {
	return "codex"
}

// SyncSources 返回 Codex 的两个持久化同步状态：全局 thread 游标与已见状态库
// 集合。二者由调用方在同一门控下写入（仅无部分失败的增量轮）。
func (c *CodexCollector) SyncSources() []string {
	return []string{SyncSourceCodexState, SyncSourceCodexStateDBs}
}

// Collect 按请求模式采集 Codex 消息级 token。
//
// ChangedFile 模式：只解析 req.ChangedFile 指向的 rollout，不需要 state DB。
// CLI Dates 模式：读全部 state DB，逐 rollout 解析后按 Message.Date 过滤。
// Incremental 模式：已见 state DB 按 (updated_at_ms,id) 复合游标增量查 threads；
// 已见集合之外的新发现 DB 全量补扫一次，补扫命中的 id 再向每个已见库点查取回
// 记录；三路记录合并后只扫描各自的 rollout_path。NextCursor 以输入游标为起点
// 只前进；已见集合按本轮发现结果更新。按日期请求不触碰已见集合、不补扫。
//
// state DB 全部读取失败 → 终止性 error；单个 DB 失败 → 降级（有任一成功即继续）。
// 点查阶段任一已见库失败时，本轮补扫命中的 thread 的全部产出暂缓，并把这些
// thread 登记为待校验（连同本轮已知的每一份 rollout 路径，见 pendingVerify），普通
// 增量结果照常；以往轮次留下标记、本轮又没有完成校验的 thread 同样暂缓。
// ctx 取消 → 返回 context error，不把不完整批次落库。
//
// 多个 state DB 可能登记同一 thread：各库读到的记录附上所属库信息后按 id 合并
// 为一条（见 better），每个 thread 只解析一个 rollout，游标推进对合并后的全部
// thread 执行。只有一个库时每 id 唯一，合并不改变结果。
func (c *CodexCollector) Collect(ctx context.Context, req CollectRequest, logger *slog.Logger) (CollectResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CollectResult{}, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	if c == nil {
		return CollectResult{}, fmt.Errorf("Codex collector 不能为空")
	}
	// ChangedFile 模式：只解析该 rollout，无需 state DB。
	if req.ChangedFile != "" {
		return c.collectChangedFile(ctx, req.ChangedFile, logger)
	}
	// startup catch-up 的 rollout 全扫必须显式走 sessions_dir，不能退化成“读取
	// state threads 再扫其 rollout_path”，否则尚未入 state DB 的现存 JSONL 会永久漏采。
	if req.ScanExistingJSONL {
		return c.collectExistingJSONL(ctx, req.SkipGate, logger)
	}

	stateInfo, statErr := os.Stat(c.stateDir)
	if os.IsNotExist(statErr) {
		// state 目录不存在：无数据可采。增量轮视为一次成功的空发现，已见集合
		// 收敛为空；按日期请求返回空。
		return c.noStateDBResult(req), nil
	}
	if statErr != nil {
		return CollectResult{}, fmt.Errorf("访问 Codex state_dir %s 失败: %w", c.stateDir, statErr)
	}
	if !stateInfo.IsDir() {
		return CollectResult{}, fmt.Errorf("Codex state_dir 不是目录: %s", c.stateDir)
	}

	discovery, err := DiscoverCodexStateDBs(c.stateDir)
	if err != nil {
		// 发现失败：来源状态不明，不写游标与集合，待校验标记原样保留。
		return CollectResult{}, err
	}
	stateDBs := discovery.DBs
	if len(stateDBs) == 0 {
		if discovery.IncompleteErr != nil {
			// 根目录层没有库、子目录层又无法确认枚举完整：来源状态不明，
			// 不走零候选路径（那会把已见集合收敛为空并解除待校验标记）。
			return CollectResult{PartialErr: discovery.IncompleteErr}, nil
		}
		return c.noStateDBResult(req), nil
	}

	dateSet := make(map[string]struct{}, len(req.Dates))
	for _, d := range req.Dates {
		dateSet[d] = struct{}{}
	}

	// 已见库走全局游标；集合之外的新见库全量补扫。
	seenDBs, newDBs := c.splitSeenAndNewStateDBs(stateDBs, req, logger)

	var (
		result   CollectResult
		inCursor = req.Cursors[SyncSourceCodexState]
		nextCur  = inCursor
		// 增量轮以输入游标为起点推进：补扫记录可能早于游标，不能让首条记录
		// 直接取代游标。按日期请求不推进。
		hasNext   = req.Incremental
		dbSuccess int
		// 发现不完整时按部分失败处理：已确认的库照常查询与解析，轮末保留
		// 游标、已见集合及待校验标记。按日期请求同样报告部分失败。

		partialErr   = discovery.IncompleteErr
		lookupFailed bool
		// childThreads 记录本轮触达 thread 中的子线程（state thread_source 判定），
		// 供返回前的标题兜底解析使用。
		childThreads = map[string]bool{}
		// merged 按 thread id 折叠各路读到的记录，值携带所属库信息。
		merged = make(map[string]threadWithDB)
		// rolloutPaths 记录每个 thread id 在本轮各路记录里登记过的 rollout_path
		// 原始值集合（空串不计）。合并且只解析胜出记录的那一份，但同一 thread 的
		// 其他 rollout 同样承载它的消息：点查失败时须全部登记待校验，恢复轮处理
		// 完该 thread 后须全部解除。由 mergeCodexThreadBatch 在每次合并时填充，
		// 因此增量结果里早于补扫进入合并的路径也在其中。
		rolloutPaths = make(map[string]map[string]struct{})
		// backfillItems 是新见库全量查询命中的原始记录（合并前），用于点查与
		// 点查失败时的待校验登记。
		backfillItems []threadWithDB
		// backfillIDs 是本轮补扫命中的 thread id 集合，用于登记新的待校验来源。
		backfillIDs map[string]struct{}
		deferred    map[string]struct{}
		// 全量读取成功可校验任意 thread；点查成功仅校验实际查询的 id。
		fullReads  = make(map[string]struct{}, len(newDBs))
		pointReads = make(map[string]struct{})
	)

	if partialErr != nil {
		logger.Warn("Codex state DB discovery incomplete",
			"state_dir", c.stateDir, "error", partialErr)
	}

	// 查询阶段（已见库）：每条记录附上所属库信息后折叠进 merged，同 id 冲突时
	// 由 better 裁定保留者（与查询顺序无关）。单库读取失败按库降级，其他库继续。
	for _, dbInfo := range seenDBs {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		var (
			threads []codexThread
			err     error
		)
		if req.Incremental {
			// 多 state DB 都从同一输入 cursor 查询，合并后以输入为起点取最大值。
			threads, err = readThreadsIncremental(ctx, dbInfo.Path, inCursor)
		} else {
			threads, err = readThreads(ctx, dbInfo.Path)
		}
		if err != nil {
			logger.Warn("Codex state DB query failed, skipped", "db_path", dbInfo.Path, "error", err)
			partialErr = errors.Join(partialErr, fmt.Errorf("%s: %w", dbInfo.Path, err))
			continue
		}
		dbSuccess++
		mergeCodexThreadBatch(merged, childThreads, threads, dbInfo, rolloutPaths)
	}

	// 查询阶段（新见库）：全量补扫。必须走无 WHERE 的 readThreads——增量查询
	// 直接比较 updated_at_ms 列，会漏掉该列为 NULL 的 thread。
	for _, dbInfo := range newDBs {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		threads, err := readThreads(ctx, dbInfo.Path)
		if err != nil {
			logger.Warn("Codex state DB query failed, skipped", "db_path", dbInfo.Path, "error", err)
			partialErr = errors.Join(partialErr, fmt.Errorf("%s: %w", dbInfo.Path, err))
			continue
		}
		dbSuccess++
		fullReads[dbInfo.Path] = struct{}{}
		logger.Debug("Codex newly discovered state DB backfilled", "db_path", dbInfo.Path, "threads", len(threads))
		backfillItems = append(backfillItems, mergeCodexThreadBatch(merged, childThreads, threads, dbInfo, rolloutPaths)...)
	}

	// 补扫命中的 thread id 集合。没有已见库时没有点查对象，补扫记录就是该 thread 的
	// 全部来源、没有需要校验的比较对象，与点查成功同样视为本轮校验完成——因此集合
	// 的构建不依赖是否有已见库，否则这类 thread 会被一直暂缓。
	backfillIDs = nil
	if len(backfillItems) > 0 {
		backfillIDs = make(map[string]struct{}, len(backfillItems))
		for _, item := range backfillItems {
			if item.th.ID == "" {
				continue
			}
			backfillIDs[item.th.ID] = struct{}{}
		}
	}

	// 原来源已确认的待校验 thread 也按 id 点查。已见库的记录可能位于游标处
	// 或更早，此时增量查询没有命中，仍需在解除标记前将记录纳入合并。
	lookupIDs := c.verifiedPendingThreads(discovery, fullReads, nil, nil)
	if lookupIDs == nil {
		lookupIDs = backfillIDs
	} else {
		for id := range backfillIDs {
			lookupIDs[id] = struct{}{}
		}
	}
	if len(lookupIDs) > 0 && len(seenDBs) > 0 {
		ids := make([]string, 0, len(lookupIDs))
		for id := range lookupIDs {
			ids = append(ids, id)
		}
		if codexAfterBackfillQueryHook != nil {
			codexAfterBackfillQueryHook()
		}
		for _, dbInfo := range seenDBs {
			threads, err := readThreadsByIDs(ctx, dbInfo.Path, ids)
			if err != nil {
				logger.Warn("Codex state DB thread lookup by id failed, backfill output deferred",
					"db_path", dbInfo.Path, "error", err)
				partialErr = errors.Join(partialErr, fmt.Errorf("%s: %w", dbInfo.Path, err))
				lookupFailed = true
				continue
			}
			pointReads[dbInfo.Path] = struct{}{}
			mergeCodexThreadBatch(merged, childThreads, threads, dbInfo, rolloutPaths)
		}
	}
	if lookupFailed {
		if err := ctx.Err(); err != nil {
			// 本轮被取消而非库不可读：不登记，交由下一轮完整重做。
			return result, err
		}
		// 无法区分哪些 id 与失败库重叠，本轮点查的 thread 全部暂缓产出。
		// 消息的 directory/project 取自 state cwd，同 ts 的后续写入会保留首写归属。
		//
		// 登记覆盖该 thread 本轮各路记录里的全部 rollout 路径，不只是补扫库记录
		// 里的那一份：已见库增量结果或点查成功取回的记录可能登记着另一份 rollout，
		// 它承载同一批消息（同 id / ts），若不登记，随后的 JSONL 采集会从该路径
		// 解析并以 rollout 自带 cwd 抢先写入。
		//
		// 来源库统一取「触发登记的补扫库」——本轮含该 id 的新见库，而不是每条
		// 路径各自的来源库：已见库通常一直在发现结果中，若以其为来源，「来源库
		// 消失」这条退出条件永远无法解除；以补扫库为来源时，失败轮不写已见集合，
		// 下轮可重新补扫这些库。确认原来源已全量读取或已消失后，以合并结果恢复
		// 该 thread；本轮无记录时恢复其 JSONL 采集。
		//
		// 标记按 thread 登记：路径集合只覆盖本轮各路记录里出现过的 rollout，已见库
		// 中等于或早于游标的记录不在增量结果里，它登记的另一份路径无从登记——该
		// 副本由 JSONL 路径解析出所属 thread 后按 thread 暂缓。
		deferred = lookupIDs
		backfillSources := make(map[string]map[string]struct{}, len(backfillItems))
		for _, item := range backfillItems {
			if item.th.ID == "" {
				continue
			}
			sources := backfillSources[item.th.ID]
			if sources == nil {
				sources = make(map[string]struct{})
				backfillSources[item.th.ID] = sources
			}
			sources[item.db.Path] = struct{}{}
		}
		for id := range backfillIDs {
			paths := make([]string, 0, len(rolloutPaths[id]))
			for rawPath := range rolloutPaths[id] {
				paths = append(paths, rawPath)
			}
			c.markPendingVerify(id, paths, backfillSources[id])
		}
		logger.Warn("Codex backfill output deferred until state DB thread lookup succeeds",
			"threads", len(deferred))
	}

	// 存在 state DB 但全部读取失败时，必须返回终止性错误。
	if dbSuccess == 0 {
		return CollectResult{}, errors.Join(
			fmt.Errorf("全部 %d 个 Codex state DB 读取失败，无法采集", len(stateDBs)),
			partialErr,
		)
	}

	// 解析阶段：遍历合并结果，每个 thread 只解析胜出记录登记的一个 rollout。
	// 顺序按（所属库新鲜度降序, thread id 升序）固定，仅为日志可读与确定性；
	// 谁的元数据胜出已在合并时决定，不依赖此顺序。
	ordered := make([]threadWithDB, 0, len(merged))
	for _, item := range merged {
		ordered = append(ordered, item)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].db.Mtime.Equal(ordered[j].db.Mtime) {
			return ordered[i].db.Mtime.After(ordered[j].db.Mtime)
		}
		return ordered[i].th.ID < ordered[j].th.ID
	})
	var verified map[string]struct{}
	if req.Incremental {
		verified = c.verifiedPendingThreads(discovery, fullReads, pointReads, lookupIDs)
	}
	// processed 记录本轮实际处理过的 thread id，供轮末清除待校验标记：该 thread 已按
	// 裁定结果处理完，它的任何一份 rollout 副本都不再需要跳过（否则未胜出的路径会
	// 一直被 ChangedFile 跳过，直到采集器重建），整条标记连同全部路径索引一起解除。
	processed := make(map[string]struct{}, len(ordered))
	for _, item := range ordered {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if _, skip := deferred[item.th.ID]; skip {
			// 点查失败的轮次：补扫命中的 thread 不解析、不产出任何文件状态。
			continue
		}
		// 每个已登记来源都需完成校验，其他新库读到同一 id 不能代替它。
		// 按日期请求全量读取状态库，沿用一次性采集语义。
		if _, ready := verified[item.th.ID]; req.Incremental && !ready && c.pendingVerifyThreadHit(item.th.ID) {
			logger.Warn("Codex thread pending cross-DB verification, output deferred",
				"thread_id", item.th.ID, "rollout_path", item.th.RolloutPath)
			continue
		}
		th := item.th
		if th.RolloutPath == "" {
			processed[th.ID] = struct{}{}
			if req.Incremental {
				nextCur, hasNext = advanceCodexCursor(nextCur, hasNext, th)
			}
			continue
		}
		realPath, info, statErr := resolveCodexRolloutPath(th.RolloutPath)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				// rollout 确认不存在（被用户或 Codex 清理、所在目录已移除）：该
				// thread 无 rollout 可解析，按「无 rollout」结案并推进游标。计入
				// 部分失败会让轮末门控永不成立，已见集合与游标不写、该库每轮仍
				// 被当作新见全量补扫，机制被单条陈旧记录永久卡死。
				//
				// 「确认不存在」以 errors.Is(statErr, os.ErrNotExist) 判定，rollout
				// 所在目录已不存在同样落入此分支；其他 stat 错误（权限、I/O）与
				// 非普通文件、解析失败一样仍计入部分失败，阻断游标与已见集合写入。
				// 平台差异：rollout 路径的中间某一级是普通文件时，POSIX 返回
				// ENOTDIR（不满足 os.ErrNotExist，保留上述阻断），Windows 则把该
				// 情形同样映射为 os.ErrNotExist（按不存在结案）。
				//
				// 结案必须同时把该 thread 记入 processed：曾带待校验标记的 thread
				// 走到这条路径时，只有登记 processed，轮末收敛才会解除它的待校验
				// 标记；否则标记残留到进程重启，该 thread 之后恢复的 rollout 在
				// state 与 JSONL 两条采集路径都被持续拦截。
				logger.Info("Codex rollout_path no longer exists, skipped",
					"rollout_path", th.RolloutPath, "thread_id", th.ID)
				processed[th.ID] = struct{}{}
				if req.Incremental {
					nextCur, hasNext = advanceCodexCursor(nextCur, hasNext, th)
				}
				continue
			}
			wrapped := fmt.Errorf("%s: %w", th.RolloutPath, statErr)
			partialErr = errors.Join(partialErr, wrapped)
			logger.Warn("Codex rollout_path access failed, skipped", "rollout_path", th.RolloutPath, "error", statErr)
			continue
		}
		if !info.Mode().IsRegular() {
			wrapped := fmt.Errorf("%s 不是普通文件", realPath)
			partialErr = errors.Join(partialErr, wrapped)
			logger.Warn("Codex rollout_path not a regular file, skipped", "rollout_path", realPath)
			continue
		}
		processed[th.ID] = struct{}{}
		part, fstatus, perr := parseRolloutWithStatus(ctx, realPath, th, dateSet, logger)
		if perr != nil {
			if errors.Is(perr, context.Canceled) || errors.Is(perr, context.DeadlineExceeded) {
				return result, perr
			}
			fstatus.Err = perr
			result.FileStatuses = append(result.FileStatuses, fstatus)
			partialErr = errors.Join(partialErr, fmt.Errorf("%s: %w", realPath, perr))
			logger.Warn("Codex rollout parse failed, skipped", "rollout_path", realPath, "error", perr)
			continue
		}
		result.FileStatuses = append(result.FileStatuses, fstatus)
		result.Messages = append(result.Messages, part.Messages...)
		// parseCodexRolloutContext 已按两种形态产出：完整 Session 仅在有命中
		// 消息时携带（避免 CLI Dates 空数据覆盖已有会话）；无消息但携带父关系
		// 的中间层代理只产出 SessionRelations（engine 仅补父关系）。日期过滤
		// 只影响「完整 Session 是否携带」，不影响关系产出——跨日期家族父链
		// 依赖它。
		result.Sessions = append(result.Sessions, part.Sessions...)
		result.SessionRelations = append(result.SessionRelations, part.SessionRelations...)
		if req.Incremental {
			nextCur, hasNext = advanceCodexCursor(nextCur, hasNext, th)
		}
	}

	// 统一标题优先级（索引 > state/rollout > 子线程兜底）在返回前应用。
	c.resolveSessionTitles(ctx, &result, childThreads, logger)

	result.PartialErr = partialErr
	if req.Incremental && partialErr == nil {
		// 游标与已见集合同一门控写入：集合取本轮发现结果（剔除已消失路径，
		// 使同名库带旧时间戳重现时再次补扫），待校验标记按同一发现结果收敛。
		// 已校验的来源可能都没有该 thread，直接解除其 JSONL 暂缓。
		for id := range verified {
			if _, found := merged[id]; !found {
				processed[id] = struct{}{}
			}
		}
		c.reconcilePendingVerify(processed, stateDBs)
		result.NextCursors = map[string]model.SyncCursor{
			SyncSourceCodexState:    nextCur,
			SyncSourceCodexStateDBs: {ID: encodeStateDBSet(stateDBPaths(stateDBs))},
		}
	}
	return result, nil
}

// splitSeenAndNewStateDBs 把本轮发现的库分为两组：已见（走全局游标）与新见（全量
// 补扫）。按日期请求不区分——全部走全量读取，不补扫、不触碰已见集合。增量请求按
// 持久化的已见集合差集判定；集合尚无记录（空字符串，或内容非法——视同无记录并
// 告警）时为首次初始化：state_dir 直接子项已被旧版本游标覆盖、登记为已见，只有
// sqlite/ 固定子目录下的库视为新见。已持久化的 "[]" 不是无记录：所有发现都是新见。
func (c *CodexCollector) splitSeenAndNewStateDBs(stateDBs []StateDBInfo, req CollectRequest, logger *slog.Logger) (seen, newDBs []StateDBInfo) {
	if !req.Incremental {
		return stateDBs, nil
	}
	seenSet, recorded, err := decodeStateDBSet(req.Cursors[SyncSourceCodexStateDBs].ID)
	if err != nil {
		logger.Warn("Codex seen state DB set unparsable, treating as never recorded", "error", err)
	}
	if recorded {
		for _, dbInfo := range stateDBs {
			if _, ok := seenSet[dbInfo.Path]; ok {
				seen = append(seen, dbInfo)
			} else {
				newDBs = append(newDBs, dbInfo)
			}
		}
		return seen, newDBs
	}
	sqliteDir := filepath.Join(filepath.Clean(c.stateDir), "sqlite")
	for _, dbInfo := range stateDBs {
		if filepath.Dir(dbInfo.Path) == sqliteDir {
			newDBs = append(newDBs, dbInfo)
		} else {
			seen = append(seen, dbInfo)
		}
	}
	return seen, newDBs
}

// noStateDBResult 构造增量轮成功枚举到零个候选（state_dir 不存在或没有状态库）
// 时的结果：无消息，已见集合写 "[]"（与无记录可区分，否则最后一个库消失后集合
// 永不收敛、同名旧库重现会被当作已见），全局游标保持输入；同时按空发现结果收敛
// 待校验标记。按日期请求保持空结果且不携带 NextCursors。
func (c *CodexCollector) noStateDBResult(req CollectRequest) CollectResult {
	if !req.Incremental {
		return CollectResult{}
	}
	c.reconcilePendingVerify(nil, nil)
	return CollectResult{NextCursors: map[string]model.SyncCursor{
		SyncSourceCodexState:    req.Cursors[SyncSourceCodexState],
		SyncSourceCodexStateDBs: {ID: encodeStateDBSet(nil)},
	}}
}

func stateDBPaths(stateDBs []StateDBInfo) []string {
	paths := make([]string, len(stateDBs))
	for i, dbInfo := range stateDBs {
		paths[i] = dbInfo.Path
	}
	return paths
}

// mergeCodexThreadBatch 给一批记录附上所属库信息后折叠进 merged（同 id 由 better
// 裁定），把其中的子线程记入 childThreads，并把每条记录的 rollout_path 原始值
// （空串不计）记入 rolloutPaths[thread id]；返回附好库信息的记录供调用方留用。
// rolloutPaths 为 nil 时不记录。
func mergeCodexThreadBatch(merged map[string]threadWithDB, childThreads map[string]bool,
	threads []codexThread, db StateDBInfo, rolloutPaths map[string]map[string]struct{}) []threadWithDB {
	items := make([]threadWithDB, 0, len(threads))
	for _, th := range threads {
		if codexThreadSourceIsChild(th.ThreadSource) {
			childThreads[th.ID] = true
		}
		items = append(items, threadWithDB{th: th, db: db})
		if rolloutPaths == nil || th.ID == "" || th.RolloutPath == "" {
			continue
		}
		paths := rolloutPaths[th.ID]
		if paths == nil {
			paths = make(map[string]struct{})
			rolloutPaths[th.ID] = paths
		}
		paths[th.RolloutPath] = struct{}{}
	}
	mergeCodexThreads(merged, items)
	return items
}

// codexAfterBackfillQueryHook 仅供测试注入：在新见库全量查询完成后、向已见库按 id
// 点查开始前执行一次，用于构造「点查阶段已见库不可读」（生产恒为 nil）。
var codexAfterBackfillQueryHook func()

// markPendingVerify 把一个 thread 登记为待校验：rollouts 是它本轮各路记录里登记过的
// rollout 路径原始值，逐条经 resolveCodexRolloutPath 取真实路径加入路径索引（不在磁盘
// 上的跳过——JSONL 路径同样扫不到，thread 级标记仍然有效）；sources 是触发登记的补扫
// 库路径集合，同一 thread 被多个补扫库登记时来源以集合累计，须全部消失才解除。
// 已有标记时合并到同一条 entry。
func (c *CodexCollector) markPendingVerify(threadID string, rollouts []string, sources map[string]struct{}) {
	if threadID == "" || len(sources) == 0 {
		return
	}
	c.pendingVerifyMu.Lock()
	defer c.pendingVerifyMu.Unlock()
	if c.pendingVerify == nil {
		c.pendingVerify = make(map[string]*pendingVerifyEntry)
	}
	if c.pendingVerifyByPath == nil {
		c.pendingVerifyByPath = make(map[string]string)
	}
	entry := c.pendingVerify[threadID]
	if entry == nil {
		entry = &pendingVerifyEntry{
			rollouts: make(map[string]struct{}, len(rollouts)),
			sources:  make(map[string]struct{}, len(sources)),
		}
		c.pendingVerify[threadID] = entry
	}
	for _, rawPath := range rollouts {
		realPath, _, err := resolveCodexRolloutPath(rawPath)
		if err != nil || realPath == "" {
			continue
		}
		entry.rollouts[realPath] = struct{}{}
		c.pendingVerifyByPath[realPath] = threadID
	}
	for dbPath := range sources {
		if dbPath != "" {
			entry.sources[dbPath] = struct{}{}
		}
	}
}

// pendingVerifyHit 报告该 rollout 路径是否属于带待校验标记的 thread（经路径索引，
// 供 JSONL 采集在解析前快速跳过）。路径索引只覆盖登记时已知的 rollout，未登记的
// 副本须在解析后按 pendingVerifyThreadHit 判断。
func (c *CodexCollector) pendingVerifyHit(rolloutPath string) bool {
	if c == nil || rolloutPath == "" {
		return false
	}
	c.pendingVerifyMu.Lock()
	defer c.pendingVerifyMu.Unlock()
	threadID := c.pendingVerifyByPath[rolloutPath]
	if threadID == "" {
		return false
	}
	_, marked := c.pendingVerify[threadID]
	return marked
}

// pendingVerifyThreadHit 报告该 thread 是否仍带有待校验标记。
func (c *CodexCollector) pendingVerifyThreadHit(threadID string) bool {
	if c == nil || threadID == "" {
		return false
	}
	c.pendingVerifyMu.Lock()
	defer c.pendingVerifyMu.Unlock()
	_, marked := c.pendingVerify[threadID]
	return marked
}

// verifiedPendingThreads 返回本轮各登记来源均已校验的 thread。成功查询可确认
// 来源中有该记录或已无该记录；未发现的路径仅在完整枚举时才视为已消失。
func (c *CodexCollector) verifiedPendingThreads(discovery StateDBDiscovery, fullReads, pointReads, lookupIDs map[string]struct{}) map[string]struct{} {
	c.pendingVerifyMu.Lock()
	defer c.pendingVerifyMu.Unlock()

	if len(c.pendingVerify) == 0 {
		return nil
	}
	discovered := make(map[string]struct{}, len(discovery.DBs))
	for _, dbInfo := range discovery.DBs {
		discovered[dbInfo.Path] = struct{}{}
	}

	verified := make(map[string]struct{})
	for threadID, entry := range c.pendingVerify {
		_, queriedByID := lookupIDs[threadID]
		ready := true
		for dbPath := range entry.sources {
			_, fullRead := fullReads[dbPath]
			_, pointRead := pointReads[dbPath]
			_, present := discovered[dbPath]
			if fullRead || (queriedByID && pointRead) || (!present && discovery.IncompleteErr == nil) {
				continue
			}
			ready = false
			break
		}
		if ready {
			verified[threadID] = struct{}{}
		}
	}
	return verified
}

// removePendingVerifyLocked 删除一个 thread 的待校验标记及其全部路径索引；是
// 持锁调用的内部实现，供 reconcilePendingVerify 等轮末收敛路径在已持有
// pendingVerifyMu 时使用。路径索引可能已被另一个 thread 的登记改写（异常数据
// 把同一文件登记到两个 thread），只删仍指向本 thread 的那部分。
func (c *CodexCollector) removePendingVerifyLocked(threadID string) {
	entry := c.pendingVerify[threadID]
	if entry == nil {
		return
	}
	delete(c.pendingVerify, threadID)
	for rolloutPath := range entry.rollouts {
		if c.pendingVerifyByPath[rolloutPath] == threadID {
			delete(c.pendingVerifyByPath, rolloutPath)
		}
	}
}

// reconcilePendingVerify 在成功发现（无发现错误且无部分失败）的增量轮末收敛待校验
// 标记，与三条退出条件一一对应：
//  1. processedThreads 中的 thread 已完成校验，且本轮已处理或无记录可处理 → 整条
//     标记（连同全部路径索引）删除；
//  2. 其余记录剔除本轮发现结果中已不存在的来源库路径——来源全部消失即删除记录
//     （该 thread 不再有补扫记录可校验，恢复走现有 JSONL 采集）；只消失部分来源
//     时记录保留、继续跳过；
//  3. 实例重建由进程生命周期保证，无需代码。
//
// 发现失败或部分失败的轮次不得调用本函数：来源状态不明时放行会重新引入抢写。
func (c *CodexCollector) reconcilePendingVerify(processedThreads map[string]struct{}, discovered []StateDBInfo) {
	c.pendingVerifyMu.Lock()
	defer c.pendingVerifyMu.Unlock()
	if len(c.pendingVerify) == 0 {
		return
	}
	for threadID := range processedThreads {
		c.removePendingVerifyLocked(threadID)
	}
	if len(c.pendingVerify) == 0 {
		return
	}
	discoveredSet := make(map[string]struct{}, len(discovered))
	for _, dbInfo := range discovered {
		discoveredSet[dbInfo.Path] = struct{}{}
	}
	for threadID, entry := range c.pendingVerify {
		for dbPath := range entry.sources {
			if _, ok := discoveredSet[dbPath]; !ok {
				delete(entry.sources, dbPath)
			}
		}
		if len(entry.sources) == 0 {
			c.removePendingVerifyLocked(threadID)
		}
	}
}

// threadWithDB 是附带所属状态库信息的 thread 记录。多个状态库可能登记同一
// thread，裁决保留哪份记录既要看 thread 自身的更新时间，也要看所属库的新鲜度，
// 因此合并时两者必须一起携带。
type threadWithDB struct {
	th codexThread
	db StateDBInfo
}

// better 返回两条同 id 记录中应当保留的一条，裁定与参数顺序无关：
//  1. updated_at_ms 更大者胜；
//  2. 相等时所属库新鲜度更高者胜；
//  3. 仍相等时按库路径字典序保留较小者（确定性）。
func better(a, b threadWithDB) threadWithDB {
	switch {
	case a.th.UpdatedAtMS != b.th.UpdatedAtMS:
		if a.th.UpdatedAtMS > b.th.UpdatedAtMS {
			return a
		}
		return b
	case !a.db.Mtime.Equal(b.db.Mtime):
		if a.db.Mtime.After(b.db.Mtime) {
			return a
		}
		return b
	default:
		if a.db.Path < b.db.Path {
			return a
		}
		return b
	}
}

// mergeCodexThreads 把一批记录按 thread id 折叠进 merged：新 id 直接放入，已有
// id 由 better 裁定保留者。多路记录（不同库、不同查询）以任意先后分批调用，
// 最终结果相同。
func mergeCodexThreads(merged map[string]threadWithDB, items []threadWithDB) {
	for _, item := range items {
		if prev, ok := merged[item.th.ID]; ok {
			item = better(prev, item)
		}
		merged[item.th.ID] = item
	}
}

// advanceCodexCursor 用一条记录推进复合游标：记录的复合键大于当前游标才替换。
// hasCurrent 为 false 时接受首条记录作为游标；增量轮始终以输入游标为起点调用
// （hasCurrent 为 true），补扫引入的早于游标的记录不会使游标回退。
func advanceCodexCursor(current model.SyncCursor, hasCurrent bool, th codexThread) (model.SyncCursor, bool) {
	if !hasCurrent || th.UpdatedAtMS > current.Value ||
		(th.UpdatedAtMS == current.Value && th.ID > current.ID) {
		return model.SyncCursor{Value: th.UpdatedAtMS, ID: th.ID}, true
	}
	return current, hasCurrent
}

// collectChangedFile 只解析单个 rollout 文件，fallback metadata 为空，
// 由 rollout 内的 session_meta 提供 ID/client/cwd/ParentID/source/originator；
// title 由 backfillThreadMeta 从 state DB 补齐（含子线程判定），再经
// resolveSessionTitles 应用索引与兜底优先级。
func (c *CodexCollector) collectChangedFile(ctx context.Context, path string, logger *slog.Logger) (CollectResult, error) {
	if c.pendingVerifyHit(path) {
		// 该 rollout 的补扫记录尚未完成跨库点查校验：此时解析会以 rollout 自带
		// 的 cwd 抢先写入消息并固定首写归属，恢复轮无法纠正，整个文件跳过。
		logger.Warn("Codex changed rollout pending cross-DB verification, skipped", "rollout_path", path)
		return CollectResult{}, nil
	}
	// fallback 为空 codexThread：所有字段零值，session_meta 将回填。
	part, status, err := parseRolloutWithStatus(ctx, path, codexThread{}, map[string]struct{}{}, logger)
	if err != nil {
		status.Err = err
		part.FileStatuses = []FileScanStatus{status}
		return part, err
	}
	if threadID, hit := c.pendingVerifyPartHit(part); hit {
		// 路径未登记、但 rollout 所属 thread 带待校验标记：它是失败轮各路记录里都没
		// 出现过的另一份副本，同样整文件暂缓、不留文件状态。
		logger.Warn("Codex changed rollout belongs to a thread pending cross-DB verification, whole file deferred",
			"rollout_path", path, "thread_id", threadID)
		return CollectResult{}, nil
	}
	childThreads := c.backfillThreadMeta(ctx, &part, logger)
	c.resolveSessionTitles(ctx, &part, childThreads, logger)
	part.FileStatuses = []FileScanStatus{status}
	return part, nil
}

// codexThreadSourceIsChild 按 state DB threads.thread_source 判定子线程。
// subagent（CLI 子代理）与 agent_created_thread（App 新建空线程）是本机实测
// 会无标题的两类；realtime_voice 与空值不判（未知形态保守不猜）。rollout
// session_meta 侧无对应信息（subagent 的 source 是对象形态、agent_created_thread
// 的 source 是普通字符串），子线程判定以 state DB 权威列为准。
func codexThreadSourceIsChild(threadSource string) bool {
	return threadSource == "subagent" || threadSource == "agent_created_thread"
}

// CodexChildThreadFallbackTitle 构造子线程所有来源都无标题时的稳定兜底
// （engine 的独立同步步骤与 collector 采集路径共用同一构造，保证存量回填与
// 采集兜底产出完全一致的文案）。「前 8 位」取 thread ID 字符串前 8 个字符，
// 不足 8 位用整个 ID。落库固定该原文；英文界面的翻译需求由显示层处理，
// 不改写来源值。
func CodexChildThreadFallbackTitle(id string) string {
	short := id
	if len(short) > 8 {
		short = short[:8]
	}
	return "Codex 子线程 · " + short
}

// loadThreadTitleMeta 汇总各 state DB threads 表的单行可用元数据（标题 +
// 子线程判定），键为 thread id。同一 thread 在多个 DB 各有记录时，标题取
// better 裁定的胜出记录：把每条记录连同所属库信息折成最小 thread 记录后
// 复用采集合并的同一三级裁定（记录 updated_at_ms → 所属库新鲜度 → 库路径
// 字典序），保证回填与采集不会对同一条 thread 给出两套答案；子线程判定取
// 各库并集——任一库判子线程即为子线程，不随胜出记录变化。单个 DB 读取
// 失败不中断（返回已收集到的部分与合并错误），由调用方决定降级方式。
func loadThreadTitleMeta(ctx context.Context, dbs []StateDBInfo) (map[string]codexStateThreadMeta, error) {
	winners := make(map[string]threadWithDB)
	childThreads := make(map[string]bool)
	var joinedErr error
	for _, dbInfo := range dbs {
		if err := ctx.Err(); err != nil {
			return titleMetaFromThreads(winners, childThreads), errors.Join(joinedErr, err)
		}
		db, err := openSQLiteReadOnly(dbInfo.Path)
		if err != nil {
			joinedErr = errors.Join(joinedErr, fmt.Errorf("%s: %w", dbInfo.Path, err))
			continue
		}
		rows, err := db.QueryContext(ctx,
			`SELECT COALESCE(id,''),COALESCE(title,''),COALESCE(thread_source,''),COALESCE(updated_at_ms,0) FROM threads`)
		if err != nil {
			db.Close()
			joinedErr = errors.Join(joinedErr, fmt.Errorf("%s: %w", dbInfo.Path, err))
			continue
		}
		var (
			rowErr    error
			dbThreads []threadWithDB
		)
		for rows.Next() {
			var id, title, threadSource string
			var updatedAtMS int64
			if err := rows.Scan(&id, &title, &threadSource, &updatedAtMS); err != nil {
				rowErr = err
				break
			}
			if id == "" {
				continue
			}
			if codexThreadSourceIsChild(threadSource) {
				childThreads[id] = true
			}
			dbThreads = append(dbThreads, threadWithDB{
				th: codexThread{ID: id, Title: title, ThreadSource: threadSource, UpdatedAtMS: updatedAtMS},
				db: dbInfo,
			})
		}
		if rowErr == nil {
			rowErr = rows.Err()
		}
		rows.Close()
		db.Close()
		if rowErr != nil {
			joinedErr = errors.Join(joinedErr, fmt.Errorf("%s: %w", dbInfo.Path, rowErr))
		}
		mergeCodexThreads(winners, dbThreads)
	}
	return titleMetaFromThreads(winners, childThreads), joinedErr
}

// titleMetaFromThreads 把按 id 裁定后的胜出记录与子线程并集折成标题元数据。
func titleMetaFromThreads(winners map[string]threadWithDB, childThreads map[string]bool) map[string]codexStateThreadMeta {
	metas := make(map[string]codexStateThreadMeta, len(winners))
	for id, win := range winners {
		metas[id] = codexStateThreadMeta{Title: win.th.Title, ChildThread: childThreads[id]}
	}
	return metas
}

// codexStateThreadMeta 是 state DB 单 thread 的标题增强信息。
type codexStateThreadMeta struct {
	Title       string
	ChildThread bool
}

// CodexStateThreadMeta 是 state DB 单 thread 标题增强信息的导出形态
// （engine 的标题同步步骤用于存量空标题子线程的兜底回填判定）。
type CodexStateThreadMeta struct {
	Title       string
	ChildThread bool
}

// ReadCodexStateThreadMeta 读取 stateDir 下各 state DB threads 表的单行可用
// 元数据（标题 + 子线程判定，同 thread 跨库时按 loadThreadTitleMeta 的裁定），
// 键为 thread id。state 目录不可达时返回错误（调用方决定降级）；sqlite/ 子
// 目录无法枚举或部分 DB 读取失败时返回已收集部分与合并错误（标题是增强信息，
// 已发现的库照常提供）。全量读取、不依赖增量游标。
func ReadCodexStateThreadMeta(ctx context.Context, stateDir string, logger *slog.Logger) (map[string]CodexStateThreadMeta, error) {
	discovery, err := DiscoverCodexStateDBs(stateDir)
	if err != nil {
		return nil, err
	}
	if len(discovery.DBs) == 0 {
		return nil, discovery.IncompleteErr
	}
	metas, loadErr := loadThreadTitleMeta(ctx, discovery.DBs)
	// 子目录层不完整与单库读取失败同为部分失败：一并交给调用方告警降级。
	loadErr = errors.Join(loadErr, discovery.IncompleteErr)
	if loadErr != nil && logger != nil {
		logger.Warn("Codex state thread meta lookup incomplete", "error", loadErr)
	}
	out := make(map[string]CodexStateThreadMeta, len(metas))
	for id, m := range metas {
		out[id] = CodexStateThreadMeta{Title: m.Title, ChildThread: m.ChildThread}
	}
	return out, loadErr
}

// backfillThreadMeta 用 state DB threads 补齐 result.Sessions 中缺失的标题，
// 并返回本轮涉及的子线程判定（键为 session ID）。ChangedFile 与 rollout 全扫
// 路径的 fallback 为空 codexThread，rollout session_meta 又不含 title（标题只在
// state DB），解析侧无法获得，故在此补齐。标题属增强信息：state DB 不可达时
// 降级为无标题（Warn），不影响采集主流程。仅在存在空标题 Session 时查询
// （非空标题无需回填，子线程判定只服务空标题兜底）。
func (c *CodexCollector) backfillThreadMeta(ctx context.Context, result *CollectResult, logger *slog.Logger) map[string]bool {
	need := false
	for i := range result.Sessions {
		if result.Sessions[i].Title == "" {
			need = true
			break
		}
	}
	if !need {
		return nil
	}
	discovery, err := DiscoverCodexStateDBs(c.stateDir)
	if err != nil {
		logger.Warn("Codex thread title lookup failed, skipped", "state_dir", c.stateDir, "error", err)
		return nil
	}
	if len(discovery.DBs) == 0 {
		return nil
	}
	// 子目录层无法枚举时按部分结果回填：已发现的库照常提供标题，告警后继续。
	metas, loadErr := loadThreadTitleMeta(ctx, discovery.DBs)
	if loadErr != nil || discovery.IncompleteErr != nil {
		logger.Warn("Codex thread title lookup incomplete", "error", errors.Join(loadErr, discovery.IncompleteErr))
	}
	childThreads := make(map[string]bool)
	for i := range result.Sessions {
		meta, ok := metas[result.Sessions[i].ID]
		if !ok {
			continue
		}
		if result.Sessions[i].Title == "" {
			result.Sessions[i].Title = meta.Title
		}
		if meta.ChildThread {
			childThreads[result.Sessions[i].ID] = true
		}
	}
	return childThreads
}

// resolveSessionTitles 对本轮 Codex Sessions 统一应用标题优先级：
// 索引命中（index）> state/rollout 已解析标题（native）> 子线程兜底（fallback）。
// 索引读取失败或缺文件时降级保留现有解析值（Warn 仅真错误）。无标题且非子线程
// 保持空标题与空来源。必须在构造 CollectResult 后、返回前调用，使四类采集入口
// 落库前拿到一致的 title/title_source。
func (c *CodexCollector) resolveSessionTitles(ctx context.Context, result *CollectResult, childThreads map[string]bool, logger *slog.Logger) {
	if len(result.Sessions) == 0 {
		return
	}
	titles, err := ReadCodexTitleIndex(ctx, c.stateDir, logger)
	if err != nil {
		logger.Warn("Codex title index lookup failed, keeping parsed titles", "error", err)
	}
	for i := range result.Sessions {
		s := &result.Sessions[i]
		if rec, ok := titles[s.ID]; ok && rec.Name != "" {
			s.Title, s.TitleSource, s.TitleIndexTS = rec.Name, model.TitleSourceIndex, rec.UpdatedAtUnixNano
			continue
		}
		if s.Title != "" {
			s.TitleSource = model.TitleSourceNative
			continue
		}
		if childThreads[s.ID] {
			s.Title, s.TitleSource = CodexChildThreadFallbackTitle(s.ID), model.TitleSourceFallback
		}
	}
}

// rolloutPartThreadID 返回一份 rollout 解析结果中「本文件自身的 thread id」：有命中
// 消息时 Sessions 恰含本会话一条；无消息但携带父关系（中间层子代理只产出
// SessionRelations）时取其 ID——它与 Sessions 的 ID 同为本会话 id（均来自
// session_meta.id），AgentParentID 才是父会话。两者皆无（无消息、无父关系）的
// rollout 不产出任何消息与会话，没有可靠的 thread id 来源。
func rolloutPartThreadID(part CollectResult) string {
	if len(part.Sessions) > 0 {
		return part.Sessions[0].ID
	}
	if len(part.SessionRelations) > 0 {
		return part.SessionRelations[0].ID
	}
	return ""
}

// pendingVerifyPartHit 报告一份已解析的 rollout 结果所属的 thread 是否带有待校验标记，
// 命中时返回该 thread id。取不到可靠 thread id 的 rollout 退回只按路径命中（调用方
// 已在解析前判断）：它不产出消息与会话，放行不会引入抢写。
func (c *CodexCollector) pendingVerifyPartHit(part CollectResult) (string, bool) {
	threadID := rolloutPartThreadID(part)
	if threadID == "" {
		return "", false
	}
	return threadID, c.pendingVerifyThreadHit(threadID)
}

// collectExistingJSONL 递归扫描 Codex 当前 sessions_dir 与同级 archived_sessions。
// 单文件损坏时保留其他成功文件，并通过 PartialErr 交给 engine 在落库后记录失败。
// 带待校验标记的 rollout（见 CodexCollector.pendingVerify）在解析前按路径跳过；路径
// 未登记但所属 thread 带标记的，解析后按 thread 整文件暂缓。
func (c *CodexCollector) collectExistingJSONL(ctx context.Context, gate FileSkipGate, logger *slog.Logger) (CollectResult, error) {
	files, scanErr := findExistingCodexJSONLContext(ctx, c.sessionsDir)
	if err := ctx.Err(); err != nil {
		return CollectResult{}, err
	}
	result := CollectResult{PartialErr: scanErr}
	for _, path := range files {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if c.pendingVerifyHit(path) {
			// 待校验 rollout：跳过且不留文件状态（跳过门的 Skipped 是门命中语义，
			// 不能借用）。其余 JSONL 会话照常采集。
			logger.Warn("Codex existing rollout pending cross-DB verification, skipped", "rollout_path", path)
			continue
		}
		before := fsident.SnapshotOfFile(path)
		if skipGateHit(gate, path, before) {
			result.FileStatuses = append(result.FileStatuses, FileScanStatus{Path: path, Skipped: true, Before: before})
			continue
		}
		part, fstatus, err := parseRolloutWithStatus(ctx, path, codexThread{}, map[string]struct{}{}, logger)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return result, err
			}
			fstatus.Err = err
			result.FileStatuses = append(result.FileStatuses, fstatus)
			wrapped := fmt.Errorf("%s: %w", path, err)
			result.PartialErr = errors.Join(result.PartialErr, wrapped)
			logger.Warn("Codex existing rollout parse failed, skipped", "rollout_path", path, "error", err)
			continue
		}
		if threadID, hit := c.pendingVerifyPartHit(part); hit {
			// 路径未登记、但 rollout 所属 thread 带待校验标记：它是失败轮各路记录里
			// 都没出现过的另一份副本（典型：已见库中等于或早于游标的记录），此时写入
			// 会以 rollout 自带 cwd 抢先固定消息归属。整个文件暂缓，不留文件状态（跳过
			// 门的 Skipped 是门命中语义，不能借用）。
			logger.Warn("Codex existing rollout belongs to a thread pending cross-DB verification, whole file deferred",
				"rollout_path", path, "thread_id", threadID)
			continue
		}
		result.FileStatuses = append(result.FileStatuses, fstatus)
		result.Messages = append(result.Messages, part.Messages...)
		result.Sessions = append(result.Sessions, part.Sessions...)
		result.SessionRelations = append(result.SessionRelations, part.SessionRelations...)
	}
	childThreads := c.backfillThreadMeta(ctx, &result, logger)
	c.resolveSessionTitles(ctx, &result, childThreads, logger)
	return result, nil
}

func findExistingCodexJSONL(sessionsDir string) ([]string, error) {
	return findExistingCodexJSONLContext(context.Background(), sessionsDir)
}

func findExistingCodexJSONLContext(ctx context.Context, sessionsDir string) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(sessionsDir) == "" {
		return nil, fmt.Errorf("Codex sessions_dir 未配置")
	}
	sessionsDir = filepath.Clean(sessionsDir)
	roots := []string{
		sessionsDir,
		filepath.Join(filepath.Dir(sessionsDir), "archived_sessions"),
	}
	seenRoot := make(map[string]struct{}, len(roots))
	seenFile := make(map[string]struct{})
	var (
		files   []string
		scanErr error
	)
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return files, err
		}
		root = filepath.Clean(root)
		if _, ok := seenRoot[root]; ok {
			continue
		}
		seenRoot[root] = struct{}{}

		info, err := os.Stat(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			scanErr = errors.Join(scanErr, fmt.Errorf("访问 Codex JSONL 目录 %s: %w", root, err))
			continue
		}
		if !info.IsDir() {
			scanErr = errors.Join(scanErr, fmt.Errorf("Codex JSONL 路径不是目录: %s", root))
			continue
		}

		err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if walkErr != nil {
				scanErr = errors.Join(scanErr, fmt.Errorf("扫描 %s: %w", path, walkErr))
				if entry != nil && entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.IsDir() || !isCodexRolloutFileName(entry.Name()) {
				return nil
			}
			path = filepath.Clean(path)
			if _, ok := seenFile[path]; ok {
				return nil
			}
			seenFile[path] = struct{}{}
			files = append(files, path)
			return nil
		})
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return files, err
			}
			scanErr = errors.Join(scanErr, fmt.Errorf("扫描 Codex JSONL 目录 %s: %w", root, err))
		}
	}
	files = dedupeCodexRolloutSiblings(files)
	sort.Strings(files)
	return files, scanErr
}

// isCodexRolloutFileName 判定 Codex rollout 文件名形态：*.jsonl，或 Codex 本地
// 历史压缩（[features] local_thread_store_compression）产出的 *.jsonl.zst。
// 只看文件名后缀，与 cc-switch 参考实现同则；rollout-a.zst、rollout-a.json.gz
// 等其他后缀不属此形态。
func isCodexRolloutFileName(name string) bool {
	return strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst")
}

// codexRolloutSibling 返回同逻辑会话的兄弟磁盘形态路径：x.jsonl ↔ x.jsonl.zst。
// 非 rollout 形态（两者皆非）返回原路径。
func codexRolloutSibling(path string) string {
	switch {
	case strings.HasSuffix(path, ".jsonl"):
		return path + ".zst"
	case strings.HasSuffix(path, ".jsonl.zst"):
		return path[:len(path)-len(".zst")]
	}
	return path
}

// dedupeCodexRolloutSiblings 按「完整路径剥 .zst」的逻辑名分组去重：同一逻辑名
// 双形态并存（压缩/解压瞬间）只留 .jsonl——它是 Codex 正在写的那份，内容不少于
// 压缩那份；收 .zst 会与 .jsonl 重复解析同一会话。逻辑名取完整路径而非 basename，
// sessions 与 archived_sessions 双 root 下同名文件不会跨目录误去重。
func dedupeCodexRolloutSiblings(files []string) []string {
	hasJSONL := make(map[string]struct{}, len(files))
	for _, p := range files {
		if strings.HasSuffix(p, ".jsonl") {
			hasJSONL[p] = struct{}{}
		}
	}
	out := files[:0]
	for _, p := range files {
		if _, dup := hasJSONL[codexRolloutSibling(p)]; strings.HasSuffix(p, ".jsonl.zst") && dup {
			continue
		}
		out = append(out, p)
	}
	return out
}

// resolveCodexRolloutPath 解析 state threads 登记的 rollout_path 对应的磁盘真实
// 路径。Codex 本地历史压缩把 7 天未动的 rollout 变为同名 .jsonl.zst 并删除原
// 文件，而 state 的 rollout_path 仍指向逻辑 .jsonl 路径；stat 落空时按兄弟形态
// 双向探测（.jsonl → .jsonl.zst，及反向——覆盖将来 state 直接登记压缩路径、
// 处于解压回写瞬间的防御形态）。两形态皆缺返回原 stat 错误，由调用方按错误性质
// 区分：errors.Is(err, os.ErrNotExist) 是确认不存在（按无 rollout 结案），其他
// 错误（权限、I/O 等）保留 warn + partialErr 阻断语义。
func resolveCodexRolloutPath(rolloutPath string) (string, os.FileInfo, error) {
	info, err := os.Stat(rolloutPath)
	if err == nil {
		return rolloutPath, info, nil
	}
	if sibling := codexRolloutSibling(rolloutPath); sibling != rolloutPath {
		if sibInfo, sibErr := os.Stat(sibling); sibErr == nil {
			return sibling, sibInfo, nil
		}
	}
	return rolloutPath, nil, err
}

// ===== rollout payload 类型 =====

// codexUsage 对应 event_msg.token_count.info.last_token_usage 结构。
// 同时也是 total_token_usage 的结构（两者字段完全一致）。
// 作为纯值类型，可直接用 == 比较，用作重播识别的 token 签名。
type codexUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

// 已知的 token 字段名（用于区分空对象 {} 与有效对象）。
// codex 偶发输出空对象 {} 的 total/last（仅含 rate_limits 的事件），
// 空对象不应参与去重；要求对象至少含一个已知 key 才视为有效。
var codexUsageKnownKeys = []string{
	"input_tokens", "cached_input_tokens", "cache_read_input_tokens",
	"output_tokens", "reasoning_output_tokens", "total_tokens",
}

// UnmarshalJSON 拒绝空对象 {}：要求至少含一个已知 token 字段。
// 解析失败时 *codexUsage 保持 nil，使上层把空对象当作「无 total/last」处理，
// 不参与去重判定（避免空对象误启用去重，吞掉后续合法事件）。
func (u *codexUsage) UnmarshalJSON(data []byte) error {
	type alias codexUsage // 避免递归
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	known := false
	for _, k := range codexUsageKnownKeys {
		if _, ok := raw[k]; ok {
			known = true
			break
		}
	}
	if !known {
		return fmt.Errorf("codexUsage 对象缺少已知 token 字段（空对象不启用去重）")
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*u = codexUsage(a)
	return nil
}

// isZero 判断是否全零（compaction 重置点识别）。
func (u codexUsage) isZero() bool {
	return u.InputTokens == 0 && u.CachedInputTokens == 0 &&
		u.OutputTokens == 0 && u.ReasoningOutputTokens == 0 &&
		u.TotalTokens == 0
}

// tokenCountPayload 对应 type=event_msg 的 token_count 子类型 payload。
// RateLimits.LimitID 标识限流桶：codex 切换限流桶时会重播同一份完整 token 快照，
// 按限流桶分通道比对签名才能识别这类重播。
//
// 注意：LastTokenUsage/TotalTokenUsage 用 *codexUsage 且依赖 codexUsage.UnmarshalJSON
// 拒绝空对象。json.Unmarshal 对结构体字段（非指针）遇到子解码失败会整体失败，
// 因此 Info 用命名结构体（而非匿名），并为 Info 实现 UnmarshalJSON 容错：任一字段
// 是空对象时该字段保持 nil、另一字段仍正常解析（不因一个空对象丢失整个事件）。
type tokenCountPayload struct {
	Type       string               `json:"type"`
	Info       tokenCountInfo       `json:"info"`
	RateLimits tokenCountRateLimits `json:"rate_limits"`
}

type tokenCountInfo struct {
	LastTokenUsage  *codexUsage `json:"last_token_usage"`
	TotalTokenUsage *codexUsage `json:"total_token_usage"`
}

// UnmarshalJSON 容错解析：last/total 任一为空对象 {} 时该字段保持 nil，
// 另一字段正常解析。逐字段独立判定，避免一个空对象导致整个事件被丢弃。
func (i *tokenCountInfo) UnmarshalJSON(data []byte) error {
	type alias tokenCountInfo
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var a alias
	if v, ok := raw["last_token_usage"]; ok {
		var lu codexUsage
		if json.Unmarshal(v, &lu) == nil {
			a.LastTokenUsage = &lu
		} // 空对象或解析失败：保持 nil
	}
	if v, ok := raw["total_token_usage"]; ok {
		var tu codexUsage
		if json.Unmarshal(v, &tu) == nil {
			a.TotalTokenUsage = &tu
		}
	}
	*i = tokenCountInfo(a)
	return nil
}

type tokenCountRateLimits struct {
	LimitID string `json:"limit_id"`
}

// tokenUsageSignature 是 (total,last) 的完整复合签名，用于重播识别。
// 同源与紧邻判定都基于完整签名（total+last），仅比 total 会误杀
// 「同 limit_id 下 total 相同、last 不同」的合法事件。
type tokenUsageSignature struct {
	total *codexUsage
	last  *codexUsage
}

// equal 判断两条复合签名是否相同（同时非 nil 且值相等）。
func (s tokenUsageSignature) equal(other tokenUsageSignature) bool {
	return ptrUsageEqual(s.total, other.total) && ptrUsageEqual(s.last, other.last)
}

func ptrUsageEqual(a, b *codexUsage) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// computeDelta 用 total 累计高水位计算本轮增量。
// total-only 事件（无 last）走高水位差减：高水位为 nil 时 delta=current，否则 saturating_sub。
// total/reasoning 不参与差减（累计口径只追踪 input/cached/output 三字段）。
func computeDelta(highWater *codexUsage, current *codexUsage) codexUsage {
	if highWater == nil {
		return codexUsage{
			InputTokens:       current.InputTokens,
			CachedInputTokens: current.CachedInputTokens,
			OutputTokens:      current.OutputTokens,
		}
	}
	return codexUsage{
		InputTokens:       saturatingSub(current.InputTokens, highWater.InputTokens),
		CachedInputTokens: saturatingSub(current.CachedInputTokens, highWater.CachedInputTokens),
		OutputTokens:      saturatingSub(current.OutputTokens, highWater.OutputTokens),
	}
}

// updateHighWater 就地取 max 更新 total 累计高水位（input/cached/output 三字段）。
func updateHighWater(highWater *codexUsage, current *codexUsage) {
	if current.InputTokens > highWater.InputTokens {
		highWater.InputTokens = current.InputTokens
	}
	if current.CachedInputTokens > highWater.CachedInputTokens {
		highWater.CachedInputTokens = current.CachedInputTokens
	}
	if current.OutputTokens > highWater.OutputTokens {
		highWater.OutputTokens = current.OutputTokens
	}
}

func saturatingSub(a, b int64) int64 {
	if a < b {
		return 0
	}
	return a - b
}

// responseItemPayload 对应 type=response_item 的 payload。
type responseItemPayload struct {
	Type string `json:"type"`
	Role string `json:"role"`
	ID   string `json:"id"`
}

// turnContextPayload 对应 type=turn_context 的 payload。
type turnContextPayload struct {
	Model string `json:"model"`
}

// codexThread 对应 state DB threads 表结构。
// state DB 只提供会话元数据和 rollout_path 定位；token 来自 rollout JSONL。
type codexThread struct {
	ID           string `db:"id"`
	RolloutPath  string `db:"rollout_path"`  // 完整绝对路径，可指向 archived_sessions
	CreatedAt    int64  `db:"created_at"`    // 秒时间戳
	UpdatedAt    int64  `db:"updated_at"`    // 秒时间戳
	CreatedAtMS  int64  `db:"created_at_ms"` // 毫秒时间戳（可能为 0）
	UpdatedAtMS  int64  `db:"updated_at_ms"` // 毫秒时间戳（可能为 0）
	Source       string `db:"source"`        // cli / vscode
	Cwd          string `db:"cwd"`
	Title        string `db:"title"`
	Archived     int64  `db:"archived"`
	FirstUserMsg string `db:"first_user_message"`
	Model        string `db:"model"`
	ThreadSource string `db:"thread_source"` // subagent → 子代理
}

// rolloutEntry 对应 rollout JSONL 每行结构
type rolloutEntry struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// sessionMetaPayload 对应 session_meta 的 payload 结构（平铺，非嵌套）。
// Source 为双形态：主会话是字符串（"cli"/"vscode"），subagent 会话是对象
// （如 {"subagent":{"thread_spawn":{...}}}），故用 RawMessage 承载，
// 字符串值经 sourceString 归一。
type sessionMetaPayload struct {
	ID            string          `json:"id"`
	Timestamp     string          `json:"timestamp"`
	Cwd           string          `json:"cwd"`
	Originator    string          `json:"originator"`
	CLIVersion    string          `json:"cli_version"`
	Source        json.RawMessage `json:"source"`
	ModelProvider string          `json:"model_provider"`
	ForkedFromID  string          `json:"forked_from_id"`
	// ParentThreadID/ThreadSource 是 Codex 子代理会话的家族标记：子代理
	// rollout 的 session_meta 声明父会话 id 与 thread_source=subagent，主会话
	// 为空。归因家族匹配依赖该父 id（见 db.MatchCodexRouterAttributions），
	// 与 ForkedFromID 的 resume/fork 语义相互独立。
	ParentThreadID string `json:"parent_thread_id"`
	ThreadSource   string `json:"thread_source"`
}

// sourceString 返回 Source 的字符串形态值；对象形态（subagent）或缺失返回空串。
func (p sessionMetaPayload) sourceString() string {
	if len(p.Source) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(p.Source, &s); err != nil {
		return ""
	}
	return s
}

// subagentParentThreadID 从对象形态 Source 降级提取子代理父会话 id
// （{"subagent":{"thread_spawn":{"parent_thread_id":"..."}}}）。顶层
// parent_thread_id 缺失时（旧版 Codex）作为降级来源；主会话/字符串形态返回空。
func (p sessionMetaPayload) subagentParentThreadID() string {
	if len(p.Source) == 0 {
		return ""
	}
	var obj struct {
		Subagent *struct {
			ThreadSpawn *struct {
				ParentThreadID string `json:"parent_thread_id"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	if err := json.Unmarshal(p.Source, &obj); err != nil {
		return ""
	}
	if obj.Subagent == nil || obj.Subagent.ThreadSpawn == nil {
		return ""
	}
	return obj.Subagent.ThreadSpawn.ParentThreadID
}

// ===== rollout 状态机 =====

// parseCodexRollout 解析单个 rollout JSONL，产出消息级 token 的 Messages 与 Session 元数据。
//
// 先解析 session_meta，与 fallback 合并出 sessionID/displayClient/cwd/ParentID；
// ChangedFile 模式下 fallback 为空，由 session_meta 提供。
//
// 状态机逐 entry 推进：
//   - turn_context 更新当前 model；
//   - response_item(message,assistant) 更新 lastAssistantID；
//   - event_msg(token_count) 关联到 lastAssistantID，跳过全零 usage（compaction 重置点），
//     同一 msg 多次非零 token_count 用 #序号 派生 ID。
//
// dates 非空时按 Message.Date 过滤；sessionID 缺失（fallback 与 session_meta 都无 id）时返回错误。
// 返回的 FileScanStatus 已填 Path/BadLines/FirstBad*/TrailingNewline（Before/After
// 快照与 Err 由 Collect 层补充）。
func parseCodexRollout(path string, fallback codexThread, dates map[string]struct{}) (CollectResult, FileScanStatus, error) {
	return parseCodexRolloutContext(context.Background(), path, fallback, dates)
}

func parseCodexRolloutContext(ctx context.Context, path string, fallback codexThread, dates map[string]struct{}) (CollectResult, FileScanStatus, error) {
	var status FileScanStatus
	status.Path = path
	lines, lineOutcome, err := parseRolloutJSONLContext(ctx, path)
	if err != nil {
		return CollectResult{}, status, err
	}
	outcome := lineOutcome

	// 合并 session_meta 与 fallback：fallback 优先，session_meta 逐字段补缺。
	// session_meta 可能多条（resume 追加），后一条的非空字段覆盖前一条；
	// extractSessionMeta 降级提取时只有 ID，逐字段合并不丢前一条其余字段。
	var meta sessionMetaPayload
	metaSource := ""
	for _, le := range lines {
		if err := ctx.Err(); err != nil {
			return CollectResult{}, status, err
		}
		if le.entry.Type != "session_meta" {
			continue
		}
		m, degraded, merr := extractSessionMeta(le.entry)
		if merr != nil {
			// 连 ID 都提取不到：session 无法归位，计入坏行（数据异常）。
			outcome.addBad(le.lineNo, merr)
			continue
		}
		if degraded {
			// payload 完整解析失败降级为仅提取 ID：字段可能缺失，计入坏行保守处理。
			outcome.addBad(le.lineNo, fmt.Errorf("session_meta payload 字段漂移，降级为仅提取 ID"))
		}
		if m.ID != "" {
			meta.ID = m.ID
		}
		if m.Cwd != "" {
			meta.Cwd = m.Cwd
		}
		if m.Originator != "" {
			meta.Originator = m.Originator
		}
		if m.ForkedFromID != "" {
			meta.ForkedFromID = m.ForkedFromID
		}
		if m.ParentThreadID != "" {
			meta.ParentThreadID = m.ParentThreadID
		}
		if m.ThreadSource != "" {
			meta.ThreadSource = m.ThreadSource
		}
		// 保留原始 Source（对象形态的子代理父链降级提取需要它；字符串形态
		// 仍由下方 metaSource 归一，现有 client 推断不受影响）。
		if len(m.Source) > 0 {
			meta.Source = m.Source
		}
		if s := m.sourceString(); s != "" {
			metaSource = s
		}
	}

	sessionID := fallback.ID
	if sessionID == "" {
		sessionID = meta.ID
	}
	// 子代理家族标记：顶层 parent_thread_id 优先，对象形态 source 降级提取。
	// state DB threads 不提供该关系，session_meta 缺失时保持空（主会话语义）。
	agentParentID := meta.ParentThreadID
	if agentParentID == "" {
		agentParentID = meta.subagentParentThreadID()
	}
	if agentParentID == sessionID {
		agentParentID = "" // 防御自环（异常数据不建立自我父子关系）
	}
	cwd := fallback.Cwd
	if cwd == "" {
		cwd = meta.Cwd
	}
	// state DB 的 source 列对 subagent 线程存的是 JSON 对象字符串，
	// 与 payload 对象形态一样不参与 cli/vscode 匹配，保持原样传入。
	source := fallback.Source
	if source == "" {
		source = metaSource
	}
	rawClient := inferClient(source, meta.Originator, fallback.ThreadSource)
	displayClient := model.RawClientToClient[rawClient]

	if sessionID == "" {
		return CollectResult{}, status, fmt.Errorf("rollout %s 缺少 session ID（state fallback 与 session_meta.id 均为空）", path)
	}

	currentModel := fallback.Model
	lastAssistantID := ""
	sequence := map[string]int{}

	// 重播去重状态。
	// codex 切换 rate_limits.limit_id 限流桶时会重播同一份完整 token 快照，
	// 逐条计入会导致用量虚高；用窄比对去重——只比对「同限流桶最近一条」和「紧邻上一条」，
	// 不做全表比对（否则会吞掉合法的计数器 reset 后再现旧值）。
	lastSigBySource := map[string]tokenUsageSignature{} // limit_id -> 上一条完整 (total,last) 签名
	prevTokenSig := tokenUsageSignature{}               // 紧邻上一条 (total,last) 复合签名
	var totalHighWater *codexUsage                      // total 累计高水位（跨 model/limit_id 全局）
	// 请求时长估算状态机：与重播去重并行逐事件推进，只在产出消息的
	// token_count（非重播、非全零、有 assistant 关联）上结算。
	var timer codexRequestTimer

	var (
		result   CollectResult
		firstTS  int64
		lastTS   int64
		parentID = meta.ForkedFromID
	)
	// fallback 可提供 ParentID（理论上 threads 表不存 forked_from_id，但保持扩展性）。

	for _, le := range lines {
		if err := ctx.Err(); err != nil {
			return CollectResult{}, status, err
		}
		entry := le.entry
		switch entry.Type {
		case "turn_context":
			var payload turnContextPayload
			if uerr := json.Unmarshal(entry.Payload, &payload); uerr != nil {
				// payload 结构漂移：模型名可能丢失，计入坏行（数据异常）。
				outcome.addBad(le.lineNo, fmt.Errorf("turn_context payload: %w", uerr))
			} else if payload.Model != "" {
				currentModel = payload.Model
			}
			if ts, ok := parseCodexTimingTimestamp(entry.Timestamp); ok {
				timer.observeTiming(ts, codexTimingBoundary, nil)
			}
		case "response_item":
			var payload responseItemPayload
			if uerr := json.Unmarshal(entry.Payload, &payload); uerr != nil {
				// payload 结构漂移：assistant 关联可能丢失，计入坏行（数据异常）。
				outcome.addBad(le.lineNo, fmt.Errorf("response_item payload: %w", uerr))
			} else {
				if payload.Type == "message" && payload.Role == "assistant" {
					lastAssistantID = payload.ID
				}
				if kind, ok := classifyResponseItemTiming(payload); ok {
					if ts, tsOK := parseCodexTimingTimestamp(entry.Timestamp); tsOK {
						timer.observeTiming(ts, kind, nil)
					}
				}
			}
		case "event_msg":
			var payload tokenCountPayload
			if uerr := json.Unmarshal(entry.Payload, &payload); uerr != nil {
				// payload 结构漂移：token 事件可能丢失，计入坏行（数据异常）。
				outcome.addBad(le.lineNo, fmt.Errorf("event_msg payload: %w", uerr))
				continue
			}
			if payload.Type == "task_started" || payload.Type == "turn_aborted" {
				kind := codexTimingTurnAborted
				if payload.Type == "task_started" {
					kind = codexTimingTaskStarted
				}
				if ts, ok := parseCodexTimingTimestamp(entry.Timestamp); ok {
					timer.observeTiming(ts, kind, nil)
				}
			}
			if payload.Type != "token_count" {
				continue
			}
			last := payload.Info.LastTokenUsage
			total := payload.Info.TotalTokenUsage
			// 两者都无：非 token 计数事件（仅含 rate_limits），跳过。
			if last == nil && total == nil {
				continue
			}
			// 全零 last 且无 total：compaction 重置点，跳过且不污染游标。
			if last != nil && last.isZero() && total == nil {
				continue
			}
			// === 重播判定 ===
			// 仅在带有效 total 时启用（空对象 {} 已被 UnmarshalJSON 过滤为 nil）；
			// 纯 last 重复不去重——仅凭「本轮用量相同」不足以证明是重播。
			// 同源与紧邻判定都基于完整 (total,last) 签名，仅比 total 会误杀
			// 「同 limit_id 下 total 相同、last 不同」的合法事件。
			hasTotal := total != nil
			curSig := tokenUsageSignature{total: total, last: last}
			duplicate := hasTotal && (prevTokenSig.equal(curSig) || // 紧邻重播（含跨 limit_id）
				lastSigBySource[payload.RateLimits.LimitID].equal(curSig)) // 同源重播
			if hasTotal {
				lastSigBySource[payload.RateLimits.LimitID] = curSig
			}
			prevTokenSig = curSig
			if duplicate {
				// 重播：不计序号、不生成 Message、不推进高水位；但计时状态机
				// 的「最新 token_count」锚点仍须推进（见 noteReplayedTokenCount），
				// 否则其后同批的旧布局补写输出会污染下一请求的起点。
				if ts, tsOK := parseCodexTimingTimestamp(entry.Timestamp); tsOK {
					timer.noteReplayedTokenCount(ts)
				}
				continue
			}
			// === delta 选取 ===
			// last 存在即优先用 last（哪怕全零——全零表示本轮无用量，由 zero-delta 抑制）；
			// 仅 last 缺失时才回退到 total-only 高水位差减。
			var usage codexUsage
			if last != nil {
				usage = *last
			} else if total != nil {
				usage = computeDelta(totalHighWater, total)
				// total-only 差减可能产生 input=0,cached>0 的脏组合（累计 cached 涨而 input 未涨），
				// clamp 到 cached<=input，避免落库 cache>input 的消息。
				// 仅对 total-only 差减结果 clamp：last 是 codex 显式给出的本轮用量，信任原值。
				if usage.CachedInputTokens > usage.InputTokens {
					usage.CachedInputTokens = usage.InputTokens
				}
			} else {
				continue
			}
			// === 高水位推进 ===
			// 只要带有效 total 就推进，不论本条走 last 还是 total 差减路径。
			// 否则「last=100,total=100」后接「空last,total=150」会算成 100+150，
			// 正确应为 100+(150-100)=100+50。
			if total != nil {
				if totalHighWater == nil {
					totalHighWater = &codexUsage{}
				}
				updateHighWater(totalHighWater, total)
			}
			// === zero delta 抑制序号 ===
			// 全零 delta（显式零 last，或 total-only 高水位未涨）不分配序号、不生成 Message，
			// 避免 zero token 消息污染库。
			if usage.isZero() {
				continue
			}
			if lastAssistantID == "" {
				// 带非零 usage 的 token_count 缺少前置 assistant 关联：完整 rollout 中
				// token_count 前必有 response_item，此形态属数据异常（前半缺失或上游
				// 漂移），计入坏行保守处理。
				outcome.addBad(le.lineNo, fmt.Errorf("token_count 缺少前置 assistant 消息关联"))
				continue
			}
			index := sequence[lastAssistantID]
			sequence[lastAssistantID] = index + 1

			ts, err := parseCodexTimestamp(entry.Timestamp)
			if err != nil {
				return CollectResult{}, status, err
			}
			durationMS := estimateDurationMS(usage.OutputTokens,
				timer.finishRequest(ts, last))
			message := codexMessageFromUsage(ts, lastAssistantID, index,
				sessionID, agentParentID, displayClient, currentModel, cwd, usage)
			message.DurationMS = durationMS
			// 追踪 rollout 时间范围（用于 Session FirstTS/LastTS）。
			if firstTS == 0 || ts < firstTS {
				firstTS = ts
			}
			if ts > lastTS {
				lastTS = ts
			}
			if len(dates) > 0 {
				if _, ok := dates[message.Date]; !ok {
					continue
				}
			}
			result.Messages = append(result.Messages, message)
		case "token_usage_record":
			// 响应结束时的用量记录（时长估算的优先终点来源）；行级解析
			// 失败只损失计时精度，不影响采集主流程。
			if ts, ok := parseCodexTimingTimestamp(entry.Timestamp); ok {
				timer.observeTiming(ts, codexTimingUsageRecord, parseCodexUsageRecordUsage(entry.Payload))
			}
		}
	}

	// 构造 Session 元数据。
	// FirstTS/LastTS 优先 state 字段，缺失时取 rollout 全部事件时间范围。
	sessFirst := threadEffectiveTS(fallback.CreatedAt, fallback.CreatedAtMS)
	sessLast := threadEffectiveTS(fallback.UpdatedAt, fallback.UpdatedAtMS)
	if sessFirst == 0 {
		sessFirst = firstTS
	}
	if sessLast == 0 {
		sessLast = lastTS
	}
	// 合并 ParentID：fallback.ThreadSource 不影响；session_meta.forked_from_id 优先。
	mergedParent := parentID
	session := model.Session{
		ID:            sessionID,
		Client:        displayClient,
		Directory:     cwd,
		Project:       codexProjectName(cwd),
		Title:         fallback.Title,
		FirstTS:       sessFirst,
		LastTS:        sessLast,
		ParentID:      mergedParent,
		AgentParentID: agentParentID,
	}
	// 会话元数据携带策略（两分）：
	//   - 有命中消息：携带完整 Session（正常路径，标题/目录等随消息一起刷新）；
	//   - 无命中消息但携带父关系：只进 SessionRelations（engine 用专用写入仅更新
	//     agent_parent_id，不触碰 directory/project/parent_id/title）。
	// 日期过滤不改变第二条判断：中间代理昨日有消息、其消息在本轮被日期过滤掉
	// 时，今日孙代理的家族父链仍需要「mid→root」这条关系；关系专用写入不覆盖
	// 完整元数据，保留它是安全的（否则跨日期家族在新库/未重采场景下断链）。
	if len(result.Messages) > 0 {
		result.Sessions = []model.Session{session}
	} else if agentParentID != "" {
		result.SessionRelations = []model.Session{{
			ID:            session.ID,
			Client:        session.Client,
			AgentParentID: agentParentID,
		}}
	}

	outcome.fillStatus(&status)
	return result, status, nil
}

// parseRolloutWithStatus 解析单个 rollout 并组装逐文件状态（读前/读后快照 +
// 坏行汇总日志；快照语义与其余 JSONL collector 的 Collect 层组装一致）。
func parseRolloutWithStatus(ctx context.Context, path string, fallback codexThread,
	dateSet map[string]struct{}, logger *slog.Logger) (CollectResult, FileScanStatus, error) {
	before := fsident.SnapshotOfFile(path)
	part, status, err := parseCodexRolloutContext(ctx, path, fallback, dateSet)
	status.Before = before
	status.After = fsident.SnapshotOfFile(path)
	if status.BadLines > 0 {
		logger.Debug("Codex rollout line parse failed, skipped",
			"rollout_path", path, "count", status.BadLines,
			"first_line", status.FirstBadLine, "error", status.FirstBadErr)
	}
	return part, status, err
}

// codexMessageFromUsage 将单个非零 last_token_usage 转为 Message。
// total：使用源值；源为 0 但有 input/output 时回退 input+output。
// fresh = input - cached（cacheCreate 为 0）。
func codexMessageFromUsage(ts int64, messageID string, index int,
	sessionID, agentParentID, client, currentModel, cwd string, usage codexUsage) model.Message {
	total := usage.TotalTokens
	if total == 0 && (usage.InputTokens != 0 || usage.OutputTokens != 0) {
		total = usage.InputTokens + usage.OutputTokens
	}
	return model.Message{
		ID:            fmt.Sprintf("%s#%d", messageID, index),
		SessionID:     sessionID,
		AgentParentID: agentParentID,
		Client:        client,
		Date:          codexTsMsToDate(ts),
		TS:            ts,
		Model:         currentModel,
		// Codex CLI/App 当前均为官方 OpenAI 渠道；rollout 未提供 provider 字段，
		// 因而在采集时填入确定的来源归因，不能依赖用户展示别名。
		Provider:         "OpenAI",
		Directory:        cwd,
		Project:          codexProjectName(cwd),
		InputTokens:      usage.InputTokens,
		FreshInputTokens: model.SubtractCache(usage.InputTokens, usage.CachedInputTokens, 0),
		OutputTokens:     usage.OutputTokens,
		CacheReadTokens:  usage.CachedInputTokens,
		ReasoningTokens:  usage.ReasoningOutputTokens,
		TotalTokens:      total,
	}
}

// parseCodexTimestamp 解析 RFC3339Nano 时间戳为毫秒。
func parseCodexTimestamp(timestamp string) (int64, error) {
	parsed, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return 0, fmt.Errorf("解析 Codex token_count 时间失败: %w", err)
	}
	return parsed.UnixMilli(), nil
}

// ===== state DB 查询 =====

// StateDBInfo 描述一个被发现的 Codex 状态库：枚举路径、真实路径与库新鲜度
// （库主文件与同名 -wal 修改时间的最大值）。
type StateDBInfo struct {
	// Path 是枚举到的路径，保持 Join 的原形态：已见集合以它为键，日志也用它。
	// 根目录的库是指向 sqlite/ 下真实文件的符号链接时，子目录层的同一文件已按
	// 真实路径去重，Path 仍是根目录链接；链接后来被移除而目标仍在时，子目录层
	// 会以真实路径再次发现它，并因不在已见集合中被视为新见补扫一次——补扫幂等。
	Path string
	// RealPath 是 Path 经 filepath.EvalSymlinks 解析后的真实路径，解析失败时
	// 等于 Path。文件自身不是符号链接时两者相同；祖先目录是符号链接时（如
	// macOS 的 /var）RealPath 指向解析后的位置，访问的是同一文件。新鲜度与
	// -wal 探测一律以 RealPath 为准：链接库的 -wal 在目标文件旁，不在链接旁。
	RealPath string
	Mtime    time.Time
}

// StateDBDiscovery 是一次状态库发现的结果。DBs 是按新鲜度降序排列的已确认库。
// IncompleteErr 表示子目录无法枚举或候选文件状态未知。已确认的库仍可产出，
// 部分失败轮保留游标、已见集合和待校验标记。
type StateDBDiscovery struct {
	DBs           []StateDBInfo
	IncompleteErr error
}

// codexReadDir 是发现函数枚举目录的入口，生产恒为 os.ReadDir；仅供测试替换
// 以构造「目录存在但无法枚举」（权限错误在以 root 运行的容器里无法用 chmod
// 复现）。
var codexReadDir = os.ReadDir

// DiscoverCodexStateDBs 查找 Codex 状态根目录下的全部状态库：候选为根目录下
// 的直接 state_*.sqlite 与 sqlite/ 固定子目录下的 state_*.sqlite，两层各枚举
// 一次，只收普通文件；两层经符号链接命中同一文件时按真实路径去重，保留先
// 枚举到的路径。结果按库新鲜度降序排列，新鲜度相同按路径字典序升序，保证
// 确定性。
//
// 返回的 error 只覆盖发现范围本身的失败：状态根目录不存在、不是目录、根目录
// 枚举失败或文件名匹配失败。子目录或候选文件确认不存在时直接跳过；
// 无法确认时保留健康候选，并通过 IncompleteErr 报告部分失败。
func DiscoverCodexStateDBs(stateDir string) (StateDBDiscovery, error) {
	info, err := os.Stat(stateDir)
	if os.IsNotExist(err) {
		return StateDBDiscovery{}, fmt.Errorf("state 目录不存在: %s", stateDir)
	}
	if err != nil {
		return StateDBDiscovery{}, fmt.Errorf("访问 state 目录失败: %w", err)
	}
	if !info.IsDir() {
		return StateDBDiscovery{}, fmt.Errorf("state 路径不是目录: %s", stateDir)
	}

	discovery := StateDBDiscovery{}
	dirs := []string{stateDir}
	sqliteDir := filepath.Join(stateDir, "sqlite")
	sqliteInfo, statErr := os.Stat(sqliteDir)
	switch {
	case statErr == nil && sqliteInfo.IsDir():
		dirs = append(dirs, sqliteDir)
	case statErr != nil && !os.IsNotExist(statErr):
		// 不是「确认不存在」（如权限错误）：这一层有没有库无法确认。
		discovery.IncompleteErr = fmt.Errorf("访问 sqlite 子目录失败: %w", statErr)
	}
	// statErr == nil 且不是目录：sqlite/ 位置是普通文件，确认没有这一层。

	seen := make(map[string]struct{})
	var infos []StateDBInfo
	for _, dir := range dirs {
		entries, readErr := codexReadDir(dir)
		if readErr != nil {
			if dir == stateDir {
				return StateDBDiscovery{}, fmt.Errorf("读取 state 目录失败: %w", readErr)
			}
			// 已确认是目录却枚举失败（权限，或竞态下被换成非目录）：这一层
			// 不完整，根目录层结果照常返回。
			discovery.IncompleteErr = errors.Join(discovery.IncompleteErr, fmt.Errorf("读取 sqlite 子目录失败: %w", readErr))
			continue
		}
		for _, entry := range entries {
			matched, matchErr := filepath.Match("state_*.sqlite", entry.Name())
			if matchErr != nil {
				return StateDBDiscovery{}, fmt.Errorf("匹配 state DB 文件名失败: %w", matchErr)
			}
			if !matched {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			fileInfo, statErr := os.Stat(path)
			if os.IsNotExist(statErr) {
				// 条目已消失或是悬空链接，当前没有可读的状态库。
				continue
			}
			if statErr != nil {
				discovery.IncompleteErr = errors.Join(discovery.IncompleteErr,
					fmt.Errorf("访问 state DB %s 失败: %w", path, statErr))
				continue
			}
			if !fileInfo.Mode().IsRegular() {
				continue
			}
			// 去重键连祖先目录上的链接一起解析：sqlite/ 指回状态根目录自身时，
			// 两层枚举到的都是非链接文件，只有真实路径能识别它们是同一个。
			realPath := path
			if real, linkErr := filepath.EvalSymlinks(path); linkErr == nil {
				realPath = real
			}
			if _, dup := seen[realPath]; dup {
				continue
			}
			seen[realPath] = struct{}{}
			infos = append(infos, StateDBInfo{
				Path:     path,
				RealPath: realPath,
				Mtime:    stateDBMtime(realPath, fileInfo.ModTime()),
			})
		}
	}

	sort.Slice(infos, func(i, j int) bool {
		if !infos[i].Mtime.Equal(infos[j].Mtime) {
			return infos[i].Mtime.After(infos[j].Mtime)
		}
		return infos[i].Path < infos[j].Path
	})
	discovery.DBs = infos
	return discovery, nil
}

// FindCodexStateDBs 要求完整发现，发现不完整时返回错误。可消费部分结果的
// 调用方使用 DiscoverCodexStateDBs。
func FindCodexStateDBs(stateDir string) ([]StateDBInfo, error) {
	discovery, err := DiscoverCodexStateDBs(stateDir)
	if err != nil {
		return nil, err
	}
	if discovery.IncompleteErr != nil {
		return nil, discovery.IncompleteErr
	}
	return discovery.DBs, nil
}

// stateDBMtime 返回库主文件与同名 -wal 修改时间的较大者。realPath 须是库的
// 真实路径（StateDBInfo.RealPath），这样符号链接库的 -wal 取目标文件旁的那
// 份，而不是链接旁（通常不存在）。main 是已 Stat 到的主文件 mtime（os.Stat
// 跟随链接，本就是目标的）；-wal 不存在或读取失败时以 main 为准（-wal 是
// 可选伴随文件，随时可能出现或消失）。
func stateDBMtime(realPath string, main time.Time) time.Time {
	walInfo, walErr := os.Stat(realPath + "-wal")
	if walErr != nil {
		return main
	}
	if walInfo.ModTime().After(main) {
		return walInfo.ModTime()
	}
	return main
}

// codexThreadColumns 是 threads 表查询的列清单与行序，全部读取路径共用：
// COALESCE 处理可空列，按 (updated_at_ms,id) 排序便于增量游标推进。
const codexThreadColumns = `SELECT COALESCE(id,''),COALESCE(rollout_path,''),COALESCE(cwd,''),COALESCE(title,''),
       COALESCE(created_at,0),COALESCE(updated_at,0),
       COALESCE(created_at_ms,0),COALESCE(updated_at_ms,0),
       COALESCE(source,''),COALESCE(archived,0),COALESCE(first_user_message,''),
       COALESCE(model,''),COALESCE(thread_source,'')
FROM threads`

// readThreads 从 state DB 读取所有 threads（只读元数据 + rollout_path，不再读 tokens_used）。
// 无 WHERE 条件：与增量查询不同，updated_at_ms 为 NULL 的 thread 也会被返回，
// 新发现库的全量补扫必须走这条路径。
func readThreads(ctx context.Context, dbPath string) ([]codexThread, error) {
	return queryThreads(ctx, dbPath, codexThreadColumns+`
ORDER BY updated_at_ms,id`, nil)
}

// readThreadsIncremental 按 (updated_at_ms,id) 复合游标增量查询 threads。
// WHERE 直接比较 updated_at_ms 列，该列为 NULL 的 thread 不会被返回。
func readThreadsIncremental(ctx context.Context, dbPath string, cursor model.SyncCursor) ([]codexThread, error) {
	query := codexThreadColumns + `
WHERE updated_at_ms>? OR (updated_at_ms=? AND id>?)
ORDER BY updated_at_ms,id`
	args := []interface{}{cursor.Value, cursor.Value, cursor.ID}
	return queryThreads(ctx, dbPath, query, args)
}

// codexThreadIDQueryChunkSize 是按 id 点查的单块上限：IN 列表按此分块，控制单条
// 语句的占位符规模（与用量库 IN 查询的分块惯例同为 500）。
const codexThreadIDQueryChunkSize = 500

// splitCodexThreadIDChunks 把 id 列表按 size 分块并丢弃空 id（空 id 不可能命中）。
func splitCodexThreadIDChunks(ids []string, size int) [][]string {
	var chunks [][]string
	var chunk []string
	for _, id := range ids {
		if id == "" {
			continue
		}
		if len(chunk) == size {
			chunks = append(chunks, chunk)
			chunk = nil
		}
		chunk = append(chunk, id)
	}
	if len(chunk) > 0 {
		chunks = append(chunks, chunk)
	}
	return chunks
}

// readThreadsByIDs 按 thread id 集合点查单个 state DB：id 按 codexThreadIDQueryChunkSize
// 分块、每块一条 WHERE id IN (…) 查询，块内结果拼接返回（块间无全局顺序，调用方
// 按 id 合并、不依赖顺序）。空 id 集合不打开库直接返回；任一块查询失败整体返回
// 错误（不返回残缺结果），由调用方按库降级。查询不涉及 updated_at_ms 列，
// 不受该列为 NULL 的影响。
func readThreadsByIDs(ctx context.Context, dbPath string, ids []string) ([]codexThread, error) {
	chunks := splitCodexThreadIDChunks(ids, codexThreadIDQueryChunkSize)
	if len(chunks) == 0 {
		return nil, nil
	}
	var threads []codexThread
	for _, chunk := range chunks {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		query := codexThreadColumns + `
WHERE id IN (` + placeholders + `)
ORDER BY updated_at_ms,id`
		args := make([]interface{}, 0, len(chunk))
		for _, id := range chunk {
			args = append(args, id)
		}
		part, err := queryThreads(ctx, dbPath, query, args)
		if err != nil {
			return nil, err
		}
		threads = append(threads, part...)
	}
	return threads, nil
}

// ===== 已见状态库集合 =====

// encodeStateDBSet 把已见状态库路径集合编码为排序后的 JSON 数组：空集合（含 nil）
// 编码为 "[]"，与「无记录」的空字符串可区分；排序使同一集合的编码稳定。
func encodeStateDBSet(paths []string) string {
	sorted := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" {
			sorted = append(sorted, p)
		}
	}
	sort.Strings(sorted)
	b, err := json.Marshal(sorted)
	if err != nil {
		// []string 的 Marshal 不会失败；防御性兜底仍返回合法空数组。
		return "[]"
	}
	return string(b)
}

// decodeStateDBSet 解码 encodeStateDBSet 的输出。recorded 为 false 表示「无记录」：
// 输入为空字符串，或内容不是 JSON 字符串数组（此时返回 err 供调用方打日志，
// 调用方按无记录处理、不中断采集）。recorded 为 true 时 set 为去重后的路径集合，
// "[]" 解码为已持久化的空集合。
func decodeStateDBSet(s string) (set map[string]struct{}, recorded bool, err error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, false, nil
	}
	set = make(map[string]struct{})
	if trimmed == "[]" {
		return set, true, nil
	}
	if !strings.HasPrefix(trimmed, "[") {
		return nil, false, fmt.Errorf("已见状态库集合不是 JSON 数组: %q", s)
	}
	var paths []string
	if err := json.Unmarshal([]byte(trimmed), &paths); err != nil {
		return nil, false, fmt.Errorf("解析已见状态库集合失败: %w", err)
	}
	for _, p := range paths {
		if p != "" {
			set[p] = struct{}{}
		}
	}
	return set, true, nil
}

// queryThreads 执行查询并扫描 codexThread。
func queryThreads(ctx context.Context, dbPath, query string, args []interface{}) ([]codexThread, error) {
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return nil, fmt.Errorf("打开 state DB 失败: %w", err)
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询 threads 失败: %w", err)
	}
	defer rows.Close()

	var threads []codexThread
	for rows.Next() {
		var t codexThread
		if err := rows.Scan(
			&t.ID, &t.RolloutPath, &t.Cwd, &t.Title,
			&t.CreatedAt, &t.UpdatedAt,
			&t.CreatedAtMS, &t.UpdatedAtMS,
			&t.Source, &t.Archived, &t.FirstUserMsg,
			&t.Model, &t.ThreadSource,
		); err != nil {
			return nil, fmt.Errorf("扫描 thread 失败: %w", err)
		}
		threads = append(threads, t)
	}
	return threads, rows.Err()
}

// ===== rollout JSONL 解析 =====

// rolloutLine 保留源行号的 rollout 条目（坏行汇总定位线索）。
type rolloutLine struct {
	entry  rolloutEntry
	lineNo int
}

// parseRolloutJSONL 解析 rollout JSONL 文件
func parseRolloutJSONL(path string) ([]rolloutLine, parseFileOutcome, error) {
	return parseRolloutJSONLContext(context.Background(), path)
}

// parseRolloutJSONLContext 逐行解析 rollout JSONL。行 Unmarshal 失败与超过
// maxJSONLLineSize 的超限行计入 outcome 坏行计数（超限行数据丢弃但继续读取，
// 均阻止跳过门推进），尾行是否以 \n 终结一并检测（压缩形态改为帧完整性判定，
// 见函数体注释）；IO 错误与 ctx 取消返回 err。
func parseRolloutJSONLContext(ctx context.Context, path string) ([]rolloutLine, parseFileOutcome, error) {
	var outcome parseFileOutcome
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, outcome, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, outcome, fmt.Errorf("打开 rollout JSONL 失败: %w", err)
	}
	defer file.Close()

	// 压缩形态（*.jsonl.zst）经 zstd 流式解码后进入行迭代器，行级语义（超长行
	// 上限、坏行计数、ctx 取消）全部作用于解压后的数据流。
	compressed := strings.HasSuffix(path, ".jsonl.zst")
	var reader io.Reader = file
	if compressed {
		zr, zerr := zstd.NewReader(file)
		if zerr != nil {
			return nil, outcome, fmt.Errorf("初始化 zstd 解码失败: %w", zerr)
		}
		defer zr.Close()
		reader = zr
	}

	var entries []rolloutLine
	it := newJSONLLineIter(ctx, reader, maxJSONLLineSize)
	for it.Next() {
		if it.Oversized() {
			outcome.addBad(it.LineNo(), errJSONLLineOversized)
			continue
		}
		raw := it.Line()
		if len(raw) == 0 {
			continue
		}

		var entry rolloutEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			outcome.addBad(it.LineNo(), err) // 跳过解析失败的行，但计入坏行（阻止跳过门推进）
			continue
		}
		entries = append(entries, rolloutLine{entry: entry, lineNo: it.LineNo()})
	}

	if err := it.Err(); err != nil {
		return nil, outcome, err
	}
	if compressed {
		// 压缩形态以帧完整性代替尾行检测：解压流迭代正常结束（it.Err()==nil，
		// 即 zstd 帧完整解码至 EOF）即视为完整——「尾行可能仍在写」的语义只对
		// Codex 追加写入的 .jsonl 成立，完整的 zstd 帧要么整体解码成功，要么经
		// 解码错误走文件级失败路径；无校验和的中段损坏可能解出垃圾流而非解码
		// 错误，由坏行计数兜底（FullyParsed 要求 BadLines==0，与 .jsonl 形态
		// 中段损坏风险对称）。
		outcome.trailingNewline = true
	} else if fi, serr := file.Stat(); serr == nil {
		// 尾行未以 \n 终结：可能仍在写，不得视为完整采集。
		outcome.trailingNewline = tailHasNewline(file, fi.Size())
	}
	if err := ctx.Err(); err != nil {
		return nil, outcome, err
	}
	return entries, outcome, nil
}

// extractSessionMeta 从 rolloutEntry 提取 session_meta payload。
// 完整解析失败（未知字段类型漂移，如 subagent 的 source 对象）时降级为仅提取 ID：
// 会话可建立，其余字段为零值，由 fallback 或前一条 meta 的逐字段合并补足；
// 连 ID 都提取不到才返回错误。降级与失败都返回给调用方计入坏行（数据异常）。
func extractSessionMeta(entry rolloutEntry) (meta *sessionMetaPayload, degraded bool, err error) {
	if entry.Type != "session_meta" {
		return nil, false, fmt.Errorf("entry type is %q, not session_meta", entry.Type)
	}
	var m sessionMetaPayload
	if uerr := json.Unmarshal(entry.Payload, &m); uerr != nil {
		var idOnly struct {
			ID string `json:"id"`
		}
		if ierr := json.Unmarshal(entry.Payload, &idOnly); ierr != nil || idOnly.ID == "" {
			return nil, false, fmt.Errorf("解析 session_meta payload 失败: %w", uerr)
		}
		return &sessionMetaPayload{ID: idOnly.ID}, true, nil
	}
	return &m, false, nil
}

// ===== 辅助函数 =====

func codexProjectName(directory string) string {
	return projectBase(directory)
}

// inferClient 推断客户端类型。
// 优先级：originator > source > 默认 CLI。
// threadSource 用于区分子代理（subagent），不影响 CLI/App 判断。
func inferClient(source, originator, threadSource string) string {
	originatorLower := strings.ToLower(originator)

	if strings.Contains(originatorLower, "desktop") {
		return model.RawClientCodexApp
	}
	if strings.Contains(originatorLower, "cli") || strings.Contains(originatorLower, "tui") {
		return model.RawClientCodexCLI
	}

	switch source {
	case "vscode":
		return model.RawClientCodexApp
	case "cli":
		return model.RawClientCodexCLI
	}

	return model.RawClientCodexCLI
}

// threadEffectiveTS 返回线程的有效毫秒时间戳。
// 优先使用毫秒字段（如果非零），否则秒字段 × 1000
func threadEffectiveTS(sec, ms int64) int64 {
	if ms > 0 {
		return ms
	}
	if sec > 0 {
		return sec * 1000
	}
	return 0
}

// codexTsMsToDate 毫秒时间戳转日期字符串。
// 独立定义：遵循客户端文件独立性原则，不复用其他 collector 的 helper。
func codexTsMsToDate(tsMs int64) string {
	if tsMs <= 0 {
		return ""
	}
	t := time.UnixMilli(tsMs)
	return t.Format("2006-01-02")
}
