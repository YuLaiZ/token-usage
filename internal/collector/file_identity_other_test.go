//go:build !windows && !darwin

package collector

import (
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// fallbackFileIdentity 在 fsident 不提供文件实体标识的平台上（项目不支持
// Linux，跳过门与缓存按设计禁用）为用例注入测试快照：mtime / size 照常取自
// stat，标识取 dev:ino（与支持平台实现同形态，本地文件系统上该语义明确）。
// 注入后采集器的缓存路径被真实执行，命中与失效断言保持严格。用例结束恢复
// 包级 seam；collector 包测试串行执行，替换期间没有并发调用方。
func fallbackFileIdentity(t *testing.T) {
	t.Helper()
	orig := fsident.SnapshotOfFile
	fsident.SnapshotOfFile = func(path string) model.FileSnapshot {
		fi, err := os.Stat(path)
		if err != nil {
			return model.FileSnapshot{}
		}
		snap := model.FileSnapshot{MtimeNS: fi.ModTime().UnixNano(), Size: fi.Size()}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Ino != 0 {
			snap.Identity = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
		}
		return snap
	}
	t.Cleanup(func() { fsident.SnapshotOfFile = orig })
	if !probeFileIdentity(fsident.SnapshotOfFile) {
		t.Fatal("注入文件实体标识后探测仍不可用，缓存行为断言前提不成立")
	}
}
