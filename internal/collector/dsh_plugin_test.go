package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// TestPluginEventDecodesOuterIgnorable 验证会话日志解码器读取外层 ignorable 标记:
// 插件记录的真实形态在外层写 "ignorable":true,解码后必须能在事件上看到。
func TestPluginEventDecodesOuterIgnorable(t *testing.T) {
	content := dshHeaderJSONCwd(4, "session-plugin-ignorable", "/tmp/plugin") +
		`{"type":"plugin:dsh-quip/quip","seq":1,"time":1000,"ignorable":true,"data":{}}` + "\n"
	home := writeDSHHome(t, "session-plugin-ignorable", "/tmp/plugin", content, dshFixtureOpts{})
	path := filepath.Join(home, "sessions", dshProjectKey("/tmp/plugin"), "session-plugin-ignorable", "session.v4.jsonl")
	decoded, err := decodeDSHSession(context.Background(), path, dshCompressionNone)
	if err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("events = %d, want 2 (header + plugin record)", len(decoded.Events))
	}
	if decoded.Events[1].Type != "plugin:dsh-quip/quip" {
		t.Fatalf("second event type = %q", decoded.Events[1].Type)
	}
	if !decoded.Events[1].Ignorable {
		t.Fatalf("outer ignorable must decode to true, got %+v", decoded.Events[1])
	}
}

// TestPluginEventsCountAsUsageSlots 验证只有插件用量记录的会话不会在入口被跳过:
// 入口计数必须把 plugin: 开头的事件也算作可能的用量来源。
func TestPluginEventsCountAsUsageSlots(t *testing.T) {
	events := []dshEvent{
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1000,
			`{"usage":{"inputTokens":10,"outputTokens":1,"totalTokens":11}}`),
	}
	if got := countDSHUsageEvents(events); got == 0 {
		t.Fatalf("countDSHUsageEvents = 0, plugin records with usage must count")
	}
}

// TestPluginEventWithoutOuterIgnorableIsSkipped 验证外层 ignorable 不为真、
// 或类型不符插件语法的事件都被忽略:不产生任何消息、会话或撤销记录。
// 对照分支证明忽略不是一概丢弃:同形态补上外层 ignorable 且类型合法后,事件确实进入解析判定。
func TestPluginEventWithoutOuterIgnorableIsSkipped(t *testing.T) {
	usage := `{"inputTokens":10,"outputTokens":1,"totalTokens":11}`
	decoded := dshTestDecoded(
		// 外层 ignorable 缺失。
		dshTestEvent(t, "plugin:dsh-quip/quip", 1, 1000, `{"usage":`+usage+`}`),
		// 类型含大写,不符插件语法。
		dshTestEvent(t, "plugin:Upper/Name", 2, 2000, `{"usage":`+usage+`}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 0 || len(result.Sessions) != 0 || len(result.Obsolete) != 0 {
		t.Fatalf("unignorable or malformed plugin events must produce nothing, got %+v", result)
	}
	// 正向对照:同一记录补上外层 ignorable 且类型合法后,解码器识别出标记,
	// 解析判定为可记录;上面的忽略形态则判为静默忽略。
	recognized := dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 3000, `{"usage":`+usage+`}`)
	if !recognized.Ignorable {
		t.Fatalf("plugin event with outer ignorable must decode to true")
	}
	if _, verdict := parseDSHPluginEvent(recognized); verdict != dshPluginReady {
		t.Fatalf("valid plugin record verdict = %v, want ready", verdict)
	}
	if _, verdict := parseDSHPluginEvent(dshTestEvent(t, "plugin:dsh-quip/quip", 1, 1000, `{"usage":`+usage+`}`)); verdict != dshPluginIgnored {
		t.Fatalf("missing ignorable verdict = %v, want ignored", verdict)
	}
	if _, verdict := parseDSHPluginEvent(dshTestEvent(t, "plugin:Upper/Name", 2, 2000, `{"usage":`+usage+`}`)); verdict != dshPluginIgnored {
		t.Fatalf("uppercase type verdict = %v, want ignored", verdict)
	}
	// 外层写 "ignorable":false 的事件同样被忽略。
	var explicitFalse dshEvent
	if err := json.Unmarshal([]byte(`{"type":"plugin:dsh-quip/quip","seq":4,"time":4000,"ignorable":false,"data":{"usage":`+usage+`}}`), &explicitFalse); err != nil {
		t.Fatalf("decode explicit-false event: %v", err)
	}
	if explicitFalse.Ignorable {
		t.Fatalf("outer ignorable must decode to false")
	}
	if _, verdict := parseDSHPluginEvent(explicitFalse); verdict != dshPluginIgnored {
		t.Fatalf("explicit-false verdict = %v, want ignored", verdict)
	}
}

// TestPluginUsageRecordParsesQuipShape 验证典型插件模型生成记录的解析:
// usage 各桶按主对话同口径读出,轮次/步号与路由字段各自独立解出。
func TestPluginUsageRecordParsesQuipShape(t *testing.T) {
	data := `{"turn":4,"step":2,` +
		`"usage":{"inputTokens":1234,"outputTokens":567,"cacheReadTokens":89,"cacheWriteTokens":12,"reasoningTokens":30,"totalTokens":1932},` +
		`"message":{"id":"msg_1","role":"assistant","source":{"kind":"model","provider":"deepseek-account","model":"deepseek-v3.2"}},` +
		`"request":{"provider":"deepseek-account","model":"deepseek-v3.2","header":{"tools":[]}}}`
	rec, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 7, 1700000000000, data))
	if verdict != dshPluginReady {
		t.Fatalf("verdict = %v, want ready", verdict)
	}
	usage := rec.Usage
	if usage.InputTokens != 1234 || usage.OutputTokens != 567 ||
		usage.CacheReadTokens != 89 || usage.CacheWriteTokens != 12 || usage.ReasoningTokens != 30 {
		t.Fatalf("usage buckets = %+v", usage)
	}
	if usage.TotalTokens == nil || *usage.TotalTokens != 1932 {
		t.Fatalf("totalTokens = %+v, want 1932", usage.TotalTokens)
	}
	if rec.Turn == nil || *rec.Turn != 4 || rec.Step == nil || *rec.Step != 2 {
		t.Fatalf("turn/step = %v/%v, want 4/2", rec.Turn, rec.Step)
	}
	if rec.SourceKind != "model" || rec.SourceProvider != "deepseek-account" || rec.SourceModel != "deepseek-v3.2" {
		t.Fatalf("source route = %q/%q/%q", rec.SourceKind, rec.SourceProvider, rec.SourceModel)
	}
	if rec.RequestProvider != "deepseek-account" || rec.RequestModel != "deepseek-v3.2" {
		t.Fatalf("request route = %q/%q", rec.RequestProvider, rec.RequestModel)
	}
	if rec.Type != "plugin:dsh-quip/quip" || rec.Seq != 7 || rec.Time != 1700000000000 {
		t.Fatalf("identity = %q/%d/%d", rec.Type, rec.Seq, rec.Time)
	}
}

// TestPluginRecordWithoutUsageOrNullIsIgnored 验证 usage 缺失或为 null 的记录
// 属于正常形态(未调通,或记录本就不带用量):静默忽略。
func TestPluginRecordWithoutUsageOrNullIsIgnored(t *testing.T) {
	// usage 为 null(无可用 provider 的失败调用形态)。
	_, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1000,
		`{"turn":1,"step":1,"usage":null,"message":{"source":{"kind":"tool","provider":"no-provider","model":""}}}`))
	if verdict != dshPluginIgnored {
		t.Fatalf("null usage verdict = %v, want ignored", verdict)
	}
	// data 里没有 usage 键。
	_, verdict = parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000, `{"turn":1,"step":1}`))
	if verdict != dshPluginIgnored {
		t.Fatalf("missing usage verdict = %v, want ignored", verdict)
	}
}

// TestPluginRecordIncompleteTokenDataIsFlagged 验证 token 数据不完整的判定:
// 必填桶缺失、类型不符、负数,可选桶与 totalTokens 的非法值都不能当成缺省放行。
func TestPluginRecordIncompleteTokenDataIsFlagged(t *testing.T) {
	cases := []struct{ name, usage string }{
		{"missing required output", `{"inputTokens":10}`},
		{"empty usage object", `{}`},
		{"required bucket string", `{"inputTokens":"10","outputTokens":5}`},
		{"required bucket negative", `{"inputTokens":-1,"outputTokens":5}`},
		{"required bucket float", `{"inputTokens":12.0,"outputTokens":5}`},
		{"required output null", `{"inputTokens":10,"outputTokens":null}`},
		{"optional bucket string", `{"inputTokens":10,"outputTokens":5,"cacheReadTokens":"7"}`},
		{"optional bucket negative", `{"inputTokens":10,"outputTokens":5,"reasoningTokens":-2}`},
		{"optional bucket float", `{"inputTokens":10,"outputTokens":5,"cacheWriteTokens":12.5}`},
		{"total negative", `{"inputTokens":10,"outputTokens":5,"totalTokens":-3}`},
		{"total float", `{"inputTokens":10,"outputTokens":5,"totalTokens":15.0}`},
	}
	for _, tc := range cases {
		_, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1000, `{"usage":`+tc.usage+`}`))
		if verdict != dshPluginIncomplete {
			t.Fatalf("%s: verdict = %v, want incomplete", tc.name, verdict)
		}
	}
}

// TestPluginRecordOptionalBucketDefaults 验证缺省口径:
// 可选桶缺失按 0,totalTokens 缺失取四项之和;有值时照取。
func TestPluginRecordOptionalBucketDefaults(t *testing.T) {
	rec, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1000,
		`{"usage":{"inputTokens":10,"outputTokens":5}}`))
	if verdict != dshPluginReady {
		t.Fatalf("minimal usage verdict = %v, want ready", verdict)
	}
	if rec.Usage.CacheReadTokens != 0 || rec.Usage.CacheWriteTokens != 0 || rec.Usage.ReasoningTokens != 0 {
		t.Fatalf("optional buckets = %+v, want zero", rec.Usage)
	}
	if rec.Usage.TotalTokens != nil {
		t.Fatalf("totalTokens = %v, want nil (derived from sum)", *rec.Usage.TotalTokens)
	}
	if got := dshUsageTotal(rec.Usage); got != 15 {
		t.Fatalf("derived total = %d, want 15", got)
	}

	rec, verdict = parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
		`{"usage":{"inputTokens":10,"outputTokens":5,"cacheReadTokens":9000,"totalTokens":9015}}`))
	if verdict != dshPluginReady {
		t.Fatalf("explicit usage verdict = %v, want ready", verdict)
	}
	if rec.Usage.CacheReadTokens != 9000 {
		t.Fatalf("cacheRead = %d, want 9000", rec.Usage.CacheReadTokens)
	}
	if rec.Usage.TotalTokens == nil || *rec.Usage.TotalTokens != 9015 {
		t.Fatalf("totalTokens = %v, want 9015", rec.Usage.TotalTokens)
	}
}

// TestPluginPurgedPlaceholderIsIgnored 验证清理占位记录(data 为空对象,无 usage)
// 被静默忽略:这是清理流程的正常形态。
func TestPluginPurgedPlaceholderIsIgnored(t *testing.T) {
	_, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/purged", 9, 1000, `{}`))
	if verdict != dshPluginIgnored {
		t.Fatalf("purged placeholder verdict = %v, want ignored", verdict)
	}
}

// TestPluginTranslatorRecordIsIgnored 验证翻译类记录(data 无 usage 键)
// 被静默忽略:这类记录本来就不带用量。
func TestPluginTranslatorRecordIsIgnored(t *testing.T) {
	_, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:translator/request", 5, 1000,
		`{"requestId":"r-1","direction":"outbound"}`))
	if verdict != dshPluginIgnored {
		t.Fatalf("translator record verdict = %v, want ignored", verdict)
	}
}

// TestPluginUsageNonObjectIsIncomplete 验证 usage 不是 JSON 对象时判定为不完整:
// 数组、字符串、数字、布尔都算 token 数据不完整,不是可忽略的正常形态。
func TestPluginUsageNonObjectIsIncomplete(t *testing.T) {
	for _, usage := range []string{`[]`, `"n/a"`, `0`, `true`} {
		_, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1000, `{"usage":`+usage+`}`))
		if verdict != dshPluginIncomplete {
			t.Fatalf("usage %s: verdict = %v, want incomplete", usage, verdict)
		}
	}
}

// TestPluginNullBucketsFollowMissingRule 验证 null 的口径:
// 必填桶为 null 视同缺失(不完整);可选桶与 totalTokens 为 null 按缺省放行。
func TestPluginNullBucketsFollowMissingRule(t *testing.T) {
	for _, usage := range []string{
		`{"inputTokens":null,"outputTokens":5}`,
		`{"inputTokens":10,"outputTokens":null}`,
	} {
		_, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1000, `{"usage":`+usage+`}`))
		if verdict != dshPluginIncomplete {
			t.Fatalf("required bucket null (%s): verdict = %v, want incomplete", usage, verdict)
		}
	}
	rec, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
		`{"usage":{"inputTokens":10,"outputTokens":5,"cacheReadTokens":null,"cacheWriteTokens":null,"reasoningTokens":null,"totalTokens":null}}`))
	if verdict != dshPluginReady {
		t.Fatalf("optional buckets null verdict = %v, want ready", verdict)
	}
	if rec.Usage.CacheReadTokens != 0 || rec.Usage.CacheWriteTokens != 0 || rec.Usage.ReasoningTokens != 0 {
		t.Fatalf("optional buckets = %+v, want zero", rec.Usage)
	}
	if rec.Usage.TotalTokens != nil {
		t.Fatalf("totalTokens = %v, want nil (derived from sum)", *rec.Usage.TotalTokens)
	}
	if got := dshUsageTotal(rec.Usage); got != 15 {
		t.Fatalf("derived total = %d, want 15", got)
	}
}

// TestPluginMismatchedKeyTypesDoNotAffectUsage 验证逐键独立解析:
// message 是字符串、turn 是字符串、request 是数组时,这些键视同缺失,
// usage 照常按完整性判定,不受相邻键类型错配牵连。
func TestPluginMismatchedKeyTypesDoNotAffectUsage(t *testing.T) {
	data := `{"turn":"3","message":"fallback text","request":[1,2],` +
		`"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15}}`
	rec, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 3000, data))
	if verdict != dshPluginReady {
		t.Fatalf("verdict = %v, want ready (usage must be judged independently)", verdict)
	}
	if rec.Turn != nil || rec.Step != nil {
		t.Fatalf("turn/step = %v/%v, want nil (string type treated as missing)", rec.Turn, rec.Step)
	}
	if rec.SourceKind != "" || rec.SourceProvider != "" || rec.SourceModel != "" {
		t.Fatalf("source = %q/%q/%q, want empty (message is a string)", rec.SourceKind, rec.SourceProvider, rec.SourceModel)
	}
	if rec.RequestProvider != "" || rec.RequestModel != "" {
		t.Fatalf("request = %q/%q, want empty (request is an array)", rec.RequestProvider, rec.RequestModel)
	}
	// 路由层:message 与 request 都视同缺失 → 两个字段都为空,标记缺失。
	provider, model, missing := dshPluginRoute(rec)
	if provider != "" || model != "" || !missing {
		t.Fatalf("route = %q/%q missing=%v, want empty route reported missing", provider, model, missing)
	}
}

// TestPluginFallbackPhraseRoutesFromRequest 验证兜底句的归属:
// 文本不是模型生成(source.kind 非 model)但带着失败调用的真实用量时,
// provider 与 model 都从 request 取,记录不缺失归属。
func TestPluginFallbackPhraseRoutesFromRequest(t *testing.T) {
	data := `{"turn":2,"step":1,` +
		`"usage":{"inputTokens":88,"outputTokens":9,"totalTokens":97},` +
		`"message":{"id":"m","role":"assistant","text":"retry later","source":{"kind":"tool","provider":"dsh-quip","model":"fallback"}},` +
		`"request":{"provider":"deepseek-account","model":"deepseek-v3.2"}}`
	rec, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 4, 4000, data))
	if verdict != dshPluginReady {
		t.Fatalf("verdict = %v, want ready", verdict)
	}
	provider, model, missing := dshPluginRoute(rec)
	if missing {
		t.Fatalf("route must come from request, got missing")
	}
	if provider != "deepseek-account" || model != "deepseek-v3.2" {
		t.Fatalf("route = %q/%q, want request values", provider, model)
	}
}

// TestPluginUnattributableRecordReportsMissing 验证完全取不到路由的记录:
// provider 与 model 都为空且标记缺失;用量非零,记录本身不因此被丢弃
// (告警在告警阶段输出,这里只验证路由结果与 missing 标记)。
func TestPluginUnattributableRecordReportsMissing(t *testing.T) {
	data := `{"usage":{"inputTokens":5,"outputTokens":1,"totalTokens":6},` +
		`"message":{"source":{"kind":"tool","provider":null,"model":null}},` +
		`"request":{"provider":null,"model":null}}`
	rec, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 6, 6000, data))
	if verdict != dshPluginReady {
		t.Fatalf("verdict = %v, want ready (nonzero usage must be kept)", verdict)
	}
	provider, model, missing := dshPluginRoute(rec)
	if provider != "" || model != "" {
		t.Fatalf("route = %q/%q, want empty", provider, model)
	}
	if !missing {
		t.Fatalf("missing flag = false, want true")
	}
}

// TestPluginProviderDisplayNameGuard 验证 provider 显示名映射被插件行复用:
// 路由解析出 deepseek-account 后,落库显示名与主对话走同一映射(DeepSeek Account)。
// 产行在后续阶段接入 toModelMessage 时自然生效,这里先守护映射本身。
func TestPluginProviderDisplayNameGuard(t *testing.T) {
	data := `{"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15},` +
		`"message":{"source":{"kind":"model","provider":"deepseek-account","model":"deepseek-flash"}},` +
		`"request":{"provider":"deepseek-account","model":"deepseek-flash"}}`
	rec, verdict := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 8, 8000, data))
	if verdict != dshPluginReady {
		t.Fatalf("verdict = %v, want ready", verdict)
	}
	provider, _, missing := dshPluginRoute(rec)
	if missing || provider != "deepseek-account" {
		t.Fatalf("route provider = %q (missing=%v), want deepseek-account", provider, missing)
	}
	if got := dshProviderDisplay(provider); got != "DeepSeek Account" {
		t.Fatalf("display = %q, want DeepSeek Account", got)
	}
}

// TestPluginRoutePerFieldFallback 验证 provider 与 model 各自独立回退:
// 先取 message.source(仅当 kind 为 model 且值非空),取不到再取 request。
func TestPluginRoutePerFieldFallback(t *testing.T) {
	// (a) source 只有 model、request 有 provider:两字段各自补齐。
	rec, _ := parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1000,
		`{"usage":{"inputTokens":1,"outputTokens":1},`+
			`"message":{"source":{"kind":"model","provider":null,"model":"glm-4"}},`+
			`"request":{"provider":"deepseek-account","model":"deepseek-v3.2"}}`))
	provider, model, missing := dshPluginRoute(rec)
	if missing || provider != "deepseek-account" || model != "glm-4" {
		t.Fatalf("case a: route = %q/%q missing=%v, want provider from request + model from source", provider, model, missing)
	}
	// (b) 最终只有 model 非空:归属半缺,不算缺失。
	rec, _ = parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
		`{"usage":{"inputTokens":1,"outputTokens":1},`+
			`"message":{"source":{"kind":"model","provider":null,"model":"glm-4"}},`+
			`"request":{"provider":null,"model":null}}`))
	provider, model, missing = dshPluginRoute(rec)
	if missing || provider != "" || model != "glm-4" {
		t.Fatalf("case b: route = %q/%q missing=%v, want only model, not missing", provider, model, missing)
	}
	// (c) source.kind 非 model 但 source 带了路由:不采信,取 request。
	rec, _ = parseDSHPluginEvent(dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 3000,
		`{"usage":{"inputTokens":1,"outputTokens":1},`+
			`"message":{"source":{"kind":"tool","provider":"ghost","model":"ghost-model"}},`+
			`"request":{"provider":"deepseek-account","model":"deepseek-v3.2"}}`))
	provider, model, missing = dshPluginRoute(rec)
	if missing || provider != "deepseek-account" || model != "deepseek-v3.2" {
		t.Fatalf("case c: route = %q/%q missing=%v, want request values (non-model source distrusted)", provider, model, missing)
	}
}

// dshPluginRowOf 从归约结果里找出第一条插件行(转换成落库形态);没有插件行时致命失败。
func dshPluginRowOf(t *testing.T, result parsedResult) model.Message {
	t.Helper()
	for _, message := range result.Messages {
		if message.PluginType != "" {
			return toModelMessage(message)
		}
	}
	t.Fatalf("no plugin row in %+v", result.Messages)
	return model.Message{}
}

// TestPluginModelGeneratedRecordProducesIdentifiedRow 验证典型插件模型生成记录
// 与主对话并存时的产行形态:身份由会话 id、记录类型与日志行号合成,
// token 各桶沿用主对话的映射口径(输入不扣减、缓存桶照取),
// 归属路由取自记录自带的 model source 并在落库时做显示名映射,
// 时间与日期都取记录外层的 time,归因字段保持空/0。
func TestPluginModelGeneratedRecordProducesIdentifiedRow(t *testing.T) {
	const recordTime = int64(1700000000000)
	data := `{"turn":4,"step":2,` +
		`"usage":{"inputTokens":1234,"outputTokens":567,"cacheReadTokens":89,"cacheWriteTokens":12,"reasoningTokens":30,"totalTokens":1932},` +
		`"message":{"id":"msg_1","role":"assistant","source":{"kind":"model","provider":"deepseek-account","model":"deepseek-v3.2"}},` +
		`"request":{"provider":"deepseek-account","model":"deepseek-v3.2","header":{"tools":[]}}}`
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1699999000000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 7, recordTime, data),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 2 {
		t.Fatalf("messages = %d, want main row + plugin row", len(result.Messages))
	}
	var plugin parsedMessage
	for _, message := range result.Messages {
		if message.PluginType != "" {
			plugin = message
			break
		}
	}
	if plugin.PluginType != "dsh-quip/quip" || plugin.LogSeq != 7 || plugin.Turn != 4 || plugin.Step != 2 {
		t.Fatalf("plugin parsed row = %+v, want type dsh-quip/quip seq 7 turn 4 step 2", plugin)
	}
	got := toModelMessage(plugin)
	if got.ID != "session-s:plugin:dsh-quip/quip:7" {
		t.Fatalf("id = %q, want session-s:plugin:dsh-quip/quip:7", got.ID)
	}
	if got.SessionID != "session-s" || got.Client != model.ClientDSH {
		t.Fatalf("session/client = %q/%q", got.SessionID, got.Client)
	}
	if got.InputTokens != 1234 || got.FreshInputTokens != 1234 || got.OutputTokens != 567 {
		t.Fatalf("input/output = %d/%d/%d", got.InputTokens, got.FreshInputTokens, got.OutputTokens)
	}
	if got.CacheReadTokens != 89 || got.CacheCreateTokens != 12 || got.ReasoningTokens != 30 {
		t.Fatalf("optional buckets = %d/%d/%d", got.CacheReadTokens, got.CacheCreateTokens, got.ReasoningTokens)
	}
	if got.TotalTokens != 1932 {
		t.Fatalf("total = %d, want 1932", got.TotalTokens)
	}
	if got.Provider != "DeepSeek Account" || got.Model != "deepseek-v3.2" {
		t.Fatalf("route = %q/%q, want display-mapped deepseek route", got.Provider, got.Model)
	}
	if got.TS != recordTime || got.Date != tsMsToDate(recordTime) {
		t.Fatalf("ts/date = %d/%q, want record time %d", got.TS, got.Date, recordTime)
	}
	if got.RouterProvider != "" || got.RouterModel != "" || got.RouterName != "" ||
		got.AgentParentID != "" || got.DurationMS != 0 {
		t.Fatalf("attribution fields must stay empty: %+v", got)
	}
}

// TestPluginAllZeroUsageProducesNothing 验证用量全 0 的插件记录不产行:
// 主对话同样全 0 时既无消息也无会话,只有全 0 记录的会话也不产会话。
// 正向对照:同一形态把用量改成非 0 后,记录照常产行。
func TestPluginAllZeroUsageProducesNothing(t *testing.T) {
	allZero := `{"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0,"totalTokens":0}`
	// 主对话全 0 样本与同槽全 0 插件记录:两路都不产行,无会话、无撤销候选。
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, dshUsageZero, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000, `{"turn":1,"step":1,"usage":`+allZero+`}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 0 || len(result.Sessions) != 0 || len(result.Obsolete) != 0 {
		t.Fatalf("all-zero plugin and sample produced %+v, want nothing", result)
	}
	// 只有全 0 插件记录的会话同样不产会话。
	result = buildDSHResult(dshTestDecoded(
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1000, `{"turn":1,"step":1,"usage":`+allZero+`}`),
	))
	if len(result.Messages) != 0 || len(result.Sessions) != 0 || len(result.Obsolete) != 0 {
		t.Fatalf("plugin-only all-zero session produced %+v, want nothing", result)
	}
	// 正向对照:非 0 的插件记录在同一形态下产行。
	result = buildDSHResult(dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, dshUsageZero, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
			`{"turn":1,"step":1,"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15}}`),
	))
	row := dshPluginRowOf(t, result)
	if row.TotalTokens != 15 {
		t.Fatalf("nonzero plugin row = %+v, want total 15", row)
	}
}

// TestPluginRecordWithoutTurnStepStillRecorded 验证没有 turn 与 step 的插件记录
// 照常产行:身份由日志行号保证,轮次与步号落 -1,归约与排序不报错。
func TestPluginRecordWithoutTurnStepStillRecorded(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 5, 2000,
			`{"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 2 {
		t.Fatalf("messages = %d, want main row + plugin row without slot keys", len(result.Messages))
	}
	var plugin parsedMessage
	for _, message := range result.Messages {
		if message.PluginType != "" {
			plugin = message
			break
		}
	}
	if plugin.Turn != -1 || plugin.Step != -1 {
		t.Fatalf("turn/step = %d/%d, want -1/-1", plugin.Turn, plugin.Step)
	}
	if got := toModelMessage(plugin); got.ID != "session-s:plugin:dsh-quip/quip:5" {
		t.Fatalf("id = %q, want identity derived from seq", got.ID)
	}
}

// TestPluginRecordInsideInheritedSegmentIsDropped 验证 fork 子会话继承段内的
// 插件记录随切点一并丢弃:只有切点后的记录产行。切点沿用 seeded 会话
// inherited end-seed 的真实计算路径。
func TestPluginRecordInsideInheritedSegmentIsDropped(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 3000,
			`{"turn":1,"step":1,"usage":{"inputTokens":11,"outputTokens":1,"totalTokens":12}}`),
		dshTestEvent(t, "session/end-seed", 10, 4000, `{"inherited":true}`),
		dshTestEvent(t, "assistant/message", 11, 5000, dshMessageJSON(1, 2, dshUsage250, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 12, 6000,
			`{"turn":1,"step":3,"usage":{"inputTokens":22,"outputTokens":2,"totalTokens":24}}`),
	)
	cut, _ := computeDSHCut(decoded.Events, true)
	if cut != 10 {
		t.Fatalf("cut = %d, want 10 (inherited end-seed)", cut)
	}
	decoded.Cut = cut
	result := buildDSHResult(decoded)
	if len(result.Messages) != 2 {
		t.Fatalf("messages = %d, want post-cut main + plugin rows", len(result.Messages))
	}
	for _, message := range result.Messages {
		if message.PluginType != "" && message.LogSeq != 12 {
			t.Fatalf("plugin row seq %d inside inherited segment must be dropped", message.LogSeq)
		}
	}
}

// TestPluginSameSlotRecordsAccumulate 验证同一 turn/step 的两条插件记录
// 各自独立成行、数值相加:每条记录是一次独立调用,不按槽位互相替换。
func TestPluginSameSlotRecordsAccumulate(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 2000,
			`{"turn":2,"step":1,"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 4, 3000,
			`{"turn":2,"step":1,"usage":{"inputTokens":20,"outputTokens":6,"totalTokens":26},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 3 {
		t.Fatalf("messages = %d, want 1 main + 2 plugin rows", len(result.Messages))
	}
	var total int64
	pluginRows := 0
	for _, message := range result.Messages {
		if message.PluginType != "" {
			pluginRows++
			total += message.TotalTokens
		}
	}
	if pluginRows != 2 || total != 41 {
		t.Fatalf("plugin rows = %d sum = %d, want 2 rows summing 41", pluginRows, total)
	}
	if result.Messages[1].LogSeq != 3 || result.Messages[2].LogSeq != 4 {
		t.Fatalf("plugin rows must keep log order, got seqs %d/%d", result.Messages[1].LogSeq, result.Messages[2].LogSeq)
	}
	if result.Messages[1].FirstSeenTS == result.Messages[2].FirstSeenTS {
		t.Fatalf("plugin rows must keep their own record times")
	}
}

// TestPluginDuplicateOfFinalSampleIsDropped 验证插件记录与主对话最终样本
// 在槽位、token 数值与归属路由上完全相同时判为副本:同一次调用不重复计。
// 正向对照:同槽但数值不同,记录照常产行。
func TestPluginDuplicateOfFinalSampleIsDropped(t *testing.T) {
	same := `{"inputTokens":100,"outputTokens":5,"cacheReadTokens":7,"cacheWriteTokens":0,"reasoningTokens":0,"totalTokens":112}`
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, same, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
			`{"turn":1,"step":1,"usage":`+same+`,"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 1 || result.Messages[0].PluginType != "" {
		t.Fatalf("identical final sample must suppress the plugin row, got %+v", result.Messages)
	}

	// 正向对照:同槽但用量不同,记录照常产行。
	decoded = dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, same, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
			`{"turn":1,"step":1,"usage":{"inputTokens":200,"outputTokens":5,"totalTokens":205},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	)
	result = buildDSHResult(decoded)
	if len(result.Messages) != 2 {
		t.Fatalf("different usage in same slot must be recorded, got %+v", result.Messages)
	}
}

// TestPluginDuplicateDetectionNormalizesDefaultedBuckets 验证副本比对用归一化后的数值:
// 一方缺省(totalTokens 与可选桶缺失)、另一方写全且与四项之和一致,仍判副本。
// 正向对照:total 数值不同时不判副本。
func TestPluginDuplicateDetectionNormalizesDefaultedBuckets(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, `{"inputTokens":10,"outputTokens":5}`, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
			`{"turn":1,"step":1,"usage":{"inputTokens":10,"outputTokens":5,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0,"totalTokens":15},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 1 || result.Messages[0].PluginType != "" {
		t.Fatalf("defaulted buckets vs explicit sum must still be a duplicate, got %+v", result.Messages)
	}

	decoded = dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, `{"inputTokens":10,"outputTokens":5}`, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
			`{"turn":1,"step":1,"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":16},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	)
	result = buildDSHResult(decoded)
	if len(result.Messages) != 2 {
		t.Fatalf("different totals must not be a duplicate, got %+v", result.Messages)
	}
}

// TestPluginDuplicateMatchesRawRouteBeforeDisplayMapping 验证副本比对用映射前的
// 原始路由值:主对话样本与插件记录的 provider 原始值相同时判为副本;
// 显示名映射只发生在落库构造,若比对落到显示名形态就会漏判。
func TestPluginDuplicateMatchesRawRouteBeforeDisplayMapping(t *testing.T) {
	usage := `{"inputTokens":10,"outputTokens":5,"totalTokens":15}`
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, usage, "deepseek-account", "deepseek-v3.2")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
			`{"turn":1,"step":1,"usage":`+usage+`,"request":{"provider":"deepseek-account","model":"deepseek-v3.2"}}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 1 || result.Messages[0].PluginType != "" {
		t.Fatalf("same raw route must be a duplicate, got %+v", result.Messages)
	}

	// 正向对照:路由原始值不同则记录;落库侧 provider 保持映射前原始值。
	decoded = dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, usage, "deepseek-account", "deepseek-v3.2")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
			`{"turn":1,"step":1,"usage":`+usage+`,"request":{"provider":"zhipu","model":"deepseek-v3.2"}}`),
	)
	result = buildDSHResult(decoded)
	row := dshPluginRowOf(t, result)
	if len(result.Messages) != 2 || row.Provider != "zhipu" {
		t.Fatalf("different raw route must be recorded, got %+v", result.Messages)
	}
}

// TestPluginRecordWithoutSlotKeysSkipsDuplicateCheck 验证 turn 或 step 缺失
// (含 null、字符串、负数)的记录不参与副本判定:即便数值与主对话样本完全
// 相同也照常记录(没有槽位就不可能与主对话样本同槽)。
func TestPluginRecordWithoutSlotKeysSkipsDuplicateCheck(t *testing.T) {
	usage := `{"inputTokens":10,"outputTokens":5,"totalTokens":15}`
	cases := []struct{ name, turn, step string }{
		{"turn missing", "", "1"},
		{"turn null", "null", "1"},
		{"turn string", `"1"`, "1"},
		{"turn negative", "-1", "1"},
		{"step missing", "1", ""},
		{"step null", "1", "null"},
		{"step string", "1", `"1"`},
		{"step negative", "1", "-1"},
	}
	for _, tc := range cases {
		var keys string
		if tc.turn != "" {
			keys += `"turn":` + tc.turn + ","
		}
		if tc.step != "" {
			keys += `"step":` + tc.step + ","
		}
		decoded := dshTestDecoded(
			dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, usage, "p", "m")),
			dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000,
				`{`+keys+`"usage":`+usage+`,"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
		)
		result := buildDSHResult(decoded)
		pluginRows := 0
		for _, message := range result.Messages {
			if message.PluginType != "" {
				pluginRows++
			}
		}
		if pluginRows != 1 || len(result.Messages) != 2 {
			t.Fatalf("%s: rows = %d (plugin %d), want record kept without duplicate check", tc.name, len(result.Messages), pluginRows)
		}
	}
}

// TestPluginDuplicateMatchesNonFinalAttemptSample 验证副本比对覆盖槽位内
// 每一条非零样本,不只最终样本:插件快照了某次被替换掉的尝试用量时同样判副本。
// 正向对照:与两条样本都不同的用量照常记录。
func TestPluginDuplicateMatchesNonFinalAttemptSample(t *testing.T) {
	attemptUsage := `{"inputTokens":100,"outputTokens":0,"totalTokens":100}`
	events := func(pluginUsage string) []dshEvent {
		return []dshEvent{
			dshTestEvent(t, "request/context", 0, 500, `{"provider":"p","model":"m"}`),
			dshTestEvent(t, "assistant/attempt", 1, 1000,
				`{"turn":1,"step":1,"stream":[{"chunk":{"type":"usage","usage":`+attemptUsage+`}}]}`),
			dshTestEvent(t, "llm/retry-started", 2, 2000, `{"turn":1,"step":1}`),
			dshTestEvent(t, "assistant/message", 3, 3000, dshMessageJSON(1, 1, dshUsage250, "p", "m")),
			dshTestPluginEvent(t, "plugin:dsh-quip/quip", 4, 4000,
				`{"turn":1,"step":1,"usage":`+pluginUsage+`,"request":{"provider":"p","model":"m"}}`),
		}
	}
	result := buildDSHResult(dshTestDecoded(events(attemptUsage)...))
	if len(result.Messages) != 2 {
		t.Fatalf("rows = %d, want both main rows only (snapshot of replaced attempt is a duplicate): %+v",
			len(result.Messages), result.Messages)
	}
	for _, message := range result.Messages {
		if message.PluginType != "" {
			t.Fatalf("plugin row must be suppressed as duplicate: %+v", message)
		}
	}

	// 正向对照:插件用量与两条样本都不同,照常记录。
	result = buildDSHResult(dshTestDecoded(events(`{"inputTokens":7,"outputTokens":3,"totalTokens":10}`)...))
	if len(result.Messages) != 3 {
		t.Fatalf("distinct plugin usage must be recorded, rows = %d", len(result.Messages))
	}
}

// TestPluginDuplicateUsesSlotRouteWhenMessageLacksSource 验证主对话样本缺
// message.source 时不更新槽位路由:指纹里的归属取更新后的槽位状态
// (来自此前 attempt 的路由快照),不取事件自带的路由。
// 正向对照:插件路由与槽位状态不同时照常记录。
func TestPluginDuplicateUsesSlotRouteWhenMessageLacksSource(t *testing.T) {
	usage := `{"inputTokens":100,"outputTokens":0,"totalTokens":100}`
	events := func(pluginRoute string) []dshEvent {
		return []dshEvent{
			dshTestEvent(t, "request/context", 0, 500, `{"provider":"rp","model":"rm"}`),
			dshTestEvent(t, "assistant/attempt", 1, 1000,
				`{"turn":1,"step":1,"stream":[{"chunk":{"type":"usage","usage":`+usage+`}}]}`),
			dshTestEvent(t, "assistant/message", 2, 2000, `{"turn":1,"step":1,"usage":`+usage+`}`),
			dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 3000,
				`{"turn":1,"step":1,"usage":`+usage+`,"request":`+pluginRoute+`}`),
		}
	}
	result := buildDSHResult(dshTestDecoded(events(`{"provider":"rp","model":"rm"}`)...))
	if len(result.Messages) != 1 || result.Messages[0].PluginType != "" {
		t.Fatalf("fingerprint must use slot route, got %+v", result.Messages)
	}

	result = buildDSHResult(dshTestDecoded(events(`{"provider":"other","model":"other-model"}`)...))
	if len(result.Messages) != 2 {
		t.Fatalf("plugin with different slot route must be recorded, rows = %d", len(result.Messages))
	}
}

// TestPluginDuplicateOfOverwrittenSameSlotSampleIsDropped 验证副本比对覆盖
// 同一槽位内被覆盖前的样本:同槽先后写非零用量 A 与非零用量 B(B 覆盖 A),
// 插件快照了旧样本 A 时仍判副本——每个带非零用量的样本都登记指纹,
// 不只槽位最终样本;若只登记最终样本,A 就对不上而多产行。
// 正向对照:插件用量与新旧两个样本都不同,照常记录。
func TestPluginDuplicateOfOverwrittenSameSlotSampleIsDropped(t *testing.T) {
	usageA := `{"inputTokens":100,"outputTokens":20,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0,"totalTokens":120}`
	usageB := `{"inputTokens":300,"outputTokens":40,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0,"totalTokens":340}`
	events := func(pluginUsage string) []dshEvent {
		return []dshEvent{
			dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, usageA, "p", "m")),
			dshTestEvent(t, "assistant/message", 2, 2000, dshMessageJSON(1, 1, usageB, "p", "m")),
			dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 3000,
				`{"turn":1,"step":1,"usage":`+pluginUsage+`,"request":{"provider":"p","model":"m"}}`),
		}
	}
	result := buildDSHResult(dshTestDecoded(events(usageA)...))
	if len(result.Messages) != 1 || result.Messages[0].PluginType != "" {
		t.Fatalf("snapshot of overwritten sample must suppress the plugin row, got %+v", result.Messages)
	}
	row := toModelMessage(result.Messages[0])
	if row.InputTokens != 300 || row.OutputTokens != 40 {
		t.Fatalf("main row = %d/%d, want the final sample 300/40", row.InputTokens, row.OutputTokens)
	}

	// 正向对照:插件用量与新旧两个样本都不同,照常产行。
	result = buildDSHResult(dshTestDecoded(events(`{"inputTokens":999,"outputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0,"totalTokens":1000}`)...))
	pluginRow := dshPluginRowOf(t, result)
	if len(result.Messages) != 2 || pluginRow.TotalTokens != 1000 {
		t.Fatalf("distinct plugin usage must be recorded, rows = %d total = %d", len(result.Messages), pluginRow.TotalTokens)
	}
}

// TestPluginDuplicateUsesSlotRouteWhenMessageLacksSourceAndUsageDiffers 验证
// message 缺 source 且用量不同时,指纹的归属仍取槽位状态(此前 request/context
// 快照经 attempt 写入的路由),不取事件自带的路由:message 缺 source 不更新槽位
// 路由,插件复制该样本并带同一路由时应判副本;若改用事件自带路由,缺 source
// 的样本会得到空路由而与插件路由对不上,漏判多产行。
// 正向对照:插件路由与槽位状态不同时照常记录。
func TestPluginDuplicateUsesSlotRouteWhenMessageLacksSourceAndUsageDiffers(t *testing.T) {
	usageA := `{"inputTokens":100,"outputTokens":20,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0,"totalTokens":120}`
	usageB := `{"inputTokens":200,"outputTokens":30,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0,"totalTokens":230}`
	events := func(pluginRoute string) []dshEvent {
		return []dshEvent{
			dshTestEvent(t, "request/context", 0, 500, `{"provider":"rp","model":"rm"}`),
			dshTestEvent(t, "assistant/attempt", 1, 1000,
				`{"turn":1,"step":1,"stream":[{"chunk":{"type":"usage","usage":`+usageA+`}}]}`),
			dshTestEvent(t, "assistant/message", 2, 2000, `{"turn":1,"step":1,"usage":`+usageB+`}`),
			dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 3000,
				`{"turn":1,"step":1,"usage":`+usageB+`,"request":`+pluginRoute+`}`),
		}
	}
	result := buildDSHResult(dshTestDecoded(events(`{"provider":"rp","model":"rm"}`)...))
	if len(result.Messages) != 1 || result.Messages[0].PluginType != "" {
		t.Fatalf("fingerprint must pair the differing usage with the slot route, got %+v", result.Messages)
	}
	row := toModelMessage(result.Messages[0])
	if row.InputTokens != 200 || row.OutputTokens != 30 {
		t.Fatalf("main row = %d/%d, want the final message sample 200/30", row.InputTokens, row.OutputTokens)
	}

	// 正向对照:插件路由与槽位路由不同,记录照常产行。
	result = buildDSHResult(dshTestDecoded(events(`{"provider":"other","model":"other-model"}`)...))
	pluginRow := dshPluginRowOf(t, result)
	if len(result.Messages) != 2 || pluginRow.Provider != "other" {
		t.Fatalf("plugin with different route must be recorded, rows = %d provider = %q", len(result.Messages), pluginRow.Provider)
	}
}

// TestPluginOnlySessionStillProducesSessionAndRow 验证会话没有任何主对话用量、
// 只有一条可记录插件用量时,同样产出会话与消息行,client 归属 DeepSeek Harness。
func TestPluginOnlySessionStillProducesSessionAndRow(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, 1700000000000,
			`{"turn":1,"step":1,"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15},"message":{"source":{"kind":"model","provider":"deepseek-account","model":"deepseek-flash"}}}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 1 || len(result.Sessions) != 1 {
		t.Fatalf("messages = %d sessions = %d, want one of each", len(result.Messages), len(result.Sessions))
	}
	got := toModelMessage(result.Messages[0])
	if got.ID != "session-s:plugin:dsh-quip/quip:1" || got.Client != model.ClientDSH {
		t.Fatalf("row = %q/%q, want plugin identity under DeepSeek Harness", got.ID, got.Client)
	}
	if result.Sessions[0].Client != model.ClientDSH || result.Sessions[0].FirstTS != 1700000000000 || result.Sessions[0].LastTS != 1700000000000 {
		t.Fatalf("session = %+v, want plugin-only session spanning the record time", result.Sessions[0])
	}
}

// TestPluginRecordNextDayExtendsSessionAndDate 验证记录时间跨过午夜时:
// 插件行的日期取自己的记录时间(次日),会话结束时间被推到记录时间。
func TestPluginRecordNextDayExtendsSessionAndDate(t *testing.T) {
	late, early := dshMidnightPair()
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, late, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, early,
			`{"turn":1,"step":2,"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 2 {
		t.Fatalf("messages = %d, want main + plugin rows", len(result.Messages))
	}
	var plugin parsedMessage
	for _, message := range result.Messages {
		if message.PluginType != "" {
			plugin = message
			break
		}
	}
	if plugin.LogSeq != 2 {
		t.Fatalf("plugin row missing: %+v", result.Messages)
	}
	got := toModelMessage(plugin)
	if got.Date != tsMsToDate(early) || got.Date == tsMsToDate(late) {
		t.Fatalf("plugin date = %q, want next-day date of record time", got.Date)
	}
	if result.Sessions[0].FirstTS != late || result.Sessions[0].LastTS != early {
		t.Fatalf("session range = %d/%d, want %d/%d", result.Sessions[0].FirstTS, result.Sessions[0].LastTS, late, early)
	}
	// 只有插件用量的会话跨午夜:日期与结束时间同样取记录时间,
	// 不能因为没有主对话用量就把整份会话当空壳丢掉。
	result = buildDSHResult(dshTestDecoded(
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 1, early,
			`{"turn":1,"step":1,"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	))
	if len(result.Messages) != 1 || len(result.Sessions) != 1 {
		t.Fatalf("plugin-only session across midnight: messages = %d sessions = %d, want one of each", len(result.Messages), len(result.Sessions))
	}
	if got := toModelMessage(result.Messages[0]); got.Date != tsMsToDate(early) {
		t.Fatalf("plugin-only row date = %q, want record-time date", got.Date)
	}
	if result.Sessions[0].FirstTS != early || result.Sessions[0].LastTS != early {
		t.Fatalf("plugin-only session range = %d/%d, want %d/%d", result.Sessions[0].FirstTS, result.Sessions[0].LastTS, early, early)
	}
}

// TestPluginRowsSortDeterministicallyAfterMainRows 验证归约输出的确定性排序:
// 同一槽位主对话在前、插件在后;多条插件按日志行号升序;
// 轮次非法(负数)与缺失的插件行都按 -1 排在最前;重复归约结果逐项一致。
func TestPluginRowsSortDeterministicallyAfterMainRows(t *testing.T) {
	usage := `{"inputTokens":10,"outputTokens":5,"totalTokens":15}`
	events := []dshEvent{
		// 同槽插件(seq 10)排在主对话之前写入,排序后必须落到主对话之后。
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 10, 5000,
			`{"turn":2,"step":1,"usage":{"inputTokens":40,"outputTokens":4,"totalTokens":44},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(2, 1, dshUsage250, "p", "m")),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 5, 3000,
			`{"turn":2,"step":1,"usage":{"inputTokens":30,"outputTokens":3,"totalTokens":33},"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
		// 轮次为负与缺失的记录都落 -1,排在一切有效槽位之前。
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 7, 4000,
			`{"turn":-5,"step":1,"usage":`+usage+`,"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 2000,
			`{"usage":`+usage+`,"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
	}
	result := buildDSHResult(dshTestDecoded(events...))
	if len(result.Messages) != 5 {
		t.Fatalf("messages = %d, want 5 rows", len(result.Messages))
	}
	wantSeq := []int64{3, 7, 0, 5, 10}
	wantTurn := []int{-1, -1, 2, 2, 2}
	for i, message := range result.Messages {
		seq := message.LogSeq
		if message.PluginType == "" {
			seq = 0
		}
		if seq != wantSeq[i] || message.Turn != wantTurn[i] {
			t.Fatalf("row %d = seq %d turn %d (plugin %v), want seq %d turn %d",
				i, seq, message.Turn, message.PluginType != "", wantSeq[i], wantTurn[i])
		}
	}
	// 重复归约结果一致:确定性排序不允许依赖 map 遍历序或 sort 不稳定性。
	again := buildDSHResult(dshTestDecoded(events...))
	for i := range result.Messages {
		if result.Messages[i] != again.Messages[i] {
			t.Fatalf("row %d differs across runs: %+v vs %+v", i, result.Messages[i], again.Messages[i])
		}
	}
}

// dshPluginRecordLine 拼一条可写入会话日志的插件记录 JSONL 行
// (外层 ignorable 为真,与真实记录形态一致)。
func dshPluginRecordLine(typ string, seq, time int64, data string) string {
	return fmt.Sprintf(`{"type":%q,"seq":%d,"time":%d,"ignorable":true,"data":%s}`+"\n", typ, seq, time, data)
}

// dshPluginLogAttrs 是捕获日志里一条带 record_type 属性的插件告警记录。
type dshPluginLogAttrs struct {
	Level      slog.Level
	RecordType string
	Reason     string
	Count      int64
}

// dshPluginLogNotes 从捕获的日志里筛出带 record_type 属性的记录并解出属性,
// 供告警断言按(级别,记录类型,原因)检查。
func dshPluginLogNotes(t *testing.T, handler *testLogHandler) []dshPluginLogAttrs {
	t.Helper()
	var notes []dshPluginLogAttrs
	for _, record := range handler.Records() {
		note := dshPluginLogAttrs{Level: record.Level}
		found := false
		record.Attrs(func(attr slog.Attr) bool {
			switch attr.Key {
			case "record_type":
				note.RecordType = attr.Value.String()
				found = true
			case "reason":
				note.Reason = attr.Value.String()
			case "count":
				note.Count = attr.Value.Int64()
			}
			return true
		})
		if found {
			notes = append(notes, note)
		}
	}
	return notes
}

// dshPluginWarnCount 统计捕获日志里指定(记录类型,原因)的 Warn 条数。
func dshPluginWarnCount(notes []dshPluginLogAttrs, recordType string, reason dshPluginNoteReason) int {
	count := 0
	for _, note := range notes {
		if note.Level == slog.LevelWarn && note.RecordType == recordType && note.Reason == string(reason) {
			count++
		}
	}
	return count
}

// TestBuildDSHResultCarriesPluginNotes 验证归约把插件告警带回给调用方:
// 不完整记录按类型聚合计数;路由全空只统计最终产行的非零候选;
// 与主对话样本相同的副本逐条带一条备注;用量全 0 且路由全空的记录
// 不产行也不进任何告警备注。
func TestBuildDSHResultCarriesPluginNotes(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
		// 同类型两条不完整记录,聚合成一条备注、条数 2。
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 2, 2000, `{"usage":{"inputTokens":10}}`),
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 3, 3000, `{"usage":{}}`),
		// 副本:与主对话样本同槽、同数值、同路由,产行被丢弃,逐条带一条备注。
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 4, 4000,
			`{"turn":1,"step":1,"usage":`+dshUsage100+`,"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`),
		// 路由全空且用量非零:产行并计数。
		dshTestPluginEvent(t, "plugin:dsh-quip/quip", 5, 5000,
			`{"turn":2,"step":1,"usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10},"request":{"provider":null,"model":null}}`),
		// 另一类型路由全空但用量全 0:不产行,不产生任何备注。
		dshTestPluginEvent(t, "plugin:dsh-note/ping", 6, 6000,
			`{"turn":3,"step":1,"usage":`+dshUsageZero+`,"request":{"provider":null,"model":null}}`),
	)
	result := buildDSHResult(decoded)
	want := []dshPluginNote{
		{Type: "plugin:dsh-quip/quip", Reason: dshPluginNoteDuplicate, Count: 1},
		{Type: "plugin:dsh-quip/quip", Reason: dshPluginNoteIncomplete, Count: 2},
		{Type: "plugin:dsh-quip/quip", Reason: dshPluginNoteRouteMissing, Count: 1},
	}
	if len(result.PluginNotes) != len(want) {
		t.Fatalf("plugin notes = %+v, want %+v", result.PluginNotes, want)
	}
	for i, note := range want {
		if result.PluginNotes[i] != note {
			t.Fatalf("plugin note %d = %+v, want %+v", i, result.PluginNotes[i], note)
		}
	}
}

// TestCollectDeduplicatesIncompletePluginWarnsByType 验证采集输出的告警去重:
// 同一记录类型的多条不完整记录只出一条 Warn(条数聚合),不同类型各出一条,
// 只有不完整记录的会话同样要提示。
func TestCollectDeduplicatesIncompletePluginWarnsByType(t *testing.T) {
	home := newDSHHome(t)
	writeDSHSession(t, home, "session-incomplete-a", "/tmp/ia",
		dshHeaderJSONCwd(4, "session-incomplete-a", "/tmp/ia")+
			dshPluginRecordLine("plugin:dsh-quip/quip", 1, 1000, `{"usage":{"inputTokens":10}}`)+
			dshPluginRecordLine("plugin:dsh-quip/quip", 2, 2000, `{"usage":{}}`)+
			dshPluginRecordLine("plugin:dsh-quip/quip", 3, 3000, `{"usage":{"inputTokens":-1,"outputTokens":5}}`),
		dshFixtureOpts{})
	writeDSHSession(t, home, "session-incomplete-b", "/tmp/ib",
		dshHeaderJSONCwd(4, "session-incomplete-b", "/tmp/ib")+
			dshPluginRecordLine("plugin:dsh-note/ping", 1, 1000, `{"usage":{"inputTokens":"10","outputTokens":5}}`)+
			dshPluginRecordLine("plugin:dsh-note/ping", 2, 2000, `{"usage":[]}`),
		dshFixtureOpts{})

	handler := &testLogHandler{}
	collector := newDSHTestCollector(t, home)
	if _, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(handler)); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	notes := dshPluginLogNotes(t, handler)
	if got := dshPluginWarnCount(notes, "plugin:dsh-quip/quip", dshPluginNoteIncomplete); got != 1 {
		t.Fatalf("quip incomplete warns = %d, want 1 (deduplicated across records and sessions)", got)
	}
	if got := dshPluginWarnCount(notes, "plugin:dsh-note/ping", dshPluginNoteIncomplete); got != 1 {
		t.Fatalf("note incomplete warns = %d, want 1 (separate type keeps its own warn)", got)
	}
	// 条数聚合:同一类型的三条不完整记录在一条 Warn 里计 3。
	var counted bool
	for _, note := range notes {
		if note.Level == slog.LevelWarn && note.RecordType == "plugin:dsh-quip/quip" && note.Count == 3 {
			counted = true
		}
	}
	if !counted {
		t.Fatalf("incomplete warn must aggregate record count 3, got %+v", notes)
	}
}

// TestCollectKeepsSeparateWarnsForSameTypeDifferentReasons 验证去重键包含原因:
// 同一插件类型同时存在不完整记录与路由全空记录时出两条 Warn,互不吞掉。
func TestCollectKeepsSeparateWarnsForSameTypeDifferentReasons(t *testing.T) {
	home := newDSHHome(t)
	writeDSHSession(t, home, "session-mixed", "/tmp/mixed",
		dshHeaderJSONCwd(4, "session-mixed", "/tmp/mixed")+
			dshPluginRecordLine("plugin:dsh-quip/quip", 1, 1000, `{"usage":{"inputTokens":10}}`)+
			dshPluginRecordLine("plugin:dsh-quip/quip", 2, 2000,
				`{"turn":1,"step":1,"usage":{"inputTokens":5,"outputTokens":2,"totalTokens":7},"message":{"source":{"kind":"tool","provider":null,"model":null}},"request":{"provider":null,"model":null}}`),
		dshFixtureOpts{})

	handler := &testLogHandler{}
	collector := newDSHTestCollector(t, home)
	if _, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(handler)); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	notes := dshPluginLogNotes(t, handler)
	if got := dshPluginWarnCount(notes, "plugin:dsh-quip/quip", dshPluginNoteIncomplete); got != 1 {
		t.Fatalf("incomplete warns = %d, want 1", got)
	}
	if got := dshPluginWarnCount(notes, "plugin:dsh-quip/quip", dshPluginNoteRouteMissing); got != 1 {
		t.Fatalf("route-missing warns = %d, want 1 (different reason must not be swallowed)", got)
	}
}

// TestCollectDeduplicatesRouteMissingWarnAcrossCollects 验证路由全空告警同样
// 按(记录类型,原因)去重:跨会话的多条记录只出一条 Warn,
// 跨采集轮次重复解析也不重复输出。
func TestCollectDeduplicatesRouteMissingWarnAcrossCollects(t *testing.T) {
	home := newDSHHome(t)
	orphan := `{"turn":1,"step":1,"usage":{"inputTokens":9,"outputTokens":1,"totalTokens":10},"request":{"provider":null,"model":null}}`
	writeDSHSession(t, home, "session-route-a", "/tmp/ra",
		dshHeaderJSONCwd(4, "session-route-a", "/tmp/ra")+
			dshPluginRecordLine("plugin:dsh-quip/quip", 1, 1000, orphan),
		dshFixtureOpts{})
	writeDSHSession(t, home, "session-route-b", "/tmp/rb",
		dshHeaderJSONCwd(4, "session-route-b", "/tmp/rb")+
			dshPluginRecordLine("plugin:dsh-quip/quip", 1, 1000, orphan),
		dshFixtureOpts{})

	handler := &testLogHandler{}
	collector := newDSHTestCollector(t, home)
	if _, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(handler)); err != nil {
		t.Fatalf("first collect: %v", err)
	}
	notes := dshPluginLogNotes(t, handler)
	if got := dshPluginWarnCount(notes, "plugin:dsh-quip/quip", dshPluginNoteRouteMissing); got != 1 {
		t.Fatalf("route-missing warns across sessions = %d, want 1", got)
	}

	// 追加一条同样的记录让文件指纹变化、强制重解析:去重表跨采集轮次生效,仍只有一条 Warn。
	path := filepath.Join(home, "sessions", dshProjectKey("/tmp/ra"), "session-route-a", "session.v4.jsonl")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.WriteString(dshPluginRecordLine("plugin:dsh-quip/quip", 2, 2000, orphan))
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("append session log: write=%v close=%v", writeErr, closeErr)
	}
	if _, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(handler)); err != nil {
		t.Fatalf("second collect: %v", err)
	}
	notes = dshPluginLogNotes(t, handler)
	if got := dshPluginWarnCount(notes, "plugin:dsh-quip/quip", dshPluginNoteRouteMissing); got != 1 {
		t.Fatalf("route-missing warns across collects = %d, want 1", got)
	}
}

// TestCollectOmitsRouteMissingWarnForZeroUsagePluginRecord 验证用量全 0 且
// 路由全空的记录既不产行也不产生任何告警:它从未消耗,路由缺失无需提示。
func TestCollectOmitsRouteMissingWarnForZeroUsagePluginRecord(t *testing.T) {
	home := newDSHHome(t)
	writeDSHSession(t, home, "session-zero-route", "/tmp/zr",
		dshHeaderJSONCwd(4, "session-zero-route", "/tmp/zr")+
			dshPluginRecordLine("plugin:dsh-quip/quip", 1, 1000,
				`{"turn":1,"step":1,"usage":`+dshUsageZero+`,"request":{"provider":null,"model":null}}`),
		dshFixtureOpts{})

	handler := &testLogHandler{}
	collector := newDSHTestCollector(t, home)
	if _, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(handler)); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if notes := dshPluginLogNotes(t, handler); len(notes) != 0 {
		t.Fatalf("zero-usage record with missing route must not log, got %+v", notes)
	}
}

// TestCollectDebugsEachDuplicatePluginSampleOncePerRecord 验证副本判定走 Debug:
// 每条与主对话样本相同的插件记录各出一条 Debug、不去重,且不产生任何 Warn。
func TestCollectDebugsEachDuplicatePluginSampleOncePerRecord(t *testing.T) {
	home := newDSHHome(t)
	snapshot := `{"turn":1,"step":1,"usage":` + dshUsage100 + `,"message":{"source":{"kind":"model","provider":"p","model":"m"}}}`
	writeDSHSession(t, home, "session-dup", "/tmp/dup",
		dshHeaderJSONCwd(4, "session-dup", "/tmp/dup")+
			`{"type":"assistant/message","seq":1,"time":1000,"data":{"turn":1,"step":1,"usage":`+dshUsage100+`,"message":{"id":"m1","source":{"provider":"p","model":"m"}}}}`+"\n"+
			dshPluginRecordLine("plugin:dsh-quip/quip", 2, 2000, snapshot)+
			dshPluginRecordLine("plugin:dsh-quip/quip", 3, 3000, snapshot),
		dshFixtureOpts{})

	handler := &testLogHandler{}
	collector := newDSHTestCollector(t, home)
	result, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(handler))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(result.Messages) != 1 || result.Messages[0].ID != "session-dup:1:1:0" {
		t.Fatalf("messages = %+v, want only the main row", result.Messages)
	}
	debugs, warns := 0, 0
	for _, note := range dshPluginLogNotes(t, handler) {
		switch note.Level {
		case slog.LevelDebug:
			if note.Reason == string(dshPluginNoteDuplicate) {
				debugs++
			}
		case slog.LevelWarn:
			warns++
		}
	}
	if debugs != 2 {
		t.Fatalf("duplicate debug logs = %d, want one per duplicate record", debugs)
	}
	if warns != 0 {
		t.Fatalf("duplicates must not produce warns, got %d", warns)
	}
}

// TestDSHCollectConcurrentPluginWarnDedup 验证并发采集同一采集器实例时
// 告警去重表无数据竞争:同一(记录类型,原因)只出一条 Warn。
func TestDSHCollectConcurrentPluginWarnDedup(t *testing.T) {
	home := newDSHHome(t)
	writeDSHSession(t, home, "session-race", "/tmp/race",
		dshHeaderJSONCwd(4, "session-race", "/tmp/race")+
			dshPluginRecordLine("plugin:dsh-quip/quip", 1, 1000, `{"usage":{"inputTokens":10}}`)+
			dshPluginRecordLine("plugin:dsh-quip/quip", 2, 2000, `{"usage":{}}`),
		dshFixtureOpts{})
	collector := newDSHTestCollector(t, home)
	handler := &testLogHandler{}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := collector.Collect(context.Background(), CollectRequest{}, slog.New(handler)); err != nil {
				t.Errorf("concurrent collect: %v", err)
			}
		}()
	}
	wg.Wait()

	notes := dshPluginLogNotes(t, handler)
	if got := dshPluginWarnCount(notes, "plugin:dsh-quip/quip", dshPluginNoteIncomplete); got != 1 {
		t.Fatalf("incomplete warns under concurrency = %d, want 1", got)
	}
}

// TestDSHPluginPlainAndMultiFrameZstdCollectAgree 验证明文与多帧 zstd 两种编码
// 对同一组事件的采集结果逐字段一致:会话含主对话与两条插件记录,其中至少
// 一条插件记录落在第二帧。两种编码各写入独立的临时会话根、分别采集,
// 不共享目录以免被判重。先验证拆帧前提(帧数与第二帧内容),
// 防止拆帧方式变化让对照失去意义。
func TestDSHPluginPlainAndMultiFrameZstdCollectAgree(t *testing.T) {
	const sessionID, cwd = "session-plugin-enc", "/tmp/plugin-enc"
	content := dshHeaderJSONCwd(4, sessionID, cwd) +
		`{"type":"user/message","seq":0,"time":1699999000000,"data":{"content":[]}}` + "\n" +
		`{"type":"assistant/message","seq":1,"time":1700000000000,"data":{"turn":1,"step":1,"usage":` + dshUsage100 + `,"message":{"id":"m1","source":{"provider":"deepseek-account","model":"deepseek-v3.2"}}}}` + "\n" +
		dshPluginRecordLine("plugin:dsh-quip/quip", 2, 1700000005000,
			`{"turn":1,"step":2,"usage":{"inputTokens":12,"outputTokens":3,"totalTokens":15},"message":{"source":{"kind":"model","provider":"deepseek-account","model":"deepseek-v3.2"}}}`) +
		dshPluginRecordLine("plugin:dsh-note/ping", 3, 1700000010000,
			`{"turn":1,"step":3,"usage":{"inputTokens":20,"outputTokens":4,"totalTokens":24},"request":{"provider":"deepseek-account","model":"deepseek-v3.2"}}`)

	plainHome := writeDSHHome(t, sessionID, cwd, content, dshFixtureOpts{})
	zstdHome := writeDSHHome(t, sessionID, cwd, content, dshFixtureOpts{Compression: "zstd", Frames: 2})

	// 前提:zstd 夹具确实拆成两帧,且第二帧以插件记录开头。
	data := readDSHFile(t, zstdHome, sessionID, cwd, "session.v4.jsonl.zstd")
	scan, err := scanDSHZstdFrames(data, 0)
	if err != nil {
		t.Fatalf("frame scan: %v", err)
	}
	if len(scan.Frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(scan.Frames))
	}
	secondFrame := decodeDSHZstd(t, data[scan.Frames[1].Start:scan.Frames[1].End])
	if !strings.HasPrefix(secondFrame, `{"type":"plugin:`) {
		t.Fatalf("second frame = %q, want it to start with a plugin record", secondFrame)
	}

	plain, err := newDSHTestCollector(t, plainHome).Collect(context.Background(), CollectRequest{}, nil)
	if err != nil || plain.PartialErr != nil {
		t.Fatalf("plain collect: err=%v partialErr=%v", err, plain.PartialErr)
	}
	zstd, err := newDSHTestCollector(t, zstdHome).Collect(context.Background(), CollectRequest{}, nil)
	if err != nil || zstd.PartialErr != nil {
		t.Fatalf("zstd collect: err=%v partialErr=%v", err, zstd.PartialErr)
	}

	if len(plain.Messages) != 3 {
		t.Fatalf("plain messages = %d, want main row + two plugin rows: %+v", len(plain.Messages), plain.Messages)
	}
	if !slices.Equal(plain.Messages, zstd.Messages) {
		t.Fatalf("encodings disagree on messages:\nplain = %+v\nzstd  = %+v", plain.Messages, zstd.Messages)
	}
	if !slices.Equal(plain.Sessions, zstd.Sessions) {
		t.Fatalf("encodings disagree on sessions:\nplain = %+v\nzstd  = %+v", plain.Sessions, zstd.Sessions)
	}
	for _, id := range []string{
		sessionID + ":plugin:dsh-quip/quip:2",
		sessionID + ":plugin:dsh-note/ping:3",
	} {
		found := false
		for _, message := range plain.Messages {
			if message.ID == id {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("plugin row %q missing from plain result: %+v", id, plain.Messages)
		}
	}
}
