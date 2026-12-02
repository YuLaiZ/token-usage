package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ResolveGeminiDataDir 对运行时配置和直接构造的采集器使用同一默认路径规则。
func ResolveGeminiDataDir(path, home, cliHome string) string {
	const defaultPath = "~/.gemini/tmp"
	if strings.HasPrefix(path, "~/") && home != "" {
		path = filepath.Join(home, filepath.FromSlash(path[2:]))
	}
	homeDefault := defaultPath
	if home != "" {
		homeDefault = filepath.Join(home, ".gemini", "tmp")
	}
	if path != "" && filepath.Clean(path) != filepath.Clean(defaultPath) && filepath.Clean(path) != homeDefault {
		return path
	}
	if cliHome == "" {
		return homeDefault
	}
	root := filepath.Join(cliHome, ".gemini", "tmp")
	if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
		fallback := filepath.Join(cliHome, "tmp")
		if info, err := os.Stat(fallback); err == nil && info.IsDir() {
			return fallback
		}
	}
	return root
}
