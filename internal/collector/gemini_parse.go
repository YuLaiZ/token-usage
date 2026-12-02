package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/YuLaiZ/token-usage/internal/model"
	"github.com/YuLaiZ/token-usage/internal/ui"
)

type geminiMetadata struct {
	SessionID   string   `json:"sessionId"`
	ProjectHash string   `json:"projectHash"`
	StartTime   string   `json:"startTime"`
	LastUpdated string   `json:"lastUpdated"`
	Summary     string   `json:"summary"`
	Directories []string `json:"directories"`
	Kind        string   `json:"kind"`
}

type geminiMessageRecord struct {
	ID        string           `json:"id"`
	Type      string           `json:"type"`
	Timestamp string           `json:"timestamp"`
	Model     string           `json:"model"`
	Content   json.RawMessage  `json:"content"`
	Tokens    map[string]int64 `json:"tokens"`
}

type geminiConversationRecord struct {
	geminiMetadata
	Messages []geminiMessageRecord `json:"messages"`
}

type geminiUsage struct {
	id      string
	ts      time.Time
	message model.Message
}

type geminiConversation struct {
	geminiMetadata
	firstPrompt string
	lastModel   string
	messages    []geminiUsage
	positions   map[string]int
	recordCount int
}

func (c *geminiConversation) addMessage(record geminiMessageRecord, legacy bool) {
	index := c.recordCount
	c.recordCount++
	if record.Type == "user" && c.firstPrompt == "" {
		c.firstPrompt = geminiPrompt(record.Content)
	}

	message := geminiTokenUsage(record.Tokens)
	if record.Type != "gemini" && (!legacy || message.TotalTokens == 0) {
		return
	}
	if name := strings.TrimSpace(record.Model); name != "" {
		c.lastModel = name
	}
	message.Model = c.lastModel
	if message.Model == "" {
		message.Model = "unknown"
	}

	id := record.ID
	if id == "" {
		id = fmt.Sprintf("idx:%d", index)
	}
	usage := geminiUsage{id: id, ts: geminiTime(record.Timestamp), message: message}
	if position, exists := c.positions[id]; exists {
		c.messages[position] = usage
	} else {
		c.positions[id] = len(c.messages)
		c.messages = append(c.messages, usage)
	}
}

func geminiTokenUsage(tokens map[string]int64) model.Message {
	count := func(keys ...string) int64 {
		for _, key := range keys {
			if value, ok := tokens[key]; ok {
				return max(value, 0)
			}
		}
		return 0
	}
	input := count("input", "prompt", "promptTokenCount", "input_tokens", "prompt_tokens")
	output := count("output", "candidates", "candidatesTokenCount", "output_tokens", "completion_tokens")
	cached := count("cached", "cached_tokens", "cachedContentTokenCount")
	thoughts := count("thoughts", "reasoning", "thoughts_tokens", "reasoning_tokens", "thoughtsTokenCount")
	tool := count("tool", "tool_tokens", "toolUsePromptTokenCount")
	reportedTotal := count("total", "total_tokens", "totalTokenCount")

	inclusiveTotal := input + output + thoughts + tool
	exclusiveTotal := inclusiveTotal + cached
	fresh := input
	if cached > 0 && ((reportedTotal > 0 && reportedTotal == inclusiveTotal && reportedTotal != exclusiveTotal) ||
		(reportedTotal == 0 && input >= cached)) {
		fresh = model.SubtractCache(input, cached, 0)
	}
	fresh += tool
	total := fresh + cached + output + thoughts
	if total == 0 {
		total = reportedTotal
	}
	return model.Message{
		InputTokens:      fresh + cached,
		FreshInputTokens: fresh,
		OutputTokens:     output,
		CacheReadTokens:  cached,
		ReasoningTokens:  thoughts,
		TotalTokens:      total,
	}
}

func geminiPrompt(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) != nil {
		var parts []json.RawMessage
		if json.Unmarshal(content, &parts) != nil {
			parts = []json.RawMessage{content}
		}
		var lines []string
		for _, raw := range parts {
			var part struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(raw, &part) != nil {
				_ = json.Unmarshal(raw, &part.Text)
			}
			if value := strings.TrimSpace(part.Text); value != "" {
				lines = append(lines, value)
			}
		}
		text = strings.Join(lines, " ")
	}
	text = strings.TrimSpace(text)
	const maxTitleRunes = 80
	n := 0
	for i := range text {
		if n == maxTitleRunes {
			return text[:i]
		}
		n++
	}
	return text
}

func geminiTime(value string) time.Time {
	ts, _ := time.Parse(time.RFC3339Nano, value)
	return ts
}

func (c *geminiConversation) applyLine(line []byte) error {
	var record struct {
		geminiMessageRecord
		geminiMetadata
		Set    json.RawMessage `json:"$set"`
		Patch  json.RawMessage `json:"$patch"`
		Rewind json.RawMessage `json:"$rewindTo"`
	}
	if err := json.Unmarshal(line, &record); err != nil {
		return err
	}
	switch {
	case record.Patch != nil || record.Rewind != nil:
		// 补丁只影响会话显示，撤回不取消原请求用量。
		return nil
	case record.Set != nil || record.SessionID != "":
		metadata := geminiConversationRecord{geminiMetadata: c.geminiMetadata}
		encoded := record.Set
		if encoded == nil {
			encoded = line
		}
		// metadata 含切片，复制后再解码，避免坏行改写既有 workspace。
		metadata.Directories = append([]string(nil), c.Directories...)
		if err := json.Unmarshal(encoded, &metadata); err != nil {
			return err
		}
		c.geminiMetadata = metadata.geminiMetadata
		for _, msg := range metadata.Messages {
			c.addMessage(msg, false)
		}
	case record.Type != "":
		c.addMessage(record.geminiMessageRecord, false)
	}
	return nil
}

func parseGeminiSession(ctx context.Context, path string, jsonl bool) (model.Session, []model.Message, FileScanStatus) {
	status := FileScanStatus{Path: path}
	file, err := os.Open(path)
	if err != nil {
		status.Err = err
		return model.Session{}, nil, status
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		status.Err = err
		return model.Session{}, nil, status
	}
	conversation := geminiConversation{positions: make(map[string]int)}
	if jsonl {
		iter := newJSONLLineIter(ctx, file, maxJSONLLineSize)
		for iter.Next() {
			if iter.Oversized() {
				status.OversizedLines++
				continue
			}
			if line := bytes.TrimSpace(iter.Line()); len(line) > 0 {
				if err := conversation.applyLine(line); err != nil {
					if status.BadLines == 0 {
						status.FirstBadLine, status.FirstBadErr = iter.LineNo(), err
					}
					status.BadLines++
				}
			}
		}
		status.Err = iter.Err()
		status.TrailingNewline = tailHasNewline(file, info.Size())
	} else {
		data, err := io.ReadAll(file)
		if err != nil {
			status.Err = err
			return model.Session{}, nil, status
		}
		data = bytes.TrimSpace(data)
		if len(data) == 0 || data[0] == '[' {
			status.TrailingNewline = true // 整文件 JSON 无尾行边界。
			return model.Session{}, nil, status
		}
		var record geminiConversationRecord
		if err = json.Unmarshal(data, &record); err != nil {
			status.Err = fmt.Errorf("%s: %w", ui.Bi("decode Gemini CLI session", "解析 Gemini CLI 会话"), err)
			return model.Session{}, nil, status
		}
		status.TrailingNewline = true
		conversation.geminiMetadata = record.geminiMetadata
		for _, msg := range record.Messages {
			conversation.addMessage(msg, true)
		}
	}
	if status.Err == nil {
		status.Err = ctx.Err()
	}
	if status.Err != nil || conversation.SessionID == "" {
		return model.Session{}, nil, status
	}
	session, messages := conversation.buildResult(info.ModTime())
	return session, messages, status
}

func (c *geminiConversation) buildResult(mtime time.Time) (model.Session, []model.Message) {
	session := model.Session{ID: c.SessionID, Client: model.ClientGeminiCLI, Title: strings.TrimSpace(c.Summary)}
	if session.Title == "" {
		session.Title = c.firstPrompt
	}
	if len(c.Directories) > 0 {
		session.Directory = strings.TrimSpace(c.Directories[0])
	}
	fallback := geminiTime(c.LastUpdated)
	if fallback.IsZero() {
		fallback = geminiTime(c.StartTime)
	}
	if fallback.IsZero() {
		fallback = mtime
	}
	var messages []model.Message
	for _, usage := range c.messages {
		message := usage.message
		if message.TotalTokens == 0 {
			continue
		}
		ts := usage.ts
		if ts.IsZero() {
			ts = fallback
		}
		message.ID = session.ID + ":" + usage.id
		message.SessionID = session.ID
		message.Client = session.Client
		message.Provider = "Google"
		message.TS = ts.UnixMilli()
		message.Date = ts.Local().Format(time.DateOnly)
		if len(messages) == 0 {
			session.FirstTS, session.LastTS = message.TS, message.TS
		} else {
			session.FirstTS = min(session.FirstTS, message.TS)
			session.LastTS = max(session.LastTS, message.TS)
		}
		messages = append(messages, message)
	}
	return session, messages
}
