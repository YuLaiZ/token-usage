// internal/analyzer/sqlite_poller_test.go
package analyzer

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
)

func TestGetSQLiteMtime_MainOnly(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	// 创建 .db 文件
	os.WriteFile(dbPath, []byte("test"), 0644)
	time.Sleep(20 * time.Millisecond) // 增加 sleep 确保 mtime 可区分

	mtime := GetSQLiteMtime(dbPath)
	if mtime == 0 {
		t.Error("expected non-zero mtime")
	}
}

func TestGetSQLiteMtime_WithWAL(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	walPath := dbPath + "-wal"

	// 创建 .db 文件
	os.WriteFile(dbPath, []byte("test"), 0644)
	time.Sleep(50 * time.Millisecond) // 增加 sleep 确保 mtime 可区分

	// 创建 .db-wal 文件（mtime 更晚）
	os.WriteFile(walPath, []byte("wal data"), 0644)

	mtime := GetSQLiteMtime(dbPath)
	walMtime := getFileMtime(walPath)

	if mtime < walMtime {
		t.Errorf("GetSQLiteMtime should return max(db, wal), got db=%d wal=%d", mtime, walMtime)
	}
}

func TestSQLitePoller_DetectsChange(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	// 创建初始文件
	os.WriteFile(dbPath, []byte("initial"), 0644)

	var triggered int32
	poller := NewSQLitePoller(
		dbPath,
		"test_client",
		collector.CollectRequest{Incremental: true},
		50*time.Millisecond, // 快速轮询用于测试
		func(client string, req collector.CollectRequest) {
			atomic.AddInt32(&triggered, 1)
		},
		nil, // logger
	)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	go poller.Run(ctx)

	// 等待初始轮询
	time.Sleep(80 * time.Millisecond)

	// 修改文件
	os.WriteFile(dbPath, []byte("updated"), 0644)

	// 等待检测到变化
	time.Sleep(150 * time.Millisecond)

	cancel()
	poller.Stop()

	if atomic.LoadInt32(&triggered) == 0 {
		t.Error("expected at least one trigger after file change")
	}
}

// TestSQLitePoller_DatabaseChangedLoggedAtDebug：变化触发是活跃 DB 每个 tick
// 必然发生的预期心跳，必须以 Debug 而非 Info 记录，避免默认 info 级别刷屏。
func TestSQLitePoller_DatabaseChangedLoggedAtDebug(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	os.WriteFile(dbPath, []byte("initial"), 0644)

	handler := &captureLogHandler{}
	requests := make(chan struct{}, 4)
	poller := NewSQLitePoller(
		dbPath,
		"test_client",
		collector.CollectRequest{Incremental: true},
		50*time.Millisecond,
		func(string, collector.CollectRequest) { requests <- struct{}{} },
		slog.New(handler),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	go poller.Run(ctx)
	time.Sleep(80 * time.Millisecond)

	os.WriteFile(dbPath, []byte("updated"), 0644)

	select {
	case <-requests:
	case <-time.After(800 * time.Millisecond):
		t.Fatal("timeout waiting for poller callback")
	}
	cancel()
	poller.Stop()

	if !handler.hasRecordAt(slog.LevelDebug, "database changed, triggering collection") {
		t.Errorf("database changed 必须以 Debug 记录: %v", handler.messages())
	}
	if handler.hasRecordAt(slog.LevelInfo, "database changed, triggering collection") {
		t.Errorf("database changed 不得以 Info 记录: %v", handler.messages())
	}
}

func TestSQLitePoller_StopTwice(t *testing.T) {
	poller := NewSQLitePoller("/tmp/test.db", "test", collector.CollectRequest{Incremental: true}, time.Second, func(string, collector.CollectRequest) {}, nil)

	// Stop 两次不应 panic
	poller.Stop()
	poller.Stop()
}

func TestGetSQLiteMtime_FileNotExist(t *testing.T) {
	// 不存在的文件应返回 0
	mtime := GetSQLiteMtime("/nonexistent/test.db")
	if mtime != 0 {
		t.Errorf("expected 0 for nonexistent file, got %d", mtime)
	}
}

func TestSQLitePoller_FileCreatedLater(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	// 初始不创建文件

	var triggered int32
	poller := NewSQLitePoller(
		dbPath,
		"test_client",
		collector.CollectRequest{Incremental: true},
		50*time.Millisecond,
		func(client string, req collector.CollectRequest) {
			atomic.AddInt32(&triggered, 1)
		},
		nil, // logger
	)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	go poller.Run(ctx)

	// 等待初始轮询（文件不存在，mtime=0）
	time.Sleep(80 * time.Millisecond)

	// 后续创建文件
	os.WriteFile(dbPath, []byte("created"), 0644)

	// 等待检测到变化
	time.Sleep(150 * time.Millisecond)

	cancel()
	poller.Stop()

	if atomic.LoadInt32(&triggered) == 0 {
		t.Error("expected trigger after file created")
	}
}

// TestSQLitePoller_PassesIncrementalRequest 行为：SQLite client poller 检测到 mtime 变化后，
// 应原样回调构造期传入的 request（Incremental=true, Source=""），不再将 mtime 转日期。
func TestSQLitePoller_PassesIncrementalRequest(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	os.WriteFile(dbPath, []byte("initial"), 0644)

	type capturedReq struct {
		client string
		req    collector.CollectRequest
	}
	requests := make(chan capturedReq, 4)
	poller := NewSQLitePoller(
		dbPath,
		"zcode",
		collector.CollectRequest{Incremental: true},
		50*time.Millisecond,
		func(client string, req collector.CollectRequest) {
			requests <- capturedReq{client: client, req: req}
		},
		nil,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	go poller.Run(ctx)
	time.Sleep(80 * time.Millisecond)

	os.WriteFile(dbPath, []byte("updated"), 0644)

	select {
	case got := <-requests:
		if got.client != "zcode" {
			t.Fatalf("client = %q, want zcode", got.client)
		}
		if !got.req.Incremental {
			t.Fatalf("Incremental = false, want true")
		}
		if got.req.Source != "" {
			t.Fatalf("Source = %q, want empty", got.req.Source)
		}
		if got.req.ChangedFile != "" {
			t.Fatalf("ChangedFile = %q, want empty", got.req.ChangedFile)
		}
		if len(got.req.Dates) != 0 {
			t.Fatalf("Dates = %v, want empty", got.req.Dates)
		}
	case <-time.After(800 * time.Millisecond):
		t.Fatal("timeout waiting for poller callback")
	}

	cancel()
	poller.Stop()
}

// TestSQLitePoller_PassesRouterRequest 行为：CC Switch router poller 检测到 mtime 变化后，
// 应原样回调构造期传入的 request（Source=router, Incremental=true）。
func TestSQLitePoller_PassesRouterRequest(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "cc-switch.db")
	os.WriteFile(dbPath, []byte("initial"), 0644)

	type capturedReq struct {
		client string
		req    collector.CollectRequest
	}
	requests := make(chan capturedReq, 4)
	poller := NewSQLitePoller(
		dbPath,
		"claude",
		collector.CollectRequest{Source: collector.CollectSourceRouter, Incremental: true},
		50*time.Millisecond,
		func(client string, req collector.CollectRequest) {
			requests <- capturedReq{client: client, req: req}
		},
		nil,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	go poller.Run(ctx)
	time.Sleep(80 * time.Millisecond)

	os.WriteFile(dbPath, []byte("updated"), 0644)

	select {
	case got := <-requests:
		if got.client != "claude" {
			t.Fatalf("client = %q, want claude", got.client)
		}
		if got.req.Source != collector.CollectSourceRouter {
			t.Fatalf("Source = %q, want %q", got.req.Source, collector.CollectSourceRouter)
		}
		if !got.req.Incremental {
			t.Fatalf("Incremental = false, want true")
		}
	case <-time.After(800 * time.Millisecond):
		t.Fatal("timeout waiting for router poller callback")
	}

	cancel()
	poller.Stop()
}

// waitForSubmits 轮询等待提交计数达到 want，超时后返回当前计数（由调用方断言）。
func waitForSubmits(t *testing.T, count *int32, want int32, timeout time.Duration) int32 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if atomic.LoadInt32(count) >= want {
			return atomic.LoadInt32(count)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return atomic.LoadInt32(count)
}

// writeSubdirStateDB 在 <stateDir>/sqlite/ 下创建一个状态库文件（普通文件即可，
// poller 指纹只看路径与元数据，不读库内容）。
func writeSubdirStateDB(t *testing.T, stateDir, name, content string) string {
	t.Helper()
	sqliteDir := filepath.Join(stateDir, "sqlite")
	if err := os.MkdirAll(sqliteDir, 0o755); err != nil {
		t.Fatalf("mkdir sqlite dir: %v", err)
	}
	dbPath := filepath.Join(sqliteDir, name)
	if err := os.WriteFile(dbPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return dbPath
}

// TestSQLiteStateDirPoller_SubdirDBWALChangeTriggersSubmit 行为：状态库只在
// sqlite/ 子目录时，其 -wal 的 mtime 变化必须让指纹变化并触发提交。
func TestSQLiteStateDirPoller_SubdirDBWALChangeTriggersSubmit(t *testing.T) {
	stateDir := t.TempDir()
	dbPath := writeSubdirStateDB(t, stateDir, "state_5.sqlite", "initial")
	walPath := dbPath + "-wal"
	if err := os.WriteFile(walPath, []byte("wal"), 0o644); err != nil {
		t.Fatalf("write wal: %v", err)
	}

	before, present, _ := getSQLiteStateDirFingerprint(stateDir)
	if !present {
		t.Fatal("expected subdir db to be present in fingerprint")
	}

	var submits int32
	poller := newSQLiteStateDirPoller(stateDir, "codex",
		collector.CollectRequest{Incremental: true}, 50*time.Millisecond,
		func(string, collector.CollectRequest) { atomic.AddInt32(&submits, 1) }, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go poller.Run(ctx)

	// 稳定期（数个 tick）无提交，同时确保初始指纹基线已建立。
	time.Sleep(150 * time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 0 {
		t.Fatalf("submits before wal change = %d, want 0", got)
	}

	// 仅推进 -wal 的 mtime，模拟 WAL 写入。
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(walPath, future, future); err != nil {
		t.Fatalf("chtimes wal: %v", err)
	}
	after, presentAfter, _ := getSQLiteStateDirFingerprint(stateDir)
	if !presentAfter {
		t.Fatal("expected subdir db still present after wal change")
	}
	if after == before {
		t.Fatal("fingerprint must change when subdir db -wal mtime changes")
	}

	if got := waitForSubmits(t, &submits, 1, 800*time.Millisecond); got < 1 {
		t.Fatalf("submits after wal change = %d, want at least 1", got)
	}

	cancel()
	poller.Stop()
}

// TestSQLiteStateDirFingerprint_ChangesWhenSubdirDBAdded 行为：子目录库新增
// 必须让状态目录指纹变化（与 sqlite/ 目录本身的新建区分开，锁定库文件自身
// 参与指纹）。
func TestSQLiteStateDirFingerprint_ChangesWhenSubdirDBAdded(t *testing.T) {
	stateDir := t.TempDir()
	rootDB := filepath.Join(stateDir, "state_1.sqlite")
	if err := os.WriteFile(rootDB, []byte("root"), 0o644); err != nil {
		t.Fatalf("write root db: %v", err)
	}

	before, present, _ := getSQLiteStateDirFingerprint(stateDir)
	if !present {
		t.Fatal("expected root db to be present in fingerprint")
	}

	sqliteDir := filepath.Join(stateDir, "sqlite")
	if err := os.MkdirAll(sqliteDir, 0o755); err != nil {
		t.Fatalf("mkdir sqlite dir: %v", err)
	}
	afterDirOnly, presentDir, _ := getSQLiteStateDirFingerprint(stateDir)
	if !presentDir {
		t.Fatal("expected dbs present after sqlite dir created")
	}
	if afterDirOnly == before {
		t.Fatal("fingerprint must change when sqlite dir is created")
	}

	writeSubdirStateDB(t, stateDir, "state_2.sqlite", "sub")
	afterSubDB, presentSub, _ := getSQLiteStateDirFingerprint(stateDir)
	if !presentSub {
		t.Fatal("expected dbs present after subdir db added")
	}
	if afterSubDB == afterDirOnly {
		t.Error("fingerprint must change when a subdir db file itself is added")
	}
}

// TestSQLiteStateDirPoller_SubmitsOnceWhenOnlyDBDisappearsAndReturns 行为：
// 移走唯一状态库后（集合从非空变为空）第一个变化 tick 提交恰一次，持续为空
// 不再提交；同名库放回后按指纹变化再次提交且不重复。
//
// 竞争规避：指纹对文件与父目录的 Stat 不原子，tick 若跨越 rename 会读到
// 「present=true 且目录 mtime 已变」的中间态，使移走先走变化提交、下一 tick
// 再走空集合提交（合计两次）。这里用 signalReady 同步初始指纹完成后立即
// rename（距首个 tick 尚有一个完整 interval），并把 interval 放大到 300ms，
// 使文件操作远离指纹窗口；放回紧随提交消费之后执行，同属安全期。
func TestSQLiteStateDirPoller_SubmitsOnceWhenOnlyDBDisappearsAndReturns(t *testing.T) {
	const pollInterval = 300 * time.Millisecond
	stateDir := t.TempDir()
	dbPath := writeSubdirStateDB(t, stateDir, "state_5.sqlite", "only")

	var submits int32
	poller := newSQLiteStateDirPoller(stateDir, "codex",
		collector.CollectRequest{Incremental: true}, pollInterval,
		func(string, collector.CollectRequest) { atomic.AddInt32(&submits, 1) }, nil)
	ready := make(chan struct{})
	poller.signalReady = func() { close(ready) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go poller.Run(ctx)

	// <-ready 即初始指纹（非空基线）已固定；此刻立即移走唯一库（改名到
	// 不匹配 state_*.sqlite 的名字），距首个 tick 尚有一个完整 interval，
	// 不会落入指纹窗口。集合稳定非空期间不凭空提交由「移走后恰一次」
	// 间接锁定：任何多余提交都会破坏该断言。
	<-ready
	removedPath := filepath.Join(stateDir, "removed_state_5.sqlite")
	if err := os.Rename(dbPath, removedPath); err != nil {
		t.Fatalf("rename db away: %v", err)
	}

	// 从非空变为空：提交恰一次。
	if got := waitForSubmits(t, &submits, 1, 2*pollInterval+400*time.Millisecond); got != 1 {
		t.Fatalf("submits after db removed = %d, want exactly 1", got)
	}
	// 持续为空：后续数个 tick 不再提交。
	time.Sleep(2*pollInterval + 100*time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 1 {
		t.Fatalf("submits while set stays empty = %d, want still 1", got)
	}

	// 同名库放回（rename 保留 mtime 与内容）：按指纹变化再次提交。放回与
	// tick 的任何交错，中间指纹要么等于空基线（""）要么等于最终指纹，
	// 提交次数确定恰一次；仍放在提交刚消费后的安全期执行以防御实现变化。
	if err := os.Rename(removedPath, dbPath); err != nil {
		t.Fatalf("rename db back: %v", err)
	}
	if got := waitForSubmits(t, &submits, 2, 2*pollInterval+400*time.Millisecond); got < 2 {
		t.Fatalf("submits after db restored = %d, want at least 2", got)
	}
	// 放回后的数个 tick：指纹稳定，不重复提交。
	time.Sleep(2*pollInterval + 100*time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 2 {
		t.Fatalf("submits after restored db stabilizes = %d, want still 2", got)
	}

	cancel()
	poller.Stop()
}

// TestSQLitePoller_SingleFileDisappearanceDoesNotSubmit 行为：精确路径的
// 普通 SQLite poller 在文件消失时只更新指纹基线、不提交（空集合提交仅限
// 状态目录发现型 poller）。
//
// 竞争规避：指纹对文件与父目录的 Stat 不原子，tick 若跨越 os.Remove 会读到
// 「present=true 且父目录 mtime 已变」的中间态并多提交一次。用 signalReady
// 同步初始指纹完成后立即删除（距首个 tick 尚有一个完整 interval），并把
// interval 放大到 300ms，使删除时刻远离指纹窗口；删除后等足数个 tick 再断言。
func TestSQLitePoller_SingleFileDisappearanceDoesNotSubmit(t *testing.T) {
	const pollInterval = 300 * time.Millisecond
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	if err := os.WriteFile(dbPath, []byte("initial"), 0o644); err != nil {
		t.Fatalf("write db: %v", err)
	}

	var submits int32
	poller := NewSQLitePoller(dbPath, "test_client",
		collector.CollectRequest{Incremental: true}, pollInterval,
		func(string, collector.CollectRequest) { atomic.AddInt32(&submits, 1) }, nil)
	ready := make(chan struct{})
	poller.signalReady = func() { close(ready) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go poller.Run(ctx)

	// <-ready 即初始指纹（文件 + 父目录 mtime）已固定；此刻立即删除文件，
	// 距首个 tick 尚有一个完整 interval，不会落入指纹窗口。
	<-ready
	if err := os.Remove(dbPath); err != nil {
		t.Fatalf("remove db: %v", err)
	}

	// 文件消失后的数个 tick（≥3 个 interval）：指纹只更新基线，不提交。
	time.Sleep(3*pollInterval + 100*time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 0 {
		t.Fatalf("submits after file removed = %d, want 0", got)
	}

	cancel()
	poller.Stop()
}

// TestSQLiteStateDirFingerprint_MissingStateDirNotPresent 行为：状态根目录
// 不存在时发现函数报错，指纹降级为不存在且不 panic；发现失败没有部分结果，
// 不算「不完整发现」，complete 为 true。
func TestSQLiteStateDirFingerprint_MissingStateDirNotPresent(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing_state_dir")
	fp, present, complete := getSQLiteStateDirFingerprint(missing)
	if present {
		t.Error("present = true for missing state dir, want false")
	}
	if fp != "" {
		t.Errorf("fingerprint = %q for missing state dir, want empty", fp)
	}
	if !complete {
		t.Error("complete = false for missing state dir, want true")
	}
}

// TestSQLiteStateDirPoller_SymlinkedRootDBTargetWALChangeTriggersSubmit 行为：
// 根目录库是指向 sqlite/ 子目录真实库的符号链接时，指纹必须取真实文件——
// 只改目标 -wal 的 mtime 也要让指纹变化并触发提交。按链接路径拼 -wal 会落到
// 根目录下不存在的文件，子目录候选又已按真实路径去重，这类更新对指纹不可见。
func TestSQLiteStateDirPoller_SymlinkedRootDBTargetWALChangeTriggersSubmit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows 创建符号链接需要特权")
	}
	stateDir := t.TempDir()
	subDB := writeSubdirStateDB(t, stateDir, "state_5.sqlite", "real")
	rootDB := filepath.Join(stateDir, "state_5.sqlite")
	if err := os.Symlink(subDB, rootDB); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	walPath := subDB + "-wal"
	if err := os.WriteFile(walPath, []byte("wal"), 0o644); err != nil {
		t.Fatalf("write wal: %v", err)
	}
	// 真实路径连祖先目录上的链接一起解析（macOS 的 TempDir 位于 /var 之下）。
	realWal, err := filepath.EvalSymlinks(walPath)
	if err != nil {
		t.Fatalf("resolve wal: %v", err)
	}

	before, present, _ := getSQLiteStateDirFingerprint(stateDir)
	if !present {
		t.Fatal("expected symlinked db to be present in fingerprint")
	}
	if !strings.Contains(before, realWal) {
		t.Fatalf("fingerprint must cover the symlink target's -wal %q, got %q", realWal, before)
	}

	var submits int32
	poller := newSQLiteStateDirPoller(stateDir, "codex",
		collector.CollectRequest{Incremental: true}, 50*time.Millisecond,
		func(string, collector.CollectRequest) { atomic.AddInt32(&submits, 1) }, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go poller.Run(ctx)

	// 稳定期（数个 tick）无提交，同时确保初始指纹基线已建立。
	time.Sleep(150 * time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 0 {
		t.Fatalf("submits before wal change = %d, want 0", got)
	}

	// 仅推进链接目标的 -wal，模拟 WAL 写入。
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(walPath, future, future); err != nil {
		t.Fatalf("chtimes wal: %v", err)
	}
	after, presentAfter, _ := getSQLiteStateDirFingerprint(stateDir)
	if !presentAfter {
		t.Fatal("expected db still present after target wal change")
	}
	if after == before {
		t.Fatal("fingerprint must change when the symlink target's -wal mtime changes")
	}

	if got := waitForSubmits(t, &submits, 1, 800*time.Millisecond); got < 1 {
		t.Fatalf("submits after target wal change = %d, want at least 1", got)
	}

	cancel()
	poller.Stop()
}

// TestSQLiteStateDirPoller_SubdirUnreadableFingerprintsRootOnlyThenSubmitsOnRecovery
// 行为：sqlite/ 子目录存在但无法枚举时，发现结果只含根目录库且不完整
// （complete 为 false），指纹带不完整前缀、仍 present（以实际 Stat 到的文件为
// 准）且不含子目录库；子目录恢复可读后指纹变化，提交恰一次。
func TestSQLiteStateDirPoller_SubdirUnreadableFingerprintsRootOnlyThenSubmitsOnRecovery(t *testing.T) {
	stateDir := t.TempDir()
	rootDB := filepath.Join(stateDir, "state_5.sqlite")
	if err := os.WriteFile(rootDB, []byte("root"), 0o644); err != nil {
		t.Fatalf("write root db: %v", err)
	}
	subDB := writeSubdirStateDB(t, stateDir, "state_6.sqlite", "sub")
	// 真实路径连祖先目录上的链接一起解析（macOS 的 TempDir 位于 /var 之下）。
	realRootDB, err := filepath.EvalSymlinks(rootDB)
	if err != nil {
		t.Fatalf("resolve root db: %v", err)
	}
	realSubDB, err := filepath.EvalSymlinks(subDB)
	if err != nil {
		t.Fatalf("resolve sub db: %v", err)
	}

	full, present, _ := getSQLiteStateDirFingerprint(stateDir)
	if !present || !strings.Contains(full, realSubDB) {
		t.Fatalf("readable layout must fingerprint both DBs, present=%v fp=%q", present, full)
	}

	// 注入不完整发现：只保留根目录层，并标记不完整（子目录不可枚举）。
	// 开关用原子值，poller goroutine 运行期切换无数据竞争。
	var unreadable atomic.Bool
	unreadable.Store(true)
	origDiscover := sqliteStateDBDiscover
	sqliteStateDBDiscover = func(dir string) (collector.StateDBDiscovery, error) {
		discovery, err := origDiscover(dir)
		if err != nil || !unreadable.Load() {
			return discovery, err
		}
		var roots []collector.StateDBInfo
		for _, db := range discovery.DBs {
			if filepath.Dir(db.Path) == filepath.Clean(dir) {
				roots = append(roots, db)
			}
		}
		return collector.StateDBDiscovery{DBs: roots, IncompleteErr: fs.ErrPermission}, nil
	}
	t.Cleanup(func() { sqliteStateDBDiscover = origDiscover })

	partial, presentPartial, completePartial := getSQLiteStateDirFingerprint(stateDir)
	if !presentPartial {
		t.Fatal("incomplete discovery with a root DB must still be present")
	}
	if completePartial {
		t.Fatal("incomplete discovery must report complete = false")
	}
	if partial == full {
		t.Fatal("fingerprint must differ while the subdir is unreadable")
	}
	if strings.Contains(partial, realSubDB) {
		t.Errorf("fingerprint must not cover the unreadable subdir DB: %q", partial)
	}
	if !strings.Contains(partial, realRootDB) {
		t.Errorf("fingerprint must cover the root DB: %q", partial)
	}

	var submits int32
	poller := newSQLiteStateDirPoller(stateDir, "codex",
		collector.CollectRequest{Incremental: true}, 50*time.Millisecond,
		func(string, collector.CollectRequest) { atomic.AddInt32(&submits, 1) }, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		poller.Run(ctx)
	}()

	// 子目录持续不可读：指纹稳定，不提交。
	time.Sleep(150 * time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 0 {
		t.Fatalf("submits while subdir stays unreadable = %d, want 0", got)
	}

	// 子目录恢复可读：指纹变化（集合重新含子目录库），提交恰一次。
	unreadable.Store(false)
	if got := waitForSubmits(t, &submits, 1, 800*time.Millisecond); got < 1 {
		t.Fatalf("submits after subdir becomes readable = %d, want at least 1", got)
	}
	time.Sleep(150 * time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 1 {
		t.Fatalf("submits after recovery stabilizes = %d, want exactly 1", got)
	}

	// 等 poller goroutine 退出后再结束测试：Cleanup 恢复发现钩子时不能再有
	// 并发读取。
	cancel()
	poller.Stop()
	<-done
}

// injectIncompleteDiscovery 用原子开关替换状态库发现函数：开关打开时返回不完整
// 发现——DBs 取 keep 对真实发现结果的筛选并带 IncompleteErr，关闭时透传真实
// 结果。开关用原子值，poller goroutine 运行期切换无数据竞争。调用方必须等
// poller goroutine 退出后再结束测试：Cleanup 恢复发现钩子时不能再有并发读取。
func injectIncompleteDiscovery(t *testing.T, keep func(collector.StateDBDiscovery) []collector.StateDBInfo) *atomic.Bool {
	t.Helper()
	incomplete := &atomic.Bool{}
	origDiscover := sqliteStateDBDiscover
	sqliteStateDBDiscover = func(dir string) (collector.StateDBDiscovery, error) {
		discovery, err := origDiscover(dir)
		if err != nil || !incomplete.Load() {
			return discovery, err
		}
		return collector.StateDBDiscovery{DBs: keep(discovery), IncompleteErr: fs.ErrPermission}, nil
	}
	t.Cleanup(func() { sqliteStateDBDiscover = origDiscover })
	return incomplete
}

// rootLayerDBs 从发现结果中筛出位于状态根目录直接子项的库，模拟「sqlite/ 子
// 目录无法枚举、只剩根目录层」的不完整发现。
func rootLayerDBs(stateDir string) func(collector.StateDBDiscovery) []collector.StateDBInfo {
	return func(discovery collector.StateDBDiscovery) []collector.StateDBInfo {
		var roots []collector.StateDBInfo
		for _, db := range discovery.DBs {
			if filepath.Dir(db.Path) == filepath.Clean(stateDir) {
				roots = append(roots, db)
			}
		}
		return roots
	}
}

// TestSQLiteStateDirPoller_IncompleteDiscoveryDoesNotConsumeEmptySetSubmit 行为：
// 唯一的状态库在 sqlite/ 子目录且该层暂时无法枚举时，发现结果为空且不完整——
// 这不是「确认集合为空」，poller 不得提交、也不得把集合标记为空。否则子目录在
// 库被移走之后才恢复可读时，完整空发现的指纹与上一轮相同，而「从非空变为空」
// 的那一次提交已被消耗，采集侧永远没有机会把已见库集合收敛为空，旧路径留在
// 集合里，同名库重现时早于游标的记录会被跳过补扫。
//
// 时序：初始指纹（非空基线）固定后打开不完整开关 → 数个 tick 提交必须为 0 →
// 移走库并关闭开关（完整空发现）→ 第一个 tick 提交恰一次，之后不再提交。
func TestSQLiteStateDirPoller_IncompleteDiscoveryDoesNotConsumeEmptySetSubmit(t *testing.T) {
	const pollInterval = 300 * time.Millisecond
	stateDir := t.TempDir()
	dbPath := writeSubdirStateDB(t, stateDir, "state_5.sqlite", "only")

	// 开关打开期间发现结果为空且不完整：子目录里的库看不见，但也不能确认没有。
	incomplete := injectIncompleteDiscovery(t, func(collector.StateDBDiscovery) []collector.StateDBInfo { return nil })

	var submits int32
	poller := newSQLiteStateDirPoller(stateDir, "codex",
		collector.CollectRequest{Incremental: true}, pollInterval,
		func(string, collector.CollectRequest) { atomic.AddInt32(&submits, 1) }, nil)
	ready := make(chan struct{})
	poller.signalReady = func() { close(ready) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		poller.Run(ctx)
	}()

	// <-ready 即初始指纹（非空基线）已固定；此刻打开不完整开关，距首个 tick
	// 尚有一个完整 interval。
	<-ready
	incomplete.Store(true)
	// 不完整发现持续数个 tick（≥3 个 interval）：集合是否为空无法确认，不提交。
	time.Sleep(3*pollInterval + 100*time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 0 {
		t.Fatalf("submits while discovery stays incomplete = %d, want 0", got)
	}

	// 库在子目录恢复可读前被移走；随后子目录恢复可读，发现完整且为空。开关
	// 关闭前后的 tick 看到的要么是不完整指纹、要么是空指纹，提交次数确定恰一次。
	if err := os.Rename(dbPath, filepath.Join(stateDir, "removed_state_5.sqlite")); err != nil {
		t.Fatalf("rename db away: %v", err)
	}
	incomplete.Store(false)
	if got := waitForSubmits(t, &submits, 1, 2*pollInterval+400*time.Millisecond); got != 1 {
		t.Fatalf("submits after discovery recovers to empty = %d, want exactly 1", got)
	}
	// 持续为空：后续数个 tick 不再提交。
	time.Sleep(2*pollInterval + 100*time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 1 {
		t.Fatalf("submits while set stays empty = %d, want still 1", got)
	}

	// 等 poller goroutine 退出后再结束测试：Cleanup 恢复发现钩子时不能再有
	// 并发读取。
	cancel()
	poller.Stop()
	<-done
}

// TestSQLiteStateDirPoller_IncompleteDiscoveryWithRootDBSubmitsOnceAndRecoverySubmitsAgain
// 行为：子目录层无法枚举但根目录层仍有库时，发现结果不完整却 present——指纹
// 与完整发现不同，变化触发提交恰一次（让采集侧跑一轮部分失败），持续不完整
// 指纹稳定不再提交；子目录恢复可读后指纹再次变化，再提交恰一次。
func TestSQLiteStateDirPoller_IncompleteDiscoveryWithRootDBSubmitsOnceAndRecoverySubmitsAgain(t *testing.T) {
	const pollInterval = 300 * time.Millisecond
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateDir, "state_5.sqlite"), []byte("root"), 0o644); err != nil {
		t.Fatalf("write root db: %v", err)
	}
	writeSubdirStateDB(t, stateDir, "state_6.sqlite", "sub")
	incomplete := injectIncompleteDiscovery(t, rootLayerDBs(stateDir))

	var submits int32
	poller := newSQLiteStateDirPoller(stateDir, "codex",
		collector.CollectRequest{Incremental: true}, pollInterval,
		func(string, collector.CollectRequest) { atomic.AddInt32(&submits, 1) }, nil)
	ready := make(chan struct{})
	poller.signalReady = func() { close(ready) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		poller.Run(ctx)
	}()

	// <-ready 即初始指纹（完整、两库）已固定；此刻打开不完整开关，距首个
	// tick 尚有一个完整 interval。
	<-ready
	incomplete.Store(true)
	// 子目录不可枚举：指纹变化且根目录库仍在，提交恰一次。
	if got := waitForSubmits(t, &submits, 1, 2*pollInterval+400*time.Millisecond); got != 1 {
		t.Fatalf("submits after discovery becomes incomplete = %d, want exactly 1", got)
	}
	// 持续不完整：后续数个 tick 指纹稳定，不再提交。
	time.Sleep(3*pollInterval + 100*time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 1 {
		t.Fatalf("submits while discovery stays incomplete = %d, want still 1", got)
	}

	// 子目录恢复可读：发现重新完整（两库），指纹变化，再提交恰一次。
	incomplete.Store(false)
	if got := waitForSubmits(t, &submits, 2, 2*pollInterval+400*time.Millisecond); got != 2 {
		t.Fatalf("submits after discovery recovers = %d, want exactly 2", got)
	}
	time.Sleep(2*pollInterval + 100*time.Millisecond)
	if got := atomic.LoadInt32(&submits); got != 2 {
		t.Fatalf("submits after recovery stabilizes = %d, want still 2", got)
	}

	// 等 poller goroutine 退出后再结束测试：Cleanup 恢复发现钩子时不能再有
	// 并发读取。
	cancel()
	poller.Stop()
	<-done
}
