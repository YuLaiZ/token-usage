package collector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// agyTranscriptLine 轨迹单行。Content 用 RawMessage：content 可能是字符串、
// {"text":...} 对象或数组，非字符串形态不得导致整行反序列化失败。
type agyTranscriptLine struct {
	StepIndex        *int            `json:"step_index"`
	Source           string          `json:"source"`
	Type             string          `json:"type"`
	Status           string          `json:"status"`
	CreatedAt        string          `json:"created_at"`
	Content          json.RawMessage `json:"content"`
	Model            string          `json:"model"`
	InputTokens      int64           `json:"input_tokens"`
	OutputTokens     int64           `json:"output_tokens"`
	CacheReadTokens  int64           `json:"cache_read_tokens"`
	CacheWriteTokens int64           `json:"cache_write_tokens"`
	ReasoningTokens  int64           `json:"reasoning_tokens"`
	TotalTokens      *int64          `json:"total_tokens"`
	IsHistoricalStep bool            `json:"is_historical_step"`
}

// agyStep 一条已定稿的模型请求（一条非 RUNNING 的 PLANNER_RESPONSE 行）。
type agyStep struct {
	// MessageID 在该步首次出现有效计费行时定下，后续计数修订沿用。
	MessageID string
	// Epoch 撤回纪元序号：每检测到用户撤回重发（同 step_index 的 USER_INPUT
	// 再次出现）即递增。
	Epoch int
	// StepIndex 轨迹内的模型请求步号。
	StepIndex int
	// Pruned 被后续撤回覆盖的旧分支步：不计入存活主链、后续不查伴生库；
	// 仍产出消息（撤回前已真实计费）。
	Pruned bool
	// Status 行内终态：DONE / ERROR 等；ERROR 且 token 非零是断流前已
	// 消耗配额的请求，必须计入。
	Status string
	// TS 同一请求所有有效计费行中最早的 created_at（Unix 毫秒）。
	TS int64
	// The first metered line supplies the request's original timestamp and wire identity.
	FirstCreatedAt     time.Time
	FirstCreatedBefore time.Time
	FirstLineDigest    [sha256.Size]byte
	FirstLine          int
	CoveredAtLine      int
	InputDigest        [sha256.Size]byte
	EmptyResponse      *agyStep
	// LineModel 行内 model 原文（可能为空）。
	LineModel string
	// InheritedModel 前序 Model Selection 设置解析出的模型原文（同纪元内
	// step_index <= 本步的最近一次设置；撤回后作废设置随之回滚）。
	InheritedModel   string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ReasoningTokens  int64
	TotalTokens      int64
}

// agyParsedTranscript 单个轨迹文件的完整解析结果（未按日期过滤）。
type agyParsedTranscript struct {
	// Steps 按 Epoch 升序、再 StepIndex 升序的全部已定稿步（含被剪枝的
	// 旧分支步）。
	Steps        []agyStep
	MissingUsage []agyStep
	CoveredUsage []agyStep
	// FirstTS/LastTS 文件内最早/最晚事件的 Unix 毫秒（历史克隆步单独记极值，
	// 全文件只有克隆步时用其兜底）。
	FirstTS int64
	LastTS  int64
	// FirstPrompt 标题兜底：首条非历史 USER_INPUT 的提问正文；全文件只有
	// 历史 USER_INPUT 时回退首条历史 USER_INPUT。
	FirstPrompt string
	// HasRunning 扫描结束时仍有未定稿（悬空）的 RUNNING 步：文件可能仍在
	// 会话中，本次结果不完整。
	HasRunning bool
}

// extractAgyTextContent 从 content 原始 JSON 提取纯文本。按顺序尝试：JSON
// 字符串取其值；对象取 text 字段；数组对每个元素递归后用空串直接拼接；
// 其他形态（数字、布尔、null、空、无 text 的对象）返回空串。任何情况不返回错误。
func extractAgyTextContent(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(trimmed, &text) == nil {
		return text
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) == nil {
		if inner, ok := obj["text"]; ok {
			return extractAgyTextContent(inner)
		}
		return ""
	}
	var arr []json.RawMessage
	if json.Unmarshal(trimmed, &arr) == nil {
		var sb strings.Builder
		for _, el := range arr {
			sb.WriteString(extractAgyTextContent(el))
		}
		return sb.String()
	}
	return ""
}

// extractAgyPromptTitle 从用户提问文本提取单行标题（最多 80 rune）。优先取
// <USER_REQUEST>（其次小写 <user_request>）包装内的正文；否则剥掉成对的
// <t3_code_instructions>…</t3_code_instructions> 指令块后取全文。结果折叠
// 连续空白为单个空格；空则返回空串。
func extractAgyPromptTitle(text string) string {
	inner := ""
	if start := strings.Index(text, "<USER_REQUEST>"); start >= 0 {
		if end := strings.Index(text[start:], "</USER_REQUEST>"); end >= 0 {
			inner = text[start+len("<USER_REQUEST>") : start+end]
		}
	} else if start := strings.Index(text, "<user_request>"); start >= 0 {
		if end := strings.Index(text[start:], "</user_request>"); end >= 0 {
			inner = text[start+len("<user_request>") : start+end]
		}
	} else {
		// 无包装标签：剥掉所有成对的 <t3_code_instructions> 指令块（含标签
		// 本身）后取全文；未闭合的块原样保留。
		const openTag, closeTag = "<t3_code_instructions>", "</t3_code_instructions>"
		for {
			start := strings.Index(text, openTag)
			if start < 0 {
				break
			}
			end := strings.Index(text[start:], closeTag)
			if end < 0 {
				break
			}
			text = text[:start] + text[start+end+len(closeTag):]
		}
		inner = text
	}
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return ""
	}
	inner = strings.Join(strings.Fields(inner), " ")
	runes := []rune(inner)
	if len(runes) > 80 {
		runes = runes[:80]
	}
	return string(runes)
}

// parseAgyModelSelection 从 USER_INPUT 的设置变更块解析目标模型。
// 用户提问里的相同措辞或示例标签不代表实际设置变更。
func parseAgyModelSelection(text string) string {
	for _, tag := range []string{"USER_REQUEST", "user_request"} {
		before, request, found := strings.Cut(text, "<"+tag+">")
		if found {
			_, after, _ := strings.Cut(request, "</"+tag+">")
			text = before + "\n" + after
		}
	}
	_, settings, found := strings.Cut(text, "<USER_SETTINGS_CHANGE>")
	if !found {
		return ""
	}
	settings, _, found = strings.Cut(settings, "</USER_SETTINGS_CHANGE>")
	if !found {
		return ""
	}

	const marker = "Model Selection"
	_, tail, found := strings.Cut(settings, marker)
	if !found {
		return ""
	}
	sep := strings.Index(tail, " to ")
	if sep < 0 {
		return ""
	}
	rest := tail[sep+len(" to "):]
	cut := len(rest)
	for _, delim := range []string{". ", "\n", "`"} {
		if pos := strings.Index(rest, delim); pos > 0 && pos < cut {
			cut = pos
		}
	}
	name := strings.TrimSpace(rest[:cut])
	name = strings.TrimSpace(strings.TrimRight(name, "."))
	if name == "" || strings.EqualFold(name, "none") {
		return ""
	}
	return name
}

// agyTsMsToDate Unix 毫秒转本地时区日期字符串（YYYY-MM-DD）；非正数返回空串。
func agyTsMsToDate(tsMs int64) string {
	if tsMs <= 0 {
		return ""
	}
	return time.UnixMilli(tsMs).Format("2006-01-02")
}

// parseAgyTranscriptStream 流式解析一份会话轨迹 JSONL，产出撤回纪元状态机
// 归约后的全部已定稿模型请求。maxLine 为单行字节上限；trailingNewline 为
// false 表示文件末尾最后一个物理行未以 \n 终结（半行，可能仍在写），该行
// 直接丢弃不解析。返回的 FileScanStatus 只填解析层字段（坏行、超限行、尾行
// 换行标记），Path/快照等由调用方补齐。
//
// 轨迹文件为 append-only，同类 step_index 的重复行按三种语义区分：
//  1. 用户撤回重发：同 step_index 的 USER_INPUT 再次出现即开启新纪元，
//     撤回前后两个模型请求都已真实计费、全部计入，撤回覆盖不到的更早前缀
//     保留存活，被覆盖的分支步标记 Pruned；
//  2. 同一请求的状态定稿：无回退地先 RUNNING 后 DONE（或重写修正计数器）
//     后行覆盖前行，只计 1 条；
//  3. /fork 克隆步（is_historical_step）：API 调用已在源会话计费，一律不计。
func parseAgyTranscriptStream(ctx context.Context, conversationID string, r io.Reader, maxLine int, trailingNewline bool) (agyParsedTranscript, FileScanStatus, error) {
	var out agyParsedTranscript
	var outcome parseFileOutcome
	var status FileScanStatus

	epoch := 0
	// seenUserStep 当前纪元已出现过的真实 USER_INPUT 步号；再次出现即撤回重发。
	seenUserStep := map[int]bool{}
	// histSeenUserStep 历史克隆 UI 自身的 seen（父会话可能有自己的撤回重复），
	// 与真实纪元完全隔离：/fork 会在分叉点步号上重新写入真实 USER_INPUT，
	// 若克隆回放也占用 seenUserStep，这条真实输入会被误判成撤回而推高纪元。
	histSeenUserStep := map[int]bool{}
	// settingsHistory 步号 -> Model Selection 设置解析值。克隆 UI 的设置同样
	// 记入：分叉出的会话继承了父会话的模型选择，首条真实请求仍要能继承到。
	settingsHistory := map[int]string{}
	// branchResponses 当前纪元暂存的已定稿步；撤回或文件结束时升序封存。
	branchResponses := map[int]agyStep{}
	missingUsage := map[int]agyStep{}
	var committedSteps []agyStep
	runningSteps := map[int]struct{}{}
	hasUnindexedRunning := false
	var firstPrompt, histFirstPrompt string
	var inputHash [sha256.Size]byte
	var histFirstTS, histLastTS int64

	// commitBranch 把当前纪元暂存的步按 step_index 升序追加进已提交序列。
	commitBranch := func() {
		if len(branchResponses) == 0 {
			return
		}
		indexes := make([]int, 0, len(branchResponses))
		for idx := range branchResponses {
			indexes = append(indexes, idx)
		}
		sort.Ints(indexes)
		for _, idx := range indexes {
			committedSteps = append(committedSteps, branchResponses[idx])
		}
		branchResponses = map[int]agyStep{}
	}

	// processLine 处理一行已确认完整的轨迹 JSON（含空行/坏行判定）。
	processLine := func(lineNo int, line []byte) {
		if len(bytes.TrimSpace(line)) == 0 {
			return
		}
		var ln agyTranscriptLine
		if err := json.Unmarshal(line, &ln); err != nil {
			outcome.addBad(lineNo, err)
			return
		}

		// created_at 解析与时间极值：非历史行（任何 type）贡献主极值，历史行
		// 单独记一对极值供全克隆会话兜底。
		createdAt, timeErr := time.Parse(time.RFC3339Nano, ln.CreatedAt)
		tsMs := createdAt.UnixMilli()
		tsOK := timeErr == nil && tsMs > 0
		if tsOK {
			if ln.IsHistoricalStep {
				if histFirstTS == 0 || tsMs < histFirstTS {
					histFirstTS = tsMs
				}
				if tsMs > histLastTS {
					histLastTS = tsMs
				}
			} else {
				if out.FirstTS == 0 || tsMs < out.FirstTS {
					out.FirstTS = tsMs
				}
				if tsMs > out.LastTS {
					out.LastTS = tsMs
				}
			}
		}

		// USER_INPUT：真实步驱动撤回纪元；克隆步只维护克隆自身的 seen、模型
		// 设置与标题兜底槽位，不触碰真实纪元的撤回判定。
		if ln.Type == "USER_INPUT" && ln.StepIndex != nil && *ln.StepIndex >= 0 {
			rewindIdx := *ln.StepIndex
			text := extractAgyTextContent(ln.Content)
			if ln.IsHistoricalStep {
				if histSeenUserStep[rewindIdx] {
					// 父会话自己的撤回回放：收敛历史 seen，并回滚被其作废的设置。
					for k := range histSeenUserStep {
						if k >= rewindIdx {
							delete(histSeenUserStep, k)
						}
					}
					for k := range settingsHistory {
						if k >= rewindIdx {
							delete(settingsHistory, k)
						}
					}
				}
				histSeenUserStep[rewindIdx] = true
				if histFirstPrompt == "" {
					if title := extractAgyPromptTitle(text); title != "" {
						histFirstPrompt = title
					}
				}
				if sel := parseAgyModelSelection(text); sel != "" {
					settingsHistory[rewindIdx] = sel
				}
				return
			}
			inputHash = sha256.Sum256([]byte(text))
			for idx := range missingUsage {
				if idx >= rewindIdx {
					if anchor := missingUsage[idx]; !anchor.FirstCreatedAt.IsZero() {
						anchor.CoveredAtLine = lineNo
						out.CoveredUsage = append(out.CoveredUsage, anchor)
					}
					delete(missingUsage, idx)
				}
			}
			rewound := seenUserStep[rewindIdx]
			if !rewound {
				// /fork 分叉后先发真实输入、再撤回到更早的历史步时，历史步只记在
				// histSeenUserStep，须按真实步号是否发生回退统一识别撤回。
				for k := range seenUserStep {
					if k >= rewindIdx {
						rewound = true
						break
					}
				}
			}
			if !rewound {
				for k := range branchResponses {
					if k >= rewindIdx {
						rewound = true
						break
					}
				}
			}
			if rewound {
				// 用户撤回重发：封存当前纪元，把被覆盖前缀的全部步标记
				// Pruned（仍产出消息），再整体清空在途状态进入新纪元。
				commitBranch()
				for i := range committedSteps {
					if committedSteps[i].StepIndex >= rewindIdx {
						committedSteps[i].Pruned = true
					}
				}
				clear(runningSteps)
				epoch++
				for k := range seenUserStep {
					if k >= rewindIdx {
						delete(seenUserStep, k)
					}
				}
				for k := range settingsHistory {
					if k >= rewindIdx {
						delete(settingsHistory, k)
					}
				}
			}
			seenUserStep[rewindIdx] = true
			if firstPrompt == "" {
				if title := extractAgyPromptTitle(text); title != "" {
					firstPrompt = title
				}
			}
			if sel := parseAgyModelSelection(text); sel != "" {
				settingsHistory[rewindIdx] = sel
			}
			return
		}

		// 克隆步（含克隆 PLANNER_RESPONSE）的 API 调用已在源会话计费，一律不计。
		if ln.IsHistoricalStep {
			return
		}
		if ln.Type != "PLANNER_RESPONSE" {
			return
		}
		if ln.Status == "RUNNING" {
			// 未定稿步：只登记在途状态，是否悬空到扫描结束再判。
			if ln.StepIndex != nil && *ln.StepIndex >= 0 {
				runningSteps[*ln.StepIndex] = struct{}{}
			} else {
				hasUnindexedRunning = true
			}
			return
		}

		// 终态行：先摘除在途登记（无论 token 是否全零），再按全零过滤与
		// 必填校验决定丢弃方式。
		if ln.StepIndex != nil && *ln.StepIndex >= 0 {
			delete(runningSteps, *ln.StepIndex)
		}
		if ln.InputTokens == 0 && ln.OutputTokens == 0 && ln.CacheReadTokens == 0 &&
			ln.CacheWriteTokens == 0 && (ln.TotalTokens == nil || *ln.TotalTokens == 0) {
			if ln.Status == "DONE" && ln.StepIndex != nil && *ln.StepIndex >= 0 && tsOK {
				idx := *ln.StepIndex
				if _, metered := branchResponses[idx]; !metered {
					anchor := agyStep{
						Epoch: epoch, StepIndex: idx, Status: ln.Status, TS: tsMs,
						FirstCreatedAt: createdAt, FirstCreatedBefore: agyCreatedBefore(ln.CreatedAt, createdAt),
						FirstLineDigest: sha256.Sum256(line), InputDigest: inputHash, LineModel: ln.Model,
						FirstLine: lineNo,
					}
					best := -1
					for k, name := range settingsHistory {
						if k <= idx && k > best {
							best, anchor.InheritedModel = k, name
						}
					}
					if old, exists := missingUsage[idx]; exists && old.FirstLineDigest != anchor.FirstLineDigest {
						anchor = agyStep{} // conflicting empty terminal rows
					}
					missingUsage[idx] = anchor
				}
			}
			return
		}
		if ln.StepIndex == nil || *ln.StepIndex < 0 || !tsOK {
			outcome.addBad(lineNo, fmt.Errorf(
				"PLANNER_RESPONSE 终态行缺合法 step_index（%v）或 created_at 无法解析（%q）",
				ln.StepIndex, ln.CreatedAt))
			return
		}
		idx := *ln.StepIndex

		// 模型继承：同纪元内 step_index <= 本步的最近一次 Model Selection 设置。
		inherited := ""
		best := -1
		for k, v := range settingsHistory {
			if k <= idx && k > best {
				best = k
				inherited = v
			}
		}

		// TotalTokens 定稿：行内指定的正数优先，否则四桶求和（不叠加 reasoning）。
		total := ln.InputTokens + ln.OutputTokens + ln.CacheReadTokens + ln.CacheWriteTokens
		if ln.TotalTokens != nil && *ln.TotalTokens > 0 {
			total = *ln.TotalTokens
		}

		// 同纪元同一步用后行定稿计数，沿用 ID，并保留最早计费时间。
		prior := branchResponses[idx]
		id := prior.MessageID
		if id == "" {
			prior.InputDigest = inputHash
			// An intervening higher step can start another request without
			// covering this response. The original anchor keeps its own input.
			if anchor, ok := missingUsage[idx]; ok && !anchor.FirstCreatedAt.IsZero() {
				prior.EmptyResponse = &anchor
			}
			delete(missingUsage, idx)
			prior.FirstCreatedAt = createdAt
			prior.FirstCreatedBefore = agyCreatedBefore(ln.CreatedAt, createdAt)
			prior.FirstLineDigest = sha256.Sum256(line)
			prior.FirstLine = lineNo
			slot := fmt.Sprintf("%s:step:%d", conversationID, idx)
			if epoch >= 1 {
				slot = fmt.Sprintf("%s:rewind:%d:step:%d", conversationID, epoch, idx)
			}
			// 跨端各自续写时可在同一时刻复用步号。用首个计费行的完整时间精度、
			// 轨迹模型和前序输入区分这些请求，后续修订不参与指纹计算。
			requestModel := normalizeAgyModelID(agyCollectCandidateModel(agyStep{
				LineModel: ln.Model, InheritedModel: inherited,
			}))
			key := fmt.Sprintf("%s:%q:%x", createdAt.UTC().Format(time.RFC3339Nano), requestModel, inputHash)
			id = fmt.Sprintf("%s:at:%d:%x", slot, tsMs, sha256.Sum256([]byte(key)))
		} else {
			tsMs = min(prior.TS, tsMs)
		}
		branchResponses[idx] = agyStep{
			MessageID:          id,
			FirstCreatedAt:     prior.FirstCreatedAt,
			FirstCreatedBefore: prior.FirstCreatedBefore,
			FirstLineDigest:    prior.FirstLineDigest,
			FirstLine:          prior.FirstLine,
			InputDigest:        prior.InputDigest,
			EmptyResponse:      prior.EmptyResponse,
			Epoch:              epoch,
			StepIndex:          idx,
			Status:             ln.Status,
			TS:                 tsMs,
			LineModel:          ln.Model,
			InheritedModel:     inherited,
			InputTokens:        ln.InputTokens,
			OutputTokens:       ln.OutputTokens,
			CacheReadTokens:    ln.CacheReadTokens,
			CacheWriteTokens:   ln.CacheWriteTokens,
			ReasoningTokens:    ln.ReasoningTokens,
			TotalTokens:        total,
		}
	}

	// pending 行方式：读到的行先暂存、处理上一行；迭代结束后仅当尾行确以
	// \n 终结时才处理最后一行，否则按半行丢弃（文件可能仍在写）。超限行是
	// 独立物理行，它前面的行必然已被换行符确认完整，故遇到超限行时须先冲刷
	// 暂存行，防止尾行超限且无换行时把倒数第二条完整行一并丢掉。
	it := newJSONLLineIter(ctx, r, maxLine)
	var pending []byte
	pendingNo := 0
	havePending := false
	for it.Next() {
		lineNo := it.LineNo()
		if it.Oversized() {
			// 超限行前的暂存行已确认完整，先冲刷；pending 缓冲留给后续行复用。
			if havePending {
				processLine(pendingNo, pending)
				havePending = false
			}
			status.OversizedLines++
			outcome.addBad(lineNo, errJSONLLineOversized)
			continue
		}
		if havePending {
			processLine(pendingNo, pending)
		}
		pending = append(pending[:0], it.Line()...)
		pendingNo = lineNo
		havePending = true
	}
	if err := it.Err(); err != nil {
		return agyParsedTranscript{}, FileScanStatus{}, err
	}
	if err := ctx.Err(); err != nil {
		return agyParsedTranscript{}, FileScanStatus{}, err
	}
	if havePending && trailingNewline {
		processLine(pendingNo, pending)
	}

	commitBranch()
	out.Steps = committedSteps
	for _, candidate := range missingUsage {
		if !candidate.FirstCreatedAt.IsZero() {
			out.MissingUsage = append(out.MissingUsage, candidate)
		}
	}
	sort.Slice(out.MissingUsage, func(i, j int) bool {
		return out.MissingUsage[i].StepIndex < out.MissingUsage[j].StepIndex
	})
	out.HasRunning = len(runningSteps) > 0 || hasUnindexedRunning
	out.FirstPrompt = firstPrompt
	if out.FirstPrompt == "" {
		out.FirstPrompt = histFirstPrompt
	}
	if out.FirstTS == 0 {
		out.FirstTS = histFirstTS
		out.LastTS = histLastTS
	}

	// 先落解析层结果，再回填尾行换行标记（解析层载体不感知该参数）。
	outcome.fillStatus(&status)
	status.TrailingNewline = trailingNewline
	return out, status, nil
}
