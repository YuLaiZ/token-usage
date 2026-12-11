package collector

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// normalizeAgyModelID 把模型 ID 或显示名归一为小写连字符 ID。
// 纯 ID（无空白、无括号）原样转小写；带空白或括号的显示名先小写，再把
// " (" 替换为 "-"，其余无空格连写的 "(" 也替换为 "-" 作为词边界（兼容
// "Orchestrator(Carbon)" 形态），")" 直接删除，最后按空白切词并以 "-" 连接。
func normalizeAgyModelID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	hasBoundary := strings.ContainsFunc(trimmed, func(r rune) bool {
		return unicode.IsSpace(r) || r == '(' || r == ')'
	})
	if !hasBoundary {
		return strings.ToLower(trimmed)
	}
	lowered := strings.ToLower(trimmed)
	lowered = strings.ReplaceAll(lowered, " (", "-")
	lowered = strings.ReplaceAll(lowered, "(", "-")
	lowered = strings.ReplaceAll(lowered, ")", "")
	return strings.Join(strings.Fields(lowered), "-")
}

// agyIsOrchestratorMode 判断归一后是否为 Orchestrator 的任一档位模式名
// （含 "Orchestrator (Carbon)" 这类显示形态归一后的结果）。模式名只是
// 调度档位，不是底层模型 ID。
func agyIsOrchestratorMode(id string) bool {
	switch normalizeAgyModelID(id) {
	case "orchestrator-carbon",
		"gemini-pro-orchestrator",
		"orchestrator-argon",
		"gemini-pro-orchestrator-argon",
		"gemini-pro-orchestrator-g1-pro",
		"orchestrator-neon",
		"gemini-pro-orchestrator-neon":
		return true
	}
	return false
}

// agyIsWorkerPlaceholder 判断归一后是否为 worker 占位模型名。该名字只标记
// 由 Orchestrator 派发的子请求，不代表用户可见的模型。
func agyIsWorkerPlaceholder(id string) bool {
	return normalizeAgyModelID(id) == "gemini-flash-worker-agy"
}

// agyNativeModel 从伴生库的档位名（field 21）与底层生成模型（field 19）
// 定稿原生模型。档位名只有具体可用（非空、非 unknown、非 Orchestrator
// 模式名、非通用 flash 名或 worker 占位）时才采纳；否则回退到底层生成
// 模型，按映射表还原真实模型，未命中映射的原样归一。
func agyNativeModel(tier, base string) string {
	normTier := normalizeAgyModelID(tier)
	if normTier != "" && normTier != "unknown" &&
		!agyIsOrchestratorMode(normTier) &&
		normTier != "gemini-flash" && normTier != "gemini-flash-worker-agy" {
		return normTier
	}
	normBase := normalizeAgyModelID(base)
	if normBase == "" {
		return ""
	}
	switch normBase {
	case "gemini-pro-orchestrator":
		return "gemini-4-carbon"
	case "gemini-pro-orchestrator-argon", "gemini-pro-orchestrator-g1-pro":
		return "gemini-4-argon"
	case "gemini-pro-orchestrator-neon":
		return "gemini-4-neon"
	case "gemini-flash-worker-agy":
		return "gemini-4-hydrogen"
	}
	return normBase
}

// agyResolveModel 定稿一条请求的落库模型：candidate 是行内模型或前序设置
// 模型原文，nativeModel 是伴生库解出的原生模型。candidate 无法表达具体
// 模型（空、unknown、Orchestrator 模式名、worker 占位）时以伴生库结果
// 补齐；伴生库也没有结果时按候选类别给出各自的安全默认。
func agyResolveModel(candidate, nativeModel string) string {
	c := normalizeAgyModelID(candidate)
	if c == "unknown" {
		c = ""
	}
	if c == "" {
		if nativeModel != "" {
			return nativeModel
		}
		return "unknown"
	}
	if agyIsOrchestratorMode(c) {
		if nativeModel != "" {
			return nativeModel
		}
		return c
	}
	if agyIsWorkerPlaceholder(c) {
		if nativeModel != "" {
			return nativeModel
		}
		return "gemini-4-hydrogen"
	}
	return c
}

// agyNativeInfo 一个模型请求步在伴生库中的原生信息。
type agyNativeInfo struct {
	Model       string // agyNativeModel 定稿结果，可能为 ""
	LatencyMS   int64  // first_token + streaming 毫秒和；无法得出则 0
	CreatedAt   time.Time
	UsageSource string
}

// agyPBField 是 protobuf 二进制编码中单个字段的解析结果。
type agyPBField struct {
	Num    int    // 字段号（key varint 的高 29+ 位）
	Wire   int    // wire type（key varint 低 3 位）
	Varint uint64 // wire 0 的值；wire 1/5 为 little-endian 位型的原始数值
	Bytes  []byte // wire 2 的内容；共享输入切片，调用方只读
}

// agyPBSplit 按 wire format 顺序切分顶层字段。遇到截断、wire type 3/4
// （已废弃的 group）或保留类型 6/7 时停止，返回已解析的前缀字段，绝不
// panic 或越界。
func agyPBSplit(b []byte) []agyPBField {
	fields, _ := agyPBSplitFields(b)
	return fields
}

func agyPBSplitFields(b []byte) ([]agyPBField, bool) {
	var fields []agyPBField
	pos := 0
	for pos < len(b) {
		tag, next, ok := agyPBVarint(b, pos)
		if !ok {
			break
		}
		field := agyPBField{Num: int(tag >> 3), Wire: int(tag & 0x7)}
		if field.Num <= 0 {
			break
		}
		switch field.Wire {
		case 0:
			v, after, ok := agyPBVarint(b, next)
			if !ok {
				return fields, false
			}
			field.Varint = v
			pos = after
		case 1:
			if next+8 > len(b) {
				return fields, false
			}
			field.Varint = binary.LittleEndian.Uint64(b[next : next+8])
			pos = next + 8
		case 2:
			size, after, ok := agyPBVarint(b, next)
			// 用 uint64 比较：损坏数据的超长 size 转 int 会溢出成负数而绕过检查。
			if !ok || size > uint64(len(b)-after) {
				return fields, false
			}
			field.Bytes = b[after : after+int(size)]
			pos = after + int(size)
		case 5:
			if next+4 > len(b) {
				return fields, false
			}
			field.Varint = uint64(binary.LittleEndian.Uint32(b[next : next+4]))
			pos = next + 4
		default:
			return fields, false
		}
		fields = append(fields, field)
	}
	return fields, pos == len(b)
}

// agyPBVarint 从 pos 起解析一个 varint。最多消费 10 字节（64 位上限），
// 输入不足或超出 64 位视为失败。
func agyPBVarint(b []byte, pos int) (uint64, int, bool) {
	var v uint64
	shift := uint(0)
	for i := 0; i < 10 && pos+i < len(b); i++ {
		c := b[pos+i]
		if i == 9 && c > 1 {
			// 第 10 字节只剩 1 位有效空间，超出即 64 位溢出。
			return 0, 0, false
		}
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, pos + i + 1, true
		}
		shift += 7
	}
	return 0, 0, false
}

// agyPBGet 返回第一个字段号与 wire type 都匹配的字段；不匹配视为该字段
// 缺省，调用方各取所需。
func agyPBGet(fields []agyPBField, num, wire int) (agyPBField, bool) {
	for _, f := range fields {
		if f.Num == num && f.Wire == wire {
			return f, true
		}
	}
	return agyPBField{}, false
}

// agyPBNestedDuration 解析嵌套 Duration 消息（field 1 seconds varint、
// field 2 nanos varint，proto3 缺省为 0）并换算为毫秒。nanos 按有符号
// int32 解读。负值、超过一天的 seconds 或达到 1 秒的 nanos 均视为异常
// 无效：合法 Duration 的 nanos 落在 [0, 1e9)，单次请求耗时远小于一天，
// 越界必属损坏数据；且极大的 seconds 乘 1000 会在 int64 内回绕出貌似
// 合理的毫秒数，可能落进下游时长门槛而被误采信。
func agyPBNestedDuration(fields []agyPBField, num int) (int64, bool) {
	f, ok := agyPBGet(fields, num, 2)
	if !ok {
		return 0, false
	}
	inner := agyPBSplit(f.Bytes)
	seconds := int64(0)
	if s, ok := agyPBGet(inner, 1, 0); ok {
		seconds = int64(s.Varint)
	}
	nanos := int64(0)
	if n, ok := agyPBGet(inner, 2, 0); ok {
		nanos = int64(int32(uint32(n.Varint)))
	}
	if seconds < 0 || seconds > 86400 || nanos < 0 || nanos >= 1_000_000_000 {
		return 0, false
	}
	return seconds*1000 + nanos/1_000_000, true
}

// agyDecodeGenerationIndex 从 steps.metadata 解出 gen_metadata.idx：
// 顶层第一个 length-delimited 的 field 20（generation 引用）内取第一个
// varint 的 field 3；proto3 值为 0 时该字段省略，故缺失按 0 且成功处理。
// 没有可用的 field 20 时 ok 为 false。
func agyDecodeGenerationIndex(stepMetadata []byte) (int64, bool) {
	genRef, ok := agyPBGet(agyPBSplit(stepMetadata), 20, 2)
	if !ok {
		return 0, false
	}
	gen, ok := agyPBGet(agyPBSplit(genRef.Bytes), 3, 0)
	if !ok {
		return 0, true
	}
	return int64(gen.Varint), true
}

// agyDecodeGenMetadata 从 gen_metadata.data 解出档位模型名（field 21）、底层
// 生成模型（field 19）与单次请求总耗时。data 是外层包装消息：响应元数据位于
// 其 field 1 的嵌套消息内，模型与耗时字段都在这一层（实测外层顶层只有
// field 2/4/8/1，且 field 1 排在最后）。耗时仅当等待首 token（field 11）与
// 流式输出（field 12）两个 Duration 都可解析且和为正才有效。个别字段 wire
// type 不符只跳过该字段，不影响其余字段；没有 field 1 时全部返回零值。
func agyDecodeGenMetadata(data []byte) (tier, base string, latencyMS int64) {
	response, ok := agyPBGet(agyPBSplit(data), 1, 2)
	if !ok {
		return "", "", 0
	}
	fields := agyPBSplit(response.Bytes)
	if f, ok := agyPBGet(fields, 21, 2); ok {
		tier = string(f.Bytes)
	}
	if f, ok := agyPBGet(fields, 19, 2); ok {
		base = string(f.Bytes)
	}
	firstToken, okFirst := agyPBNestedDuration(fields, 11)
	streaming, okStream := agyPBNestedDuration(fields, 12)
	if okFirst && okStream {
		if total := firstToken + streaming; total > 0 {
			latencyMS = total
		}
	}
	return tier, base, latencyMS
}

// agyNativeStepCreatedAt decodes the Timestamp in a StepMetadata message.
func agyNativeStepCreatedAt(data []byte) time.Time {
	fields, complete := agyPBSplitFields(data)
	created, ok := agyPBGet(fields, 1, 2)
	if !complete || !ok {
		return time.Time{}
	}
	stamp, stampComplete := agyPBSplitFields(created.Bytes)
	seconds, haveSeconds := agyPBGet(stamp, 1, 0)
	nanos, _ := agyPBGet(stamp, 2, 0)
	if !stampComplete || !haveSeconds || seconds.Varint == 0 ||
		seconds.Varint > 253402300799 || nanos.Varint >= uint64(time.Second) {
		return time.Time{}
	}
	return time.Unix(int64(seconds.Varint), int64(nanos.Varint))
}

// loadAgyNativeInfo 对每个模型请求步查询伴生库：先取 steps 中模型响应步
// （step_type=15）的 metadata 解出 generation 序号，再取对应 gen_metadata
// 行解出模型与耗时。总是读取步时间，仅在需要模型或耗时时读取 generation。
// 任一查询出错即整体失败，由调用方按伴生库读取
// 失败处理。
func loadAgyNativeInfo(ctx context.Context, db *sql.DB, stepIdxs []int, needModelOrLatency bool) (map[int]agyNativeInfo, error) {
	if db == nil {
		return nil, errors.New("伴生库连接未初始化")
	}
	info := make(map[int]agyNativeInfo, len(stepIdxs))
	for _, stepIdx := range stepIdxs {
		var stepMetadata []byte
		err := db.QueryRowContext(ctx,
			`SELECT metadata FROM steps WHERE idx = ? AND step_type = 15`, stepIdx).Scan(&stepMetadata)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		createdAt := agyNativeStepCreatedAt(stepMetadata)
		usageSource := agyStepUsageSource(stepMetadata)
		if !createdAt.IsZero() {
			info[stepIdx] = agyNativeInfo{CreatedAt: createdAt, UsageSource: usageSource}
		}
		if !needModelOrLatency {
			continue
		}
		genIdx, ok := agyDecodeGenerationIndex(stepMetadata)
		if !ok {
			continue
		}
		var genData []byte
		err = db.QueryRowContext(ctx,
			`SELECT data FROM gen_metadata WHERE idx = ?`, genIdx).Scan(&genData)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		tier, base, latencyMS := agyDecodeGenMetadata(genData)
		info[stepIdx] = agyNativeInfo{
			Model:       agyNativeModel(tier, base),
			LatencyMS:   latencyMS,
			CreatedAt:   createdAt,
			UsageSource: usageSource,
		}
	}
	return info, nil
}

// agyNativeDBSig 记录主库、字面路径的 WAL，以及文件软链目标和目标旁的 WAL。
type agyNativeDBSig struct {
	Exists         bool
	MtimeNS, Size  int64
	WAL, TargetWAL agyNativeWALSig
	Target         string
}

type agyNativeWALSig struct {
	MtimeNS, Size int64
}

func agyNativeDBSignature(dbPath string) agyNativeDBSig {
	sig := agyNativeDBSig{WAL: agyNativeWALSignature(dbPath)}
	info, err := os.Lstat(dbPath)
	if err != nil {
		return sig
	}
	// 只有库文件本身是软链时，字面路径的 WAL 与目标旁的 WAL 才位于不同路径。
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(dbPath)
		if err != nil {
			return sig
		}
		info, err = os.Stat(target)
		if err != nil {
			return sig
		}
		sig.Target = target
		sig.TargetWAL = agyNativeWALSignature(target)
	}
	sig.Exists = true
	sig.MtimeNS = info.ModTime().UnixNano()
	sig.Size = info.Size()
	return sig
}

// 只读打开可能创建空 WAL。它与缺失 WAL 都没有待合并页，视为同一状态。
func agyNativeWALSignature(dbPath string) agyNativeWALSig {
	info, err := os.Stat(dbPath + "-wal")
	if err != nil || info.Size() == 0 {
		return agyNativeWALSig{}
	}
	return agyNativeWALSig{MtimeNS: info.ModTime().UnixNano(), Size: info.Size()}
}
