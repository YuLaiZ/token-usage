package collector

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/config"
)

// 用例：未启用返回空结果无错；无配置段返回 error。
func TestAntigravityCollectDisabledAndMissingConfig(t *testing.T) {
	base := t.TempDir()
	cfg := agyFXNewConfig(filepath.Join(base, "app"), filepath.Join(base, "cli"), filepath.Join(base, "ide"))
	cfg.Clients["antigravity"] = config.Client{Enabled: false, Paths: cfg.Clients["antigravity"].Paths}

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("未启用应返回空结果无错: %v", err)
	}
	if len(res.Messages) != 0 || len(res.Sessions) != 0 || len(res.SessionRelations) != 0 ||
		len(res.SessionMetaUpdates) != 0 || res.PartialErr != nil {
		t.Fatalf("未启用应返回空结果: %+v", res)
	}

	missing := &config.Config{Clients: map[string]config.Client{}}
	if _, err := NewAntigravityCollector(missing).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger()); err == nil {
		t.Fatal("无 antigravity 配置段应返回 error")
	}
}

// 用例：三端基础采集——各根一个会话，校验消息字段、会话行与文件状态。
func TestAntigravityCollectThreeClientsBasics(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cliRoot := agyFXNewRoot(t, base, "cli-root")
	ideRoot := agyFXNewRoot(t, base, "ide-root")
	cfg := agyFXNewConfig(appRoot, cliRoot, ideRoot)

	sessions := []struct {
		root  string
		id    string
		title string
		tsOff int
	}{
		{appRoot, "agy-app-01", "App 会话标题", 0},
		{cliRoot, "agy-cli-01", "CLI 会话标题", 3600},
		{ideRoot, "agy-ide-01", "IDE 会话标题", 7200},
	}
	for _, s := range sessions {
		agyFXWriteTranscript(t, s.root, s.id, []string{
			agyTLUser(t, 0, agyPTTime(s.tsOff), agyPTSetting("None", "Gemini 4 Carbon (High)"), false),
			// 指定 total 与四项之和（6550）不同，验证指定值优先
			agyFXPlanLine(t, 1, agyPTTime(s.tsOff+10), "DONE", "gemini-4-carbon-high", 1000, 250, 5000, 300, int64(7000)),
			agyFXPlanLine(t, 2, agyPTTime(s.tsOff+20), "DONE", "gemini-4-carbon-high", 1100, 260, 5100, 0, nil),
		})
		agyFXSeedSummaries(t, s.root, []agyMTSummaryRow{{ID: s.id, Title: s.title}})
	}

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}

	counts := agyFXCountByClient(res.Messages)
	if counts["Antigravity App"] != 2 || counts["Antigravity CLI"] != 2 || counts["Antigravity IDE"] != 2 {
		t.Fatalf("三端各应产出 2 条消息: %v", counts)
	}
	for _, m := range res.Messages {
		if m.Provider != "Google" {
			t.Fatalf("Provider 应为 Google: %+v", m)
		}
		if m.FreshInputTokens != m.InputTokens {
			t.Fatalf("FreshInputTokens 应等于 InputTokens（严禁扣减缓存）: %+v", m)
		}
		if m.Date != agyTsMsToDate(m.TS) {
			t.Fatalf("Date 应由 TS 推导: %+v", m)
		}
		if m.DurationMS != 0 {
			t.Fatalf("无伴生库时 DurationMS 应为 0: %+v", m)
		}
		if m.Model != "gemini-4-carbon-high" {
			t.Fatalf("行内具体模型应归一落库: %+v", m)
		}
	}
	first, ok := agyFXMessageByStep(res.Messages, "agy-app-01:step:1")
	if !ok {
		t.Fatalf("缺少 app 会话第一条消息")
	}
	if first.CacheCreateTokens != 300 {
		t.Fatalf("CacheCreateTokens 应取 cache_write_tokens: %+v", first)
	}
	if first.TotalTokens != 7000 {
		t.Fatalf("行内指定 total 应优先: %d", first.TotalTokens)
	}
	second, ok := agyFXMessageByStep(res.Messages, "agy-app-01:step:2")
	if !ok {
		t.Fatalf("缺少 app 会话第二条消息")
	}
	if second.TotalTokens != 1100+260+5100+0 {
		t.Fatalf("未指定 total 应取四项之和: %d", second.TotalTokens)
	}

	if len(res.Sessions) != 3 {
		t.Fatalf("应产出 3 条会话行: %d", len(res.Sessions))
	}
	appSession, ok := agyFXSessionByID(res.Sessions, "agy-app-01")
	if !ok {
		t.Fatal("缺少 app 会话行")
	}
	if appSession.Title != "App 会话标题" || appSession.Client != "Antigravity App" {
		t.Fatalf("会话行标题应来自摘要库、Client 按根归属: %+v", appSession)
	}
	if appSession.ParentID != "" || appSession.AgentParentID != "" {
		t.Fatalf("主会话不应带父关系: %+v", appSession)
	}
	if appSession.FirstTS != agyPTMs(0) || appSession.LastTS != agyPTMs(20) {
		t.Fatalf("会话时间极值不符: %+v", appSession)
	}

	if len(res.SessionMetaUpdates) != 3 {
		t.Fatalf("应产出 3 条元数据更新: %d", len(res.SessionMetaUpdates))
	}
	if len(res.SessionRelations) != 0 {
		t.Fatalf("主会话不应产出关系行: %d", len(res.SessionRelations))
	}
	if len(res.FileStatuses) != 3 {
		t.Fatalf("应有 3 条文件状态: %d", len(res.FileStatuses))
	}
	for _, st := range res.FileStatuses {
		if !st.FullyParsed() {
			t.Fatalf("文件状态应完整解析: %+v", st)
		}
	}
}

// 用例：仅 1 条提问、无回答的空壳会话不产生任何产出。
func TestAntigravityCollectEmptyShellSkipped(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	agyFXWriteTranscript(t, appRoot, "agy-shell-01", []string{
		agyTLUser(t, 0, agyPTTime(0), "只有提问没有回答", false),
	})

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if len(res.Messages) != 0 || len(res.Sessions) != 0 || len(res.SessionRelations) != 0 || len(res.SessionMetaUpdates) != 0 {
		t.Fatalf("空壳会话不应有任何产出: %+v", res)
	}
}

// 用例：同一会话在 app 与 ide 根有完全相同副本时，只产高优先级端的消息。
func TestAntigravityCollectCrossRootCloneDedup(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	ideRoot := agyFXNewRoot(t, base, "ide-root")
	cfg := agyFXNewConfig(appRoot, "", ideRoot)
	lines := []string{
		agyTLUser(t, 0, agyPTTime(0), "升级克隆的会话", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 5000, 0, nil),
		agyFXPlanLine(t, 2, agyPTTime(20), "DONE", "gemini-4-carbon-high", 1100, 260, 5100, 0, nil),
	}
	agyFXWriteTranscript(t, appRoot, "agy-dup-01", lines)
	agyFXWriteTranscript(t, ideRoot, "agy-dup-01", lines)

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	counts := agyFXCountByClient(res.Messages)
	if counts["Antigravity IDE"] != 0 {
		t.Fatalf("IDE 克隆副本不应产出: %v", counts)
	}
	if counts["Antigravity App"] != 2 || len(res.Messages) != 2 {
		t.Fatalf("只应产 App 的 2 条消息（总数不翻倍）: %+v", counts)
	}
	s, ok := agyFXSessionByID(res.Sessions, "agy-dup-01")
	if !ok || s.Client != "Antigravity App" {
		t.Fatalf("会话行应归 App: %+v", s)
	}
}

// 用例：跨根续写裁决——多步副本、同数新时间副本、完全相同副本三种全序。
func TestAntigravityCollectCrossRootAdjudication(t *testing.T) {
	t.Run("续写副本胜出", func(t *testing.T) {
		base := t.TempDir()
		appRoot := agyFXNewRoot(t, base, "app-root")
		ideRoot := agyFXNewRoot(t, base, "ide-root")
		cfg := agyFXNewConfig(appRoot, "", ideRoot)
		agyFXWriteTranscript(t, appRoot, "agy-cont-01", []string{
			agyTLUser(t, 0, agyPTTime(0), "跨端续写", false),
			agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
		})
		agyFXWriteTranscript(t, ideRoot, "agy-cont-01", []string{
			agyTLUser(t, 0, agyPTTime(0), "跨端续写", false),
			agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
			agyFXPlanLine(t, 2, agyPTTime(20), "DONE", "gemini-4-carbon-high", 1100, 260, 0, 0, nil),
		})
		res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
		if err != nil {
			t.Fatalf("采集不应报错: %v", err)
		}
		counts := agyFXCountByClient(res.Messages)
		if counts["Antigravity App"] != 0 || counts["Antigravity IDE"] != 2 {
			t.Fatalf("该会话应整体归 IDE、App 零产出: %v", counts)
		}
	})

	t.Run("同步数新时间胜出", func(t *testing.T) {
		base := t.TempDir()
		appRoot := agyFXNewRoot(t, base, "app-root")
		ideRoot := agyFXNewRoot(t, base, "ide-root")
		cfg := agyFXNewConfig(appRoot, "", ideRoot)
		// 两副本步数相同，ide 副本各事件时间更新一小时
		agyFXWriteTranscript(t, appRoot, "agy-newts-01", []string{
			agyTLUser(t, 0, agyPTTime(0), "同步数续写", false),
			agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
		})
		agyFXWriteTranscript(t, ideRoot, "agy-newts-01", []string{
			agyTLUser(t, 0, agyPTTime(3600), "同步数续写", false),
			agyFXPlanLine(t, 1, agyPTTime(3610), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
		})
		res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
		if err != nil {
			t.Fatalf("采集不应报错: %v", err)
		}
		counts := agyFXCountByClient(res.Messages)
		if counts["Antigravity App"] != 0 || counts["Antigravity IDE"] != 1 {
			t.Fatalf("最后事件更新的 IDE 副本应胜出: %v", counts)
		}
		for _, m := range res.Messages {
			if m.TS < agyPTMs(3600) {
				t.Fatalf("消息应来自时间更新的 IDE 副本: %+v", m)
			}
		}
	})

	t.Run("完全相同时高优先级胜出", func(t *testing.T) {
		base := t.TempDir()
		appRoot := agyFXNewRoot(t, base, "app-root")
		ideRoot := agyFXNewRoot(t, base, "ide-root")
		cfg := agyFXNewConfig(appRoot, "", ideRoot)
		lines := []string{
			agyTLUser(t, 0, agyPTTime(0), "完全相同副本", false),
			agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
		}
		agyFXWriteTranscript(t, appRoot, "agy-same-01", lines)
		agyFXWriteTranscript(t, ideRoot, "agy-same-01", lines)
		res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
		if err != nil {
			t.Fatalf("采集不应报错: %v", err)
		}
		counts := agyFXCountByClient(res.Messages)
		if counts["Antigravity App"] != 1 || counts["Antigravity IDE"] != 0 {
			t.Fatalf("完全相同副本应按表面优先级归 App: %v", counts)
		}
	})
}

// 用例：某根摘要库故障时该根整组冻结，其他根的同会话旧副本不得篡位；
// 无交集的健康会话照常产出。
func TestAntigravityCollectSummariesFailureFreezesGroup(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cliRoot := agyFXNewRoot(t, base, "cli-root")
	ideRoot := agyFXNewRoot(t, base, "ide-root")
	cfg := agyFXNewConfig(appRoot, cliRoot, ideRoot)

	agyFXWriteTranscript(t, appRoot, "agy-freeze-x", []string{
		agyTLUser(t, 0, agyPTTime(0), "故障根会话 X", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
		agyFXPlanLine(t, 2, agyPTTime(20), "DONE", "gemini-4-carbon-high", 1100, 260, 0, 0, nil),
	})
	agyFXWriteTranscript(t, appRoot, "agy-freeze-y", []string{
		agyTLUser(t, 0, agyPTTime(0), "故障根会话 Y", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 900, 210, 0, 0, nil),
	})
	agyFXWriteTranscript(t, ideRoot, "agy-freeze-x", []string{
		agyTLUser(t, 0, agyPTTime(0), "故障根会话 X", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 1000, 250, 0, 0, nil),
	})
	agyFXWriteTranscript(t, cliRoot, "agy-freeze-z", []string{
		agyTLUser(t, 0, agyPTTime(0), "健康会话 Z", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 800, 220, 0, 0, nil),
	})
	// app 摘要库写成垃圾字节
	if err := os.WriteFile(filepath.Join(appRoot, "conversation_summaries.db"),
		[]byte("this is not a sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if res.PartialErr == nil {
		t.Fatal("摘要库故障应记入 PartialErr")
	}
	for _, m := range res.Messages {
		if m.SessionID == "agy-freeze-x" {
			t.Fatalf("X 在两端都应零产出（IDE 旧副本不得篡位）: %+v", m)
		}
		if m.SessionID == "agy-freeze-y" {
			t.Fatalf("故障根内会话 Y 应随整组冻结: %+v", m)
		}
	}
	if _, ok := agyFXSessionByID(res.Sessions, "agy-freeze-x"); ok {
		t.Fatal("X 不应产出会话行")
	}
	if _, ok := agyFXSessionByID(res.Sessions, "agy-freeze-y"); ok {
		t.Fatal("Y 不应产出会话行")
	}
	counts := agyFXCountByClient(res.Messages)
	if counts["Antigravity CLI"] != 1 {
		t.Fatalf("无交集的健康会话应照常产出: %v", counts)
	}
	if s, ok := agyFXSessionByID(res.Sessions, "agy-freeze-z"); !ok || s.Client != "Antigravity CLI" {
		t.Fatalf("健康会话 Z 应产出会话行: %+v", s)
	}
}

// 用例：父会话所在根摘要库故障时，子代理会话经父链传染同样冻结。
func TestAntigravityCollectAncestorContagion(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	ideRoot := agyFXNewRoot(t, base, "ide-root")
	cfg := agyFXNewConfig(appRoot, "", ideRoot)

	agyFXWriteTranscript(t, appRoot, "agy-parent-p", []string{
		agyTLUser(t, 0, agyPTTime(0), "父会话提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 900, 200, 0, 0, nil),
	})
	agyFXWriteTranscript(t, ideRoot, "agy-child-c", []string{
		agyTLUser(t, 0, agyPTTime(5), "子代理提问", false),
		agyFXPlanLine(t, 1, agyPTTime(15), "DONE", "gemini-3-5-flash-lite", 600, 180, 0, 0, nil),
	})
	agyFXSeedSummaries(t, ideRoot, []agyMTSummaryRow{{ID: "agy-child-c", ParentID: "agy-parent-p"}})
	if err := os.WriteFile(filepath.Join(appRoot, "conversation_summaries.db"),
		[]byte("this is not a sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if res.PartialErr == nil {
		t.Fatal("父所在根摘要库故障应记入 PartialErr")
	}
	if len(res.Messages) != 0 {
		t.Fatalf("子代理应随父链传染冻结，不产出消息: %+v", res.Messages)
	}
	if len(res.Sessions) != 0 || len(res.SessionRelations) != 0 || len(res.SessionMetaUpdates) != 0 {
		t.Fatalf("冻结会话不应有任何产出: %+v", res)
	}
}

// 用例：祖先会话同时存在于旧副本根与赢家根时，父链查表以赢家根为准——
// 靠前根缺父关系的旧副本不得中断追溯，祖父故障经赢家根父链传染冻结子代理。
func TestAntigravityCollectAncestorContagionPrefersWinnerRoot(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cliRoot := agyFXNewRoot(t, base, "cli-root")
	ideRoot := agyFXNewRoot(t, base, "ide-root")
	cfg := agyFXNewConfig(appRoot, cliRoot, ideRoot)

	// 父会话 P 的旧副本在靠前的 app 根：摘要库在但无父关系。
	agyFXWriteTranscript(t, appRoot, "agy-lineage-p", []string{
		agyTLUser(t, 0, agyPTTime(0), "父会话提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 900, 200, 0, 0, nil),
	})
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{{ID: "agy-lineage-p"}})
	// 赢家根 ide：P 续写多步胜出，P→G 与 C→P 都只记在该根摘要库。
	agyFXWriteTranscript(t, ideRoot, "agy-lineage-p", []string{
		agyTLUser(t, 0, agyPTTime(0), "父会话提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 900, 200, 0, 0, nil),
		agyFXPlanLine(t, 2, agyPTTime(20), "DONE", "gemini-4-carbon-high", 1100, 260, 0, 0, nil),
	})
	agyFXWriteTranscript(t, ideRoot, "agy-lineage-c", []string{
		agyTLUser(t, 0, agyPTTime(5), "子代理提问", false),
		agyFXPlanLine(t, 1, agyPTTime(15), "DONE", "gemini-3-5-flash-lite", 600, 180, 0, 0, nil),
	})
	agyFXSeedSummaries(t, ideRoot, []agyMTSummaryRow{
		{ID: "agy-lineage-c", ParentID: "agy-lineage-p"},
		{ID: "agy-lineage-p", ParentID: "agy-lineage-grand"},
	})
	// 祖先 G 的轨迹在 cli 根，该根摘要库故障 → G 整根入故障集合。
	agyFXWriteTranscript(t, cliRoot, "agy-lineage-grand", []string{
		agyTLUser(t, 0, agyPTTime(0), "祖父提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 800, 150, 0, 0, nil),
	})
	if err := os.WriteFile(filepath.Join(cliRoot, "conversation_summaries.db"),
		[]byte("this is not a sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if res.PartialErr == nil {
		t.Fatal("祖父所在根摘要库故障应记入 PartialErr")
	}
	if len(res.Messages) != 0 {
		t.Fatalf("子代理应经赢家根父链传染冻结，不产出消息: %+v", res.Messages)
	}
	if len(res.Sessions) != 0 || len(res.SessionRelations) != 0 || len(res.SessionMetaUpdates) != 0 {
		t.Fatalf("冻结会话不应有任何产出: %+v", res)
	}
}

// 用例：brain 枚举失败时整轮报错、结果为零值。
func TestAntigravityCollectUnreadableBrainTopError(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cliRoot := agyFXNewRoot(t, base, "cli-root")
	ideRoot := agyFXNewRoot(t, base, "ide-root")
	cfg := agyFXNewConfig(appRoot, cliRoot, ideRoot)
	if err := os.Remove(filepath.Join(appRoot, "brain")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appRoot, "brain"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err == nil {
		t.Fatal("brain 枚举失败应整轮报错")
	}
	if len(res.Messages) != 0 || len(res.Sessions) != 0 || len(res.SessionRelations) != 0 ||
		len(res.SessionMetaUpdates) != 0 || len(res.FileStatuses) != 0 || res.PartialErr != nil {
		t.Fatalf("失败轮应返回零值结果: %+v", res)
	}
}

// 用例：撤回重发——同一步号两条分支各自计费，产出 6 条消息。
func TestAntigravityCollectRewindEpochs(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-rewind-01"
	agyFXWriteTranscript(t, appRoot, id, agyFXRewindLines(t, "gemini-4-hydrogen-low", "gemini-4-hydrogen-low"))

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}
	if len(res.Messages) != 6 {
		t.Fatalf("撤回重发应产出 6 条消息: %d", len(res.Messages))
	}
	wantIDs := []string{
		id + ":step:1", id + ":step:3", id + ":step:5",
		id + ":step:7", id + ":step:9", id + ":rewind:1:step:9",
	}
	for i, m := range res.Messages {
		if prefix := fmt.Sprintf("%s:at:%d:", wantIDs[i], m.TS); !strings.HasPrefix(m.ID, prefix) {
			t.Fatalf("第 %d 条消息 ID=%s，期望前缀 %s（按步骤顺序产出）", i, m.ID, prefix)
		}
		if m.Model != "gemini-4-hydrogen-low" {
			t.Fatalf("无伴生库时模型应取行内值: %+v", m)
		}
	}
	total := int64(0)
	for _, m := range res.Messages {
		total += m.TotalTokens
	}
	if total != 100896 {
		t.Fatalf("TotalTokens 之和应为 100896: %d", total)
	}
	step9, ok := agyFXMessageByStep(res.Messages, id+":step:9")
	if !ok || step9.TotalTokens != 17115 {
		t.Fatalf("被撤回分支 step:9 应保留 17115: %+v", step9)
	}
	rewind9, ok := agyFXMessageByStep(res.Messages, id+":rewind:1:step:9")
	if !ok || rewind9.TotalTokens != 17114 {
		t.Fatalf("重发分支 rewind:1:step:9 应为 17114: %+v", rewind9)
	}
}

// 用例：子代理会话经 summary 与 subagents 描述符取得父链、标题与工作区继承；
// workspace 为空而绑定项目时目录来自项目表。
func TestAntigravityCollectSubagentAndWorkspaceInheritance(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	projPath := filepath.Join(base, "proj")
	projURI := agyFXFileURI(projPath)

	agyFXWriteTranscript(t, appRoot, "agy-family-p", []string{
		agyTLUser(t, 0, agyPTTime(0), "父会话提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 900, 200, 0, 0, nil),
	})
	agyFXWriteTranscript(t, appRoot, "agy-family-c", []string{
		agyTLUser(t, 0, agyPTTime(5), "子代理提问", false),
		agyFXPlanLine(t, 1, agyPTTime(15), "DONE", "gemini-3-5-flash-lite", 600, 180, 0, 0, nil),
	})
	agyFXWriteTranscript(t, appRoot, "agy-proj-w", []string{
		agyTLUser(t, 0, agyPTTime(20), "项目绑定提问", false),
		agyFXPlanLine(t, 1, agyPTTime(30), "DONE", "gemini-4-carbon-high", 700, 190, 0, 0, nil),
	})
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{
		{ID: "agy-family-p", WorkspaceURIs: `["` + projURI + `"]`},
		{ID: "agy-family-c", ParentID: "agy-family-p"},
		{ID: "agy-proj-w", ProjectID: "proj-1"},
	})
	agyFXSeedSubagent(t, appRoot, "agy-family-p", "agy-family-c", "agy-family-c", "Test Subagent")
	agyFXSeedProject(t, filepath.Join(base, "config"), "proj-1", projURI)

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if res.PartialErr != nil {
		t.Fatalf("不应有部分错误: %v", res.PartialErr)
	}
	cMsg, ok := agyFXMessageByStep(res.Messages, "agy-family-c:step:1")
	if !ok {
		t.Fatal("缺少子代理消息")
	}
	if cMsg.AgentParentID != "agy-family-p" {
		t.Fatalf("子代理消息应带父会话 ID: %+v", cMsg)
	}
	cSess, ok := agyFXSessionByID(res.Sessions, "agy-family-c")
	if !ok {
		t.Fatal("缺少子代理会话行")
	}
	if cSess.Title != "Test Subagent" {
		t.Fatalf("子代理标题应回退描述符 role: %+v", cSess)
	}
	if cSess.Directory != projPath {
		t.Fatalf("子代理目录应沿父链继承: %q", cSess.Directory)
	}
	if cSess.Project != projectBase(projPath) {
		t.Fatalf("子代理项目应按目录推导: %q", cSess.Project)
	}
	pSess, ok := agyFXSessionByID(res.Sessions, "agy-family-p")
	if !ok {
		t.Fatal("缺少父会话行")
	}
	if pSess.AgentParentID != "" {
		t.Fatalf("主会话不应带父关系: %+v", pSess)
	}
	// workspace 为空、project_id 指向项目 → 目录取项目表 gitFolder 路径
	wSess, ok := agyFXSessionByID(res.Sessions, "agy-proj-w")
	if !ok {
		t.Fatal("缺少项目绑定会话行")
	}
	if wSess.Directory != projPath {
		t.Fatalf("workspace 为空时应按 project_id 查项目表: %q", wSess.Directory)
	}
	if wSess.Project != projectBase(projPath) {
		t.Fatalf("项目绑定会话的 project 应按目录推导: %q", wSess.Project)
	}
}

// 用例：被有消息孙子引用的中间层空壳会话补父链关系行，其余空壳与日期外
// 顶层会话不产出会话行。
func TestAntigravityCollectMiddleLayerParentChain(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	day1 := agyTsMsToDate(agyPTMs(0))

	agyFXWriteTranscript(t, appRoot, "agy-chain-p", []string{
		agyTLUser(t, 0, agyPTTime(86400), "顶层提问", false),
		agyFXPlanLine(t, 1, agyPTTime(86500), "DONE", "gemini-4-carbon-high", 900, 200, 0, 0, nil),
	})
	agyFXWriteTranscript(t, appRoot, "agy-chain-m", []string{
		agyTLUser(t, 0, agyPTTime(90000), "中间层空壳", false),
	})
	agyFXWriteTranscript(t, appRoot, "agy-chain-g", []string{
		agyTLUser(t, 0, agyPTTime(0), "孙子提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-3-5-flash-lite", 700, 300, 0, 0, nil),
	})
	agyFXSeedSummaries(t, appRoot, []agyMTSummaryRow{
		{ID: "agy-chain-m", ParentID: "agy-chain-p"},
		{ID: "agy-chain-g", ParentID: "agy-chain-m"},
	})

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{Dates: []string{day1}}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].SessionID != "agy-chain-g" {
		t.Fatalf("只应产出 G 的命中消息: %+v", res.Messages)
	}
	if res.Messages[0].Date != day1 {
		t.Fatalf("消息应落在请求日期: %+v", res.Messages[0])
	}
	if len(res.Sessions) != 1 || res.Sessions[0].ID != "agy-chain-g" {
		t.Fatalf("会话行只应有 G: %+v", res.Sessions)
	}
	if len(res.SessionRelations) != 1 {
		t.Fatalf("关系行应恰含中间层空壳: %d", len(res.SessionRelations))
	}
	if res.SessionRelations[0].ID != "agy-chain-m" || res.SessionRelations[0].AgentParentID != "agy-chain-p" {
		t.Fatalf("关系行应指向其父会话: %+v", res.SessionRelations[0])
	}
	if _, ok := agyFXSessionByID(res.Sessions, "agy-chain-p"); ok {
		t.Fatal("日期外顶层会话不应产出会话行")
	}
	muIDs := make(map[string]bool)
	for _, s := range res.SessionMetaUpdates {
		muIDs[s.ID] = true
	}
	if !muIDs["agy-chain-g"] || !muIDs["agy-chain-p"] {
		t.Fatalf("有效会话应无条件进入元数据更新通道: %v", muIDs)
	}
	if muIDs["agy-chain-m"] {
		t.Fatal("纯空壳中间层不应进入元数据更新通道")
	}
}

// 用例：原生增强与缓存命中——PR 行内模型为空时取伴生库档位模型与耗时；
// 第二轮命中缓存不重读文件；追加内容后恢复重读。
func TestAntigravityCollectNativeEnhanceAndCacheHit(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-native-01"
	lines := []string{
		agyTLUser(t, 0, agyPTTime(0), agyPTSetting("None", "Gemini 4 Hydrogen (Low)"), false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "", 100, 300, 0, 0, nil),
	}
	agyFXWriteTranscript(t, appRoot, id, lines)
	agyFXSeedConversationDB(t, filepath.Join(appRoot, "conversations", id+".db"), []agyFXNativeStep{{
		Idx: 1, GenIdx: 0,
		Tier: "Gemini 4 Hydrogen (Low)", Base: "gemini-4-hydrogen",
		FirstTokenMS: 3000, StreamingMS: 500,
	}})

	collector := NewAntigravityCollector(cfg)
	logger := agyFXQuietLogger()
	first, err := collector.Collect(context.Background(), CollectRequest{}, logger)
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if len(first.Messages) != 1 {
		t.Fatalf("应产出 1 条消息: %d", len(first.Messages))
	}
	m := first.Messages[0]
	if m.Model != "gemini-4-hydrogen-low" {
		t.Fatalf("伴生库档位模型应参与定稿: %q", m.Model)
	}
	if m.DurationMS != 3500 {
		t.Fatalf("耗时应为首字与流式毫秒和: %d", m.DurationMS)
	}

	second, err := collector.Collect(context.Background(), CollectRequest{}, logger)
	if err != nil {
		t.Fatalf("二次采集不应报错: %v", err)
	}
	if len(second.FileStatuses) != 0 {
		t.Fatalf("命中缓存不应重读文件: %+v", second.FileStatuses)
	}
	if !reflect.DeepEqual(first.Messages, second.Messages) {
		t.Fatalf("命中缓存的消息应与首轮一致:\nfirst=%+v\nsecond=%+v", first.Messages, second.Messages)
	}
	if !reflect.DeepEqual(first.Sessions, second.Sessions) {
		t.Fatalf("命中缓存的会话行应与首轮一致")
	}
	if !reflect.DeepEqual(first.SessionMetaUpdates, second.SessionMetaUpdates) {
		t.Fatalf("命中缓存的元数据更新应与首轮一致")
	}

	// 追加一条新回答后应重读并产出新消息
	agyFXWriteTranscript(t, appRoot, id, append(lines,
		agyFXPlanLine(t, 2, agyPTTime(20), "DONE", "", 110, 320, 0, 0, nil)))
	third, err := collector.Collect(context.Background(), CollectRequest{}, logger)
	if err != nil {
		t.Fatalf("三次采集不应报错: %v", err)
	}
	if len(third.FileStatuses) == 0 {
		t.Fatal("文件变更后应重读并产出文件状态")
	}
	if len(third.Messages) != 2 {
		t.Fatalf("追加后应产出 2 条消息: %d", len(third.Messages))
	}
	if _, ok := agyFXMessageByStep(third.Messages, id+":step:2"); !ok {
		t.Fatal("应产出追加的新消息")
	}
}

// 用例：被撤回覆盖的旧分支步不查伴生库（模型与耗时不受新分支影响），
// 存活的重发步采用伴生库模型。
func TestAntigravityCollectPrunedSkipsNative(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-pruned-01"
	// 重发行行内模型为 worker 占位符：原生库结果参与该步模型定稿
	agyFXWriteTranscript(t, appRoot, id, agyFXRewindLines(t, "gemini-4-hydrogen-low", "gemini-flash-worker-agy"))
	agyFXSeedConversationDB(t, filepath.Join(appRoot, "conversations", id+".db"), []agyFXNativeStep{{
		Idx: 9, GenIdx: 1,
		Tier: "gemini-4-argon-high", Base: "gemini-4-hydrogen",
		FirstTokenMS: 3000, StreamingMS: 500,
	}})

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	step9, ok := agyFXMessageByStep(res.Messages, id+":step:9")
	if !ok {
		t.Fatal("缺少被撤回分支的消息")
	}
	if step9.Model != "gemini-4-hydrogen-low" {
		t.Fatalf("被撤回步应保持行内模型、不查伴生库: %q", step9.Model)
	}
	if step9.DurationMS != 0 {
		t.Fatalf("被撤回步不应带伴生库耗时: %d", step9.DurationMS)
	}
	rewind9, ok := agyFXMessageByStep(res.Messages, id+":rewind:1:step:9")
	if !ok {
		t.Fatal("缺少重发分支的消息")
	}
	if rewind9.Model != "gemini-4-argon-high" {
		t.Fatalf("存活重发步应采用伴生库模型: %q", rewind9.Model)
	}
}

// 用例：末尾悬空 RUNNING 步表示会话仍在写，已定稿步照常产出但不写缓存。
func TestAntigravityCollectRunningNotCached(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-running-01"
	agyFXWriteTranscript(t, appRoot, id, []string{
		agyTLUser(t, 0, agyPTTime(0), "进行中的会话", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 100, 200, 0, 0, nil),
		agyFXPlanLine(t, 2, agyPTTime(20), "RUNNING", "gemini-4-carbon-high", 100, 0, 0, 0, nil),
	})

	collector := NewAntigravityCollector(cfg)
	first, err := collector.Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if len(first.Messages) != 1 {
		t.Fatalf("已定稿步应照常产出: %d", len(first.Messages))
	}
	second, err := collector.Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("二次采集不应报错: %v", err)
	}
	if len(second.FileStatuses) == 0 {
		t.Fatal("悬空 RUNNING 不写缓存，二次采集应重读文件")
	}
	if len(second.Messages) != 1 {
		t.Fatalf("二次采集产出应稳定: %d", len(second.Messages))
	}
}

// 用例：文件末尾无换行的半行不计入产出，也不写缓存。
func TestAntigravityCollectPartialLineNotCached(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-half-01"
	body := strings.Join([]string{
		agyTLUser(t, 0, agyPTTime(0), "半行会话", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 100, 200, 0, 0, nil),
		agyFXPlanLine(t, 2, agyPTTime(20), "DONE", "gemini-4-carbon-high", 110, 210, 0, 0, nil),
	}, "\n")
	agyFXWriteTranscriptBody(t, appRoot, id, body)

	collector := NewAntigravityCollector(cfg)
	first, err := collector.Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if len(first.Messages) != 1 {
		t.Fatalf("末尾半行应丢弃，只产出完整行: %d", len(first.Messages))
	}
	second, err := collector.Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("二次采集不应报错: %v", err)
	}
	if len(second.FileStatuses) == 0 {
		t.Fatal("尾行未终结不写缓存，二次采集应重读文件")
	}
	if len(second.Messages) != 1 {
		t.Fatalf("二次采集产出应稳定: %d", len(second.Messages))
	}
}

// 用例：伴生库缺失属正常态——无错误、模型取行内值、耗时为 0，且可写缓存。
func TestAntigravityCollectMissingNativeDBIsNormal(t *testing.T) {
	requireFileIdentity(t)
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	id := "agy-nonative-01"
	agyFXWriteTranscript(t, appRoot, id, []string{
		agyTLUser(t, 0, agyPTTime(0), "无伴生库会话", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 100, 200, 0, 0, nil),
	})

	collector := NewAntigravityCollector(cfg)
	first, err := collector.Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if first.PartialErr != nil {
		t.Fatalf("伴生库缺失不应记错误: %v", first.PartialErr)
	}
	if len(first.Messages) != 1 {
		t.Fatalf("应产出 1 条消息: %d", len(first.Messages))
	}
	if first.Messages[0].Model != "gemini-4-carbon-high" {
		t.Fatalf("模型应取行内值: %q", first.Messages[0].Model)
	}
	if first.Messages[0].DurationMS != 0 {
		t.Fatalf("无伴生库时耗时应为 0: %d", first.Messages[0].DurationMS)
	}
	second, err := collector.Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("二次采集不应报错: %v", err)
	}
	if len(second.FileStatuses) != 0 {
		t.Fatalf("伴生库缺失属正常态应可写缓存: %+v", second.FileStatuses)
	}
}

// 用例：按日期过滤——只产出命中日期的消息；无命中的会话不进会话行，
// 纯空壳完全跳过。
func TestAntigravityCollectDateFilter(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	day1 := agyTsMsToDate(agyPTMs(0))

	agyFXWriteTranscript(t, appRoot, "agy-date-a", []string{
		agyTLUser(t, 0, agyPTTime(0), "第一天提问", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 500, 210, 0, 0, nil),
		agyTLUser(t, 2, agyPTTime(86400), "第二天提问", false),
		agyFXPlanLine(t, 3, agyPTTime(86410), "DONE", "gemini-4-carbon-high", 520, 220, 0, 0, nil),
	})
	agyFXWriteTranscript(t, appRoot, "agy-date-b", []string{
		agyTLUser(t, 0, agyPTTime(3*86400), "日期外提问", false),
		agyFXPlanLine(t, 1, agyPTTime(3*86400+10), "DONE", "gemini-4-carbon-high", 600, 230, 0, 0, nil),
	})
	agyFXWriteTranscript(t, appRoot, "agy-date-c", []string{
		agyTLUser(t, 0, agyPTTime(0), "纯空壳", false),
	})

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{Dates: []string{day1}}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("采集不应报错: %v", err)
	}
	if len(res.Messages) != 1 {
		t.Fatalf("只应产出命中日期的消息: %d", len(res.Messages))
	}
	if res.Messages[0].SessionID != "agy-date-a" || res.Messages[0].Date != day1 {
		t.Fatalf("命中消息不符: %+v", res.Messages[0])
	}
	if len(res.Sessions) != 1 || res.Sessions[0].ID != "agy-date-a" {
		t.Fatalf("无命中的会话不应产出会话行: %+v", res.Sessions)
	}
	if len(res.SessionRelations) != 0 {
		t.Fatalf("不应有关系行: %d", len(res.SessionRelations))
	}
	muIDs := make(map[string]bool)
	for _, s := range res.SessionMetaUpdates {
		muIDs[s.ID] = true
	}
	if !muIDs["agy-date-a"] {
		t.Fatal("有效会话应进入元数据更新通道")
	}
	if !muIDs["agy-date-b"] {
		t.Fatal("0 命中的有效会话仍应进入元数据更新通道")
	}
	if muIDs["agy-date-c"] {
		t.Fatal("纯空壳不应进入元数据更新通道")
	}
}

// 用例：三个配置路径均不存在时返回空结果无错。
func TestAntigravityCollectAllPathsMissing(t *testing.T) {
	base := t.TempDir()
	cfg := agyFXNewConfig(filepath.Join(base, "no-app"), filepath.Join(base, "no-cli"), filepath.Join(base, "no-ide"))

	res, err := NewAntigravityCollector(cfg).Collect(context.Background(), CollectRequest{}, agyFXQuietLogger())
	if err != nil {
		t.Fatalf("路径不存在不应报错: %v", err)
	}
	if len(res.Messages) != 0 || len(res.Sessions) != 0 || len(res.SessionRelations) != 0 ||
		len(res.SessionMetaUpdates) != 0 || res.PartialErr != nil {
		t.Fatalf("应返回空结果: %+v", res)
	}
}

// 用例：ctx 已取消时返回 ctx 错误。
func TestAntigravityCollectCanceledContext(t *testing.T) {
	base := t.TempDir()
	appRoot := agyFXNewRoot(t, base, "app-root")
	cfg := agyFXNewConfig(appRoot, "", "")
	agyFXWriteTranscript(t, appRoot, "agy-cancel-01", []string{
		agyTLUser(t, 0, agyPTTime(0), "取消用例", false),
		agyFXPlanLine(t, 1, agyPTTime(10), "DONE", "gemini-4-carbon-high", 100, 200, 0, 0, nil),
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := NewAntigravityCollector(cfg).Collect(ctx, CollectRequest{}, agyFXQuietLogger())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled，实际 err=%v", err)
	}
	_ = res
}
