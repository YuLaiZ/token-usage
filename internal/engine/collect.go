package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
	"github.com/YuLaiZ/token-usage/internal/runtimecfg"
	"github.com/YuLaiZ/token-usage/internal/ui"
)

// RunCollect 采集主循环（公共函数）。
// collect 命令和守护进程的 collectFunc 共用此函数。
//
// client 路径（req.Source="" 或 "client"）：collector 读取 → (CLI 模式) router 外部读取 →
// 单事务写入（persistClientBatch）。
// router 路径（req.Source="router"）：不调用 client collector，只补 router 字段。
//
// recordError=false 仅用于重试失败时避免新增错误记录；成功后恢复历史错误的逻辑始终执行。
// out 非 nil 时输出控制台反馈（collect 命令）；nil 时静默（守护进程，仅 log 入文件）。
// skipCollected=true 时按 collection_log 过滤已采集 date（仅 CLI/手工重试 Dates 非空时生效）。
func RunCollect(ctx context.Context, deps *Deps, usageDB *db.DB, log *slog.Logger,
	out io.Writer, client string, req collector.CollectRequest,
	recordError bool, skipCollected bool) Result {
	result := Result{}
	if ctx == nil {
		ctx = context.Background()
	}
	if log == nil {
		log = slog.Default()
	}
	if deps == nil || deps.cfg == nil {
		result.Err = errors.New(ui.Bi("collect deps or config must not be empty", "采集依赖或配置不能为空"))
		return result
	}
	if usageDB == nil {
		result.Err = errors.New(ui.Bi("usage DB must not be empty", "usage DB 不能为空"))
		return result
	}
	if err := ctx.Err(); err != nil {
		result.Err = err
		return result
	}
	// recordFailure 记录失败到传入的 *result（供 runRouterOnlyCollect 用独立 result）。
	// stage 参数为自带失败语义的双语短语（英文极短动词式 + 中文原文字词）。
	// 错误消息会进入 collection_errors.message，query 警告与 errors 表格均按
	// 50 显示宽度截断（中文每字占 2 列），英文段必须极短以保住失败原因可见。
	recordFailure := func(res *Result, source string, failedDates []string, stage string, cause error) {
		prefix := source + " "
		if fullScanErrorSource(source) && len(req.Dates) > 0 {
			prefix = datedCollectErrorPrefix(source)
		}
		wrapped := fmt.Errorf("%s%s: %w", prefix, stage, cause)
		res.Err = errors.Join(res.Err, wrapped)
		// dates 只打摘要（数量+首尾）：周期全量复核的部分失败可能携带数十个
		// 日期，整集打印会淹没日志；错误表仍登记完整集合。
		log.Error("collection stage failed", "client", source, "stage", stage, "dates", summarizeDates(failedDates), "error", cause)
		if recordError {
			if err := db.RecordErrorsByDate(ctx, usageDB, failedDates, source, wrapped.Error(), ""); err != nil {
				res.Err = errors.Join(res.Err, err)
			}
		}
	}
	fail := func(source string, failedDates []string, stage string, cause error) {
		recordFailure(&result, source, failedDates, stage, cause)
	}

	// Source=router 专用路径：前置条件 client 非空且 deps.RouterFor(client) 非 nil。
	if req.Source == collector.CollectSourceRouter {
		return runRouterOnlyCollect(ctx, deps, usageDB, log, out, client, req, recordFailure)
	}

	// SyncTitles 纯标题同步请求（daemon 的 Codex 索引轮询器产出）：不跑任何
	// collector，只把标题索引命中同步进 sessions。仅对已启用的 codex 生效；
	// 其他 client 收到属装配错误，静默返回零值结果（无生产装配路径，防御）。
	if req.SyncTitles {
		if client != "codex" || !hasCollector(deps, "codex") || !collectorEnabled(deps, "codex") {
			return result
		}
		result.Matched = true
		result.Attempted++
		if err := runCodexTitleSync(ctx, deps, usageDB, log); err != nil {
			fail("codex", failureDates(req, nil), ui.Bi("sync titles", "同步标题失败"), err)
			return result
		}
		result.Succeeded++
		return result
	}

	// mimocode Desktop 拆分 reconciliation：仅在显式 mimocode 采集或全
	// 客户端入口（client==""）检查 pending——其他客户端的采集与 watcher
	// 事件绝不被 mimocode 的 reconciliation 故障拖累；router-only 路径已在
	// 上方提前返回、不触发。daemon catch-up 逐 client 调用本函数，故每个
	// startup 只在 mimocode 的那次触发一次。失败保留 pending，recordError=true
	// 时记录 collection_errors，不阻塞常规采集——下次采集自动重试；未启用时悬置。
	if client == "" || client == "mimocode" {
		var reconcileReady = true
		if shouldRearmMimoFullReconcile(deps, client, req) {
			if err := db.MimoReconcileRearm(ctx, usageDB); err != nil {
				log.Error("mimocode split reconcile re-arm failed", "error", err)
				if recordError {
					recordMimoReconcileFailure(ctx, usageDB, log, err)
				}
				result.Err = errors.Join(result.Err, err)
				reconcileReady = false
			}
		}
		if reconcileReady {
			if err := runMimoReconciliationIfPending(ctx, deps, usageDB, log, out); err != nil {
				log.Error("mimocode split reconcile failed, will retry on next collect", "error", err)
				// 与其余采集阶段保持同一 recordError 合同：普通采集记录失败；
				// collect retry 传 false，只更新既有错误的 retry_count，不得再造一条。
				if recordError {
					recordMimoReconcileFailure(ctx, usageDB, log, err)
				}
				result.Err = errors.Join(result.Err, err)
			}
		}
	}

	// codexAttempted 记录本轮是否实际尝试了 codex 采集（匹配且已启用）：
	// 循环后据此追加一次标题索引同步（顺序约束：先正常采集，再做索引标题
	// 更新；独立于采集成败——索引同步不依赖 state/rollout 读取结果）。
	codexAttempted := false
	for _, c := range deps.collectors {
		if client != "" && c.Name() != client {
			continue
		}
		result.Matched = true
		clientCfg, ok := deps.cfg.ClientConfig(c.Name())
		if !ok || !clientCfg.Enabled {
			continue
		}
		result.Attempted++
		if c.Name() == "codex" {
			codexAttempted = true
		}
		// 受控 agent 判定根：同一轮采集内复用，避免 gate 构造与门记录写入
		// 两次独立发现之间的瞬时窗口。
		agentRoots := claudeAgentRootsFor(deps, c.Name())

		// 按本 collector 装配独立请求（不共享可变 Cursors map），完成去重/游标加载。
		creq, allCollected, err := requestForCollector(ctx, usageDB, c, req, skipCollected)
		if err != nil {
			fail(c.Name(), failureDates(req, nil), ui.Bi("setup", "装配请求失败"), err)
			continue
		}
		if allCollected {
			result.Succeeded++
			log.Info("already collected, skipping", "client", c.Name(), "dates", req.Dates)
			if out != nil {
				fmt.Fprintf(out, "✓ %s: %s\n", c.Name(),
					ui.Bi(fmt.Sprintf("all %d dates already collected, skipping", len(req.Dates)),
						fmt.Sprintf("已采集 %d 个日期，跳过", len(req.Dates))))
			}
			continue
		}

		// 每次采集每 client 必打的开始心跳，属预期行为，降 Debug 保留排查轨迹。
		log.Debug("collection started", "client", c.Name(), "dates", creq.Dates,
			"changed_file", creq.ChangedFile, "incremental", creq.Incremental)
		// catch-up 全扫路径注入跳过门（唯一作用域，且仅对支持的 client）；
		// 门表预取失败时降级为无门全读（门是优化不是依赖，不得阻断采集）。
		if req.ScanExistingJSONL && scanGateSupported(c.Name()) {
			records, gerr := db.GetFileScanLogs(ctx, usageDB, c.Name())
			if gerr != nil {
				log.Warn("scan gate prefetch failed, collecting without gate", "client", c.Name(), "error", gerr)
			} else {
				creq.SkipGate = newScanGate(c.Name(), agentRoots, records)
			}
		}
		collected, err := c.Collect(ctx, creq, log)
		if err != nil {
			// collector 因 ctx 取消返回错误时，取消不是采集故障：不持久化错误，直接返回。
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				result.Err = errors.Join(result.Err,
					fmt.Errorf("%s %s: %w", c.Name(), ui.Bi("collection canceled", "采集已取消"), err))
				return result
			}
			fail(c.Name(), failureDates(creq, collected.Messages), ui.Bi("read", "读取数据源失败"), err)
			continue
		}
		if ctx.Err() != nil {
			result.Err = errors.Join(result.Err,
				fmt.Errorf("%s %s: %w", c.Name(), ui.Bi("collection canceled", "采集已取消"), ctx.Err()))
			return result
		}

		// CLI 模式（有 Dates）先采 router 日志（事务外外部读取），失败降级不阻断。
		router := deps.RouterFor(c.Name())
		var routerResult collector.RouterCollectResult
		routerFetched := false
		if router != nil && len(creq.Dates) > 0 {
			routerResult, err = router.CollectLogs(ctx, collector.RouterCollectRequest{Dates: creq.Dates}, log)
			if err != nil {
				// router 因 ctx 取消失败时必须立即中止（与 client 读阶段同策略）。
				if ctx.Err() != nil {
					result.Err = errors.Join(result.Err,
						fmt.Errorf("%s %s: %w", c.Name(), ui.Bi("collection canceled", "采集已取消"), err))
					return result
				}
				log.Warn("router collection failed, keeping raw client data", "router", router.Name(), "error", err)
			} else {
				routerFetched = true
			}
		}

		// 写阶段前再次检查 ctx 取消（daemon 关闭期间）。
		if ctx.Err() != nil {
			result.Err = errors.Join(result.Err,
				fmt.Errorf("%s %s: %w", c.Name(), ui.Bi("collection canceled", "采集已取消"), ctx.Err()))
			return result
		}

		// WorkBuddy 完整复核：有历史行的无效元数据会话转为部分失败（剔除计
		// 划 + PartialErr），其余有效会话继续正常落库——单会话元数据无效不得
		// 升级为整轮写失败，阻断其他会话的收敛。
		if c.Name() == "workbuddy" && isFullWorkBuddyReview(creq) {
			if err := deferWorkBuddyExcludedHistory(ctx, usageDB, &collected); err != nil {
				fail(c.Name(), failureDates(creq, collected.Messages), ui.Bi("write", "写入事务失败"), err)
				continue
			}
		}
		if err := persistClientBatch(ctx, deps, usageDB, c.Name(), creq, &collected,
			routerFetched, routerResult, router, agentRoots, log); err != nil {
			// persistClientBatch 失败后再检查 ctx：若事务因 ctx 取消而失败，
			// 取消不是采集故障，不调用 RecordErrorsByDate（与读阶段取消语义一致）。
			if ctx.Err() != nil {
				result.Err = errors.Join(result.Err,
					fmt.Errorf("%s %s: %w", c.Name(), ui.Bi("collection canceled", "采集已取消"), err))
				return result
			}
			if collected.PartialErr != nil {
				fail(c.Name(), failureDates(creq, collected.Messages), ui.Bi("partial read", "读取部分数据源失败"), collected.PartialErr)
			}
			fail(c.Name(), failureDates(creq, collected.Messages), ui.Bi("write", "写入事务失败"), err)
			continue
		}

		if collected.PartialErr != nil {
			// 成功部分已经同批事务落库；随后记录部分失败，使 startup coordinator/CLI
			// 得到非零结果且 collection_errors 可观察具体损坏文件。
			fail(c.Name(), failureDates(creq, collected.Messages), ui.Bi("partial read", "读取部分数据源失败"), collected.PartialErr)
			if out != nil {
				fmt.Fprintf(out, "⚠ %s: %s\n", c.Name(),
					ui.Bi("saved the successful part, but some data sources failed to read",
						"已保存成功部分，但部分数据源读取失败"))
			}
			continue
		}

		result.Succeeded++
		msgCount := len(collected.Messages)
		// 成功采集的完成心跳与「开始采集」成对，同降 Debug。
		log.Debug("collection completed", "client", c.Name(), "messages", msgCount)
		// 门命中跳过的心跳（预期行为，Debug 级；0 不打）。与注入/写门同白名单，
		// 保持三处条件形态一致。
		if req.ScanExistingJSONL && scanGateSupported(c.Name()) {
			if n := countGateSkipped(collected.FileStatuses); n > 0 {
				log.Debug("scan gate skipped files", "client", c.Name(), "skipped", n)
			}
		}
		if out != nil {
			fmt.Fprintf(out, "✓ %s: %s\n", c.Name(),
				ui.Bi(fmt.Sprintf("collected %d messages/API requests", msgCount),
					fmt.Sprintf("采集 %d 条消息/API 请求", msgCount)))
		}
	}

	// codex 轮末标题同步：覆盖 CLI 手动采集、daemon catch-up 与全部运行期触发；
	// 与采集共用同一串行化入口，不存在索引更新后并发写入把标题改回 prompt 的
	// 竞态窗口。同步失败与采集失败同等计入 result.Err（recordError 语义下同时
	// 落 collection_errors，供 retry 恢复）。
	if codexAttempted {
		if err := runCodexTitleSync(ctx, deps, usageDB, log); err != nil {
			fail("codex", failureDates(req, nil), ui.Bi("sync titles", "同步标题失败"), err)
		}
	}
	return result
}

// requestForCollector 按本 collector 装配独立 CollectRequest。
// 每次调用复制一份 base（不共享可变 Cursors map）；skipCollected 只在 Dates 非空时过滤。
// 返回 (req, allCollected, err)：allCollected=true 表示所有 date 已采集，调用方跳过但仍计 Succeeded。
func requestForCollector(
	ctx context.Context,
	usageDB *db.DB,
	c collector.Collector,
	base collector.CollectRequest,
	skipCollected bool,
) (collector.CollectRequest, bool, error) {
	req := base
	req.Dates = append([]string(nil), base.Dates...)
	if skipCollected && len(req.Dates) > 0 {
		collectedDates, err := db.GetCollectedDatesContext(ctx, usageDB, c.Name())
		if err != nil {
			return req, false, err
		}
		req.Dates = filterUncollected(req.Dates, collectedDates)
		if len(req.Dates) == 0 {
			return req, true, nil
		}
	}
	if !base.Incremental {
		req.Cursors = nil
		return req, false, nil
	}
	cursors, err := db.GetSyncCursors(ctx, usageDB, c.Name(), c.SyncSources())
	if err != nil {
		return req, false, err
	}
	req.Cursors = cursors
	return req, false, nil
}

// claudeAgentRootsFor 返回 client 的受控 agent 判定根：仅 claude 需要
// （主根 + cc-switch 账号根，含符号链接解析形态），其他 client 返回 nil。
func claudeAgentRootsFor(deps *Deps, client string) []string {
	if client != "claude" {
		return nil
	}
	return collector.ClaudeProjectsRoots(deps.cfg)
}

// persistClientBatch 是单次 client batch 的事务边界。defer Rollback 只存在该 helper 内。
// 顺序：mimocode 双向历史 re-key（其他 client 无操作）→ UpsertMessages →
// UpsertSessionMeta → Cowork 门命中元数据 UPDATE-only（若有）→ 删除 mimocode 源侧历史并关闭 bypass → UpsertRawRouterLogs
// （若有）→（router 消息回填）→ 完整成功时写完成状态与 cursor → Commit。
//
// collected.PartialErr != nil 时仍保存成功解析的数据，但不写 collection_log、不解决旧错误、
// 不推进 cursor。这样下次普通采集或 retry 会幂等重放仍有缺口的区间，而不会被完成状态跳过。
func persistClientBatch(
	ctx context.Context,
	deps *Deps,
	usageDB *db.DB,
	client string,
	req collector.CollectRequest,
	collected *collector.CollectResult,
	routerFetched bool,
	routerResult collector.RouterCollectResult,
	router collector.RouterAdapter,
	agentRoots []string,
	log *slog.Logger,
) error {
	mimoRekey, err := buildMimoPersistRekeyPlan(client, *collected)
	if err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("prepare mimocode client re-key", "准备 mimocode client 重归属"), err)
	}
	wbPlan, err := buildWorkBuddyPersistPlan(client, *collected)
	if err != nil {
		return fmt.Errorf("%s%w", workBuddyRekeyErrPrefix, err)
	}
	tx, err := usageDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("open write transaction", "开启写事务"), err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := mimoRekey.begin(ctx, tx); err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("merge mimocode client history", "合并 mimocode client 历史"), err)
	}

	// WorkBuddy 家族合并：先于本轮消息 upsert 收敛历史行（本轮消息随后覆盖
	// token/model，即「本轮消息优先于迁移阶段的旧副本」），与后续写入同事务。
	if err := wbPlan.apply(ctx, tx, log); err != nil {
		return fmt.Errorf("%s%w", workBuddyRekeyErrPrefix, err)
	}

	if err := applyDSHPersistPlan(ctx, tx, collected.DSHObsolete, req.Dates, log); err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("apply dsh obsolete plan", "应用 dsh 撤销计划"), err)
	}
	messages := collected.Messages
	if len(collected.DSHCompactions) > 0 {
		messages = make([]model.Message, 0, len(collected.Messages))
		for _, message := range collected.Messages {
			if _, compaction := collected.DSHCompactions[message.ID]; !compaction {
				messages = append(messages, message)
			}
		}
	}
	var nativeUsageRemovals []db.AntigravityUsageRemoval
	if client == "antigravity" && len(collected.AntigravityUsage) > 0 {
		fullScan := len(req.Dates) == 0 && req.ChangedFile == ""
		proposed := len(messages)
		messages, nativeUsageRemovals, err = db.PlanAntigravityUsage(ctx, tx, messages,
			collected.AntigravityUsage, collected.AntigravityUsageAnchors, req.Dates, fullScan)
		if err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("plan antigravity usage", "规划 Antigravity 缺数账目收敛"), err)
		}
		if len(messages) != proposed || len(nativeUsageRemovals) > 0 {
			log.Debug("antigravity 缺数账目核对", "filtered", proposed-len(messages), "removed", len(nativeUsageRemovals))
		}
		collected.Messages = messages
		active := make(map[string]bool, len(collected.Sessions))
		for _, m := range messages {
			active[m.SessionID] = true
		}
		kept := collected.Sessions[:0]
		for _, session := range collected.Sessions {
			if active[session.ID] {
				kept = append(kept, session)
			} else if session.AgentParentID != "" {
				collected.SessionRelations = append(collected.SessionRelations, model.Session{
					ID: session.ID, Client: session.Client, AgentParentID: session.AgentParentID,
				})
			}
		}
		collected.Sessions = kept
	}
	if len(messages) > 0 {
		if _, err := db.UpsertMessages(ctx, tx, messages); err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("save messages", "保存 messages"), err)
		}
	}
	if len(collected.Sessions) > 0 {
		if _, err := db.UpsertSessionMeta(ctx, tx, collected.Sessions); err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("save session metadata", "保存 session metadata"), err)
		}
	}
	messages, err = persistDSHCompactions(ctx, tx, deps, collected, messages, log)
	if err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("persist dsh compactions", "写入 DSH 压缩摘要"), err)
	}
	// Cowork 门命中（文件未变）的元数据更新：采集器已在写入前按会话 ID 裁决
	// 副本来源，这里只把已确认的元数据落到既有会话行（UPDATE-only），并同步
	// 该会话下消息的归因，不建行、不覆盖时间/token/父关系。
	metaUpdates := collected.SessionMetaUpdates
	if client == "gemini" {
		// 项目标记可能在会话文件保持不变时更新，同步历史消息的项目归属。
		metaUpdates = collected.Sessions
	}
	if len(metaUpdates) > 0 {
		if _, err := db.UpdateSessionMetaIfExists(ctx, tx, metaUpdates); err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("update session metadata", "更新 session metadata"), err)
		}
	}
	// Claude 跨 client 写入即收敛：仅无日期过滤的全量采集触发；按本轮产出 id
	// 集合，把另一 Claude 系 client 的同 id 旧行（含 router 归因）迁移后删除。
	// 同批同 id 出现在两个 client 时跳过该 id。
	if client == "claude" && len(req.Dates) == 0 && len(collected.Messages) > 0 {
		if stats, conflict, err := convergeClaudeClientsInBatch(ctx, tx, collected.Messages, collected.Sessions); err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("converge claude client", "收敛 Claude client 归属"), err)
		} else if stats.MigratedRouter > 0 || stats.DeletedMessages > 0 || conflict > 0 {
			log.Debug("claude client convergence", "migrated_router", stats.MigratedRouter,
				"deleted_messages", stats.DeletedMessages, "deleted_sessions", stats.DeletedSessions,
				"skipped_conflicts", conflict)
		}
	}
	// 会话关系专用写入（无消息中间层代理补父链）：只更新 agent_parent_id，
	// 不触碰完整会话元数据（按日期/空数据覆盖历史会话的防护）。
	// 归因触发源只取「新增或变化」的关系子集：按日期采集会为所有无当日消息的
	// 历史子代理产出 SessionRelations（跨日期父链需要），若全部触发重算，单日
	// 采集会把所有历史家族全量重算（工作量随历史增长；旧日志无 request_model
	// 的降级匹配还可能覆盖既有归因）。未变化关系仍幂等写入，只是不触发重算。
	changedRelations, err := changedSessionRelations(ctx, tx, collected.SessionRelations)
	if err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("compare session relations", "比对会话关系"), err)
	}
	if len(collected.SessionRelations) > 0 {
		if _, err := db.UpsertSessionAgentParents(ctx, tx, collected.SessionRelations); err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("save session relations", "保存会话关系"), err)
		}
	}
	// Antigravity 同事务收敛跨端副本。按日轮处理本轮同 ID 消息，全量轮还会
	// 将已落库的独有历史消息迁到实际产出消息的赢家会话。
	if client == "antigravity" &&
		(len(collected.Messages) > 0 || len(collected.Sessions) > 0 || len(collected.SessionRelations) > 0) {
		fullScan := len(req.Dates) == 0 && req.ChangedFile == ""
		if err := convergeAntigravityClientsInBatch(ctx, tx, *collected, fullScan); err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("converge antigravity clients", "收敛 Antigravity 客户端"), err)
		}
		if len(collected.AntigravityForkCopies) > 0 {
			removed, err := db.ConvergeAntigravityForks(ctx, tx, collected.AntigravityForkCopies, req.Dates, fullScan)
			if err != nil {
				return fmt.Errorf("%s: %w", ui.Bi("converge antigravity forks", "收敛 Antigravity 派生会话副本"), err)
			}
			if len(removed) > 0 {
				kept := make([]model.Message, 0, len(messages))
				for _, message := range messages {
					key := db.AntigravityConvergeTarget{ID: message.ID, TargetClient: message.Client}
					if _, deleted := removed[key]; !deleted {
						kept = append(kept, message)
					}
				}
				messages = kept
			}
		}
	}
	if len(nativeUsageRemovals) > 0 {
		if err := db.RemoveAntigravityUsageRows(ctx, tx, nativeUsageRemovals); err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("replace antigravity usage", "替换 Antigravity 原生补采行"), err)
		}
	}
	if err := mimoRekey.finish(ctx, tx); err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("finish mimocode client re-key", "完成 mimocode client 重归属"), err)
	}
	if routerFetched && len(routerResult.Logs) > 0 {
		if _, err := db.UpsertRawRouterLogs(ctx, tx, routerResult.Logs); err != nil {
			return fmt.Errorf("%s: %w", ui.Bi("save router logs", "保存 router 日志"), err)
		}
	}

	// router 回填：client 支持 router 归因（Claude 系与 Codex，registry 单一真相源）
	// 且本轮有 messages 即执行。claude 系走 MessageID 路径，codex 走 session+时间窗
	// 路径（双侧全量：不区分入口来源，一律查 session 集合的全量 proxy 行与全量
	// messages——跨日交错下任一后续触达该 session 的采集轮都会以完整集合重算，
	// 经非空覆盖语义补上，不依赖全量 backfill）。
	// 查询对象是已入库的 raw_router_logs 表（不依赖本轮是否拉取 router 日志）：
	// CLI Dates 模式先 Upsert 本轮日志再查表（routerFetched=true，含本轮新日志）；
	// daemon 增量轮（Dates 恒空、routerFetched=false）借此覆盖「router 日志先入库、
	// message 后入库」的交错——该交错下 router 增量轮的 UPDATE 因 message 尚未入库而
	// 落空，且 cursor 已推过不再重读。
	// ClientSupportsRouter 门控维持「存量非 router client 配置只写 raw 日志、不回填
	// messages」的兼容合同（docs/architecture.md）：这类配置 RouterFor 仍返回
	// adapter，若放行回填，本轮消息 ID 与既有 Claude router 日志碰撞时会经 app_type
	// 映射误更新 Claude message。
	// backfilled 推迟到事务提交成功后才用于日志记录：后续写入或 Commit 失败会连同
	// 归因一起回滚，提前记录会留下回填成功的假轨迹。
	// 本轮新增/变化的子代理父关系（无消息中间层代理）：即使没有新消息也要
	// 触发受影响家族的重算——否则「孙代理消息与路由日志先到、中间代理关系后到」
	// 的顺序会永久漏归因。未变化的历史关系不触发（避免全历史家族重算，见上方
	// changedRelations 注释）；本轮命中消息所需的跨日期祖先由 messages 入口的
	// 家族展开（sessions 既有关系）自然覆盖。
	agentSessions := codexAgentSessionIDs(client, changedRelations)
	var backfilled int
	if router != nil && runtimecfg.ClientSupportsRouter(client) && (len(collected.Messages) > 0 || len(agentSessions) > 0) {
		if routerAttributionBySession(client) {
			sessionIDs := appendUniqueStrings(uniqueCodexSessionIDs(collected.Messages), agentSessions)
			if len(sessionIDs) > 0 {
				n, err := backfillCodexSessionAttributions(ctx, tx, router.Name(), sessionIDs)
				if err != nil {
					return fmt.Errorf("%s: %w", ui.Bi("backfill router attribution", "回填 router 归因"), err)
				}
				backfilled = n
			}
		} else {
			messageIDs := uniqueMessageIDs(collected.Messages)
			if len(messageIDs) > 0 {
				infos, err := db.QueryRouterLogsByMessageIDs(ctx, tx, router.Name(), messageIDs)
				if err != nil {
					return fmt.Errorf("%s: %w", ui.Bi("query router attribution", "查询 router 归因"), err)
				}
				if len(infos) > 0 {
					n, err := db.BackfillRouterFields(ctx, tx, infos)
					if err != nil {
						return fmt.Errorf("%s: %w", ui.Bi("backfill router attribution", "回填 router 归因"), err)
					}
					backfilled = n
				}
			}
		}
	}

	// WorkBuddy 家族合并提交前校验：计划会话无家族残留副本、project 已收敛。
	if err := wbPlan.verify(ctx, tx); err != nil {
		return fmt.Errorf("%s%w", workBuddyRekeyErrPrefix, err)
	}

	if collected.PartialErr == nil {
		counts := messageCounts(messages)
		for _, date := range datesToMark(req, counts) {
			if err := db.MarkCollected(ctx, tx, date, client, counts[date]); err != nil {
				return fmt.Errorf("%s: %w", ui.Bi("update collection_log", "更新 collection_log"), err)
			}
			var err error
			if fullScanErrorSource(client) && len(req.Dates) > 0 {
				_, err = db.ResolveErrorsByDateSourceAndPrefix(ctx, tx, date, client, datedCollectErrorPrefix(client))
			} else {
				_, err = db.ResolveErrorsByDateSource(ctx, tx, date, client)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", ui.Bi("resolve historical errors", "恢复历史错误状态"), err)
			}
		}
		// WorkBuddy 完整无日期复核成功（有历史行的无效元数据会话已在写入前
		// 转为部分失败，PartialErr 批次不进入本段）：按固定片段解决历史元数
		// 据/重归属错误，不受登记日期限制（源库整体失败登记为当天、恢复后只
		// 有历史消息日期时，按日期解决会永久残留）。
		if client == "workbuddy" && isFullWorkBuddyReview(req) {
			if _, err := db.ResolveWorkBuddyErrorsByMessagePattern(ctx, tx); err != nil {
				return fmt.Errorf("%s: %w", ui.Bi("resolve historical errors", "恢复历史错误状态"), err)
			}
		}
		// 无日期错误可能登记在当天，即使恢复后只读到历史请求。
		// 全量成功轮按来源前缀结案，不影响监控事件。
		if fullScanErrorSource(client) && len(req.Dates) == 0 && req.ChangedFile == "" {
			if _, err := db.ResolveErrorsByMessagePrefixes(ctx, tx, client, []string{client + " "}); err != nil {
				return fmt.Errorf("%s: %w", ui.Bi("resolve historical errors", "恢复历史错误状态"), err)
			}
		}
		if req.Incremental && len(collected.NextCursors) > 0 {
			if err := db.SetSyncCursors(ctx, tx, client, collected.NextCursors); err != nil {
				return fmt.Errorf("%s: %w", ui.Bi("save incremental cursors", "保存增量游标"), err)
			}
		}
	}
	// 跳过门记录与消息同事务提交（仅 catch-up 全扫路径且 client 受门支持，
	// 与注入侧同一白名单）：文件级判定，含坏行/尾行未完成/快照不一致的文件
	// 不写门，批次 PartialErr 不拖累同批好文件。
	if req.ScanExistingJSONL && scanGateSupported(client) {
		if rows := scanGateRowsFor(client, agentRoots, collected.FileStatuses); len(rows) > 0 {
			if err := db.UpsertFileScanLog(ctx, tx, rows); err != nil {
				return fmt.Errorf("%s: %w", ui.Bi("save file scan log", "保存文件扫描状态"), err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("commit write transaction", "提交写事务"), err)
	}
	collected.Messages = messages
	// 回填是预期行为：命中才记 Debug 排查轨迹，与采集完成心跳同级；0 条不打。
	if backfilled > 0 {
		log.Debug("router attribution backfilled", "client", client, "count", backfilled)
	}
	return nil
}

// routerFailureStages 是 router-only 轮 recordFailure 登记失败时使用的阶段
// 短语。登记（下方各 recordFailure 调用）与结案（成功轮的
// routerFailurePrefixes）共用这一份短语，避免两处各写一份字符串而在文案漂移
// 时结案前缀对不上、历史错误静默残留。
var routerFailureStages = []string{
	ui.Bi("read cursor", "读取 router 游标失败"),
	ui.Bi("read logs", "读取 router 日志失败"),
	ui.Bi("open write", "开启写事务失败"),
	ui.Bi("router write", "router 写入事务失败"),
}

// routerFailurePrefixes 返回 source 下各 router 阶段错误在 collection_errors
// message 中的登记前缀（`<来源> <短语>:`，recordFailure 以
// `fmt.Errorf("%s %s: %w", source, stage, cause)` 拼 message），顺序与
// routerFailureStages 一致，供成功轮在同一事务内按前缀结案历史错误。
func routerFailurePrefixes(source string) []string {
	prefixes := make([]string, len(routerFailureStages))
	for i, stage := range routerFailureStages {
		prefixes[i] = fmt.Sprintf("%s %s:", source, stage)
	}
	return prefixes
}

// runRouterOnlyCollect 处理 Source=router 专用路径：
// 不调用任何 client collector，只补 router 字段。同事务内 UpsertRawRouterLogs →
// 归因回填（claude 系按非空 MessageID 查 attribution；codex 走 session+时间窗
// 双侧全量路径）→ SetSyncCursors。不写 collection_log，不改 messages token 字段。
// 整轮成功时在同一事务内、提交前按来源与阶段前缀结案此前登记的 router 阶段
// 错误（不限登记日期）；事务失败则随回滚一并撤销，再照常登记本轮失败。
func runRouterOnlyCollect(
	ctx context.Context,
	deps *Deps,
	usageDB *db.DB,
	log *slog.Logger,
	out io.Writer,
	client string,
	req collector.CollectRequest,
	recordFailure func(res *Result, source string, failedDates []string, stage string, cause error),
) (result Result) {
	result = Result{Matched: hasCollector(deps, client)}
	if client == "" {
		return result
	}
	router := deps.RouterFor(client)
	if router == nil {
		return result
	}
	clientCfg, ok := deps.cfg.ClientConfig(client)
	if !ok || !clientCfg.Enabled {
		return result
	}
	result.Attempted++

	// 读取 router cursor（事务外）
	cursors, err := db.GetSyncCursors(ctx, usageDB, client, []string{router.SyncSource()})
	if err != nil {
		recordFailure(&result, client, failureDates(req, nil), routerFailureStages[0], err)
		return result
	}
	routerReq := collector.RouterCollectRequest{
		Incremental: true, // router 路径始终增量（按 cursor 推进）
		Cursor:      cursors[router.SyncSource()],
	}
	routerResult, err := router.CollectLogs(ctx, routerReq, log)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			result.Err = errors.Join(result.Err,
				fmt.Errorf("%s %s: %w", client, ui.Bi("router collection canceled", "router 采集已取消"), err))
			return result
		}
		recordFailure(&result, client, failureDates(req, nil), routerFailureStages[1], err)
		return result
	}
	if ctx.Err() != nil {
		result.Err = errors.Join(result.Err,
			fmt.Errorf("%s %s: %w", client, ui.Bi("router collection canceled", "router 采集已取消"), ctx.Err()))
		return result
	}

	tx, err := usageDB.BeginTx(ctx, nil)
	if err != nil {
		recordFailure(&result, client, failureDates(req, nil), routerFailureStages[2], err)
		return result
	}

	// txErr 记录事务内首个失败；defer 先回滚再 recordFailure，
	// 避免 RecordErrorsByDate 在 tx 仍持锁时开新事务造成死锁。
	var txErr error
	defer func() {
		_ = tx.Rollback()
		if txErr != nil {
			if ctx.Err() != nil {
				result.Err = errors.Join(result.Err,
					fmt.Errorf("%s %s: %w", client, ui.Bi("router collection canceled", "router 采集已取消"), txErr))
				return
			}
			recordFailure(&result, client, failureDates(req, nil), routerFailureStages[3], txErr)
		}
	}()

	if len(routerResult.Logs) > 0 {
		if _, err := db.UpsertRawRouterLogs(ctx, tx, routerResult.Logs); err != nil {
			txErr = fmt.Errorf("%s: %w", ui.Bi("save router logs", "保存 router 日志"), err)
			return result
		}
	}

	// 归因回填。仅对支持 router 归因的 client（Claude 系与 Codex）执行：
	// cc-switch 日志按 app_type 混存同一 db，存量非 router client 配置的 router 轮
	// 也会读到 Claude 类型日志（message_id 非空），照日志自身 ID 回填会经 app_type
	// 映射直接更新 Claude messages——跨 client 写入违背「legacy 配置只写 raw、
	// 不回填」合同（docs/architecture.md）。
	// claude 系走 MessageID 路径；codex 走 session+时间窗路径且**不做** claude 日志的
	// message_id 提取回填（跨 client 防御），session 集合只取本轮 codex proxy 行
	//（DataSource=='proxy'，codex_session 同步行不进集合），双侧全量匹配。
	// 日志 Upsert 与 cursor 推进不受此门控影响。
	if runtimecfg.ClientSupportsRouter(client) {
		if routerAttributionBySession(client) {
			sessionIDs := uniqueCodexProxySessionIDs(routerResult.Logs)
			if len(sessionIDs) > 0 {
				if _, err := backfillCodexSessionAttributions(ctx, tx, router.Name(), sessionIDs); err != nil {
					txErr = fmt.Errorf("%s: %w", ui.Bi("backfill router attribution", "回填 router 归因"), err)
					return result
				}
			}
		} else {
			messageIDs := uniqueRouterMessageIDs(routerResult.Logs)
			if len(messageIDs) > 0 {
				infos, qerr := db.QueryRouterLogsByMessageIDs(ctx, tx, router.Name(), messageIDs)
				if qerr != nil {
					txErr = fmt.Errorf("%s: %w", ui.Bi("query router attribution", "查询 router 归因"), qerr)
					return result
				}
				if len(infos) > 0 {
					if _, err := db.BackfillRouterFields(ctx, tx, infos); err != nil {
						txErr = fmt.Errorf("%s: %w", ui.Bi("backfill router attribution", "回填 router 归因"), err)
						return result
					}
				}
			}
		}
	}

	if routerResult.NextCursor != (model.SyncCursor{}) {
		if err := db.SetSyncCursors(ctx, tx, client, map[string]model.SyncCursor{
			router.SyncSource(): routerResult.NextCursor,
		}); err != nil {
			txErr = fmt.Errorf("%s: %w", ui.Bi("save router cursor", "保存 router 游标"), err)
			return result
		}
	}

	// 整轮成功时在同一事务内、提交前按来源与阶段前缀结案此前登记的 router
	// 阶段错误（不限登记日期）；结案失败随整个事务回滚，本轮不记为成功。
	resolved, err := db.ResolveErrorsByMessagePrefixes(ctx, tx, client, routerFailurePrefixes(client))
	if err != nil {
		txErr = fmt.Errorf("%s: %w", ui.Bi("resolve router errors", "恢复 router 错误状态"), err)
		return result
	}

	if err := tx.Commit(); err != nil {
		txErr = fmt.Errorf("%s: %w", ui.Bi("commit write transaction", "提交写事务"), err)
		return result
	}

	result.Succeeded++
	// router 轮完成心跳与 client 路径「采集完成」同级别语义，同降 Debug。
	log.Debug("router collection completed", "client", client, "logs", len(routerResult.Logs))
	// 结案数量心跳与完成心跳同级别（Debug）；0 条不打。
	if resolved > 0 {
		log.Debug("router collection errors resolved", "client", client, "count", resolved)
	}
	if out != nil {
		fmt.Fprintf(out, "✓ %s: %s\n", client,
			ui.Bi(fmt.Sprintf("router backfilled %d attributions", len(routerResult.Logs)),
				fmt.Sprintf("router 回填 %d 条归因", len(routerResult.Logs))))
	}
	return result
}

// uniqueMessageIDs 返回去重后的 message ID 列表（保留首次出现顺序）。
func uniqueMessageIDs(messages []model.Message) []string {
	seen := make(map[string]struct{}, len(messages))
	out := make([]string, 0, len(messages))
	for _, m := range messages {
		if m.ID == "" {
			continue
		}
		if _, ok := seen[m.ID]; ok {
			continue
		}
		seen[m.ID] = struct{}{}
		out = append(out, m.ID)
	}
	return out
}

// routerAttributionBySession 报告该 client 的 router 归因是否走 codex 的
// session+时间窗路径（与 claude 系 MessageID 路径分派）。
func routerAttributionBySession(client string) bool {
	return client == "codex"
}

// uniqueCodexSessionIDs 从 codex messages 提取去重非空 session 集合并归一
// （剥 codex_ 前缀，幂等——rollout UUID 本为裸形态，双形态源亦安全）。
func uniqueCodexSessionIDs(messages []model.Message) []string {
	seen := make(map[string]struct{}, len(messages))
	out := make([]string, 0, len(messages))
	for _, m := range messages {
		if m.SessionID == "" {
			continue
		}
		sid := db.NormalizeCodexRouterSessionID(m.SessionID)
		if sid == "" {
			continue
		}
		if _, ok := seen[sid]; ok {
			continue
		}
		seen[sid] = struct{}{}
		out = append(out, sid)
	}
	return out
}

// uniqueCodexProxySessionIDs 从 router logs 提取 app_type='codex' 且
// DataSource=='proxy' 的行，session 剥 codex_ 前缀归一去重。
// codex_session 同步行（无路由价值）不进集合。
func uniqueCodexProxySessionIDs(logs []model.RouterLog) []string {
	seen := make(map[string]struct{}, len(logs))
	out := make([]string, 0, len(logs))
	for _, l := range logs {
		if l.AppType != "codex" || l.DataSource != "proxy" {
			continue
		}
		sid := db.NormalizeCodexRouterSessionID(l.SessionID)
		if sid == "" {
			continue
		}
		if _, ok := seen[sid]; ok {
			continue
		}
		seen[sid] = struct{}{}
		out = append(out, sid)
	}
	return out
}

// changedSessionRelations 返回库中不存在或父关系值发生变化的关系子集（归因
// 重算的触发源）。与写入分离：调用方须在 UpsertSessionAgentParents 之前调用。
func changedSessionRelations(ctx context.Context, tx *sql.Tx, relations []model.Session) ([]model.Session, error) {
	if len(relations) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(relations))
	seen := make(map[string]struct{}, len(relations))
	for _, r := range relations {
		if r.ID == "" {
			continue
		}
		if _, ok := seen[r.ID]; ok {
			continue
		}
		seen[r.ID] = struct{}{}
		ids = append(ids, r.ID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	existing, err := db.QuerySessionAgentParents(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]model.Session, 0, len(relations))
	for _, r := range relations {
		if r.ID == "" || r.AgentParentID == "" {
			continue
		}
		if existing[r.Client+"\x00"+r.ID] != r.AgentParentID {
			out = append(out, r)
		}
	}
	return out, nil
}

// codexAgentSessionIDs 返回本轮会话关系（SessionRelations：无消息中间层代理）
// 中携带子代理父关系的 codex 会话 id（配置 key client == "codex" 时生效）。
// 父关系仅存在于 SessionRelations（sessions 表），新增/变化时必须作为归因
// 家族重算的触发源——否则「孙代理消息与路由日志先到、中间代理关系后到」会
// 永久漏归因。
func codexAgentSessionIDs(client string, relations []model.Session) []string {
	if client != "codex" {
		return nil
	}
	seen := make(map[string]struct{}, len(relations))
	out := make([]string, 0, len(relations))
	for _, s := range relations {
		if s.ID == "" || s.AgentParentID == "" {
			continue
		}
		if _, ok := seen[s.ID]; ok {
			continue
		}
		seen[s.ID] = struct{}{}
		out = append(out, s.ID)
	}
	return out
}

// appendUniqueStrings 把 extra 中不在 base 的条目按序追加到 base。
func appendUniqueStrings(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	for _, s := range base {
		seen[s] = struct{}{}
	}
	for _, s := range extra {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		base = append(base, s)
	}
	return base
}

// backfillCodexSessionAttributions 执行 codex 家族路径归因（三入口统一模式，
// 调用方事务内）：session 集合 → 家族展开（parent_thread_id 反向扩散，覆盖
// 单层/多层子代理）→ 双侧全量查询（proxy 行按家族根查、messages 按家族全成员
// 查）→ 时间窗最近邻 + 模型校验匹配 → 回填。返回回填行数。
func backfillCodexSessionAttributions(ctx context.Context, tx *sql.Tx, routerName string, sessionIDs []string) (int, error) {
	familyIDs, roots, parents, err := expandCodexFamily(ctx, tx, sessionIDs)
	if err != nil {
		return 0, err
	}
	if len(familyIDs) == 0 {
		return 0, nil
	}
	// proxy 行的 session_id 恒为主会话（Codex 子代理请求继承父会话 header），
	// 日志查询用根集合；messages 用全成员集合，让子代理消息进入匹配候选；
	// parents 用 sessions 表提供的完整父关系（中间层无消息时父链不断裂）。
	logs, err := db.QueryCodexRouterLogsBySessions(ctx, tx, routerName, roots)
	if err != nil {
		return 0, err
	}
	messages, err := db.QueryCodexMessagesBySessions(ctx, tx, familyIDs)
	if err != nil {
		return 0, err
	}
	infos := db.MatchCodexRouterAttributionsWithParents(logs, messages, parents, db.CodexRouterMatchWindowSec)
	if len(infos) == 0 {
		return 0, nil
	}
	return db.BackfillRouterFields(ctx, tx, infos)
}

// expandCodexFamily 把入口 session 集合扩展到完整归因家族：反复查询
// (session, agent_parent_id) 关系（sessions 为主、messages 兜底），把父会话与
// 直接子代理并入集合，直到不再增长（最多 16 轮，防御异常数据链）。返回排序后的
// 家族成员、家族根集合，以及完整 parentMap（供匹配阶段按家族根分桶）。
//
// 必要性：入口集合可能只含子代理会话（增量采集本轮只触达子代理 rollout），
// 此时直接用子代理 id 查 proxy 行必然为空；而只把入口集合交给 messages 查询
// 又会漏掉父会话与兄弟子代理——家族展开保证「任一会话触达即全家族重算」。
func expandCodexFamily(ctx context.Context, tx *sql.Tx, seeds []string) (familyIDs, roots []string, parents map[string]string, err error) {
	members := make(map[string]struct{}, len(seeds))
	for _, s := range seeds {
		if s != "" {
			members[s] = struct{}{}
		}
	}
	if len(members) == 0 {
		return nil, nil, nil, nil
	}
	parents = make(map[string]string)
	const maxRounds = 16
	for round := 0; round < maxRounds; round++ {
		ids := make([]string, 0, len(members))
		for s := range members {
			ids = append(ids, s)
		}
		relations, rerr := db.QueryCodexSessionParents(ctx, tx, ids)
		if rerr != nil {
			return nil, nil, nil, rerr
		}
		grew := false
		for sid, parent := range relations {
			if parent != "" {
				parents[sid] = parent
			}
			if _, ok := members[sid]; !ok {
				members[sid] = struct{}{}
				grew = true
			}
			if parent != "" {
				if _, ok := members[parent]; !ok {
					members[parent] = struct{}{}
					grew = true
				}
			}
		}
		if !grew {
			break
		}
	}
	rootSet := make(map[string]struct{}, len(members))
	familyIDs = make([]string, 0, len(members))
	for s := range members {
		familyIDs = append(familyIDs, s)
		rootSet[db.CodexFamilyRoot(s, parents)] = struct{}{}
	}
	sort.Strings(familyIDs)
	roots = make([]string, 0, len(rootSet))
	for r := range rootSet {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	return familyIDs, roots, parents, nil
}

// uniqueRouterMessageIDs 从 router logs 提取去重的非空 message_id。
func uniqueRouterMessageIDs(logs []model.RouterLog) []string {
	seen := make(map[string]struct{}, len(logs))
	out := make([]string, 0, len(logs))
	for _, l := range logs {
		if l.MessageID == "" {
			continue
		}
		if _, ok := seen[l.MessageID]; ok {
			continue
		}
		seen[l.MessageID] = struct{}{}
		out = append(out, l.MessageID)
	}
	return out
}

// messageCounts 按 (client,id,date) 去重统计每个 date 的消息数。
func messageCounts(messages []model.Message) map[string]int {
	seen := map[string]struct{}{}
	counts := map[string]int{}
	for _, message := range messages {
		if message.ID == "" || message.Date == "" {
			continue
		}
		key := message.Client + "\x00" + message.ID + "\x00" + message.Date
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		counts[message.Date]++
	}
	return counts
}

// datesToMark 合并 req.Dates 与实际消息日期（去重排序）。
// CLI 因 Dates 非空会标记请求日期和实际日期；daemon 只标记 actual dates。
func datesToMark(req collector.CollectRequest, counts map[string]int) []string {
	set := make(map[string]struct{}, len(req.Dates)+len(counts))
	if len(req.Dates) > 0 {
		for _, date := range req.Dates {
			if date == "" {
				continue
			}
			set[date] = struct{}{}
		}
	}
	for date := range counts {
		if date == "" {
			continue
		}
		set[date] = struct{}{}
	}
	dates := make([]string, 0, len(set))
	for date := range set {
		dates = append(dates, date)
	}
	sort.Strings(dates)
	return dates
}

// failureDates 决定失败记录用的 dates：
// Dates 非空用 Dates；已有 Messages 用实际 Message.Date；两者都空用今天。
// summarizeDates 把日期列表压缩为日志摘要形态：空为 "0"；单个原样；多个为
// "N(首..尾)"。首尾取列表的首末元素（消息日期分支已排序即字典序首尾，
// 显式 Dates 分支为请求首尾）。仅用于日志呈现，错误表登记不受影响。
func summarizeDates(dates []string) string {
	if len(dates) == 0 {
		return "0"
	}
	if len(dates) == 1 {
		return dates[0]
	}
	return fmt.Sprintf("%d(%s..%s)", len(dates), dates[0], dates[len(dates)-1])
}

func failureDates(req collector.CollectRequest, messages []model.Message) []string {
	if len(req.Dates) > 0 {
		return append([]string(nil), req.Dates...)
	}
	if len(messages) > 0 {
		set := make(map[string]struct{}, len(messages))
		var out []string
		for _, m := range messages {
			if m.Date == "" {
				continue
			}
			if _, ok := set[m.Date]; ok {
				continue
			}
			set[m.Date] = struct{}{}
			out = append(out, m.Date)
		}
		sort.Strings(out)
		if len(out) > 0 {
			return out
		}
	}
	return []string{time.Now().Format("2006-01-02")}
}

// filterUncollected 返回 dates 中不在 collected 集合内的日期，保留原顺序。
// collected 为空时直接返回 dates（避免无谓分配）。
func filterUncollected(dates, collected []string) []string {
	if len(collected) == 0 {
		return dates
	}
	set := make(map[string]struct{}, len(collected))
	for _, d := range collected {
		set[d] = struct{}{}
	}
	out := make([]string, 0, len(dates))
	for _, d := range dates {
		if _, ok := set[d]; !ok {
			out = append(out, d)
		}
	}
	return out
}

// convergeClaudeClientsInBatch 构造本轮消息与会话的「id → 目标 Claude 系 client」映射，
// 供 db.ConvergeClaudeClient 收敛另一 client 的同 id 旧行：
//   - 只处理 Claude Code/Desktop 两个 client，其余忽略；
//   - 同一 id 在本批出现两个不同 Claude 系 client 时视为同批冲突，跳过该 id
//     （不承诺归并、不互相破坏），两侧都保留；
//   - 冲突数单独返回供 Debug 日志。
func convergeClaudeClientsInBatch(ctx context.Context, tx *sql.Tx, messages []model.Message, sessions []model.Session) (db.ClaudeConvergeStats, int, error) {
	plan := db.ClaudeConvergePlan{
		MessageTargets: make(map[string]string, len(messages)),
		SessionTargets: make(map[string]string, len(sessions)),
	}
	// message 与 session 的 id 形态不同，冲突集合分开维护：message.id 冲突不应
	// 影响同名 session.id 的收敛。早期版本混用一个 map 并对两张表无条件双向
	// delete，属隐式耦合。
	msgConflicts := make(map[string]struct{})
	sessConflicts := make(map[string]struct{})
	put := func(m *map[string]string, conflicts map[string]struct{}, id, client string) {
		if id == "" || (client != model.ClientClaudeCode && client != model.ClientClaudeDesktop) {
			return
		}
		if prior, ok := (*m)[id]; ok {
			if prior != client {
				conflicts[id] = struct{}{}
			}
			return
		}
		(*m)[id] = client
	}
	for _, msg := range messages {
		put(&plan.MessageTargets, msgConflicts, msg.ID, msg.Client)
	}
	for _, s := range sessions {
		put(&plan.SessionTargets, sessConflicts, s.ID, s.Client)
	}
	for id := range msgConflicts {
		delete(plan.MessageTargets, id)
	}
	for id := range sessConflicts {
		delete(plan.SessionTargets, id)
	}
	stats, err := db.ConvergeClaudeClient(ctx, tx, plan)
	return stats, len(msgConflicts) + len(sessConflicts), err
}

// convergeAntigravityClientsInBatch 构造 Antigravity 三端本轮产出的「id → 目标端」
// 收敛目标，供 db.ConvergeAntigravityClient 在同一事务内删除旧端的同 id 旧行：
//   - 消息目标来自本轮 Messages（id → 消息落库端）；
//   - 会话目标严格合并自 Sessions 与 SessionRelations；SessionMetaUpdates 刻意
//     不参与——它是 UPDATE-only 通道，只更新已存在行、不建行，把它当目标会误删
//     旧端仍有历史消息引用的会话行。
func convergeAntigravityClientsInBatch(ctx context.Context, tx *sql.Tx, collected collector.CollectResult, fullScan bool) error {
	messageTargets := make([]db.AntigravityConvergeTarget, 0, len(collected.Messages))
	for _, m := range collected.Messages {
		messageTargets = append(messageTargets, db.AntigravityConvergeTarget{ID: m.ID, TargetClient: m.Client})
	}
	sessionTargets := make([]db.AntigravityConvergeTarget, 0, len(collected.Sessions)+len(collected.SessionRelations))
	var migrateSessions map[string]struct{}
	if fullScan {
		migrateSessions = make(map[string]struct{}, len(collected.Sessions))
	}
	for _, s := range collected.Sessions {
		sessionTargets = append(sessionTargets, db.AntigravityConvergeTarget{ID: s.ID, TargetClient: s.Client})
		if fullScan {
			migrateSessions[s.ID] = struct{}{}
		}
	}
	for _, s := range collected.SessionRelations {
		sessionTargets = append(sessionTargets, db.AntigravityConvergeTarget{ID: s.ID, TargetClient: s.Client})
	}
	_, err := db.ConvergeAntigravityClient(ctx, tx, messageTargets, sessionTargets, migrateSessions)
	return err
}
