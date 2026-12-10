package collector

import (
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// agyNTVarint 编码一个 protobuf varint（64 位）。
func agyNTVarint(v uint64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			out = append(out, b|0x80)
		} else {
			return append(out, b)
		}
	}
}

// agyNTTag 编码字段 tag：field 号与 wire type 合成的 key varint。
func agyNTTag(num, wire int) []byte {
	return agyNTVarint(uint64(num)<<3 | uint64(wire))
}

// agyNTFieldVarint 编码一个 wire type 0 字段。
func agyNTFieldVarint(num int, v uint64) []byte {
	out := agyNTTag(num, 0)
	return append(out, agyNTVarint(v)...)
}

// agyNTFieldBytes 编码一个 wire type 2 字段。
func agyNTFieldBytes(num int, b []byte) []byte {
	out := agyNTTag(num, 2)
	out = append(out, agyNTVarint(uint64(len(b)))...)
	return append(out, b...)
}

// agyNTFieldFixed64 编码一个 wire type 1 字段（little-endian 8 字节）。
func agyNTFieldFixed64(num int, v uint64) []byte {
	out := agyNTTag(num, 1)
	var raw [8]byte
	binary.LittleEndian.PutUint64(raw[:], v)
	return append(out, raw[:]...)
}

// agyNTFieldFixed32 编码一个 wire type 5 字段（little-endian 4 字节）。
func agyNTFieldFixed32(num int, v uint32) []byte {
	out := agyNTTag(num, 5)
	var raw [4]byte
	binary.LittleEndian.PutUint32(raw[:], v)
	return append(out, raw[:]...)
}

// agyNTConcat 顺序拼接多段字节。
func agyNTConcat(parts ...[]byte) []byte {
	var out []byte
	for _, part := range parts {
		out = append(out, part...)
	}
	return out
}

// agyNTDurationBytes 编码 Duration 消息本体：field 1 seconds、field 2 nanos，
// 值为 0 时按 proto3 缺省省略。
func agyNTDurationBytes(seconds, nanos int64) []byte {
	var out []byte
	if seconds != 0 {
		out = append(out, agyNTFieldVarint(1, uint64(seconds))...)
	}
	if nanos != 0 {
		out = append(out, agyNTFieldVarint(2, uint64(nanos))...)
	}
	return out
}

// agyNTGenerationRefBytes 编码 steps.metadata 的 generation 引用消息：
// field 20 内含 {1:bytes, 2:step idx, 3:gen idx, 4:bytes} 的实测形态。
func agyNTGenerationRefBytes(genIdx int64) []byte {
	inner := agyNTConcat(
		agyNTFieldBytes(1, []byte("conv")),
		agyNTFieldVarint(2, 1),
		agyNTFieldVarint(3, uint64(genIdx)),
		agyNTFieldBytes(4, []byte("payload")),
	)
	return agyNTFieldBytes(20, inner)
}

// agyNTResponseMetadata 把响应元数据的各字段包进 gen_metadata.data 的
// field 1：模型与耗时字段（11/12/19/21）都位于这一层，不在 data 顶层。
func agyNTResponseMetadata(parts ...[]byte) []byte {
	return agyNTFieldBytes(1, agyNTConcat(parts...))
}

// agyNTDurationMS 把毫秒编码为 Duration 消息本体。
func agyNTDurationMS(ms int64) []byte {
	return agyNTDurationBytes(ms/1000, (ms%1000)*1_000_000)
}

// agyNTGenData 按实测形态生成一条 gen_metadata.data：外层顶层依次是
// field 2（单字节小消息）、field 4（执行 ID 字符串）、field 8（一段并非
// 合法消息的二进制）、field 1（响应元数据，排在最后）；field 1 内部依次是
// field 3（模型枚举）、field 4（用量子消息）、field 9、field 11（等待首
// token）、field 12（流式输出）、field 17、field 19（底层模型）、若干重复
// 的 field 20（键值对）、field 21（档位名）。field 8 里刻意放入看起来像
// 11/12/19/21 标签的字节，防止解码器把它们误当成顶层字段。
func agyNTGenData(tier, base string, firstTokenMS, streamingMS int64) []byte {
	decoy := agyNTConcat(
		agyNTFieldBytes(11, agyNTDurationMS(999_999)),
		agyNTFieldBytes(12, agyNTDurationMS(999_999)),
		agyNTFieldBytes(19, []byte("decoy-model")),
		agyNTFieldBytes(21, []byte("Decoy (Tier)")),
	)
	usage := agyNTConcat(
		agyNTFieldVarint(1, 1527),
		agyNTFieldVarint(2, 16244),
		agyNTFieldVarint(3, 49),
	)
	response := agyNTResponseMetadata(
		agyNTFieldVarint(3, 1527),
		agyNTFieldBytes(4, usage),
		agyNTFieldBytes(9, agyNTFieldVarint(2, 18446744073709551615)),
		agyNTFieldBytes(11, agyNTDurationMS(firstTokenMS)),
		agyNTFieldBytes(12, agyNTDurationMS(streamingMS)),
		agyNTFieldBytes(17, agyNTConcat(agyNTFieldBytes(2, usage), agyNTFieldBytes(4, []byte("0123456789abcdef")))),
		agyNTFieldBytes(19, []byte(base)),
		agyNTFieldBytes(20, agyNTConcat(agyNTFieldBytes(1, []byte("model_enum")), agyNTFieldBytes(2, []byte("MODEL_PLACEHOLDER_M527")))),
		agyNTFieldBytes(20, agyNTConcat(agyNTFieldBytes(1, []byte("request_id")), agyNTFieldBytes(2, []byte("304a2be6-0d1b-49e3-bcbe-c587b13b3e95-0")))),
		agyNTFieldBytes(20, agyNTConcat(agyNTFieldBytes(1, []byte("cascade_id")), agyNTFieldBytes(2, []byte("d65881a1-3e22-4aae-a39a-a2c6bebe08eb")))),
		agyNTFieldBytes(21, []byte(tier)),
	)
	return agyNTConcat(
		agyNTFieldBytes(2, []byte{0x01}),
		agyNTFieldBytes(4, []byte("fdcbf7e9-711b-45b6-b3a9-5632f426043e")),
		agyNTFieldBytes(8, decoy),
		response,
	)
}

// 模型与耗时字段在 gen_metadata.data 的 field 1 内部。夹具必须是这个形态：
// 按旧实现（在顶层找 21/19/11/12）解码会得到全零值，本用例即转红。
func TestAntigravityNativeDecodeGenMetadataRealShape(t *testing.T) {
	data := agyNTGenData("Gemini 4 Hydrogen (Low)", "gemini-4-hydrogen", 3513, 295)

	// 夹具自检：顶层不得直接出现 11/12/19/21，否则夹具退回了错误形态。
	for _, num := range []int{11, 12, 19, 21} {
		if _, ok := agyPBGet(agyPBSplit(data), num, 2); ok {
			t.Fatalf("夹具顶层不应直接含 field %d", num)
		}
	}
	tier, base, latency := agyDecodeGenMetadata(data)
	if tier != "Gemini 4 Hydrogen (Low)" || base != "gemini-4-hydrogen" || latency != 3808 {
		t.Fatalf("按实测形态解码 = (%q, %q, %d), want (Gemini 4 Hydrogen (Low), gemini-4-hydrogen, 3808)", tier, base, latency)
	}

	t.Run("没有 field 1", func(t *testing.T) {
		only := agyNTConcat(agyNTFieldBytes(2, []byte{1}), agyNTFieldBytes(4, []byte("x")), agyNTFieldBytes(8, []byte("y")))
		if tier, base, latency := agyDecodeGenMetadata(only); tier != "" || base != "" || latency != 0 {
			t.Fatalf("无 field 1 应得零值, got (%q, %q, %d)", tier, base, latency)
		}
	})
	t.Run("field 1 内 field 21 为 varint", func(t *testing.T) {
		bad := agyNTConcat(agyNTFieldBytes(2, []byte{1}), agyNTResponseMetadata(
			agyNTFieldVarint(21, 7), agyNTFieldBytes(19, []byte("gemini-4-carbon")),
			agyNTFieldBytes(11, agyNTDurationMS(1000)), agyNTFieldBytes(12, agyNTDurationMS(500))))
		tier, base, latency := agyDecodeGenMetadata(bad)
		if tier != "" || base != "gemini-4-carbon" || latency != 1500 {
			t.Fatalf("错误 wire type 只应跳过该字段, got (%q, %q, %d)", tier, base, latency)
		}
	})
	t.Run("field 1 内 field 11 为 varint", func(t *testing.T) {
		bad := agyNTResponseMetadata(
			agyNTFieldVarint(11, 3), agyNTFieldBytes(12, agyNTDurationMS(500)), agyNTFieldBytes(19, []byte("m")))
		tier, base, latency := agyDecodeGenMetadata(bad)
		if base != "m" || latency != 0 {
			t.Fatalf("耗时字段异常不应遮蔽模型, got (%q, %q, %d)", tier, base, latency)
		}
	})
}

func TestAntigravityNativeNormalizeModelID(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"gemini-4-carbon-high", "gemini-4-carbon-high"},
		{"Gemini 3.8 Flash (High)", "gemini-3.8-flash-high"},
		{"Orchestrator(Carbon)", "orchestrator-carbon"},
		{"  Gemini 4 Hydrogen (Low)  ", "gemini-4-hydrogen-low"},
		{"gemini-pro-orchestrator-g1-pro", "gemini-pro-orchestrator-g1-pro"},
		{"", ""},
	} {
		if got := normalizeAgyModelID(tc.raw); got != tc.want {
			t.Fatalf("normalizeAgyModelID(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestAntigravityNativeOrchestratorAndWorkerFlags(t *testing.T) {
	modes := []string{
		"orchestrator-carbon",
		"gemini-pro-orchestrator",
		"orchestrator-argon",
		"gemini-pro-orchestrator-argon",
		"gemini-pro-orchestrator-g1-pro",
		"orchestrator-neon",
		"gemini-pro-orchestrator-neon",
		"Orchestrator (Carbon)",
	}
	for _, mode := range modes {
		if !agyIsOrchestratorMode(mode) {
			t.Fatalf("agyIsOrchestratorMode(%q) 应为 true", mode)
		}
	}
	if agyIsOrchestratorMode("gemini-4-carbon") {
		t.Fatal("agyIsOrchestratorMode(\"gemini-4-carbon\") 应为 false")
	}
	if agyIsOrchestratorMode("gemini-flash-worker-agy") {
		t.Fatal("worker 占位名不应命中 Orchestrator 判定")
	}
	for _, name := range []string{"gemini-flash-worker-agy", "Gemini Flash Worker (AGY)"} {
		if !agyIsWorkerPlaceholder(name) {
			t.Fatalf("agyIsWorkerPlaceholder(%q) 应为 true", name)
		}
	}
	if agyIsWorkerPlaceholder("gemini-4-hydrogen") {
		t.Fatal("agyIsWorkerPlaceholder(\"gemini-4-hydrogen\") 应为 false")
	}
}

func TestAntigravityNativePBSplit(t *testing.T) {
	mixed := agyNTConcat(
		agyNTFieldVarint(1, 300),
		agyNTFieldFixed64(2, 0x0102030405060708),
		agyNTFieldBytes(3, []byte("abc")),
		agyNTFieldFixed32(4, 0x0a0b0c0d),
	)
	fields := agyPBSplit(mixed)
	if len(fields) != 4 {
		t.Fatalf("混合字段应切出 4 个，实际 %d 个", len(fields))
	}
	if fields[0].Num != 1 || fields[0].Wire != 0 || fields[0].Varint != 300 {
		t.Fatalf("field 1 解析错误: %+v", fields[0])
	}
	if fields[1].Num != 2 || fields[1].Wire != 1 || fields[1].Varint != 0x0102030405060708 {
		t.Fatalf("field 2 解析错误: %+v", fields[1])
	}
	if fields[2].Num != 3 || fields[2].Wire != 2 || string(fields[2].Bytes) != "abc" {
		t.Fatalf("field 3 解析错误: %+v", fields[2])
	}
	if fields[3].Num != 4 || fields[3].Wire != 5 || fields[3].Varint != 0x0a0b0c0d {
		t.Fatalf("field 4 解析错误: %+v", fields[3])
	}

	// 截断 wire 2 字段（长度声明 3 但只给 1 字节）：停止并保留前 2 个字段。
	headerLen := 1 + 1 + 3 // field 3 的 tag + 长度 + 内容
	if got := agyPBSplit(mixed[:12+headerLen-2]); len(got) != 2 {
		t.Fatalf("wire 2 截断应返回前 2 个字段，实际 %d 个", len(got))
	}
	// 截断 fixed32 尾字节：保留前 3 个字段。
	if got := agyPBSplit(mixed[:len(mixed)-1]); len(got) != 3 {
		t.Fatalf("fixed32 截断应返回前 3 个字段，实际 %d 个", len(got))
	}

	// wire type 3（group start）处停止，group 本身不入结果。
	withGroup := agyNTConcat(agyNTFieldVarint(1, 5), []byte{0x13, 0x14})
	if got := agyPBSplit(withGroup); len(got) != 1 || got[0].Num != 1 {
		t.Fatalf("group 字段处应停止并保留前缀，实际 %+v", got)
	}

	// 超长 varint（tag 后 11 字节未终结）安全终止；前缀字段保留。
	overlong := agyNTConcat(agyNTFieldVarint(1, 7), []byte{0x08})
	overlong = append(overlong, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}...)
	if got := agyPBSplit(overlong); len(got) != 1 || got[0].Varint != 7 {
		t.Fatalf("超长 varint 应终止解析并保留前缀，实际 %+v", got)
	}
	// 10 字节满位 varint 是合法 64 位上限值。
	maxVarint := agyNTConcat(agyNTFieldVarint(1, 7), agyNTFieldVarint(2, ^uint64(0)))
	if got := agyPBSplit(maxVarint); len(got) != 2 || got[1].Varint != ^uint64(0) {
		t.Fatalf("10 字节 varint 应解析为 MaxUint64，实际 %+v", got)
	}

	// 损坏数据可能把 length-delimited 的 size 声明成超大 varint：10 字节
	// 形态下值可超过 math.MaxInt64，长度比较若按有符号数会溢出成负数绕过
	// 截断检查导致切片 panic；必须无符号比较并安全返回空前缀。
	hugeSize := []byte{0x12, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x7F}
	if got := agyPBSplit(hugeSize); len(got) != 0 {
		t.Fatalf("超大 size 声明应安全返回空前缀，实际 %+v", got)
	}
}

func TestAntigravityNativeNestedDuration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seconds int64
		nanos   int64
		wantMS  int64
		wantOK  bool
	}{
		// 1<<62 乘 1000 在 int64 内恰好回绕为 0，缺少越界防护时会以 ok=true 返回。
		{"seconds 极大乘法回绕", 1 << 62, 0, 0, false},
		{"seconds 超过一天", 86401, 0, 0, false},
		{"nanos 达到 1 秒", 0, 1_000_000_000, 0, false},
		{"边界内上限", 86400, 999_999_999, 86400999, true},
		{"负 seconds", -1, 0, 0, false},
		{"负 nanos 按有符号 int32 解读", 0, -1, 0, false},
	} {
		fields := agyPBSplit(agyNTFieldBytes(11, agyNTDurationBytes(tc.seconds, tc.nanos)))
		gotMS, ok := agyPBNestedDuration(fields, 11)
		if ok != tc.wantOK || gotMS != tc.wantMS {
			t.Fatalf("%s: agyPBNestedDuration = (%d, %v), want (%d, %v)", tc.name, gotMS, ok, tc.wantMS, tc.wantOK)
		}
	}
}

func TestAntigravityNativeDecodeGenerationIndex(t *testing.T) {
	gen, ok := agyDecodeGenerationIndex(agyNTGenerationRefBytes(1))
	if !ok || gen != 1 {
		t.Fatalf("field 3=1 应解出 (1,true)，实际 (%d,%v)", gen, ok)
	}

	// field 3 缺省（proto3 为 0 时省略）→ 0 且 ok。
	inner := agyNTConcat(
		agyNTFieldBytes(1, []byte("conv")),
		agyNTFieldVarint(2, 1),
		agyNTFieldBytes(4, []byte("payload")),
	)
	gen, ok = agyDecodeGenerationIndex(agyNTFieldBytes(20, inner))
	if !ok || gen != 0 {
		t.Fatalf("field 3 缺省应解出 (0,true)，实际 (%d,%v)", gen, ok)
	}

	// 无 field 20 → false。
	if _, ok := agyDecodeGenerationIndex(agyNTFieldBytes(1, []byte("x"))); ok {
		t.Fatal("无 field 20 时 ok 应为 false")
	}
	// field 20 不是 length-delimited → false。
	if _, ok := agyDecodeGenerationIndex(agyNTFieldVarint(20, 5)); ok {
		t.Fatal("field 20 为 varint 时 ok 应为 false")
	}
	// 空输入 → false。
	if _, ok := agyDecodeGenerationIndex(nil); ok {
		t.Fatal("空输入 ok 应为 false")
	}
	// field 20 截断（长度声明大于实际内容）→ false。
	truncated := agyNTConcat(agyNTTag(20, 2), agyNTVarint(4), []byte{0x08, 0x01})
	if _, ok := agyDecodeGenerationIndex(truncated); ok {
		t.Fatal("field 20 截断时 ok 应为 false")
	}
}

func TestAntigravityNativeDecodeGenMetadata(t *testing.T) {
	// 响应元数据字段都在 data 顶层 field 1 的嵌套消息内；顶层重复出现的
	// field 20 不应影响目标字段提取。
	full := agyNTResponseMetadata(
		agyNTFieldBytes(21, []byte("Gemini 4 Hydrogen (Low)")),
		agyNTFieldBytes(19, []byte("gemini-4-hydrogen")),
		agyNTFieldBytes(11, agyNTDurationBytes(3, 513860667)),
		agyNTFieldBytes(12, agyNTDurationBytes(0, 295451125)),
		agyNTFieldBytes(20, []byte("ignored")),
		agyNTFieldBytes(20, []byte("again")),
	)
	// 夹具自检：顶层不得直接出现 11/12/19/21，否则夹具退回了错误形态。
	for _, num := range []int{11, 12, 19, 21} {
		if _, ok := agyPBGet(agyPBSplit(full), num, 2); ok {
			t.Fatalf("夹具顶层不应直接含 field %d", num)
		}
	}
	tier, base, latencyMS := agyDecodeGenMetadata(full)
	if tier != "Gemini 4 Hydrogen (Low)" || base != "gemini-4-hydrogen" || latencyMS != 3808 {
		t.Fatalf("完整样例解码错误: tier=%q base=%q latencyMS=%d", tier, base, latencyMS)
	}

	// 缺 field 12 → latency 无效为 0，模型字段照常。
	missingStream := agyNTResponseMetadata(
		agyNTFieldBytes(21, []byte("Gemini 4 Hydrogen (Low)")),
		agyNTFieldBytes(19, []byte("gemini-4-hydrogen")),
		agyNTFieldBytes(11, agyNTDurationBytes(3, 513860667)),
	)
	for _, num := range []int{11, 12, 19, 21} {
		if _, ok := agyPBGet(agyPBSplit(missingStream), num, 2); ok {
			t.Fatalf("夹具顶层不应直接含 field %d", num)
		}
	}
	_, _, latencyMS = agyDecodeGenMetadata(missingStream)
	if latencyMS != 0 {
		t.Fatalf("缺 field 12 时 latencyMS 应为 0，实际 %d", latencyMS)
	}

	// field 21 编码成 varint → tier 跳过为空，base 不受影响。
	badTier := agyNTResponseMetadata(
		agyNTFieldVarint(21, 1),
		agyNTFieldBytes(19, []byte("gemini-4-hydrogen")),
	)
	for _, num := range []int{11, 12, 19, 21} {
		if _, ok := agyPBGet(agyPBSplit(badTier), num, 2); ok {
			t.Fatalf("夹具顶层不应直接含 field %d", num)
		}
	}
	tier, base, _ = agyDecodeGenMetadata(badTier)
	if tier != "" || base != "gemini-4-hydrogen" {
		t.Fatalf("field 21 wire type 不符只应跳过自身: tier=%q base=%q", tier, base)
	}

	// field 11 编码成 varint → latency 0，模型字段照常。
	badDuration := agyNTResponseMetadata(
		agyNTFieldBytes(21, []byte("Gemini 4 Hydrogen (Low)")),
		agyNTFieldBytes(19, []byte("gemini-4-hydrogen")),
		agyNTFieldVarint(11, 1),
		agyNTFieldBytes(12, agyNTDurationBytes(0, 295451125)),
	)
	for _, num := range []int{11, 12, 19, 21} {
		if _, ok := agyPBGet(agyPBSplit(badDuration), num, 2); ok {
			t.Fatalf("夹具顶层不应直接含 field %d", num)
		}
	}
	tier, base, latencyMS = agyDecodeGenMetadata(badDuration)
	if tier != "Gemini 4 Hydrogen (Low)" || base != "gemini-4-hydrogen" || latencyMS != 0 {
		t.Fatalf("field 11 wire type 不符只应使 latency 失效: tier=%q base=%q latencyMS=%d", tier, base, latencyMS)
	}

	// 空输入 → 全零值。
	tier, base, latencyMS = agyDecodeGenMetadata(nil)
	if tier != "" || base != "" || latencyMS != 0 {
		t.Fatalf("空输入应返回全零值，实际 %q %q %d", tier, base, latencyMS)
	}

	// 顶层只有 2/4/8、没有 field 1 → 全零值。
	noField1 := agyNTConcat(
		agyNTFieldBytes(2, []byte{1}),
		agyNTFieldBytes(4, []byte("fdcbf7e9-711b-45b6-b3a9-5632f426043e")),
		agyNTFieldBytes(8, []byte("opaque")),
	)
	tier, base, latencyMS = agyDecodeGenMetadata(noField1)
	if tier != "" || base != "" || latencyMS != 0 {
		t.Fatalf("无 field 1 应返回全零值，实际 %q %q %d", tier, base, latencyMS)
	}
}

func TestAntigravityNativeModelResolution(t *testing.T) {
	// tier 具体可用时优先采纳。
	if got := agyNativeModel("Gemini 3.8 Flash (High)", "gemini-pro-orchestrator"); got != "gemini-3.8-flash-high" {
		t.Fatalf("tier 具体时应采纳 tier，实际 %q", got)
	}
	// tier 不可用时走 base 映射。
	for _, tc := range []struct{ tier, base, want string }{
		{"Orchestrator (Carbon)", "gemini-pro-orchestrator", "gemini-4-carbon"},
		{"unknown", "gemini-pro-orchestrator-argon", "gemini-4-argon"},
		{"", "gemini-pro-orchestrator-g1-pro", "gemini-4-argon"},
		{"gemini-flash", "gemini-pro-orchestrator-neon", "gemini-4-neon"},
		{"gemini-flash-worker-agy", "gemini-flash-worker-agy", "gemini-4-hydrogen"},
		{"unknown", "gemini-3.5-flash-lite", "gemini-3.5-flash-lite"},
	} {
		if got := agyNativeModel(tc.tier, tc.base); got != tc.want {
			t.Fatalf("agyNativeModel(%q, %q) = %q, want %q", tc.tier, tc.base, got, tc.want)
		}
	}
	if got := agyNativeModel("", ""); got != "" {
		t.Fatalf("两者皆空应返回空串，实际 %q", got)
	}
}

func TestAntigravityNativeResolveModel(t *testing.T) {
	for _, tc := range []struct{ candidate, native, want string }{
		{"", "gemini-4-carbon", "gemini-4-carbon"},
		{"", "", "unknown"},
		{"unknown", "gemini-4-carbon", "gemini-4-carbon"},
		{"unknown", "", "unknown"},
		{"Orchestrator (Carbon)", "gemini-4-carbon", "gemini-4-carbon"},
		{"Orchestrator (Carbon)", "", "orchestrator-carbon"},
		{"gemini-flash-worker-agy", "gemini-4-neon", "gemini-4-neon"},
		{"gemini-flash-worker-agy", "", "gemini-4-hydrogen"},
		{"Gemini 3.8 Flash (High)", "gemini-4-carbon", "gemini-3.8-flash-high"},
	} {
		if got := agyResolveModel(tc.candidate, tc.native); got != tc.want {
			t.Fatalf("agyResolveModel(%q, %q) = %q, want %q", tc.candidate, tc.native, got, tc.want)
		}
	}
}

func TestAntigravityNativeLoadNativeInfo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	db, err := sql.Open("sqlite", sqliteTestURI(t, path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE steps (
		idx INTEGER PRIMARY KEY,
		step_type INTEGER NOT NULL DEFAULT 0,
		metadata BLOB
	)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE gen_metadata (
		idx INTEGER PRIMARY KEY,
		data BLOB,
		size INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		t.Fatal(err)
	}

	// gen 0：完整模型与耗时（按实测形态，字段在 field 1 内部）。
	gen0 := agyNTGenData("Gemini 4 Hydrogen (Low)", "gemini-4-hydrogen", 3513, 295)
	// gen 1：只有模型，无耗时字段。
	gen1 := agyNTResponseMetadata(
		agyNTFieldBytes(21, []byte("Gemini 3.8 Flash (High)")),
		agyNTFieldBytes(19, []byte("gemini-3.5-flash-lite")),
	)
	// 夹具自检：顶层不得直接出现 11/12/19/21，否则夹具退回了错误形态。
	for _, num := range []int{11, 12, 19, 21} {
		if _, ok := agyPBGet(agyPBSplit(gen1), num, 2); ok {
			t.Fatalf("夹具顶层不应直接含 field %d", num)
		}
	}
	for _, row := range []struct {
		idx  int
		data []byte
	}{
		{0, gen0},
		{1, gen1},
	} {
		if _, err := db.Exec(`INSERT INTO gen_metadata(idx, data) VALUES(?, ?)`, row.idx, row.data); err != nil {
			t.Fatal(err)
		}
	}
	// steps：1→gen0（模型响应步），2→非模型响应步，3→gen1。
	for _, row := range []struct {
		idx      int
		stepType int
		metadata []byte
	}{
		{1, 15, agyNTGenerationRefBytes(0)},
		{2, 14, nil},
		{3, 15, agyNTGenerationRefBytes(1)},
	} {
		if _, err := db.Exec(`INSERT INTO steps(idx, step_type, metadata) VALUES(?, ?, ?)`,
			row.idx, row.stepType, row.metadata); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	got, err := loadAgyNativeInfo(ctx, db, []int{1, 2, 3, 9}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("应恰好解出 2 条（1 与 3），实际 %d 条: %+v", len(got), got)
	}
	info, ok := got[1]
	if !ok || info.Model != "gemini-4-hydrogen-low" || info.LatencyMS != 3808 {
		t.Fatalf("step 1 解析错误: %+v (ok=%v)", info, ok)
	}
	info, ok = got[3]
	if !ok || info.Model != "gemini-3.8-flash-high" || info.LatencyMS != 0 {
		t.Fatalf("step 3 解析错误: %+v (ok=%v)", info, ok)
	}

	// 表不存在 → error。
	empty, err := sql.Open("sqlite", sqliteTestURI(t, filepath.Join(t.TempDir(), "empty.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	if _, err := loadAgyNativeInfo(ctx, empty, []int{1}, true); err == nil {
		t.Fatal("steps 表不存在时应返回 error")
	}

	// db 为 nil → error。
	if _, err := loadAgyNativeInfo(ctx, nil, []int{1}, true); err == nil {
		t.Fatal("db 为 nil 时应返回 error")
	}

	// ctx 已取消 → error。
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := loadAgyNativeInfo(canceled, db, []int{1}, true); err == nil {
		t.Fatal("ctx 已取消时应返回 error")
	}
}

func TestAntigravityNativeDBSignature(t *testing.T) {
	missing := agyNativeDBSignature(filepath.Join(t.TempDir(), "missing.db"))
	if missing != (agyNativeDBSig{}) {
		t.Fatalf("文件不存在应返回零值指纹，实际 %+v", missing)
	}

	path := filepath.Join(t.TempDir(), "conv.db")
	seed, err := sql.Open("sqlite", sqliteTestURI(t, path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE TABLE item(id INTEGER); INSERT INTO item(id) VALUES(1)`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	sig := agyNativeDBSignature(path)
	if !sig.Exists || sig.Size <= 0 || sig.MtimeNS <= 0 {
		t.Fatalf("建库后指纹应记录存在、非零大小与修改时间，实际 %+v", sig)
	}
	if sig.WAL != (agyNativeWALSig{}) {
		t.Fatalf("尚未创建 WAL 时应为零值，实际 %+v", sig.WAL)
	}
	if err := os.WriteFile(path+"-wal", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if emptyWal := agyNativeDBSignature(path); emptyWal != sig {
		t.Fatalf("创建空 WAL 不应改变指纹: before=%+v after=%+v", sig, emptyWal)
	}

	if err := os.WriteFile(path+"-wal", []byte("wal"), 0o644); err != nil {
		t.Fatal(err)
	}
	withWal := agyNativeDBSignature(path)
	if withWal.WAL.Size != 3 || withWal.WAL.MtimeNS <= 0 {
		t.Fatalf("-wal 指纹应记录存在与大小，实际 %+v", withWal)
	}
	if withWal == sig {
		t.Fatal("-wal 出现后指纹应发生变化")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("主库不应被指纹读取影响: %v", err)
	}
}
