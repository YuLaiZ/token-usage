package collector

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// agySTBuildWALSource 建一个 WAL 模式的源库（item 表 1 行），显式 checkpoint
// 截断后关闭；最后确认 -wal/-shm 已消失（驱动未清理时兜底删除），使主库
// 处于「全部页已合并、无附属文件」的可 immutable 读取状态。
func agySTBuildWALSource(t *testing.T, path string) {
	t.Helper()
	seed, err := sql.Open("sqlite", sqliteTestURI(t, path))
	if err != nil {
		t.Fatal(err)
	}
	seed.SetMaxOpenConns(1)
	if _, err := seed.Exec(`CREATE TABLE item(id INTEGER); INSERT INTO item(id) VALUES(1)`); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	var mode string
	if err := seed.QueryRow(`PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	if !strings.EqualFold(mode, "wal") {
		seed.Close()
		t.Fatalf("journal_mode 应为 wal，实际 %q", mode)
	}
	if _, err := seed.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		seed.Close()
		t.Fatalf("checkpoint 截断失败: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("清理 %s 失败: %v", suffix, err)
		}
	}
}

// agySTPlantDanglingShmSymlink 把 -shm 路径替换为指向不存在目标的软链：
// 只读打开 WAL 库时 SQLite 需要打开 -shm，对悬空软链 open 报 ENOENT，
// 即 SQLITE_CANTOPEN（结果码 14，实测本驱动稳定触发）。该形态不依赖目录
// 权限，root 下同样有效；而 -shm 预建为目录在本驱动下不会使只读打开
// 失败（驱动对打不开的 -shm 有自身回退），不能作为触发夹具。
func agySTPlantDanglingShmSymlink(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path + "-shm"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(path+"-shm-dangling-target", path+"-shm"); err != nil && !errors.Is(err, fs.ErrExist) {
		const windowsPrivilegeNotHeld = syscall.Errno(1314)
		if runtime.GOOS == "windows" && (errors.Is(err, windowsPrivilegeNotHeld) || errors.Is(err, fs.ErrPermission)) {
			t.Skipf("夹具需要创建 Windows 符号链接的权限: %v", err)
		}
		t.Fatal(err)
	}
}

// agySTPlantShmDir 预建 -shm 路径为空目录。仅用于说明性用例：实测本驱动
// 对该形态不做只读打开失败处理，见 TestAntigravitySQLiteOpenWithShmDirSucceedsDirectly。
func agySTPlantShmDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path+"-shm", 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		t.Fatal(err)
	}
}

// agySTPlantWalDir 把 -wal 路径替换为空目录：只读打开 WAL 库时 SQLite 需要
// 打开/创建 -wal，遇目录报 EISDIR → SQLITE_CANTOPEN（实测本驱动稳定触发
// 结果码 14）。目录在打开逻辑中由 IsDir 判定拒绝（目录大小因文件系统而异，
// 不能当作「空」）。
func agySTPlantWalDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path + "-wal"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+"-wal", 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		t.Fatal(err)
	}
}

// agySTCopyUncheckpointedWAL 在写连接关闭前复制主库与未合并的 WAL。
// 副本不带 -shm，且无需删除源库正在使用的文件。
func agySTCopyUncheckpointedWAL(t *testing.T, path string) {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source.db")
	holder, err := sql.Open("sqlite", sqliteTestURI(t, source))
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	holder.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA wal_autocheckpoint=0`,
		`CREATE TABLE t(x)`,
		`INSERT INTO t VALUES (1)`,
	} {
		if _, err := holder.Exec(stmt); err != nil {
			t.Fatalf("夹具执行 %q 失败: %v", stmt, err)
		}
	}
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(source + suffix)
		if err != nil || len(data) == 0 {
			t.Fatalf("夹具未生成有效的 %s 文件: %v", source+suffix, err)
		}
		if err := os.WriteFile(path+suffix, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// agySTCountItems 统计源库 item 表行数，验证打开的连接确实可查询。
func agySTCountItems(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM item`).Scan(&count); err != nil {
		t.Fatalf("查询源库失败: %v", err)
	}
	return count
}

// 探针性断言：对「-shm 是悬空软链」的 WAL 夹具，普通只读打开 + 主动探针
// 必须得到 SQLITE_CANTOPEN（结果码低 8 位为 14）；否则 immutable 回退的
// 触发前提不成立，后续用例全部失去意义。
func TestAntigravitySQLiteFixtureProbeReportsCantOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	agySTBuildWALSource(t, path)
	agySTPlantDanglingShmSymlink(t, path)

	ro, err := openSQLiteReadOnlyWithBusyTimeout(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	// 经 Scan 取结果：查询出错时 Row.Scan 原样返回该错误，且不滞留连接。
	var one int
	err = ro.QueryRow(`SELECT 1 FROM sqlite_master LIMIT 1`).Scan(&one)
	var serr *sqlite.Error
	if !errors.As(err, &serr) {
		t.Fatalf("夹具探针应返回 sqlite.Error，实际 err=%v (%T)", err, err)
	}
	if code := serr.Code() & 0xff; code != 14 {
		t.Fatalf("夹具探针结果码 = %d，期望 14 (SQLITE_CANTOPEN)；err=%v", code, err)
	}
}

// -shm 是悬空软链且 -wal 不存在：普通只读探针对该夹具必失败（上一用例已
// 证 CANTOPEN），打开仍能成功并读到已 checkpoint 的数据，只可能来自
// immutable 回退分支（-wal 两处检查均不存在 → 允许 immutable）。
func TestAntigravitySQLiteOpenFallsBackToImmutableWithoutWal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	agySTBuildWALSource(t, path)
	agySTPlantDanglingShmSymlink(t, path)

	ro, err := openAgySQLiteReadOnly(context.Background(), path, 0)
	if err != nil {
		t.Fatalf("无 -wal 时应经 immutable 回退成功，实际 err=%v", err)
	}
	defer ro.Close()
	if count := agySTCountItems(t, ro); count != 1 {
		t.Fatalf("immutable 连接应读到 checkpoint 后的数据，count=%d", count)
	}
}

// -shm 悬空软链 + 0 字节 -wal：同视为已全部 checkpoint，immutable 回退成功。
func TestAntigravitySQLiteOpenFallsBackToImmutableWithEmptyWal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	agySTBuildWALSource(t, path)
	agySTPlantDanglingShmSymlink(t, path)
	if err := os.WriteFile(path+"-wal", nil, 0o644); err != nil {
		t.Fatal(err)
	}

	ro, err := openAgySQLiteReadOnly(context.Background(), path, 0)
	if err != nil {
		t.Fatalf("0 字节 -wal 时应经 immutable 回退成功，实际 err=%v", err)
	}
	defer ro.Close()
	if count := agySTCountItems(t, ro); count != 1 {
		t.Fatalf("immutable 连接应读到 checkpoint 后的数据，count=%d", count)
	}
}

// 只有主库和非空 WAL 的副本仍应读到 WAL 中尚未合并的表和数据。
func TestAntigravitySQLiteOpenReadsNonEmptyWalWithoutShm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	agySTCopyUncheckpointedWAL(t, path)

	ro, err := openAgySQLiteReadOnly(context.Background(), path, 0)
	if err != nil {
		t.Fatalf("本驱动对该组合应直接打开成功，实际 err=%v", err)
	}
	defer ro.Close()
	var count int
	if err := ro.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&count); err != nil {
		t.Fatalf("查询 -wal 中未合并数据失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("未合并页应可完整读出，count=%d", count)
	}
}

// 库是软链时，仅检查字面 <db>-wal 会漏掉真实库旁的异常 -wal：link.db-wal
// 不存在而 real.db-wal 是目录。若只查字面路径会误判安全并经 immutable 回退
// 成功（该形态 immutable 打开实测可读）；返回 CANTOPEN 错误即证明沿
// EvalSymlinks 解析后的真实 -wal 检查生效。
func TestAntigravitySQLiteOpenRejectsUnreadableWalBehindSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建符号链接需要特权")
	}
	dir := t.TempDir()
	realPath := filepath.Join(dir, "real.db")
	agySTBuildWALSource(t, realPath)
	agySTPlantWalDir(t, realPath)
	linkPath := filepath.Join(dir, "link.db")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(linkPath + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("夹具前提失效：字面 link.db-wal 应不存在，err=%v", err)
	}

	ro, err := openAgySQLiteReadOnly(context.Background(), linkPath, 0)
	if err == nil {
		ro.Close()
		t.Fatal("软链指向的库旁 -wal 异常时应拒绝打开")
	}
	if ro != nil {
		t.Fatal("失败路径不得返回可用连接")
	}
	var serr *sqlite.Error
	if !errors.As(err, &serr) || serr.Code()&0xff != 14 {
		t.Fatalf("应原样返回探针的 CANTOPEN(14)，实际 err=%v", err)
	}
}

// -wal 路径为目录 → CANTOPEN 且目录形态由 IsDir 判定拒绝（目录大小因文件
// 系统而异，不能当作「空」进入 immutable 回退）。
func TestAntigravitySQLiteOpenRejectsWalDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	agySTBuildWALSource(t, path)
	agySTPlantWalDir(t, path)

	ro, err := openAgySQLiteReadOnly(context.Background(), path, 0)
	if err == nil {
		ro.Close()
		t.Fatal("-wal 路径异常时应拒绝打开")
	}
	if ro != nil {
		t.Fatal("失败路径不得返回可用连接")
	}
	if err.Error() == "" {
		t.Fatal("返回的错误信息不应为空")
	}
}

// 说明性用例：-shm 为空目录 + 无 -wal 的夹具在本驱动下不触发失败——驱动
// 对打不开的 -shm 有自身回退，只读探针直接成功。此处的成功来自正常打开
// 而非 immutable 回退，不能当作回退逻辑生效的证据（真实回退覆盖见上方
// 悬空软链用例）。
func TestAntigravitySQLiteOpenWithShmDirSucceedsDirectly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	agySTBuildWALSource(t, path)
	agySTPlantShmDir(t, path)

	ro, err := openAgySQLiteReadOnly(context.Background(), path, 0)
	if err != nil {
		t.Fatalf("-shm 目录占用时本驱动应直接打开成功，实际 err=%v", err)
	}
	defer ro.Close()
	if count := agySTCountItems(t, ro); count != 1 {
		t.Fatalf("应读到 checkpoint 后的数据，count=%d", count)
	}
}

// 正常库（无附属文件、有数据）→ 不经回退直接成功，可查询。
func TestAntigravitySQLiteOpensHealthyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "normal.db")
	createSQLiteTestSource(t, path, "DELETE")

	ro, err := openAgySQLiteReadOnly(context.Background(), path, time.Millisecond)
	if err != nil {
		t.Fatalf("正常库应直接打开成功，实际 err=%v", err)
	}
	defer ro.Close()
	if count := agySTCountItems(t, ro); count != 1 {
		t.Fatalf("正常库应可查询，count=%d", count)
	}
}

// 目标文件不存在 → 直接返回错误，不进入任何回退。
func TestAntigravitySQLiteOpenMissingFileFails(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.db")
	ro, err := openAgySQLiteReadOnly(context.Background(), missing, 0)
	if err == nil {
		ro.Close()
		t.Fatal("目标文件不存在时应返回 error")
	}
	if ro != nil {
		t.Fatal("失败路径不得返回可用连接")
	}
}

// ctx 已取消 → 返回 ctx 错误。
func TestAntigravitySQLiteOpenCanceledContextFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "normal.db")
	createSQLiteTestSource(t, path, "DELETE")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ro, err := openAgySQLiteReadOnly(ctx, path, 0)
	if err == nil {
		ro.Close()
		t.Fatal("ctx 已取消时应返回 error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled，实际 err=%v", err)
	}
}

// 探针必须经 Scan 取结果才会释放连接：Row.Err() 在查询成功时不关闭底层
// Rows，连接滞留在「使用中」，之后的 Close 也关不掉它——守护进程每个轮询
// 周期都会为每个数据根泄漏一个文件句柄。残留连接在回滚日志模式的库上还
// 持有共享锁，后续写入会立刻 database is locked；以此作为不依赖外部工具
// 的泄漏判据。
func TestAntigravitySQLiteProbeReleasesConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.db")
	createSQLiteTestSource(t, path, "DELETE")

	for i := 0; i < 3; i++ {
		ro, err := openAgySQLiteReadOnly(context.Background(), path, 0)
		if err != nil {
			t.Fatalf("第 %d 次只读打开失败: %v", i+1, err)
		}
		if count := agySTCountItems(t, ro); count != 1 {
			ro.Close()
			t.Fatalf("应读到 1 行，实际 %d", count)
		}
		ro.Close()
	}

	// 只读连接全部关闭后不得残留读锁：新写入必须立即成功。
	writer, err := sql.Open("sqlite", sqliteTestURI(t, path))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.Exec(`INSERT INTO item(id) VALUES(2)`); err != nil {
		t.Fatalf("只读连接关闭后仍残留读锁，写入被拒: %v", err)
	}
}
