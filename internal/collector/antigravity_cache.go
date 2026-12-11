package collector

import (
	"sync"
	"time"

	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// agyNativeMemo 伴生库曾成功读出的原生值（防回退记忆）：某轮伴生库读取
// 失败时，沿用历史值定稿模型与耗时，绝不把已恢复过的结果冲回占位值。
// 不淘汰——会话量级很小，进程生命周期内持续累积。
type agyNativeMemo struct {
	model     string
	latencyMS int64
}

// agyEnhancedStep 是完成模型与耗时定稿后的一条步：解析出的原始步之外补充
// 最终落库的模型 ID 与估算时长。
type agyEnhancedStep struct {
	agyStep
	Model             string
	DurationMS        int64
	NativeCreatedAt   time.Time
	NativeUsageSource string
	IsNativeUsage     bool
}

// agyCacheEntry 一份轨迹文件的完整定稿结果，按「轨迹文件快照 + 伴生库指纹」
// 双指纹缓存。steps 未按日期过滤，缓存切片对外只读复用，绝不原地修改。
type agyCacheEntry struct {
	transcriptSnap model.FileSnapshot // 轨迹文件快照
	nativeSig      agyNativeDBSig     // 读前读后一致的伴生库指纹
	fork           agyForkMetadata
	steps          []agyEnhancedStep // 已定稿的全部步
	meteredSteps   int
	usageAnchors   []model.AntigravityUsageAnchor
	firstTS        int64
	lastTS         int64
	firstPrompt    string
}

// agyParsedCacheEntry 一份轨迹文件的基础解析结果（不含伴生库增强），仅按
// 轨迹文件快照缓存。用于多根共存时的非赢家副本跳过每轮重复读盘解析，以及
// 伴生库变化但轨迹未变时免重读 JSONL。
type agyParsedCacheEntry struct {
	transcriptSnap model.FileSnapshot
	parsed         agyParsedTranscript
}

// agyCache 是进程内采集缓存：entries 按轨迹路径存放定稿结果（守护进程周期
// 全量采集时跳过未变化的文件），parsed 按轨迹路径存放基础解析结果（避免非
// 赢家副本与伴生库更新轮重复读盘解析 JSONL），memo 按路径与消息 ID 防回退
// 记忆原生值。
type agyCache struct {
	mu      sync.Mutex
	entries map[string]agyCacheEntry
	parsed  map[string]agyParsedCacheEntry
	memo    map[string]agyNativeMemo
}

// get 命中要求轨迹快照与伴生库指纹都相等、且快照的文件实体标识可用；
// 任一条件不满足一律未命中（全读）。
func (c *agyCache) get(path string, snap model.FileSnapshot, sig agyNativeDBSig) (agyCacheEntry, bool) {
	if c == nil || !fsident.Valid(snap) {
		return agyCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[path]
	if !ok || entry.transcriptSnap != snap || entry.nativeSig != sig {
		return agyCacheEntry{}, false
	}
	return entry, true
}

// put 写入定稿结果；快照不可用时不写（该文件每轮全读）。
func (c *agyCache) put(path string, e agyCacheEntry) {
	if c == nil || !fsident.Valid(e.transcriptSnap) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[path] = e
}

// getParsed 按轨迹快照查询基础解析结果；快照不可用或不匹配一律未命中。
func (c *agyCache) getParsed(path string, snap model.FileSnapshot) (agyParsedTranscript, bool) {
	if c == nil || !fsident.Valid(snap) {
		return agyParsedTranscript{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.parsed[path]
	if !ok || entry.transcriptSnap != snap {
		return agyParsedTranscript{}, false
	}
	return entry.parsed, true
}

// putParsed 写入轨迹基础解析结果；快照不可用时不写。
func (c *agyCache) putParsed(path string, snap model.FileSnapshot, parsed agyParsedTranscript) {
	if c == nil || !fsident.Valid(snap) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.parsed == nil {
		c.parsed = make(map[string]agyParsedCacheEntry)
	}
	c.parsed[path] = agyParsedCacheEntry{
		transcriptSnap: snap,
		parsed:         parsed,
	}
}

// deleteParsed 清除指定路径的基础解析缓存（副本晋升为赢家后改由双指纹定稿缓存管理）。
func (c *agyCache) deleteParsed(path string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.parsed, path)
}

// memoGet 读取某条消息曾成功读出的原生值。
func (c *agyCache) memoGet(path, messageID string) (agyNativeMemo, bool) {
	if c == nil {
		return agyNativeMemo{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// 复合键：同一轨迹文件内的消息 ID 唯一，路径前缀避免不同会话串档。
	memo, ok := c.memo[path+"\x00"+messageID]
	return memo, ok
}

// memoPut 记录某条消息伴生库读出的原生值（仅当模型或耗时有实际值）。
func (c *agyCache) memoPut(path, messageID string, m agyNativeMemo) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.memo[path+"\x00"+messageID] = m
}

// len 返回当前缓存的轨迹文件条目数（测试辅助）。
func (c *agyCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
