package collector

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/YuLaiZ/token-usage/internal/ui"
)

type geminiSessionFile struct {
	path      string
	jsonl     bool
	directory string
}

// geminiPathInDir 与其他本地采集器一样，先解析软链接再校验读取范围。
func geminiPathInDir(root, path string, logger *slog.Logger) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(root, real); err != nil || !filepath.IsLocal(rel) {
		logger.Warn(ui.Bi("Gemini CLI path escapes its data directory", "Gemini CLI 路径越出数据目录"), "path", path, "target", real)
		return "", nil
	}
	return real, nil
}

func discoverGeminiSessions(root string, logger *slog.Logger) ([]geminiSessionFile, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	projects := loadGeminiProjects(filepath.Dir(root), logger)
	var files []geminiSessionFile
	var errs []error
	seen := make(map[string]bool)

	addFiles := func(dir string, entries []os.DirEntry, project string, legacy bool) {
		for _, entry := range entries {
			name := entry.Name()
			ext := filepath.Ext(name)
			if entry.IsDir() || name == "logs.json" || (ext != ".jsonl" && ext != ".json") ||
				(legacy && !strings.HasPrefix(name, "session-")) {
				continue
			}
			path, err := geminiPathInDir(root, filepath.Join(dir, name), logger)
			if err != nil {
				errs = append(errs, err)
			}
			if path == "" || seen[path] {
				continue
			}
			info, err := os.Stat(path)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					errs = append(errs, err)
				}
				continue
			}
			if !info.Mode().IsRegular() || filepath.Base(path) == "logs.json" {
				continue
			}
			seen[path] = true
			files = append(files, geminiSessionFile{path: path, jsonl: ext == ".jsonl", directory: project})
		}
	}

	addFiles(root, entries, "", true)
	for _, entry := range entries {
		if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		projDir, err := geminiPathInDir(root, filepath.Join(root, entry.Name()), logger)
		if err != nil {
			errs = append(errs, err)
		}
		if projDir == "" || projDir == root {
			continue
		}
		info, err := os.Stat(projDir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		if !info.IsDir() {
			continue
		}
		projEntries, err := os.ReadDir(projDir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		directory := projects[entry.Name()]
		if marker := strings.TrimSpace(string(readGeminiProjectFile(root, filepath.Join(projDir, ".project_root"), logger))); marker != "" {
			directory = marker
		}
		// 支持旧版项目目录直存，以及当前的 chats 子目录。
		addFiles(projDir, projEntries, directory, true)
		chats, err := geminiPathInDir(root, filepath.Join(projDir, "chats"), logger)
		if err != nil {
			errs = append(errs, err)
		}
		if chats == "" {
			continue
		}
		chatEntries, err := os.ReadDir(chats)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		addFiles(chats, chatEntries, directory, false)
	}
	return files, errors.Join(errs...)
}

// 项目元数据每轮单独读取，因此修改归属不会让会话文件失去缓存命中。
func readGeminiProjectFile(root, path string, logger *slog.Logger) []byte {
	real, err := geminiPathInDir(root, path, logger)
	if err != nil || real == "" {
		return nil
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(real)
	if err != nil {
		return nil
	}
	return data
}

func loadGeminiProjects(parent string, logger *slog.Logger) map[string]string {
	var index struct {
		Projects map[string]string `json:"projects"`
	}
	if json.Unmarshal(readGeminiProjectFile(parent, filepath.Join(parent, "projects.json"), logger), &index) != nil {
		return nil
	}
	bySlug := make(map[string]string, len(index.Projects))
	for path, slug := range index.Projects {
		if previous := bySlug[slug]; previous == "" || path < previous {
			bySlug[slug] = path
		}
	}
	return bySlug
}
