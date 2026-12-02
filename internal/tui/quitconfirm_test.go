package tui

import (
	"errors"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/configapp"
)

// isQuitCmd 判断 tea.Cmd 是否会触发程序退出(返回 tea.QuitMsg)。
func isQuitCmd(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

// makeDirtyApp 构造一个 dirty 状态的 App(带 fakeApply),返回 App 与 fake。
func makeDirtyApp(t *testing.T, f *fakeApply) *App {
	t.Helper()
	draft := &config.Config{DataDir: "/x"}
	a := newApplyAppForTest(draft, []byte("rev-0"), f)
	a.display = cloneConfig(draft) // display 非空,避免 View 空 deref
	a.draft.DataDir = "/changed"
	if !a.dirty() {
		t.Fatal("setup: 应 dirty")
	}
	return a
}

// makeCleanApp 构造一个 clean 状态的 App(无 dirty,带 fakeApply)。
func makeCleanApp(t *testing.T, f *fakeApply) *App {
	t.Helper()
	draft := &config.Config{DataDir: "/x"}
	a := newApplyAppForTest(draft, []byte("rev-0"), f)
	a.display = cloneConfig(draft)
	if a.dirty() {
		t.Fatal("setup: 应 clean")
	}
	return a
}

// ---- 三个确认分支 ----

// 确认层选「放弃并退出」(d):直接 tea.Quit。
func TestQuitConfirm_DiscardQuits(t *testing.T) {
	f := &fakeApply{}
	a := makeDirtyApp(t, f)
	// dirty 状态 q 进入确认层
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if !a.confirmQuit {
		t.Fatal("dirty 按 q 应进入 confirmQuit")
	}
	if isQuitCmd(cmd) {
		t.Error("进入确认层不应立刻退出")
	}
	// 确认层选「放弃并退出」
	_, cmd = a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	if !isQuitCmd(cmd) {
		t.Error("放弃并退出应返回 tea.Quit")
	}
	if f.callCount() != 0 {
		t.Error("放弃退出不应触发保存")
	}
}

// 确认层选「保存并退出」(s):设 quitAfterSave=true 并启动保存,不立刻 Quit。
func TestQuitConfirm_SaveAndExitStartsSaveNoImmediateQuit(t *testing.T) {
	f := &fakeApply{results: []fakeApplyResult{{
		result: configapp.ApplyConfigResult{ConfigApplied: true, Saved: true, NewRevision: []byte("rev-1")},
	}}}
	a := makeDirtyApp(t, f)
	// ctrl+c dirty 进入确认层(验证 ctrl+c 不绕过)
	_, _ = a.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !a.confirmQuit {
		t.Fatal("dirty 按 ctrl+c 应进入 confirmQuit(不绕过)")
	}
	// 选「保存并退出」
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	if isQuitCmd(cmd) {
		t.Error("保存并退出不应立刻 Quit")
	}
	if !a.quitAfterSave {
		t.Error("保存并退出应设 quitAfterSave=true")
	}
	if !a.saving {
		t.Error("保存并退出应启动保存(saving=true)")
	}
	if f.callCount() != 1 {
		t.Errorf("保存并退出应调 ApplyConfig,实际 %d 次", f.callCount())
	}
	if a.confirmQuit {
		t.Error("启动保存后应退出确认层(confirmQuit=false)")
	}
}

// 确认层选「返回编辑」(esc/其他):清 confirmQuit,留编辑器,不退出不保存。
func TestQuitConfirm_BackToEditClearsConfirm(t *testing.T) {
	f := &fakeApply{}
	a := makeDirtyApp(t, f)
	a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if !a.confirmQuit {
		t.Fatal("setup: 应已进入 confirmQuit")
	}
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if isQuitCmd(cmd) {
		t.Error("返回编辑不应退出")
	}
	if a.confirmQuit {
		t.Error("返回编辑应清 confirmQuit")
	}
	if a.quitAfterSave {
		t.Error("返回编辑不应设 quitAfterSave")
	}
	if f.callCount() != 0 {
		t.Error("返回编辑不应触发保存")
	}
}

// 其他任意键(非 d/s/esc)也返回编辑。
func TestQuitConfirm_AnyOtherKeyBackToEdit(t *testing.T) {
	f := &fakeApply{}
	a := makeDirtyApp(t, f)
	a.confirmQuit = true
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if isQuitCmd(cmd) {
		t.Error("任意其他键应返回编辑不退出")
	}
	if a.confirmQuit {
		t.Error("任意其他键应清 confirmQuit")
	}
}

// ---- dirty 状态下 q/esc/ctrl+c 都进同一确认层 ----

// dirty 按 q 进入确认层。
func TestQuitConfirm_DirtyQEntersConfirm(t *testing.T) {
	f := &fakeApply{}
	a := makeDirtyApp(t, f)
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if !a.confirmQuit {
		t.Error("dirty 按 q 应进入 confirmQuit")
	}
	if isQuitCmd(cmd) {
		t.Error("dirty 按 q 不应直接退出")
	}
}

// dirty 按 esc 进入确认层。
func TestQuitConfirm_DirtyEscEntersConfirm(t *testing.T) {
	f := &fakeApply{}
	a := makeDirtyApp(t, f)
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if !a.confirmQuit {
		t.Error("dirty 按 esc 应进入 confirmQuit")
	}
	if isQuitCmd(cmd) {
		t.Error("dirty 按 esc 不应直接退出")
	}
}

// dirty 按 ctrl+c 进入确认层(不绕过)。
func TestQuitConfirm_DirtyCtrlCEntersConfirm(t *testing.T) {
	f := &fakeApply{}
	a := makeDirtyApp(t, f)
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !a.confirmQuit {
		t.Error("dirty 按 ctrl+c 应进入 confirmQuit")
	}
	if isQuitCmd(cmd) {
		t.Error("dirty 按 ctrl+c 不应直接退出(不绕过)")
	}
}

// ---- clean 状态正常退出 ----

// clean 状态 q/esc/ctrl+c 正常退出。
func TestQuitConfirm_CleanQuitImmediately(t *testing.T) {
	f := &fakeApply{}
	cases := []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("q")},
		{Type: tea.KeyEsc},
		{Type: tea.KeyCtrlC},
	}
	for i, km := range cases {
		a := makeCleanApp(t, f)
		_, cmd := a.Update(km)
		if !isQuitCmd(cmd) {
			t.Errorf("case %d: clean 状态应直接退出", i)
		}
		if a.confirmQuit {
			t.Errorf("case %d: clean 退出不应进入 confirmQuit", i)
		}
	}
}

// ---- save 成功后才退出 ----

// 保存并退出:ApplyConfig 成功(ConfigApplied=true, 无 PartialErrors)且 quitAfterSave=true → Quit。
func TestQuitConfirm_SaveSuccessThenQuit(t *testing.T) {
	f := &fakeApply{results: []fakeApplyResult{{
		result: configapp.ApplyConfigResult{
			ConfigApplied: true, Saved: true, NewRevision: []byte("rev-1"),
		},
	}}}
	a := makeDirtyApp(t, f)
	a.quitAfterSave = true
	cmd := a.save()
	sm := cmd().(saveMsg)
	_, quitCmd := a.Update(sm)
	if !isQuitCmd(quitCmd) {
		t.Error("保存成功且 quitAfterSave=true 应返回 tea.Quit")
	}
	if a.quitAfterSave {
		t.Error("成功退出后应清 quitAfterSave")
	}
}

// ---- save 失败不退出 ----

// 保存并退出:ApplyConfig 失败(ConfigApplied=false)且 quitAfterSave=true → 不 Quit,清 quitAfterSave,留编辑器。
func TestQuitConfirm_SaveFailureNoQuit(t *testing.T) {
	f := &fakeApply{results: []fakeApplyResult{{
		result: configapp.ApplyConfigResult{ConfigApplied: false},
		err:    errors.New("validation failed"),
	}}}
	a := makeDirtyApp(t, f)
	a.quitAfterSave = true
	cmd := a.save()
	sm := cmd().(saveMsg)
	_, quitCmd := a.Update(sm)
	if isQuitCmd(quitCmd) {
		t.Error("保存失败不应退出")
	}
	if a.quitAfterSave {
		t.Error("保存失败应清 quitAfterSave")
	}
	if !a.dirty() {
		t.Error("保存失败应留 dirty")
	}
	if !contains(a.statusMsg, "保存失败") {
		t.Errorf("保存失败应显示失败提示,实际 %q", a.statusMsg)
	}
}

// 保存并退出:ConfigApplied=true 但有 PartialErrors → 不 Quit(非干净成功),清 quitAfterSave,留编辑器。
func TestQuitConfirm_SavePartialErrorsNoQuit(t *testing.T) {
	f := &fakeApply{results: []fakeApplyResult{{
		result: configapp.ApplyConfigResult{
			ConfigApplied: true, Saved: true, NewRevision: []byte("rev-1"),
			PartialErrors: []error{errors.New("stale metadata cleanup failed")},
		},
	}}}
	a := makeDirtyApp(t, f)
	a.quitAfterSave = true
	cmd := a.save()
	sm := cmd().(saveMsg)
	_, quitCmd := a.Update(sm)
	if isQuitCmd(quitCmd) {
		t.Error("PartialErrors 不应退出(非干净成功)")
	}
	if a.quitAfterSave {
		t.Error("PartialErrors 应清 quitAfterSave")
	}
}

// ---- 保存中退出被阻止 ----

// saving=true 时退出键(q/esc/ctrl+c)给「保存进行中」,不退出不进确认层。
func TestQuitConfirm_SavingBlocksQuit(t *testing.T) {
	f := &fakeApply{}
	cases := []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("q")},
		{Type: tea.KeyEsc},
		{Type: tea.KeyCtrlC},
	}
	for i, km := range cases {
		a := makeDirtyApp(t, f)
		a.saving = true
		_, cmd := a.Update(km)
		if isQuitCmd(cmd) {
			t.Errorf("case %d: saving 中不应退出", i)
		}
		if a.confirmQuit {
			t.Errorf("case %d: saving 中不应进 confirmQuit", i)
		}
		if !contains(a.statusMsg, "保存进行中") {
			t.Errorf("case %d: saving 中应提示保存进行中,实际 %q", i, a.statusMsg)
		}
	}
}

// 确认层 saving 保护:已进确认层后 saving=true 时选「放弃并退出」(d) 仍不得退出。
func TestQuitConfirm_SavingBlocksDiscardInConfirm(t *testing.T) {
	f := &fakeApply{}
	a := makeDirtyApp(t, f)
	a.confirmQuit = true
	a.saving = true
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	if isQuitCmd(cmd) {
		t.Error("saving 中确认层放弃也不应退出")
	}
	if !contains(a.statusMsg, "保存进行中") {
		t.Errorf("saving 中应提示保存进行中,实际 %q", a.statusMsg)
	}
}

// ---- View 渲染 ----

// confirmQuit=true 时 View 显示三个选项。
func TestQuitConfirm_ViewShowsOptions(t *testing.T) {
	f := &fakeApply{}
	a := makeDirtyApp(t, f)
	a.confirmQuit = true
	view := a.View()
	if !contains(view, "放弃并退出") {
		t.Errorf("确认层应含「放弃并退出」,实际:\n%s", view)
	}
	if !contains(view, "保存并退出") {
		t.Errorf("确认层应含「保存并退出」,实际:\n%s", view)
	}
	if !contains(view, "返回编辑") {
		t.Errorf("确认层应含「返回编辑」,实际:\n%s", view)
	}
}

// v 进入 Query 父页后,主菜单 q 仍走 dirty 退出确认(键位不冲突回归)。
func TestQuitConfirm_VOpensQueryParent_QStillConfirmsWhenDirty(t *testing.T) {
	draft := &config.Config{DataDir: "/x"}
	a := newAppForTest(draft, draft, nil)
	m := a.stack[0].(*mainMenu)
	m.Update(queryTestKeyMsg("v"))
	if _, ok := a.stack[1].(*queryParentPage); !ok {
		t.Fatalf("v 应进入 Query 父页")
	}
	// 返回主菜单并制造 dirty 后按 q → 确认层。
	a.pop()
	draft.Daemon.PollInterval = 99
	m.Update(queryTestKeyMsg("q"))
	if !a.confirmQuit {
		t.Fatal("dirty 时 q 应进入退出确认层")
	}
}

// 详情页中直接按 Ctrl+C → s 保存并退出，应先提交当前详情页未按 Esc 的路径编辑。
func TestQuitConfirm_CtrlCInClientDetailCommitsBeforeSave(t *testing.T) {
	f := &fakeApply{
		results: []fakeApplyResult{{
			result: configapp.ApplyConfigResult{ConfigApplied: true, NewRevision: []byte("rev-1")},
		}},
	}
	draft := &config.Config{DataDir: "/x"}
	display := &config.Config{
		DataDir: "/x",
		Clients: map[string]config.Client{
			"antigravity": {Paths: map[string]string{
				"app_dir": "/default/app",
				"cli_dir": "/default/cli",
				"ide_dir": "/default/ide",
			}},
		},
	}
	a := newApplyAppForTest(draft, []byte("rev-0"), f)
	a.display = display
	list := newClientsPage(a)
	a.push(list)
	list.handleSpace() // 启用 antigravity
	detail := newClientDetailPage(a, "antigravity")
	a.push(detail)
	detail.fields[0].input.SetValue("/custom/app")

	// 未按 Esc，直接 Ctrl+C → 进确认层 → s 保存并退出。
	a.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !a.confirmQuit {
		t.Fatal("详情页修改后按 Ctrl+C 应进入确认层")
	}
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if cmd == nil {
		t.Fatal("按 s 应返回保存 Cmd")
	}
	msg := cmd()
	_, quitCmd := a.Update(msg)
	if !isQuitCmd(quitCmd) {
		t.Fatal("保存成功后应返回 tea.Quit")
	}
	if len(f.calls) != 1 {
		t.Fatalf("apply 应调用 1 次，got %d", len(f.calls))
	}
	got := f.calls[0].currentUser.Clients["antigravity"]
	if !got.Enabled || got.Paths["app_dir"] != "/custom/app" {
		t.Fatalf("保存的草稿应同时包含启用开关与刚填路径，got %+v", got)
	}
}

// 此前 clean 的草稿在详情页改了路径后直接按 Ctrl+C，应进入确认层；按 d 放弃退出不写盘。
func TestQuitConfirm_CtrlCInClientDetailDiscardDoesNotSave(t *testing.T) {
	f := &fakeApply{}
	draft := &config.Config{DataDir: "/x"}
	display := &config.Config{
		DataDir: "/x",
		Clients: map[string]config.Client{
			"gemini": {Paths: map[string]string{"data_dir": "/default/gemini"}},
		},
	}
	a := newApplyAppForTest(draft, []byte("rev-0"), f)
	a.display = display
	detail := newClientDetailPage(a, "gemini")
	a.push(detail)
	detail.fields[0].input.SetValue("/custom/gemini")

	a.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !a.confirmQuit {
		t.Fatal("详情页有未提交路径改动时按 Ctrl+C 应进入确认层")
	}
	_, quitCmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if !isQuitCmd(quitCmd) {
		t.Fatal("按 d 应返回 tea.Quit")
	}
	if len(f.calls) != 0 {
		t.Fatalf("放弃退出不应调用 apply，got %d", len(f.calls))
	}
}

// 编辑页存在非法输入时直接按 Ctrl+C：进确认层，按 s 拦截保存并留在编辑页，按 d 仍可放弃退出。
func TestQuitConfirm_CtrlCInDaemonPageInvalidInputBlocksSave(t *testing.T) {
	f := &fakeApply{}
	draft := &config.Config{DataDir: "/x"}
	a := newApplyAppForTest(draft, []byte("rev-0"), f)
	a.display = cloneConfig(draft)
	dp := newDaemonPage(a)
	a.push(dp)
	dp.input.SetValue("abc")

	a.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !a.confirmQuit {
		t.Fatal("非法输入时按 Ctrl+C 应进入确认层")
	}
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if cmd != nil {
		t.Fatal("校验失败时按 s 不应触发保存或退出")
	}
	if a.confirmQuit {
		t.Error("校验失败后应退出确认层回到编辑页")
	}
	if len(f.calls) != 0 {
		t.Fatalf("校验失败不应调用 apply，got %d", len(f.calls))
	}
	if a.statusMsg == "" {
		t.Error("校验失败应写入 statusMsg")
	}

	// 再次 Ctrl+C 后按 d 仍可放弃退出。
	a.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !a.confirmQuit {
		t.Fatal("再次按 Ctrl+C 应进入确认层")
	}
	_, quitCmd := a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if !isQuitCmd(quitCmd) {
		t.Fatal("非法输入场景按 d 仍应允许放弃退出")
	}
}

// 非基线客户端在详情页改路径 → Ctrl+C → Esc 返回编辑 → 清空路径 → 再按 Ctrl+C 应直接 clean 退出、不留假 dirty。
func TestQuitConfirm_CtrlCInClientDetailRevertRestoresClean(t *testing.T) {
	f := &fakeApply{}
	draft := &config.Config{DataDir: "/x"}
	display := &config.Config{
		DataDir: "/x",
		Clients: map[string]config.Client{
			"antigravity": {Paths: map[string]string{
				"app_dir": "/default/app",
				"cli_dir": "/default/cli",
				"ide_dir": "/default/ide",
			}},
		},
	}
	a := newApplyAppForTest(draft, []byte("rev-0"), f)
	a.display = display
	detail := newClientDetailPage(a, "antigravity")
	a.push(detail)
	detail.fields[0].input.SetValue("/custom/app")

	// 第一次 Ctrl+C 提交并进确认层，按 Esc 返回编辑。
	a.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !a.confirmQuit {
		t.Fatal("修改路径后按 Ctrl+C 应进入确认层")
	}
	a.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if a.confirmQuit {
		t.Fatal("按 Esc 应关闭确认层返回编辑")
	}

	// 清空路径还原为零值，再按 Ctrl+C 应恢复 clean 并直接退出。
	detail.fields[0].input.SetValue("")
	_, quitCmd := a.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if a.confirmQuit || !isQuitCmd(quitCmd) {
		t.Fatalf("还原为空后按 Ctrl+C 应直接 clean 退出，confirmQuit=%v quit=%v", a.confirmQuit, isQuitCmd(quitCmd))
	}
	if a.draft.Clients != nil || a.dirty() {
		t.Fatalf("还原后草稿应恢复 nil 且不 dirty，Clients=%+v dirty=%v", a.draft.Clients, a.dirty())
	}
}
