package collector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// agyMetaOutsideProjectID 未绑定项目的临时会话在摘要库 project_id 列的固定值：
// 这类会话 workspace_uris 为空且不绑定任何项目配置，目录与项目必须为空。
const agyMetaOutsideProjectID = "outside-of-project"

// agySummary 会话摘要库中的一个会话条目：通常是 conversation_summaries 的一行
// （text 列空值在库中是空串而非 NULL）；只在 conversation_parents 出现、没有
// 自己摘要行的会话（如侧边提问）则是仅含父关系的合成条目。
type agySummary struct {
	ConversationID       string
	Title                string
	Preview              string
	WorkspaceURIs        string
	ProjectID            string
	AgentName            string
	ParentConversationID string
	NestingDepth         int
}

// loadAgySummaries 读取 <root>/conversation_summaries.db 的全部行，以
// conversation_id 为键。先用含 preview 的扩展列查询；失败（旧版缺 preview 列）
// 时回退不含 preview 的基础列查询。随后读取 conversation_parents（派生关系的
// 显式记录，侧边提问等没有自己摘要行的会话靠它取得父关系）并入结果：表不存在
// （旧版库）视为无此来源，读取出错不影响摘要行、经 warnings 返回。
// 文件不存在 → (nil, nil, nil)（无头运行、ACP 接入或全新环境是常态）；打开或
// 摘要查询失败 → error（调用方记部分失败并整组冻结该根）。路径已存在但目标
// 暂不可用时返回告警，允许采集轨迹，但本轮不能以空关系推动侧问迁移。
func loadAgySummaries(ctx context.Context, root string, busy time.Duration) (map[string]agySummary, []string, error) {
	dbPath := filepath.Join(root, "conversation_summaries.db")
	if _, err := os.Lstat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("探测会话摘要库失败 %s: %w", dbPath, err)
	}
	db, err := openAgySQLiteReadOnly(ctx, dbPath, busy)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, []string{fmt.Sprintf("会话摘要库路径已发现但暂不可用 %s: %v", dbPath, err)}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	rows, err := agyMetaScanSummaries(ctx, db, true)
	if err != nil {
		rows, err = agyMetaScanSummaries(ctx, db, false)
		if err != nil {
			return nil, nil, err
		}
	}
	var warnings []string
	parents, perr := agyMetaScanParents(ctx, db)
	if perr != nil {
		warnings = append(warnings, fmt.Sprintf("读取会话摘要库 conversation_parents 失败，跳过父关系补充 %s: %v", dbPath, perr))
	} else {
		agyMetaApplyParents(rows, parents)
	}
	return rows, warnings, nil
}

// agyMetaScanParents 读取 conversation_parents（conversation_id → parent_id）。
// 表不存在 → (nil, nil)；任一列为 NULL、为空或自指的行跳过。
func agyMetaScanParents(ctx context.Context, db *sql.DB) (map[string]string, error) {
	var exists int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'conversation_parents'`).Scan(&exists)
	if err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT conversation_id, parent_id FROM conversation_parents`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var child, parent sql.NullString
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, err
		}
		c, p := strings.TrimSpace(child.String), strings.TrimSpace(parent.String)
		if c == "" || p == "" || c == p {
			continue
		}
		out[c] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// agyMetaApplyParents 把 conversation_parents 的父关系并入摘要条目：已有条目
// 且行内 parent_conversation_id 为空时回填（行内值优先）；没有条目的会话补一条
// 仅含父关系的合成条目。
func agyMetaApplyParents(rows map[string]agySummary, parents map[string]string) {
	for child, parent := range parents {
		s, ok := rows[child]
		if !ok {
			rows[child] = agySummary{ConversationID: child, ParentConversationID: parent}
			continue
		}
		if strings.TrimSpace(s.ParentConversationID) == "" {
			s.ParentConversationID = parent
			rows[child] = s
		}
	}
}

// agyMetaScanSummaries 查询 conversation_summaries 全表。withPreview 为 true
// 用扩展列集（新版库），为 false 用基础列集（旧版库缺 preview 列）。列值
// 允许 NULL：经可空类型扫描后回填零值，避免个别列为 NULL 时整表读取失败；
// conversation_id 为 NULL 的行仍按空串走「空则跳过」分支。
func agyMetaScanSummaries(ctx context.Context, db *sql.DB, withPreview bool) (map[string]agySummary, error) {
	query := `SELECT conversation_id, title, preview, workspace_uris, project_id, agent_name, parent_conversation_id, nesting_depth FROM conversation_summaries`
	if !withPreview {
		query = `SELECT conversation_id, title, workspace_uris, project_id, agent_name, parent_conversation_id, nesting_depth FROM conversation_summaries`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]agySummary)
	for rows.Next() {
		var s agySummary
		var conversationID, title, preview, workspaceURIs, projectID, agentName, parentID sql.NullString
		var nestingDepth sql.NullInt64
		if withPreview {
			err = rows.Scan(&conversationID, &title, &preview, &workspaceURIs,
				&projectID, &agentName, &parentID, &nestingDepth)
		} else {
			err = rows.Scan(&conversationID, &title, &workspaceURIs,
				&projectID, &agentName, &parentID, &nestingDepth)
		}
		if err != nil {
			return nil, err
		}
		s.ConversationID = conversationID.String
		s.Title = title.String
		s.Preview = preview.String
		s.WorkspaceURIs = workspaceURIs.String
		s.ProjectID = projectID.String
		s.AgentName = agentName.String
		s.ParentConversationID = parentID.String
		s.NestingDepth = int(nestingDepth.Int64)
		if s.ConversationID == "" {
			continue
		}
		out[s.ConversationID] = s
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// agyAnnotationTitle 读取 <root>/annotations/<id>.pbtxt 中用户侧重命名出的
// title（已解码）。文件不存在或无 title 字段 → ""（注解是可选件，归档标记
// 不影响采集）；解析异常 → err。
func agyAnnotationTitle(root, id string) (string, error) {
	path := filepath.Join(root, "annotations", id+".pbtxt")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return agyMetaParseAnnotationTitle(string(data))
}

// agyMetaParseAnnotationTitle 从注解 pbtxt 全文提取顶层 title 字符串字面量
// 并解码转义，取到即止；字符串未闭合视为文件损坏返回 error。
func agyMetaParseAnnotationTitle(text string) (string, error) {
	var title string
	err := agyMetaWalkFields(text, func(name, value string, isString bool, _ string) bool {
		if name == "title" && isString {
			title = value
			return false
		}
		return true
	})
	if err != nil {
		return "", err
	}
	return title, nil
}

// agyMetaFieldVisitor 订阅 pbtxt 文本的一个顶层字段。字符串字段 isString 为
// true 且 value 为解码后的值；嵌套消息 body 为消息体文本（不含定界符）；标量
// value 为原文。返回 false 表示停止遍历。
type agyMetaFieldVisitor func(name, value string, isString bool, body string) bool

// agyMetaWalkFields 逐个识别并访问 pbtxt 文本的顶层字段：字段名后的字符串
// 字面量解码后交给访问者，嵌套消息体与标量值整体跳过（消息体原文交给访问
// 者）。消息值允许省略冒号（name {…} / name <…>），标量与字符串省略冒号
// 是非法写法、仍按残缺字段容错。无法识别的字符与残缺字段跳过继续；字符串
// 未闭合视为文件损坏返回 error。方括号列表形态的 repeated 字段不在解析
// 范围内（客户端写出的是逐个重复的字段）。
func agyMetaWalkFields(text string, visit agyMetaFieldVisitor) error {
	pos := 0
	for pos < len(text) {
		agyMetaSkipSeparators(text, &pos)
		if pos >= len(text) {
			break
		}
		nameStart := pos
		for pos < len(text) && agyMetaIsIdentByte(text[pos]) {
			pos++
		}
		if pos == nameStart {
			pos++ // 无法识别的字符：跳过继续
			continue
		}
		name := text[nameStart:pos]
		agyMetaSkipSeparators(text, &pos)
		// 省略冒号的嵌套消息（Protobuf 文本格式仅允许消息值这么写）：与带
		// 冒号路径走同一消息体分支。
		bareMessage := pos < len(text) && (text[pos] == '{' || text[pos] == '<')
		if !bareMessage && (pos >= len(text) || text[pos] != ':') {
			// 残缺字段：跳到行尾容错。
			for pos < len(text) && text[pos] != '\n' {
				pos++
			}
			continue
		}
		if !bareMessage {
			pos++
			agyMetaSkipSeparators(text, &pos)
			if pos >= len(text) {
				break
			}
		}
		switch text[pos] {
		case '"', '\'':
			value, next, err := agyMetaDecodeQuoted(text, pos)
			if err != nil {
				return err
			}
			pos = next
			if !visit(name, value, true, "") {
				return nil
			}
		case '{', '<':
			next, closed := agyMetaSkipMessage(text, pos)
			if !closed {
				return fmt.Errorf("注解消息体未闭合（起始位置 %d）", pos)
			}
			body := ""
			if next-1 > pos+1 {
				body = text[pos+1 : next-1]
			}
			pos = next
			if !visit(name, "", false, body) {
				return nil
			}
		default:
			// 标量值（true/false/数字/枚举名）：读到下一个分隔符。
			start := pos
			for pos < len(text) && !agyMetaIsValueEnd(text[pos]) {
				pos++
			}
			if !visit(name, text[start:pos], false, "") {
				return nil
			}
		}
	}
	return nil
}

// agySideQuestion 父会话注解记录的一个侧边提问（Side Question）会话。
type agySideQuestion struct {
	ID    string // side_question_cascade_ids 中的侧问会话 ID
	Title string // side_question_titles 中该 ID 对应的标题；未记录为 ""
}

// agyMetaParseSideQuestions 从父会话注解 pbtxt 全文提取侧边提问级联：
// side_question_cascade_ids 是 repeated string（每个值是一个侧问会话 ID），
// side_question_titles 是 map（条目形如 {key:"<id>"  value:"<标题>"}）。关系只
// 按 cascade_ids 建立，标题取 map 中同 ID 的值；只出现在 map 里的 ID 不建关系。
// 字符串未闭合视为文件损坏返回 error。
func agyMetaParseSideQuestions(text string) ([]agySideQuestion, error) {
	var ids []string
	titles := make(map[string]string)
	var innerErr error
	err := agyMetaWalkFields(text, func(name, value string, isString bool, body string) bool {
		switch {
		case name == "side_question_cascade_ids" && isString:
			ids = append(ids, value)
		case name == "side_question_titles" && !isString:
			var key, title string
			innerErr = agyMetaWalkFields(body, func(n, v string, isStr bool, _ string) bool {
				if !isStr {
					return true
				}
				switch n {
				case "key":
					key = v
				case "value":
					title = v
				}
				return true
			})
			if innerErr != nil {
				return false
			}
			if key != "" {
				titles[key] = title
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if innerErr != nil {
		return nil, innerErr
	}
	out := make([]agySideQuestion, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" {
			out = append(out, agySideQuestion{ID: id, Title: strings.TrimSpace(titles[id])})
		}
	}
	return out, nil
}

func agyMetaIsIdentByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// agyMetaIsValueEnd 报告 c 是否终止一个标量值 token。
func agyMetaIsValueEnd(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' || c == ';' || c == '#' || c == '}' || c == '>'
}

// agyMetaSkipSeparators 跳过字段之间的空白、逗号、分号分隔符与 # 行注释。
func agyMetaSkipSeparators(text string, pos *int) {
	for *pos < len(text) {
		switch text[*pos] {
		case ' ', '\t', '\r', '\n', ',', ';':
			*pos++
		case '#':
			for *pos < len(text) && text[*pos] != '\n' {
				*pos++
			}
		default:
			return
		}
	}
}

// agyMetaSkipMessage 跟踪同类定界符的嵌套深度，跳过字符串与行注释，
// 返回消息体闭合后的位置及是否正常闭合。
func agyMetaSkipMessage(text string, start int) (int, bool) {
	open, close := text[start], byte('}')
	if open == '<' {
		close = '>'
	}
	depth := 0
	pos := start
	for pos < len(text) {
		switch text[pos] {
		case '"', '\'':
			pos = agyMetaSkipQuotedRaw(text, pos)
			continue
		case '#':
			agyMetaSkipSeparators(text, &pos)
			continue
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return pos + 1, true
			}
		}
		pos++
	}
	return pos, false
}

// agyMetaSkipQuotedRaw 跳过一个字符串字面量（不解码），未闭合停在文末。
func agyMetaSkipQuotedRaw(text string, start int) int {
	q := text[start]
	pos := start + 1
	for pos < len(text) {
		if text[pos] == '\\' {
			pos += 2
			continue
		}
		if text[pos] == q {
			return pos + 1
		}
		pos++
	}
	return pos
}

// agyMetaDecodeQuoted 解码从 start（引号处）开始的字符串字面量，支持
// \" \\ \n \t \r、八进制 \NNN（1-3 位）与十六进制 \xNN（1-2 位），未识别的
// 转义按原样保留；未闭合返回 error。返回解码值与闭合引号之后的位置。
func agyMetaDecodeQuoted(text string, start int) (string, int, error) {
	q := text[start]
	var sb strings.Builder
	pos := start + 1
	for pos < len(text) {
		c := text[pos]
		switch {
		case c == q:
			return sb.String(), pos + 1, nil
		case c != '\\':
			sb.WriteByte(c)
			pos++
		default:
			if pos+1 >= len(text) {
				return "", 0, fmt.Errorf("注解字符串转义在文末截断（起始位置 %d）", start)
			}
			e := text[pos+1]
			pos += 2
			switch e {
			case '"', '\'', '\\':
				sb.WriteByte(e)
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'r':
				sb.WriteByte('\r')
			case 'x', 'X':
				if val, next, ok := agyMetaReadHex(text, pos); ok {
					sb.WriteByte(byte(val))
					pos = next
				} else {
					sb.WriteByte('\\')
					sb.WriteByte(e)
				}
			default:
				if e >= '0' && e <= '7' {
					// e 本身是第一位八进制数字，读取需把它包含进来。
					val, next, _ := agyMetaReadOctal(text, pos-1)
					sb.WriteByte(byte(val))
					pos = next
				} else {
					sb.WriteByte('\\')
					sb.WriteByte(e)
				}
			}
		}
	}
	return "", 0, fmt.Errorf("注解字符串字面量未闭合（起始位置 %d）", start)
}

func agyMetaHexDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// agyMetaReadHex 从 pos 起读取 1-2 位十六进制数字，返回值、结束位置与是否
// 至少读到一位。
func agyMetaReadHex(text string, pos int) (int, int, bool) {
	val, next := 0, pos
	for i := 0; i < 2 && next < len(text); i++ {
		d := agyMetaHexDigit(text[next])
		if d < 0 {
			break
		}
		val = val*16 + d
		next++
	}
	return val, next, next > pos
}

// agyMetaReadOctal 从 pos 起读取 1-3 位八进制数字（调用方保证首字符是 0-7），
// 返回值、结束位置与是否至少读到一位。
func agyMetaReadOctal(text string, pos int) (int, int, bool) {
	val, next := 0, pos
	for i := 0; i < 3 && next < len(text); i++ {
		c := text[next]
		if c < '0' || c > '7' {
			break
		}
		val = val*8 + int(c-'0')
		next++
	}
	return val, next, next > pos
}

// agySubagentDescriptor 派生会话的父关系与角色信息。来源有二：父会话
// subagents 目录下的子代理描述符（带角色信息），或父会话注解记录的侧边提问
// 级联（只有父关系与标题）。
type agySubagentDescriptor struct {
	ConversationID    string // 子会话 ID：描述符文件内的 conversationId，或侧边提问级联 ID
	ParentID          string // 父会话 ID
	TypeName          string
	Role              string
	SpawnStepIndex    int
	SideQuestionTitle string // 侧边提问在父会话注解 side_question_titles 中记录的标题；非侧边提问为 ""
}

// agyMetaSubagentFile 是 subagents/<subID>.json 的落盘形态。
type agyMetaSubagentFile struct {
	ConversationID string `json:"conversationId"`
	Descriptor     struct {
		TypeName string `json:"typeName"`
		Role     string `json:"role"`
	} `json:"subagentDescriptor"`
	SpawnStepIndex int `json:"spawnStepIndex"`
}

// loadAgySubagents 遍历 <root>/brain/<parentID>/.system_generated/subagents/
// 下的 *.json，返回 subID（文件名去 .json）→ 描述符。brain 不存在 → 空 map
// 无 warning（常态）；单个 json 损坏 → warning（含路径），跳过该文件。
func loadAgySubagents(root string) (map[string]agySubagentDescriptor, []string) {
	out := make(map[string]agySubagentDescriptor)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return out, nil
	}
	brainDir := filepath.Join(root, "brain")
	parents, err := os.ReadDir(brainDir)
	if err != nil {
		return out, nil
	}
	var warnings []string
	for _, parent := range parents {
		parentDir := filepath.Join(brainDir, parent.Name())
		if !parent.IsDir() {
			// 会话目录本身可能是软链（DirEntry 对软链 IsDir 为 false）：跟随后
			// 再确认，与 brain 枚举对会话目录的口径一致。
			if fi, err := os.Stat(parentDir); err != nil || !fi.IsDir() {
				continue
			}
		}
		realParent, err := filepath.EvalSymlinks(parentDir)
		if err != nil {
			continue
		}
		if !agyIsWithinDir(realRoot, realParent) {
			warnings = append(warnings, fmt.Sprintf("会话目录解析后越出数据根 %s，跳过子代理扫描: %s", realRoot, parentDir))
			continue
		}
		subDir := filepath.Join(parentDir, ".system_generated", "subagents")
		entries, err := os.ReadDir(subDir)
		if err != nil {
			continue // 该父会话没有子代理记录是常态
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".json") {
				continue
			}
			path := filepath.Join(subDir, name)
			data, err := os.ReadFile(path)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("读取子代理描述符失败，跳过 %s: %v", path, err))
				continue
			}
			var dj agyMetaSubagentFile
			if err := json.Unmarshal(data, &dj); err != nil {
				warnings = append(warnings, fmt.Sprintf("解析子代理描述符失败，跳过 %s: %v", path, err))
				continue
			}
			out[strings.TrimSuffix(name, ".json")] = agySubagentDescriptor{
				ConversationID: dj.ConversationID,
				ParentID:       parent.Name(),
				TypeName:       dj.Descriptor.TypeName,
				Role:           dj.Descriptor.Role,
				SpawnStepIndex: dj.SpawnStepIndex,
			}
		}
	}
	return out, warnings
}

// loadAgySideQuestions 遍历 <root>/annotations/*.pbtxt（文件名即父会话 ID），
// 收集全部侧边提问会话的父关系与标题，以侧问会话 ID 为键。侧边提问没有
// subagents 描述符，父关系与标题只记在父会话注解里。annotations 目录不存在
// → 空表；已发现的目录或注解无法读取（含悬空链接）、解析失败 → 告警，
// 关系视图不完整时仍可采集轨迹，但不能确认侧问关系消失。
func loadAgySideQuestions(root string) (map[string]agySubagentDescriptor, []string) {
	out := make(map[string]agySubagentDescriptor)
	dir := filepath.Join(root, "annotations")
	if _, err := os.Lstat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return out, nil
		}
		return out, []string{fmt.Sprintf("探测侧边提问注解目录失败 %s: %v", dir, err)}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out, []string{fmt.Sprintf("读取侧边提问注解目录失败 %s: %v", dir, err)}
	}
	var warnings []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".pbtxt") {
			continue
		}
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("读取会话注解失败，跳过 %s: %v", path, err))
			continue
		}
		questions, err := agyMetaParseSideQuestions(string(data))
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("解析会话注解的侧边提问字段失败，跳过 %s: %v", path, err))
			continue
		}
		parentID := strings.TrimSuffix(name, ".pbtxt")
		for _, q := range questions {
			if q.ID == parentID {
				continue
			}
			out[q.ID] = agySubagentDescriptor{
				ConversationID:    q.ID,
				ParentID:          parentID,
				SideQuestionTitle: q.Title,
			}
		}
	}
	return out, warnings
}

// agyMetaProjectFile 是 projects/<projectID>.json 中与目录归属相关的字段。
type agyMetaProjectFile struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	ProjectResources struct {
		Resources []struct {
			GitFolder struct {
				FolderURI string `json:"folderUri"`
			} `json:"gitFolder"`
		} `json:"resources"`
	} `json:"projectResources"`
}

// loadAgyProjectDirs 读取 <configDir>/projects/*.json，返回 projectID →
// gitFolder 本地路径（首条合法 file:// URI）。configDir 是客户端的全局配置
// 目录（通常为数据根的上一级目录下的 config），不是其父目录。没有 gitFolder
// 的项目（如 sidecar 类，其 name 不能当项目路径）不进 map；目录不存在 →
// 空 map 无 warning；单个 json 损坏 → warning（含路径），跳过该文件。
func loadAgyProjectDirs(configDir string) (map[string]string, []string) {
	out := make(map[string]string)
	projectsDir := filepath.Join(configDir, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return out, nil
	}
	var warnings []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(projectsDir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("读取项目定义失败，跳过 %s: %v", path, err))
			continue
		}
		var pj agyMetaProjectFile
		if err := json.Unmarshal(data, &pj); err != nil {
			warnings = append(warnings, fmt.Sprintf("解析项目定义失败，跳过 %s: %v", path, err))
			continue
		}
		directory := ""
		for _, res := range pj.ProjectResources.Resources {
			if p, ok := agyFileURIToPath(res.GitFolder.FolderURI); ok {
				directory = p
				break
			}
		}
		if directory == "" {
			continue
		}
		id := pj.ID
		if id == "" {
			id = strings.TrimSuffix(name, ".json")
		}
		out[id] = directory
	}
	return out, warnings
}

// agyFileURIToPath 解码 file:// URI 为本地路径。非 file://、带 authority
// 主机名或解析失败 → ("", false)。路径做 url 百分号解码；Windows 盘符形态
// （file:///C:/Users/x）剥掉 URI 形态的前导 / 后统一为反斜杠分隔（与
// Windows 上 filepath.FromSlash 的结果一致，且跨平台结果确定）；其余
// filepath.Clean。
func agyFileURIToPath(raw string) (string, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "file" || parsed.Host != "" {
		return "", false
	}
	p := parsed.Path
	if !strings.HasPrefix(p, "/") {
		return "", false
	}
	if agyMetaIsWindowsDrivePath(p) {
		return strings.ReplaceAll(p[1:], "/", `\`), true
	}
	return filepath.Clean(p), true
}

// agyMetaIsWindowsDrivePath 报告以 / 开头的 URI path 是否为 Windows 盘符
// 形态（如 /C:/Users/x）。
func agyMetaIsWindowsDrivePath(p string) bool {
	if len(p) < 3 || p[0] != '/' || p[2] != ':' {
		return false
	}
	c := p[1]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// agyWorkspaceFromURIs 从会话摘要的 workspace_uris（JSON 数组字符串，可为
// 空串）取首个合法 file:// URI 的本地路径；空串、非 JSON、无合法项 → ""。
func agyWorkspaceFromURIs(workspaceURIs string) string {
	if strings.TrimSpace(workspaceURIs) == "" {
		return ""
	}
	var uris []string
	if err := json.Unmarshal([]byte(workspaceURIs), &uris); err != nil {
		return ""
	}
	for _, uri := range uris {
		if p, ok := agyFileURIToPath(uri); ok {
			return p
		}
	}
	return ""
}

// agyInheritDirectory 沿 parentOf 给出的父链向上查找最多 16 跳（visited
// 防环），返回首个 directoryOf 非空的祖先目录；链断、都为空或超出跳数 → ""。
func agyInheritDirectory(id string, parentOf func(string) string, directoryOf func(string) string) string {
	visited := make(map[string]bool)
	current := id
	for hop := 0; hop < 16; hop++ {
		parent := parentOf(current)
		if parent == "" || visited[parent] {
			return ""
		}
		visited[parent] = true
		if dir := directoryOf(parent); dir != "" {
			return dir
		}
		current = parent
	}
	return ""
}

// agyMetaParentID 优先使用摘要的父会话，缺失时取描述符或侧问注解的父会话。
func agyMetaParentID(summary agySummary, sub agySubagentDescriptor) string {
	if parent := strings.TrimSpace(summary.ParentConversationID); parent != "" {
		return parent
	}
	return strings.TrimSpace(sub.ParentID)
}

// agyMetaSelfDirectory 解析会话自身的目录：workspace_uris 首个合法 file://
// URI 优先；为空且绑定了具体项目（非空且非 outside-of-project）时查项目表。
func agyMetaSelfDirectory(summary agySummary, projectDirs map[string]string) string {
	if dir := agyWorkspaceFromURIs(summary.WorkspaceURIs); dir != "" {
		return dir
	}
	if pid := strings.TrimSpace(summary.ProjectID); pid != "" && pid != agyMetaOutsideProjectID {
		return projectDirs[pid]
	}
	return ""
}

// agyMetaResolveTitle 按优先级链定稿标题（每级 TrimSpace 后判空，取第一个
// 非空）：用户侧重命名注解 → 侧边提问取父会话注解记录的侧问标题 → 摘要
// 标题 → 仅派生会话再依次回退 Role、TypeName、summary.AgentName → 摘要
// preview 提取的单行标题 → 轨迹首条提问兜底。
func agyMetaResolveTitle(
	summary agySummary,
	sub agySubagentDescriptor,
	isSubagent bool,
	annotationTitle, firstPrompt string,
) string {
	if title := strings.TrimSpace(annotationTitle); title != "" {
		return title
	}
	if isSubagent {
		if title := strings.TrimSpace(sub.SideQuestionTitle); title != "" {
			return title
		}
	}
	if title := strings.TrimSpace(summary.Title); title != "" {
		return title
	}
	if isSubagent {
		if title := strings.TrimSpace(sub.Role); title != "" {
			return title
		}
		if title := strings.TrimSpace(sub.TypeName); title != "" {
			return title
		}
		if title := strings.TrimSpace(summary.AgentName); title != "" {
			return title
		}
	}
	if title := strings.TrimSpace(extractAgyPromptTitle(summary.Preview)); title != "" {
		return title
	}
	return strings.TrimSpace(firstPrompt)
}
