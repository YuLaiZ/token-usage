package collector

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"
)

func TestBuildDSHTitleAfterCut(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "session/title", 5, 1000, `{"title":"inherited"}`),
		dshTestEvent(t, "session/title", 11, 2000, `{"title":"own"}`),
		dshTestEvent(t, "assistant/message", 12, 3000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	decoded.Cut = 10
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "own" {
		t.Fatalf("title = %+v, want own", result.Sessions)
	}
}

func TestBuildDSHTitleLastWins(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "session/title", 1, 1000, `{"title":"first"}`),
		dshTestEvent(t, "session/title", 2, 2000, `{"title":"second"}`),
		dshTestEvent(t, "assistant/message", 3, 3000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "second" {
		t.Fatalf("title = %+v, want second", result.Sessions)
	}
}

func TestBuildDSHParentID(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "assistant/message", 1, 1000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	decoded.Header.ParentSession = "parent-session"
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].ParentID != "parent-session" {
		t.Fatalf("parent = %+v", result.Sessions)
	}
}

func TestBuildDSHCollectsCompactionSeparately(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "compaction/summary", 1, 1000,
			`{"compactionId":"c1","summary":"x","provider":"p","model":"m","usage":`+dshUsage100+`}`),
		dshTestEvent(t, "assistant/message", 2, 2000, dshMessageJSON(1, 1, dshUsage250, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Messages) != 1 || result.Messages[0].TotalTokens != 250 {
		t.Fatalf("messages = %+v, want only the assistant message", result.Messages)
	}
	if len(result.Compactions) != 1 || result.Compactions[0].message.TotalTokens != 100 ||
		result.Compactions[0].id != "dsh:compaction:c1" {
		t.Fatalf("compactions = %+v, want one 100-token summary", result.Compactions)
	}
}

func TestComputeDSHCutChain(t *testing.T) {
	events := []dshEvent{
		{Type: "session/end-seed", Seq: 15, Data: []byte(`{}`)},
		{Type: "session/end-seed", Seq: 593, Data: []byte(`{}`)},
		{Type: "session/end-seed", Seq: 993, Data: []byte(`{"inherited":true}`)},
		{Type: "session/end-seed", Seq: 1047, Data: []byte(`{"inherited":true}`)},
	}
	cut, all := computeDSHCut(events, true)
	if all || cut != 1047 {
		t.Fatalf("cut = %d all = %v, want 1047/false", cut, all)
	}
}

// dshTestSubagentDecoded 是带父会话的子会话解码结果，其余同 dshTestDecoded；
// 子会话的回退标题只在 ParentSession 非空时生效。
func dshTestSubagentDecoded(events ...dshEvent) *dshDecoded {
	decoded := dshTestDecoded(events...)
	decoded.Header.ParentSession = "session-p"
	return decoded
}

// 子会话没有 session/title 时回退到 descriptor 标签。
func TestBuildDSHSubagentTitleFromDescriptor(t *testing.T) {
	decoded := dshTestSubagentDecoded(
		dshTestEvent(t, "subagent/descriptor", 1, 1000, `{"label":"深度评审工作区"}`),
		dshTestEvent(t, "assistant/message", 2, 2000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "深度评审工作区" {
		t.Fatalf("title = %+v, want 深度评审工作区", result.Sessions)
	}
	if result.CompactionSession.Title != "深度评审工作区" {
		t.Fatalf("compaction title = %q, want same fallback", result.CompactionSession.Title)
	}
}

// session/title 与 descriptor 同时存在时 title 胜，与事件先后无关。
func TestBuildDSHTitleBeatsDescriptor(t *testing.T) {
	assistant := dshTestEvent(t, "assistant/message", 3, 3000, dshMessageJSON(1, 1, dshUsage100, "p", "m"))
	scenarios := []struct {
		name   string
		events []dshEvent
	}{
		{"title after descriptor", []dshEvent{
			dshTestEvent(t, "subagent/descriptor", 1, 1000, `{"label":"from-label"}`),
			dshTestEvent(t, "session/title", 2, 2000, `{"title":"from-title"}`),
		}},
		{"title before descriptor", []dshEvent{
			dshTestEvent(t, "session/title", 1, 1000, `{"title":"from-title"}`),
			dshTestEvent(t, "subagent/descriptor", 2, 2000, `{"label":"from-label"}`),
		}},
	}
	for _, scenario := range scenarios {
		result := buildDSHResult(dshTestSubagentDecoded(append(scenario.events, assistant)...))
		if len(result.Sessions) != 1 || result.Sessions[0].Title != "from-title" {
			t.Fatalf("%s: title = %+v, want from-title", scenario.name, result.Sessions)
		}
	}
}

// agent-message 委派任务：去掉引导前缀块，取剩余首个文本块并折叠换行。
func TestBuildDSHAgentMessageTaskTitle(t *testing.T) {
	content := `[{"type":"text","text":"Agent lead sent a message: "},` +
		`{"type":"text","text":"任务：深度评审\n工作区改动"},` +
		`{"type":"text","text":"Your final answer is delivered automatically if your parent is still online."}]`
	decoded := dshTestSubagentDecoded(
		dshTestEvent(t, "user/message", 1, 1000,
			`{"source":{"kind":"agent-message","senderSessionId":"session-p"},"content":`+content+`}`),
		dshTestEvent(t, "assistant/message", 2, 2000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "任务：深度评审 工作区改动" {
		t.Fatalf("title = %+v, want 任务：深度评审 工作区改动", result.Sessions)
	}
}

// agent-message 发送方不是父会话、runtime-context 来源都不算委派任务，标题为空。
// 外来消息带完整的前缀块与任务块：发送方校验一旦失效，任务块就会成为标题。
func TestBuildDSHForeignAgentMessageIgnored(t *testing.T) {
	decoded := dshTestSubagentDecoded(
		dshTestEvent(t, "user/message", 1, 1000,
			`{"source":{"kind":"agent-message","senderSessionId":"session-other"},"content":[`+
				`{"type":"text","text":"Agent other sent a message: "},{"type":"text","text":"not mine"}]}`),
		dshTestEvent(t, "user/message", 2, 2000,
			`{"source":{"kind":"runtime-context"},"content":[{"type":"text","text":"ctx"}]}`),
		dshTestEvent(t, "assistant/message", 3, 3000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "" {
		t.Fatalf("sessions = %+v, want one with empty title", result.Sessions)
	}
}

// 升级前形态：kind=user 的任务消息直接取其文本。
func TestBuildDSHLegacyUserTaskTitle(t *testing.T) {
	decoded := dshTestSubagentDecoded(
		dshTestEvent(t, "user/message", 1, 1000,
			`{"source":{"kind":"user"},"content":[{"type":"text","text":"修复标题回退"}]}`),
		dshTestEvent(t, "assistant/message", 2, 2000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "修复标题回退" {
		t.Fatalf("title = %+v, want 修复标题回退", result.Sessions)
	}
}

// 来源优先与首条优先：descriptor 胜过任务正文；无 descriptor 时取 seq 较小的第一条任务。
func TestBuildDSHFallbackPriorityAndFirstTask(t *testing.T) {
	first := `{"source":{"kind":"agent-message","senderSessionId":"session-p"},"content":[` +
		`{"type":"text","text":"Agent lead sent a message: "},{"type":"text","text":"第一条任务"}]}`
	second := `{"source":{"kind":"agent-message","senderSessionId":"session-p"},"content":[` +
		`{"type":"text","text":"Agent lead sent a message: "},{"type":"text","text":"第二条任务"}]}`

	decoded := dshTestSubagentDecoded(
		dshTestEvent(t, "user/message", 1, 1000, first),
		dshTestEvent(t, "subagent/descriptor", 2, 2000, `{"label":"任务标签"}`),
		dshTestEvent(t, "assistant/message", 3, 3000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "任务标签" {
		t.Fatalf("title = %+v, want 任务标签", result.Sessions)
	}

	decoded = dshTestSubagentDecoded(
		dshTestEvent(t, "user/message", 1, 1000, first),
		dshTestEvent(t, "user/message", 2, 2000, second),
		dshTestEvent(t, "assistant/message", 3, 3000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result = buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "第一条任务" {
		t.Fatalf("title = %+v, want 第一条任务", result.Sessions)
	}
}

// 切点前的 title/descriptor/任务都不参与回退，切点后的来源正常生效。
func TestBuildDSHFallbackRespectsCut(t *testing.T) {
	inherited := []dshEvent{
		dshTestEvent(t, "session/title", 5, 1000, `{"title":"inherited"}`),
		dshTestEvent(t, "subagent/descriptor", 6, 2000, `{"label":"inherited-label"}`),
		dshTestEvent(t, "user/message", 7, 3000,
			`{"source":{"kind":"user"},"content":[{"type":"text","text":"inherited-task"}]}`),
	}

	decoded := dshTestSubagentDecoded(append(inherited,
		dshTestEvent(t, "subagent/descriptor", 11, 4000, `{"label":"own-label"}`),
		dshTestEvent(t, "assistant/message", 12, 5000, dshMessageJSON(1, 1, dshUsage100, "p", "m")))...)
	decoded.Cut = 10
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "own-label" {
		t.Fatalf("title = %+v, want own-label", result.Sessions)
	}

	decoded = dshTestSubagentDecoded(append(inherited,
		dshTestEvent(t, "assistant/message", 12, 5000, dshMessageJSON(1, 1, dshUsage100, "p", "m")))...)
	decoded.Cut = 10
	result = buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "" {
		t.Fatalf("title = %+v, want empty", result.Sessions)
	}
}

// 主会话（无 parentSession）不做任何回退。
func TestBuildDSHMainSessionNoFallback(t *testing.T) {
	decoded := dshTestDecoded(
		dshTestEvent(t, "subagent/descriptor", 1, 1000, `{"label":"should-not-apply"}`),
		dshTestEvent(t, "user/message", 2, 2000,
			`{"source":{"kind":"user"},"content":[{"type":"text","text":"should-not-apply"}]}`),
		dshTestEvent(t, "assistant/message", 3, 3000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "" {
		t.Fatalf("title = %+v, want empty", result.Sessions)
	}
}

// 多条 descriptor：非空后者覆盖前者，纯空白不覆盖已有值。
func TestBuildDSHDescriptorLastNonEmptyWins(t *testing.T) {
	decoded := dshTestSubagentDecoded(
		dshTestEvent(t, "subagent/descriptor", 1, 1000, `{"label":"first-label"}`),
		dshTestEvent(t, "subagent/descriptor", 2, 2000, `{"label":"   "}`),
		dshTestEvent(t, "assistant/message", 3, 3000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "first-label" {
		t.Fatalf("title = %+v, want first-label", result.Sessions)
	}

	decoded = dshTestSubagentDecoded(
		dshTestEvent(t, "subagent/descriptor", 1, 1000, `{"label":"first-label"}`),
		dshTestEvent(t, "subagent/descriptor", 2, 2000, `{"label":"   "}`),
		dshTestEvent(t, "subagent/descriptor", 3, 3000, `{"label":"second-label"}`),
		dshTestEvent(t, "assistant/message", 4, 4000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result = buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "second-label" {
		t.Fatalf("title = %+v, want second-label", result.Sessions)
	}
}

// dshSingleLineTitle：空白折叠、宽度截断与截断边界。
func TestDSHSingleLineTitle(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"blank", "   \t\n  ", ""},
		{"collapse", "  a\tb\nc  ", "a b c"},
		{"cjk over limit", strings.Repeat("汉", 60), strings.Repeat("汉", 50)},
		{"ascii at limit", strings.Repeat("x", 100), strings.Repeat("x", 100)},
		{"ascii over limit", strings.Repeat("x", 101), strings.Repeat("x", 100)},
		{"cut before cjk", strings.Repeat("x", 99) + "汉", strings.Repeat("x", 99)},
		{"cut inside ascii run", strings.Repeat("汉", 49) + "xxx", strings.Repeat("汉", 49) + "xx"},
	}
	for _, tc := range cases {
		if got := dshSingleLineTitle(tc.in); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	// 混排截断必须落在字符边界：结果合法、宽度不超限且是原文前缀。
	for _, in := range []string{
		"a汉b汉" + strings.Repeat("字", 30) + "tail",
		strings.Repeat("汉", 40) + strings.Repeat("x", 25),
		strings.Repeat("x", 50) + strings.Repeat("汉", 30),
	} {
		got := dshSingleLineTitle(in)
		if !utf8.ValidString(got) || runewidth.StringWidth(got) > 100 || !strings.HasPrefix(in, got) {
			t.Errorf("mixed %q: got %q width %d", in, got, runewidth.StringWidth(got))
		}
	}
}

// dshDelegatedTaskText：来源判定与文本块提取的失败路径都返回空串。
func TestDSHDelegatedTaskText(t *testing.T) {
	cases := []struct {
		name string
		data string
		want string
	}{
		{"bad json", `not-json`, ""},
		{"source missing", `{"content":[{"type":"text","text":"x"}]}`, ""},
		{"other kind", `{"source":{"kind":"runtime-context"},"content":[{"type":"text","text":"x"}]}`, ""},
		{"agent-message no text after prefix",
			`{"source":{"kind":"agent-message","senderSessionId":"p"},"content":[` +
				`{"type":"text","text":"Agent x sent a message: "},{"type":"image","url":"u"}]}`, ""},
		{"content null", `{"source":{"kind":"user"},"content":null}`, ""},
		{"user takes first text",
			`{"source":{"kind":"user"},"content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]}`, "first"},
		{"agent-message image after prefix",
			`{"source":{"kind":"agent-message","senderSessionId":"p"},"content":[` +
				`{"type":"text","text":"Agent lead sent a message: "},{"type":"image","url":"u"},` +
				`{"type":"text","text":"Your final answer is delivered automatically if your parent is still online."}]}`, ""},
		{"agent-message blank after prefix",
			`{"source":{"kind":"agent-message","senderSessionId":"p"},"content":[` +
				`{"type":"text","text":"Agent lead sent a message: "},{"type":"text","text":"   "},` +
				`{"type":"text","text":"Your final answer is delivered automatically if your parent is still online."}]}`, ""},
		{"user first block not text",
			`{"source":{"kind":"user"},"content":[{"type":"image","url":"u"},` +
				`{"type":"text","text":"Your final answer is delivered automatically if your parent is still online."}]}`, ""},
	}
	for _, tc := range cases {
		event := dshEvent{Data: []byte(tc.data)}
		if got := dshDelegatedTaskText(event, "p"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// AllInherited 时跳过所有事件，不取任何回退来源。
func TestBuildDSHAllInheritedNoFallbackTitle(t *testing.T) {
	decoded := dshTestSubagentDecoded(
		dshTestEvent(t, "subagent/descriptor", 1, 1000, `{"label":"inherited-label"}`),
		dshTestEvent(t, "assistant/message", 2, 2000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	decoded.AllInherited = true
	result := buildDSHResult(decoded)
	if result.CompactionSession.Title != "" {
		t.Fatalf("compaction title = %q, want empty", result.CompactionSession.Title)
	}
	if len(result.Sessions) != 0 {
		t.Fatalf("sessions = %+v, want none", result.Sessions)
	}
}

// 任务首块是图片时不越过它取引导文字，标题为空；首条能产出文本的任务胜出。
func TestBuildDSHNontextTaskTitle(t *testing.T) {
	nudge := "Your final answer is delivered automatically if your parent is still online."
	agentMessage := func(seq int64, blocks string) dshEvent {
		return dshTestEvent(t, "user/message", seq, seq*1000,
			`{"source":{"kind":"agent-message","senderSessionId":"session-p"},"content":[`+
				`{"type":"text","text":"Agent lead sent a message: "},`+blocks+`]}`)
	}

	decoded := dshTestSubagentDecoded(
		agentMessage(1, `{"type":"image","url":"u"},{"type":"text","text":"`+nudge+`"}`),
		dshTestEvent(t, "assistant/message", 2, 2000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
	)
	result := buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "" {
		t.Fatalf("title = %+v, want empty", result.Sessions)
	}

	decoded = dshTestSubagentDecoded(
		agentMessage(1, `{"type":"image","url":"u"},{"type":"text","text":"`+nudge+`"}`),
		dshTestEvent(t, "assistant/message", 2, 2000, dshMessageJSON(1, 1, dshUsage100, "p", "m")),
		agentMessage(3, `{"type":"text","text":"复核结论"}`),
	)
	result = buildDSHResult(decoded)
	if len(result.Sessions) != 1 || result.Sessions[0].Title != "复核结论" {
		t.Fatalf("title = %+v, want 复核结论", result.Sessions)
	}
}
