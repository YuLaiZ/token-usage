package collector

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// dshUsage 是一条模型调用的四桶 token；TotalTokens 用指针区分「缺失」与 0。
type dshUsage struct {
	InputTokens      int64  `json:"inputTokens"`
	OutputTokens     int64  `json:"outputTokens"`
	CacheReadTokens  int64  `json:"cacheReadTokens"`
	CacheWriteTokens int64  `json:"cacheWriteTokens"`
	ReasoningTokens  int64  `json:"reasoningTokens"`
	TotalTokens      *int64 `json:"totalTokens"`
}

// dshSource 是消息或路由的 provider/model。
type dshSource struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// dshMessageData 是 assistant/message 与 assistant/attempt 的 data 子集。
type dshMessageData struct {
	Turn    int       `json:"turn"`
	Step    int       `json:"step"`
	Usage   *dshUsage `json:"usage"`
	Message *struct {
		ID     string     `json:"id"`
		Source *dshSource `json:"source"`
	} `json:"message"`
	Stream []struct {
		Chunk *struct {
			Type  string    `json:"type"`
			Usage *dshUsage `json:"usage"`
		} `json:"chunk"`
	} `json:"stream"`
}

// usage 先取 data.usage，否则取 stream 中最后一个 usage chunk。
func (d dshMessageData) usage() (dshUsage, bool) {
	if d.Usage != nil {
		return *d.Usage, true
	}
	for i := len(d.Stream) - 1; i >= 0; i-- {
		chunk := d.Stream[i].Chunk
		if chunk != nil && chunk.Type == "usage" && chunk.Usage != nil {
			return *chunk.Usage, true
		}
	}
	return dshUsage{}, false
}

type dshSlotKey struct {
	Turn    int
	Step    int
	Attempt int
}

type dshSlot struct {
	firstSeenTS int64
	sawNonzero  bool
	usage       dshUsage
	provider    string
	model       string
}

// parsedMessage 是缓存与归约层使用的消息：不存 Date，Date 在请求构造时
// 按进程固定时区由 FirstSeenTS 现算，避免跨时区缓存漂移。
type parsedMessage struct {
	FirstSeenTS         int64
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
	CacheWriteTokens    int64
	ReasoningTokens     int64
	TotalTokens         int64
	Model, Provider     string
	SessionID           string
	Directory           string
	Project             string
	Turn, Step, Attempt int
	// PluginType 是插件记录类型去掉 "plugin:" 前缀后的原样,主对话行为空;
	// LogSeq 是记录在会话日志中的行号,与类型一起构成插件行的身份,主对话行为 0。
	PluginType string
	LogSeq     int64
}

type parsedObsolete struct {
	ID        string
	SessionID string
	TS        int64
}

type parsedResult struct {
	Messages          []parsedMessage
	Obsolete          []parsedObsolete
	Sessions          []model.Session
	Compactions       []dshCompactionCandidate
	CompactionSession model.Session
	CompactionNotes   map[string]int
	// PluginNotes 是归约带回的插件告警备注,由 Collect 统一输出;
	// 不进缓存——缓存命中不重解析,也就不再产生告警。
	PluginNotes []dshPluginNote
}

// buildDSHResult 把解码后的事件归约为消息、会话与零值撤销候选。
//
// 规则：
//   - 切点前的 message/attempt/retry/title 不参与；request/context 保留最后一个作为初始路由；
//   - attempt 用 retry-started 分段，段内替换、跨段累加；
//   - 每个槽只产一行；最终非零产 Message，最终 0 且曾非零产 Obsolete，其余不产；
//   - 切点后没有 session/title 的子会话（带 parentSession）依次用描述标签、
//     首条委派任务回退标题；主会话不做回退。
func buildDSHResult(decoded *dshDecoded) parsedResult {
	var result parsedResult
	if decoded == nil || !decoded.HasUsageEvents {
		return result
	}

	session := model.Session{
		ID:        decoded.Header.ID,
		Client:    model.ClientDSH,
		Directory: decoded.Header.Cwd,
		Project:   projectBase(decoded.Header.Cwd),
		ParentID:  decoded.Header.ParentSession,
	}

	cut := decoded.Cut
	route := dshSource{}
	attempts := make(map[[2]int]int)
	slots := make(map[dshSlotKey]*dshSlot)
	// 主对话非零用量样本的副本指纹,归约期间的会话级临时结构,随函数返回释放。
	// 不挂在槽位上:插件记录没有 attempt,挂在槽位上要么遍历全表,要么漏掉重试的槽位。
	sampleFingerprints := make(map[dshSampleFingerprint]struct{})
	ownUsage := false
	// pluginPending 暂存插件记录的判定结果;产行、全 0 过滤、副本判定与告警在后续阶段接管。
	var pluginPending []dshPluginPending
	// 子会话的回退标题来源，取最后一条有效描述标签与首条委派任务。
	var descriptorLabel, taskText string
	fallbackTitle := decoded.Header.ParentSession != ""

	for _, event := range decoded.Events {
		if event.Type == "compaction/summary" {
			result.addCompaction(event, decoded.AllInherited || event.Seq <= cut)
			continue
		}
		if decoded.AllInherited {
			continue
		}
		if event.Seq <= cut {
			if event.Type == "request/context" {
				route = parseDSHRoute(event.Data, route)
			}
			continue
		}
		if strings.HasPrefix(event.Type, "plugin:") {
			// 插件记录:解析判定后暂存,不落入主对话的事件路由;产行与告警在后续阶段接管。
			rec, verdict := parseDSHPluginEvent(event)
			if verdict != dshPluginIgnored {
				provider, pluginModel, missing := dshPluginRoute(rec)
				pluginPending = append(pluginPending, dshPluginPending{
					rec:          rec,
					verdict:      verdict,
					provider:     provider,
					model:        pluginModel,
					routeMissing: missing,
				})
			}
			continue
		}
		switch event.Type {
		case "request/context":
			route = parseDSHRoute(event.Data, route)
		case "session/title":
			var data struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(event.Data, &data) == nil && data.Title != "" {
				session.Title = data.Title
			}
		case "subagent/descriptor":
			if !fallbackTitle {
				continue
			}
			if label := parseDSHDescriptorLabel(event.Data); label != "" {
				descriptorLabel = label
			}
		case "user/message":
			if !fallbackTitle || taskText != "" {
				continue
			}
			taskText = dshDelegatedTaskText(event, decoded.Header.ParentSession)
		case "llm/retry-started":
			var data struct {
				Turn int `json:"turn"`
				Step int `json:"step"`
			}
			if json.Unmarshal(event.Data, &data) != nil {
				continue
			}
			attempts[[2]int{data.Turn, data.Step}]++
		case "assistant/message", "assistant/attempt":
			var data dshMessageData
			if json.Unmarshal(event.Data, &data) != nil {
				continue
			}
			usage, ok := data.usage()
			if !ok {
				continue
			}
			ownUsage = true
			key := dshSlotKey{
				Turn:    data.Turn,
				Step:    data.Step,
				Attempt: attempts[[2]int{data.Turn, data.Step}],
			}
			slot := slots[key]
			if slot == nil {
				slot = &dshSlot{firstSeenTS: event.Time}
				slots[key] = slot
			}
			slot.usage = usage
			if dshUsageNonzero(usage) {
				slot.sawNonzero = true
			}
			if event.Type == "assistant/message" {
				if data.Message != nil && data.Message.Source != nil {
					slot.provider = data.Message.Source.Provider
					slot.model = data.Message.Source.Model
				}
			} else {
				slot.provider = route.Provider
				slot.model = route.Model
			}
			// 路由赋值之后登记指纹:归属用更新后的槽位状态,不是事件自带的路由
			// (message 缺 Source 时槽位路由保持此前 attempt 快照的值)。全 0 样本不登记。
			if dshUsageNonzero(usage) {
				sampleFingerprints[dshSampleFingerprint{
					turn:       data.Turn,
					step:       data.Step,
					input:      usage.InputTokens,
					output:     usage.OutputTokens,
					cacheRead:  usage.CacheReadTokens,
					cacheWrite: usage.CacheWriteTokens,
					reasoning:  usage.ReasoningTokens,
					total:      dshUsageTotal(usage),
					provider:   slot.provider,
					model:      slot.model,
				}] = struct{}{}
			}
		}
	}

	for key, slot := range slots {
		switch {
		case dshUsageNonzero(slot.usage):
			result.Messages = append(result.Messages, dshMessageFromSlot(session, key, slot))
		case slot.sawNonzero:
			result.Obsolete = append(result.Obsolete, parsedObsolete{
				ID:        dshMessageID(session.ID, key),
				SessionID: session.ID,
				TS:        slot.firstSeenTS,
			})
		}
	}

	// 插件候选:先丢弃全 0 记录,再做副本判定,其余写入消息。
	// 告警备注随归约带回:不完整记录逐条计数;路由全空只统计最终产行的
	// 非零候选(全 0 与副本被丢弃的记录不记路由告警);副本逐条带一条备注。
	pluginRows := 0
	incompleteCounts := make(map[string]int)
	for _, pending := range pluginPending {
		if pending.verdict == dshPluginIncomplete {
			incompleteCounts[pending.rec.Type]++
		}
	}
	routeMissingCounts := make(map[string]int)
	for _, pending := range pluginPending {
		if pending.verdict != dshPluginReady || !dshUsageNonzero(pending.rec.Usage) {
			continue
		}
		if pending.rec.Turn != nil && pending.rec.Step != nil {
			fingerprint := dshSampleFingerprint{
				turn:       *pending.rec.Turn,
				step:       *pending.rec.Step,
				input:      pending.rec.Usage.InputTokens,
				output:     pending.rec.Usage.OutputTokens,
				cacheRead:  pending.rec.Usage.CacheReadTokens,
				cacheWrite: pending.rec.Usage.CacheWriteTokens,
				reasoning:  pending.rec.Usage.ReasoningTokens,
				total:      dshUsageTotal(pending.rec.Usage),
				provider:   pending.provider,
				model:      pending.model,
			}
			if _, duplicate := sampleFingerprints[fingerprint]; duplicate {
				result.PluginNotes = append(result.PluginNotes, dshPluginNote{
					Type: pending.rec.Type, Reason: dshPluginNoteDuplicate, Count: 1,
				})
				continue
			}
		}
		result.Messages = append(result.Messages, dshPluginMessageFromPending(session, pending))
		pluginRows++
		if pending.routeMissing {
			routeMissingCounts[pending.rec.Type]++
		}
	}
	result.PluginNotes = append(result.PluginNotes,
		dshPluginAggregatedNotes(incompleteCounts, dshPluginNoteIncomplete)...)
	result.PluginNotes = append(result.PluginNotes,
		dshPluginAggregatedNotes(routeMissingCounts, dshPluginNoteRouteMissing)...)

	if session.Title == "" {
		session.Title = cmp.Or(descriptorLabel, taskText)
	}

	result.CompactionSession = session
	if !ownUsage && pluginRows == 0 {
		return result
	}

	sort.Slice(result.Messages, func(i, j int) bool {
		if result.Messages[i].Turn != result.Messages[j].Turn {
			return result.Messages[i].Turn < result.Messages[j].Turn
		}
		if result.Messages[i].Step != result.Messages[j].Step {
			return result.Messages[i].Step < result.Messages[j].Step
		}
		iPlugin, jPlugin := result.Messages[i].PluginType != "", result.Messages[j].PluginType != ""
		if iPlugin != jPlugin {
			// 第三键分出行类型:主对话在前,插件在后,保证同类型内尾键同质、传递性成立。
			return !iPlugin
		}
		if iPlugin {
			return result.Messages[i].LogSeq < result.Messages[j].LogSeq
		}
		return result.Messages[i].Attempt < result.Messages[j].Attempt
	})
	if len(result.Messages) > 0 {
		session.FirstTS = result.Messages[0].FirstSeenTS
		session.LastTS = result.Messages[0].FirstSeenTS
		for _, message := range result.Messages[1:] {
			if message.FirstSeenTS < session.FirstTS {
				session.FirstTS = message.FirstSeenTS
			}
			if message.FirstSeenTS > session.LastTS {
				session.LastTS = message.FirstSeenTS
			}
		}
	}
	if len(result.Messages) == 0 && len(result.Obsolete) == 0 {
		// 只有全零 attempt、没有任何可计费样本：不产空会话（first/last 无意义）。
		return result
	}
	result.Sessions = append(result.Sessions, session)
	return result
}

// dshPluginTypePattern 是 DSH 会话日志中插件记录类型的语法:
// plugin:<名称>[/<子名称>...],各段以小写字母或数字开头,可含点、下划线与连字符。
var dshPluginTypePattern = regexp.MustCompile(`^plugin:[a-z0-9][a-z0-9._-]*(?:/[a-z0-9][a-z0-9._-]*)*$`)

// dshPluginRecord 是插件记录中与用量有关的字段子集。
// data 的每个键独立解析,类型不符视同缺失,互不牵连。
type dshPluginRecord struct {
	Type string
	Seq  int64
	Time int64
	// Usage 仅在判定为可记录时有意义。
	Usage dshUsage
	// Turn / Step 仅接受非负整数;nil 表示缺失、null、负数或类型不符。
	Turn, Step *int
	// SourceKind 是 message.source.kind;只有为 "model" 时才采信 source 的路由。
	SourceKind string
	// SourceProvider / SourceModel 取自 message.source,RequestProvider / RequestModel 取自 request;
	// 非字符串(含 null)视同缺失,保留空串。
	SourceProvider, SourceModel   string
	RequestProvider, RequestModel string
}

// dshPluginVerdict 是一条插件记录的判定结果。
type dshPluginVerdict int

const (
	// dshPluginIgnored:外层 ignorable 不为真、类型不符语法,或 usage 缺失/为 null——静默跳过,不告警。
	dshPluginIgnored dshPluginVerdict = iota
	// dshPluginIncomplete:usage 存在但 token 数据不完整——不记录并告警。
	dshPluginIncomplete
	// dshPluginReady:可记录。
	dshPluginReady
)

// dshPluginRoute 按字段独立回退解析插件记录的归属:
// provider 与 model 各自先取 message.source(仅当 kind 为 model 且值非空字符串),
// 取不到再取 request;两个字段都为空时 missing 为真(记录照常保留,由告警阶段提示)。
func dshPluginRoute(rec dshPluginRecord) (provider, model string, missing bool) {
	if rec.SourceKind == "model" {
		if rec.SourceProvider != "" {
			provider = rec.SourceProvider
		}
		if rec.SourceModel != "" {
			model = rec.SourceModel
		}
	}
	if provider == "" {
		provider = rec.RequestProvider
	}
	if model == "" {
		model = rec.RequestModel
	}
	return provider, model, provider == "" && model == ""
}

// parseDSHPluginEvent 按固定顺序判定一条插件记录:先校验外层 ignorable 与类型语法,
// 再确认 data 是对象且 usage 非 null,最后逐桶校验 token 数据完整性。
// turn / step / message / request 各自独立解析,任何一层类型不符都视同缺失,不影响 usage 的判定;
// 不复用主对话的 stream 回退——插件记录没有 stream,只看 data.usage。
func parseDSHPluginEvent(event dshEvent) (dshPluginRecord, dshPluginVerdict) {
	rec := dshPluginRecord{Type: event.Type, Seq: event.Seq, Time: event.Time}
	if !event.Ignorable || !dshPluginTypePattern.MatchString(event.Type) {
		return rec, dshPluginIgnored
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(event.Data, &fields); err != nil {
		// data 不是 JSON 对象:没有可用量,正常形态,静默跳过。
		return rec, dshPluginIgnored
	}
	usageRaw, ok := dshPluginRawField(fields, "usage")
	if !ok {
		return rec, dshPluginIgnored
	}
	var buckets map[string]json.RawMessage
	if err := json.Unmarshal(usageRaw, &buckets); err != nil {
		// usage 存在且非 null 但不是对象:token 数据不完整。
		return rec, dshPluginIncomplete
	}

	// 必填桶:缺失、null、类型不符或负数都算不完整。
	input, inputPresent, verdict := dshPluginTokenBucket(buckets, "inputTokens")
	if !inputPresent || verdict == dshPluginIncomplete {
		return rec, dshPluginIncomplete
	}
	output, outputPresent, verdict := dshPluginTokenBucket(buckets, "outputTokens")
	if !outputPresent || verdict == dshPluginIncomplete {
		return rec, dshPluginIncomplete
	}
	usage := dshUsage{InputTokens: input, OutputTokens: output}

	// 可选桶:缺失或 null 按 0;类型不符或负数算不完整,不能当成缺省放行。
	cacheRead, _, verdict := dshPluginTokenBucket(buckets, "cacheReadTokens")
	if verdict == dshPluginIncomplete {
		return rec, dshPluginIncomplete
	}
	usage.CacheReadTokens = cacheRead
	cacheWrite, _, verdict := dshPluginTokenBucket(buckets, "cacheWriteTokens")
	if verdict == dshPluginIncomplete {
		return rec, dshPluginIncomplete
	}
	usage.CacheWriteTokens = cacheWrite
	reasoning, _, verdict := dshPluginTokenBucket(buckets, "reasoningTokens")
	if verdict == dshPluginIncomplete {
		return rec, dshPluginIncomplete
	}
	usage.ReasoningTokens = reasoning
	total, totalPresent, verdict := dshPluginTokenBucket(buckets, "totalTokens")
	if verdict == dshPluginIncomplete {
		return rec, dshPluginIncomplete
	}
	if totalPresent {
		usage.TotalTokens = &total
	}
	// TotalTokens 为 nil 表示缺省,落库取四项之和(与主对话 dshUsageTotal 同口径)。

	rec.Turn = dshPluginNonNegInt(fields, "turn")
	rec.Step = dshPluginNonNegInt(fields, "step")
	if raw, ok := dshPluginRawField(fields, "message"); ok {
		var message struct {
			Source map[string]json.RawMessage `json:"source"`
		}
		if err := json.Unmarshal(raw, &message); err == nil && message.Source != nil {
			rec.SourceKind = dshPluginStringField(message.Source, "kind")
			rec.SourceProvider = dshPluginStringField(message.Source, "provider")
			rec.SourceModel = dshPluginStringField(message.Source, "model")
		}
	}
	if raw, ok := dshPluginRawField(fields, "request"); ok {
		var request map[string]json.RawMessage
		if err := json.Unmarshal(raw, &request); err == nil {
			rec.RequestProvider = dshPluginStringField(request, "provider")
			rec.RequestModel = dshPluginStringField(request, "model")
		}
	}

	rec.Usage = usage
	return rec, dshPluginReady
}

// dshPluginRawField 取对象里一个键的原始 JSON;键缺失或值为 null 时 ok=false。
func dshPluginRawField(fields map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	raw, ok := fields[key]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return nil, false
	}
	return raw, true
}

// dshPluginTokenBucket 解析 usage 里一个 token 桶。
// present=false 表示键缺失或为 null(必填桶由调用方判不完整,可选桶按缺省);
// verdict=dshPluginIncomplete 表示类型不符或负数。
func dshPluginTokenBucket(fields map[string]json.RawMessage, key string) (value int64, present bool, verdict dshPluginVerdict) {
	raw, ok := dshPluginRawField(fields, key)
	if !ok {
		return 0, false, dshPluginReady
	}
	if err := json.Unmarshal(raw, &value); err != nil || value < 0 {
		return 0, false, dshPluginIncomplete
	}
	return value, true, dshPluginReady
}

// dshPluginNonNegInt 解析一个仅接受非负整数的键;
// 缺失、null、负数或类型不符都返回 nil,不保留原值。
func dshPluginNonNegInt(fields map[string]json.RawMessage, key string) *int {
	raw, ok := dshPluginRawField(fields, key)
	if !ok {
		return nil
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil || value < 0 {
		return nil
	}
	return &value
}

// dshPluginStringField 解析一个字符串键;缺失、null 或类型不符返回空串。
func dshPluginStringField(fields map[string]json.RawMessage, key string) string {
	raw, ok := fields[key]
	if !ok {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

// dshSampleFingerprint 是主对话一条非零用量样本的副本比对指纹,
// 同时是集合的键:登记与查表都是 O(1)。token 字段是归一化后的值
// (可选桶缺失为 0,totalTokens 走 dshUsageTotal);路由是映射前原始值。
type dshSampleFingerprint struct {
	turn, step int
	input, output, cacheRead,
	cacheWrite, reasoning, total int64
	provider, model string
}

// dshPluginPending 是归约期间暂存的插件记录判定结果;
// 产行、全 0 过滤、副本判定与告警在后续阶段接管。
type dshPluginPending struct {
	rec     dshPluginRecord
	verdict dshPluginVerdict
	// provider / model 是 dshPluginRoute 的映射前原始值;routeMissing 表示
	// 两个字段都取不到,记录保留,由告警阶段提示。
	provider     string
	model        string
	routeMissing bool
}

// dshPluginNoteReason 是插件告警的原因枚举;归约备注与采集输出的
// 去重键、日志属性都用它,不同原因互不吞掉。
type dshPluginNoteReason string

const (
	// dshPluginNoteIncomplete:token 数据不完整,记录未入库。
	dshPluginNoteIncomplete dshPluginNoteReason = "usage-incomplete"
	// dshPluginNoteRouteMissing:provider 与 model 回退后都为空,
	// 记录已入库、归属留空。
	dshPluginNoteRouteMissing dshPluginNoteReason = "route-missing"
	// dshPluginNoteDuplicate:与主对话用量样本完全相同,判为副本未入库。
	// 级别是 Debug,逐条输出、不去重。
	dshPluginNoteDuplicate dshPluginNoteReason = "duplicate-of-main-sample"
)

// dshPluginNote 是归约带回的一条插件告警备注:Count 是本次归约中
// 该(记录类型,原因)的记录条数;副本备注逐条一条,Count 恒为 1。
type dshPluginNote struct {
	Type   string
	Reason dshPluginNoteReason
	Count  int
}

// dshPluginAggregatedNotes 把按记录类型聚合的告警计数转成备注切片,
// 类型按字典序排列,保证同一输入的备注顺序确定。
func dshPluginAggregatedNotes(counts map[string]int, reason dshPluginNoteReason) []dshPluginNote {
	if len(counts) == 0 {
		return nil
	}
	types := make([]string, 0, len(counts))
	for typ := range counts {
		types = append(types, typ)
	}
	sort.Strings(types)
	notes := make([]dshPluginNote, 0, len(types))
	for _, typ := range types {
		notes = append(notes, dshPluginNote{Type: typ, Reason: reason, Count: counts[typ]})
	}
	return notes
}

// dshTitleMaxWidth 是子会话回退标题的显示宽度上限（runewidth.StringWidth 口径，
// CJK 单字 2 列），与 AutoClaw 派生标题同口径。
const dshTitleMaxWidth = 100

// parseDSHDescriptorLabel 读取 subagent/descriptor 的 label：首次委派时父代理给出的
// 简短说明，dsh 用它在不回放父会话工具结果的前提下标识子会话。
// 缺失、类型不符或仅空白时返回空串。
func parseDSHDescriptorLabel(data json.RawMessage) string {
	var parsed struct {
		Label string `json:"label"`
	}
	if json.Unmarshal(data, &parsed) != nil {
		return ""
	}
	return dshSingleLineTitle(parsed.Label)
}

// dshDelegatedTaskText 识别一条委派任务消息并取出任务正文，返回空串表示不是委派任务。
// 只对带 parentSession 的会话调用。可接受的来源有两种：升级后的 agent-message（发送方
// 必须是本会话的父会话，正文前多一个 "Agent <name> sent a message: " 前缀块，按 dsh
// 迁移指引去掉第一个内容块），以及升级前的 user。任务正文只认紧随其后的第一个内容块
// 且必须是文本块：dsh 会在委派任务末尾追加结果投递引导文本块，越过非文本块去找文本
// 会在纯图片等任务上把引导文字当成标题。
func dshDelegatedTaskText(event dshEvent, parentSession string) string {
	var data struct {
		Source struct {
			Kind            string `json:"kind"`
			SenderSessionID string `json:"senderSessionId"`
		} `json:"source"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(event.Data, &data) != nil {
		return ""
	}
	start := 0
	switch {
	case data.Source.Kind == "agent-message" && parentSession != "" && data.Source.SenderSessionID == parentSession:
		start = 1
	case data.Source.Kind == "user":
	default:
		return ""
	}
	if start < len(data.Content) && data.Content[start].Type == "text" {
		return dshSingleLineTitle(data.Content[start].Text)
	}
	return ""
}

// dshSingleLineTitle 把标题文本折叠为单行并按显示宽度截断，不追加省略号；
// 空文本返回空串，由落库的空标题不覆盖语义保留库值。
func dshSingleLineTitle(text string) string {
	line := strings.Join(strings.Fields(text), " ")
	if line == "" {
		return ""
	}
	return truncateDisplayWidth(line, dshTitleMaxWidth)
}

func parseDSHRoute(data json.RawMessage, fallback dshSource) dshSource {
	var route dshSource
	if json.Unmarshal(data, &route) != nil {
		return fallback
	}
	if route.Provider == "" && route.Model == "" {
		return fallback
	}
	return route
}

func dshUsageNonzero(usage dshUsage) bool {
	if usage.TotalTokens != nil && *usage.TotalTokens != 0 {
		return true
	}
	return usage.InputTokens != 0 || usage.OutputTokens != 0 ||
		usage.CacheReadTokens != 0 || usage.CacheWriteTokens != 0 ||
		usage.ReasoningTokens != 0
}

func dshUsageTotal(usage dshUsage) int64 {
	if usage.TotalTokens != nil {
		return *usage.TotalTokens
	}
	return usage.InputTokens + usage.OutputTokens + usage.CacheReadTokens + usage.CacheWriteTokens
}

func dshMessageID(sessionID string, key dshSlotKey) string {
	return fmt.Sprintf("%s:%d:%d:%d", sessionID, key.Turn, key.Step, key.Attempt)
}

func dshMessageFromSlot(session model.Session, key dshSlotKey, slot *dshSlot) parsedMessage {
	return parsedMessage{
		FirstSeenTS:      slot.firstSeenTS,
		InputTokens:      slot.usage.InputTokens,
		OutputTokens:     slot.usage.OutputTokens,
		CacheReadTokens:  slot.usage.CacheReadTokens,
		CacheWriteTokens: slot.usage.CacheWriteTokens,
		ReasoningTokens:  slot.usage.ReasoningTokens,
		TotalTokens:      dshUsageTotal(slot.usage),
		Model:            slot.model,
		Provider:         slot.provider,
		SessionID:        session.ID,
		Directory:        session.Directory,
		Project:          session.Project,
		Turn:             key.Turn,
		Step:             key.Step,
		Attempt:          key.Attempt,
	}
}

// dshPluginMessageID 合成插件用量行的身份:<sessionID>:plugin:<type>:<seq>。
// type 是记录类型去掉 plugin: 前缀后的原样,seq 是记录在会话日志中的行号;
// plugin 语法的字符集不含冒号,与分段符不会混淆。
func dshPluginMessageID(sessionID, pluginType string, seq int64) string {
	return fmt.Sprintf("%s:plugin:%s:%d", sessionID, pluginType, seq)
}

// dshPluginMessageFromPending 把一条可记录的插件候选转成归约层消息:
// token 桶按主对话口径映射(total 缺省取四项之和),轮次与步号取非负整数值、
// 缺失或非法落 -1;时间取记录外层 time;归属路由是 dshPluginRoute 的映射前
// 原始值,落库构造时才做显示名映射。每条记录独立成行,Attempt 保持零值。
func dshPluginMessageFromPending(session model.Session, pending dshPluginPending) parsedMessage {
	turn, step := -1, -1
	if pending.rec.Turn != nil {
		turn = *pending.rec.Turn
	}
	if pending.rec.Step != nil {
		step = *pending.rec.Step
	}
	return parsedMessage{
		FirstSeenTS:      pending.rec.Time,
		InputTokens:      pending.rec.Usage.InputTokens,
		OutputTokens:     pending.rec.Usage.OutputTokens,
		CacheReadTokens:  pending.rec.Usage.CacheReadTokens,
		CacheWriteTokens: pending.rec.Usage.CacheWriteTokens,
		ReasoningTokens:  pending.rec.Usage.ReasoningTokens,
		TotalTokens:      dshUsageTotal(pending.rec.Usage),
		Model:            pending.model,
		Provider:         pending.provider,
		SessionID:        session.ID,
		Directory:        session.Directory,
		Project:          session.Project,
		Turn:             turn,
		Step:             step,
		PluginType:       strings.TrimPrefix(pending.rec.Type, "plugin:"),
		LogSeq:           pending.rec.Seq,
	}
}

// toModelMessage 在请求构造时把缓存中的 TS 转成 Date。
// 插件行用 <sessionID>:plugin:<type>:<seq> 身份,主对话行仍用 turn:step:attempt。
func toModelMessage(message parsedMessage) model.Message {
	id := dshMessageID(message.SessionID, dshSlotKey{message.Turn, message.Step, message.Attempt})
	if message.PluginType != "" {
		id = dshPluginMessageID(message.SessionID, message.PluginType, message.LogSeq)
	}
	return model.Message{
		ID:                id,
		SessionID:         message.SessionID,
		Client:            model.ClientDSH,
		Date:              tsMsToDate(message.FirstSeenTS),
		TS:                message.FirstSeenTS,
		Model:             message.Model,
		Provider:          dshProviderDisplay(message.Provider),
		Directory:         message.Directory,
		Project:           message.Project,
		InputTokens:       message.InputTokens,
		FreshInputTokens:  message.InputTokens,
		OutputTokens:      message.OutputTokens,
		CacheReadTokens:   message.CacheReadTokens,
		CacheCreateTokens: message.CacheWriteTokens,
		ReasoningTokens:   message.ReasoningTokens,
		TotalTokens:       message.TotalTokens,
	}
}

func toModelMessages(messages []parsedMessage) []model.Message {
	out := make([]model.Message, 0, len(messages))
	for _, message := range messages {
		out = append(out, toModelMessage(message))
	}
	return out
}

// toDSHObsolete 把归约层的撤销候选转成落库计划；Date 在此按进程时区现算。
func toDSHObsolete(items []parsedObsolete) []DSHObsoleteMessage {
	out := make([]DSHObsoleteMessage, 0, len(items))
	for _, item := range items {
		out = append(out, DSHObsoleteMessage{
			ID:        item.ID,
			SessionID: item.SessionID,
			TS:        item.TS,
			Date:      tsMsToDate(item.TS),
		})
	}
	return out
}

// dshProviderDisplayNames 是落库用的 provider 显示名；未登记的 provider 原样保留。
var dshProviderDisplayNames = map[string]string{
	"deepseek-account": "DeepSeek Account",
}

func dshProviderDisplay(provider string) string {
	if display, ok := dshProviderDisplayNames[provider]; ok {
		return display
	}
	return provider
}
