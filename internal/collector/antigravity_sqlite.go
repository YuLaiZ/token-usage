package collector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
)

// openAgySQLiteReadOnly 以只读方式打开伴生原生库，并立即执行
// `SELECT 1 FROM sqlite_master LIMIT 1` 主动探针（sql.Open 是惰性连接，
// 不探针就拿不到真实打开错误）。成功返回可直接查询的 *sql.DB。
//
// 探针失败且为 SQLITE_CANTOPEN（结果码低 8 位为 14）时，典型原因是 WAL
// 库的附属文件（-shm/-wal）无法创建或打开。此时只有确认 -wal 已无
// 未合并内容（不存在或 0 字节，即全部页已 checkpoint 进主库）才允许用
// immutable URI 重开：immutable 连接不加锁、不创建 -shm，只在 WAL 已全部
// checkpoint 时安全。-wal 检查同时覆盖字面路径 <db>-wal 与软链解析后的
// 真实库旁路径，防止只查其一漏掉未合并页；任一处非空或 stat 报异常即拒绝
// 回退，返回原错误。非 CANTOPEN 的失败、目标文件不存在、ctx 已取消一律
// 原样返回错误；所有失败路径都会关闭已打开的连接。
func openAgySQLiteReadOnly(ctx context.Context, path string, busy time.Duration) (*sql.DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 库文件本身不存在不属于「-shm 打不开」场景，不进入 immutable 回退。
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := openSQLiteReadOnlyWithBusyTimeout(path, busy)
	if err != nil {
		return nil, err
	}
	probe := func(d *sql.DB) error {
		// 必须经 Scan 取结果：Row.Err() 在查询成功时不关闭底层 Rows，连接
		// 滞留在「使用中」，之后的 db.Close() 也关不掉它——残留连接会一直
		// 占着文件句柄并持有读锁。
		var one int
		err := d.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master LIMIT 1`).Scan(&one)
		// 空库没有 schema 行：语句能执行即视为打开成功。
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	probeErr := probe(db)
	if probeErr == nil {
		return db, nil
	}

	var serr *sqlite.Error
	if !errors.As(probeErr, &serr) || serr.Code()&0xff != 14 {
		_ = db.Close()
		return nil, probeErr
	}

	// 字面路径与软链解析后的真实路径各查一次，两处都安全才允许 immutable。
	walCandidates := []string{path + "-wal"}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = db.Close()
		return nil, probeErr
	}
	if err == nil {
		walCandidates = append(walCandidates, resolved+"-wal")
	}
	for _, walPath := range walCandidates {
		info, err := os.Stat(walPath)
		switch {
		case err == nil && (info.Size() > 0 || info.IsDir()):
			// -wal 有内容：可能还有未 checkpoint 页，immutable 会静默漏读。
			// 目录形态同样拒绝：其 Size 因文件系统而异，不能当作「空」。
			_ = db.Close()
			return nil, probeErr
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			_ = db.Close()
			return nil, probeErr
		}
	}
	_ = db.Close()

	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, probeErr
	}
	query := url.Values{}
	query.Set("mode", "ro")
	query.Set("immutable", "1")
	query.Set("_pragma", fmt.Sprintf("busy_timeout(%d)", busy.Milliseconds()))
	immutable, err := sql.Open("sqlite", sqliteURI(absolute, query))
	if err != nil {
		return nil, probeErr
	}
	if err := probe(immutable); err != nil {
		_ = immutable.Close()
		return nil, probeErr
	}
	return immutable, nil
}
