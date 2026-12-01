package collector

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
)

// platformFileSnapshot 在测试包初始化时捕获 fsident 的平台原实现，探测始终
// 用它而不经包级 seam，结果不受个别用例注入的影响。
var platformFileSnapshot = fsident.SnapshotOfFile

// probeFileIdentity 用 snapshot 探测临时目录所在文件系统是否提供文件实体
// 标识（建一个临时文件取快照）。
func probeFileIdentity(snapshot func(path string) model.FileSnapshot) bool {
	dir, err := os.MkdirTemp("", "collector-ident-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "probe")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		return false
	}
	return fsident.Valid(snapshot(path))
}

// fileIdentityAvailable 报告当前平台的真实文件系统是否提供文件实体标识。
// 采集器缓存以它为准入条件：项目支持的平台（macOS / Windows 的可靠文件
// 系统）提供；其余平台（如 Linux）fsident 按设计恒不提供，缓存禁用、每次
// 全读。结果只探测一次。
var fileIdentityAvailable = sync.OnceValue(func() bool {
	return probeFileIdentity(platformFileSnapshot)
})

// requireFileIdentity 声明用例前提：采集器能拿到文件实体标识，缓存才会命中，
// "二次采集不重读 / 应重读"这类断言才有区分度。前提不成立时**不放宽断言**——
// 放宽后这些断言恒真，通过也不代表缓存行为被验证过——而是按平台处理：
// fsident 不提供标识的平台由 fallbackFileIdentity 注入标识，让缓存路径在 CI
// 与 Docker 验证平台上被真实执行；项目支持平台上的不可靠文件系统则 Skip
// 注明前提不成立。
func requireFileIdentity(t *testing.T) {
	t.Helper()
	if fileIdentityAvailable() {
		return
	}
	fallbackFileIdentity(t)
}
