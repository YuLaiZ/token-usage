package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

/* app.js 前端行为回归:Go 侧构造场景 JSON(存储预置 + fetch 路由表 + 交互步骤),
   驱动 node 跑 testdata/app_behavior_runner.js(vm 沙箱 + 最小 DOM 桩加载生产
   app.js)。runner 只负责执行与取证(分步元素状态、fetch 调用、存储快照、
   toast),判定全部在本文件;每个场景独立沙箱与路由表;node 缺席时跳过
   (GitHub 托管的三个 CI 平台 runner 均预装 node)。 */

/*
routeSpec 是 fetch 桩的单条响应;同一方法+前缀的多次不同响应用 []routeSpec 队列;

	Reject=true 表示网络失败(fetch 直接 reject,走调用方 rejection 分支)
*/
type routeSpec struct {
	Status  int  `json:"status"`
	Body    any  `json:"body"`
	Reject  bool `json:"reject,omitempty"`
	Pending bool `json:"pending,omitempty"`
}

/*
stepSpec 描述一次手动交互:nav=点导航进页,click/input=按 app.js 的监听

	形态触发(click 直派,input 设 value 后在 page-config 上派发委托事件)
*/
type stepSpec struct {
	Op    string `json:"op"`
	ID    string `json:"id,omitempty"`
	Page  string `json:"page,omitempty"`
	Value string `json:"value,omitempty"`
	Gid   string `json:"gid,omitempty"`
	Index int    `json:"index"` /* 不带 omitempty:0 是合法 hover 序号 */
}

type scenarioDef struct {
	Name  string         `json:"name"`
	Opts  map[string]any `json:"opts"`
	Steps []stepSpec     `json:"steps,omitempty"`
}

type fetchCall struct {
	URL    string  `json:"url"`
	Method string  `json:"method"`
	Body   *string `json:"body"`
}

/* stepState 是每步交互后的关键 UI 快照,让"中间态"可断言(如脏→改回→复位) */
type stepState struct {
	Title         string `json:"title"`
	NavLabel      string `json:"navLabel"`
	Op            string `json:"op"`
	PollInput     string `json:"pollInput"`
	SaveDisabled  bool   `json:"saveDisabled"`
	SaveText      string `json:"saveText"`
	DirtyPill     string `json:"dirtyPill"`
	Toast         string `json:"toast"`
	DashSelect    string `json:"dashSelect"`
	WatchSelect   string `json:"watchSelect"`
	WatchCustom   string `json:"watchCustom"`
	RefreshState  string `json:"refreshState"`
	RefreshLabel  string `json:"refreshLabel"`
	RefreshDetail string `json:"refreshDetail"`
	Refreshing    string `json:"pageRefreshing"`
	DashBusy      string `json:"dashBusy"`
	// 采集状态提示条的分步取证（hidden/文案），用于断言跨区间切换时全局状态保持。
	CollectionNoticeHidden bool   `json:"collectionNoticeHidden"`
	CollectionNoticeText   string `json:"collectionNoticeText"`
}

type appJSReport struct {
	Name       string      `json:"name"`
	Fatal      string      `json:"fatal"`
	Today      string      `json:"today"`
	Title      string      `json:"title"`
	Toast      string      `json:"toast"`
	FetchCalls []fetchCall `json:"fetchCalls"`
	RangeSeg   []struct {
		V       string `json:"v"`
		Pressed string `json:"pressed"`
	} `json:"rangeSeg"`
	RangeCustom struct {
		Pressed string `json:"pressed"`
		On      bool   `json:"on"`
		Text    string `json:"text"`
	} `json:"rangeCustom"`
	ChartSub  string `json:"chartSub"`
	PollInput string `json:"pollInput"`
	CfgSave   struct {
		Disabled bool   `json:"disabled"`
		Text     string `json:"text"`
	} `json:"cfgSave"`
	DirtyPill struct {
		Text string `json:"text"`
	} `json:"dirtyPill"`
	CfgActionsDirty   string `json:"cfgActionsDirty"`
	AsofTitle         string `json:"asofTitle"`
	AsofOffline       bool   `json:"asofOffline"`
	DvPopHidden       bool   `json:"dvPopHidden"`
	DvTriggerExpanded string `json:"dvTriggerExpanded"`
	DvCurText         string `json:"dvCurText"`
	ActiveElementID   string `json:"activeElementId"`
	ResetModalHidden  bool   `json:"resetModalHidden"`
	KpisHTML          string `json:"kpisHtml"`
	GroupsHTML        string `json:"groupsHtml"`
	CviewsHTML        string `json:"cviewsHtml"`
	ChartHTML         string `json:"chartHtml"`
	ClientTableHTML   string `json:"clientTableHtml"`
	SessionsSub       string `json:"sessionsSub"`
	SessionsBodyHTML  string `json:"sessionsBodyHtml"`
	Locale            struct {
		Saved     *string `json:"saved"`
		ZhPressed string  `json:"zhPressed"`
		EnPressed string  `json:"enPressed"`
	} `json:"locale"`
	Theme struct {
		Saved *string `json:"saved"`
		Root  string  `json:"root"`
	} `json:"theme"`
	Palette struct {
		Saved   *string `json:"saved"`
		Root    string  `json:"root"`
		Name    string  `json:"name"`
		Choices []struct {
			Pal     string `json:"pal"`
			Pressed string `json:"pressed"`
		} `json:"choices"`
	} `json:"palette"`
	Side struct {
		Saved    *string `json:"saved"`
		Min      bool    `json:"min"`
		Expanded string  `json:"expanded"`
	} `json:"side"`
	Chips []struct {
		Text    string `json:"text"`
		Pressed string `json:"pressed"`
	} `json:"chips"`
	Refresh struct {
		State          string `json:"state"`
		Label          string `json:"label"`
		Detail         string `json:"detail"`
		PageRefreshing string `json:"pageRefreshing"`
		DashBusy       string `json:"dashBusy"`
	} `json:"refresh"`
	RefreshCfg struct {
		DashSelect        string `json:"dashSelect"`
		DashCustom        string `json:"dashCustom"`
		DashCustomHidden  bool   `json:"dashCustomHidden"`
		WatchSelect       string `json:"watchSelect"`
		WatchCustom       string `json:"watchCustom"`
		WatchCustomHidden bool   `json:"watchCustomHidden"`
	} `json:"refreshCfg"`
	PendingFetches int `json:"pendingFetches"`
	Privacy        struct {
		Pressed string `json:"pressed"`
		UseHref string `json:"useHref"`
	} `json:"privacy"`
	SessionModal struct {
		Hidden bool   `json:"hidden"`
		Text   string `json:"text"`
	} `json:"sessionModal"`
	Shot struct {
		Disabled bool `json:"disabled"`
	} `json:"shot"`
	ShotEvents []string `json:"shotEvents"`
	CanvasDims []struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"canvasDims"`
	ClipboardBlobs []struct {
		Size int `json:"size"`
	} `json:"clipboardBlobs"`
	Probes []struct {
		Probe       string `json:"probe"`
		Gid         string `json:"gid,omitempty"`
		Index       string `json:"index,omitempty"`
		Text        string `json:"text,omitempty"`
		Output      string `json:"output,omitempty"`
		Pressed     string `json:"pressed,omitempty"`
		UseHref     string `json:"useHref,omitempty"`
		ModalHidden string `json:"modalHidden,omitempty"`
		ModalText   string `json:"modalText,omitempty"`
		UnitHidden  string `json:"unitHidden,omitempty"`
		ToastShow   string `json:"toastShow,omitempty"`
		Disabled    string `json:"disabled,omitempty"`
		Groups      []struct {
			Gid      string `json:"gid"`
			HasHl    string `json:"hasHl"`
			HlSegs   int    `json:"hlSegs"`
			OnLegend int    `json:"onLegend"`
			CenterB  string `json:"centerB"`
			CenterS  string `json:"centerS"`
		} `json:"groups,omitempty"`
	} `json:"probes"`
	Session    map[string]string `json:"session"`
	Local      map[string]string `json:"local"`
	StepStates []stepState       `json:"stepStates"`
	// 采集状态提示条最终状态（hidden/level/文案）。
	CollectionNotice struct {
		Hidden bool   `json:"hidden"`
		Level  string `json:"level"`
		Text   string `json:"text"`
	} `json:"collectionNotice"`
}

/*
selfDescendantRe 匹配「.tu-snapshot-root…<空白>.tu-snapshot-root」的根类

	自后代选择器形态(逗号并列不算);html/body 根合并到同一元素后不得保留
	后代组合器。
*/
var selfDescendantRe = regexp.MustCompile(`\.tu-snapshot-root[^\s{}]*\s+[^{}]*\.tu-snapshot-root`)

func metaBody(today string) map[string]any {
	return map[string]any{"version": "v9.9.9-test", "last_collection": "", "data_through": today}
}

/* metaOnlineBody 带 last_collection:在线态走「在线 · 最近同步 …」文案分支 */
func metaOnlineBody(today string) map[string]any {
	return map[string]any{"version": "v9.9.9-test", "last_collection": today + " 10:00:00", "data_through": today}
}

func dashboardBody() map[string]any {
	return map[string]any{
		"totals":       map[string]any{"requests": 12, "fresh_input": 1000, "output": 500, "cache_read": 2000, "cache_create": 100, "reasoning": 300, "total": 3900},
		"dimensions":   map[string]any{},
		"heatmap":      map[string]any{"days": []any{}},
		"custom_views": []any{},
		"sessions":     []any{},
	}
}

/*
dimRowsFor 构造 count 个独立维度行(total 递增 i*100),超出 9 的部分

	按后端合同收拢为 is_other 尾行(固定最后)。
*/
func dimRowsFor(count int) []any {
	raw := make([]any, 0, count)
	for i := 1; i <= count; i++ {
		raw = append(raw, map[string]any{
			"key": fmt.Sprintf("client-%02d", i), "requests": i,
			"fresh_input": i * 10, "output": i * 10, "cache_read": i * 10,
			"cache_create": 0, "reasoning": 0, "total": i * 100,
		})
	}
	if count <= 9 {
		return raw
	}
	var tail map[string]any
	sumReq, sumTotal := 0, 0
	for i := 10; i <= count; i++ {
		sumReq += i
		sumTotal += i * 100
	}
	tail = map[string]any{
		"key": "", "requests": sumReq, "fresh_input": 0, "output": 0,
		"cache_read": 0, "cache_create": 0, "reasoning": 0,
		"total": sumTotal, "is_other": true, "other_count": count - 9,
	}
	return append(raw[:9:9], tail)
}

/*
richDashboardBody 是载荷 v4 形态的用量统计页数据:12 行维度(9+尾行)、

	逐日趋势桶、day_block 热力与前 20 会话。total 标记 marker 供 KPI 断言。
*/
/* sessionsDashboardBody 带三条会话行：project 空串（WorkBuddy playground 等
   未分类形态）、正常 project、以及 ZCode 临时工作区长目录名（13 位毫秒
   时间戳 + UUID）各一条，供会话榜单占位与项目列截断渲染断言。 */
const longProjectValue = "1793859963949-ff02f9b3-74c7-44f5-8e52-6901002ae048"

func sessionsDashboardBody() map[string]any {
	body := dashboardBody()
	body["sessions"] = []any{
		map[string]any{"title": "查询当前时间", "client": "WorkBuddy", "project": "", "duration_ms": 1200, "requests": 2, "total": 300},
		map[string]any{"title": "正常会话", "client": "Claude Code", "project": "app", "duration_ms": 3400, "requests": 5, "total": 900},
		map[string]any{"title": "超长项目会话", "client": "ZCode", "project": longProjectValue, "duration_ms": 5400, "requests": 9, "total": 1200},
	}
	return body
}

/*
privacyDashboardBody 覆盖遮蔽目标面：project 维度含独立行+「其他」尾行、

	带 project 列与不带 project 列的自定义视图各一张、含密会话（正常 project）
	与空 project/空标题会话。遮蔽开启时密值须变 ***，占位/尾行/其他维度保持原文。
*/
func privacyDashboardBody() map[string]any {
	return map[string]any{
		"totals":  map[string]any{"requests": 6, "fresh_input": 100, "output": 100, "cache_read": 100, "cache_create": 0, "reasoning": 0, "total": 900},
		"columns": []any{"requests", "input", "output", "cache_read", "reasoning", "total", "cache_hit"},
		"dimensions": map[string]any{
			"client": []any{
				map[string]any{"key": "Codex", "requests": 3, "total": 600},
				map[string]any{"key": "Claude Code", "requests": 2, "total": 200},
			},
			"provider": []any{map[string]any{"key": "OpenAI", "requests": 3, "total": 500}},
			"model":    []any{map[string]any{"key": "gpt-5.2", "requests": 3, "total": 500}},
			"project": []any{
				map[string]any{"key": "Alpha-Secret", "requests": 2, "total": 400},
				map[string]any{"key": "Beta-Repo", "requests": 1, "total": 300},
				map[string]any{"key": "", "requests": 3, "total": 200, "is_other": true, "other_count": 2},
			},
		},
		"heatmap": map[string]any{"days": []any{}},
		"custom_views": []any{
			map[string]any{"name": "cp", "dimensions": []any{"client", "project"}, "rows": []any{
				map[string]any{"keys": []any{"Codex", "top-secret-repo"}, "requests": 2, "total": 400},
				map[string]any{"keys": []any{}, "requests": 4, "total": 500, "is_other": true, "other_count": 3},
			}},
			map[string]any{"name": "nm", "dimensions": []any{"client", "model"}, "rows": []any{
				map[string]any{"keys": []any{"Codex", "gpt-5.2"}, "requests": 3, "total": 500},
			}},
		},
		"sessions": []any{
			map[string]any{"title": "机密会话标题", "client": "Codex", "project": "秘密项目", "duration_ms": 1200, "requests": 2, "total": 300},
			map[string]any{"title": "", "client": "WorkBuddy", "project": "", "duration_ms": 60, "requests": 1, "total": 100},
		},
	}
}

func richDashboardBody(totalMarker int) map[string]any {
	hours := make([]any, 24)
	for i := range hours {
		hours[i] = 0
	}
	hours[10] = 300
	blocks := make([]any, 6)
	for i := range blocks {
		blocks[i] = 0
	}
	blocks[2] = 300
	return map[string]any{
		"totals":  map[string]any{"requests": 33, "fresh_input": 100, "output": 100, "cache_read": 100, "cache_create": 10, "reasoning": 0, "total": totalMarker},
		"columns": []any{"requests", "input", "output", "cache_read", "reasoning", "total", "cache_hit"},
		"dimensions": map[string]any{
			"client":   dimRowsFor(12),
			"provider": dimRowsFor(12),
			"model":    dimRowsFor(12),
			"project":  dimRowsFor(12),
		},
		"trend": map[string]any{
			"granularity": "day",
			"buckets": []any{
				map[string]any{"key": "2026-09-01", "total": 700},
				map[string]any{"key": "2026-09-02", "total": 0},
				map[string]any{"key": "2026-09-03", "total": 300},
			},
			"peak_index": 0, "peak_total": 700, "empty": false,
		},
		"heatmap": map[string]any{
			"from": "2026-09-01", "to": "2026-09-03", "mode": "day_block",
			"days": []any{
				map[string]any{"date": "2026-09-01", "total": 700, "blocks": blocks},
				map[string]any{"date": "2026-09-02", "total": 0, "blocks": blocks},
				map[string]any{"date": "2026-09-03", "total": 300, "blocks": blocks},
			},
		},
		"custom_views": []any{},
		"sessions":     []any{},
	}
}

/*
emptyDashboardBody 全零用量:单日(今天)24 小时全零——序列非空但值全零,

	触发趋势图空态(「该区间暂无用量」)而非柱状渲染
*/
func emptyDashboardBody(today string) map[string]any {
	hours := make([]any, 24)
	for i := range hours {
		hours[i] = 0
	}
	return map[string]any{
		"totals":       map[string]any{"requests": 0, "fresh_input": 0, "output": 0, "cache_read": 0, "cache_create": 0, "reasoning": 0, "total": 0},
		"dimensions":   map[string]any{},
		"heatmap":      map[string]any{"days": []any{map[string]any{"date": today, "total": 0, "hours": hours}}},
		"custom_views": []any{},
		"sessions":     []any{},
	}
}

/*
配置 GET fixture:daemon.poll_interval=30、log.level 为空、一条 claude 客户端、

	一条别名、默认视图 client、规范七列输出
*/
func configGetBody(pollInterval int) map[string]any {
	return configGetBodyWithRefresh(pollInterval, 30, 30)
}

/* configGetBodyWithRefresh 允许场景指定 [refresh] 草稿值(默认 30/30)。 */
func configGetBodyWithRefresh(pollInterval, dashInterval, watchInterval int) map[string]any {
	return map[string]any{
		"revision": "rev-1",
		"config": map[string]any{
			"daemon":  map[string]any{"poll_interval": pollInterval, "autostart": false},
			"log":     map[string]any{"level": "", "dir": "", "max_days": 7},
			"refresh": map[string]any{"dashboard_interval": dashInterval, "watch_interval": watchInterval},
			"clients": []any{
				map[string]any{"name": "claude", "enabled": true, "router": "", "paths": map[string]any{"/tmp/claude-projects": "~/.claude"}},
			},
			"routers":          []any{},
			"provider_aliases": []any{map[string]any{"key": "account:pro", "value": "Provider Pro"}},
			"query": map[string]any{
				"default":        "client",
				"subqueries":     map[string]any{},
				"groups":         map[string]any{},
				"output_columns": []any{"requests", "input", "output", "cache_read", "reasoning", "total", "cache_hit"},
			},
		},
	}
}

/* 保存 200 响应:服务端以响应 config+revision 为新真相 */
func saveOKBody(revision string, pollInterval int, changed bool) map[string]any {
	body := configGetBody(pollInterval)
	body["revision"] = revision
	body["changed"] = changed
	return body
}

/* saveOKBodyWithRefresh 在保存响应中携带指定 refresh 草稿值。 */
func saveOKBodyWithRefresh(revision string, pollInterval, dashInterval, watchInterval int, changed bool) map[string]any {
	body := configGetBodyWithRefresh(pollInterval, dashInterval, watchInterval)
	body["revision"] = revision
	body["changed"] = changed
	return body
}

/*
brokenQueryGetBody 是「问题态 query」场景的 GET fixture:query 为回退草稿
(default=client、空 map、默认七列)并附解析诊断。与 /api/config?defaults=1
返回的全默认编辑模型 deliberately 全同——reset 载入后 diff 为 0,只有
forceQueryRewrite 能让保存仍携带 query、dirty 不清零
*/
func brokenQueryGetBody() map[string]any {
	body := configGetBody(30)
	query := body["config"].(map[string]any)["query"].(map[string]any)
	query["diagnostics"] = []any{"query.groups: parse error flagged for this config"}
	return body
}

func brokenQueryDefaultsBody() map[string]any {
	return map[string]any{"config": configGetBody(30)["config"]}
}

/*
configWithColsBody 在标准已保存配置上替换 output_columns(如只留 total),

	用于验证 KPI 概览不受输出列影响、明细表跟随
*/
/*
durationDashboardBody 构造带时长三分量与计算值的维度行:client-a 两行有效
样本(均值 2s、速度 200 tok/s)、client-b 无有效样本(计算值 null → 前端 —)。
*/
func durationDashboardBody() map[string]any {
	return map[string]any{
		"totals": map[string]any{"requests": 4, "fresh_input": 0, "output": 11200, "cache_read": 0, "cache_create": 0, "reasoning": 0, "total": 11200},
		"dimensions": map[string]any{"client": []any{map[string]any{
			"key": "client-a", "requests": 3, "fresh_input": 0, "output": 10800, "cache_read": 0,
			"cache_create": 0, "reasoning": 0, "total": 10800,
			"duration_ms_sum": 4000, "duration_count": 2, "duration_output_sum": 800,
			"avg_duration_ms": 2000, "speed_tok_s": 200,
		}, map[string]any{
			"key": "client-b", "requests": 1, "fresh_input": 0, "output": 400, "cache_read": 0,
			"cache_create": 0, "reasoning": 0, "total": 400,
			"duration_ms_sum": 0, "duration_count": 0, "duration_output_sum": 0,
		}}},
		"heatmap": map[string]any{"days": []any{}},
		"custom_views": []any{map[string]any{
			"name": "cm", "dimensions": []any{"client", "model"},
			"rows": []any{
				map[string]any{
					"keys": []any{"client-a", "m1"}, "requests": 3, "fresh_input": 0,
					"output": 10800, "cache_read": 0, "cache_create": 0, "reasoning": 0, "total": 10800,
					"duration_ms_sum": 4000, "duration_count": 2, "duration_output_sum": 800,
					"avg_duration_ms": 2000, "speed_tok_s": 200,
				},
				map[string]any{
					"keys": []any{"client-b", "m1"}, "requests": 1, "fresh_input": 0,
					"output": 400, "cache_read": 0, "cache_create": 0, "reasoning": 0, "total": 400,
					"duration_ms_sum": 0, "duration_count": 0, "duration_output_sum": 0,
				},
			},
		}},
		"sessions": []any{},
	}
}

func configWithColsBody(cols ...string) map[string]any {
	body := configGetBody(30)
	cfg := body["config"].(map[string]any)
	query := cfg["query"].(map[string]any)
	colsAny := make([]any, len(cols))
	for i, c := range cols {
		colsAny[i] = c
	}
	query["output_columns"] = colsAny
	return body
}

/*
configWithDiagBody 是「问题态 query」fixture:groups 携带已存在的历史定义并
附带解析诊断——用户未编辑 query 段时保存,PUT 不应回传 query(避免回退草稿
静默清掉既有查询定义)
*/
func configWithDiagBody() map[string]any {
	body := configGetBody(30)
	cfg := body["config"].(map[string]any)
	query := cfg["query"].(map[string]any)
	query["groups"] = map[string]any{"legacygrp": "client,day"}
	query["diagnostics"] = []any{"query.groups.legacygrp: member 'day' resolves but group was flagged"}
	return body
}

/*
defaultsBody 是 /api/config?defaults=1 的全默认编辑模型(无 revision 键):

	与已保存 fixture 各处取值不同,保证载入后 diff>0
*/
func defaultsBody() map[string]any {
	return map[string]any{
		"config": map[string]any{
			"daemon":           map[string]any{"poll_interval": 60, "autostart": false},
			"log":              map[string]any{"level": "debug", "dir": "", "max_days": 14},
			"refresh":          map[string]any{"dashboard_interval": 30, "watch_interval": 30},
			"clients":          []any{},
			"routers":          []any{},
			"provider_aliases": []any{},
			"query": map[string]any{
				"default":        "day",
				"subqueries":     map[string]any{},
				"groups":         map[string]any{},
				"output_columns": []any{"requests", "input", "output", "cache_read", "reasoning", "total", "cache_hit"},
			},
		},
	}
}

func countFetch(r appJSReport, method, prefix string) int {
	n := 0
	for _, c := range r.FetchCalls {
		if c.Method == method && strings.HasPrefix(c.URL, prefix) {
			n++
		}
	}
	return n
}

/* fetchIndex 返回首个匹配调用的序号(用于断言请求顺序),未找到返回 -1 */
func fetchIndex(r appJSReport, method, prefix string) int {
	for i, c := range r.FetchCalls {
		if c.Method == method && strings.HasPrefix(c.URL, prefix) {
			return i
		}
	}
	return -1
}

func firstFetch(t *testing.T, r appJSReport, method, prefix string) fetchCall {
	t.Helper()
	for _, c := range r.FetchCalls {
		if c.Method == method && strings.HasPrefix(c.URL, prefix) {
			return c
		}
	}
	t.Fatalf("no %s %s call among %+v", method, prefix, r.FetchCalls)
	return fetchCall{}
}

func dashboardURL(t *testing.T, r appJSReport) string {
	t.Helper()
	return firstFetch(t, r, "GET", "/api/dashboard").URL
}

/* dashboard GET 的全部 URL 按请求顺序返回(初始加载与每次区间切换)。 */
func dashURLSequence(r appJSReport) []string {
	out := []string{}
	for _, c := range r.FetchCalls {
		if c.Method == "GET" && strings.HasPrefix(c.URL, "/api/dashboard") {
			out = append(out, c.URL)
		}
	}
	return out
}

func assertDashURLSequence(t *testing.T, r appJSReport, want []string) {
	t.Helper()
	got := dashURLSequence(r)
	if len(got) != len(want) {
		t.Fatalf("dashboard urls = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("dashboard url #%d = %q, want %q", i+1, got[i], want[i])
		}
	}
}

func putCalls(r appJSReport) []fetchCall {
	out := []fetchCall{}
	for _, c := range r.FetchCalls {
		if c.Method == "PUT" && strings.HasPrefix(c.URL, "/api/config") {
			out = append(out, c)
		}
	}
	return out
}

func keysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

/*
今日默认区间的一致断言:URL 恰为今天(本地时区,Go 动态计算)、

	七个预设里只有 data-v=0 选中、自定义入口不亮、meta 恰好拉一次
*/
func assertTodayDefaults(t *testing.T, r appJSReport, today string) {
	t.Helper()
	if r.Today != today {
		t.Errorf("sandbox today = %q, want Go-computed local %q", r.Today, today)
	}
	want := "/api/dashboard?from=" + today + "&to=" + today
	if got := dashboardURL(t, r); got != want {
		t.Errorf("dashboard URL = %q, want %q", got, want)
	}
	for _, b := range r.RangeSeg {
		wantPressed := "false"
		if b.V == "0" {
			wantPressed = "true"
		}
		if b.Pressed != wantPressed {
			t.Errorf("preset v=%s pressed=%q, want %q", b.V, b.Pressed, wantPressed)
		}
	}
	if r.RangeCustom.Pressed != "false" || r.RangeCustom.On {
		t.Errorf("range-custom pressed=%q on=%v, want unselected for preset Today", r.RangeCustom.Pressed, r.RangeCustom.On)
	}
	if n := countFetch(r, "GET", "/api/meta"); n != 1 {
		t.Errorf("meta fetches = %d, want 1", n)
	}
}

/* putTopKeys 解析 PUT body 顶层键集,配合键数断言可发现混入的多余键(如 diagnostics) */
func putTopKeys(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &top); err != nil {
		t.Fatalf("decode PUT body %q: %v", body, err)
	}
	return top
}

// daemonStatusBody 构造 /api/daemon-status stub 载荷（与 web 后端契约一致）。
func daemonStatusBody(state string, catchUp any, interruption any, rangeErrors any) map[string]any {
	return map[string]any{
		"collection": map[string]any{
			"state":        state,
			"catch_up":     catchUp,
			"interruption": interruption,
		},
		"range_errors": rangeErrors,
	}
}

// interruptionFixture 是当前仍需提示的监控中断摘要。时刻按本地时区构造，
// 前端展示断言不依赖运行机器的时区。
func interruptionFixture() map[string]any {
	occurred := time.Date(2026, 11, 11, 15, 35, 0, 0, time.Local)
	return map[string]any{
		"kind":           "failed",
		"occurred_at":    occurred.Format(time.RFC3339),
		"detected_at":    occurred.Add(2 * time.Second).Format(time.RFC3339),
		"source":         "claude",
		"source_display": "Claude",
		"summary":        "Claude 目录监听失败",
	}
}

func TestAppJSBehaviorScenarios(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found in PATH; skipping app.js behavior scenarios")
	}
	appSource, err := staticRoot.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	runnerPath, err := filepath.Abs(filepath.Join("testdata", "app_behavior_runner.js"))
	if err != nil {
		t.Fatalf("resolve runner path: %v", err)
	}

	/* 期望值按本地时区动态计算,不写死日期 */
	today := time.Now().Format("2006-01-02")

	baseRoutes := func() map[string]any {
		/* init 链(fetchMeta→fetchConfigState→loadDashboard)会先 GET /api/config
		   预载输出列:每个场景都必须提供 config stub,否则请求 500 虽被前端容错,
		   但与生产行为不符 */
		return map[string]any{
			"GET /api/meta":          routeSpec{Status: 200, Body: metaBody(today)},
			"GET /api/dashboard":     routeSpec{Status: 200, Body: dashboardBody()},
			"GET /api/config":        routeSpec{Status: 200, Body: configGetBody(30)},
			"GET /api/daemon-status": routeSpec{Status: 200, Body: daemonStatusBody("running", "succeeded", nil, nil)},
		}
	}
	sessionsRoutes := baseRoutes()
	sessionsRoutes["GET /api/dashboard"] = routeSpec{Status: 200, Body: sessionsDashboardBody()}
	dashErrorRoutes := baseRoutes()
	dashErrorRoutes["GET /api/dashboard"] = routeSpec{Status: 400, Body: map[string]any{"error": map[string]any{"message": "Range / 区间"}}}
	cfgRoutes := baseRoutes()
	cfgRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configGetBody(30)}
	saveRoutes := baseRoutes()
	saveRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configGetBody(30)}
	/* 两次保存的响应队列:第一次回写 newrev,第二次回写 newrev2 */
	saveRoutes["PUT /api/config"] = []routeSpec{
		{Status: 200, Body: saveOKBody("newrev", 42, true)},
		{Status: 200, Body: saveOKBody("newrev2", 55, false)},
	}
	conflictRoutes := baseRoutes()
	conflictRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configGetBody(30)}
	conflictRoutes["PUT /api/config"] = routeSpec{Status: 409, Body: map[string]any{"error": map[string]any{"message": "conflict"}, "revision": "other"}}
	save400Routes := baseRoutes()
	save400Routes["GET /api/config"] = routeSpec{Status: 200, Body: configGetBody(30)}
	save400Routes["PUT /api/config"] = routeSpec{Status: 400, Body: map[string]any{"error": map[string]any{"message": "invalid level / 无效级别"}}}
	resetRoutes := baseRoutes()
	resetRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configGetBody(30)}
	resetRoutes["GET /api/config?defaults=1"] = routeSpec{Status: 200, Body: defaultsBody()}
	colsRoutes := baseRoutes()
	colsRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configWithColsBody("total")}
	durationColsRoutes := baseRoutes()
	durationColsRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configWithColsBody("requests", "avg_dur", "speed")}
	durationColsRoutes["GET /api/dashboard"] = routeSpec{Status: 200, Body: durationDashboardBody()}
	diagRoutes := baseRoutes()
	diagRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configWithDiagBody()}
	diagRoutes["PUT /api/config"] = routeSpec{Status: 200, Body: saveOKBody("newrev", 30, true)}
	emptyRoutes := baseRoutes()
	emptyRoutes["GET /api/dashboard"] = routeSpec{Status: 200, Body: emptyDashboardBody(today)}
	resetBrokenRoutes := baseRoutes()
	resetBrokenRoutes["GET /api/config"] = routeSpec{Status: 200, Body: brokenQueryGetBody()}
	resetBrokenRoutes["GET /api/config?defaults=1"] = routeSpec{Status: 200, Body: brokenQueryDefaultsBody()}
	/* 两次保存队列:第一次携带 query 修复问题态;第二次验证 force 已清除 */
	resetBrokenRoutes["PUT /api/config"] = []routeSpec{
		{Status: 200, Body: saveOKBody("newrev", 30, true)},
		{Status: 200, Body: saveOKBody("newrev2", 30, false)},
	}
	offlineRoutes := baseRoutes()
	offlineRoutes["GET /api/meta"] = routeSpec{Reject: true}
	onlineRoutes := baseRoutes()
	onlineRoutes["GET /api/meta"] = routeSpec{Status: 200, Body: metaOnlineBody(today)}
	/* 统一刷新状态机:两次 dashboard 响应都 gate(先发后答),允许场景在
	   请求重叠点断言中间态(loading/旧结果标识/过期响应不回写)。 */
	manualRefreshRoutes := baseRoutes()
	manualRefreshRoutes["GET /api/dashboard"] = []routeSpec{
		{Status: 200, Body: richDashboardBody(1111), Pending: true},
		{Status: 200, Body: richDashboardBody(2222), Pending: true},
	}
	staleRoutes := baseRoutes()
	staleRoutes["GET /api/dashboard"] = []routeSpec{
		{Status: 200, Body: richDashboardBody(1111), Pending: true},
		{Status: 200, Body: richDashboardBody(2222), Pending: true},
	}
	failureAfterSuccessRoutes := baseRoutes()
	failureAfterSuccessRoutes["GET /api/dashboard"] = []routeSpec{
		{Status: 200, Body: richDashboardBody(1111)},
		{Status: 400, Body: map[string]any{"error": map[string]any{"message": "boom / 爆炸"}}},
	}
	autoRefreshRoutes := baseRoutes()
	autoRefreshRoutes["GET /api/dashboard"] = []routeSpec{
		{Status: 200, Body: richDashboardBody(1111)},
		{Status: 200, Body: richDashboardBody(2222), Pending: true},
	}
	freshnessBody := func(at string) map[string]any {
		body := richDashboardBody(1111)
		if at == "" {
			body["data_through"], body["last_collection"] = nil, nil
		} else {
			body["data_through"] = today + " " + at + ":01"
			body["last_collection"] = today + " " + at + ":05"
		}
		return body
	}
	freshnessRoutes := baseRoutes()
	freshnessRoutes["GET /api/meta"] = routeSpec{Status: 200, Body: metaOnlineBody(today)}
	freshnessRoutes["GET /api/dashboard"] = []routeSpec{{Status: 200, Body: freshnessBody("11:00")}, {Status: 200, Body: freshnessBody("12:00")}}
	nullFreshnessRoutes := baseRoutes()
	nullFreshnessRoutes["GET /api/meta"] = routeSpec{Status: 200, Body: metaOnlineBody(today)}
	nullFreshnessRoutes["GET /api/dashboard"] = []routeSpec{{Status: 200, Body: freshnessBody("11:00")}, {Status: 200, Body: freshnessBody("")}}
	failedFreshnessRoutes := baseRoutes()
	failedFreshnessRoutes["GET /api/meta"] = routeSpec{Status: 200, Body: metaOnlineBody(today)}
	failedFreshnessRoutes["GET /api/dashboard"] = []routeSpec{{Status: 200, Body: freshnessBody("11:00")}, {Status: 503, Body: map[string]any{"error": map[string]any{"message": "failed refresh"}}}}
	composeRoutes := baseRoutes()
	composeRoutes["GET /api/dashboard"] = routeSpec{Status: 200, Body: richDashboardBody(1111)}
	richRoutes := baseRoutes()
	richRoutes["GET /api/dashboard"] = routeSpec{Status: 200, Body: richDashboardBody(1111)}
	privacyRoutes := baseRoutes()
	privacyRoutes["GET /api/dashboard"] = routeSpec{Status: 200, Body: privacyDashboardBody()}
	refreshCfgRoutes := baseRoutes()
	refreshCfgRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configGetBodyWithRefresh(30, 20, 90)}
	refreshCfgRoutes["PUT /api/config"] = routeSpec{Status: 200, Body: saveOKBodyWithRefresh("newrev", 30, 20, 60, true)}
	/* 旧配置无 [refresh] 段(GET 原值 0/0)+无关保存:PUT 必须保持 0/0,
	   不得把隐式默认固化成显式 30/30;下拉按有效值显示 30 预设。 */
	oldConfigNoRefreshRoutes := baseRoutes()
	oldConfigNoRefreshRoutes["GET /api/config"] = routeSpec{Status: 200, Body: configGetBodyWithRefresh(30, 0, 0)}
	oldConfigNoRefreshRoutes["PUT /api/config"] = routeSpec{Status: 200, Body: saveOKBodyWithRefresh("newrev", 30, 0, 0, true)}

	clientPathsConfigBody := func(antigravityExplicitIDE bool) map[string]any {
		body := configGetBody(30)
		cfg := body["config"].(map[string]any)
		agPaths := map[string]any{}
		if antigravityExplicitIDE {
			agPaths["ide_dir"] = "~/custom-agy-ide"
		}
		cfg["clients"] = []any{
			map[string]any{
				"name": "claude", "enabled": true, "router": "",
				"paths":           map[string]any{"projects_dir": "~/.claude/projects"},
				"effective_paths": map[string]any{"projects_dir": "~/.claude/projects"},
			},
			map[string]any{
				"name": "codex", "enabled": true, "router": "",
				"paths": map[string]any{"state_dir": "~/my-codex"},
				"effective_paths": map[string]any{
					"state_dir":    "~/my-codex",
					"sessions_dir": "~/my-codex/sessions",
				},
			},
			map[string]any{
				"name": "mimocode", "enabled": false, "router": "",
				"paths":           map[string]any{},
				"effective_paths": map[string]any{"db": "~/.local/share/mimocode/mimocode.db"},
			},
			map[string]any{
				"name": "antigravity", "enabled": false, "router": "",
				"paths": agPaths,
				"effective_paths": map[string]any{
					"app_dir": "~/.gemini/antigravity",
					"cli_dir": "~/.gemini/antigravity-cli",
					"ide_dir": "~/.gemini/antigravity-ide",
				},
			},
			map[string]any{
				"name": "gemini", "enabled": false, "router": "",
				"paths":           map[string]any{},
				"effective_paths": map[string]any{"data_dir": "~/.gemini/tmp"},
			},
		}
		return body
	}
	clientDefaultPathsRoutes := baseRoutes()
	clientDefaultPathsRoutes["GET /api/config"] = routeSpec{Status: 200, Body: clientPathsConfigBody(false)}
	clientDefaultPathsRoutes["PUT /api/config"] = routeSpec{Status: 200, Body: map[string]any{
		"revision": "newrev",
		"changed":  true,
		"config":   clientPathsConfigBody(false)["config"],
	}}
	clientMixedAgyRoutes := baseRoutes()
	mixedAgyBody := clientPathsConfigBody(true)
	mixedAgyCfg := mixedAgyBody["config"].(map[string]any)
	mixedAgyCfg["clients"] = append(mixedAgyCfg["clients"].([]any),
		map[string]any{
			"name": "dsh", "enabled": false, "router": "",
			"paths":           map[string]any{"sessions_dir": ""},
			"effective_paths": map[string]any{"sessions_dir": "~/.dsh/sessions"},
		},
		map[string]any{
			"name": "zcode", "enabled": false, "router": "",
			"paths": map[string]any{},
		},
	)
	clientMixedAgyRoutes["GET /api/config"] = routeSpec{Status: 200, Body: mixedAgyBody}

	scenarios := []scenarioDef{
		{
			Name: "reload restores saved custom range",
			Opts: map[string]any{"navType": "reload", "savedRange": map[string]string{"s": "2026-08-01", "e": "2026-08-15"}, "routes": baseRoutes()},
		},
		{
			Name: "navigate defaults to today",
			Opts: map[string]any{"navType": "navigate", "routes": baseRoutes()},
		},
		{
			Name: "performance absent degrades to today",
			Opts: map[string]any{"routes": baseRoutes()},
		},
		{
			Name: "empty navigation entries degrade to today",
			Opts: map[string]any{"navEntries": []any{}, "routes": baseRoutes()},
		},
		{
			Name: "future custom range submitted as is",
			Opts: map[string]any{"savedRange": map[string]string{"s": "2027-01-01", "e": "2027-01-31"}, "routes": baseRoutes()},
		},
		{
			Name: "session empty project renders placeholder",
			Opts: map[string]any{"routes": sessionsRoutes},
		},
		{
			Name: "session long project renders truncation control",
			Opts: map[string]any{"routes": sessionsRoutes},
		},
		{
			Name: "dashboard 400 error message surfaces",
			Opts: map[string]any{"routes": dashErrorRoutes},
		},
		{
			Name: "config dirty state transitions",
			Opts: map[string]any{"routes": cfgRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "input", ID: "cfg-poll-interval", Value: "42"},
				{Op: "input", ID: "cfg-poll-interval", Value: "30"},
			},
		},
		{
			Name: "save 200 round trip uses get revision",
			Opts: map[string]any{"routes": saveRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "input", ID: "cfg-poll-interval", Value: "42"},
				{Op: "click", ID: "cfg-save"},
				{Op: "input", ID: "cfg-poll-interval", Value: "55"},
				{Op: "click", ID: "cfg-save"},
			},
		},
		{
			Name: "save 409 keeps draft without retry",
			Opts: map[string]any{"routes": conflictRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "input", ID: "cfg-poll-interval", Value: "42"},
				{Op: "click", ID: "cfg-save"},
			},
		},
		{
			Name: "page titles follow navigation and locale",
			Opts: map[string]any{"routes": cfgRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "dash"},
				{Op: "nav", Page: "config"},
				{Op: "locale", Value: "en"},
				{Op: "nav", Page: "dash"},
				{Op: "locale", Value: "zh-CN"},
				{Op: "nav", Page: "config"},
			},
		},
		{
			Name: "locale switch persists without dirtying config",
			Opts: map[string]any{"routes": cfgRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "input", ID: "cfg-poll-interval", Value: "42"},
				{Op: "locale", Value: "en"},
			},
		},
		{
			Name: "appearance toggles persist without touching config",
			Opts: map[string]any{"routes": baseRoutes()},
			Steps: []stepSpec{
				{Op: "theme"},
				{Op: "palette", Value: "azure"},
				{Op: "side"},
			},
		},
		{
			Name: "save 400 keeps draft without retry",
			Opts: map[string]any{"routes": save400Routes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "input", ID: "cfg-poll-interval", Value: "42"},
				{Op: "click", ID: "cfg-save"},
			},
		},
		{
			Name: "reset all loads server defaults without saving",
			Opts: map[string]any{"routes": resetRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "click", ID: "cfg-reset"},
				{Op: "click", ID: "reset-confirm"},
			},
		},
		{
			Name: "output columns do not touch kpi rail",
			Opts: map[string]any{"routes": colsRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "locale", Value: "en"},
			},
		},
		{
			Name: "default view listbox escape returns focus",
			Opts: map[string]any{"routes": cfgRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "click", ID: "q-default"},
				{Op: "key", ID: "q-default", Value: "Escape"},
			},
		},
		{
			Name: "meta network failure shows offline",
			Opts: map[string]any{"routes": offlineRoutes},
		},
		{
			Name: "meta success shows online",
			Opts: map[string]any{"routes": onlineRoutes},
		},
		{
			Name: "output columns apply on first dashboard load",
			Opts: map[string]any{"routes": colsRoutes},
		},
		{
			Name: "duration columns render formatted cells",
			Opts: map[string]any{"routes": durationColsRoutes},
		},
		{
			Name: "unchanged query omitted from save",
			Opts: map[string]any{"routes": diagRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "input", ID: "cfg-max-days", Value: "21"},
				{Op: "click", ID: "cfg-save"},
			},
		},
		{
			Name: "empty range shows empty state",
			Opts: map[string]any{"routes": emptyRoutes},
		},
		{
			Name: "reset all with broken query forces rewrite",
			Opts: map[string]any{"routes": resetBrokenRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "click", ID: "cfg-reset"},
				{Op: "click", ID: "reset-confirm"},
				{Op: "click", ID: "cfg-save"},
				{Op: "click", ID: "cfg-save"},
			},
		},
		{
			Name: "unified manual refresh shares loading state",
			Opts: map[string]any{"routes": manualRefreshRoutes},
			Steps: []stepSpec{
				{Op: "resolve"},
				{Op: "click", ID: "dash-refresh"},
				{Op: "resolve"},
			},
		},
		{
			Name: "stale range response does not overwrite",
			Opts: map[string]any{"routes": staleRoutes},
			Steps: []stepSpec{
				{Op: "resolve"},
				{Op: "seg", ID: "range-seg", Value: "4"},
				{Op: "resolve"},
			},
		},
		{
			Name: "failure after success clears stale data",
			Opts: map[string]any{"routes": failureAfterSuccessRoutes},
			Steps: []stepSpec{
				{Op: "click", ID: "dash-refresh"},
			},
		},
		{
			Name: "auto refresh fires after interval",
			Opts: map[string]any{"routes": autoRefreshRoutes, "timers": "manual"},
			Steps: []stepSpec{
				{Op: "tick", Value: "30000"},
				{Op: "resolve"},
			},
		},
		{
			Name:  "manual refresh updates snapshot freshness",
			Opts:  map[string]any{"routes": freshnessRoutes},
			Steps: []stepSpec{{Op: "click", ID: "dash-refresh"}},
		},
		{
			Name:  "auto refresh updates snapshot freshness",
			Opts:  map[string]any{"routes": freshnessRoutes, "timers": "manual"},
			Steps: []stepSpec{{Op: "tick", Value: "30000"}},
		},
		{
			Name:  "null freshness does not reuse old metadata",
			Opts:  map[string]any{"routes": nullFreshnessRoutes},
			Steps: []stepSpec{{Op: "click", ID: "dash-refresh"}},
		},
		{
			Name:  "failed refresh keeps last successful freshness",
			Opts:  map[string]any{"routes": failedFreshnessRoutes},
			Steps: []stepSpec{{Op: "click", ID: "dash-refresh"}},
		},
		{
			Name: "compose shares dimension rows with list",
			Opts: map[string]any{"routes": composeRoutes},
			Steps: []stepSpec{
				{Op: "seg", ID: "view-seg", Value: "compose"},
			},
		},
		{
			Name: "privacy toggle masks all private surfaces",
			Opts: map[string]any{"routes": privacyRoutes},
			Steps: []stepSpec{
				{Op: "privacy"},
			},
		},
		{
			Name: "privacy off keeps plaintext baseline",
			Opts: map[string]any{"routes": privacyRoutes},
		},
		{
			Name: "privacy round trip restores plaintext without refetch",
			Opts: map[string]any{"routes": privacyRoutes},
			Steps: []stepSpec{
				{Op: "privacy"},
				{Op: "privacy"},
			},
		},
		{
			Name: "privacy enable clears session title modal residue",
			Opts: map[string]any{"routes": privacyRoutes},
			Steps: []stepSpec{
				{Op: "sessionDetail", Value: "我的秘密会话"},
				{Op: "privacy"},
			},
		},
		{
			Name: "modal reopen works after privacy round trip",
			Opts: map[string]any{"routes": privacyRoutes},
			Steps: []stepSpec{
				{Op: "sessionDetail", Value: "我的秘密会话"},
				{Op: "click", ID: "session-title-modal-close"},
				{Op: "privacy"},
				{Op: "privacy"},
				{Op: "sessionDetail", Value: "我的秘密会话"},
			},
		},
		{
			Name: "privacy masks donut hover on both branches",
			Opts: map[string]any{"routes": richRoutes},
			Steps: []stepSpec{
				{Op: "privacy"},
				{Op: "donutHover", Gid: "project", Index: 0},
				{Op: "seg", ID: "view-seg", Value: "compose"},
				{Op: "donutHover", Gid: "project", Index: 0},
				{Op: "donutHover", Gid: "project", Index: 9},
				{Op: "donutHover", Gid: "client", Index: 0},
			},
		},
		{
			Name: "locale switch keeps privacy mask applied",
			Opts: map[string]any{"routes": privacyRoutes},
			Steps: []stepSpec{
				/* 先开启遮蔽再切语言:覆盖 syncLocaleUI/renderAll 重渲染路径
				   上遮蔽的保持——先切语言后开启只证明开启生效,测不到保持。 */
				{Op: "privacy"},
				{Op: "locale", Value: "en"},
			},
		},
		{
			Name: "shot options preserve explicit empty and reconcile custom names",
			Opts: map[string]any{"routes": baseRoutes()},
			Steps: []stepSpec{
				{Op: "shotOptions", Value: `{"names":["cp","pc"],"view":"compose","mode":"heat"}`},
				{Op: "shotOptions", Value: `{"saved":{"list":false,"compose":false,"trend":false,"heat":false,"sessions":false,"custom":[]},"names":["cp"],"view":"list","mode":"trend"}`},
				{Op: "shotOptions", Value: `{"saved":{"list":true,"compose":true,"trend":true,"heat":true,"sessions":true,"custom":["deleted","pc","pc"]},"names":["cp","pc","new"],"view":"list","mode":"trend"}`},
				{Op: "shotOptions", Value: `{"saved":{"list":"false","custom":"cp"},"names":["cp"],"view":"list","mode":"trend"}`},
			},
		},
		{
			Name: "shot selector rewrite contract",
			Opts: map[string]any{"routes": baseRoutes()},
			Steps: []stepSpec{
				{Op: "rewrite", Value: `html[data-theme="light"] body::before{color:red}`},
				{Op: "rewrite", Value: `html[data-theme="light"] .seg button[aria-pressed="true"]`},
				{Op: "rewrite", Value: `html,body{margin:0}`},
				{Op: "rewrite", Value: `body::before{content:""}`},
				{Op: "rewrite", Value: `html{color-scheme:dark}`},
				{Op: "rewrite", Value: `[data-locale="en"] .pz{display:grid}`},
				{Op: "rewrite", Value: `svg[hidden]{display:none}`},
			},
		},
		{
			Name: "shot css copy keeps raw declarations",
			Opts: map[string]any{"routes": baseRoutes(), "shot": map[string]any{
				"dpr":      1,
				"location": map[string]any{"protocol": "http:", "host": "127.0.0.1:8699"},
				"xhr":      map[string]any{"status": 200, "text": `.toolbar{position:sticky;top:10px}`},
				"styleSheets": []any{
					map[string]any{"styleText": `td.num{font:500 11.5px/1.3 var(--mono);font-variant-numeric:tabular-nums}`},
					map[string]any{"cssTexts": []any{`html,body{margin:0}`}, "href": "http://cdn.example/app.css"},
					map[string]any{"cssTexts": []any{`html,body{should-not-appear:1}`}, "href": "http://127.0.0.1:8699/assets/app.css"},
				},
			}},
			Steps: []stepSpec{
				{Op: "allcss"},
			},
		},
		{
			Name: "shot css fetch failure rejects raw stylesheet",
			Opts: map[string]any{"routes": baseRoutes(), "shot": map[string]any{
				"dpr":      1,
				"location": map[string]any{"protocol": "http:", "host": "127.0.0.1:8699"},
				"xhr":      map[string]any{"status": 503},
				"styleSheets": []any{
					map[string]any{"cssTexts": []any{`html,body{margin:0}`}, "href": "http://127.0.0.1:8699/assets/app.css"},
				},
			}},
			Steps: []stepSpec{
				{Op: "allcssFailure"},
			},
		},
		{
			Name: "shot tiers cover degradation",
			Opts: map[string]any{"routes": baseRoutes()},
			Steps: []stepSpec{
				{Op: "tiers", Value: "1200,1902,2"},
				{Op: "tiers", Value: "10000,20000,2"},
				{Op: "tiers", Value: "800,600,1"},
			},
		},
		{
			Name: "shot overlays clear before share",
			Opts: map[string]any{"routes": baseRoutes()},
			Steps: []stepSpec{
				{Op: "click", ID: "unit-trigger"},
				{Op: "collapseProbe"},
				{Op: "shotCollapse"},
				{Op: "collapseProbe"},
			},
		},
		{
			Name: "shot pipeline copies generated PNG promise",
			Opts: map[string]any{"routes": baseRoutes(), "shot": map[string]any{"dpr": 1}},
			Steps: []stepSpec{
				/* 连续两次管线运行：每次导出产物均以 Promise 交给复制函数。
				   真实按钮的手势时序和连续操作由浏览器用例验证。 */
				{Op: "shotPipeline"},
				{Op: "shotPipeline"},
			},
		},
		{
			Name: "shot draw failure falls back to next tier",
			Opts: map[string]any{"routes": baseRoutes(), "shot": map[string]any{"dpr": 2, "toBlobFails": 1}},
			Steps: []stepSpec{
				{Op: "shotPipeline"},
			},
		},
		{
			Name: "shot canvas follows supplied SVG dimensions",
			Opts: map[string]any{"routes": baseRoutes(), "shot": map[string]any{"dpr": 2, "cloneHeight": 2400}},
			Steps: []stepSpec{
				{Op: "shotPipeline"},
			},
		},
		{
			Name: "shot all tiers fail rejects export",
			Opts: map[string]any{"routes": baseRoutes(), "shot": map[string]any{"dpr": 1, "toBlobFails": 9}},
			Steps: []stepSpec{
				{Op: "shotPipeline"},
			},
		},
		{
			Name: "shot clipboard rejection propagates error",
			Opts: map[string]any{"routes": baseRoutes(), "shot": map[string]any{"dpr": 1, "clipboardReject": true}},
			Steps: []stepSpec{
				{Op: "shotPipeline"},
			},
		},
		{
			Name: "shot clears donut highlight before capture",
			Opts: map[string]any{"routes": richRoutes},
			Steps: []stepSpec{
				{Op: "donutHover", Gid: "project", Index: 0},
				{Op: "donutProbe"},
				{Op: "shotCollapse"},
				{Op: "donutProbe"},
			},
		},
		{
			Name: "refresh interval selects and save round trip",
			Opts: map[string]any{"routes": refreshCfgRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "setSelect", ID: "cfg-watch-refresh", Value: "60"},
				{Op: "click", ID: "cfg-save"},
			},
		},
		{
			Name: "unrelated save keeps implicit refresh unwritten",
			Opts: map[string]any{"routes": oldConfigNoRefreshRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "input", ID: "cfg-max-days", Value: "21"},
				{Op: "click", ID: "cfg-save"},
			},
		},
		{
			Name: "restore defaults sets refresh drafts to 30",
			Opts: map[string]any{"routes": resetRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "click", ID: "cfg-reset"},
				{Op: "click", ID: "reset-confirm"},
			},
		},
	}

	/* 历史区间预设(上一完整自然日/周/月/年):固定沙箱日期(opts.now 锚本地
	   正午,跨时区运行同日历日),表驱动断言每个历史预设点击后的 dashboard
	   URL。初始请求恒为「今日」(from=to=锚定日),随后每个 seg 步一条 URL,
	   顺序对应。 */
	historySteps := func(vals ...string) []stepSpec {
		out := make([]stepSpec, 0, len(vals))
		for _, v := range vals {
			out = append(out, stepSpec{Op: "seg", ID: "range-seg", Value: v})
		}
		return out
	}
	historyCases := []struct {
		name  string
		now   string
		steps []stepSpec
		wants []string
	}{
		{"history mid week four presets", "2026-10-28", historySteps("8", "9", "10", "11"), []string{
			"/api/dashboard?from=2026-10-27&to=2026-10-27",
			"/api/dashboard?from=2026-10-19&to=2026-10-25",
			"/api/dashboard?from=2026-09-01&to=2026-09-30",
			"/api/dashboard?from=2025-01-01&to=2025-12-31",
		}},
		{"history new year day boundaries", "2026-01-01", historySteps("8", "9", "10"), []string{
			"/api/dashboard?from=2025-12-31&to=2025-12-31",
			"/api/dashboard?from=2025-12-22&to=2025-12-28",
			"/api/dashboard?from=2025-12-01&to=2025-12-31",
		}},
		{"history last week boundary sunday", "2026-10-25", historySteps("9"), []string{
			"/api/dashboard?from=2026-10-12&to=2026-10-18",
		}},
		{"history last week boundary monday", "2026-10-26", historySteps("9"), []string{
			"/api/dashboard?from=2026-10-19&to=2026-10-25",
		}},
		{"history last month leap february", "2024-03-01", historySteps("10"), []string{
			"/api/dashboard?from=2024-02-01&to=2024-02-29",
		}},
		{"history last month common february", "2026-03-01", historySteps("10"), []string{
			"/api/dashboard?from=2026-02-01&to=2026-02-28",
		}},
		{"history last month from month end", "2026-05-31", historySteps("10"), []string{
			"/api/dashboard?from=2026-04-01&to=2026-04-30",
		}},
		{"history last year leap span", "2025-01-01", historySteps("11"), []string{
			"/api/dashboard?from=2024-01-01&to=2024-12-31",
		}},
	}
	historyWants := map[string][]string{}
	for _, hc := range historyCases {
		anchor := hc.now[:10]
		urls := []string{"/api/dashboard?from=" + anchor + "&to=" + anchor}
		urls = append(urls, hc.wants...)
		historyWants[hc.name] = urls
	}
	for _, hc := range historyCases {
		steps := hc.steps
		scenarios = append(scenarios, scenarioDef{
			Name:  hc.name,
			Opts:  map[string]any{"routes": baseRoutes(), "now": hc.now},
			Steps: steps,
		})
	}
	scenarios = append(scenarios,
		scenarioDef{
			Name:  "history preset labels and single selection",
			Opts:  map[string]any{"routes": baseRoutes(), "now": "2026-10-28"},
			Steps: []stepSpec{{Op: "seg", ID: "range-seg", Value: "8"}},
		},
		scenarioDef{
			Name: "history preset labels in english",
			Opts: map[string]any{"routes": baseRoutes(), "now": "2026-10-28"},
			Steps: []stepSpec{
				{Op: "locale", Value: "en"},
				{Op: "seg", ID: "range-seg", Value: "9"},
			},
		},
		scenarioDef{
			Name: "history preset clears saved custom memory",
			Opts: map[string]any{
				"routes": baseRoutes(), "now": "2026-10-28",
				"savedRange": map[string]string{"s": "2026-08-01", "e": "2026-08-15"},
			},
			Steps: []stepSpec{{Op: "seg", ID: "range-seg", Value: "10"}},
		},
		scenarioDef{
			Name: "history preset advances across midnight",
			Opts: map[string]any{"routes": baseRoutes(), "now": "2026-10-28T23:30:00", "timers": "manual"},
			Steps: []stepSpec{
				{Op: "seg", ID: "range-seg", Value: "8"},
				{Op: "tick", Value: "10800000"},
			},
		},
		scenarioDef{
			Name:  "rolling year keeps 365 days",
			Opts:  map[string]any{"routes": baseRoutes(), "now": "2026-10-28"},
			Steps: []stepSpec{{Op: "seg", ID: "range-seg", Value: "6"}},
		},
		scenarioDef{
			Name: "collection notice hidden when healthy",
			Opts: map[string]any{"routes": baseRoutes()},
		},
		scenarioDef{
			Name: "collection interruption shows and survives range switch",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = []routeSpec{
					{Status: 200, Body: daemonStatusBody("interrupted", nil, interruptionFixture(), nil)},
					// 切区间后的响应同时带区间失败摘要：全局中断优先展示，不得被区间失败覆盖。
					{Status: 200, Body: daemonStatusBody("interrupted", nil, interruptionFixture(),
						map[string]any{"count": 3, "latest": map[string]any{"created_at": "2026-11-11 08:00:00", "source": "codex", "source_display": "Codex", "summary": "采集失败"}})},
				}
				return map[string]any{"routes": routes, "now": "2026-11-11"}
			}(),
			Steps: []stepSpec{{Op: "seg", ID: "range-seg", Value: "8"}},
		},
		scenarioDef{
			Name: "collection range errors shown when present",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("running", "succeeded", nil,
					map[string]any{"count": 2, "latest": map[string]any{"created_at": "2026-11-11 08:00:00", "source": "claude", "source_display": "Claude", "summary": "采集失败"}})}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection range errors clear after range switch",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = []routeSpec{
					{Status: 200, Body: daemonStatusBody("running", "succeeded", nil,
						map[string]any{"count": 2, "latest": map[string]any{"created_at": "2026-11-11 08:00:00", "source": "claude", "source_display": "Claude", "summary": "采集失败"}})},
					{Status: 200, Body: daemonStatusBody("running", "succeeded", nil,
						map[string]any{"count": 0, "latest": nil})},
				}
				return map[string]any{"routes": routes}
			}(),
			Steps: []stepSpec{{Op: "seg", ID: "range-seg", Value: "8"}},
		},
		scenarioDef{
			Name: "collection status unreachable degrades independently",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 500, Body: map[string]any{"error": map[string]any{"message": "boom"}}}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection catch-up pending notice",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("running", "running", nil, nil)}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection catch-up failed notice",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("running", "failed", nil, nil)}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection stopped notice",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("stopped", nil, nil, nil)}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection state unknown notice",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("unknown", "unknown", nil, nil)}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection interruption unknown kind notice",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("interrupted", nil,
					map[string]any{"kind": "interrupted_unknown", "occurred_at": nil, "detected_at": nil, "source": nil, "summary": "collection interrupted, exit reason unknown / 采集已中断，退出原因未知"}, nil)}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection previous interruption while running",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("running", "succeeded", interruptionFixture(), nil)}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection catch-up takes priority over previous interruption",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("running", "failed", interruptionFixture(), nil)}
				return map[string]any{"routes": routes}
			}(),
		},
		scenarioDef{
			Name: "collection stale range errors cleared on switch",
			Opts: func() map[string]any {
				routes := baseRoutes()
				// 初始区间有 2 条失败（立即返回）；切区间后的状态响应挂起，
				// 由 resolve 步骤放行（返回零失败）——切换瞬间不得再展示旧区间摘要。
				routes["GET /api/daemon-status"] = []routeSpec{
					{Status: 200, Body: daemonStatusBody("running", "succeeded", nil,
						map[string]any{"count": 2, "latest": map[string]any{"created_at": "2026-11-11 08:00:00", "source": "claude", "source_display": "Claude", "summary": "采集失败"}})},
					{Status: 200, Body: daemonStatusBody("running", "succeeded", nil,
						map[string]any{"count": 0, "latest": nil}), Pending: true},
				}
				return map[string]any{"routes": routes}
			}(),
			Steps: []stepSpec{{Op: "seg", ID: "range-seg", Value: "8"}, {Op: "resolve"}},
		},
		scenarioDef{
			Name: "collection notice rebuilt on locale switch",
			Opts: func() map[string]any {
				routes := baseRoutes()
				routes["GET /api/daemon-status"] = routeSpec{Status: 200, Body: daemonStatusBody("interrupted", nil, interruptionFixture(), nil)}
				return map[string]any{"routes": routes}
			}(),
			Steps: []stepSpec{{Op: "locale", Value: "en"}},
		},
		scenarioDef{
			Name: "collection stale response cannot overwrite newer status",
			Opts: func() map[string]any {
				routes := baseRoutes()
				// 第一次响应挂起（结束后才放行），第二次立即返回健康状态：
				// 过期的中断响应不得覆盖最新状态。
				routes["GET /api/daemon-status"] = []routeSpec{
					{Status: 200, Body: daemonStatusBody("interrupted", nil, interruptionFixture(), nil), Pending: true},
					{Status: 200, Body: daemonStatusBody("running", "succeeded", nil, nil)},
				}
				return map[string]any{"routes": routes}
			}(),
			Steps: []stepSpec{{Op: "seg", ID: "range-seg", Value: "8"}, {Op: "resolve"}},
		},
		scenarioDef{
			Name:  "client default and mixed paths render distinctly",
			Opts:  map[string]any{"routes": clientDefaultPathsRoutes},
			Steps: []stepSpec{{Op: "nav", Page: "config"}},
		},
		scenarioDef{
			Name:  "client mixed antigravity puts explicit path first",
			Opts:  map[string]any{"routes": clientMixedAgyRoutes},
			Steps: []stepSpec{{Op: "nav", Page: "config"}},
		},
		scenarioDef{
			Name: "client default path badges follow locale switch",
			Opts: map[string]any{"routes": clientDefaultPathsRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "locale", Value: "en"},
			},
		},
		scenarioDef{
			Name: "toggling default-path client keeps paths empty on put",
			Opts: map[string]any{"routes": clientDefaultPathsRoutes},
			Steps: []stepSpec{
				{Op: "nav", Page: "config"},
				{Op: "toggleClient", Value: "mimocode"},
				{Op: "click", ID: "cfg-save"},
			},
		},
	)

	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.js")
	if err := os.WriteFile(appPath, appSource, 0o644); err != nil {
		t.Fatalf("write app.js copy: %v", err)
	}
	scenariosPath := filepath.Join(dir, "scenarios.json")
	defsJSON, err := json.Marshal(scenarios)
	if err != nil {
		t.Fatalf("marshal scenarios: %v", err)
	}
	if err := os.WriteFile(scenariosPath, defsJSON, 0o644); err != nil {
		t.Fatalf("write scenarios: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, node, runnerPath, appPath, scenariosPath)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run node behavior runner: %v\nstderr: %s", err, stderr.String())
	}
	var reports []appJSReport
	if err := json.Unmarshal(out, &reports); err != nil {
		t.Fatalf("decode runner output: %v\nstdout: %s", err, out)
	}
	if len(reports) != len(scenarios) {
		t.Fatalf("runner produced %d reports, want %d", len(reports), len(scenarios))
	}
	byName := make(map[string]appJSReport, len(reports))
	for _, r := range reports {
		byName[r.Name] = r
	}

	for _, sc := range scenarios {
		sc := sc
		t.Run(sc.Name, func(t *testing.T) {
			r, ok := byName[sc.Name]
			if !ok {
				t.Fatalf("runner produced no report")
			}
			if r.Fatal != "" {
				t.Fatalf("app.js threw during scenario: %s", r.Fatal)
			}
			/* 历史周期表驱动场景:全部 dashboard URL 按序精确匹配
			   (初始今日 + 每个 seg 步一条),命中后不再进入下方 switch。 */
			if want, ok := historyWants[sc.Name]; ok {
				assertDashURLSequence(t, r, want)
				return
			}
			switch sc.Name {
			case "manual refresh updates snapshot freshness", "auto refresh updates snapshot freshness", "null freshness does not reuse old metadata", "failed refresh keeps last successful freshness":
				want := "在线 · 最近同步 " + today + " 12:00:05\n数据截至 · " + today + " 12:00:01"
				if sc.Name == "null freshness does not reuse old metadata" {
					want = "在线 · 最近同步 —\n数据截至 · —"
				} else if sc.Name == "failed refresh keeps last successful freshness" {
					want = "在线 · 最近同步 " + today + " 11:00:05\n数据截至 · " + today + " 11:00:01"
				}
				if r.AsofTitle != want {
					t.Errorf("freshness title = %q, want %q", r.AsofTitle, want)
				}
				if countFetch(r, "GET", "/api/dashboard") != 2 || countFetch(r, "GET", "/api/meta") != 1 {
					t.Errorf("refresh must reuse dashboard response without additional meta requests: %+v", r.FetchCalls)
				}
			case "reload restores saved custom range":
				/* 区分度:URL 精确等于记忆区间——若 restoreSavedRange 丢失/解析坏
				   (回退 Today),URL 与 range-custom 高亮双双失败;若重复发起请求
				   (比如 meta/dashboard 重拉),计数断言失败 */
				if got := dashboardURL(t, r); got != "/api/dashboard?from=2026-08-01&to=2026-08-15" {
					t.Errorf("dashboard URL = %q, want saved custom range", got)
				}
				for _, b := range r.RangeSeg {
					if b.Pressed != "false" {
						t.Errorf("preset v=%s pressed=%q, want none selected for custom range", b.V, b.Pressed)
					}
				}
				if r.RangeCustom.Pressed != "true" || !r.RangeCustom.On {
					t.Errorf("range-custom pressed=%q on=%v, want pressed/on for custom range", r.RangeCustom.Pressed, r.RangeCustom.On)
				}
				/* init 链 = meta + config 预载 + dashboard + daemon-status 各一次 */
				if n := countFetch(r, "GET", "/api/meta"); n != 1 {
					t.Errorf("meta fetches = %d, want exactly 1", n)
				}
				if n := countFetch(r, "GET", "/api/config"); n != 1 {
					t.Errorf("config fetches = %d, want exactly 1", n)
				}
				if n := countFetch(r, "GET", "/api/dashboard"); n != 1 {
					t.Errorf("dashboard fetches = %d, want exactly 1", n)
				}
				if n := countFetch(r, "GET", "/api/daemon-status"); n != 1 {
					t.Errorf("daemon-status fetches = %d, want exactly 1", n)
				}
				if len(r.FetchCalls) != 4 {
					t.Errorf("total fetches = %d, want exactly meta+config+dashboard+daemon-status", len(r.FetchCalls))
				}
				var saved struct {
					S string `json:"s"`
					E string `json:"e"`
				}
				if err := json.Unmarshal([]byte(r.Session["tu-range"]), &saved); err != nil || saved.S != "2026-08-01" || saved.E != "2026-08-15" {
					t.Errorf("sessionStorage tu-range = %q, want preserved %s..%s", r.Session["tu-range"], "2026-08-01", "2026-08-15")
				}

			case "navigate defaults to today":
				/* 区分度:opener 子页环境(navigate)不得继承/臆造任何非今日区间;
				   若初始化默认 range 不为 0(如误读 storage 或写死其它预设),
				   URL 与今日按钮高亮失败 */
				assertTodayDefaults(t, r, today)

			case "performance absent degrades to today":
				/* 区分度:沙箱无 performance 对象——若新版重新引入 Navigation
				   Timing 且不带存在性守卫,app.js 会在 init 抛错(fatal 非空);
				   若降级逻辑回退到非今日区间,URL 断言失败 */
				assertTodayDefaults(t, r, today)

			case "empty navigation entries degrade to today":
				/* 区分度:performance 在但 navigation 条目为空——与整体缺失是两条
				   分支,同样必须安全降级今日;坏分支会让 fatal 或 URL 断言失败 */
				assertTodayDefaults(t, r, today)

			case "future custom range submitted as is":
				/* 区分度:未来区间必须原样携带——若前端加了日期 min/max 或按
				   data_through 截断,URL 将不是 2027 原值 */
				if got := dashboardURL(t, r); got != "/api/dashboard?from=2027-01-01&to=2027-01-31" {
					t.Errorf("dashboard URL = %q, want future range passed through unclamped", got)
				}
				if r.RangeCustom.Pressed != "true" || !r.RangeCustom.On {
					t.Errorf("range-custom pressed=%q on=%v, want pressed/on for custom range", r.RangeCustom.Pressed, r.RangeCustom.On)
				}

			case "session empty project renders placeholder":
				/* 区分度:空 project 必须渲染占位而非空白单元格——后端
				   SessionRows 保留空串,占位只在前端生成;若占位丢失,该单元格
				   为空 td。 */
				if !strings.Contains(r.SessionsBodyHTML, "(未分类)") && !strings.Contains(r.SessionsBodyHTML, "(uncategorized)") {
					t.Errorf("sessions body 应含空 project 占位:\n%s", r.SessionsBodyHTML)
				}
				if !strings.Contains(r.SessionsBodyHTML, ">app<") {
					t.Errorf("非空 project 应原样渲染 app:\n%s", r.SessionsBodyHTML)
				}

			case "session long project renders truncation control":
				/* 区分度:项目名与会话标题同构——悬停 title 与 info 按钮的
				   data-full 都必须是完整原值;可见文本同源,按钮默认 hidden,
				   由布局溢出探测决定是否露出。漏 data-full 时弹窗会显示截断值;
				   可见文本若在渲染层被再次截断,悬停与弹窗仍完整但表格已失真,
				   故单独断言可见文本为完整原值。 */
				if !strings.Contains(r.SessionsBodyHTML, `title="`+longProjectValue+`"`) {
					t.Errorf("项目列应带悬停完整名:\n%s", r.SessionsBodyHTML)
				}
				if !strings.Contains(r.SessionsBodyHTML, `data-full="`+longProjectValue+`"`) {
					t.Errorf("项目列 info 按钮应携带完整名:\n%s", r.SessionsBodyHTML)
				}
				if !strings.Contains(r.SessionsBodyHTML, ">"+longProjectValue+"<") {
					t.Errorf("项目列可见文本应为完整值，截断交给 CSS:\n%s", r.SessionsBodyHTML)
				}
				if !regexp.MustCompile(`class="session-title-detail" data-full="` + longProjectValue + `"[^>]*hidden`).MatchString(r.SessionsBodyHTML) {
					t.Errorf("info 按钮默认应 hidden，溢出探测后才显示:\n%s", r.SessionsBodyHTML)
				}

			case "dashboard 400 error message surfaces":
				/* 区分度:错误落点是 chart-sub、toast 与整页容器——showDashError
				   失败态覆盖 kpis/groups/cviews(page-note)并清空 sessions-body、
				   sessions-sub 同步错误文案;若错误被吞退化成通用文案或只写单点,
				   对应断言失败 */
				if !strings.Contains(r.ChartSub, "Range / 区间") {
					t.Errorf("chart-sub = %q, want server error message fragment", r.ChartSub)
				}
				if !strings.Contains(r.Toast, "Range / 区间") {
					t.Errorf("toast = %q, want error surfaced via toast", r.Toast)
				}
				if !strings.Contains(r.KpisHTML, "Range / 区间") {
					t.Errorf("kpis html = %q, want error note (stale stats must be cleared)", r.KpisHTML)
				}
				if !strings.Contains(r.GroupsHTML, "Range / 区间") {
					t.Errorf("groups html = %q, want error note (stale tables must be cleared)", r.GroupsHTML)
				}
				if r.SessionsSub != "Range / 区间" {
					t.Errorf("sessions-sub = %q, want error message", r.SessionsSub)
				}
				if r.SessionsBodyHTML != "" {
					t.Errorf("sessions body = %q, want emptied on load failure", r.SessionsBodyHTML)
				}
				if n := countFetch(r, "GET", "/api/dashboard"); n != 1 {
					t.Errorf("dashboard fetches = %d, want 1 (no retry on error)", n)
				}

			case "config dirty state transitions":
				/* 区分度:CFG 状态由 init 预载(fetchConfigState 填 saved/draft/
				   querySnapshot),且预载成功即渲染配置页控件——st[0] 断言渲染后
				   干净态(若渲染时机回退或 diff 误算,失败);编辑后 diff 必须算出
				   「1 项修改」(预载失败没填 CFG.saved 或 diff 恒 0 则失败);
				   改回原值必须复位(diff 只增不减则失败) */
				if n := countFetch(r, "GET", "/api/config"); n != 1 {
					t.Errorf("config GETs = %d, want 1 (preloaded by init, reused on nav)", n)
				}
				if n := countFetch(r, "PUT", "/api/config"); n != 0 {
					t.Errorf("config PUTs = %d, want 0 (edit-only scenario)", n)
				}
				if len(r.StepStates) != 3 {
					t.Fatalf("step states = %d, want 3", len(r.StepStates))
				}
				st := r.StepStates
				if st[0].PollInput != "30" || st[0].DirtyPill != "已保存" || !st[0].SaveDisabled || st[0].SaveText != "已保存" || st[0].Toast != "" {
					t.Errorf("after config load = %+v, want rendered clean state (preload renders controls)", st[0])
				}
				if st[1].DirtyPill != "1 项修改" || st[1].SaveDisabled || st[1].SaveText != "保存" {
					t.Errorf("after poll 42 = %+v, want 1 dirty change with save enabled", st[1])
				}
				if st[2].DirtyPill != "已保存" || !st[2].SaveDisabled || st[2].SaveText != "已保存" || st[2].PollInput != "30" {
					t.Errorf("after revert to 30 = %+v, want restored clean state", st[2])
				}

			case "save 200 round trip uses get revision":
				/* 区分度:PUT body 必须带 GET 的 revision、被编辑值;场景只编辑
				   daemon 段,queryTouched 为 false——config 键集必须恰好五个且
				   无 query/无 diagnostics(发现把回退草稿的 query 原样回传之类
				   的回归);200 后草稿复位为已保存;再次保存 revision 必须换成
				   响应回写的 newrev */
				puts := putCalls(r)
				if len(puts) != 2 {
					t.Fatalf("config PUTs = %d, want 2", len(puts))
				}
				if puts[0].Body == nil || puts[1].Body == nil {
					t.Fatalf("PUT bodies missing: %+v", puts)
				}
				top := putTopKeys(t, *puts[0].Body)
				if len(top) != 2 || top["revision"] == nil || top["config"] == nil {
					t.Errorf("PUT#1 top-level keys = %v, want exactly {revision,config}", keysOf(top))
				}
				var body1 struct {
					Revision string                     `json:"revision"`
					Config   map[string]json.RawMessage `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[0].Body), &body1); err != nil {
					t.Fatalf("decode PUT#1: %v", err)
				}
				if body1.Revision != "rev-1" {
					t.Errorf("PUT#1 revision = %q, want GET revision rev-1", body1.Revision)
				}
				wantConfigKeys := map[string]bool{"daemon": true, "log": true, "refresh": true, "clients": true, "routers": true, "provider_aliases": true}
				if len(body1.Config) != len(wantConfigKeys) {
					t.Errorf("PUT#1 config keys = %v, want exactly daemon/log/refresh/clients/routers/provider_aliases", keysOf(body1.Config))
				}
				for k := range wantConfigKeys {
					if _, ok := body1.Config[k]; !ok {
						t.Errorf("PUT#1 config missing key %q", k)
					}
				}
				if _, ok := body1.Config["diagnostics"]; ok {
					t.Errorf("PUT#1 config must not carry diagnostics key")
				}
				if _, ok := body1.Config["query"]; ok {
					t.Errorf("PUT#1 config must omit query key when query segment is untouched")
				}
				var daemon1 struct {
					PollInterval float64 `json:"poll_interval"`
					Autostart    bool    `json:"autostart"`
				}
				if err := json.Unmarshal(body1.Config["daemon"], &daemon1); err != nil {
					t.Fatalf("decode PUT#1 daemon: %v", err)
				}
				if daemon1.PollInterval != 42 {
					t.Errorf("PUT#1 daemon.poll_interval = %v, want edited 42", daemon1.PollInterval)
				}
				var body2 struct {
					Revision string `json:"revision"`
					Config   struct {
						Daemon struct {
							PollInterval float64 `json:"poll_interval"`
						} `json:"daemon"`
					} `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[1].Body), &body2); err != nil {
					t.Fatalf("decode PUT#2: %v", err)
				}
				if body2.Revision != "newrev" {
					t.Errorf("PUT#2 revision = %q, want newrev echoed by first save", body2.Revision)
				}
				if body2.Config.Daemon.PollInterval != 55 {
					t.Errorf("PUT#2 daemon.poll_interval = %v, want 55", body2.Config.Daemon.PollInterval)
				}
				var cfg2 struct {
					Config map[string]json.RawMessage `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[1].Body), &cfg2); err != nil {
					t.Fatalf("decode PUT#2: %v", err)
				}
				if _, ok := cfg2.Config["query"]; ok {
					t.Errorf("PUT#2 config must omit query key when query segment is untouched")
				}
				if len(r.StepStates) != 5 {
					t.Fatalf("step states = %d, want 5", len(r.StepStates))
				}
				st := r.StepStates
				if st[2].Toast != "配置已保存" || !st[2].SaveDisabled || st[2].SaveText != "已保存" || st[2].PollInput != "42" {
					t.Errorf("after first save = %+v, want saved+reset draft from response", st[2])
				}
				if st[4].Toast != "配置未变化" {
					t.Errorf("after second save toast = %q, want 配置未变化 (changed=false)", st[4].Toast)
				}

			case "save 409 keeps draft without retry":
				/* 区分度:409 必须只发一次 PUT(自动重试会让计数失败);toast 是 409
				   专属文案而非通用「保存失败」(吞掉冲突分支走 else 的回归会失败);
				   草稿保留——dirty-pill 仍是 1 项修改、save 仍可点 */
				puts := putCalls(r)
				if len(puts) != 1 {
					t.Fatalf("config PUTs = %d, want exactly 1 (no automatic retry)", len(puts))
				}
				if puts[0].Body == nil {
					t.Fatalf("PUT body missing")
				}
				var body struct {
					Revision string `json:"revision"`
				}
				if err := json.Unmarshal([]byte(*puts[0].Body), &body); err != nil {
					t.Fatalf("decode PUT: %v", err)
				}
				if body.Revision != "rev-1" {
					t.Errorf("PUT revision = %q, want GET revision rev-1", body.Revision)
				}
				if !strings.Contains(r.Toast, "别处被修改") {
					t.Errorf("toast = %q, want 409-specific conflict notice", r.Toast)
				}
				if strings.Contains(r.Toast, "保存失败") {
					t.Errorf("toast = %q, must not fall back to generic save-failure message", r.Toast)
				}
				if !strings.Contains(r.DirtyPill.Text, "1") {
					t.Errorf("dirty pill = %q, want draft preserved with 1 change", r.DirtyPill.Text)
				}
				if r.CfgSave.Disabled {
					t.Errorf("save disabled after 409, want enabled (local edits kept)")
				}
				if len(r.StepStates) != 3 || !strings.Contains(r.StepStates[2].Toast, "别处被修改") {
					t.Errorf("step states = %+v, want conflict toast right after save click", r.StepStates)
				}

			case "page titles follow navigation and locale":
				wantTitles := []string{"用量统计 · Token Usage", "配置 · Token Usage", "Config · Token Usage", "Usage · Token Usage", "用量统计 · Token Usage", "配置 · Token Usage"}
				wantLabels := []string{"用量统计", "用量统计", "Usage", "Usage", "用量统计", "用量统计"}
				if len(r.StepStates) != len(wantTitles) {
					t.Fatalf("steps = %d, want %d", len(r.StepStates), len(wantTitles))
				}
				for i, st := range r.StepStates {
					if st.Title != wantTitles[i] || st.NavLabel != wantLabels[i] {
						t.Errorf("step %d: title=%q nav=%q, want %q / %q", i, st.Title, st.NavLabel, wantTitles[i], wantLabels[i])
					}
				}

			case "locale switch persists without dirtying config":
				/* 区分度:语言切换只写 tu-locale 与 UI——若它污染配置草稿(重置 diff
				   或覆盖 poll_interval),dirty 数/poll 值/save 状态断言失败;若没写
				   localStorage 或 aria-pressed,持久化断言失败 */
				if r.Locale.Saved == nil || *r.Locale.Saved != "en" {
					t.Errorf("tu-locale = %v, want en persisted", r.Locale.Saved)
				}
				if r.Title != "Config · Token Usage" {
					t.Errorf("document.title = %q, want EN title", r.Title)
				}
				if r.Locale.EnPressed != "true" || r.Locale.ZhPressed != "false" {
					t.Errorf("locale buttons zh=%q en=%q, want en selected", r.Locale.ZhPressed, r.Locale.EnPressed)
				}
				if len(r.StepStates) != 3 {
					t.Fatalf("step states = %d, want 3", len(r.StepStates))
				}
				st := r.StepStates
				if !strings.Contains(st[1].DirtyPill, "1") || st[1].SaveDisabled {
					t.Errorf("before locale switch = %+v, want 1 pending change", st[1])
				}
				if !strings.Contains(st[2].DirtyPill, "1") || st[2].SaveDisabled || st[2].PollInput != "42" {
					t.Errorf("after locale switch = %+v, want same dirty count and untouched draft", st[2])
				}
				if n := countFetch(r, "PUT", "/api/config"); n != 0 {
					t.Errorf("config PUTs = %d, want 0 (locale switch must not save)", n)
				}

			case "appearance toggles persist without touching config":
				/* 区分度:三个偏好各写各的 localStorage 键并翻转对应 UI 状态——主题
				   从 dark 翻到 light(方向反了 root/saved 断言失败);配色选中态迁移
				   到 azure;侧栏收起;config 流量只有 init 预载的 1 次 GET、零 PUT,
				   零 toast(外观操作误触配置流/保存的回归会失败) */
				if r.Theme.Saved == nil || *r.Theme.Saved != "light" {
					t.Errorf("tu-theme = %v, want light after toggle from dark", r.Theme.Saved)
				}
				if r.Theme.Root != "light" {
					t.Errorf("root data-theme = %q, want light", r.Theme.Root)
				}
				if r.Palette.Saved == nil || *r.Palette.Saved != "azure" {
					t.Errorf("tu-palette = %v, want azure persisted", r.Palette.Saved)
				}
				if r.Palette.Root != "azure" {
					t.Errorf("root data-palette = %q, want azure", r.Palette.Root)
				}
				pressedByPal := map[string]string{}
				for _, c := range r.Palette.Choices {
					pressedByPal[c.Pal] = c.Pressed
				}
				if pressedByPal["azure"] != "true" || pressedByPal["cobalt"] != "false" {
					t.Errorf("palette pressed state = %v, want azure on / cobalt off", pressedByPal)
				}
				if r.Palette.Name != "湛蓝" {
					t.Errorf("palette name = %q, want 湛蓝", r.Palette.Name)
				}
				if r.Side.Saved == nil || *r.Side.Saved != "min" {
					t.Errorf("tu-side = %v, want min persisted", r.Side.Saved)
				}
				if !r.Side.Min || r.Side.Expanded != "false" {
					t.Errorf("side state = min=%v expanded=%q, want collapsed", r.Side.Min, r.Side.Expanded)
				}
				if n := countFetch(r, "GET", "/api/config"); n != 1 || countFetch(r, "PUT", "/api/config") != 0 {
					t.Errorf("config traffic GET=%d PUT=%d, want exactly the init preload GET and no PUT",
						countFetch(r, "GET", "/api/config"), countFetch(r, "PUT", "/api/config"))
				}
				/* 配置页从未打开:recomputeDirty 因 CFG.saved 为空直接返回,pill 保持
				   index.html 静态初始文案;判定信号是 data-dirty 维持 false 且 pill
				   未出现任何修改计数 */
				if r.CfgActionsDirty != "false" {
					t.Errorf("cfg-actions data-dirty = %q, want false (appearance toggles must not dirty config)", r.CfgActionsDirty)
				}
				if strings.Contains(r.DirtyPill.Text, "项修改") || strings.Contains(r.DirtyPill.Text, "change") {
					t.Errorf("dirty pill = %q, want no change count from appearance toggles", r.DirtyPill.Text)
				}
				if r.Toast != "" {
					t.Errorf("toast = %q, want empty (appearance toggles must not toast)", r.Toast)
				}

			case "save 400 keeps draft without retry":
				/* 区分度:400 必须只发一次 PUT(自动重试让计数失败);toast 用服务端
				   message 而非通用「保存失败」(分支被吞走 else 时失败);草稿完全
				   保留——若 400 被误当 200 处理覆盖草稿,pill/poll 值/save 状态断言
				   全部失败 */
				puts := putCalls(r)
				if len(puts) != 1 {
					t.Fatalf("config PUTs = %d, want exactly 1 (no retry after 400)", len(puts))
				}
				if !strings.Contains(r.Toast, "invalid level / 无效级别") {
					t.Errorf("toast = %q, want server-side 400 message fragment", r.Toast)
				}
				if !strings.Contains(r.DirtyPill.Text, "1") {
					t.Errorf("dirty pill = %q, want draft preserved with 1 change", r.DirtyPill.Text)
				}
				if r.CfgSave.Disabled {
					t.Errorf("save disabled after 400, want enabled (local edits kept)")
				}
				if r.PollInput != "42" {
					t.Errorf("poll input = %q, want 42 (draft must not be reset by 400)", r.PollInput)
				}
				if len(r.StepStates) != 3 || !strings.Contains(r.StepStates[2].Toast, "invalid level") {
					t.Errorf("step states = %+v, want 400 message toast right after save click", r.StepStates)
				}

			case "reset all loads server defaults without saving":
				/* 区分度:确认后必须拉取 /api/config?defaults=1 并把默认草稿落到
				   编辑态——若实现退化为 clone(saved)(不发请求),defaults URL 与
				   poll 值断言失败;若直接 PUT 落盘,PUT 计数失败;若不复位为可保存
				   的脏草稿,save 状态断言失败 */
				foundDefaults := false
				for _, c := range r.FetchCalls {
					if c.Method == "GET" && c.URL == "/api/config?defaults=1" {
						foundDefaults = true
					}
				}
				if !foundDefaults {
					t.Errorf("no GET /api/config?defaults=1 among %+v", r.FetchCalls)
				}
				if n := countFetch(r, "PUT", "/api/config"); n != 0 {
					t.Errorf("config PUTs = %d, want 0 (defaults load must not save)", n)
				}
				if r.PollInput != "60" {
					t.Errorf("poll input = %q, want 60 from server default draft", r.PollInput)
				}
				/* 已保存 fixture(30/空 level/7/claude/1 别名/client)与全默认
				   (60/debug/14/无客户端/无别名/day)逐字段不同,diff 必然 >0 */
				if r.DirtyPill.Text == "已保存" || !strings.Contains(r.DirtyPill.Text, "项修改") {
					t.Errorf("dirty pill = %q, want non-zero change count after defaults load", r.DirtyPill.Text)
				}
				if r.CfgSave.Disabled || r.CfgSave.Text != "保存" {
					t.Errorf("save state = %+v, want enabled 保存 (defaults pending save)", r.CfgSave)
				}
				if !r.ResetModalHidden {
					t.Errorf("reset modal still open after confirm")
				}
				if r.Toast != "已载入全部默认值（未保存）" {
					t.Errorf("toast = %q, want defaults-loaded notice", r.Toast)
				}
				/* 顺带覆盖 dvLabel:query.default=day 经本地化显示为「日期」 */
				if r.DvCurText != "日期" {
					t.Errorf("dv-cur = %q, want localized 日期 for default view day", r.DvCurText)
				}

			case "output columns do not touch kpi rail":
				/* 区分度:config 直接下发 output_columns=[total],语言切换触发
				   renderAll 重渲 KPI——若 renderKPIs 被改成跟随 colIds(回归),
				   KPI 只剩 Total,七标签断言失败;反之明细表必须只剩 total 列
				   (出现 Req 表头说明明细未跟随输出列) */
				for _, label := range []string{"Requests", "Input", "Output", "Cache Read", "Reasoning", "Cache Hit", "Total"} {
					if !strings.Contains(r.KpisHTML, label) {
						t.Errorf("kpis html missing label %q (output columns must not affect overview)", label)
					}
				}
				if !strings.Contains(r.GroupsHTML, ">Total<") {
					t.Errorf("groups html = %q, want detail table with only Total column", r.GroupsHTML)
				}
				if strings.Contains(r.GroupsHTML, ">Req<") {
					t.Errorf("groups html contains Req column, want output_columns=[total] applied to detail tables")
				}
				if n := countFetch(r, "PUT", "/api/config"); n != 0 {
					t.Errorf("config PUTs = %d, want 0", n)
				}

			case "default view listbox escape returns focus":
				/* 区分度:Escape 必须关 listbox 并把焦点还给触发器——若 Escape
				   处理丢失,pop 仍展开且 aria-expanded 不断言失败;若 dvClose 丢掉
				   refocus,pop 关了但 activeElement 断言失败;若 dvOpen 崩溃
				   (closest('.config-card') 缺失),fatal 非空 */
				if !r.DvPopHidden {
					t.Errorf("dv-pop still open after Escape")
				}
				if r.DvTriggerExpanded != "false" {
					t.Errorf("q-default aria-expanded = %q, want false after Escape", r.DvTriggerExpanded)
				}
				if r.ActiveElementID != "q-default" {
					t.Errorf("activeElement = %q, want focus returned to q-default", r.ActiveElementID)
				}
				/* dvLabel:client 是内置维度,显示名本地化为「客户端」 */
				if r.DvCurText != "客户端" {
					t.Errorf("dv-cur = %q, want localized 客户端", r.DvCurText)
				}
				if n := countFetch(r, "PUT", "/api/config"); n != 0 {
					t.Errorf("config PUTs = %d, want 0 (open/close must not save)", n)
				}

			case "meta network failure shows offline":
				/* 区分度:meta 请求失败必须显示离线态——若 renderMeta 退回写死
				   「在线」或漏加 offline class,两个断言分别失败;同时用量统计页拉取
				   不得被 meta 失败阻断 */
				if !strings.Contains(r.AsofTitle, "离线 · 无法连接本地服务") {
					t.Errorf("asof text = %q, want offline message", r.AsofTitle)
				}
				if !r.AsofOffline {
					t.Errorf(".asof missing offline class on meta failure")
				}
				if n := countFetch(r, "GET", "/api/dashboard"); n != 1 {
					t.Errorf("dashboard fetches = %d, want 1 (meta failure must not block init)", n)
				}

			case "meta success shows online":
				/* 区分度:meta 成功必须走「在线 · 最近同步」分支且不带 offline
				   class——在线时误加 offline class 或 last 拼接丢失都会失败 */
				if !strings.Contains(r.AsofTitle, "在线 · 最近同步") {
					t.Errorf("asof text = %q, want online message with last sync", r.AsofTitle)
				}
				if r.AsofOffline {
					t.Errorf(".asof has offline class despite meta success")
				}

			case "output columns apply on first dashboard load":
				/* 区分度:明细列头必须在首开就跟随 config 预载的 output_columns=
				   [total]——若 colIds 恒用默认七列(不读 CFG.draft),出现请求列头,
				   断言失败;若 init 链并行化让 dashboard 先于 config 到达(或渲染
				   早于配置就绪),顺序断言与列头断言双双失败;KPI 七项是固定口径,
				   不得跟随输出列收缩 */
				cfgIdx := fetchIndex(r, "GET", "/api/config")
				dashIdx := fetchIndex(r, "GET", "/api/dashboard")
				if cfgIdx < 0 || dashIdx < 0 {
					t.Fatalf("config/dashboard calls missing: %+v", r.FetchCalls)
				}
				if dashIdx < cfgIdx {
					t.Errorf("dashboard fetch (idx %d) fired before config fetch (idx %d), want config preload first", dashIdx, cfgIdx)
				}
				if !strings.Contains(r.GroupsHTML, ">总量<") {
					t.Errorf("groups html = %q, want detail table with only 总量 column on first load", r.GroupsHTML)
				}
				for _, bad := range []string{">请求<", ">输入<", ">缓存读<", ">推理<", ">命中率<", ">时长<", ">速度<"} {
					if strings.Contains(r.GroupsHTML, bad) {
						t.Errorf("groups html contains column header %s, want output_columns=[total] applied on first load", bad)
					}
				}
				for _, label := range []string{"请求数", "输入", "输出", "缓存读取", "推理", "缓存命中率", "总量"} {
					if !strings.Contains(r.KpisHTML, label) {
						t.Errorf("kpis html missing label %q (overview must not follow output columns)", label)
					}
				}
				if n := countFetch(r, "PUT", "/api/config"); n != 0 {
					t.Errorf("config PUTs = %d, want 0", n)
				}

			case "duration columns render formatted cells":
				/* 区分度:配置含 avg_dur/speed 时明细表渲染新列——2.0s/200 tok/s
				   来自 client-a 的服务端计算值,client-b 无有效样本渲染 —;
				   若 COLS 未注册新列(渲染空)或格式化错误(裸数字/undefined),
				   断言失败 */
				for _, want := range []string{">时长<", ">速度<", "2.0s", "200 tok/s", "—"} {
					if !strings.Contains(r.GroupsHTML, want) {
						t.Errorf("groups html missing %q, want duration columns rendered:\n%s", want, r.GroupsHTML)
					}
				}
				for _, bad := range []string{"undefined", "null", "NaN"} {
					if strings.Contains(r.GroupsHTML, bad) {
						t.Errorf("groups html contains %q (formatting regression):\n%s", bad, r.GroupsHTML)
					}
				}
				/* 合计行（aggRows→cellAgg）与数据行同格式：合计 avg=2000ms
				   须显示 2.0s——合计行漏配新列分支时会落 fmtTok 千分位形态
				   （2000 → "2.00K"、200 → "200"），速度 200 会被渲染为裸
				   "200" 而非 "200 tok/s"。 */
				if strings.Contains(r.GroupsHTML, "2.00K") {
					t.Errorf("groups html 合计行时长被 token 千分位格式化:\n%s", r.GroupsHTML)
				}
				/* 自定义视图数据行（cellCv）与维度行同格式：行级 avg/speed
				   不得走 token 格式化（cellCv 漏配分支时 2000ms → "2.00K"、
				   无样本 → "0"），与该视图合计行（cellAggCv）单位一致。 */
				if strings.Contains(r.CviewsHTML, "2.00K") || strings.Contains(r.CviewsHTML, "200</span>") {
					t.Errorf("custom views 行格式化回归（千分位/裸数字形态）:\n%s", r.CviewsHTML)
				}
				for _, want := range []string{"2.0s", "200 tok/s", "—"} {
					if !strings.Contains(r.CviewsHTML, want) {
						t.Errorf("custom views html missing %q, want duration columns rendered:\n%s", want, r.CviewsHTML)
					}
				}
			case "unchanged query omitted from save":
				/* 区分度:GET 的 query 段带历史 groups+diagnostics(问题态),用户只改
				   log.max_days——queryTouched 必须为 false,PUT body 的 config 不得
				   携带 query 键(回传回退草稿会静默清掉既有查询定义);若总是回传
				   query,键集断言失败;若 max_days 编辑丢失,值断言失败 */
				puts := putCalls(r)
				if len(puts) != 1 {
					t.Fatalf("config PUTs = %d, want 1", len(puts))
				}
				if puts[0].Body == nil {
					t.Fatalf("PUT body missing")
				}
				var body struct {
					Revision string                     `json:"revision"`
					Config   map[string]json.RawMessage `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[0].Body), &body); err != nil {
					t.Fatalf("decode PUT: %v", err)
				}
				if body.Revision != "rev-1" {
					t.Errorf("PUT revision = %q, want GET revision rev-1", body.Revision)
				}
				wantConfigKeys := map[string]bool{"daemon": true, "log": true, "refresh": true, "clients": true, "routers": true, "provider_aliases": true}
				if len(body.Config) != len(wantConfigKeys) {
					t.Errorf("PUT config keys = %v, want exactly daemon/log/refresh/clients/routers/provider_aliases (query omitted)", keysOf(body.Config))
				}
				if _, ok := body.Config["query"]; ok {
					t.Errorf("PUT config must omit query key (query segment untouched)")
				}
				if _, ok := body.Config["diagnostics"]; ok {
					t.Errorf("PUT config must not carry diagnostics key")
				}
				var log1 struct {
					MaxDays float64 `json:"max_days"`
				}
				if err := json.Unmarshal(body.Config["log"], &log1); err != nil {
					t.Fatalf("decode PUT log: %v", err)
				}
				if log1.MaxDays != 21 {
					t.Errorf("PUT log.max_days = %v, want edited 21", log1.MaxDays)
				}
				if len(r.StepStates) != 3 {
					t.Fatalf("step states = %d, want 3", len(r.StepStates))
				}
				st := r.StepStates
				if !strings.Contains(st[1].DirtyPill, "1") || st[1].SaveDisabled {
					t.Errorf("after max_days 21 = %+v, want 1 dirty change with save enabled", st[1])
				}
				if st[2].Toast != "配置已保存" {
					t.Errorf("after save toast = %q, want 配置已保存", st[2].Toast)
				}

			case "empty range shows empty state":
				/* 区分度:全零序列必须走空态分支——若恢复渲染全零柱+「峰值 0」,
				   chart 会重新出现 bar-t 柱与 ax-strong 峰值文本且空态文案消失,
				   三处断言失败 */
				if !strings.Contains(r.ChartHTML, "该区间暂无用量") {
					t.Errorf("chart html = %q, want empty-state message 该区间暂无用量", r.ChartHTML)
				}
				if strings.Contains(r.ChartHTML, "bar-t") {
					t.Errorf("chart html contains zero-value bars, want no bars for an empty range")
				}
				if strings.Contains(r.ChartHTML, "ax-strong") {
					t.Errorf("chart html contains peak label, want no fake peak for an empty range")
				}

			case "reset all with broken query forces rewrite":
				/* 区分度:GET 的 query 是回退草稿且 defaults 与其全同——reset 后
				   diff 为 0,只有 forceQueryRewrite 能让 dirty 计 1、保存携带 query
				   覆盖磁盘问题态。若 reset 不置位(回归),st[2] 变「已保存」且
				   PUT#1 无 query 键,双处失败;若保存成功后 force 未清除,
				   PUT#2 仍带 query,失败 */
				foundDefaults := false
				for _, c := range r.FetchCalls {
					if c.Method == "GET" && c.URL == "/api/config?defaults=1" {
						foundDefaults = true
					}
				}
				if !foundDefaults {
					t.Errorf("no GET /api/config?defaults=1 among %+v", r.FetchCalls)
				}
				if len(r.StepStates) != 5 {
					t.Fatalf("step states = %d, want 5", len(r.StepStates))
				}
				st := r.StepStates
				/* b) diff 为 0 但 force 置位:必须按 1 项修改显示、save 可用 */
				if st[2].DirtyPill != "1 项修改" || st[2].SaveDisabled || st[2].SaveText != "保存" {
					t.Errorf("after defaults load = %+v, want 1 change counted by forceQueryRewrite", st[2])
				}
				if st[2].Toast != "已载入全部默认值（未保存）" {
					t.Errorf("toast after defaults load = %q, want defaults-loaded notice", st[2].Toast)
				}
				/* c) 第一次保存必须携带 query(覆盖磁盘问题态)且不带 diagnostics */
				puts := putCalls(r)
				if len(puts) != 2 {
					t.Fatalf("config PUTs = %d, want 2", len(puts))
				}
				if puts[0].Body == nil || puts[1].Body == nil {
					t.Fatalf("PUT bodies missing")
				}
				var body1 struct {
					Revision string                     `json:"revision"`
					Config   map[string]json.RawMessage `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[0].Body), &body1); err != nil {
					t.Fatalf("decode PUT#1: %v", err)
				}
				if body1.Revision != "rev-1" {
					t.Errorf("PUT#1 revision = %q, want rev-1", body1.Revision)
				}
				if _, ok := body1.Config["query"]; !ok {
					t.Errorf("PUT#1 config must carry query key (forced rewrite over broken on-disk query)")
				}
				if _, ok := body1.Config["diagnostics"]; ok {
					t.Errorf("PUT#1 config must not carry diagnostics key")
				}
				var query1 struct {
					Default string         `json:"default"`
					Groups  map[string]any `json:"groups"`
				}
				if err := json.Unmarshal(body1.Config["query"], &query1); err != nil {
					t.Fatalf("decode PUT#1 query: %v", err)
				}
				if query1.Default != "client" {
					t.Errorf("PUT#1 query.default = %q, want client from default draft", query1.Default)
				}
				if len(query1.Groups) != 0 {
					t.Errorf("PUT#1 query.groups = %v, want empty default draft", query1.Groups)
				}
				/* d) 保存 200 回写后 force 必须清除:再次保存原样草稿不再回传 query */
				var body2 struct {
					Config map[string]json.RawMessage `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[1].Body), &body2); err != nil {
					t.Fatalf("decode PUT#2: %v", err)
				}
				if _, ok := body2.Config["query"]; ok {
					t.Errorf("PUT#2 config must omit query key (force cleared after successful save)")
				}
				if st[4].Toast != "配置未变化" {
					t.Errorf("after second save toast = %q, want 配置未变化", st[4].Toast)
				}

			case "unified manual refresh shares loading state":
				/* 区分度:手动刷新与首开共用同一入口与状态——两次响应都被
				   gate,点击刷新后必须出现 loading 态(手动来源、目标区间、
				   旧结果标识),旧数据仍可见;放行后 done 态一次性替换。若手动
				   刷新绕开统一入口自己 fetch,gate 与状态断言双双失败。 */
				if len(r.StepStates) != 3 {
					t.Fatalf("step states = %d, want 3", len(r.StepStates))
				}
				st := r.StepStates
				if st[1].RefreshState != "loading" || !strings.Contains(st[1].RefreshLabel, "正在手动刷新") {
					t.Errorf("after manual click = %+v, want loading with manual label", st[1])
				}
				if !strings.Contains(st[1].RefreshDetail, "下方暂为上次结果") {
					t.Errorf("loading detail = %q, want previous-result marker", st[1].RefreshDetail)
				}
				if st[1].Refreshing != "true" || st[1].DashBusy != "true" {
					t.Errorf("after manual click refreshing=%q busy=%q, want both true", st[1].Refreshing, st[1].DashBusy)
				}
				if st[2].RefreshState != "done" || st[2].Refreshing == "true" {
					t.Errorf("after settle = %+v, want done state and dimming cleared", st[2])
				}
				if n := countFetch(r, "GET", "/api/dashboard"); n != 2 {
					t.Errorf("dashboard fetches = %d, want 2 (init + manual)", n)
				}
				urls := []string{}
				for _, c := range r.FetchCalls {
					if c.Method == "GET" && strings.HasPrefix(c.URL, "/api/dashboard") {
						urls = append(urls, c.URL)
					}
				}
				if len(urls) != 2 || urls[0] != urls[1] {
					t.Errorf("manual refresh should re-request the same range, urls=%v", urls)
				}
				/* KPI 数值按 fmtTok 渲染并拆分单位 span:断言数值段 ">1.11<"→">2.22<" */
				if !strings.Contains(r.KpisHTML, ">2.22<") {
					t.Errorf("final kpis = %q, want second response marker 2.22", r.KpisHTML)
				}
				if strings.Contains(r.KpisHTML, ">1.11<") {
					t.Errorf("final kpis still show stale marker 1.11: %q", r.KpisHTML)
				}

			case "stale range response does not overwrite":
				/* 区分度:两个响应都挂起、快速切区间后再统一放行——旧范围响应
				   (先发出、seq 较小)必须被丢弃,页面只呈现新范围数据;若过期
				   响应回写,KPI 会退回旧标记。 */
				if n := countFetch(r, "GET", "/api/dashboard"); n != 2 {
					t.Errorf("dashboard fetches = %d, want 2", n)
				}
				urls := []string{}
				for _, c := range r.FetchCalls {
					if c.Method == "GET" && strings.HasPrefix(c.URL, "/api/dashboard") {
						urls = append(urls, c.URL)
					}
				}
				if len(urls) != 2 || urls[0] == urls[1] {
					t.Fatalf("range switch should change the query range, urls=%v", urls)
				}
				if strings.Contains(r.KpisHTML, ">1.11<") || strings.Contains(r.GroupsHTML, ">1.11<") {
					t.Errorf("stale response must not overwrite: kpis=%q", r.KpisHTML)
				}
				if r.Refresh.PageRefreshing == "true" {
					t.Errorf("data-refreshing must be cleared after settle, got %q", r.Refresh.PageRefreshing)
				}

			case "failure after success clears stale data":
				/* 区分度:先成功(旧标记可见)再失败——失败必须整页清旧数据并
				   显示错误,不能保留旧区间统计;刷新 pill 回 idle。 */
				if !strings.Contains(r.KpisHTML, "boom / 爆炸") {
					t.Errorf("kpis = %q, want full-page error (stale stats cleared)", r.KpisHTML)
				}
				if strings.Contains(r.KpisHTML, ">1.11<") {
					t.Errorf("kpis still contain stale stats: %q", r.KpisHTML)
				}
				if r.Refresh.State != "idle" {
					t.Errorf("refresh state = %q, want idle after failure", r.Refresh.State)
				}
				if !strings.Contains(r.Toast, "boom") {
					t.Errorf("toast = %q, want error surfaced", r.Toast)
				}

			case "auto refresh fires after interval":
				/* 区分度:手动虚拟时钟推进到间隔后必须自动发起同入口请求
				   (loading 态、放行后落新数据);若自动刷新未接状态机或漏排程,
				   fetch 计数与数据断言失败。 */
				if n := countFetch(r, "GET", "/api/dashboard"); n != 2 {
					t.Errorf("dashboard fetches = %d, want 2 (init + auto)", n)
				}
				if !strings.Contains(r.KpisHTML, ">2.22<") {
					t.Errorf("kpis = %q, want second response marker 2.22", r.KpisHTML)
				}

			case "compose shares dimension rows with list":
				/* 区分度:构成图必须与列表消费同一组后端行(12 行夹具=9 独立
				   +1 尾行)——图例恰好 10 项、尾行只出现一次、不做 5% 二次合并。 */
				legendCount := strings.Count(r.GroupsHTML, "lg-name")
				if legendCount != 40 { /* 四张维度卡 × 10 行(9 独立 + 1 尾行) */
					t.Errorf("legend entries = %d, want exactly 40 (4 cards x 10 rows)", legendCount)
				}
				if strings.Count(r.GroupsHTML, `class="lg-name">其他（3 项）`) != 4 {
					t.Errorf("groups html = %q, want exactly one tail per card from is_other/other_count", r.GroupsHTML)
				}
				for i := 1; i <= 9; i++ {
					if !strings.Contains(r.GroupsHTML, fmt.Sprintf("client-%02d", i)) {
						t.Errorf("legend missing independent row client-%02d", i)
					}
				}
				if strings.Contains(r.GroupsHTML, "client-10") {
					t.Errorf("rows beyond top 9 must not render independently: %q", r.GroupsHTML)
				}

			case "privacy toggle masks all private surfaces":
				/* 区分度:开启后三处目标面全部遮蔽且 DOM 全层(含 title/data-full/
				   aria-label/SVG title)无明文;占位/尾行/其他维度列保持原文;
				   客户端名不遮;开关不发起任何新请求。若任一接入点漏遮蔽
				   (可见文本或隐形通道)或误遮占位,对应断言失败。 */
				if r.Privacy.Pressed != "true" || r.Privacy.UseHref != "#i-eye-off" {
					t.Errorf("privacy state = %+v, want pressed #i-eye-off", r.Privacy)
				}
				if !strings.Contains(r.GroupsHTML, "***") {
					t.Errorf("groups html missing *** (project names unmasked):\n%s", r.GroupsHTML)
				}
				for _, leak := range []string{"Alpha-Secret", "Beta-Repo"} {
					if strings.Contains(r.GroupsHTML, leak) {
						t.Errorf("groups html leaks project name %q:\n%s", leak, r.GroupsHTML)
					}
				}
				if !strings.Contains(r.GroupsHTML, "其他（2 项）") {
					t.Errorf("groups html must keep is_other tail label unmasked:\n%s", r.GroupsHTML)
				}
				if !strings.Contains(r.GroupsHTML, "Codex") {
					t.Errorf("groups html must keep client names plaintext:\n%s", r.GroupsHTML)
				}
				if !strings.Contains(r.CviewsHTML, "***") {
					t.Errorf("cviews html missing *** (project column unmasked):\n%s", r.CviewsHTML)
				}
				if strings.Contains(r.CviewsHTML, "top-secret-repo") {
					t.Errorf("cviews html leaks project column value:\n%s", r.CviewsHTML)
				}
				if !strings.Contains(r.CviewsHTML, "其他组合（3 项）") {
					t.Errorf("cviews html must keep other-combo label unmasked:\n%s", r.CviewsHTML)
				}
				if !strings.Contains(r.CviewsHTML, "gpt-5.2") {
					t.Errorf("cviews html must keep non-project dimension values plaintext:\n%s", r.CviewsHTML)
				}
				if !strings.Contains(r.SessionsBodyHTML, "***") {
					t.Errorf("sessions html missing *** (title/project unmasked):\n%s", r.SessionsBodyHTML)
				}
				for _, leak := range []string{"机密会话标题", "秘密项目"} {
					if strings.Contains(r.SessionsBodyHTML, leak) {
						t.Errorf("sessions html leaks %q:\n%s", leak, r.SessionsBodyHTML)
					}
				}
				if !strings.Contains(r.SessionsBodyHTML, "(未分类)") {
					t.Errorf("sessions html must keep empty-project placeholder:\n%s", r.SessionsBodyHTML)
				}
				if !strings.Contains(r.SessionsBodyHTML, `title=""`) {
					t.Errorf("sessions html must keep empty session title empty, not ***:\n%s", r.SessionsBodyHTML)
				}
				if n := countFetch(r, "GET", "/api/dashboard"); n != 1 {
					t.Errorf("dashboard fetches = %d, want 1 (privacy toggle must not refetch)", n)
				}

			case "privacy off keeps plaintext baseline":
				/* 区分度:同一夹具不开启时全部明文且无 ***——红测区分度来源
				   (若实现恒遮蔽或恒为空,与上一场景双失败);按钮初始态为
				   未按下 + 睁眼图标。 */
				if r.Privacy.Pressed != "false" || r.Privacy.UseHref != "#i-eye" {
					t.Errorf("privacy initial state = %+v, want unpressed #i-eye", r.Privacy)
				}
				for _, want := range []string{"Alpha-Secret", "Beta-Repo"} {
					if !strings.Contains(r.GroupsHTML, want) {
						t.Errorf("groups html missing plaintext project %q:\n%s", want, r.GroupsHTML)
					}
				}
				if !strings.Contains(r.CviewsHTML, "top-secret-repo") || !strings.Contains(r.SessionsBodyHTML, "机密会话标题") || !strings.Contains(r.SessionsBodyHTML, "秘密项目") {
					t.Errorf("plaintext baseline broken: cviews/sessions must render raw values")
				}
				for _, html := range []string{r.GroupsHTML, r.CviewsHTML, r.SessionsBodyHTML} {
					if strings.Contains(html, "***") {
						t.Errorf("plaintext baseline contains *** with privacy off:\n%s", html)
					}
				}

			case "privacy round trip restores plaintext without refetch":
				/* 区分度:开关→关回后明文完整恢复且无 ***;全程只有 init 的
				   一次 dashboard 请求(遮蔽是纯渲染层状态)。 */
				if r.Privacy.Pressed != "false" || r.Privacy.UseHref != "#i-eye" {
					t.Errorf("privacy state after round trip = %+v, want unpressed #i-eye", r.Privacy)
				}
				for _, want := range []string{"Alpha-Secret", "top-secret-repo", "机密会话标题", "秘密项目"} {
					inGroups := strings.Contains(r.GroupsHTML, want)
					inCviews := strings.Contains(r.CviewsHTML, want)
					inSessions := strings.Contains(r.SessionsBodyHTML, want)
					if !inGroups && !inCviews && !inSessions {
						t.Errorf("plaintext %q lost after round trip", want)
					}
				}
				for _, html := range []string{r.GroupsHTML, r.CviewsHTML, r.SessionsBodyHTML} {
					if strings.Contains(html, "***") {
						t.Errorf("round trip leaves *** behind:\n%s", html)
					}
				}
				if n := countFetch(r, "GET", "/api/dashboard"); n != 1 {
					t.Errorf("dashboard fetches = %d, want 1 (round trip must not refetch)", n)
				}

			case "privacy enable clears session title modal residue":
				/* 区分度:明文态点开弹窗写入弹窗文本(probe#1 证明残留来源),
				   开启遮蔽后弹窗文本必须清空且弹窗关闭——若只遮蔽新渲染的
				   data-full 而不清残留,#session-title-modal-text 仍持明文。 */
				if len(r.Probes) != 2 || r.Probes[0].Probe != "modalText" || r.Probes[0].Text != "我的秘密会话" {
					t.Fatalf("probes = %+v, want modalText residue 我的秘密会话 first", r.Probes)
				}
				p := r.Probes[1]
				if p.Probe != "privacy" || p.ModalHidden != "true" || p.ModalText != "" {
					t.Errorf("privacy probe = %+v, want modal closed with empty text", p)
				}
				if r.SessionModal.Text != "" || !r.SessionModal.Hidden {
					t.Errorf("session modal final = %+v, want cleared+hidden", r.SessionModal)
				}
				if strings.Contains(r.SessionsBodyHTML, "机密会话标题") {
					t.Errorf("sessions html leaks title after privacy on")
				}

			case "modal reopen works after privacy round trip":
				/* 区分度:遮蔽开启清空弹窗后,关闭遮蔽再点开新行仍能正常写入
				   明文(closeSessionTitle 既有语义不被破坏)。 */
				if r.SessionModal.Hidden {
					t.Errorf("session modal = %+v, want open after reopen", r.SessionModal)
				}
				if r.SessionModal.Text != "我的秘密会话" {
					t.Errorf("session modal text = %q, want plaintext after privacy off", r.SessionModal.Text)
				}
				if r.Privacy.Pressed != "false" {
					t.Errorf("privacy = %q, want off at scenario end", r.Privacy.Pressed)
				}

			case "privacy masks donut hover on both branches":
				/* 区分度:项目卡中心联动在 rows 回退(list)与 metas 主(compose)
				   两条分支都遮蔽;「其他（3 项）」尾行与非项目卡保持原文——
				   任一分支漏判 isOther 或误遮非项目卡则失败。 */
				want := []struct {
					probe string
					check func(text string) error
				}{
					{"donutCenter", func(text string) error {
						/* 中心文本为「名称 · 占比」结构:名称段须遮蔽,占比后缀不属隐私 */
						if !strings.HasPrefix(text, "***") {
							return fmt.Errorf("rows-branch project center = %q, want ***-prefixed", text)
						}
						return nil
					}},
					{"donutCenter", func(text string) error {
						if !strings.HasPrefix(text, "***") {
							return fmt.Errorf("metas-branch project center = %q, want ***-prefixed", text)
						}
						return nil
					}},
					{"donutCenter", func(text string) error {
						if !strings.HasPrefix(text, "其他（3 项）") || strings.Contains(text, "***") {
							return fmt.Errorf("isOther center = %q, want unmasked 其他（3 项） prefix", text)
						}
						return nil
					}},
					{"donutCenter", func(text string) error {
						if !strings.HasPrefix(text, "client-01") || strings.Contains(text, "***") {
							return fmt.Errorf("non-project center = %q, want plaintext client-01 prefix", text)
						}
						return nil
					}},
				}
				if len(r.Probes) != len(want)+1 { /* probe#0 是 privacy 开关状态 */
					t.Fatalf("probes = %+v, want %d donutCenter probes after privacy step", r.Probes, len(want))
				}
				for i, w := range want {
					p := r.Probes[i+1] /* probe#0 是 privacy 开关状态 */
					if p.Probe != w.probe {
						t.Fatalf("probe#%d = %+v, want %s", i+1, p, w.probe)
					}
					if err := w.check(p.Text); err != nil {
						t.Errorf("probe#%d (gid=%s index=%s): %v", i+1, p.Gid, p.Index, err)
					}
				}

			case "locale switch keeps privacy mask applied":
				/* 区分度:语言切换(renderAll)不得重置遮蔽——EN 下密值仍 ***、
				   尾行走 EN 文案、开关图标状态保持。 */
				if r.Privacy.Pressed != "true" || r.Privacy.UseHref != "#i-eye-off" {
					t.Errorf("privacy state after locale switch = %+v, want still on", r.Privacy)
				}
				if !strings.Contains(r.GroupsHTML, "***") || strings.Contains(r.GroupsHTML, "Alpha-Secret") {
					t.Errorf("mask lost across locale switch: %s", r.GroupsHTML)
				}
				if !strings.Contains(r.GroupsHTML, "Other (2)") {
					t.Errorf("groups html = %q, want EN is_other tail label", r.GroupsHTML)
				}

			case "shot options preserve explicit empty and reconcile custom names":
				want := []string{
					`{"list":false,"compose":true,"trend":false,"heat":true,"sessions":false,"custom":[]}`,
					`{"list":false,"compose":false,"trend":false,"heat":false,"sessions":false,"custom":[]}`,
					`{"list":true,"compose":true,"trend":true,"heat":true,"sessions":true,"custom":["pc"]}`,
					`{"list":true,"compose":false,"trend":true,"heat":false,"sessions":false,"custom":[]}`,
				}
				if len(r.Probes) != len(want) {
					t.Fatalf("probes = %v", r.Probes)
				}
				for i, p := range r.Probes {
					if p.Output != want[i] {
						t.Errorf("option case %d = %s, want %s", i, p.Output, want[i])
					}
				}

			case "shot selector rewrite contract":
				/* 区分度:两层重写对冻结清单的输出逐一精确断言——第一层组合
				   选择器合并(浅色背景规则的产物恰为根类+条件+伪元素,不得
				   保留后代组合器)、第二层根前缀迁移、无根形态选择器原样
				   保留;任意输出不得出现根类自后代形态。 */
				wantOutputs := []string{
					`.tu-snapshot-root[data-theme="light"]::before{color:red}`,
					`.tu-snapshot-root[data-theme="light"] .seg button[aria-pressed="true"]`,
					`.tu-snapshot-root,.tu-snapshot-root{margin:0}`,
					`.tu-snapshot-root::before{content:""}`,
					`.tu-snapshot-root{color-scheme:dark}`,
					`[data-locale="en"] .pz{display:grid}`,
					`svg[hidden]{display:none}`,
				}
				if len(r.Probes) != len(wantOutputs) {
					t.Fatalf("probes = %+v, want %d rewrite probes", r.Probes, len(wantOutputs))
				}
				for i, w := range wantOutputs {
					p := r.Probes[i]
					if p.Probe != "rewrite" {
						t.Fatalf("probe#%d = %+v, want rewrite", i, p)
					}
					if p.Output != w {
						t.Errorf("rewrite(%q) = %q, want %q", p.Text, p.Output, w)
					}
					selector := strings.SplitN(p.Output, "{", 2)[0]
					if selfDescendantRe.MatchString(selector) {
						t.Errorf("rewrite(%q) produced root self-descendant selector: %q", p.Text, p.Output)
					}
				}

			case "shot css copy keeps raw declarations":
				/* 区分度:CSS 副本取样式表原始文本——Chrome 155 对含 var() 的
				   font 简写 cssText 序列化产出空分声明(font-size: ; 等),SVG
				   重放丢字体、行高退回正文致缺尾。三条路径逐一取证:<style>
				   原文、同源 <link> 同步 XHR 原文(带 should-not-appear 负证:
				   若误走 CSSOM 兜底,该 CSSOM 规则会出现在产物中)、跨域 CSSOM
				   兜底;产物不得出现任何空分声明形态。 */
				if len(r.Probes) != 1 || r.Probes[0].Probe != "allcss" {
					t.Fatalf("probes = %+v, want one allcss probe", r.Probes)
				}
				out := r.Probes[0].Output
				if !strings.Contains(out, `td.num{font:500 11.5px/1.3 var(--mono);font-variant-numeric:tabular-nums}`) {
					t.Errorf("allcss lost raw font declaration: %q", out)
				}
				if !strings.Contains(out, `.toolbar{position:sticky;top:10px}`) {
					t.Errorf("allcss missing same-origin link XHR text output: %q", out)
				}
				if strings.Contains(out, "should-not-appear") {
					t.Errorf("allcss took CSSOM fallback for a same-origin sheet (XHR text ignored): %q", out)
				}
				if !strings.Contains(out, `.tu-snapshot-root,.tu-snapshot-root{margin:0}`) {
					t.Errorf("allcss missing cross-origin CSSOM fallback rule output: %q", out)
				}
				for _, bad := range []string{"font-size: ;", "line-height: ;", "font-family: ;"} {
					if strings.Contains(out, bad) {
						t.Errorf("allcss contains empty serialized declaration %q: %q", bad, out)
					}
				}

			case "shot css fetch failure rejects raw stylesheet":
				if len(r.Probes) != 1 || !strings.Contains(r.Probes[0].Output, "样式表读取失败") {
					t.Errorf("raw stylesheet failure = %+v", r.Probes)
				}

			case "shot tiers cover degradation":
				/* 区分度:常规页面 2x→1x;超长页面追加整图等比缩放档;
				   小页面 dpr=1 时单档。 */
				wantTiers := []string{`[2,1]`, `[2,1,0.819]`, `[1]`}
				if len(r.Probes) != len(wantTiers) {
					t.Fatalf("probes = %+v, want %d tiers probes", r.Probes, len(wantTiers))
				}
				for i, w := range wantTiers {
					p := r.Probes[i]
					if p.Probe != "tiers" || p.Output != w {
						t.Errorf("tiers(%s) = %s, want %s", p.Text, p.Output, w)
					}
				}

			case "shot overlays clear before share":
				if len(r.Probes) != 2 || r.Probes[0].UnitHidden != "false" || r.Probes[1].UnitHidden != "true" {
					t.Errorf("collapse probes = %+v, want open then collapsed", r.Probes)
				}

			case "shot pipeline copies generated PNG promise", "shot draw failure falls back to next tier", "shot canvas follows supplied SVG dimensions":
				for _, p := range r.Probes {
					if p.Probe != "pipelineResult" || p.Output != "ok" {
						t.Errorf("pipeline result = %+v", p)
					}
				}
				if sc.Name == "shot pipeline copies generated PNG promise" {
					if len(r.Probes) != 2 || len(r.ClipboardBlobs) != 2 {
						t.Errorf("two captures = %+v / %+v", r.Probes, r.ClipboardBlobs)
					}
					if len(r.ShotEvents) < 4 || r.ShotEvents[0] != "image.src" || r.ShotEvents[1] != "image.onload" || r.ShotEvents[3] != "clipboard.write:promise" {
						t.Errorf("pipeline order = %v", r.ShotEvents)
					}
				} else if sc.Name == "shot draw failure falls back to next tier" {
					if len(r.Probes) != 1 || len(r.CanvasDims) != 2 || r.CanvasDims[0].Width != 1600 || r.CanvasDims[0].Height != 3804 || r.CanvasDims[1].Width != 800 || r.CanvasDims[1].Height != 1902 {
						t.Errorf("fallback dimensions = %+v", r.CanvasDims)
					}
				} else {
					if len(r.Probes) != 1 || len(r.CanvasDims) != 1 || r.CanvasDims[0].Width != 1600 || r.CanvasDims[0].Height != 4800 {
						t.Errorf("SVG dimension chain = %+v", r.CanvasDims)
					}
				}

			case "shot all tiers fail rejects export", "shot clipboard rejection propagates error":
				if len(r.Probes) != 1 || r.Probes[0].Output == "ok" {
					t.Fatalf("expected pipeline rejection, got %+v", r.Probes)
				}
				if sc.Name == "shot all tiers fail rejects export" {
					if !strings.Contains(r.Probes[0].Output, "画布导出失败") || len(r.CanvasDims) == 0 || len(r.ClipboardBlobs) != 0 {
						t.Errorf("canvas rejection = %+v / %+v / %+v", r.Probes, r.CanvasDims, r.ClipboardBlobs)
					}
				} else if !strings.Contains(r.Probes[0].Output, "stub clipboard denied") || len(r.ClipboardBlobs) != 1 {
					t.Errorf("clipboard rejection = %+v / %+v", r.Probes, r.ClipboardBlobs)
				}

			case "shot clears donut highlight before capture":
				if len(r.Probes) != 3 || r.Probes[1].Probe != "donut" || r.Probes[2].Probe != "donut" {
					t.Fatalf("donut probes = %+v", r.Probes)
				}
				hv, after := r.Probes[1].Groups[0], r.Probes[2].Groups[0]
				if hv.HasHl != "true" || hv.HlSegs != 1 || hv.OnLegend != 1 {
					t.Errorf("initial highlight = %+v", hv)
				}
				if after.HasHl != "false" || after.HlSegs != 0 || after.OnLegend != 0 || after.CenterB == "" || after.CenterS == "" || after.CenterS == hv.CenterS {
					t.Errorf("cleared highlight = %+v", after)
				}

			case "refresh interval selects and save round trip":
				/* 区分度:GET 草稿 20/90 渲染为「20 预设选中 + watch 其他…
				   (90 可见)」;下拉只改草稿,保存把 refresh 两值写进 PUT。 */
				if len(r.StepStates) != 3 {
					t.Fatalf("step states = %d, want 3", len(r.StepStates))
				}
				st := r.StepStates
				/* GET 草稿 20/90 的初始渲染:dashboard 命中 20 预设、watch 落「其他…」并回填 90 */
				if st[0].DashSelect != "20" {
					t.Errorf("dashboard select after load = %q, want preset 20", st[0].DashSelect)
				}
				if st[0].WatchSelect != "custom" || st[0].WatchCustom != "90" {
					t.Errorf("watch select after load = %s/%s, want custom 90", st[0].WatchSelect, st[0].WatchCustom)
				}
				puts := putCalls(r)
				if len(puts) != 1 || puts[0].Body == nil {
					t.Fatalf("config PUTs = %d, want 1", len(puts))
				}
				var body struct {
					Config struct {
						Refresh struct {
							DashboardInterval int `json:"dashboard_interval"`
							WatchInterval     int `json:"watch_interval"`
						} `json:"refresh"`
					} `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[0].Body), &body); err != nil {
					t.Fatalf("decode PUT: %v", err)
				}
				if body.Config.Refresh.DashboardInterval != 20 || body.Config.Refresh.WatchInterval != 60 {
					t.Errorf("PUT refresh = %+v, want dashboard 20 kept + watch changed to 60", body.Config.Refresh)
				}
				/* 保存成功后以响应草稿重渲染:watch 落 60 预设、自定义输入隐藏 */
				if r.RefreshCfg.WatchSelect != "60" || !r.RefreshCfg.WatchCustomHidden {
					t.Errorf("after save = %+v, want watch preset 60 with custom hidden", r.RefreshCfg)
				}

			case "unrelated save keeps implicit refresh unwritten":
				/* 区分度:旧配置无 [refresh] 段(GET 原值 0/0),用户只改日志——
				   下拉按有效值显示 30 预设但草稿保持 0,PUT 必须回传 0/0(键值
				   为 0,服务端零值段整体省略不落盘);若 normalizeDraft 把 0
				   映射成 30 再回传,旧配置的无关保存就会固化显式 30/30。 */
				if len(r.StepStates) < 2 {
					t.Fatalf("step states = %d, want >= 2", len(r.StepStates))
				}
				if st := r.StepStates[0]; st.DashSelect != "30" || st.WatchSelect != "30" {
					t.Errorf("implicit default should render as the 30 preset, got %+v", st)
				}
				puts := putCalls(r)
				if len(puts) != 1 || puts[0].Body == nil {
					t.Fatalf("config PUTs = %d, want 1", len(puts))
				}
				var body struct {
					Config struct {
						Refresh struct {
							DashboardInterval int `json:"dashboard_interval"`
							WatchInterval     int `json:"watch_interval"`
						} `json:"refresh"`
					} `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[0].Body), &body); err != nil {
					t.Fatalf("decode PUT: %v", err)
				}
				if body.Config.Refresh.DashboardInterval != 0 || body.Config.Refresh.WatchInterval != 0 {
					t.Errorf("PUT refresh = %+v, want 0/0 (user-layer raw values, no default solidification)", body.Config.Refresh)
				}
				/* 无关保存的脏计数只含被编辑项(0/0 与 saved 0/0 同值不计脏):
				   编辑后为「1 项修改」,保存成功后回到「已保存」。 */
				if st := r.StepStates[1]; !strings.Contains(st.DirtyPill, "1") {
					t.Errorf("dirty pill after edit = %q, want exactly the edited max_days change", st.DirtyPill)
				}
				if r.DirtyPill.Text != "已保存" {
					t.Errorf("dirty pill after save = %q, want 已保存", r.DirtyPill.Text)
				}

			case "restore defaults sets refresh drafts to 30":
				/* 区分度:服务端全默认草稿的 refresh 恒为 30/30——重置确认后
				   两个下拉都落在 30 预设;载入默认不落盘(PUT 计数为 0)。 */
				if r.RefreshCfg.DashSelect != "30" || r.RefreshCfg.WatchSelect != "30" {
					t.Errorf("refresh selects after defaults = %+v, want both 30", r.RefreshCfg)
				}
				if n := countFetch(r, "PUT", "/api/config"); n != 0 {
					t.Errorf("config PUTs = %d, want 0 (defaults load must not save)", n)
				}

			case "history preset labels and single selection":
				/* 区分度:预设名称贯穿全页(刷新状态/会话小标题/日期入口全文),
				   且 11 个预设共享唯一选中——若 rangeName 数组缺新标识会渲染
				   undefined,若选中态只同步一行会双选。 */
				if got, want := r.SessionsSub, "昨日 · 10-27"; got != want {
					t.Errorf("sessions sub = %q, want %q", got, want)
				}
				if got, want := r.RangeCustom.Text, "2026-10-27"; got != want {
					t.Errorf("range custom text = %q, want %q", got, want)
				}
				if got, want := r.Refresh.Label, "已更新 · 昨日"; got != want {
					t.Errorf("refresh label = %q, want %q", got, want)
				}
				pressed := 0
				for _, b := range r.RangeSeg {
					wantPressed := b.V == "8"
					if (b.Pressed == "true") != wantPressed {
						t.Errorf("preset v=%s pressed=%q, want %v", b.V, b.Pressed, wantPressed)
					}
					if b.Pressed == "true" {
						pressed++
					}
				}
				if pressed != 1 || len(r.RangeSeg) != 11 {
					t.Errorf("range seg = %d buttons / %d pressed, want 11 buttons / exactly 1 pressed", len(r.RangeSeg), pressed)
				}

			case "history preset labels in english":
				/* 区分度:语言切换只换文案;英文标签沿用既定 Last week 形态,
				   日期入口保持完整 YYYY-MM-DD。 */
				if got, want := r.SessionsSub, "Last week · 10-19 ~ 10-25"; got != want {
					t.Errorf("sessions sub = %q, want %q", got, want)
				}
				if got, want := r.RangeCustom.Text, "2026-10-19 ~ 2026-10-25"; got != want {
					t.Errorf("range custom text = %q, want %q", got, want)
				}
				if got, want := r.Refresh.Label, "Updated · Last week"; got != want {
					t.Errorf("refresh label = %q, want %q", got, want)
				}

			case "history preset clears saved custom memory":
				/* 区分度:选任意预设(含历史预设)都必须清掉 tu-range 记忆——
				   若沿用旧 0~6 判定漏了新标识,reload 会错误恢复自定义区间。 */
				assertDashURLSequence(t, r, []string{
					"/api/dashboard?from=2026-08-01&to=2026-08-15",
					"/api/dashboard?from=2026-09-01&to=2026-09-30",
				})
				if _, kept := r.Session["tu-range"]; kept {
					t.Errorf("sessionStorage tu-range = %q, want removed after preset click", r.Session["tu-range"])
				}

			case "history preset advances across midnight":
				/* 区分度:相对区间在每次查询开始时按当时日期重算——23:30 选
				   昨日得 10-27,推进 3 小时后自动刷新落在 10-29,昨日推进为
				   10-28;若用固定毫秒倒推或缓存范围则第三条 URL 不变。 */
				assertDashURLSequence(t, r, []string{
					"/api/dashboard?from=2026-10-28&to=2026-10-28",
					"/api/dashboard?from=2026-10-27&to=2026-10-27",
					"/api/dashboard?from=2026-10-28&to=2026-10-28",
				})
				if got, want := r.Refresh.Label, "已更新 · 昨日"; got != want {
					t.Errorf("refresh label = %q, want %q", got, want)
				}

			case "rolling year keeps 365 days":
				/* 区分度:近 1 年保持含今天 365 天(偏移 364),不得被历史预设
				   改造波及为自然年口径。 */
				assertDashURLSequence(t, r, []string{
					"/api/dashboard?from=2026-10-28&to=2026-10-28",
					"/api/dashboard?from=2025-10-29&to=2026-10-28",
				})

			case "collection notice hidden when healthy":
				/* 区分度:正常采集不占位——若提示条无条件渲染,隐藏断言失败。 */
				if !r.CollectionNotice.Hidden {
					t.Errorf("健康采集不得显示提示条: %+v", r.CollectionNotice)
				}

			case "collection interruption shows and survives range switch":
				/* 区分度:守护进程中断是全局状态——切换统计区间不得清除提示;
				   若实现把提示绑定到单次区间查询或切换时重置,最终状态或中间态失败。 */
				if r.CollectionNotice.Hidden {
					t.Fatalf("中断提示不得因切换区间消失: %+v", r.CollectionNotice)
				}
				if !strings.Contains(r.CollectionNotice.Text, "采集已异常停止") ||
					!strings.Contains(r.CollectionNotice.Text, "Claude 目录监听失败") {
					t.Errorf("中断提示文案 = %q", r.CollectionNotice.Text)
				}
				// 发生时刻按本地可读格式展示（fixture 按本地时区构造）。
				if !strings.Contains(r.CollectionNotice.Text, "15:35") {
					t.Errorf("中断提示应包含发生时刻: %q", r.CollectionNotice.Text)
				}
				if r.CollectionNotice.Level != "warn" {
					t.Errorf("中断提示 level = %q, want warn", r.CollectionNotice.Level)
				}
				if len(r.StepStates) != 1 || r.StepStates[0].CollectionNoticeHidden {
					t.Errorf("切区间后的中间态也必须保留中断提示: %+v", r.StepStates)
				}
				// daemon-status 请求必须携带切换后的区间（与用量查询同源）。
				if got := daemonStatusURLs(r); len(got) != 2 ||
					got[0] != "/api/daemon-status?from=2026-11-11&to=2026-11-11" ||
					got[1] != "/api/daemon-status?from=2026-11-10&to=2026-11-10" {
					t.Errorf("daemon-status URLs = %v", got)
				}

			case "collection range errors shown when present":
				/* 区分度:区间存在未解决普通采集失败时显示提示并带来源名。 */
				if r.CollectionNotice.Hidden {
					t.Fatalf("有采集失败时提示条应可见: %+v", r.CollectionNotice)
				}
				if !strings.Contains(r.CollectionNotice.Text, "部分用量采集失败") ||
					!strings.Contains(r.CollectionNotice.Text, "Claude") {
					t.Errorf("普通失败提示文案（来源应为展示名）= %q", r.CollectionNotice.Text)
				}

			case "collection range errors clear after range switch":
				/* 区分度:普通采集失败提示随所选区间更新——切到无失败区间后隐藏。 */
				if !r.CollectionNotice.Hidden {
					t.Errorf("区间无失败记录后提示应隐藏: %+v", r.CollectionNotice)
				}

			case "collection status unreachable degrades independently":
				/* 区分度:采集状态接口失败只降级提示条,用量查询仍成功渲染。 */
				if r.CollectionNotice.Hidden {
					t.Fatalf("状态不可读时应显示降级提示: %+v", r.CollectionNotice)
				}
				if !strings.Contains(r.CollectionNotice.Text, "暂时无法确认采集状态") {
					t.Errorf("降级提示文案 = %q", r.CollectionNotice.Text)
				}
				if !strings.Contains(r.KpisHTML, "kpi") {
					t.Errorf("采集状态失败不得影响用量查询渲染: kpis=%q", r.KpisHTML)
				}

			case "collection catch-up pending notice":
				/* 区分度:补采中显示对应文案（低强调，不按故障色）。 */
				if r.CollectionNotice.Hidden || !strings.Contains(r.CollectionNotice.Text, "正在补采") {
					t.Errorf("补采中提示 = %+v", r.CollectionNotice)
				}
				if r.CollectionNotice.Level == "warn" {
					t.Errorf("补采中不应使用故障色: %+v", r.CollectionNotice)
				}

			case "collection catch-up failed notice":
				/* 区分度:补采失败文案与 warn 级（与"正在补采"不可同文）。 */
				if r.CollectionNotice.Hidden || !strings.Contains(r.CollectionNotice.Text, "部分用量未补齐") {
					t.Errorf("补采失败提示 = %+v", r.CollectionNotice)
				}
				if r.CollectionNotice.Level != "warn" {
					t.Errorf("补采失败应使用 warn 级: %+v", r.CollectionNotice)
				}

			case "collection stopped notice":
				/* 区分度:未运行低强调提示，不按故障色。 */
				if r.CollectionNotice.Hidden || !strings.Contains(r.CollectionNotice.Text, "采集未运行") {
					t.Errorf("未运行提示 = %+v", r.CollectionNotice)
				}
				if r.CollectionNotice.Level == "warn" {
					t.Errorf("未运行不应使用故障色: %+v", r.CollectionNotice)
				}

			case "collection state unknown notice":
				if r.CollectionNotice.Hidden || !strings.Contains(r.CollectionNotice.Text, "暂时无法确认采集状态") {
					t.Errorf("不可判定提示 = %+v", r.CollectionNotice)
				}

			case "collection interruption unknown kind notice":
				/* 区分度:原因未知按 kind 单独呈现——不显示时间/来源/后端双语摘要。 */
				if r.CollectionNotice.Hidden || !strings.Contains(r.CollectionNotice.Text, "退出原因未知") {
					t.Errorf("原因未知提示 = %+v", r.CollectionNotice)
				}
				if strings.Contains(r.CollectionNotice.Text, "目录监听失败") || strings.Contains(r.CollectionNotice.Text, "collection interrupted") {
					t.Errorf("原因未知不得透出错误摘要或双语片段: %q", r.CollectionNotice.Text)
				}

			case "collection previous interruption while running":
				/* 区分度:运行中上一代未结案中断提示（删除该分支则隐藏）。 */
				if r.CollectionNotice.Hidden || !strings.Contains(r.CollectionNotice.Text, "上次采集异常中断") {
					t.Errorf("运行中未结案中断提示 = %+v", r.CollectionNotice)
				}
				if !strings.Contains(r.CollectionNotice.Text, "Claude 目录监听失败") {
					t.Errorf("来源展示名 = %q", r.CollectionNotice.Text)
				}

			case "collection catch-up takes priority over previous interruption":
				/* 区分度:补采失败优先于上一代中断——显示"部分用量未补齐"而非中断提示。 */
				if r.CollectionNotice.Hidden || !strings.Contains(r.CollectionNotice.Text, "部分用量未补齐") {
					t.Errorf("补采失败应优先展示: %+v", r.CollectionNotice)
				}
				if strings.Contains(r.CollectionNotice.Text, "上次采集异常中断") {
					t.Errorf("补采状态不得被中断提示覆盖: %q", r.CollectionNotice.Text)
				}

			case "collection stale range errors cleared on switch":
				/* 区分度:切区间瞬间旧区间摘要必须清除（新状态响应尚未到达）；
				   不清除则中间态仍显示"部分用量采集失败 · 所选区间…"。 */
				if len(r.StepStates) < 1 || !r.StepStates[0].CollectionNoticeHidden {
					t.Errorf("切区间后应立即清除旧区间摘要: %+v", r.StepStates)
				}
				if !r.CollectionNotice.Hidden {
					t.Errorf("新区间无失败记录时提示应隐藏: %+v", r.CollectionNotice)
				}

			case "collection notice rebuilt on locale switch":
				/* 区分度:切换语言后提示条立即用新语言重建（删除 syncLocaleUI 的
				   renderCollectionNotice 调用则停留中文，断言失败）。 */
				if r.CollectionNotice.Hidden || !strings.Contains(r.CollectionNotice.Text, "Collection stopped unexpectedly") {
					t.Errorf("语言切换后提示条未重建: %+v", r.CollectionNotice)
				}

			case "collection stale response cannot overwrite newer status":
				/* 区分度:过期（seq 不匹配）的中断响应不得覆盖较新的健康状态。 */
				if !r.CollectionNotice.Hidden {
					t.Errorf("过期响应不得覆盖最新状态: %+v", r.CollectionNotice)
				}

			case "client default and mixed paths render distinctly":
				/* 区分度:未显式配置路径的 mimocode/antigravity/gemini 统一展示解析后的实际
				   采集地址(不再退化为 —),不加额外「默认」徽标;antigravity 3 条路径展示前 2 条
				   + … 并在 title 保留全部 3 条。 */
				html := r.ClientTableHTML
				if strings.Contains(html, ">—<") {
					t.Errorf("有 effective_paths 时不应再渲染 —:\n%s", html)
				}
				if strings.Contains(html, "ct-path-badge") || strings.Contains(html, "ct-path-more") {
					t.Errorf("不应渲染额外默认徽标或缩略省略号:\n%s", html)
				}
				for _, want := range []string{
					`<span class="ct-path-text">~/.claude/projects</span>`,
					`<span class="ct-path-text">~/my-codex</span>`,
					`<span class="ct-path-text">~/my-codex/sessions</span>`,
					`<span class="ct-path-text">~/.local/share/mimocode/mimocode.db</span>`,
					`<span class="ct-path-text">~/.gemini/antigravity</span>`,
					`<span class="ct-path-text">~/.gemini/antigravity-cli</span>`,
					`<span class="ct-path-text">~/.gemini/antigravity-ide</span>`,
					`<span class="ct-path-text">~/.gemini/tmp</span>`,
					`ide_dir = ~/.gemini/antigravity-ide`,
				} {
					if !strings.Contains(html, want) {
						t.Errorf("client-table 缺少预期片段 %q:\n%s", want, html)
					}
				}

			case "client mixed antigravity puts explicit path first":
				/* 区分度:空串显式键回退展示 effective_paths;无 effective_paths 且空 paths
				   兜底展示 —。 */
				html := r.ClientTableHTML
				wantEmptyFallback := `<span class="ct-path-text">~/.dsh/sessions</span>`
				if !strings.Contains(html, wantEmptyFallback) {
					t.Errorf("paths 值为空串时应回退展示 %q:\n%s", wantEmptyFallback, html)
				}
				if !strings.Contains(html, `<span class="ct-na">—</span>`) {
					t.Errorf("无 effective_paths 且 paths 为空时应兜底展示 —:\n%s", html)
				}

			case "client default path badges follow locale switch":
				/* 区分度:切换英文后路径展示保持原样、不产生脏状态与 PUT。 */
				html := r.ClientTableHTML
				if !strings.Contains(html, `db = ~/.local/share/mimocode/mimocode.db`) {
					t.Errorf("英文模式下路径 title 缺失:\n%s", html)
				}
				if r.CfgActionsDirty != "false" || countFetch(r, "PUT", "/api/config") != 0 {
					t.Errorf("切语言不应产生脏状态或 PUT: dirty=%q puts=%d", r.CfgActionsDirty, countFetch(r, "PUT", "/api/config"))
				}

			case "toggling default-path client keeps paths empty on put":
				/* 区分度:勾选启用未显式配置路径的 mimocode 后保存,PUT 请求体不得回传
				   effective_paths,且 mimocode/antigravity/gemini 的 paths 必须保持 {}。 */
				puts := putCalls(r)
				if len(puts) != 1 || puts[0].Body == nil {
					t.Fatalf("config PUTs = %d, want 1", len(puts))
				}
				var body struct {
					Config struct {
						Clients []map[string]json.RawMessage `json:"clients"`
					} `json:"config"`
				}
				if err := json.Unmarshal([]byte(*puts[0].Body), &body); err != nil {
					t.Fatalf("decode PUT body: %v", err)
				}
				var mimoEnabled bool
				for _, c := range body.Config.Clients {
					if _, leaked := c["effective_paths"]; leaked {
						t.Errorf("PUT clients 不得包含只读字段 effective_paths: %v", c)
					}
					var name string
					_ = json.Unmarshal(c["name"], &name)
					var paths map[string]string
					_ = json.Unmarshal(c["paths"], &paths)
					if name == "mimocode" {
						_ = json.Unmarshal(c["enabled"], &mimoEnabled)
						if len(paths) != 0 {
							t.Errorf("mimocode PUT paths 应为空 {}, 实际 %v", paths)
						}
					}
					if (name == "antigravity" || name == "gemini") && len(paths) != 0 {
						t.Errorf("%s PUT paths 应为空 {}, 实际 %v", name, paths)
					}
				}
				if !mimoEnabled {
					t.Errorf("PUT 请求应反映 mimocode.enabled=true")
				}
			}
		})
	}
}

// daemonStatusURLs 收集 GET /api/daemon-status 的完整 URL（按调用顺序），
// 用于断言请求携带与用量查询相同的区间。
func daemonStatusURLs(r appJSReport) []string {
	var out []string
	for _, c := range r.FetchCalls {
		if c.Method == "GET" && strings.HasPrefix(c.URL, "/api/daemon-status") {
			out = append(out, c.URL)
		}
	}
	return out
}
