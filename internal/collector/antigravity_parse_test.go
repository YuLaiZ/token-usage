package collector

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// agyPTBaseSec 是测试用基准时刻：2026-11-27T10:00:00Z 的 Unix 秒。
const agyPTBaseSec = int64(1795773600)

// agyPTTime 生成基准时刻加 offsetSec 秒后的 RFC3339 时间串。
func agyPTTime(offsetSec int) string {
	return time.Unix(agyPTBaseSec+int64(offsetSec), 0).UTC().Format(time.RFC3339)
}

// agyPTMs 生成基准时刻加 offsetSec 秒后的 Unix 毫秒值。
func agyPTMs(offsetSec int) int64 {
	return (agyPTBaseSec + int64(offsetSec)) * 1000
}

// agyTL 把字段 map 编码为一行 JSON 文本（不含行尾换行）；未给出的字段即缺省。
func agyTL(t *testing.T, fields map[string]any) string {
	t.Helper()
	b, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("构造 JSONL 行失败: %v", err)
	}
	return string(b)
}

// agyTLUser 构造一条 USER_INPUT 行；hist 为 true 时带 is_historical_step 标记。
func agyTLUser(t *testing.T, step int, ts string, text string, hist bool) string {
	t.Helper()
	fields := map[string]any{
		"step_index":   step,
		"source":       "user",
		"type":         "USER_INPUT",
		"status":       "DONE",
		"created_at":   ts,
		"content":      text,
		"total_tokens": 0,
	}
	if hist {
		fields["is_historical_step"] = true
	}
	return agyTL(t, fields)
}

// agyTLPlan 构造一条 PLANNER_RESPONSE 行；total 为 nil 时不写 total_tokens 字段。
func agyTLPlan(t *testing.T, step int, ts string, status string, model string, in, out, cacheRead int64, total any) string {
	t.Helper()
	fields := map[string]any{
		"step_index":        step,
		"source":            "planner",
		"type":              "PLANNER_RESPONSE",
		"status":            status,
		"created_at":        ts,
		"model":             model,
		"input_tokens":      in,
		"output_tokens":     out,
		"cache_read_tokens": cacheRead,
	}
	if total != nil {
		fields["total_tokens"] = total
	}
	return agyTL(t, fields)
}

// agyTLHistPlan 构造一条带 is_historical_step 标记的 PLANNER_RESPONSE 克隆行。
func agyTLHistPlan(t *testing.T, step int, ts string, model string, in, out, cacheRead int64) string {
	t.Helper()
	return agyTL(t, map[string]any{
		"step_index":         step,
		"source":             "planner",
		"type":               "PLANNER_RESPONSE",
		"status":             "DONE",
		"created_at":         ts,
		"model":              model,
		"input_tokens":       in,
		"output_tokens":      out,
		"cache_read_tokens":  cacheRead,
		"is_historical_step": true,
	})
}

// agyPTRun 用多行文本构造流并执行完整解析；conversationID 固定 conv-test。
func agyPTRun(t *testing.T, body string, maxLine int, trailing bool) (agyParsedTranscript, FileScanStatus) {
	t.Helper()
	parsed, status, err := parseAgyTranscriptStream(
		context.Background(), "conv-test", strings.NewReader(body), maxLine, trailing)
	if err != nil {
		t.Fatalf("解析不应报错: %v", err)
	}
	return parsed, status
}

// agyPTLines 把多行拼成标准 JSONL 正文（行间 \n、行尾 \n）。
func agyPTLines(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

// agyPTSetting 按轨迹格式构造 Model Selection 设置变更块。
func agyPTSetting(from, to string) string {
	return "<USER_SETTINGS_CHANGE>\nThe user changed setting `Model Selection` from " +
		from + " to " + to + ".\n</USER_SETTINGS_CHANGE>"
}

func TestAntigravityParseExtractTextContent(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"字符串", `" hello "`, " hello "},
		{"text 对象", `{"text":"x"}`, "x"},
		{"数组混合", `["a", {"text":"b"}, 3]`, "ab"},
		{"无 text 的对象", `{"foo":1}`, ""},
		{"数字", `42`, ""},
		{"null 字面量", `null`, ""},
		{"空字节", ``, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractAgyTextContent(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("extractAgyTextContent(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestAntigravityParsePromptTitle(t *testing.T) {
	userRequestWrapped := "<USER_REQUEST>\n这是用于测试token的会话\n</USER_REQUEST>\n" +
		"<ADDITIONAL_METADATA>\nThe current local time is: 2026-11-27T18:06:08+08:00.\n</ADDITIONAL_METADATA>\n" +
		"<USER_SETTINGS_CHANGE>\nThe user changed setting `Model Selection` from None to Gemini 4 Hydrogen (Low). " +
		"No need to comment on this change if the user doesn't ask about it.\n</USER_SETTINGS_CHANGE>"
	longText := strings.Repeat("字", 81)
	cases := []struct {
		name string
		text string
		want string
	}{
		{"USER_REQUEST 包装只取正文", userRequestWrapped, "这是用于测试token的会话"},
		{"小写 user_request 包装", "<user_request>\n帮我\n看看\n</user_request>", "帮我 看看"},
		{"t3_code_instructions 块剥离", "<t3_code_instructions>do stuff</t3_code_instructions>\n请帮我写代码", "请帮我写代码"},
		{"裸文本原样", "直接提问", "直接提问"},
		{"多行折叠为单空格", "第一行\n第二行\t第三行", "第一行 第二行 第三行"},
		{"按 rune 截断到 80", longText, strings.Repeat("字", 80)},
		{"空串", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractAgyPromptTitle(tc.text); got != tc.want {
				t.Fatalf("extractAgyPromptTitle = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAntigravityParseModelSelection(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"常规设置", strings.Replace(agyPTSetting("None", "Gemini 4 Hydrogen (Low)"), ".\n", ". No need to comment.\n", 1), "Gemini 4 Hydrogen (Low)"},
		{"句尾紧贴换行", agyPTSetting("A", "Orchestrator (Carbon)"), "Orchestrator (Carbon)"},
		{"设置为 None", agyPTSetting("Gemini 3.8 Flash (High)", "None"), ""},
		{"普通提问", "Explain how Model Selection is synced to the other IDE.", ""},
		{"正文中的设置示例", "<user_request>" + agyPTSetting("A", "Example") + "</user_request>", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseAgyModelSelection(tc.text); got != tc.want {
				t.Fatalf("parseAgyModelSelection = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAntigravityParseBasicSession(t *testing.T) {
	body := agyPTLines(
		agyTLUser(t, 0, agyPTTime(0), "<USER_REQUEST>\n会话一开场提问\n</USER_REQUEST>", false),
		agyTLPlan(t, 1, agyPTTime(1), "DONE", "gemini-4-hydrogen-low", 16244, 49, 0, nil),
		agyTLUser(t, 2, agyPTTime(2), "<USER_REQUEST>\n第二轮提问\n</USER_REQUEST>", false),
		agyTLPlan(t, 3, agyPTTime(3), "DONE", "gemini-4-hydrogen-low", 2179, 162, 14195, int64(17115)),
	)
	parsed, status := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 2 {
		t.Fatalf("Steps 应为 2 条, got %d: %+v", len(parsed.Steps), parsed.Steps)
	}
	s1, s3 := parsed.Steps[0], parsed.Steps[1]
	if !strings.HasPrefix(s1.MessageID, "conv-test:step:1:at:") || !strings.HasPrefix(s3.MessageID, "conv-test:step:3:at:") {
		t.Fatalf("MessageID 不符: %q / %q", s1.MessageID, s3.MessageID)
	}
	for _, s := range parsed.Steps {
		if s.Epoch != 0 || s.Pruned {
			t.Fatalf("step %d 应为 epoch 0 且未剪枝: %+v", s.StepIndex, s)
		}
	}
	if s1.TotalTokens != 16293 {
		t.Fatalf("step1 TotalTokens = %d, want 16293", s1.TotalTokens)
	}
	if s3.TotalTokens != 17115 {
		t.Fatalf("step3 TotalTokens 应取行内指定值 17115, got %d", s3.TotalTokens)
	}
	if parsed.FirstTS != agyPTMs(0) || parsed.LastTS != agyPTMs(3) {
		t.Fatalf("FirstTS/LastTS = %d/%d, want %d/%d",
			parsed.FirstTS, parsed.LastTS, agyPTMs(0), agyPTMs(3))
	}
	if parsed.HasRunning {
		t.Fatal("HasRunning 应为 false")
	}
	if parsed.FirstPrompt != "会话一开场提问" {
		t.Fatalf("FirstPrompt = %q", parsed.FirstPrompt)
	}
	if s1.TS != agyPTMs(1) || s1.Status != "DONE" || s1.LineModel != "gemini-4-hydrogen-low" {
		t.Fatalf("step1 元数据不符: %+v", s1)
	}
	if status.BadLines != 0 || status.FirstBadLine != 0 || status.FirstBadErr != nil ||
		status.OversizedLines != 0 || !status.TrailingNewline {
		t.Fatalf("status 应为干净完整解析: %+v", status)
	}
}

func TestAntigravityParseRewindEpoch(t *testing.T) {
	model := "gemini-4-hydrogen-low"
	body := agyPTLines(
		agyTLUser(t, 0, agyPTTime(0), agyPTSetting("None", "Gemini 4 Hydrogen (Low)"), false),
		agyTLPlan(t, 1, agyPTTime(1), "DONE", model, 16244, 49, 0, nil),
		agyTLUser(t, 2, agyPTTime(2), "<USER_REQUEST>\n撤回前第二轮\n</USER_REQUEST>", false),
		agyTLPlan(t, 3, agyPTTime(3), "DONE", model, 2179, 162, 14195, nil),
		agyTLPlan(t, 5, agyPTTime(4), "DONE", model, 2441, 70, 14325, nil),
		agyTLPlan(t, 7, agyPTTime(5), "DONE", model, 2248, 37, 14717, nil),
		agyTLUser(t, 8, agyPTTime(6), "<USER_REQUEST>\n第三轮提问\n</USER_REQUEST>", false),
		agyTLPlan(t, 9, agyPTTime(7), "DONE", model, 2160, 39, 14916, int64(17115)),
		// 用户撤回到 step 8 重发：撤回前后的模型请求都已真实计费，分属两个纪元。
		agyTLUser(t, 8, agyPTTime(8), "<USER_REQUEST>\n第三轮提问\n</USER_REQUEST>", false),
		agyTLPlan(t, 9, agyPTTime(9), "DONE", model, 2056, 31, 15027, int64(17114)),
	)
	parsed, status := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 6 {
		t.Fatalf("Steps 应为 6 条, got %d: %+v", len(parsed.Steps), parsed.Steps)
	}
	wantIDs := []string{
		"conv-test:step:1", "conv-test:step:3", "conv-test:step:5",
		"conv-test:step:7", "conv-test:step:9", "conv-test:rewind:1:step:9",
	}
	wantPruned := []bool{false, false, false, false, true, false}
	wantTotal := []int64{16293, 16536, 16836, 17002, 17115, 17114}
	var sum int64
	for i, s := range parsed.Steps {
		if !strings.HasPrefix(s.MessageID, wantIDs[i]+":at:") {
			t.Fatalf("Steps[%d].MessageID = %q, want %q", i, s.MessageID, wantIDs[i])
		}
		if s.Pruned != wantPruned[i] {
			t.Fatalf("Steps[%d].Pruned = %v, want %v", i, s.Pruned, wantPruned[i])
		}
		if s.TotalTokens != wantTotal[i] {
			t.Fatalf("Steps[%d].TotalTokens = %d, want %d", i, s.TotalTokens, wantTotal[i])
		}
		if s.Epoch != i/5 {
			t.Fatalf("Steps[%d].Epoch = %d, want %d", i, s.Epoch, i/5)
		}
		if s.InheritedModel != "Gemini 4 Hydrogen (Low)" {
			t.Fatalf("Steps[%d].InheritedModel = %q", i, s.InheritedModel)
		}
		sum += s.TotalTokens
	}
	if sum != 100896 {
		t.Fatalf("TotalTokens 总和 = %d, want 100896", sum)
	}
	if parsed.HasRunning || status.BadLines != 0 {
		t.Fatalf("应无悬空步与坏行: HasRunning=%v BadLines=%d", parsed.HasRunning, status.BadLines)
	}
	if parsed.FirstTS != agyPTMs(0) || parsed.LastTS != agyPTMs(9) {
		t.Fatalf("FirstTS/LastTS = %d/%d, want %d/%d",
			parsed.FirstTS, parsed.LastTS, agyPTMs(0), agyPTMs(9))
	}
}

func TestAntigravityParseMultiRewindLadder(t *testing.T) {
	model := "gemini-4-hydrogen-low"
	question := func(n int) string {
		return "<USER_REQUEST>\n第" + string(rune('0'+n)) + "轮提问\n</USER_REQUEST>"
	}
	body := agyPTLines(
		agyTLUser(t, 0, agyPTTime(0), question(0), false),
		agyTLPlan(t, 1, agyPTTime(1), "DONE", model, 1001, 11, 0, nil),
		agyTLUser(t, 2, agyPTTime(2), question(2), false),
		agyTLPlan(t, 3, agyPTTime(3), "DONE", model, 1002, 12, 0, nil),
		agyTLUser(t, 4, agyPTTime(4), question(4), false),
		agyTLPlan(t, 5, agyPTTime(5), "DONE", model, 1003, 13, 0, nil),
		agyTLPlan(t, 7, agyPTTime(6), "DONE", model, 1004, 14, 0, nil),
		agyTLPlan(t, 9, agyPTTime(7), "DONE", model, 1005, 15, 0, nil),
		// 阶梯回退一：撤回到 step 4 重发。
		agyTLUser(t, 4, agyPTTime(8), question(4), false),
		agyTLPlan(t, 5, agyPTTime(9), "DONE", model, 1006, 16, 0, nil),
		agyTLPlan(t, 7, agyPTTime(10), "DONE", model, 1007, 17, 0, nil),
		// 阶梯回退二：继续撤回到 step 2。
		agyTLUser(t, 2, agyPTTime(11), question(2), false),
		agyTLPlan(t, 3, agyPTTime(12), "DONE", model, 1008, 18, 0, nil),
		agyTLPlan(t, 5, agyPTTime(13), "DONE", model, 1009, 19, 0, nil),
	)
	parsed, _ := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 9 {
		t.Fatalf("Steps 应为 9 条, got %d: %+v", len(parsed.Steps), parsed.Steps)
	}
	wantIDs := []string{
		"conv-test:step:1", "conv-test:step:3", "conv-test:step:5",
		"conv-test:step:7", "conv-test:step:9",
		"conv-test:rewind:1:step:5", "conv-test:rewind:1:step:7",
		"conv-test:rewind:2:step:3", "conv-test:rewind:2:step:5",
	}
	wantPruned := []bool{false, true, true, true, true, true, true, false, false}
	seen := map[string]bool{}
	for i, s := range parsed.Steps {
		if !strings.HasPrefix(s.MessageID, wantIDs[i]+":at:") {
			t.Fatalf("Steps[%d].MessageID = %q, want %q", i, s.MessageID, wantIDs[i])
		}
		if seen[s.MessageID] {
			t.Fatalf("MessageID %q 重复出现", s.MessageID)
		}
		seen[s.MessageID] = true
		if s.Pruned != wantPruned[i] {
			t.Fatalf("Steps[%d](%s).Pruned = %v, want %v", i, s.MessageID, s.Pruned, wantPruned[i])
		}
	}
	if len(seen) != 9 {
		t.Fatalf("每个前缀步应只出现一次, got %d 个不同 ID", len(seen))
	}
}

func TestAntigravityParseHistoricalCloneSteps(t *testing.T) {
	// 克隆步里的模型设置属于父会话，分叉出的会话继承了它：首条真实请求即使
	// 行内缺 model 也要能继承到；父会话自己的撤回同样会作废被覆盖的设置。
	settingA := agyPTSetting("None", "Gemini 4 Hydrogen (Low)")
	settingB := agyPTSetting("Gemini 4 Hydrogen (Low)", "Orchestrator (Carbon)")
	body := agyPTLines(
		// /fork 克隆回放：全部 is_historical_step，含父会话自己的撤回（UI(2) 重复）。
		agyTLUser(t, 0, agyPTTime(0), "<USER_REQUEST>\n历史提问零\n</USER_REQUEST>\n"+settingA, true),
		agyTLHistPlan(t, 1, agyPTTime(1), "gemini-4-hydrogen-low", 9001, 91, 0),
		agyTLUser(t, 2, agyPTTime(2), "<USER_REQUEST>\n历史提问二\n</USER_REQUEST>\n"+settingB, true),
		agyTLHistPlan(t, 3, agyPTTime(3), "gemini-4-hydrogen-low", 9002, 92, 0),
		agyTLUser(t, 2, agyPTTime(4), "<USER_REQUEST>\n历史提问二重发\n</USER_REQUEST>", true),
		// 克隆点之后的真实步。
		agyTLUser(t, 2, agyPTTime(5), "<USER_REQUEST>\n真实提问二\n</USER_REQUEST>", false),
		agyTLPlan(t, 3, agyPTTime(6), "DONE", "", 1200, 30, 5000, nil),
		agyTLPlan(t, 5, agyPTTime(7), "DONE", "m2", 1300, 40, 5000, nil),
	)
	parsed, _ := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 2 {
		t.Fatalf("Steps 应恰为真实步 3 与 5 共 2 条, got %d: %+v", len(parsed.Steps), parsed.Steps)
	}
	for _, s := range parsed.Steps {
		if s.Epoch != 0 || s.Pruned {
			t.Fatalf("真实步应属 epoch 0 且未剪枝: %+v", s)
		}
	}
	if !strings.HasPrefix(parsed.Steps[0].MessageID, "conv-test:step:3:at:") ||
		!strings.HasPrefix(parsed.Steps[1].MessageID, "conv-test:step:5:at:") {
		t.Fatalf("MessageID 不符: %q / %q", parsed.Steps[0].MessageID, parsed.Steps[1].MessageID)
	}
	// 行内缺 model 的真实步继承父会话在 step 0 的设置；step 2 上被父会话撤回
	// 作废的 Orchestrator 设置不得泄漏到新会话。
	if s := parsed.Steps[0]; s.LineModel != "" || s.InheritedModel != "Gemini 4 Hydrogen (Low)" {
		t.Fatalf("真实 step3 模型继承不符: %+v", s)
	}
	if s := parsed.Steps[1]; s.LineModel != "m2" || s.InheritedModel != "Gemini 4 Hydrogen (Low)" {
		t.Fatalf("真实 step5 模型继承不符: %+v", s)
	}
	if parsed.FirstPrompt != "真实提问二" {
		t.Fatalf("FirstPrompt 应取真实 UI 文本, got %q", parsed.FirstPrompt)
	}
	if parsed.FirstTS != agyPTMs(5) || parsed.LastTS != agyPTMs(7) {
		t.Fatalf("FirstTS/LastTS 应取真实步时间: %d/%d", parsed.FirstTS, parsed.LastTS)
	}
}

func TestAntigravityParseAllHistoricalEmpty(t *testing.T) {
	body := agyPTLines(
		agyTLUser(t, 0, agyPTTime(0), "<USER_REQUEST>\n克隆提问兜底\n</USER_REQUEST>", true),
		agyTLHistPlan(t, 1, agyPTTime(1), "gemini-4-hydrogen-low", 9001, 91, 0),
		agyTLUser(t, 2, agyPTTime(2), "<USER_REQUEST>\n克隆第二轮\n</USER_REQUEST>", true),
		agyTLHistPlan(t, 3, agyPTTime(3), "gemini-4-hydrogen-low", 9002, 92, 0),
	)
	parsed, _ := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 0 {
		t.Fatalf("全克隆会话不应产出 Steps, got %+v", parsed.Steps)
	}
	if parsed.FirstPrompt != "克隆提问兜底" {
		t.Fatalf("FirstPrompt 应回退取历史 UI 文本, got %q", parsed.FirstPrompt)
	}
	if parsed.FirstTS != agyPTMs(0) || parsed.LastTS != agyPTMs(3) {
		t.Fatalf("FirstTS/LastTS 应用历史步时间兜底: %d/%d", parsed.FirstTS, parsed.LastTS)
	}
}

func TestAntigravityParseStatusRewrite(t *testing.T) {
	model := "gemini-4-hydrogen-low"
	t.Run("RUNNING 后 DONE 只计一条", func(t *testing.T) {
		body := agyPTLines(
			agyTLUser(t, 0, agyPTTime(0), "<USER_REQUEST>\n提问\n</USER_REQUEST>", false),
			agyTLPlan(t, 1, agyPTTime(1), "RUNNING", model, 0, 0, 0, nil),
			agyTLPlan(t, 1, agyPTTime(2), "DONE", model, 16244, 49, 0, nil),
		)
		parsed, status := agyPTRun(t, body, maxJSONLLineSize, true)
		if len(parsed.Steps) != 1 || parsed.Steps[0].Status != "DONE" {
			t.Fatalf("应只产出 1 条 DONE 步: %+v", parsed.Steps)
		}
		if parsed.HasRunning || status.BadLines != 0 {
			t.Fatalf("HasRunning=%v BadLines=%d", parsed.HasRunning, status.BadLines)
		}
	})
	t.Run("同轮计数重写取后值", func(t *testing.T) {
		body := agyPTLines(
			agyTLPlan(t, 1, agyPTTime(1), "DONE", model, 10, 5, 0, nil),
			agyTLPlan(t, 1, agyPTTime(2), "DONE", model, 11, 6, 0, nil),
		)
		parsed, _ := agyPTRun(t, body, maxJSONLLineSize, true)
		if len(parsed.Steps) != 1 {
			t.Fatalf("应只产出 1 条: %+v", parsed.Steps)
		}
		if parsed.Steps[0].InputTokens != 11 || parsed.Steps[0].OutputTokens != 6 {
			t.Fatalf("应取后写值 11/6: %+v", parsed.Steps[0])
		}
	})
	t.Run("其他步仍 RUNNING 时 HasRunning 为真", func(t *testing.T) {
		body := agyPTLines(
			agyTLPlan(t, 1, agyPTTime(1), "RUNNING", model, 0, 0, 0, nil),
			agyTLPlan(t, 3, agyPTTime(2), "RUNNING", model, 0, 0, 0, nil),
			agyTLPlan(t, 1, agyPTTime(3), "ERROR", model, 7822, 161, 310704, nil),
		)
		parsed, _ := agyPTRun(t, body, maxJSONLLineSize, true)
		if len(parsed.Steps) != 1 || parsed.Steps[0].StepIndex != 1 {
			t.Fatalf("应只产出 step1: %+v", parsed.Steps)
		}
		if !parsed.HasRunning {
			t.Fatal("step3 悬空 RUNNING, HasRunning 应为 true")
		}
	})
	t.Run("无 step_index 的 RUNNING 悬空", func(t *testing.T) {
		line := agyTL(t, map[string]any{
			"type": "PLANNER_RESPONSE", "status": "RUNNING",
			"created_at": agyPTTime(1), "model": model,
			"input_tokens": 10, "output_tokens": 5,
		})
		parsed, _ := agyPTRun(t, line+"\n", maxJSONLLineSize, true)
		if len(parsed.Steps) != 0 {
			t.Fatalf("不应产出 Steps: %+v", parsed.Steps)
		}
		if !parsed.HasRunning {
			t.Fatal("HasRunning 应为 true")
		}
	})
}

func TestAntigravityParseStreamErrorRetry(t *testing.T) {
	body := agyPTLines(
		// 断流错误：ERROR 且 token 非零，是真实消耗配额的请求，必须计入。
		agyTLPlan(t, 84, agyPTTime(1), "ERROR", "gemini-4-hydrogen-low", 7822, 161, 310704, nil),
		agyTL(t, map[string]any{
			"type": "ERROR_MESSAGE", "status": "ERROR",
			"created_at": agyPTTime(2), "content": "stream broken",
		}),
		agyTLPlan(t, 86, agyPTTime(3), "DONE", "gemini-4-hydrogen-low", 2049, 100, 316477, nil),
	)
	parsed, _ := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 2 {
		t.Fatalf("Steps 应为 2 条, got %d: %+v", len(parsed.Steps), parsed.Steps)
	}
	if parsed.Steps[0].StepIndex != 84 || parsed.Steps[0].Status != "ERROR" {
		t.Fatalf("step84 应保留 ERROR 终态: %+v", parsed.Steps[0])
	}
	if parsed.Steps[1].StepIndex != 86 || parsed.Steps[1].Status != "DONE" {
		t.Fatalf("step86 应为 DONE: %+v", parsed.Steps[1])
	}
	if parsed.Steps[0].TotalTokens != 7822+161+310704 {
		t.Fatalf("step84 TotalTokens = %d, want %d",
			parsed.Steps[0].TotalTokens, 7822+161+310704)
	}
}

func TestAntigravityParseZeroAndMissingFields(t *testing.T) {
	body := agyPTLines(
		agyTLPlan(t, 1, agyPTTime(1), "DONE", "m", 0, 0, 0, nil),
		agyTLPlan(t, 1, agyPTTime(2), "DONE", "m", 0, 0, 0, int64(0)),
		// 非零 token 但缺 step_index：计入坏行。
		agyTL(t, map[string]any{
			"type": "PLANNER_RESPONSE", "status": "DONE", "created_at": agyPTTime(3),
			"model": "m", "input_tokens": 100, "output_tokens": 10,
		}),
		// 非零 token 但 created_at 非法：计入坏行。
		agyTLPlan(t, 3, "not-a-time", "DONE", "m", 200, 20, 0, nil),
		agyTLPlan(t, 4, agyPTTime(4), "DONE", "m", 300, 30, 0, nil),
	)
	parsed, status := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 1 || parsed.Steps[0].StepIndex != 4 {
		t.Fatalf("应只产出合法的 step4: %+v", parsed.Steps)
	}
	if status.BadLines != 2 {
		t.Fatalf("BadLines = %d, want 2", status.BadLines)
	}
	if status.FirstBadLine != 3 {
		t.Fatalf("FirstBadLine = %d, want 3（首个坏行）", status.FirstBadLine)
	}
	if status.FirstBadErr == nil {
		t.Fatal("FirstBadErr 不应为 nil")
	}
}

func TestAntigravityParseTrailingHalfLine(t *testing.T) {
	first := agyTLPlan(t, 1, agyPTTime(1), "DONE", "m", 100, 10, 0, nil)
	second := agyTLPlan(t, 2, agyPTTime(2), "DONE", "m", 200, 20, 0, nil)

	t.Run("尾行无换行按半行丢弃", func(t *testing.T) {
		parsed, status := agyPTRun(t, first+"\n"+second, maxJSONLLineSize, false)
		if len(parsed.Steps) != 1 || parsed.Steps[0].StepIndex != 1 {
			t.Fatalf("半行应被丢弃, 只产出第 1 行: %+v", parsed.Steps)
		}
		if status.TrailingNewline {
			t.Fatal("TrailingNewline 应为 false")
		}
	})
	t.Run("尾行有换行正常产出", func(t *testing.T) {
		parsed, status := agyPTRun(t, first+"\n"+second+"\n", maxJSONLLineSize, true)
		if len(parsed.Steps) != 2 {
			t.Fatalf("两行都应产出: %+v", parsed.Steps)
		}
		if !status.TrailingNewline {
			t.Fatal("TrailingNewline 应为 true")
		}
	})
}

func TestAntigravityParseOversizedLine(t *testing.T) {
	huge := agyTLPlan(t, 1, agyPTTime(1), "DONE", strings.Repeat("m", 200), 100, 10, 0, nil)
	normal := agyTLPlan(t, 2, agyPTTime(2), "DONE", "m", 200, 20, 0, nil)
	// maxLine 需容得下带时间戳的正常行（约 180 字节），只放超长 model 的 huge 行出界。
	parsed, status := agyPTRun(t, agyPTLines(huge, normal), 256, true)

	if status.OversizedLines != 1 {
		t.Fatalf("OversizedLines = %d, want 1", status.OversizedLines)
	}
	if status.BadLines != 1 {
		t.Fatalf("超限行应计入 BadLines 1, got %d", status.BadLines)
	}
	if len(parsed.Steps) != 1 || parsed.Steps[0].StepIndex != 2 {
		t.Fatalf("正常行应照常产出: %+v", parsed.Steps)
	}
}

func TestAntigravityParseOversizedPendingFlush(t *testing.T) {
	// maxLine 需容得下带时间戳的正常行（约 180 字节），只放超长 model 的 huge 行出界。
	huge := agyTLPlan(t, 9, agyPTTime(9), "DONE", strings.Repeat("m", 200), 900, 90, 0, nil)
	first := agyTLPlan(t, 1, agyPTTime(1), "DONE", "m", 100, 10, 0, nil)
	third := agyTLPlan(t, 3, agyPTTime(3), "DONE", "m", 300, 30, 0, nil)

	t.Run("尾行超长且无换行不丢倒数第二条", func(t *testing.T) {
		parsed, status := agyPTRun(t, first+"\n"+huge, 256, false)
		if len(parsed.Steps) != 1 || parsed.Steps[0].StepIndex != 1 {
			t.Fatalf("超限尾行前的完整行应照常产出: %+v", parsed.Steps)
		}
		if status.OversizedLines != 1 || status.BadLines != 1 || status.FirstBadLine != 2 {
			t.Fatalf("超限行应计入坏行: Oversized=%d Bad=%d FirstBadLine=%d",
				status.OversizedLines, status.BadLines, status.FirstBadLine)
		}
	})
	t.Run("超限行在中间其余行不重不丢", func(t *testing.T) {
		parsed, status := agyPTRun(t, agyPTLines(first, huge, third), 256, true)
		if len(parsed.Steps) != 2 || parsed.Steps[0].StepIndex != 1 || parsed.Steps[1].StepIndex != 3 {
			t.Fatalf("超限行前后的完整行都应产出且不重复: %+v", parsed.Steps)
		}
		if status.OversizedLines != 1 || status.BadLines != 1 {
			t.Fatalf("超限行应计入坏行: Oversized=%d Bad=%d", status.OversizedLines, status.BadLines)
		}
	})
	t.Run("超限首行后尾行仍按半行丢弃", func(t *testing.T) {
		parsed, status := agyPTRun(t, huge+"\n"+third, 256, false)
		if len(parsed.Steps) != 0 {
			t.Fatalf("尾行无换行应按半行丢弃: %+v", parsed.Steps)
		}
		if status.OversizedLines != 1 || status.BadLines != 1 || status.FirstBadLine != 1 {
			t.Fatalf("首行超限应计入坏行: Oversized=%d Bad=%d FirstBadLine=%d",
				status.OversizedLines, status.BadLines, status.FirstBadLine)
		}
	})
}

func TestAntigravityParseBadJSONLine(t *testing.T) {
	good := agyTLPlan(t, 1, agyPTTime(1), "DONE", "m", 100, 10, 0, nil)
	parsed, status := agyPTRun(t, agyPTLines("{bad json", good), maxJSONLLineSize, true)
	if status.BadLines != 1 || status.FirstBadErr == nil {
		t.Fatalf("BadLines = %d, FirstBadErr = %v", status.BadLines, status.FirstBadErr)
	}
	if len(parsed.Steps) != 1 || parsed.Steps[0].StepIndex != 1 {
		t.Fatalf("其余行应正常产出: %+v", parsed.Steps)
	}
}

func TestAntigravityParseModelInheritance(t *testing.T) {
	settingA := agyPTSetting("None", "Gemini 4 Hydrogen (Low)")
	settingB := agyPTSetting("Gemini 4 Hydrogen (Low)", "Orchestrator (Carbon)") + "\n"
	body := agyPTLines(
		agyTLUser(t, 0, agyPTTime(0), settingA, false),
		agyTLPlan(t, 1, agyPTTime(1), "DONE", "", 100, 10, 0, nil),
		agyTLPlan(t, 3, agyPTTime(2), "DONE", "", 110, 11, 0, nil),
		agyTLUser(t, 4, agyPTTime(3), settingB, false),
		agyTLPlan(t, 5, agyPTTime(4), "DONE", "", 120, 12, 0, nil),
		// 撤回到 4 重发，新 UI 不再携带设置变更：作废的设置应回滚。
		agyTLUser(t, 4, agyPTTime(5), "<USER_REQUEST>\n重发第四轮\n</USER_REQUEST>", false),
		agyTLPlan(t, 5, agyPTTime(6), "DONE", "", 130, 13, 0, nil),
	)
	parsed, _ := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 4 {
		t.Fatalf("Steps 应为 4 条, got %d: %+v", len(parsed.Steps), parsed.Steps)
	}
	byID := map[string]agyStep{}
	for _, s := range parsed.Steps {
		slot, _, _ := strings.Cut(s.MessageID, ":at:")
		byID[slot] = s
	}
	if s := byID["conv-test:step:1"]; s.InheritedModel != "Gemini 4 Hydrogen (Low)" {
		t.Fatalf("step1 InheritedModel = %q", s.InheritedModel)
	}
	if s := byID["conv-test:step:3"]; s.InheritedModel != "Gemini 4 Hydrogen (Low)" {
		t.Fatalf("step3 InheritedModel = %q", s.InheritedModel)
	}
	if s := byID["conv-test:step:5"]; s.InheritedModel != "Orchestrator (Carbon)" || !s.Pruned {
		t.Fatalf("step5 InheritedModel/Pruned = %q/%v", s.InheritedModel, s.Pruned)
	}
	if s := byID["conv-test:rewind:1:step:5"]; s.InheritedModel != "Gemini 4 Hydrogen (Low)" || s.Pruned {
		t.Fatalf("新纪元 step5 InheritedModel/Pruned = %q/%v", s.InheritedModel, s.Pruned)
	}
}

func TestAntigravityParseForkRewindIntoHistoricalStep(t *testing.T) {
	// /fork 后先在 step 4 产生真实输入与 step 5 响应，再撤回到历史步 step 2
	// 重发真实输入：虽 step 2 仅在 histSeenUserStep 中出现过，仍须开启新纪元、
	// 将旧分支 step 5 标为 Pruned 并回滚 step 4 的模型设置，避免新分支 step 5 覆盖漏计。
	settingA := agyPTSetting("None", "Gemini 4 Hydrogen (Low)")
	settingB := agyPTSetting("Gemini 4 Hydrogen (Low)", "Orchestrator (Carbon)")
	body := agyPTLines(
		agyTLUser(t, 0, agyPTTime(0), "第一句", true),
		agyTLUser(t, 2, agyPTTime(1), settingA, true),
		agyTLUser(t, 4, agyPTTime(2), settingB, false),
		agyTLPlan(t, 5, agyPTTime(3), "DONE", "", 100, 50, 0, nil),
		agyTLUser(t, 2, agyPTTime(4), "撤回到历史步重发", false),
		agyTLPlan(t, 5, agyPTTime(5), "DONE", "", 200, 60, 0, nil),
	)
	parsed, _ := agyPTRun(t, body, maxJSONLLineSize, true)

	if len(parsed.Steps) != 2 {
		t.Fatalf("Steps 应为 2 条（旧分支与新纪元各 1 条）, got %d: %+v", len(parsed.Steps), parsed.Steps)
	}
	byID := map[string]agyStep{}
	for _, s := range parsed.Steps {
		slot, _, _ := strings.Cut(s.MessageID, ":at:")
		byID[slot] = s
	}
	oldStep, ok := byID["conv-test:step:5"]
	if !ok || !oldStep.Pruned || oldStep.TotalTokens != 150 || oldStep.InheritedModel != "Orchestrator (Carbon)" {
		t.Fatalf("旧分支 step5 应保留且标为 Pruned: %+v", oldStep)
	}
	newStep, ok := byID["conv-test:rewind:1:step:5"]
	if !ok || newStep.Pruned || newStep.TotalTokens != 260 || newStep.InheritedModel != "" {
		t.Fatalf("新纪元 step5 应开启 rewind:1 且回滚旧设置: %+v", newStep)
	}
}

func TestAntigravityParseContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := parseAgyTranscriptStream(
		ctx, "conv-test", strings.NewReader(agyPTTime(0)+"\n"), maxJSONLLineSize, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 ctx 取消错误, got %v", err)
	}
}

func TestAntigravityParseTsMsToDate(t *testing.T) {
	for _, ts := range []int64{0, -1, agyPTMs(0), agyPTMs(86_400), time.Now().UnixMilli()} {
		got := agyTsMsToDate(ts)
		if ts <= 0 {
			if got != "" {
				t.Fatalf("agyTsMsToDate(%d) = %q, want 空串", ts, got)
			}
			continue
		}
		want := time.UnixMilli(ts).Format("2006-01-02")
		if got != want {
			t.Fatalf("agyTsMsToDate(%d) = %q, want %q", ts, got, want)
		}
	}
}
