package collector

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/model"
)

// 本文件是 Antigravity 采集器 Collect 的高级用例：断流重试、模型定稿
// （设置继承 / Orchestrator 拆解 / worker 占位）、耗时过滤门、双指纹缓存
// （伴生库晚到、仅 -wal 变化、故障防回退）、轨迹回退与 chunks 隔离、
// 归档注解、项目表兜底、结构化 content、坏行与悬空 RUNNING 的缓存准入、
// 侧边提问（Side Question）的父关系 / 标题 / 目录继承、
// 标题链晚到摘要、撤回缓存一致性与全克隆空会话。
// 全部数据均建在 t.TempDir() 下，不触碰真实主目录。

// agyAXCollect 执行一轮采集并断言不返回顶层错误。
func agyAXCollect(t *testing.T, c *AntigravityCollector) CollectResult {
	t.Helper()
	res, err := c.Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	return res
}

// agyAXSeedOnePRSession 在 root 下写 id 会话的最小轨迹：一条 UI 提问 +
// 一条 DONE 回答（in/out 为回答 token）。uiText 可传提问或设置变更文本。
func agyAXSeedOnePRSession(t *testing.T, root, id, uiText, lineModel string, in, out int64) {
	t.Helper()
	agyFXWriteTranscript(t, root, id, []string{
		agyTLUser(t, 0, agyPTTime(0), uiText, false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", lineModel, in, out, 0, 0, nil),
	})
}

// agyAXUpdateConversationDBGenData 直接 UPDATE 伴生库 gen_metadata 行的
// data blob（模拟客户端侧的内容变化）。checkpoint 把新值合并进主库后关闭，
// 附属文件（-wal/-shm）保持写连接关闭后的自然形态：已存在的库上先删后建
// 附属文件会让 modernc 驱动的只读打开报 disk I/O error，保留则健康——真实
// 客户端的伴生库日常就是主库加可能存在的 -wal，实现的双指纹同时追踪两者。
func agyAXUpdateConversationDBGenData(t *testing.T, path string, genIdx int64, data []byte) {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteTestURI(t, path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`UPDATE gen_metadata SET data = ? WHERE idx = ?`, data, genIdx); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// 用例：断流重试——ERROR 且 token 非零的 PLANNER_RESPONSE 是已真实消耗
// 配额的请求，必须与 ERROR_MESSAGE 区分、照常计入。
func TestAntigravityCollectAdvancedStreamErrorRetry(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-retry"
	agyFXWriteTranscript(t, appRoot, id, []string{
		agyTLUser(t, 0, agyPTTime(0), "断流重试提问", false),
		agyFXPlanLine(t, 84, agyPTTime(10), "ERROR", "gemini-4-carbon-high", 7822, 161, 310704, 0, nil),
		// 断流后的错误提示行：不是模型请求，不得计入。
		agyTL(t, map[string]any{
			"type": "ERROR_MESSAGE", "status": "ERROR",
			"created_at": agyPTTime(11), "content": "stream broken",
		}),
		agyFXPlanLine(t, 86, agyPTTime(20), "DONE", "gemini-4-carbon-high", 2049, 100, 316477, 0, nil),
	})

	res := agyAXCollect(t, NewAntigravityCollector(cfg))
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}
	if len(res.Messages) != 2 {
		t.Fatalf("应产出 2 条消息（ERROR 行计入、ERROR_MESSAGE 跳过）: %d", len(res.Messages))
	}
	// model.Message 没有 Status 字段：终态差异只影响准入与耗时，不落库。
	errMsg, ok := agyFXMessageByStep(res.Messages, id+":step:84")
	if !ok {
		t.Fatal("缺少断流 ERROR 步的消息")
	}
	if want := int64(7822 + 161 + 310704); errMsg.TotalTokens != want {
		t.Fatalf("step84 TotalTokens = %d, want %d", errMsg.TotalTokens, want)
	}
	if errMsg.DurationMS != 0 {
		t.Fatalf("非 DONE 步不应带时长: %d", errMsg.DurationMS)
	}
	doneMsg, ok := agyFXMessageByStep(res.Messages, id+":step:86")
	if !ok {
		t.Fatal("缺少重试 DONE 步的消息")
	}
	if want := int64(2049 + 100 + 316477); doneMsg.TotalTokens != want {
		t.Fatalf("step86 TotalTokens = %d, want %d", doneMsg.TotalTokens, want)
	}
	if errMsg.TS >= doneMsg.TS {
		t.Fatalf("两条消息应按时间顺序产出: %d >= %d", errMsg.TS, doneMsg.TS)
	}
}

// 用例：CLI 行内缺 model 时继承前序 Model Selection 设置（句尾紧贴换行
// 形态），归一为小写连字符 ID 落库。
func TestAntigravityCollectAdvancedSettingsInheritWithoutLineModel(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-inherit"
	setting := "<USER_REQUEST>Explain how Model Selection is synced to the other IDE.</USER_REQUEST>\n" +
		agyPTSetting("None", "Gemini 3.8 Flash (High)")
	agyAXSeedOnePRSession(t, appRoot, id, setting, "", 1000, 300)

	res := agyAXCollect(t, NewAntigravityCollector(cfg))
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}
	if len(res.Messages) != 1 {
		t.Fatalf("应产出 1 条消息: %d", len(res.Messages))
	}
	if got := res.Messages[0].Model; got != "gemini-3.8-flash-high" {
		t.Fatalf("无行内模型应继承设置并归一，got %q", got)
	}
}

// 用例：Orchestrator 模式名与 worker 占位符按伴生库定稿为底层真实模型；
// 伴生库缺失时按各自安全默认兜底。
func TestAntigravityCollectAdvancedOrchestratorResolution(t *testing.T) {
	cases := []struct {
		name      string
		lineModel string
		seedDB    bool
		tier      string // 伴生库 field 21 档位名
		base      string // 伴生库 field 19 底层模型
		wantModel string
	}{
		{"Orchestrator(Carbon) 显示名按底层映射", "Orchestrator (Carbon)", true, "Orchestrator (Carbon)", "gemini-pro-orchestrator", "gemini-4-carbon"},
		{"neon 模式名映射", "gemini-pro-orchestrator-neon", true, "Orchestrator (Neon)", "gemini-pro-orchestrator-neon", "gemini-4-neon"},
		{"g1-pro 模式名映射 argon", "gemini-pro-orchestrator-g1-pro", true, "Orchestrator (Argon)", "gemini-pro-orchestrator-g1-pro", "gemini-4-argon"},
		{"worker 占位无伴生库回退 hydrogen", "gemini-flash-worker-agy", false, "", "", "gemini-4-hydrogen"},
		{"worker 占位采纳伴生库档位", "gemini-flash-worker-agy", true, "Gemini 4 Hydrogen (Orchestrator)", "", "gemini-4-hydrogen-orchestrator"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			appRoot := agyFXNewRoot(t, base, "app-root")
			cfg := agyFXNewConfig(appRoot, "", "")
			id := "agy-adv-orch"
			agyAXSeedOnePRSession(t, appRoot, id, "编排模式提问", tc.lineModel, 1000, 300)
			if tc.seedDB {
				agyFXSeedConversationDB(t, filepath.Join(appRoot, "conversations", id+".db"),
					[]agyFXNativeStep{{Idx: 1, GenIdx: 0, Tier: tc.tier, Base: tc.base}})
			}

			res := agyAXCollect(t, NewAntigravityCollector(cfg))
			if res.PartialErr != nil {
				t.Fatalf("不应有部分错误: %v", res.PartialErr)
			}
			if len(res.Messages) != 1 {
				t.Fatalf("应产出 1 条消息: %d", len(res.Messages))
			}
			if got := res.Messages[0].Model; got != tc.wantModel {
				t.Fatalf("Model = %q, want %q", got, tc.wantModel)
			}
		})
	}
}

// 用例：耗时过滤门——output 不足 200、时长不足 1s 或超过 1h 的估算一律落 0。
func TestAntigravityCollectAdvancedDurationGate(t *testing.T) {
	cases := []struct {
		name         string
		outputTokens int64
		firstMS      int64
		wantDuration int64
	}{
		{"199 输出不足门槛", 199, 3808, 0},
		{"200 输出但 999ms 不足 1s", 200, 999, 0},
		{"200 输出恰好 1000ms 计入", 200, 1000, 1000},
		{"超过 1 小时上限落 0", 200, 3_600_001, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			appRoot := agyFXNewRoot(t, base, "app-root")
			cfg := agyFXNewConfig(appRoot, "", "")
			id := "agy-adv-dur"
			agyAXSeedOnePRSession(t, appRoot, id, "耗时门槛提问", "gemini-4-carbon-high", 1000, tc.outputTokens)
			agyFXSeedConversationDB(t, filepath.Join(appRoot, "conversations", id+".db"),
				[]agyFXNativeStep{{Idx: 1, GenIdx: 0, Tier: "Gemini 4 Carbon (High)", Base: "gemini-4-carbon",
					FirstTokenMS: tc.firstMS, StreamingMS: 0}})

			res := agyAXCollect(t, NewAntigravityCollector(cfg))
			if res.PartialErr != nil {
				t.Fatalf("不应有部分错误: %v", res.PartialErr)
			}
			if len(res.Messages) != 1 {
				t.Fatalf("应产出 1 条消息: %d", len(res.Messages))
			}
			m := res.Messages[0]
			if m.DurationMS != tc.wantDuration {
				t.Fatalf("DurationMS = %d, want %d", m.DurationMS, tc.wantDuration)
			}
			// candidate 具体时忽略伴生库模型，但耗时仍取伴生库。
			if m.Model != "gemini-4-carbon-high" {
				t.Fatalf("行内具体模型应直接落库: %q", m.Model)
			}
		})
	}
}

// 用例：双指纹联动·伴生库晚到——首轮无伴生库落占位模型且已进缓存；伴生
// 库随后创建即缓存失效并补出真实模型与耗时；内容再变化模型再次更新。
func TestAntigravityCollectAdvancedCompanionDBLateArrival(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-late"
	convDB := filepath.Join(appRoot, "conversations", id+".db")
	agyFXWriteTranscript(t, appRoot, id, []string{
		agyTLUser(t, 0, agyPTTime(0), "晚到伴生库提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "Orchestrator (Carbon)", 1000, 300, 0, 0, nil),
	})

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if first.PartialErr != nil {
		t.Fatalf("首轮不应有部分错误: %v", first.PartialErr)
	}
	if len(first.Messages) != 1 || first.Messages[0].Model != "orchestrator-carbon" {
		t.Fatalf("无伴生库应保留模式名占位: %+v", first.Messages)
	}
	if first.Messages[0].DurationMS != 0 {
		t.Fatalf("无伴生库耗时应为 0: %d", first.Messages[0].DurationMS)
	}

	second := agyAXCollect(t, collector)
	if len(second.FileStatuses) != 0 {
		t.Fatalf("首轮结果应已进缓存: %+v", second.FileStatuses)
	}

	// 伴生库晚到创建：轨迹指纹不变、伴生库指纹从零值变为非零 → 未命中。
	agyFXSeedConversationDB(t, convDB, []agyFXNativeStep{{
		Idx: 1, GenIdx: 0,
		Tier: "Orchestrator (Carbon)", Base: "gemini-pro-orchestrator",
		FirstTokenMS: 3000, StreamingMS: 0,
	}})
	third := agyAXCollect(t, collector)
	if len(third.FileStatuses) == 0 {
		t.Fatal("伴生库晚到创建应使命中失效、重读文件")
	}
	if len(third.Messages) != 1 || third.Messages[0].Model != "gemini-4-carbon" {
		t.Fatalf("应按伴生库底层模型定稿: %+v", third.Messages)
	}
	if third.Messages[0].DurationMS != 3000 {
		t.Fatalf("DurationMS = %d, want 3000", third.Messages[0].DurationMS)
	}

	// 等长不同内容的 blob（底层模型同为 23 字节）：指纹仍必须变化。
	agyAXUpdateConversationDBGenData(t, convDB, 0, agyNTGenData(
		"Orchestrator (Carbon)", "gemini-flash-worker-agy", 3000, 0))
	fourth := agyAXCollect(t, collector)
	if len(fourth.FileStatuses) == 0 {
		t.Fatal("伴生库内容变化应使命中失效、重读文件")
	}
	if len(fourth.Messages) != 1 || fourth.Messages[0].Model != "gemini-4-hydrogen" {
		t.Fatalf("伴生库内容变化后模型应再次更新: %+v", fourth.Messages)
	}
	if fourth.Messages[0].DurationMS != 3000 {
		t.Fatalf("更新后的耗时不应变化: %d", fourth.Messages[0].DurationMS)
	}
}

type agyAXNativeArrivalHandler struct {
	slog.Handler
	createDB func()
}

func (h agyAXNativeArrivalHandler) Handle(ctx context.Context, rec slog.Record) error {
	if rec.Message == "antigravity 伴生库不存在，跳过原生增强" {
		h.createDB()
	}
	return h.Handler.Handle(ctx, rec)
}

func TestAntigravityCollectAdvancedCompanionDBArrivesDuringCollect(t *testing.T) {
	requireFileIdentity(t)
	root := agyFXNewRoot(t, t.TempDir(), "app-root")
	const id = "agy-late-in-round"
	agyAXSeedOnePRSession(t, root, id, "晚到伴生库", "", 100, 260)
	convDB := filepath.Join(root, "conversations", id+".db")

	// 在本轮已经判定伴生库缺失后才创建库，精确覆盖读取与写缓存之间的窗口。
	created := false
	logger := slog.New(agyAXNativeArrivalHandler{
		Handler: slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}),
		createDB: func() {
			agyFXSeedConversationDB(t, convDB, []agyFXNativeStep{{
				Idx: 1, Tier: "Gemini 4 Neon (High)", FirstTokenMS: 1500, StreamingMS: 5000,
			}})
			created = true
		},
	})
	collector := NewAntigravityCollector(agyFXNewConfig(root, "", ""))
	first, err := collector.Collect(context.Background(), CollectRequest{}, logger)
	if err != nil || first.PartialErr != nil || !created {
		t.Fatalf("首轮采集或伴生库创建失败: created=%t err=%v partialErr=%v", created, err, first.PartialErr)
	}
	if len(first.Messages) != 1 || first.Messages[0].Model != "unknown" || first.Messages[0].DurationMS != 0 {
		t.Fatalf("首轮应使用缺库时的回退值: %+v", first.Messages)
	}

	second := agyAXCollect(t, collector)
	if len(second.Messages) != 1 || second.Messages[0].Model != "gemini-4-neon-high" || second.Messages[0].DurationMS != 6500 {
		t.Fatalf("次轮应补齐新库中的模型和耗时: %+v", second.Messages)
	}
}

func TestAntigravityCollectAdvancedSymlinkTargetWalInvalidatesCache(t *testing.T) {
	agyDTSkipWindows(t)
	requireFileIdentity(t)
	root := agyFXNewRoot(t, t.TempDir(), "app-root")
	const id = "agy-symlink-wal"
	agyAXSeedOnePRSession(t, root, id, "软链接伴生库", "", 100, 260)
	convDB := filepath.Join(root, "conversations", id+".db")
	targetDB := filepath.Join(root, "conversations", "target", id+".db")
	agyFXSeedConversationDB(t, targetDB, []agyFXNativeStep{{
		Idx: 1, GenIdx: 1, Tier: "Gemini 4 Neon (High)", FirstTokenMS: 1500, StreamingMS: 5000,
	}})
	if err := os.Symlink(targetDB, convDB); err != nil {
		t.Fatal(err)
	}

	writer, err := sql.Open("sqlite", sqliteTestURI(t, targetDB))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec(`PRAGMA wal_autocheckpoint=0`); err != nil {
		t.Fatal(err)
	}

	collector := NewAntigravityCollector(agyFXNewConfig(root, "", ""))
	first := agyAXCollect(t, collector)
	if len(first.Messages) != 1 || first.Messages[0].Model != "gemini-4-neon-high" || first.Messages[0].DurationMS != 6500 {
		t.Fatalf("首轮应读到软链接目标库的初始记录: %+v", first.Messages)
	}
	if cached := agyAXCollect(t, collector); len(cached.FileStatuses) != 0 {
		t.Fatalf("写 WAL 前应命中缓存: %+v", cached.FileStatuses)
	}

	data := agyNTGenData("Gemini 4 Argon (High)", "gemini-4-argon", 2500, 6000)
	if _, err := writer.Exec(`UPDATE gen_metadata SET data = ? WHERE idx = 1`, data); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(targetDB + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("目标库应有未 checkpoint 的 WAL: %v", err)
	}
	updated := agyAXCollect(t, collector)
	if len(updated.Messages) != 1 || updated.Messages[0].Model != "gemini-4-argon-high" || updated.Messages[0].DurationMS != 8500 {
		t.Fatalf("应从软链接目标的 WAL 读到新值: %+v", updated.Messages)
	}
}

// 用例：双指纹联动·仅 -wal 变化——主库不动、新建非空 -wal 即使命中失效。
func TestAntigravityCollectAdvancedWalOnlyInvalidatesCache(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-wal"
	convDB := filepath.Join(appRoot, "conversations", id+".db")
	agyAXSeedOnePRSession(t, appRoot, id, "wal 失效提问", "gemini-4-carbon-high", 1000, 250)
	agyFXSeedConversationDB(t, convDB, []agyFXNativeStep{{
		Idx: 1, GenIdx: 0, Tier: "Gemini 4 Carbon (High)", Base: "gemini-4-carbon",
		FirstTokenMS: 5000, StreamingMS: 0,
	}})

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if len(first.Messages) != 1 || first.Messages[0].DurationMS != 5000 {
		t.Fatalf("首轮应正常带时长产出: %+v", first.Messages)
	}
	second := agyAXCollect(t, collector)
	if len(second.FileStatuses) != 0 {
		t.Fatalf("未变化前应命中缓存: %+v", second.FileStatuses)
	}

	// 客户端在 WAL 写入未 checkpoint 的页，指纹应随之变化。
	if err := os.WriteFile(convDB+"-wal", []byte("unmerged-wal-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	third := agyAXCollect(t, collector)
	if len(third.FileStatuses) == 0 {
		t.Fatal("仅 -wal 变化就应使命中失效、重读文件")
	}
	if len(third.Messages) != 1 {
		t.Fatalf("失效重读仍应正常产出: %d", len(third.Messages))
	}
	if third.PartialErr != nil {
		t.Fatalf("-wal 变化不是故障，不应记错误: %v", third.PartialErr)
	}
}

// 用例：瞬时繁忙防回退——伴生库被打开失败（覆写为垃圾字节）时沿用上次
// 成功读出的模型与耗时，本轮不写缓存；恢复后重读正常并重新进缓存。
func TestAntigravityCollectAdvancedNativeFailureMemoFallback(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-busy"
	convDB := filepath.Join(appRoot, "conversations", id+".db")
	seed := []agyFXNativeStep{{
		Idx: 1, GenIdx: 0,
		Tier: "Orchestrator (Carbon)", Base: "gemini-pro-orchestrator",
		FirstTokenMS: 3000, StreamingMS: 0,
	}}
	agyFXWriteTranscript(t, appRoot, id, []string{
		agyTLUser(t, 0, agyPTTime(0), "瞬时繁忙提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "Orchestrator (Carbon)", 1000, 300, 0, 0, nil),
	})
	agyFXSeedConversationDB(t, convDB, seed)

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if len(first.Messages) != 1 || first.Messages[0].Model != "gemini-4-carbon" || first.Messages[0].DurationMS != 3000 {
		t.Fatalf("首轮应按伴生库定稿: %+v", first.Messages)
	}

	// 模拟瞬时繁忙：库文件被覆写为非 SQLite 内容（mtime/size 变化 → 未命中）。
	if err := os.WriteFile(convDB, []byte("this is not a sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := agyAXCollect(t, collector)
	if second.PartialErr != nil {
		t.Fatalf("伴生库瞬时故障不应记部分错误: %v", second.PartialErr)
	}
	if len(second.FileStatuses) == 0 {
		t.Fatal("故障轮未写缓存，应重读文件并产出文件状态")
	}
	if len(second.Messages) != 1 {
		t.Fatalf("故障轮仍应产出消息: %d", len(second.Messages))
	}
	// 防回退：绝不把已恢复过的结果冲回占位值。
	if second.Messages[0].Model != "gemini-4-carbon" || second.Messages[0].DurationMS != 3000 {
		t.Fatalf("故障轮应沿用防回退记忆，got %q/%d",
			second.Messages[0].Model, second.Messages[0].DurationMS)
	}

	// 恢复伴生库后重读正常；再下一轮命中缓存。
	if err := os.Remove(convDB); err != nil {
		t.Fatal(err)
	}
	agyFXSeedConversationDB(t, convDB, seed)
	third := agyAXCollect(t, collector)
	if len(third.FileStatuses) == 0 {
		t.Fatal("故障态未写缓存，恢复后应重读文件")
	}
	if len(third.Messages) != 1 || third.Messages[0].Model != "gemini-4-carbon" || third.Messages[0].DurationMS != 3000 {
		t.Fatalf("恢复后应按伴生库正常定稿: %+v", third.Messages)
	}
	fourth := agyAXCollect(t, collector)
	if len(fourth.FileStatuses) != 0 {
		t.Fatalf("恢复轮结果应进缓存: %+v", fourth.FileStatuses)
	}
}

// 用例：伴生库缺失不算故障——candidate 无处可取时模型落 unknown，
// 无部分错误且结果照常进缓存（与已有具体行内模型的缺失用例互补）。
func TestAntigravityCollectAdvancedUnknownModelNoNativeDB(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-unknown"
	// UI 无 Model Selection 设置、PR 行内无 model、无伴生库。
	agyAXSeedOnePRSession(t, appRoot, id, "无模型信息提问", "", 1000, 300)

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if first.PartialErr != nil {
		t.Fatalf("伴生库缺失不应记错误: %v", first.PartialErr)
	}
	if len(first.Messages) != 1 || first.Messages[0].Model != "unknown" {
		t.Fatalf("candidate 与伴生库皆无时应落 unknown: %+v", first.Messages)
	}
	second := agyAXCollect(t, collector)
	if len(second.FileStatuses) != 0 {
		t.Fatalf("伴生库缺失属正常态应可写缓存: %+v", second.FileStatuses)
	}
}

// 用例：轨迹选择——transcript.jsonl 优先，缺失回退 transcript_full.jsonl；
// logs/chunks/ 下的同名文件与其他杂散文件永不读取；两者并存取紧凑版。
func TestAntigravityCollectAdvancedTranscriptFullFallback(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")

	// 会话 A：只有 transcript_full.jsonl；chunks/ 下放同名垃圾与杂散文件。
	idFull := "agy-adv-fullonly"
	fullLines := []string{
		agyTLUser(t, 0, agyPTTime(0), "完整版回退提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 777, 0, 0, nil),
	}
	agyMTWriteFile(t, filepath.Join(appRoot, "brain", idFull, ".system_generated", "logs", "transcript_full.jsonl"),
		strings.Join(fullLines, "\n")+"\n")
	chunksDir := filepath.Join(appRoot, "brain", idFull, ".system_generated", "logs", "chunks")
	agyMTWriteFile(t, filepath.Join(chunksDir, "transcript.jsonl"), "{garbage not json\n")
	agyMTWriteFile(t, filepath.Join(chunksDir, "chunk-0.jsonl"), "whatever\n")

	// 会话 B：两份并存，取 transcript.jsonl（内容与 full 版可区分）。
	idBoth := "agy-adv-both"
	logsDir := filepath.Join(appRoot, "brain", idBoth, ".system_generated", "logs")
	agyMTWriteFile(t, filepath.Join(logsDir, "transcript.jsonl"),
		agyTLUser(t, 0, agyPTTime(0), "并存取紧凑版", false)+"\n"+
			agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 111, 0, 0, nil)+"\n")
	agyMTWriteFile(t, filepath.Join(logsDir, "transcript_full.jsonl"),
		agyTLUser(t, 0, agyPTTime(0), "不应读到完整版", false)+"\n"+
			agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 222, 0, 0, nil)+"\n")

	res := agyAXCollect(t, NewAntigravityCollector(cfg))
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}
	if len(res.Messages) != 2 {
		t.Fatalf("两个会话各应产出 1 条消息: %d", len(res.Messages))
	}
	if len(res.FileStatuses) != 2 {
		t.Fatalf("应有 2 条文件状态: %d", len(res.FileStatuses))
	}
	paths := make(map[string]FileScanStatus, len(res.FileStatuses))
	for _, st := range res.FileStatuses {
		paths[filepath.Base(st.Path)] = st
	}
	fullSt, ok := paths["transcript_full.jsonl"]
	if !ok {
		t.Fatalf("会话 A 应读到 transcript_full.jsonl: %+v", res.FileStatuses)
	}
	if fullSt.BadLines != 0 {
		t.Fatalf("chunks/ 下的垃圾同名文件不应被读取: %+v", fullSt)
	}
	if m, ok := agyFXMessageByStep(res.Messages, idFull+":step:1"); !ok || m.OutputTokens != 777 {
		t.Fatalf("会话 A 产出应来自 transcript_full.jsonl: %+v", m)
	}
	bothSt, ok := paths["transcript.jsonl"]
	if !ok {
		t.Fatalf("会话 B 应读到 transcript.jsonl: %+v", res.FileStatuses)
	}
	if bothSt.BadLines != 0 {
		t.Fatalf("会话 B 不应有坏行: %+v", bothSt)
	}
	if m, ok := agyFXMessageByStep(res.Messages, idBoth+":step:1"); !ok || m.OutputTokens != 111 {
		t.Fatalf("两份并存时应取 transcript.jsonl 的内容: %+v", m)
	}
}

// 用例：归档照常——注解带 archived 标记的会话照常采集，标题仍取注解值。
func TestAntigravityCollectAdvancedArchivedAnnotation(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-archived"
	agyAXSeedOnePRSession(t, appRoot, id, "归档会话提问", "gemini-4-carbon-high", 1000, 250)
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{{ID: id, Title: "摘要标题"}})
	// 实测归档注解全文形态：字段以两个空格分隔，含嵌套时间戳消息。
	agyMTWriteFile(t, filepath.Join(appRoot, "annotations", id+".pbtxt"),
		`title:"归档标题"  archived:true  archival_status_timestamp:{seconds:1  nanos:2}`)

	res := agyAXCollect(t, NewAntigravityCollector(cfg))
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}
	if len(res.Messages) != 1 {
		t.Fatalf("归档不应影响消息产出: %d", len(res.Messages))
	}
	s, ok := agyFXSessionByID(res.Sessions, id)
	if !ok {
		t.Fatal("归档会话应产出会话行")
	}
	if s.Title != "归档标题" {
		t.Fatalf("注解标题应优先于摘要标题，got %q", s.Title)
	}
}

// 用例：项目表兜底——workspace 为空且绑定具体项目时目录取项目表 gitFolder；
// outside-of-project 不查项目表，目录与项目均为空。
func TestAntigravityCollectAdvancedProjectTableFallback(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	projPath := filepath.Join(base, "proj")
	projURI := agyFXFileURI(projPath)

	idP := "agy-adv-proj"
	agyAXSeedOnePRSession(t, appRoot, idP, "项目绑定提问", "gemini-4-carbon-high", 1000, 250)
	idO := "agy-adv-outside"
	agyAXSeedOnePRSession(t, appRoot, idO, "临时会话提问", "gemini-4-carbon-high", 1000, 250)
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{
		{ID: idP, ProjectID: "pid"},
		{ID: idO, ProjectID: "outside-of-project"},
	})
	agyFXSeedProject(t, filepath.Join(base, "config"), "pid", projURI)

	res := agyAXCollect(t, NewAntigravityCollector(cfg))
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}
	pSess, ok := agyFXSessionByID(res.Sessions, idP)
	if !ok {
		t.Fatal("缺少项目绑定会话行")
	}
	if pSess.Directory != projPath {
		t.Fatalf("workspace 为空时应按 project_id 查项目表，got %q want %q", pSess.Directory, projPath)
	}
	if pSess.Project != projectBase(projPath) {
		t.Fatalf("Project 应按目录推导，got %q", pSess.Project)
	}
	pMsg, ok := agyFXMessageByStep(res.Messages, idP+":step:1")
	if !ok || pMsg.Directory != projPath || pMsg.Project != projectBase(projPath) {
		t.Fatalf("消息应携带相同目录与项目: %+v", pMsg)
	}
	oSess, ok := agyFXSessionByID(res.Sessions, idO)
	if !ok {
		t.Fatal("缺少临时会话行")
	}
	if oSess.Directory != "" || oSess.Project != "" {
		t.Fatalf("outside-of-project 不查项目表，目录与项目应为空: %+v", oSess)
	}
}

// 用例：结构化 content（对象与数组形态）不触发坏行，标题取摘要库，结果进缓存。
func TestAntigravityCollectAdvancedStructuredContent(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")

	idObj := "agy-adv-cobj"
	agyFXWriteTranscript(t, appRoot, idObj, []string{
		agyTL(t, map[string]any{
			"step_index": 0, "source": "user", "type": "USER_INPUT", "status": "DONE",
			"created_at": agyPTTime(0), "content": map[string]any{"text": "对象形态提问"},
		}),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
	})
	idArr := "agy-adv-carr"
	agyFXWriteTranscript(t, appRoot, idArr, []string{
		agyTL(t, map[string]any{
			"step_index": 0, "source": "user", "type": "USER_INPUT", "status": "DONE",
			"created_at": agyPTTime(0), "content": []any{"a", map[string]any{"text": "b"}},
		}),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
	})
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{
		{ID: idObj, Title: "对象标题"},
		{ID: idArr, Title: "数组标题"},
	})

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if first.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", first.PartialErr)
	}
	if len(first.Messages) != 2 {
		t.Fatalf("两个会话各应产出 1 条消息: %d", len(first.Messages))
	}
	for _, st := range first.FileStatuses {
		if st.BadLines != 0 {
			t.Fatalf("结构化 content 不应触发坏行: %+v", st)
		}
	}
	objSess, ok := agyFXSessionByID(first.Sessions, idObj)
	if !ok || objSess.Title != "对象标题" {
		t.Fatalf("对象形态会话标题应取摘要: %+v", objSess)
	}
	arrSess, ok := agyFXSessionByID(first.Sessions, idArr)
	if !ok || arrSess.Title != "数组标题" {
		t.Fatalf("数组形态会话标题应取摘要: %+v", arrSess)
	}
	second := agyAXCollect(t, collector)
	if len(second.FileStatuses) != 0 {
		t.Fatalf("结构化 content 会话应进缓存: %+v", second.FileStatuses)
	}
}

// 用例：坏行不进缓存但好行照常——混入一行非法 JSON 时完整行正常产出、
// 记 BadLines，PartialErr 为 nil，二次采集重读文件。
func TestAntigravityCollectAdvancedBadLineNotCached(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-badline"
	agyFXWriteTranscript(t, appRoot, id, []string{
		"{not json at all",
		agyTLUser(t, 0, agyPTTime(0), "坏行会话提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
	})

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if first.PartialErr != nil {
		t.Fatalf("坏行是解析层证据，不应记部分错误: %v", first.PartialErr)
	}
	if len(first.Messages) != 1 {
		t.Fatalf("完整行应照常产出: %d", len(first.Messages))
	}
	if len(first.FileStatuses) != 1 || first.FileStatuses[0].BadLines != 1 || first.FileStatuses[0].FirstBadErr == nil {
		t.Fatalf("应记 1 条坏行证据: %+v", first.FileStatuses)
	}
	second := agyAXCollect(t, collector)
	if len(second.FileStatuses) == 0 {
		t.Fatal("有坏行不写缓存，二次采集应重读文件")
	}
}

// 用例：悬空 RUNNING 被后续 DONE 覆盖（状态定稿语义）后解析完整，
// 只计 1 条且结果进缓存（与已有悬空 RUNNING 不缓存的用例互补）。
func TestAntigravityCollectAdvancedRunningCoveredCached(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-cover"
	agyFXWriteTranscript(t, appRoot, id, []string{
		agyTLUser(t, 0, agyPTTime(0), "状态定稿提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "RUNNING", "gemini-4-carbon-high", 0, 0, 0, 0, nil),
		agyFXPlanLine(t, 1, agyPTTime(20), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
	})

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if first.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", first.PartialErr)
	}
	if len(first.Messages) != 1 {
		t.Fatalf("RUNNING 后 DONE 只应计 1 条: %d", len(first.Messages))
	}
	if m, ok := agyFXMessageByStep(first.Messages, id+":step:1"); !ok || m.OutputTokens != 250 {
		t.Fatalf("应取 DONE 行的计数: %+v", m)
	}
	second := agyAXCollect(t, collector)
	if len(second.FileStatuses) != 0 {
		t.Fatalf("无悬空 RUNNING 时应进缓存: %+v", second.FileStatuses)
	}
}

// 用例：标题链与晚到摘要——元数据不在缓存指纹里：轨迹命中缓存的同时，
// 摘要库与注解的变化仍逐轮生效。
func TestAntigravityCollectAdvancedTitleChainLateSummary(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-title"
	agyAXSeedOnePRSession(t, appRoot, id, "标题链兜底提问", "gemini-4-carbon-high", 1000, 250)

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if len(first.SessionMetaUpdates) != 1 {
		t.Fatalf("应无条件产出元数据更新: %d", len(first.SessionMetaUpdates))
	}
	if got := first.SessionMetaUpdates[0].Title; got != "标题链兜底提问" {
		t.Fatalf("无摘要无注解时标题应取轨迹首条提问，got %q", got)
	}

	// 晚到摘要库：轨迹未变（缓存命中），标题仍要更新。
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{{ID: id, Title: "From Summary"}})
	second := agyAXCollect(t, collector)
	if len(second.FileStatuses) != 0 {
		t.Fatalf("轨迹未变应命中缓存: %+v", second.FileStatuses)
	}
	if len(second.SessionMetaUpdates) != 1 || second.SessionMetaUpdates[0].Title != "From Summary" {
		t.Fatalf("晚到摘要应更新标题: %+v", second.SessionMetaUpdates)
	}

	// 晚到注解：注解标题优先级最高。
	agyFXSeedAnnotation(t, appRoot, id, "From Annotation")
	third := agyAXCollect(t, collector)
	if len(third.SessionMetaUpdates) != 1 || third.SessionMetaUpdates[0].Title != "From Annotation" {
		t.Fatalf("注解标题应优先于摘要标题: %+v", third.SessionMetaUpdates)
	}
}

// 用例：撤回会话的缓存一致性——第二轮命中缓存后 6 条消息的 ID/Model/
// TotalTokens 与首轮完全一致。
func TestAntigravityCollectAdvancedRewindCacheStable(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-rewind"
	agyFXWriteTranscript(t, appRoot, id, agyFXRewindLines(t, "gemini-4-hydrogen-low", "gemini-4-hydrogen-low"))

	collector := NewAntigravityCollector(cfg)
	first := agyAXCollect(t, collector)
	if len(first.Messages) != 6 {
		t.Fatalf("撤回会话应产出 6 条消息: %d", len(first.Messages))
	}
	second := agyAXCollect(t, collector)
	if len(second.FileStatuses) != 0 {
		t.Fatalf("轨迹未变应命中缓存: %+v", second.FileStatuses)
	}
	if len(second.Messages) != len(first.Messages) {
		t.Fatalf("命中缓存的产出条数应一致: %d vs %d", len(second.Messages), len(first.Messages))
	}
	for i, m := range first.Messages {
		n := second.Messages[i]
		if n.ID != m.ID || n.Model != m.Model || n.TotalTokens != m.TotalTokens {
			t.Fatalf("第 %d 条消息缓存前后应一致:\nfirst=%+v\nsecond=%+v", i, m, n)
		}
	}
}

// 用例：全克隆空会话被跳过——轨迹全部 is_historical_step 时无任何产出。
func TestAntigravityCollectAdvancedAllHistoricalSkipped(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-adv-clone"
	agyFXWriteTranscript(t, appRoot, id, []string{
		agyTLUser(t, 0, agyPTTime(0), "克隆提问兜底", true),
		agyTLHistPlan(t, 1, agyPTTime(10), "gemini-4-hydrogen-low", 9001, 91, 0),
		agyTLHistPlan(t, 3, agyPTTime(20), "gemini-4-hydrogen-low", 9002, 92, 0),
	})

	res := agyAXCollect(t, NewAntigravityCollector(cfg))
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}
	if len(res.Messages) != 0 || len(res.Sessions) != 0 ||
		len(res.SessionRelations) != 0 || len(res.SessionMetaUpdates) != 0 {
		t.Fatalf("全克隆空会话不应有任何产出: %+v", res)
	}
}

// agyAXSeedSideQuestionPair 建一对父会话 agy-side-p 与侧边提问 agy-side-q：
// 父会话 2 条请求并绑定工作区；侧问轨迹从自己的步号开始（96–103，不含父会话
// 克隆行），其伴生库 idx 1 是从父会话拷来的克隆步，97 / 103 才是侧问自己的
// 请求。返回父会话工作区路径。
func agyAXSeedSideQuestionPair(t *testing.T, appRoot string) string {
	t.Helper()
	projPath := filepath.Join(t.TempDir(), "proj")
	projURI := agyFXFileURI(projPath)
	agyFXWriteTranscript(t, appRoot, "agy-side-p", []string{
		agyTLUser(t, 0, agyPTTime(0), "父会话提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-medium", 900, 300, 0, 0, nil),
		agyFXPlanLine(t, 2, agyPTTime(20), "DONE", "gemini-4-hydrogen-high", 800, 250, 0, 0, nil),
	})
	agyFXWriteTranscript(t, appRoot, "agy-side-q", []string{
		agyTLUser(t, 96, agyPTTime(30), "我想用当前会话进行修复，这是个辅助会话", false),
		agyFXPlanLine(t, 97, agyPTTime(40), "DONE", "gemini-4-neon-medium", 700, 297, 0, 0, nil),
		agyFXPlanLine(t, 103, agyPTTime(50), "DONE", "gemini-4-argon-high", 600, 2025, 0, 0, nil),
	})
	agyFXSeedConversationDB(t, filepath.Join(appRoot, "conversations", "agy-side-q.db"), []agyFXNativeStep{
		{Idx: 1, GenIdx: 1, Tier: "Gemini 4 Carbon (Medium)", Base: "gemini-4-carbon", FirstTokenMS: 5000, StreamingMS: 5000},
		{Idx: 97, GenIdx: 97, Tier: "Gemini 4 Neon (Medium)", Base: "gemini-4-neon", FirstTokenMS: 6000, StreamingMS: 4000},
		{Idx: 103, GenIdx: 103, Tier: "Gemini 4 Argon (High)", Base: "gemini-4-argon-trial", FirstTokenMS: 30000, StreamingMS: 11895},
	})
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{
		{ID: "agy-side-p", Title: "Review", WorkspaceURIs: `["` + projURI + `"]`},
	})
	return projPath
}

// 用例：侧边提问（Side Question）没有子代理描述符、在摘要库没有自己的行，父关系
// 与标题只记在父会话注解——应采到自己的消息、建立父关系、取侧问标题并沿父链
// 继承工作区；以轨迹为准，伴生库里的父会话克隆步不产出消息，耗时取侧问自己
// 的同号步。
func TestAntigravityCollectAdvancedSideQuestion(t *testing.T) {
	appRoot := agyFXNewRoot(t, t.TempDir(), "app-root")
	projPath := agyAXSeedSideQuestionPair(t, appRoot)
	// 字段形态取自真实数据：标题、侧问级联 ID、侧问标题表、plan_execute。
	agyFXSeedAnnotationRaw(t, appRoot, "agy-side-p",
		`title:"Review"  side_question_cascade_ids:"agy-side-q"  side_question_titles:{key:"agy-side-q"  value:"Hydrogen Model Selection Guide"}  plan_execute:true`)
	// 侧问自身的注解只有 plan_execute，没有标题。
	agyFXSeedAnnotationRaw(t, appRoot, "agy-side-q", `plan_execute:true`)

	res := agyAXCollect(t, NewAntigravityCollector(agyFXNewConfig(appRoot, "", "")))
	if counts := agyFXCountByClient(res.Messages); counts["Antigravity App"] != 4 {
		t.Fatalf("应有父会话 2 条 + 侧问 2 条，克隆步不产出: %v", counts)
	}
	if len(res.Sessions) != 2 {
		t.Fatalf("应有父会话与侧问两个会话行: %+v", res.Sessions)
	}
	want := map[string]struct {
		model string
		dur   int64
	}{
		"agy-side-q:step:97":  {"gemini-4-neon-medium", 10000},
		"agy-side-q:step:103": {"gemini-4-argon-high", 41895},
	}
	for id, w := range want {
		m, ok := agyFXMessageByStep(res.Messages, id)
		if !ok {
			t.Fatalf("缺少侧问消息 %s", id)
		}
		if m.AgentParentID != "agy-side-p" || m.Model != w.model || m.DurationMS != w.dur {
			t.Fatalf("侧问消息 %s = 模型 %q 耗时 %d 父 %q，期望 模型 %q 耗时 %d 父 agy-side-p",
				id, m.Model, m.DurationMS, m.AgentParentID, w.model, w.dur)
		}
	}
	pm, ok := agyFXMessageByStep(res.Messages, "agy-side-p:step:1")
	if !ok || pm.AgentParentID != "" || pm.Model != "gemini-4-carbon-medium" || pm.DurationMS != 0 {
		t.Fatalf("父会话消息不应受侧问伴生库克隆步影响: %+v", pm)
	}
	q, ok := agyFXSessionByID(res.Sessions, "agy-side-q")
	if !ok {
		t.Fatal("缺少侧问会话行")
	}
	if q.Title != "Hydrogen Model Selection Guide" {
		t.Fatalf("侧问标题应取父会话注解的 side_question_titles: %+v", q)
	}
	if q.AgentParentID != "agy-side-p" {
		t.Fatalf("侧问应带父会话 ID: %+v", q)
	}
	if q.Directory != projPath || q.Project != projectBase(projPath) {
		t.Fatalf("侧问目录与项目应沿父链继承: %+v", q)
	}
	p, ok := agyFXSessionByID(res.Sessions, "agy-side-p")
	if !ok || p.AgentParentID != "" || p.Title != "Review" {
		t.Fatalf("父会话行不应被改变: %+v", p)
	}
}

// 用例：父会话注解没有侧问字段时，父关系回退到摘要库 conversation_parents；此时
// 没有侧问标题，按既有链回退到轨迹首句。
func TestAntigravityCollectAdvancedSideQuestionParentsTableFallback(t *testing.T) {
	appRoot := agyFXNewRoot(t, t.TempDir(), "app-root")
	projPath := agyAXSeedSideQuestionPair(t, appRoot)
	agyFXSeedAnnotationRaw(t, appRoot, "agy-side-p", `title:"Review"`)
	agyFXSeedSummaryParents(t, appRoot, [2]string{"agy-side-q", "agy-side-p"})

	res := agyAXCollect(t, NewAntigravityCollector(agyFXNewConfig(appRoot, "", "")))
	m, ok := agyFXMessageByStep(res.Messages, "agy-side-q:step:97")
	if !ok || m.AgentParentID != "agy-side-p" {
		t.Fatalf("父关系应由 conversation_parents 提供: %+v", m)
	}
	q, ok := agyFXSessionByID(res.Sessions, "agy-side-q")
	if !ok {
		t.Fatal("缺少侧问会话行")
	}
	if q.AgentParentID != "agy-side-p" || q.Directory != projPath {
		t.Fatalf("父关系与目录继承应生效: %+v", q)
	}
	if !strings.Contains(q.Title, "辅助会话") {
		t.Fatalf("没有侧问标题时应回退到首句: %+v", q)
	}
}

// 用例：父关系来源冲突时沿用既有优先级——摘要库 conversation_parents 优先于侧问
// 注解，子代理描述符优先于侧问注解；侧问标题仍只来自注解。
func TestAntigravityCollectAdvancedSideQuestionSourcePrecedence(t *testing.T) {
	appRoot := agyFXNewRoot(t, t.TempDir(), "app-root")
	projPath := agyAXSeedSideQuestionPair(t, appRoot)
	agyFXWriteTranscript(t, appRoot, "agy-side-d", []string{
		agyTLUser(t, 0, agyPTTime(5), "描述符子代理提问", false),
		agyFXPlanLine(t, 1, agyPTTime(15), "DONE", "gemini-3.5-flash-lite", 600, 180, 0, 0, nil),
	})
	// 父注解把两个子会话都归到 agy-side-note；另有更可信的来源指向 agy-side-p。
	agyFXSeedAnnotationRaw(t, appRoot, "agy-side-note",
		`side_question_cascade_ids:"agy-side-q" side_question_cascade_ids:"agy-side-d" `+
			`side_question_titles:{key:"agy-side-q"  value:"Guide"} side_question_titles:{key:"agy-side-d"  value:"Reviewer"}`)
	agyFXSeedSummaryParents(t, appRoot, [2]string{"agy-side-q", "agy-side-p"})
	agyFXSeedSubagent(t, appRoot, "agy-side-p", "agy-side-d", "agy-side-d", "Descriptor Role")

	res := agyAXCollect(t, NewAntigravityCollector(agyFXNewConfig(appRoot, "", "")))
	q, ok := agyFXSessionByID(res.Sessions, "agy-side-q")
	if !ok || q.AgentParentID != "agy-side-p" || q.Title != "Guide" || q.Directory != projPath {
		t.Fatalf("侧问应以摘要库父关系为准并保留注解标题: %+v", q)
	}
	d, ok := agyFXSessionByID(res.Sessions, "agy-side-d")
	if !ok || d.AgentParentID != "agy-side-p" || d.Title != "Descriptor Role" {
		t.Fatalf("子代理描述符应优先于侧问注解: %+v", d)
	}
}

// 用例：多根共存时非赢家副本首轮解析后进入基础解析缓存，次轮不再重复读盘解析；
// 若后续原输家因新增步晋升为赢家，仍正常走伴生库增强定稿。
func TestAntigravityCollectAdvancedLoserCopyCached(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	ideRoot := agyFXNewRoot(t, base, "ide-root")

	// App 2 步赢家，IDE 1 步输家。
	agyFXWriteTranscript(t, appRoot, "agy-dup", []string{
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-neon", 100, 50, 0, 0, nil),
		agyFXPlanLine(t, 2, agyPTTime(20), "DONE", "gemini-4-neon", 120, 60, 0, 0, nil),
	})
	agyFXWriteTranscript(t, ideRoot, "agy-dup", []string{
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-neon", 100, 50, 0, 0, nil),
	})

	c := NewAntigravityCollector(agyFXNewConfig(appRoot, "", ideRoot))
	r1 := agyAXCollect(t, c)
	if len(r1.FileStatuses) != 2 {
		t.Fatalf("首轮应实际解析两份副本，FileStatuses=%d", len(r1.FileStatuses))
	}
	// 次轮文件均未变：App 命中定稿缓存，IDE 命中基础解析缓存，均不重读盘。
	r2 := agyAXCollect(t, c)
	if len(r2.FileStatuses) != 0 {
		t.Fatalf("次轮两份副本都应命中缓存跳过读盘，FileStatuses=%+v", r2.FileStatuses)
	}
	if len(r2.Messages) != 2 || r2.Messages[0].Client != model.ClientAntigravityApp {
		t.Fatalf("次轮产出应仍为 App 2 条消息: %+v", r2.Messages)
	}
}

// 用例：自定义数据根父目录无 config/projects 时，不得静默回退读取宿主机
// ~/.gemini/config/projects。
func TestAntigravityCollectAdvancedCustomRootDoesNotFallbackHomeConfig(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	// 在假主目录的 ~/.gemini/config/projects 下放置一个同 ID 项目。
	agyFXSeedProject(t, filepath.Join(fakeHome, ".gemini", "config"), "proj-leak", "file:///host/secret-repo")

	// 自定义独立根：刻意不建父目录下的 config/projects。
	customRoot := filepath.Join(t.TempDir(), "isolated-app")
	if err := os.MkdirAll(filepath.Join(customRoot, "brain"), 0o755); err != nil {
		t.Fatal(err)
	}
	agyFXWriteTranscript(t, customRoot, "agy-iso", []string{
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-neon", 100, 50, 0, 0, nil),
	})
	agyFXSeedSummaries(t, customRoot, []agyMTSummaryRow{{
		ID:        "agy-iso",
		Title:     "Isolated",
		ProjectID: "proj-leak",
	}})

	res := agyAXCollect(t, NewAntigravityCollector(agyFXNewConfig(customRoot, "", "")))
	s, ok := agyFXSessionByID(res.Sessions, "agy-iso")
	if !ok {
		t.Fatal("缺少会话 agy-iso")
	}
	if s.Directory != "" || s.Project != "" {
		t.Fatalf("自定义根不应回退读取宿主机 ~/.gemini/config，got dir=%q project=%q", s.Directory, s.Project)
	}
}

// 用例：无轨迹文件的中间层子代理（A -> B -> C，仅 C 有轨迹且有消息，B 只有
// 目录与摘要/子代理父关系）仍应产出 B -> A 的 SessionRelations，防止家族链断裂。
func TestAntigravityCollectAdvancedTranscriptlessMiddleSubagentRelation(t *testing.T) {
	appRoot := agyFXNewRoot(t, t.TempDir(), "app-root")
	// 仅建目录，不写 B 的轨迹文件。
	if err := os.MkdirAll(filepath.Join(appRoot, "brain", "agy-mid-a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appRoot, "brain", "agy-mid-b"), 0o755); err != nil {
		t.Fatal(err)
	}
	agyFXWriteTranscript(t, appRoot, "agy-mid-c", []string{
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-neon", 100, 50, 0, 0, nil),
	})
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{
		{ID: "agy-mid-a", Title: "Root", WorkspaceURIs: `["file:///repo/family"]`},
		{ID: "agy-mid-b", ParentID: "agy-mid-a"},
		{ID: "agy-mid-c", ParentID: "agy-mid-b"},
	})

	res := agyAXCollect(t, NewAntigravityCollector(agyFXNewConfig(appRoot, "", "")))
	var foundMid bool
	for _, rel := range res.SessionRelations {
		if rel.ID == "agy-mid-b" && rel.AgentParentID == "agy-mid-a" && rel.Client == model.ClientAntigravityApp {
			foundMid = true
		}
	}
	if !foundMid {
		t.Fatalf("无轨迹中间层子代理应产出 SessionRelations(agy-mid-b -> agy-mid-a)，got %+v", res.SessionRelations)
	}
}

func TestAntigravityCollectAdvancedMetadataOnlyMiddleSubagent(t *testing.T) {
	for _, source := range []string{"summary", "descriptor"} {
		t.Run(source, func(t *testing.T) {
			root := agyFXNewRoot(t, t.TempDir(), "app-root")
			agyAXSeedOnePRSession(t, root, "agy-parent", "父会话", "gemini-4-neon", 100, 50)
			agyAXSeedOnePRSession(t, root, "agy-leaf", "孙代理", "gemini-4-neon", 100, 50)
			rows := []agyMTSummaryRow{
				{ID: "agy-parent", WorkspaceURIs: `["file:///repo/family"]`},
				{ID: "agy-leaf", ParentID: "agy-middle"},
			}
			if source == "summary" {
				rows = append(rows, agyMTSummaryRow{ID: "agy-middle", ParentID: "agy-parent"})
			} else {
				agyFXSeedSubagent(t, root, "agy-parent", "agy-middle", "agy-middle", "Worker")
			}
			agyFXSeedSummaries(t, root, rows)

			result := agyAXCollect(t, NewAntigravityCollector(agyFXNewConfig(root, "", "")))
			rel, ok := agyFXSessionByID(result.SessionRelations, "agy-middle")
			if !ok || rel.AgentParentID != "agy-parent" || rel.Client != model.ClientAntigravityApp {
				t.Fatalf("应保留中间层到父会话的关系: %+v", result.SessionRelations)
			}
			leaf, ok := agyFXSessionByID(result.Sessions, "agy-leaf")
			if !ok || leaf.AgentParentID != "agy-middle" || leaf.Project != "family" {
				t.Fatalf("孙代理应沿父链继承项目: %+v", leaf)
			}
			msg, ok := agyFXMessageByStep(result.Messages, "agy-leaf:step:1")
			if !ok || msg.Directory == "" || msg.Directory != leaf.Directory || msg.Project != leaf.Project {
				t.Fatalf("消息与会话应共享继承的目录和项目: message=%+v session=%+v", msg, leaf)
			}
		})
	}
}
