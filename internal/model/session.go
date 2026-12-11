// internal/model/session.go
package model

import (
	"regexp"
	"time"
)

const (
	ClientClaudeCode    = "Claude Code"
	ClientClaudeDesktop = "Claude Desktop"
	ClientOpenCode      = "OpenCode"
	ClientCodexCLI      = "Codex CLI"
	ClientCodexApp      = "Codex App"
	ClientWorkBuddy     = "WorkBuddy"
	ClientZCode         = "ZCode"
	ClientZhipuAutoClaw = "Zhipu-AutoClaw"
	// ClientMiMoCode 是 mimocode 数据源中 MiMo Code CLI 的正式 client 名。
	// 除严格 desktop-<hash> 标记外的全部会话（含 0.x CLI 版本、2.1.x 序列、
	// 空值与未知形态）统一归入，见 MiMoSessionClient。
	ClientMiMoCode = "MiMo Code"
	// ClientMiMoDesktop 是 mimocode 数据源中 Xiaomi MiMo Desktop 的正式
	// client 名：仅当 session.version 严格匹配 ^desktop-[0-9a-f]+$ 时归属
	// （MiMoSessionClient 单一判别来源）。
	ClientMiMoDesktop = "MiMo Desktop"
	// ClientDSH 是 DeepSeek Harness 的正式 client 名（配置 key 为 "dsh"）。
	// 落库时 messages.client/sessions.client 使用该显示名，不用配置 key。
	ClientDSH = "DeepSeek Harness"
	// Antigravity 三端共用配置 key "antigravity"，按会话数据根目录
	// （app_dir/cli_dir/ide_dir）分别归属 App/CLI/IDE 三个正式 client 落库。
	ClientAntigravityApp = "Antigravity App"
	ClientAntigravityCLI = "Antigravity CLI"
	ClientAntigravityIDE = "Antigravity IDE"
	ClientGeminiCLI      = "Gemini CLI"
)

// LegacyClientXiaomiMiMoCode 是 v0.1.10 及之前版本写入 messages/sessions 的
// mimocode 落库名。仅用于：db.migrateV4 存量迁移、旧版二进制回滚后继续写旧名
// 的兼容 trigger（BEFORE INSERT 改写为 ClientMiMoCode）、以及 ClientDisplayName
// 对异常残留旧数据的防御性渲染。它不代表任何当前正式 client。
const LegacyClientXiaomiMiMoCode = "Xiaomi MiMo / MiMo Code"

// mimoDesktopVersionRe 是 MiMo Desktop 会话 version 的严格匹配：desktop- 前缀
// + 十六进制 hash。这是当前唯一明确、可作为 MiMo Desktop 正式身份依据的
// 正向标记（Desktop 应用自报 InstallationVersion）；其余形态一律归
// ClientMiMoCode——包括 0.x CLI 语义版本、2.1.x 小版本序列、空值、未知形态
// 与非 hash 的 desktop-* 变体，provider/model 不参与判别。
var mimoDesktopVersionRe = regexp.MustCompile(`^desktop-[0-9a-f]+$`)

// MiMoSessionClient 按 session.version 判定会话归属的正式 client：
// 严格 desktop-<hash> → ClientMiMoDesktop，其余全部 → ClientMiMoCode。
// 未见过的新 version 形态在正式确认前统一归 ClientMiMoCode（默认规则），
// 不得凭推测扩分类；调用方可用日志观察未知形态，但不得改变本归属。
func MiMoSessionClient(version string) string {
	if mimoDesktopVersionRe.MatchString(version) {
		return ClientMiMoDesktop
	}
	return ClientMiMoCode
}

// ClientDisplayName 是防御性的历史兼容兜底：migrateV4 已把存量旧名改名、
// trigger 已把旧版二进制回写的旧名改写，正常数据落库即 ClientMiMoCode；
// 此映射仅防御异常残留（如迁移未完成的库被直接查询），不得作为主实现依赖。
// WorkBuddy expert 身份键（WorkBuddy Expert:<hex>）在渲染侧解码为可读名
// "WorkBuddy [<expert_id>]"；显示保留大小写，不得把显示文本重新解释为身份键
// （分组/合并恒用存储键，见 IsWorkBuddyFamilyClient）。
func ClientDisplayName(c string) string {
	if c == LegacyClientXiaomiMiMoCode {
		return ClientMiMoCode
	}
	if id, ok := ParseWorkBuddyExpertClientKey(c); ok {
		return "WorkBuddy [" + id + "]"
	}
	return c
}

const (
	RawClientClaudeCode     = "claude_code"
	RawClientClaudeDesktop  = "claude_desktop"
	RawClientOpenCode       = "opencode"
	RawClientCodexCLI       = "codex_cli"
	RawClientCodexApp       = "codex_app"
	RawClientWorkBuddy      = "workbuddy"
	RawClientZCode          = "zcode"
	RawClientZhipuAutoClaw  = "zhipu_autoclaw"
	RawClientMimoCode       = "mimocode"
	RawClientAntigravityApp = "antigravity_app"
	RawClientAntigravityCLI = "antigravity_cli"
	RawClientAntigravityIDE = "antigravity_ide"
	RawClientGeminiCLI      = "gemini_cli"
)

var RawClientToClient = map[string]string{
	RawClientClaudeCode:     ClientClaudeCode,
	RawClientClaudeDesktop:  ClientClaudeDesktop,
	RawClientOpenCode:       ClientOpenCode,
	RawClientCodexCLI:       ClientCodexCLI,
	RawClientCodexApp:       ClientCodexApp,
	RawClientWorkBuddy:      ClientWorkBuddy,
	RawClientZCode:          ClientZCode,
	RawClientZhipuAutoClaw:  ClientZhipuAutoClaw,
	RawClientMimoCode:       ClientMiMoCode,
	RawClientAntigravityApp: ClientAntigravityApp,
	RawClientAntigravityCLI: ClientAntigravityCLI,
	RawClientAntigravityIDE: ClientAntigravityIDE,
	RawClientGeminiCLI:      ClientGeminiCLI,
}

// ClientToDisplayNames 配置 key（cfg.Clients map key，如 "claude"）→ 显示名列表的映射。
//
// 为什么需要这张表：messages.client 字段存的是显示名（经 RawClientToClient 映射后，
// 如 "Claude Code"），而非配置 key。router backfill 等场景需要按 client 查 messages 时，
// 必须传入显示名才能命中。
//
// 为什么不能从 RawClientToClient 自动反推：raw client 名与配置 key 名不同
// （如 "claude_code" vs "claude"），且一对多（claude → Claude Code + Claude Desktop），
// 无法自动建立映射。新增 client 时必须同步更新以下四处：
//  1. ClientXxx 常量（如 ClientTraeCN）
//  2. RawClientXxx 常量（如 RawClientTraeCN）
//  3. RawClientToClient
//  4. ClientToDisplayNames（本表）
var ClientToDisplayNames = map[string][]string{
	"claude":    {ClientClaudeCode, ClientClaudeDesktop},
	"opencode":  {ClientOpenCode},
	"codex":     {ClientCodexCLI, ClientCodexApp},
	"workbuddy": {ClientWorkBuddy},
	"zcode":     {ClientZCode},
	"autoclaw":  {ClientZhipuAutoClaw},
	// mimocode 一个 key 覆盖 Xiaomi MiMo Desktop 与 MiMo Code CLI（两者共用同一
	// ~/.local/share/mimocode/mimocode.db）；会话按 session.version 经
	// MiMoSessionClient 判别归属 MiMo Code 或 MiMo Desktop（严格 desktop-<hash>
	// 才归 Desktop，其余默认 MiMo Code）。
	"mimocode": {ClientMiMoCode, ClientMiMoDesktop},
	"dsh":      {ClientDSH},
	// antigravity 一个 key 覆盖 App/CLI/IDE 三端；会话按所属数据根目录
	// （app_dir/cli_dir/ide_dir）归属对应正式 client 落库。
	"antigravity": {ClientAntigravityApp, ClientAntigravityCLI, ClientAntigravityIDE},
	"gemini":      {ClientGeminiCLI},
}

type Message struct {
	ID        string
	SessionID string
	// AgentParentID 是子代理会话的父会话 id：Codex 来自 rollout session_meta
	// 的 parent_thread_id，Claude 来自 subagents 下 agent transcript 行内的
	// sessionId（解析时路径兜底）。主会话为空。Codex 行用于归因的家族匹配；
	// 与 sessions.parent_id（fork/分页语义）相互独立，不可混用。
	AgentParentID     string
	Client            string
	Date              string
	TS                int64
	Model             string
	Provider          string
	RouterProvider    string
	RouterModel       string
	RouterName        string
	Directory         string
	Project           string
	InputTokens       int64
	FreshInputTokens  int64
	OutputTokens      int64
	CacheReadTokens   int64
	CacheCreateTokens int64
	ReasoningTokens   int64
	TotalTokens       int64
	// DurationMS 是该请求的估算时长（含等待首 token 的全程），0=未记录。
	// 会话日志估算口径（Claude 链式起终点 / Codex 边界状态机），落库前经
	// 过滤门（output 与时长双阈值）降噪。
	DurationMS int64
}

// sessions.title_source 的值域（Codex 会话标题来源优先级）。
// 空字符串（零值/历史行）：来源未知，等价于可被 index 覆盖的存量标题；
// native：state DB / rollout 解析得到的原始标题；
// index：Codex 标题索引（session_index.jsonl）命中的 App 标题，最高优先；
// fallback：子线程无任何来源标题时的稳定兜底，最低优先，不得覆盖非兜底标题。
const (
	TitleSourceNative   = "native"
	TitleSourceIndex    = "index"
	TitleSourceFallback = "fallback"
)

// Session 消息账本 V1 最终会话元数据（不含 token 列，token 由 messages 聚合）。
type Session struct {
	ID        string
	Client    string
	Directory string
	Project   string
	Title     string
	ParentID  string
	// AgentParentID 是子代理会话的父会话 id：Codex 来自 rollout session_meta
	// 的 parent_thread_id，Claude 来自 agent transcript 行内的 sessionId
	//（解析时路径兜底）；主会话为空；与 ParentID（fork/分页语义）相互独立。
	// sessions 表是该关系在归因侧的权威来源。Codex 路径即使子代理没有可入库
	// 消息，其会话行仍携带父关系（SessionRelations），多层家族父链不断裂；
	// Claude 仅在 agent transcript 存在可入库消息时产会话，无消息的子代理
	// 不写会话行。
	AgentParentID string
	FirstTS       int64
	LastTS        int64
	// TitleSource 见上方常量；仅 Codex 采集路径填写，其他 client 保持零值
	// （对应列默认 ''，落库语句不写该列）。
	TitleSource string
	// TitleIndexTS 是索引标题的 updated_at UnixNano（TitleSource=index 时有效，
	// 其余为零值）；采集路径与独立同步步骤都携带，驱动落库层的防倒退比较
	//（索引截断/重建回旧快照时严格大于才覆盖）。
	TitleIndexTS int64
}

// CodexTitleIndexRecord 是 Codex 标题索引（session_index.jsonl）单条有效记录
// 的最新值：标题原文与 updated_at 的 UnixNano。
type CodexTitleIndexRecord struct {
	Name              string
	UpdatedAtUnixNano int64
}

// AntigravityForkCopy links a metered request to the exact possible source ID.
// SourceClient is empty when only the historical ledger can supply the source.
type AntigravityForkCopy struct {
	Client        string
	SessionID     string
	MessageID     string
	SourceClient  string
	SourceSession string
	SourceMessage string
	Promoted      bool
}

const (
	AntigravityNativeUsageMarker     = ":native-usage:v1:"
	AntigravityNativeUsageTimeLayout = "20060102T150405.000000000Z"
)

// AntigravityUsageEvidence describes one candidate or metered request in the
// current transcript. Only native-derived IDs are eligible for replacement.
type AntigravityUsageEvidence struct {
	FirstLine       int
	StepIndex       int
	Epoch           int
	NativeID        string
	PromotedSource  string
	InheritedSource string
	Stable          bool
	AnchorEpoch     int
	AnchorFirst     time.Time
	AnchorBefore    time.Time
	InputDigest     string
	OutsideDate     bool
}

// AntigravityUsageAnchor identifies an empty response still present in the transcript.
type AntigravityUsageAnchor struct {
	CoveredAtLine int
	StepIndex     int
	Epoch         int
	First         time.Time
	Before        time.Time
	InputDigest   string
}
