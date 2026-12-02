package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"

	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/fsident"
	"github.com/YuLaiZ/token-usage/internal/model"
	"github.com/YuLaiZ/token-usage/internal/ui"
)

// GeminiCollector 只读采集 Gemini CLI 的整文件 JSON 和追加式 JSONL 会话。
type GeminiCollector struct {
	cfg   *config.Config
	mu    sync.Mutex
	cache map[string]geminiCacheEntry
}

type geminiCacheEntry struct {
	jsonl    bool
	status   FileScanStatus
	session  model.Session
	messages []model.Message
}

func NewGeminiCollector(cfg *config.Config) *GeminiCollector {
	return &GeminiCollector{cfg: cfg, cache: make(map[string]geminiCacheEntry)}
}

func (c *GeminiCollector) Name() string { return "gemini" }

// SyncSources 返回空，Gemini CLI 通过文件指纹复用解析结果。
func (c *GeminiCollector) SyncSources() []string { return nil }

func (c *GeminiCollector) Collect(ctx context.Context, req CollectRequest, logger *slog.Logger) (CollectResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CollectResult{}, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	client, ok := c.cfg.ClientConfig(c.Name())
	if !ok {
		return CollectResult{}, nil
	}
	home, _ := os.UserHomeDir()
	root := config.ResolveGeminiDataDir(client.Paths["data_dir"], home, os.Getenv("GEMINI_CLI_HOME"))
	files, discoveryErr := discoverGeminiSessions(root, logger)
	// 迁移过程中若两种格式并存，同一请求以追加式文件中的版本为准。
	sort.SliceStable(files, func(i, j int) bool { return !files[i].jsonl && files[j].jsonl })
	var result CollectResult
	errs := []error{discoveryErr}
	sessions := make(map[string]int)
	messages := make(map[string]int)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return CollectResult{}, err
		}
		entry := c.readSession(ctx, file, logger)
		result.FileStatuses = append(result.FileStatuses, entry.status)
		if entry.status.Err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file.path, entry.status.Err))
			continue
		}
		if len(entry.messages) == 0 {
			continue
		}

		session := entry.session
		if file.directory != "" {
			session.Directory = file.directory
		}
		session.Project = projectBase(session.Directory)
		if index, exists := sessions[session.ID]; exists {
			previous := result.Sessions[index]
			session.FirstTS = min(session.FirstTS, previous.FirstTS)
			session.LastTS = max(session.LastTS, previous.LastTS)
			result.Sessions[index] = session
		} else {
			sessions[session.ID] = len(result.Sessions)
			result.Sessions = append(result.Sessions, session)
		}

		for _, message := range entry.messages {
			if index, exists := messages[message.ID]; exists {
				result.Messages[index] = message
			} else {
				messages[message.ID] = len(result.Messages)
				result.Messages = append(result.Messages, message)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return CollectResult{}, err
	}
	dates := make(map[string]bool, len(req.Dates))
	for _, date := range req.Dates {
		dates[date] = true
	}
	filtered := result.Messages[:0]
	for _, message := range result.Messages {
		if len(dates) != 0 && !dates[message.Date] {
			continue
		}
		session := result.Sessions[sessions[message.SessionID]]
		message.Directory, message.Project = session.Directory, session.Project
		filtered = append(filtered, message)
	}
	result.Messages = filtered
	result.PartialErr = errors.Join(errs...)
	return result, nil
}

func (c *GeminiCollector) readSession(ctx context.Context, file geminiSessionFile, logger *slog.Logger) geminiCacheEntry {
	before := fsident.SnapshotOfFile(file.path)
	c.mu.Lock()
	entry, ok := c.cache[file.path]
	c.mu.Unlock()
	if ok && fsident.Valid(before) && before == entry.status.After && file.jsonl == entry.jsonl {
		return entry
	}

	session, messages, status := parseGeminiSession(ctx, file.path, file.jsonl)
	status.Before = before
	status.After = fsident.SnapshotOfFile(file.path)
	if status.BadLines > 0 || status.OversizedLines > 0 {
		logger.Debug(ui.Bi("Skipped invalid Gemini CLI session lines", "已跳过 Gemini CLI 会话坏行"),
			"path", file.path, "count", status.BadLines, "oversized", status.OversizedLines,
			"first_line", status.FirstBadLine, "error", status.FirstBadErr)
	}
	entry = geminiCacheEntry{jsonl: file.jsonl, status: status, session: session, messages: messages}
	c.mu.Lock()
	defer c.mu.Unlock()
	if status.FullyParsed() && fsident.Valid(before) && before == status.After {
		c.cache[file.path] = entry
	} else {
		delete(c.cache, file.path)
	}
	return entry
}
