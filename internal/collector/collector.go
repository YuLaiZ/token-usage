package collector

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// maxJSONLLineSize 是 JSONL 单行读取上限：上限内的行正常解析；超过的行按坏行
// 跳过（数据丢弃、继续读取）。上限只决定「解析」与「跳过」的分界与单行内存
// 峰值，不决定采集成败。codex 会话压缩（compacted）把整份 replacement_history
// 写成单行，实测达 16.6 MiB，故取 32 MiB 留约 2 倍余量。
const maxJSONLLineSize = 32 * 1024 * 1024

// errJSONLLineOversized 超限行计入坏行时的定位错误（与上限常量同源）。
var errJSONLLineOversized = fmt.Errorf("单行超过 %d MiB 上限，跳过该行", maxJSONLLineSize/(1024*1024))

func projectBase(directory string) string {
	if strings.TrimSpace(directory) == "" {
		return ""
	}
	normalized := strings.ReplaceAll(directory, `\`, "/")
	return filepath.Base(filepath.Clean(filepath.FromSlash(normalized)))
}

// ProjectBase 导出 projectBase 的跨平台 basename 语义：WorkBuddy 写事务在
// 历史目录兜底确定有效 directory 后按同一规则重算 project（非 playground）。
func ProjectBase(directory string) string { return projectBase(directory) }

type Collector interface {
	Name() string
	SyncSources() []string
	Collect(ctx context.Context, req CollectRequest, logger *slog.Logger) (CollectResult, error)
}

type RouterAdapter interface {
	Name() string
	Capabilities() RouterCapabilities
	SyncSource() string
	CollectLogs(ctx context.Context, req RouterCollectRequest, logger *slog.Logger) (RouterCollectResult, error)
}

// RouterCapabilities 声明路由中间件能提供的数据维度
// 调用方根据能力决定合并策略：Provider/Model 用于补充，Token 用于一致性校验
type RouterCapabilities struct {
	Provider     bool // 是否能提供准确的 provider 名称（如 CC-Switch 从 providers 表获取）
	Model        bool // 是否能提供路由后的真实 model 名
	InputTokens  bool // 是否能提供 input_tokens（用于与 JSONL 一致性校验）
	OutputTokens bool // 是否能提供 output_tokens
	CacheTokens  bool // 是否能提供 cache_read/cache_create_tokens
}

const (
	CollectSourceClient = "client"
	CollectSourceRouter = "router"

	SyncSourceZCodeModelUsage = "zcode_model_usage"
	SyncSourceOpenCodeMessage = "opencode_message"
	SyncSourceOpenCodeEvent   = "opencode_event"
	SyncSourceCodexState      = "codex_state"
	// SyncSourceCodexStateDBs 持久化「已被增量采集覆盖过的 Codex 状态库路径集合」：
	// cursor_value 恒为 0，cursor_id 存排序后的 JSON 路径数组（"[]" 表示已持久化
	// 的空集合，空字符串表示尚未记录）。集合之外的库被视为新发现并全量补扫一次。
	SyncSourceCodexStateDBs   = "codex_state_dbs"
	SyncSourceCCSwitchRouter  = "ccswitch_router"
	SyncSourceMimoCodeMessage = "mimocode_message"
)

// CollectRequest 统一采集请求，兼容 CLI 按日期、文件级、增量、路由等多种模式
type CollectRequest struct {
	Dates       []string
	ChangedFile string
	Incremental bool
	// ScanExistingJSONL 是 daemon startup catch-up 现存 JSONL 全扫的显式合同：
	// 递归扫描源目录现存 JSONL，不依赖索引 DB。唯一置 true 的生产点是 daemon
	// catch-up 请求（claude/workbuddy/autoclaw/codex rollout）；CLI collect / retry /
	// collect all / ChangedFile / SQLite poller 等其余入口一律不带。claude/workbuddy/
	// autoclaw collector 自身不读该标志（行为仍由 ChangedFile/Dates 决定）。
	ScanExistingJSONL bool
	Source            string
	Cursors           map[string]model.SyncCursor
	// SkipGate 是 startup catch-up 路径注入的跳过门判定回调：返回 true 表示该文件
	// 的门记录与读前快照完全一致（文件未变、上次完整采集），collector 须跳过读取
	// （不 Open 内容、不解析、不产出消息）。nil = 无门（所有非 catch-up 入口的
	// 现状行为，恒全读）。判定为纯函数：输入门记录预取快照与读前文件证据快照。
	SkipGate FileSkipGate
	// SyncTitles 是 Codex 标题的纯同步请求（daemon 索引周期轮询器产出）：不调用
	// collector，把 session_index.jsonl 命中的标题同步进 sessions，并为存量空标题
	// 子线程回填稳定兜底（读 state DB 的 thread_source 判定，不读增量游标与
	// rollout）。App 改名可能只写索引（state DB 与 rollout 均不变），该请求独立
	// 覆盖此场景。仅 client="codex" 时生效；engine 侧其他采集轮对 codex 的标题
	// 同步挂在常规采集之后，不依赖本标志。
	SyncTitles bool
}

// FileSkipGate 判定文件是否可跳过（startup 跳过门命中回调）。
type FileSkipGate func(path string, before model.FileSnapshot) bool

// skipGateHit 报告文件是否被门命中（无门时恒 false；命中时调用方记录 Skipped
// 状态并跳过该文件的全部读取）。
func skipGateHit(gate FileSkipGate, path string, before model.FileSnapshot) bool {
	return gate != nil && gate(path, before)
}

// CollectResult 采集结果，包含消息、会话与下次增量同步游标
type CollectResult struct {
	Messages []model.Message
	Sessions []model.Session
	// AntigravityForkCopies are verified source candidates reconciled in the write transaction.
	AntigravityForkCopies   []model.AntigravityForkCopy
	AntigravityUsage        map[string]model.AntigravityUsageEvidence
	AntigravityUsageAnchors map[string][]model.AntigravityUsageAnchor
	// hasUsage 报告该文件完整解析后是否存在带非零 token 的 assistant 消息，
	// 与按日期过滤无关。仅 collector 内部用于同一会话多副本的元数据来源裁决：
	// 日期采集不能因为过滤后的消息为空而改选其他副本。
	hasUsage bool
	// sessionSkeleton 是完整文件解析出的会话行骨架（与请求日期无关）。仅
	// collector 内部用于 Cowork 组裁决：选中的元数据来源在当日没有消息、但同组
	// 其他副本有消息待入库时，用骨架生成会话行，避免空库首次按日期采集只写
	// 消息、不写会话行。普通文件路径不使用（Sessions 仍按日期过滤后的消息产出）。
	sessionSkeleton *model.Session
	// SessionRelations 只携带「会话关系」的最小元数据（ID/Client/AgentParentID），
	// 供无消息中间层代理补父链：engine 用专用写入仅更新 sessions.agent_parent_id，
	// 不触碰 directory/project/parent_id/title 等完整元数据。与 Sessions 分开的
	// 目的：避免按日期采集或历史空数据把日期外的会话完整元数据覆盖掉。
	SessionRelations []model.Session
	// SessionMetaUpdates 是门命中（文件未变）时只更新已存在会话行元数据的通道
	// （Claude Cowork）：UPDATE-only，不建行、不读 transcript、不动 token/时间列。
	// 与 Sessions（走 UpsertSessionMeta，可建行）区分；engine 在写事务内、
	// UpsertSessionMeta 之后调用 db.UpdateSessionMetaIfExists。
	SessionMetaUpdates []model.Session
	NextCursors        map[string]model.SyncCursor
	// PartialErr 表示部分源文件读取失败，但 Messages/Sessions 中的成功部分仍应事务落库。
	// engine 在落库后记录该错误并令本次请求返回失败，避免“丢弃好数据”和“静默成功”二选一。
	PartialErr error
	// FileStatuses 逐文件采集状态（JSONL 类 collector 填充），供 startup 跳过门
	// 判定「该文件本次采集是否完整、文件证据是否稳定」。SQLite 型 collector 不填充。
	FileStatuses []FileScanStatus
	// WorkBuddyPlans 携带 WorkBuddy 会话的目标归属计划（仅 workbuddy collector
	// 填充；无日期全量请求含全部有效元数据会话，含没有本轮消息的仅历史会话，
	// 供 engine 在写事务内做家族重归属、project 校正与标题刷新）。暂缓会话
	// （元数据未命中/无效、文件级读取失败）不产出计划；Messages/Sessions 已按
	// 计划填好目标值。
	WorkBuddyPlans []WorkBuddySessionPlan
	// WorkBuddyExcluded 记录「源库元数据存在但无效、且未产出计划」的会话与
	// 原因（仅 workbuddy collector 填充）。engine 在完整无日期复核时核对它们
	// 是否已有用量库历史行：有则本轮复核不完整，不得报告成功或清除历史错误。
	WorkBuddyExcluded []WorkBuddyExcludedSession
	// DSHObsolete 是 DSH 的零值撤销计划（仅 dsh collector 填充）。
	// engine 在写事务内先按它删除历史行，再 UPSERT 本轮消息。
	DSHObsolete []DSHObsoleteMessage
	// DSHCompactions 按消息 ID 提供压缩摘要的归属候选，供写事务与已入库归属比较。
	DSHCompactions map[string]DSHCompaction
}

type DSHCompaction struct {
	Session   model.Session
	Inherited bool
}

// DSHObsoleteMessage 是 DSH 零值撤销计划的一条：某 key 曾有非零样本，
// 最终样本为明确的 0，应删除该行。
type DSHObsoleteMessage struct {
	ID        string
	SessionID string
	TS        int64
	Date      string
}

// WorkBuddySessionPlan 是单个 WorkBuddy 会话本轮的目标归属计划：由源库元数据
// 单次快照判定（is_playground 决定 project、expert_id 决定 client、助理识别
// 决定标题），engine 的 WorkBuddy 写事务按它对会话全部家族历史行收敛。
type WorkBuddySessionPlan struct {
	SessionID string
	// Client 是目标存储 client：普通 "WorkBuddy" 或 "WorkBuddy Expert:<hex>"。
	Client string
	// Playground 报告会话的 is_playground 判定：true 时 project 恒为空串；
	// false 时 project 由有效会话目录决定（Directory 为空时 engine 按历史
	// session 行兜底目录后重算，不以空目录清空分类）。
	Playground bool
	// Project 是目标 project：is_playground=1 为空串，否则 projectBase(有效会话目录)。
	// 与 Directory 同源自洽；engine 侧目录兜底后按同一规则重算。
	Project string
	// Directory 是目标 directory：源库非空 cwd 优先，为空时取 JSONL 按物理
	// 顺序首条非空 cwd；仅历史刷新且源库 cwd 为空时保持空（engine 保留已有
	// session.directory 兜底）。
	Directory string
	// Title 是目标标题：助理固定标题优先，否则 custom_title 优先 title；可为空
	//（空标题按 sessions UPSERT 语义保留已有非空标题）。
	Title string
	// HasJSONL 报告本轮是否有 JSONL 文件触达该会话。历史 directory/project
	// 兜底只用于无 JSONL 的仅历史刷新；有 JSONL 时目录来源只有源库 cwd 与
	// 文件首条非空 cwd，两者皆空则 directory/project 允许为空（engine 不做
	// 历史兜底，也不与 collector 产出的 session 行冲突）。
	HasJSONL bool
	// AgentParentID 是子代理会话的父会话 id（WorkBuddy 取 subagents 目录的父
	// 目录名）；主会话为空。engine 的家族合并按它写回 messages/sessions 的
	// agent_parent_id，历史行删后重写时不丢失父关系；与 sessions.parent_id
	// （fork/分页语义）相互独立。
	AgentParentID string
	// FirstTS/LastTS 是本轮 JSONL 触达的时间区间；仅历史会话（无 JSONL 数据）
	// 均为 0，engine 合并时只消费家族历史行的时间区间。
	FirstTS int64
	LastTS  int64
}

// WorkBuddyExcludedSession 是被排除出计划的会话及其原因（元数据存在但无效，
// 例如 is_playground 取值非法；源库未登记或已删除的会话不在其列）。
type WorkBuddyExcludedSession struct {
	SessionID string
	Reason    error
}

// FileScanStatus 单文件采集状态：startup 跳过门推进判定的逐文件证据。
// collector 填充 Path/BadLines/FirstBad*/TrailingNewline/Err（parse 层证据），
// Before/After 快照由 Collect 层在读前读后各取一次（fsident）。
type FileScanStatus struct {
	Path string
	// Skipped 表示该文件被注入的跳过门命中（未读内容、未解析、未产出消息）。
	// 此时 Before 为命中判定所用的读前快照，After/BadLines/TrailingNewline 无意义。
	Skipped bool
	// Before/After 读前与读后文件证据快照；两者一致（且 Identity 有效）才允许推进门。
	Before model.FileSnapshot
	After  model.FileSnapshot
	// BadLines 行级数据异常计数：本应是合法记录、因字段异常/解析失败被丢弃的行
	// （Unmarshal 失败、content 未知形态、timestamp 非法等）。结构性过滤
	// （非 assistant、无 usage、user 字符串形态等设计内不产出的行）不计入。
	BadLines     int
	FirstBadLine int
	FirstBadErr  error
	// TrailingNewline 文件最后一行是否以 \n 终结；false 表示尾行可能仍在写，
	// 即使恰好可解析也不得推进门（下次整读自愈）。压缩形态（*.jsonl.zst）该
	// 字段表示 zstd 帧完整解码至 EOF（帧完整性），压缩产物不存在「仍在写」的
	// 尾行语义，解码失败走文件级 Err 路径。
	TrailingNewline bool
	// TruncatedTail 表示压缩日志的末尾帧结构不完整（写入中断），本次只解析了
	// 完整帧；该文件不得视为 fully parsed，也不得推进跳过门。
	TruncatedTail bool
	// OversizedLines 是被单行上限跳过的行数；有跳过即不完整，不写缓存。
	OversizedLines int
	// Err 文件级失败（打开/读取终止性错误）：该文件本次无完整产出，不推进门。
	Err error
}

// FullyParsed 报告该文件本次采集产出是否完整：无文件级错误、无坏行且尾行
// 以换行终结（压缩形态下 TrailingNewline 语义为 zstd 帧完整解码，见字段注释）。
// 被门跳过的文件本次没有读取，不视为 fully parsed。
func (s FileScanStatus) FullyParsed() bool {
	return !s.Skipped && s.Err == nil && s.BadLines == 0 && s.OversizedLines == 0 && s.TrailingNewline && !s.TruncatedTail
}

// parseFileOutcome 是 parse 层单文件行级解析结果的内部载体（FileScanStatus 的
// 解析层子集，供 parse 函数与 Collect 层组装之间传递）。
type parseFileOutcome struct {
	badLines        int
	firstBadLine    int
	firstBadErr     error
	trailingNewline bool
}

// addBad 记录一行数据异常（保持首个坏行的行号与错误作定位线索）。
func (o *parseFileOutcome) addBad(line int, err error) {
	if o.badLines == 0 {
		o.firstBadLine = line
		o.firstBadErr = err
	}
	o.badLines++
}

// fillStatus 把解析层结果写入 FileScanStatus 的对应字段。
func (o parseFileOutcome) fillStatus(st *FileScanStatus) {
	st.BadLines = o.badLines
	st.FirstBadLine = o.firstBadLine
	st.FirstBadErr = o.firstBadErr
	st.TrailingNewline = o.trailingNewline
}

// tailHasNewline 报告 size 字节的文件最后一个字节是否为 '\n'。
// size<=0 视为 true（空文件没有未完成的尾行）；读取失败按 false 处理
// （不确定一律倒向「不推进门」）。调用方须在行迭代器读完后调用。
func tailHasNewline(f *os.File, size int64) bool {
	if size <= 0 {
		return true
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], size-1); err != nil {
		return false
	}
	return b[0] == '\n'
}

// RouterCollectRequest 路由中间件采集请求
type RouterCollectRequest struct {
	Dates       []string
	Incremental bool
	Cursor      model.SyncCursor
}

// RouterCollectResult 路由中间件采集结果，包含日志与下次增量同步游标
type RouterCollectResult struct {
	Logs       []model.RouterLog
	NextCursor model.SyncCursor
}
