package collector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// agyNativeBusyTimeout 是伴生库每会话的锁等待预算：伴生库按会话一个文件、
// 一轮要逐个打开，预算必须远小于整库共享的 externalBusyTimeout，避免个别
// 忙碌会话拖垮整轮采集。
const agyNativeBusyTimeout = 200 * time.Millisecond

// agyCollectMaxAncestorHops 是父链追溯（故障冻结传染与祖先收集）的最大跳数，
// 防御元数据里出现环。
const agyCollectMaxAncestorHops = 16

// AntigravityCollector 采集 Google Antigravity 三端（App/CLI/IDE）的会话轨迹。
//
// 三端共用配置 key "antigravity"，按会话所属数据根分别归属正式 client 落库。
// 同一会话可能在多个根有副本（升级向导整目录拷贝、跨端续写），采集按跨根
// 裁决选唯一赢家；轨迹是 append-only JSONL，解析层已处理撤回纪元。每根旁有
// 摘要库、注解、子代理描述符与伴生原生库（均可缺失），守护进程每约 30 秒
// 全量调一次 Collect，进程内缓存跳过未变化的文件。
type AntigravityCollector struct {
	cfg   *config.Config
	cache *agyCache
}

// NewAntigravityCollector 基于全局配置构造采集器。
func NewAntigravityCollector(cfg *config.Config) *AntigravityCollector {
	return &AntigravityCollector{cfg: cfg, cache: &agyCache{
		entries: make(map[string]agyCacheEntry),
		parsed:  make(map[string]agyParsedCacheEntry),
		memo:    make(map[string]agyNativeMemo),
	}}
}

// Name 返回配置 key，engine 用它匹配 [clients.antigravity] 配置。
func (c *AntigravityCollector) Name() string { return "antigravity" }

// SyncSources 返回空：Antigravity 是文件扫描型采集器，没有增量游标源。
func (c *AntigravityCollector) SyncSources() []string { return nil }

// agyCollectRootState 是阶段一完成后一个数据根的就绪状态：枚举与元数据
// 加载结果一起供后续阶段使用。
type agyCollectRootState struct {
	root        agyRoot
	sessions    []agySessionFile
	summaries   map[string]agySummary
	subagents   map[string]agySubagentDescriptor
	projectDirs map[string]string
}

// agyCollectCopy 是一个会话在某个根下的一份轨迹副本：解析型副本携带解析
// 产物等待定稿；缓存命中型副本携带已定稿条目，直接进入产出。
type agyCollectCopy struct {
	root            agyRoot
	stateIx         int // 所属根状态下标（取该根元数据表用）
	file            agySessionFile
	convDB          string // 伴生原生库路径
	nativeSig       agyNativeDBSig
	before          model.FileSnapshot
	after           model.FileSnapshot
	trailing        bool           // 轨迹尾行是否以换行终结
	status          FileScanStatus // 解析层证据（缓存命中副本为零值）
	parsed          *agyParsedTranscript
	fromParsedCache bool // 命中基础解析缓存（免重读 JSONL，但仍需伴生库定稿）
	entry           *agyCacheEntry
}

// Collect 扫描全部数据根，裁决跨根赢家并产出消息、会话与元数据。
func (c *AntigravityCollector) Collect(ctx context.Context, req CollectRequest, logger *slog.Logger) (CollectResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CollectResult{}, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	if _, ok := c.cfg.ClientConfig("antigravity"); !ok {
		return CollectResult{}, errors.New("antigravity 配置段不存在，无法采集")
	}
	clientCfg, _ := c.cfg.ClientConfig("antigravity")
	if !clientCfg.Enabled {
		return CollectResult{}, nil
	}

	home, _ := os.UserHomeDir()
	roots, err := discoverAgyRoots(c.cfg, home)
	if err != nil {
		return CollectResult{}, err
	}
	if len(roots) == 0 {
		return CollectResult{}, nil
	}

	var (
		result                  CollectResult
		errs                    []error
		tainted                 = make(map[string]bool)
		warned                  = make(map[string]bool)
		forkDiscoveryIncomplete bool
	)

	// 阶段一：逐根枚举与元数据加载。摘要库故障冻结该根的会话，
	// 仍读取独立的父关系文件，以便冻结其他根中的子会话。
	var states []agyCollectRootState
	for _, root := range roots {
		sessions, ids, errIDs, warnings, err := listAgyRootSessions(root.Path)
		if err != nil {
			// 无法排除其他根的旧副本趁该根缺席篡位，整轮不写库。
			return CollectResult{}, err
		}
		// 目录探测失败的会话可能不在 ids 中，需要单独标记故障。
		for _, id := range errIDs {
			tainted[id] = true
			errs = append(errs, fmt.Errorf("会话 %s 的轨迹路径解析失败（根 %s）", id, root.Path))
		}
		for _, w := range warnings {
			if warned[w] {
				continue
			}
			warned[w] = true
			logger.Warn("antigravity 发现告警", "warning", w)
		}

		summaries, summaryWarnings, summaryErr := loadAgySummaries(ctx, root.Path, externalBusyTimeout)
		forkDiscoveryIncomplete = forkDiscoveryIncomplete || len(summaryWarnings) > 0
		for _, w := range summaryWarnings {
			if warned[w] {
				continue
			}
			warned[w] = true
			logger.Warn("antigravity 摘要库关系告警", "warning", w)
		}

		subagents, subWarnings := loadAgySubagents(root.Path)
		// 侧边提问（Side Question）没有子代理描述符，父关系与标题只记在父会话
		// 注解里；并入同一张表，已有子代理描述符的会话不被覆盖。
		sideQuestions, sideWarnings := loadAgySideQuestions(root.Path)
		forkDiscoveryIncomplete = forkDiscoveryIncomplete || len(sideWarnings) > 0
		for id, question := range sideQuestions {
			if _, ok := subagents[id]; !ok {
				subagents[id] = question
			}
		}
		for _, w := range subWarnings {
			if warned[w] {
				continue
			}
			warned[w] = true
			logger.Warn("antigravity 子代理描述告警", "warning", w)
		}
		for _, w := range sideWarnings {
			if warned[w] {
				continue
			}
			warned[w] = true
			logger.Warn("antigravity 侧边提问注解告警", "warning", w)
		}
		if summaryErr != nil {
			forkDiscoveryIncomplete = true
			for _, id := range ids {
				tainted[id] = true
			}
			errs = append(errs, fmt.Errorf("读取会话摘要库失败（根 %s）: %w", root.Path, summaryErr))
			states = append(states, agyCollectRootState{root: root, subagents: subagents})
			continue
		}

		// 项目定义在数据根旁的 config 下。默认主目录体系才可回退到 ~/.gemini/config。
		configDir := filepath.Join(filepath.Dir(root.Path), "config")
		if _, perr := os.Stat(filepath.Join(configDir, "projects")); perr != nil &&
			agyShouldFallbackHomeConfig(root, home) {
			configDir = filepath.Join(home, ".gemini", "config")
		}
		projectDirs, projWarnings := loadAgyProjectDirs(configDir)
		for _, w := range projWarnings {
			if warned[w] {
				continue
			}
			warned[w] = true
			logger.Warn("antigravity 项目定义告警", "warning", w)
		}

		states = append(states, agyCollectRootState{
			root:        root,
			sessions:    sessions,
			summaries:   summaries,
			subagents:   subagents,
			projectDirs: projectDirs,
		})
	}

	// 阶段二：解析轨迹（带缓存）。副本按根顺序、再按枚举顺序收集，
	// 保证裁决排序的初始顺序确定。
	copies := make(map[string][]agyCollectCopy)
	var order []string
	seenID := make(map[string]bool)
	for si, state := range states {
		for _, sf := range state.sessions {
			if err := ctx.Err(); err != nil {
				return CollectResult{}, err
			}
			if !seenID[sf.ID] {
				seenID[sf.ID] = true
				order = append(order, sf.ID)
			}
			cp := agyCollectCopy{
				root:    state.root,
				stateIx: si,
				file:    sf,
				convDB:  filepath.Join(state.root.Path, "conversations", sf.ID+".db"),
			}
			cp.before = fsident.SnapshotOfFile(sf.TranscriptPath)
			cp.nativeSig = agyNativeDBSignature(cp.convDB)
			if entry, ok := c.cache.get(sf.TranscriptPath, cp.before, cp.nativeSig); ok {
				cp.entry = &entry
				copies[sf.ID] = append(copies[sf.ID], cp)
				continue
			}
			if parsed, ok := c.cache.getParsed(sf.TranscriptPath, cp.before); ok {
				p := parsed
				cp.parsed = &p
				cp.fromParsedCache = true
				copies[sf.ID] = append(copies[sf.ID], cp)
				continue
			}

			f, err := os.Open(sf.TranscriptPath)
			if err != nil {
				tainted[sf.ID] = true
				errs = append(errs, fmt.Errorf("打开轨迹失败 %s: %w", sf.TranscriptPath, err))
				result.FileStatuses = append(result.FileStatuses, FileScanStatus{
					Path: sf.TranscriptPath, Before: cp.before, Err: err,
				})
				continue
			}
			var trailing bool
			if fi, serr := f.Stat(); serr == nil {
				trailing = tailHasNewline(f, fi.Size())
			}
			parsed, st, perr := parseAgyTranscriptStream(ctx, sf.ID, f, maxJSONLLineSize, trailing)
			_ = f.Close()
			if perr != nil {
				if cerr := ctx.Err(); cerr != nil {
					return CollectResult{}, cerr
				}
				tainted[sf.ID] = true
				errs = append(errs, fmt.Errorf("读取轨迹失败 %s: %w", sf.TranscriptPath, perr))
				result.FileStatuses = append(result.FileStatuses, FileScanStatus{
					Path: sf.TranscriptPath, Before: cp.before, Err: perr,
				})
				continue
			}
			cp.status = st
			cp.trailing = trailing
			cp.after = fsident.SnapshotOfFile(sf.TranscriptPath)
			cp.parsed = &parsed
			copies[sf.ID] = append(copies[sf.ID], cp)
			result.FileStatuses = append(result.FileStatuses, FileScanStatus{
				Path:            sf.TranscriptPath,
				Before:          cp.before,
				After:           cp.after,
				BadLines:        st.BadLines,
				FirstBadLine:    st.FirstBadLine,
				FirstBadErr:     st.FirstBadErr,
				OversizedLines:  st.OversizedLines,
				TrailingNewline: trailing,
			})
		}
	}

	// 阶段三：跨根唯一赢家裁决。全序：有效步数降序 → 最后事件降序 →
	// 表面优先级降序 → 根路径升序，稳定排序保持收集顺序兜底。
	winners := make(map[string]agyCollectCopy)
	var winnerOrder []string
	for _, id := range order {
		cps := copies[id]
		if len(cps) == 0 {
			continue
		}
		sort.SliceStable(cps, func(i, j int) bool {
			if ci, cj := agyCollectStepCount(cps[i]), agyCollectStepCount(cps[j]); ci != cj {
				return ci > cj
			}
			if ci, cj := agyCollectLastTS(cps[i]), agyCollectLastTS(cps[j]); ci != cj {
				return ci > cj
			}
			if cps[i].root.Priority != cps[j].root.Priority {
				return cps[i].root.Priority > cps[j].root.Priority
			}
			return cps[i].root.Path < cps[j].root.Path
		})
		winners[id] = cps[0]
		winnerOrder = append(winnerOrder, id)
		// 非赢家副本缓存基础解析结果（仅轨迹快照），避免多根共存时守护进程
		// 每轮重复打开并全量解析输家轨迹；赢家自身仍由阶段五双指纹定稿缓存管理。
		for _, loser := range cps[1:] {
			if loser.entry != nil || loser.fromParsedCache || loser.parsed == nil {
				continue
			}
			if loser.before == loser.after && fsident.Valid(loser.before) &&
				loser.status.Err == nil && loser.status.BadLines == 0 && loser.status.OversizedLines == 0 &&
				loser.status.TrailingNewline && !loser.parsed.HasRunning {
				c.cache.putParsed(loser.file.TranscriptPath, loser.before, *loser.parsed)
			}
		}
		if cps[0].fromParsedCache {
			c.cache.deleteParsed(cps[0].file.TranscriptPath)
		}
	}

	// 阶段四：从各根已读的原始元数据查找父关系。父关系的来源不一定有子会话的轨迹。
	parentSource := func(id string) (string, int) {
		if w, ok := winners[id]; ok {
			state := states[w.stateIx]
			if parent := agyMetaParentID(state.summaries[id], state.subagents[id]); parent != "" {
				return parent, w.stateIx
			}
		}
		for si, state := range states {
			if parent := agyMetaParentID(state.summaries[id], state.subagents[id]); parent != "" {
				return parent, si
			}
		}
		return "", -1
	}
	parentOf := func(id string) string {
		parent, _ := parentSource(id)
		return parent
	}

	// 先沿全局父链定位祖先，再读取该祖先自身的目录。有赢家时以赢家为准，
	// 包括解绑后的空目录。没有轨迹时可用仍存在的元数据。
	directoryOf := func(id string) string {
		if winner, ok := winners[id]; ok {
			state := states[winner.stateIx]
			return agyMetaSelfDirectory(state.summaries[id], state.projectDirs)
		}
		for _, state := range states {
			if dir := agyMetaSelfDirectory(state.summaries[id], state.projectDirs); dir != "" {
				return dir
			}
		}
		return ""
	}

	// 冻结判定：会话自身或任一祖先命中故障集合，本轮在所有根下跳过。
	isFrozen := func(id string, logSkip bool) bool {
		if tainted[id] {
			if logSkip {
				logger.Warn("antigravity 会话因故障冻结，本轮跳过", "session", id)
			}
			return true
		}
		visited := make(map[string]bool)
		current := parentOf(id)
		for hop := 0; hop < agyCollectMaxAncestorHops && current != "" && !visited[current]; hop++ {
			if tainted[current] {
				if logSkip {
					logger.Warn("antigravity 会话因祖先故障冻结，本轮跳过", "session", id, "ancestor", current)
				}
				return true
			}
			visited[current] = true
			current = parentOf(current)
		}
		return false
	}
	frozen := make(map[string]bool)
	for _, id := range winnerOrder {
		if isFrozen(id, true) {
			frozen[id] = true
		}
	}

	// 阶段五：赢家定稿（原生增强只对赢家做），并按双指纹准入缓存。
	finalized := make(map[string][]agyEnhancedStep, len(winnerOrder))
	spans := make(map[string][2]int64, len(winnerOrder))
	forks := make(map[string]agyForkMetadata)
	stableTranscripts := make(map[string]bool)
	result.AntigravityUsage = make(map[string]model.AntigravityUsageEvidence)
	result.AntigravityUsageAnchors = make(map[string][]model.AntigravityUsageAnchor)
	for _, id := range winnerOrder {
		if frozen[id] {
			continue
		}
		cp := winners[id]
		if cp.entry != nil {
			// 缓存命中副本已是定稿结果，直接进入产出。
			finalized[id] = cp.entry.steps
			spans[id] = [2]int64{cp.entry.firstTS, cp.entry.lastTS}
			stableTranscripts[id] = cp.before == fsident.SnapshotOfFile(cp.file.TranscriptPath)
			if stableTranscripts[id] {
				result.AntigravityUsageAnchors[id] = cp.entry.usageAnchors
				if cp.nativeSig == agyNativeDBSignature(cp.convDB) {
					forks[id] = cp.entry.fork
				}
			}
			continue
		}
		if cp.parsed == nil {
			continue
		}
		steps, fork, nativeReadFailed := c.agyEnhanceSteps(ctx, &cp, logger)
		finalized[id] = steps
		spans[id] = [2]int64{cp.parsed.FirstTS, cp.parsed.LastTS}
		// 缓存准入：文件读前读后一致、解析完整、无悬空步、伴生库读取无故障
		// （命中基础解析缓存时已满足轨迹干净条件），且伴生库指纹读前读后
		// 一致，避免把旧结果绑定到本轮刚写入的库版本。
		transcriptClean := cp.fromParsedCache ||
			(cp.before == cp.after &&
				cp.status.Err == nil && cp.status.BadLines == 0 && cp.status.OversizedLines == 0 &&
				cp.status.TrailingNewline && !cp.parsed.HasRunning)
		stableTranscripts[id] = transcriptClean && cp.before == fsident.SnapshotOfFile(cp.file.TranscriptPath)
		var usageAnchors []model.AntigravityUsageAnchor
		if stableTranscripts[id] {
			usageAnchors = agyUsageAnchors(cp.parsed)
			result.AntigravityUsageAnchors[id] = usageAnchors
		}
		if stableTranscripts[id] && !nativeReadFailed && cp.nativeSig == agyNativeDBSignature(cp.convDB) {
			forks[id] = fork
			c.cache.put(cp.file.TranscriptPath, agyCacheEntry{
				transcriptSnap: cp.before,
				nativeSig:      cp.nativeSig,
				fork:           fork,
				meteredSteps:   len(cp.parsed.Steps),
				usageAnchors:   usageAnchors,
				steps:          steps,
				firstTS:        cp.parsed.FirstTS,
				lastTS:         cp.parsed.LastTS,
				firstPrompt:    cp.parsed.FirstPrompt,
			})
		}
	}

	// 阶段六：产出。日期过滤在内存完成；先算有效会话集合与其祖先集合，
	// 再按赢家逐个产出消息、会话行、关系行与元数据更新。
	allowed := make(map[string]struct{}, len(req.Dates))
	for _, d := range req.Dates {
		allowed[d] = struct{}{}
	}
	validSet := make(map[string]bool)
	promotions := make(map[string]bool)
	fullUsageScan := len(req.Dates) == 0 && req.ChangedFile == ""
	for _, id := range winnerOrder {
		if frozen[id] || len(finalized[id]) == 0 {
			continue
		}
		cp := winners[id]
		fork, stable := forks[id]
		source := fork.source
		if source.kind == 22 {
			_, present := winners[source.sessionID]
			promotions[id] = !present && !forkDiscoveryIncomplete && !isFrozen(source.sessionID, false) &&
				agyForkSourceAbsent(states, source.sessionID)
		}
		if agyCollectStepCount(cp) > 0 {
			validSet[id] = true
			continue
		}
		if fullUsageScan && stable && cp.nativeSig.Exists {
			for _, step := range finalized[id] {
				if _, admitted := agyUsageEvidence(id, step, fork, promotions[id], source.sessionID != "",
					stableTranscripts[id], true); admitted {
					validSet[id] = true
					break
				}
			}
		}
	}
	ancestors := make(map[string]bool)
	for _, id := range winnerOrder {
		if !validSet[id] {
			continue
		}
		visited := make(map[string]bool)
		current := parentOf(id)
		for hop := 0; hop < agyCollectMaxAncestorHops && current != "" && !visited[current]; hop++ {
			visited[current] = true
			ancestors[current] = true
			current = parentOf(current)
		}
	}

	indexedForkSources := make(map[string]map[string]*agyEnhancedStep)
	for _, id := range winnerOrder {
		if frozen[id] {
			continue
		}
		cp := winners[id]
		parent := parentOf(id)
		steps := finalized[id]
		if !validSet[id] {
			// 被有消息子孙引用的中间层空壳子代理：仅补父链关系。
			if ancestors[id] && parent != "" {
				result.SessionRelations = append(result.SessionRelations, model.Session{
					ID:            id,
					Client:        cp.root.Client,
					AgentParentID: parent,
				})
			}
			continue
		}
		state := states[cp.stateIx]
		summary := state.summaries[id]
		directory := agyMetaSelfDirectory(summary, state.projectDirs)
		if parent != "" && directory == "" {
			directory = agyInheritDirectory(id, parentOf, directoryOf)
		}
		project := projectBase(directory)

		sub := agyCollectSubagentDescriptor(states, cp.stateIx, id, parent)
		annotationTitle, err := agyAnnotationTitle(cp.root.Path, id)
		if err != nil {
			logger.Warn("antigravity 读取会话注解失败", "root", cp.root.Path, "session", id, "error", err)
		}
		var firstPrompt string
		if cp.entry != nil {
			firstPrompt = cp.entry.firstPrompt
		} else {
			firstPrompt = cp.parsed.FirstPrompt
		}
		title := agyMetaResolveTitle(summary, sub, parent != "", annotationTitle, firstPrompt)

		nativeFork, nativeStable := forks[id]
		fork := nativeFork
		var origin agyForkOrigin
		if source := fork.source; source.sessionID != "" {
			if sourceWinner, ok := winners[source.sessionID]; ok {
				proof, stable := forks[source.sessionID]
				origin.transcriptOnly = stable && !sourceWinner.nativeSig.Exists && agyPathAbsent(sourceWinner.convDB)
				matchesNative := proof.trajectoryID == source.trajectoryID && proof.kind == source.kind
				if matchesNative || origin.transcriptOnly {
					origin.client = sourceWinner.root.Client
					origin.steps = indexedForkSources[source.sessionID]
					if origin.steps == nil {
						sourceSteps := finalized[source.sessionID]
						origin.steps = make(map[string]*agyEnhancedStep, len(sourceSteps))
						for i := range sourceSteps {
							origin.steps[sourceSteps[i].MessageID] = &sourceSteps[i]
						}
						indexedForkSources[source.sessionID] = origin.steps
					}
				} else {
					fork = agyForkMetadata{}
				}
			} else if promotions[id] ||
				(source.kind == 4 && !forkDiscoveryIncomplete && !isFrozen(source.sessionID, false) && agyForkSourceAbsent(states, source.sessionID)) {
				origin.promoted = promotions[id]
			} else {
				fork = agyForkMetadata{}
			}
		}

		var hit []model.Message
		for _, step := range steps {
			proof, admitted := agyUsageEvidence(id, step, nativeFork, origin.promoted, fork.source.sessionID != "", stableTranscripts[id], nativeStable && cp.nativeSig.Exists)
			if !admitted {
				logger.Debug("antigravity 缺数响应来源未确认", "session", id, "step", step.StepIndex)
				continue
			}
			if step.IsNativeUsage && !fullUsageScan {
				continue
			}
			date := agyTsMsToDate(step.TS)
			if _, ok := allowed[date]; len(allowed) != 0 && !ok {
				if step.EmptyResponse == nil {
					continue
				}
				if _, ok := allowed[agyTsMsToDate(step.EmptyResponse.TS)]; !ok {
					continue
				}
				proof.OutsideDate = true
			}
			msg := model.Message{
				ID:                step.MessageID,
				SessionID:         id,
				Client:            cp.root.Client,
				AgentParentID:     parent,
				TS:                step.TS,
				Date:              date,
				Model:             step.Model,
				Provider:          "Google",
				InputTokens:       step.InputTokens,
				FreshInputTokens:  step.InputTokens,
				OutputTokens:      step.OutputTokens,
				CacheReadTokens:   step.CacheReadTokens,
				CacheCreateTokens: step.CacheWriteTokens,
				ReasoningTokens:   step.ReasoningTokens,
				TotalTokens:       step.TotalTokens,
				DurationMS:        step.DurationMS,
				Directory:         directory,
				Project:           project,
			}
			hit = append(hit, msg)
			result.AntigravityUsage[msg.ID] = proof
			if step.IsNativeUsage {
				continue
			}
			if copy, ok := fork.copyForStep(step, msg.Client, id, origin); ok {
				result.AntigravityForkCopies = append(result.AntigravityForkCopies, copy)
			}
		}
		if len(hit) > 0 {
			result.Messages = append(result.Messages, hit...)
			result.Sessions = append(result.Sessions, model.Session{
				ID:            id,
				Client:        cp.root.Client,
				Directory:     directory,
				Project:       project,
				Title:         title,
				AgentParentID: parent,
				FirstTS:       spans[id][0],
				LastTS:        spans[id][1],
			})
		} else if parent != "" {
			// 日期采集未命中但属于有效家族成员：只补父链关系。
			result.SessionRelations = append(result.SessionRelations, model.Session{
				ID:            id,
				Client:        cp.root.Client,
				AgentParentID: parent,
			})
		}
		// 元数据更新无条件产出，不设 Title/Directory 非空门槛。
		result.SessionMetaUpdates = append(result.SessionMetaUpdates, model.Session{
			ID:        id,
			Client:    cp.root.Client,
			Title:     title,
			Directory: directory,
			Project:   project,
		})
	}

	// 无轨迹文件的中间层子代理（不在 winnerOrder 中，但被有消息子孙引用且
	// 有父关系）：按根顺序取首个记录了父关系的根，补齐父链关系行，防止
	// sessions 表中的家族链断裂。
	var orphanAncestors []string
	for id := range ancestors {
		if _, hasWinner := winners[id]; hasWinner {
			continue
		}
		if isFrozen(id, false) {
			continue
		}
		orphanAncestors = append(orphanAncestors, id)
	}
	sort.Strings(orphanAncestors)
	for _, id := range orphanAncestors {
		if parent, source := parentSource(id); parent != "" {
			result.SessionRelations = append(result.SessionRelations, model.Session{
				ID:            id,
				Client:        states[source].root.Client,
				AgentParentID: parent,
			})
		}
	}

	if len(errs) > 0 {
		result.PartialErr = errors.Join(errs...)
	}
	return result, nil
}

// agyCollectSubagentDescriptor 保留赢家根的描述符，再按根顺序用同父描述符补齐标题字段。
func agyCollectSubagentDescriptor(states []agyCollectRootState, winner int, id, parent string) agySubagentDescriptor {
	if parent == "" {
		return agySubagentDescriptor{}
	}
	sub := states[winner].subagents[id]
	for i, state := range states {
		if i == winner {
			continue
		}
		candidate := state.subagents[id]
		if candidate.ParentID == parent {
			sub.SideQuestionTitle = cmp.Or(sub.SideQuestionTitle, candidate.SideQuestionTitle)
			sub.Role = cmp.Or(sub.Role, candidate.Role)
			sub.TypeName = cmp.Or(sub.TypeName, candidate.TypeName)
		}
	}
	return sub
}

// agyShouldFallbackHomeConfig 报告一个数据根缺少旁置 config/projects 时，是否
// 允许回退到宿主机 ~/.gemini/config。仅默认主目录体系（~/.gemini/... 下的
// 数据根，或由默认主目录派生出的 cc-switch / T3 伴生目录）允许回退；用户
// 配置的自定义独立目录不回退，防止宿主机项目配置污染隔离环境。
func agyShouldFallbackHomeConfig(root agyRoot, home string) bool {
	if home == "" {
		return false
	}
	if root.Priority == agyPriorityCLICCSwitch || root.Priority == agyPriorityCLIT3 {
		return true
	}
	return agyIsWithinDir(filepath.Join(home, ".gemini"), filepath.Clean(root.Path))
}

// agyCollectStepCount 报告副本的有效步数（裁决排序第一序）。
func agyCollectStepCount(cp agyCollectCopy) int {
	if cp.entry != nil {
		return cp.entry.meteredSteps
	}
	if cp.parsed != nil {
		return len(cp.parsed.Steps)
	}
	return 0
}

// agyCollectLastTS 报告副本的最后事件时间（裁决排序第二序）。
func agyCollectLastTS(cp agyCollectCopy) int64 {
	if cp.entry != nil {
		return cp.entry.lastTS
	}
	if cp.parsed != nil {
		return cp.parsed.LastTS
	}
	return 0
}

// agyCollectCandidateModel 计算一个步的模型候选：行内模型可用（非空且非
// unknown）时优先，否则回退前序设置继承值。
func agyCollectCandidateModel(step agyStep) string {
	if step.LineModel != "" && normalizeAgyModelID(step.LineModel) != "unknown" {
		return step.LineModel
	}
	return step.InheritedModel
}

// agyEnhanceSteps 对一份待定稿副本完成模型与耗时定稿：按需打开伴生库读取
// 原生模型、精确耗时和派生依据。伴生库读取失败时回退防回退记忆，最后一个返回值报告
// 伴生库读取故障（缺失不算）：本轮不得写缓存推进指纹，防止把故障态结果
// 固化到缓存。
func (c *AntigravityCollector) agyEnhanceSteps(ctx context.Context, cp *agyCollectCopy, logger *slog.Logger) ([]agyEnhancedStep, agyForkMetadata, bool) {
	parsed := cp.parsed
	steps := make([]agyEnhancedStep, 0, len(parsed.Steps))
	candidates := make([]string, len(parsed.Steps))
	aliveMsgID := make(map[int]string)
	needModelOrLatency := false
	for i, step := range parsed.Steps {
		candidates[i] = agyCollectCandidateModel(step)
		if step.Pruned {
			continue
		}
		aliveMsgID[step.StepIndex] = step.MessageID
		if candidates[i] == "" || agyIsOrchestratorMode(candidates[i]) ||
			agyIsWorkerPlaceholder(candidates[i]) || step.Status == "DONE" {
			needModelOrLatency = true
		}
	}

	infos := map[int]agyNativeInfo{}
	nativeReadFailed := false
	forkReadFailed := false
	var fork agyForkMetadata
	var usageSteps []agyEnhancedStep
	for _, candidate := range parsed.MissingUsage {
		aliveMsgID[candidate.StepIndex] = candidate.MessageID
		needModelOrLatency = true
	}
	if len(parsed.Steps) > 0 || len(parsed.MissingUsage) > 0 {
		if _, err := os.Stat(cp.convDB); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// 无头运行或全新会话没有伴生库：正常态，不算故障。
				logger.Debug("antigravity 伴生库不存在，跳过原生增强", "path", cp.convDB)
			} else {
				nativeReadFailed = true
				logger.Debug("antigravity 伴生库探测失败", "path", cp.convDB, "error", err)
			}
		} else if realRoot, rerr := filepath.EvalSymlinks(cp.root.Path); rerr != nil {
			nativeReadFailed = true
			logger.Debug("antigravity 数据根真实路径解析失败", "path", cp.root.Path, "error", rerr)
		} else if realDB, derr := filepath.EvalSymlinks(cp.convDB); derr != nil {
			nativeReadFailed = true
			logger.Debug("antigravity 伴生库真实路径解析失败", "path", cp.convDB, "error", derr)
		} else if !agyIsWithinDir(realRoot, realDB) {
			nativeReadFailed = true
			logger.Debug("antigravity 伴生库越出数据根，拒绝读取", "root", realRoot, "db", realDB)
		} else if db, oerr := openAgySQLiteReadOnly(ctx, cp.convDB, agyNativeBusyTimeout); oerr != nil {
			nativeReadFailed = true
			logger.Debug("antigravity 伴生库打开失败", "path", cp.convDB, "error", oerr)
		} else {
			idxs := make([]int, 0, len(aliveMsgID))
			for idx := range aliveMsgID {
				idxs = append(idxs, idx)
			}
			sort.Ints(idxs)
			// Even a metered ERROR with a known model can need native time to confirm a fork copy.
			loaded, lerr := loadAgyNativeInfo(ctx, db, idxs, needModelOrLatency)
			var forkErr error
			fork, forkErr = loadAgyForkMetadata(ctx, db, cp.file.ID)
			if lerr == nil && forkErr == nil && fork.usageOriginKnown {
				usageSteps, lerr = loadAgyMissingUsage(ctx, db, cp.file.ID, parsed.MissingUsage, loaded)
			}
			_ = db.Close()
			if forkErr != nil {
				forkReadFailed = true
				logger.Debug("antigravity 伴生库派生关系读取失败", "path", cp.convDB, "error", forkErr)
			}
			if lerr != nil {
				nativeReadFailed = true
				logger.Debug("antigravity 伴生库查询失败", "path", cp.convDB, "error", lerr)
			} else {
				infos = loaded
				// 读取成功：把有实际值的原生结果记入防回退记忆。
				for idx, info := range infos {
					if info.Model == "" && info.LatencyMS <= 0 {
						continue
					}
					if mid := aliveMsgID[idx]; mid != "" {
						c.cache.memoPut(cp.file.TranscriptPath, mid,
							agyNativeMemo{model: info.Model, latencyMS: info.LatencyMS})
					}
				}
			}
		}
	}

	for i, step := range parsed.Steps {
		es := agyEnhancedStep{agyStep: step}
		if step.Pruned {
			// 被撤回覆盖的旧分支步不查伴生库，防止张冠李戴套用新分支结果。
			es.Model = agyResolveModel(candidates[i], "")
			es.DurationMS = 0
		} else {
			info := infos[step.StepIndex]
			es.NativeCreatedAt = info.CreatedAt
			es.NativeUsageSource = info.UsageSource
			if nativeReadFailed {
				if memo, ok := c.cache.memoGet(cp.file.TranscriptPath, step.MessageID); ok {
					info = agyNativeInfo{Model: memo.model, LatencyMS: memo.latencyMS}
				}
			}
			es.Model = agyResolveModel(candidates[i], info.Model)
			if step.Status == "DONE" && info.LatencyMS > 0 {
				es.DurationMS = estimateDurationMS(step.OutputTokens, info.LatencyMS)
			}
		}
		steps = append(steps, es)
	}
	return append(steps, usageSteps...), fork, nativeReadFailed || forkReadFailed
}
