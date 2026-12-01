//go:build windows || darwin

package collector

import (
	"runtime"
	"testing"
)

// fallbackFileIdentity 在项目支持平台上，探测不到文件实体标识只可能是
// 临时目录位于不可靠文件系统（网络盘、FAT 类）——fsident 按设计不给标识，
// 标识由平台实现提供、不经测试注入。此时缓存行为断言前提不成立，Skip 注明，
// 不在无区分度的环境产生假信号。
func fallbackFileIdentity(t *testing.T) {
	t.Helper()
	t.Skipf("当前文件系统不提供文件实体标识（缓存按设计禁用），缓存行为断言前提不成立: GOOS=%s", runtime.GOOS)
}
