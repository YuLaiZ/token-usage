package db

import (
	"database/sql"
	"fmt"
)

// currentSchemaVersion 当前 schema 版本。v2 重建 file_scan_log 为 startup 跳过门
// 状态表（v1 布局是死表，无生产数据）；v3 为 raw_router_logs 加 data_source 列
// （区分 proxy 直录与 codex_session 同步行，codex 归因只消费前者）；v4 把存量
// mimocode 落库名 "Xiaomi MiMo / MiMo Code" 统一改名并折叠为 "MiMo Code"，
// 并创建持久化 trigger 兼容旧版二进制回滚后继续写旧名（见 migrateV4）；v5
// 赋予 MiMo Desktop 拆分能力（split trigger + 自动 reconciliation pending，
// 见 migrateV5）；v6 为 sessions 加 title_source 与 title_index_ts 两列
// （Codex 标题来源优先级合并与索引重建防倒退，见 migrateV6）；v7 为 messages
// 加 duration_ms 列（会话日志估算的逐请求时长，0=未记录，见 migrateV7）；v8
// 为 messages 与 sessions 加 agent_parent_id 列（Codex 子代理会话的父会话 id，
// sessions 为家族关系权威来源、messages 冗余供匹配；与 sessions.parent_id 的
// fork 语义相互独立，见 migrateV8）。
// v4 与 v5 同属一个 v0.1.11。
const currentSchemaVersion = 8

// ParserVersion 是 JSONL 解析/映射逻辑的版本号（file_scan_log.parser_version）。
// 任何影响 JSONL 采集产出语义的解析/映射修复都必须递增此值：跳过门按版本整表
// 失效，升级后全部文件重读一次（幂等 upsert 安全）。
// 递增只对参与跳过门的客户端（见 engine.scanGateSupported）生效；不参与门的
// 客户端（WorkBuddy、AutoClaw）每次启动本就全量重扫，其映射修复不递增
// （先例 bcdb4fb）。
// v2（2026-11-05）：Codex
// 会话解析新增子代理家族标记（session_meta 的 parent_thread_id 写入
// sessions/messages.agent_parent_id），历史 rollout 必须重读才能补齐父关系，
// 否则家族归因对历史子代理永久缺失。v3（2026-11-16）：Claude 子代理会话转为
// 显式采集——agent transcript（subagents 直下与 workflows/<runId>）写入父会话
// 归属与 meta.json description 标题；agent 文件绕过启动跳过门（标题证据不在门
// 指纹内，每次启动 catch-up 重读），其历史文件由全扫范围扩展直接补齐；主
// transcript 解析未变，但本次改变了 JSONL 采集产出语义，按契约递增使存量门
// 记录整体失效、全部文件重读一次。v4（2026-11-18）：Claude 产出语义变更——
// entrypoint 判定从字面量 claude-desktop-3p 改为 Desktop 家族四值累积（任一行
// Desktop 即整份 Desktop，覆盖 1P 的 claude-desktop 与 Cowork 的 local-agent），
// 并新增 Cowork local-agent-mode-sessions 补采（布局内强制 Desktop）。1P 用户
// 既有 Code tab 文件此前被判为 Claude Code，必须重读才能按新口径归 Desktop，
// 故按契约递增使存量门记录整体失效、全部文件重读一次。
const ParserVersion = 4

func ensureSchema(db *sql.DB) error {
	version := getUserVersion(db)

	if version < 1 {
		if err := migrateV1(db); err != nil {
			return fmt.Errorf("迁移到 v1 失败: %w", err)
		}
	}
	version = getUserVersion(db)
	if version < 2 {
		if err := migrateV2(db); err != nil {
			return fmt.Errorf("迁移到 v2 失败: %w", err)
		}
	}
	version = getUserVersion(db)
	if version < 3 {
		if err := migrateV3(db); err != nil {
			return fmt.Errorf("迁移到 v3 失败: %w", err)
		}
	}
	version = getUserVersion(db)
	if version < 4 {
		if err := migrateV4(db); err != nil {
			return fmt.Errorf("迁移到 v4 失败: %w", err)
		}
	}
	version = getUserVersion(db)
	if version < 5 {
		if err := migrateV5(db); err != nil {
			return fmt.Errorf("迁移到 v5 失败: %w", err)
		}
	}
	version = getUserVersion(db)
	if version < 6 {
		if err := migrateV6(db); err != nil {
			return fmt.Errorf("迁移到 v6 失败: %w", err)
		}
	}
	version = getUserVersion(db)
	if version < 7 {
		if err := migrateV7(db); err != nil {
			return fmt.Errorf("迁移到 v7 失败: %w", err)
		}
	}
	version = getUserVersion(db)
	if version < 8 {
		if err := migrateV8(db); err != nil {
			return fmt.Errorf("迁移到 v8 失败: %w", err)
		}
	}

	return nil
}

func getUserVersion(db *sql.DB) int {
	var version int
	db.QueryRow("PRAGMA user_version").Scan(&version)
	return version
}

func migrateV1(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS raw_client_sessions (
			session_id          TEXT NOT NULL,
			client              TEXT NOT NULL,
			directory           TEXT NOT NULL DEFAULT '',
			model               TEXT NOT NULL DEFAULT '',
			title               TEXT NOT NULL DEFAULT '',
			created_at          INTEGER NOT NULL DEFAULT 0,
			last_active_at      INTEGER NOT NULL DEFAULT 0,
			input_tokens        INTEGER NOT NULL DEFAULT 0,
			output_tokens       INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens   INTEGER NOT NULL DEFAULT 0,
			cache_create_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens        INTEGER NOT NULL DEFAULT 0,
			raw_data            TEXT NOT NULL DEFAULT '{}',
			source_file         TEXT NOT NULL DEFAULT '',
			file_mtime          INTEGER NOT NULL DEFAULT 0,
			file_size           INTEGER NOT NULL DEFAULT 0,
			collected_at        TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (session_id, client)
		)`,

		`CREATE TABLE IF NOT EXISTS raw_router_logs (
			request_id              TEXT NOT NULL,
			message_id              TEXT NOT NULL DEFAULT '',
			router_name             TEXT NOT NULL,
			session_id              TEXT NOT NULL DEFAULT '',
			app_type                TEXT NOT NULL DEFAULT '',
			model                   TEXT NOT NULL DEFAULT '',
			provider_id             TEXT NOT NULL DEFAULT '',
			provider_name           TEXT NOT NULL DEFAULT '',
			input_tokens            INTEGER NOT NULL DEFAULT 0,
			output_tokens           INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens       INTEGER NOT NULL DEFAULT 0,
			cache_create_tokens     INTEGER NOT NULL DEFAULT 0,
			created_at              INTEGER NOT NULL DEFAULT 0,
			raw_data                TEXT NOT NULL DEFAULT '{}',
			collected_at            TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (request_id, router_name)
		)`,

		`CREATE TABLE IF NOT EXISTS sessions (
			id                  TEXT NOT NULL,
			client              TEXT NOT NULL,
			directory           TEXT NOT NULL DEFAULT '',
			project             TEXT NOT NULL DEFAULT '',
			title               TEXT NOT NULL DEFAULT '',
			parent_id           TEXT NOT NULL DEFAULT '',
			first_ts            INTEGER NOT NULL DEFAULT 0,
			last_ts             INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (id, client)
		)`,

		`CREATE TABLE IF NOT EXISTS messages (
			id                  TEXT NOT NULL,
			session_id          TEXT NOT NULL,
			client              TEXT NOT NULL,
			date                TEXT NOT NULL,
			ts                  INTEGER NOT NULL,
			model               TEXT NOT NULL DEFAULT '',
			provider            TEXT NOT NULL DEFAULT '',
			router_provider     TEXT NOT NULL DEFAULT '',
			router_model        TEXT NOT NULL DEFAULT '',
			router_name         TEXT NOT NULL DEFAULT '',
			directory           TEXT NOT NULL DEFAULT '',
			project             TEXT NOT NULL DEFAULT '',
			input_tokens        INTEGER NOT NULL DEFAULT 0,
			fresh_input_tokens  INTEGER NOT NULL DEFAULT 0,
			output_tokens       INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens   INTEGER NOT NULL DEFAULT 0,
			cache_create_tokens INTEGER NOT NULL DEFAULT 0,
			reasoning_tokens    INTEGER NOT NULL DEFAULT 0,
			total_tokens        INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (client, id)
		)`,

		`CREATE TABLE IF NOT EXISTS sync_state (
			client       TEXT NOT NULL,
			source       TEXT NOT NULL,
			cursor_value INTEGER NOT NULL DEFAULT 0,
			cursor_id    TEXT NOT NULL DEFAULT '',
			updated_at   TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (client, source)
		)`,

		`CREATE TABLE IF NOT EXISTS collection_log (
			date            TEXT NOT NULL,
			source          TEXT NOT NULL,
			session_count   INTEGER NOT NULL DEFAULT 0, -- 实际为 message count
			collected_at    TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (date, source)
		)`,

		`CREATE TABLE IF NOT EXISTS file_scan_log (
			file_path       TEXT PRIMARY KEY,
			session_id      TEXT NOT NULL DEFAULT '',
			client          TEXT NOT NULL,
			source_type     TEXT NOT NULL DEFAULT 'jsonl',
			last_modified   INTEGER NOT NULL,
			file_size       INTEGER NOT NULL,
			last_line_offset INTEGER NOT NULL DEFAULT 0,
			scanned_at      TEXT NOT NULL DEFAULT (datetime('now'))
		)`,

		`CREATE TABLE IF NOT EXISTS collection_errors (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			date            TEXT NOT NULL,
			source          TEXT NOT NULL,
			error_type      TEXT NOT NULL,
			message         TEXT NOT NULL,
			detail          TEXT NOT NULL DEFAULT '',
			retry_count     INTEGER NOT NULL DEFAULT 0,
			resolved        INTEGER NOT NULL DEFAULT 0,
			created_at      TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at      TEXT NOT NULL DEFAULT (datetime('now'))
		)`,

		// 索引
		`CREATE INDEX IF NOT EXISTS idx_sessions_client ON sessions(client)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_project ON sessions(project)`,
		`CREATE INDEX IF NOT EXISTS idx_raw_client_client ON raw_client_sessions(client)`,
		`CREATE INDEX IF NOT EXISTS idx_raw_client_collected ON raw_client_sessions(collected_at)`,
		`CREATE INDEX IF NOT EXISTS idx_raw_router_message ON raw_router_logs(message_id)`,
		`CREATE INDEX IF NOT EXISTS idx_raw_router_session ON raw_router_logs(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_raw_router_app_type ON raw_router_logs(app_type)`,
		`CREATE INDEX IF NOT EXISTS idx_raw_router_created ON raw_router_logs(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_errors_date ON collection_errors(date)`,
		`CREATE INDEX IF NOT EXISTS idx_errors_source ON collection_errors(source)`,
		`CREATE INDEX IF NOT EXISTS idx_errors_resolved ON collection_errors(resolved)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_date ON messages(date)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_session_client ON messages(session_id, client)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_client_date ON messages(client, date)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_project ON messages(project)`,

		`PRAGMA user_version = 1`,
	}

	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, stmt)
		}
	}

	return nil
}

// migrateV2PostDropHook 仅供测试注入：在 DROP 成功后、CREATE/PRAGMA 之前执行，
// 返回错误时整个迁移事务回滚（验证「DROP 之后的迁移语句失败必须恢复 v1」的
// 中段失败原子性——DROP 若不在事务内，注入失败后旧表已被删，测试可检出）。
// 生产恒为 nil。
var migrateV2PostDropHook func() error

// migrateV2 重建 file_scan_log 为 startup 跳过门状态表（v1 布局为死表、无生产
// 数据，直接 DROP）。全部语句在单个事务内提交：任一步失败则库保持 v1，下一次
// 打开时重试；重试幂等（门表数据可丢弃）。
func migrateV2(db *sql.DB) error {
	const dropStmt = `DROP TABLE IF EXISTS file_scan_log`
	stmts := []string{
		`CREATE TABLE file_scan_log (
			client         TEXT NOT NULL,
			file_path      TEXT NOT NULL,
			file_identity  TEXT NOT NULL,
			mtime_ns       INTEGER NOT NULL,
			file_size      INTEGER NOT NULL,
			parser_version INTEGER NOT NULL,
			updated_at     TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (client, file_path)
		)`,
		`PRAGMA user_version = 2`,
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(dropStmt); err != nil {
		return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, dropStmt)
	}
	if migrateV2PostDropHook != nil {
		if err := migrateV2PostDropHook(); err != nil {
			return fmt.Errorf("迁移中段注入失败: %w", err)
		}
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, stmt)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移事务失败: %w", err)
	}
	return nil
}

// migrateV3PostAlterHook 仅供测试注入：在 ALTER 成功后、UPDATE 回填/PRAGMA
// 之前执行，返回错误时整个迁移事务回滚（验证中段失败原子性——ALTER 若不在
// 事务内，注入失败后列已存在，重试会报 duplicate column）。生产恒为 nil。
var migrateV3PostAlterHook func() error

// migrateV3 为 raw_router_logs 加 data_source 列并按 request_id 前缀一次性回填
// 存量 codex_session 行。全部语句在单个事务内提交：任一步失败则库保持 v2，
// 下一次打开时重试；重试幂等（user_version 门控保证 ALTER 不会重复到达）。
// 存量回填用 GLOB 而非 LIKE：LIKE 模式中的 `_` 是单字符通配符，
// codexXsession: 之类近似前缀会被误分类；GLOB 为字面前缀匹配
// （通配符仅 *?[]，模式前段不含）。
func migrateV3(db *sql.DB) error {
	const alterStmt = `ALTER TABLE raw_router_logs ADD COLUMN data_source TEXT NOT NULL DEFAULT 'proxy'`
	const backfillStmt = `UPDATE raw_router_logs SET data_source='codex_session' WHERE request_id GLOB 'codex_session:*'`

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(alterStmt); err != nil {
		return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, alterStmt)
	}
	if migrateV3PostAlterHook != nil {
		if err := migrateV3PostAlterHook(); err != nil {
			return fmt.Errorf("迁移中段注入失败: %w", err)
		}
	}
	if _, err := tx.Exec(backfillStmt); err != nil {
		return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, backfillStmt)
	}
	if _, err := tx.Exec(`PRAGMA user_version = 3`); err != nil {
		return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, `PRAGMA user_version = 3`)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移事务失败: %w", err)
	}
	return nil
}

// migrateV4PostTriggerHook 仅供测试注入：在两张表的数据折叠改名与 trigger
// 创建全部完成之后、PRAGMA user_version 之前执行，返回错误时整个迁移事务
// 回滚（验证中段失败原子性——数据、trigger、版本号三者要么全到位要么全无）。
// 生产恒为 nil。
var migrateV4PostTriggerHook func() error

// v4MigrationStatements 是 schema v4 迁移的完整冻结语句序列，按执行顺序：
// ① messages/sessions 各一条折叠改名语句（INSERT ... SELECT ... ON CONFLICT）
// 与一条 legacy 行删除；② 两张表的旧名回写兼容 trigger；PRAGMA user_version=4
// 由 migrateV4 在全部语句成功后单独执行。
//
// 合同冻结说明：列清单与 ON CONFLICT 合并语义逐字冻结自 v0.1.10 发布时的
// DAO upsert（messages 19 列 / sessions 8 列，早 ts 归因、token 新值覆盖、
// router_* 非空才覆盖、title 非空保留、first/last_ts 区间收窄）——trigger
// 的兼容目标正是 v0.1.10 旧二进制的写入合同。历史迁移必须不可变：不得改成
// 运行时解析当前 DAO 常量来生成——未来 DAO 增列或调整语义时，从 v3 或全新
// 库重放的 v4 会随之漂移，甚至因新列尚未由后续迁移创建而失败（no such
// column），与已升级库中持久化的旧 trigger 形成同一 schema version 两种
// 定义。DAO 后续演进不回写本数组；行为正确性由 schema_v4_test 的迁移/冲突/
// 回滚兼容测试锁定。
var v4MigrationStatements = []string{
	// ① messages 折叠：legacy 行按 v0.1.10 upsert 语义并入 MiMo Code 行
	//（同 id 并存时确定性合并，不撞 (client,id) 主键），随后删除旧行。
	`INSERT INTO messages (id, session_id, client, date, ts, model, provider, router_provider, router_model, router_name, directory, project, input_tokens, fresh_input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, reasoning_tokens, total_tokens) SELECT id, session_id, 'MiMo Code', date, ts, model, provider, router_provider, router_model, router_name, directory, project, input_tokens, fresh_input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, reasoning_tokens, total_tokens FROM messages WHERE client = 'Xiaomi MiMo / MiMo Code' ON CONFLICT(client, id) DO UPDATE SET
		ts = CASE WHEN excluded.ts < messages.ts THEN excluded.ts ELSE messages.ts END,
		date = CASE WHEN excluded.ts < messages.ts THEN excluded.date ELSE messages.date END,
		session_id = CASE WHEN excluded.ts < messages.ts THEN excluded.session_id ELSE messages.session_id END,
		directory = CASE WHEN excluded.ts < messages.ts THEN excluded.directory ELSE messages.directory END,
		project = CASE WHEN excluded.ts < messages.ts THEN excluded.project ELSE messages.project END,
		model = excluded.model,
		provider = excluded.provider,
		router_provider = CASE WHEN excluded.router_provider != '' THEN excluded.router_provider ELSE messages.router_provider END,
		router_model = CASE WHEN excluded.router_model != '' THEN excluded.router_model ELSE messages.router_model END,
		router_name = CASE WHEN excluded.router_name != '' THEN excluded.router_name ELSE messages.router_name END,
		input_tokens = excluded.input_tokens,
		fresh_input_tokens = excluded.fresh_input_tokens,
		output_tokens = excluded.output_tokens,
		cache_read_tokens = excluded.cache_read_tokens,
		cache_create_tokens = excluded.cache_create_tokens,
		reasoning_tokens = excluded.reasoning_tokens,
		total_tokens = excluded.total_tokens`,
	`DELETE FROM messages WHERE client = 'Xiaomi MiMo / MiMo Code'`,
	// ② sessions 折叠：同上，ON CONFLICT 语义冻结自 v0.1.10 的 session upsert。
	`INSERT INTO sessions (id, client, directory, project, title, parent_id, first_ts, last_ts) SELECT id, 'MiMo Code', directory, project, title, parent_id, first_ts, last_ts FROM sessions WHERE client = 'Xiaomi MiMo / MiMo Code' ON CONFLICT(id,client) DO UPDATE SET
	 directory=excluded.directory,
	 project=excluded.project,
	 title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE sessions.title END,
	 parent_id=excluded.parent_id,
	 first_ts=CASE WHEN sessions.first_ts=0 OR (excluded.first_ts>0 AND excluded.first_ts<sessions.first_ts) THEN excluded.first_ts ELSE sessions.first_ts END,
	 last_ts=CASE WHEN excluded.last_ts>sessions.last_ts THEN excluded.last_ts ELSE sessions.last_ts END`,
	`DELETE FROM sessions WHERE client = 'Xiaomi MiMo / MiMo Code'`,
	// ③ messages 兼容 trigger：旧版二进制（自更新回滚后）仍以 legacy client
	// INSERT/UPSERT 时，BEFORE INSERT 先以 MiMo Code 重放同一 upsert（列与
	// 冲突语义冻结自 v0.1.10 DAO），再 RAISE(IGNORE) 放弃原语句——旧名行永不
	// 入库，canonical 行的冲突更新行为与 v0.1.10 DAO 相同。trigger 持久驻库，
	// 二进制回滚后依旧生效；正常写入不满足 WHEN，零额外行为。recursive_
	// triggers 默认 OFF 且重放行 client 为新名，无递归。
	`CREATE TRIGGER IF NOT EXISTS messages_legacy_mimo_client_rewrite
BEFORE INSERT ON messages
WHEN NEW.client = 'Xiaomi MiMo / MiMo Code'
BEGIN
    INSERT INTO messages (id, session_id, client, date, ts, model, provider, router_provider, router_model, router_name, directory, project, input_tokens, fresh_input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, reasoning_tokens, total_tokens) VALUES (NEW.id, NEW.session_id, 'MiMo Code', NEW.date, NEW.ts, NEW.model, NEW.provider, NEW.router_provider, NEW.router_model, NEW.router_name, NEW.directory, NEW.project, NEW.input_tokens, NEW.fresh_input_tokens, NEW.output_tokens, NEW.cache_read_tokens, NEW.cache_create_tokens, NEW.reasoning_tokens, NEW.total_tokens) ON CONFLICT(client, id) DO UPDATE SET
		ts = CASE WHEN excluded.ts < messages.ts THEN excluded.ts ELSE messages.ts END,
		date = CASE WHEN excluded.ts < messages.ts THEN excluded.date ELSE messages.date END,
		session_id = CASE WHEN excluded.ts < messages.ts THEN excluded.session_id ELSE messages.session_id END,
		directory = CASE WHEN excluded.ts < messages.ts THEN excluded.directory ELSE messages.directory END,
		project = CASE WHEN excluded.ts < messages.ts THEN excluded.project ELSE messages.project END,
		model = excluded.model,
		provider = excluded.provider,
		router_provider = CASE WHEN excluded.router_provider != '' THEN excluded.router_provider ELSE messages.router_provider END,
		router_model = CASE WHEN excluded.router_model != '' THEN excluded.router_model ELSE messages.router_model END,
		router_name = CASE WHEN excluded.router_name != '' THEN excluded.router_name ELSE messages.router_name END,
		input_tokens = excluded.input_tokens,
		fresh_input_tokens = excluded.fresh_input_tokens,
		output_tokens = excluded.output_tokens,
		cache_read_tokens = excluded.cache_read_tokens,
		cache_create_tokens = excluded.cache_create_tokens,
		reasoning_tokens = excluded.reasoning_tokens,
		total_tokens = excluded.total_tokens;
    SELECT RAISE(IGNORE);
END`,
	// ④ sessions 兼容 trigger：同③。
	`CREATE TRIGGER IF NOT EXISTS sessions_legacy_mimo_client_rewrite
BEFORE INSERT ON sessions
WHEN NEW.client = 'Xiaomi MiMo / MiMo Code'
BEGIN
    INSERT INTO sessions (id, client, directory, project, title, parent_id, first_ts, last_ts) VALUES (NEW.id, 'MiMo Code', NEW.directory, NEW.project, NEW.title, NEW.parent_id, NEW.first_ts, NEW.last_ts) ON CONFLICT(id,client) DO UPDATE SET
	 directory=excluded.directory,
	 project=excluded.project,
	 title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE sessions.title END,
	 parent_id=excluded.parent_id,
	 first_ts=CASE WHEN sessions.first_ts=0 OR (excluded.first_ts>0 AND excluded.first_ts<sessions.first_ts) THEN excluded.first_ts ELSE sessions.first_ts END,
	 last_ts=CASE WHEN excluded.last_ts>sessions.last_ts THEN excluded.last_ts ELSE sessions.last_ts END;
    SELECT RAISE(IGNORE);
END`,
}

// migrateV4 把存量 mimocode 落库名 legacy "Xiaomi MiMo / MiMo Code"（v0.1.10
// 及之前写入，即 model.LegacyClientXiaomiMiMoCode）统一改名并折叠为
// model.ClientMiMoCode，同时创建旧名回写兼容 trigger（语句见冻结的
// v4MigrationStatements）。messages.client / sessions.client 是主键成分：
// (client,id) 与 (id,client)——改名不能是裸 UPDATE（同 id 已存在新名行时会
// 主键冲突），折叠语义见冻结说明。兼容 trigger 解决自更新二进制回滚：迁移
// 提交后若回滚到旧版，旧版继续写旧名会被 trigger 改写为新名 upsert，不会
// 重新出现旧名行或因 client 不同重复入库（否则 collect all 全量重放将使
// 同一消息形成两行、token 翻倍）。全部语句在单个事务内：任一步失败则库
// 保持 v3（数据、trigger、user_version 三者整体回滚），下一次打开时重试；
// 重试幂等（user_version 门控 + CREATE TRIGGER IF NOT EXISTS 双保险）。
func migrateV4(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range v4MigrationStatements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, stmt)
		}
	}
	if migrateV4PostTriggerHook != nil {
		if err := migrateV4PostTriggerHook(); err != nil {
			return fmt.Errorf("迁移中段注入失败: %w", err)
		}
	}
	if _, err := tx.Exec(`PRAGMA user_version = 4`); err != nil {
		return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, `PRAGMA user_version = 4`)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移事务失败: %w", err)
	}
	return nil
}

// V5ReconcileSource 是 mimocode Desktop 拆分 reconciliation 的持久化 pending
// 标记键：sync_state(client='mimocode', source=本常量) 行存在即未完成。
// cursor_value 兼作 generation：旧版二进制回滚期的旧名写入经 UPSERT 把
// generation+1 并清空游标（cursor_id），使 reconciliation 从头重跑、字典序
// 小于已推进游标的新会话不被跳过；批次游标推进与最终清除均按 generation
// CAS（见 db.MimoReconcileAdvanceCursor / MimoReconcileClearPendingCAS），
// 清除未命中（期间被重新置位）时不得宣布完成，须按新 generation 重跑。
const V5ReconcileSource = "split_reconcile_v5"

// V5ReconcileBypassSource 是 reconciliation 批事务内的 split trigger bypass
// 标志：批事务开头写入本行、提交前删除，使受控 re-key 的 'MiMo Code' 写入
// （target=Code 方向，此时源侧 Desktop 行仍在库）不被 split trigger 改写回
// Desktop 后吞掉。行仅在事务内存在（回滚即消失）；SQLite 写事务串行化保证
// 外部旧版写入不会越过该保护窗口；批外 split trigger 照常拦截。
const V5ReconcileBypassSource = "split_reconcile_bypass"

const v5ReconcilePendingUpsert = `INSERT INTO sync_state(client,source,cursor_value,cursor_id,updated_at)
VALUES('mimocode','` + V5ReconcileSource + `',1,'',datetime('now'))
ON CONFLICT(client,source) DO UPDATE SET
 cursor_value = cursor_value + 1,
 cursor_id = '',
 updated_at = datetime('now')`

// v5MigrationStatements 是 schema v5 迁移的完整冻结语句序列（MiMo Desktop
// 拆分能力），按执行顺序：① DROP v4 版 legacy trigger（改写语义不变，重建为
// 增强版）；② 增强版 legacy trigger：旧长名写入 → 按 v4 冻结语义改写为
// 'MiMo Code' upsert + 同事务重置 reconciliation pending + RAISE(IGNORE)；
// ③ split trigger：'MiMo Code' 写入且该 session 在 messages 或 sessions 已有
// 'MiMo Desktop' 行（双依据，规避引擎先 messages 后 sessions 的写序漏判）
// → 改写为 'MiMo Desktop' upsert（冲突合并语义冻结自当前 DAO 合同，同 v4
// 基准）+ RAISE(IGNORE)；④ 写入初始 pending 行；⑤ 最后 PRAGMA user_version=5。
//
// 冻结说明同 v4：trigger 内 upsert 语义为 migration-local 合同，不随当前 DAO
// 常量演进；行为正确性由 schema_v5_test 的升级链/回滚兼容测试锁定。
// 链式触发前提：trigger body 内 INSERT 是新语句，会触发下一级 trigger（与
// PRAGMA recursive_triggers=OFF 无关）——旧名 →(legacy)→ 'MiMo Code'
// →(split，session 已知 Desktop)→ 'MiMo Desktop' 两级链成立；'MiMo Desktop'
// 值不满足任何 WHEN，无环。
var v5MigrationStatements = []string{
	`DROP TRIGGER IF EXISTS messages_legacy_mimo_client_rewrite`,
	`DROP TRIGGER IF EXISTS sessions_legacy_mimo_client_rewrite`,

	// ② 增强版 legacy trigger（messages）：v4 改写语义 + 重置 pending。
	`CREATE TRIGGER IF NOT EXISTS messages_legacy_mimo_client_rewrite
BEFORE INSERT ON messages
WHEN NEW.client = 'Xiaomi MiMo / MiMo Code'
BEGIN
    INSERT INTO messages (id, session_id, client, date, ts, model, provider, router_provider, router_model, router_name, directory, project, input_tokens, fresh_input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, reasoning_tokens, total_tokens) VALUES (NEW.id, NEW.session_id, 'MiMo Code', NEW.date, NEW.ts, NEW.model, NEW.provider, NEW.router_provider, NEW.router_model, NEW.router_name, NEW.directory, NEW.project, NEW.input_tokens, NEW.fresh_input_tokens, NEW.output_tokens, NEW.cache_read_tokens, NEW.cache_create_tokens, NEW.reasoning_tokens, NEW.total_tokens) ON CONFLICT(client, id) DO UPDATE SET
		ts = CASE WHEN excluded.ts < messages.ts THEN excluded.ts ELSE messages.ts END,
		date = CASE WHEN excluded.ts < messages.ts THEN excluded.date ELSE messages.date END,
		session_id = CASE WHEN excluded.ts < messages.ts THEN excluded.session_id ELSE messages.session_id END,
		directory = CASE WHEN excluded.ts < messages.ts THEN excluded.directory ELSE messages.directory END,
		project = CASE WHEN excluded.ts < messages.ts THEN excluded.project ELSE messages.project END,
		model = excluded.model,
		provider = excluded.provider,
		router_provider = CASE WHEN excluded.router_provider != '' THEN excluded.router_provider ELSE messages.router_provider END,
		router_model = CASE WHEN excluded.router_model != '' THEN excluded.router_model ELSE messages.router_model END,
		router_name = CASE WHEN excluded.router_name != '' THEN excluded.router_name ELSE messages.router_name END,
		input_tokens = excluded.input_tokens,
		fresh_input_tokens = excluded.fresh_input_tokens,
		output_tokens = excluded.output_tokens,
		cache_read_tokens = excluded.cache_read_tokens,
		cache_create_tokens = excluded.cache_create_tokens,
		reasoning_tokens = excluded.reasoning_tokens,
		total_tokens = excluded.total_tokens;
    INSERT INTO sync_state(client,source,cursor_value,cursor_id,updated_at)
    VALUES('mimocode','split_reconcile_v5',1,'',datetime('now'))
    ON CONFLICT(client,source) DO UPDATE SET
     cursor_value = cursor_value + 1,
     cursor_id = '',
     updated_at = datetime('now');
    SELECT RAISE(IGNORE);
END`,
	// ② 增强版 legacy trigger（sessions）。
	`CREATE TRIGGER IF NOT EXISTS sessions_legacy_mimo_client_rewrite
BEFORE INSERT ON sessions
WHEN NEW.client = 'Xiaomi MiMo / MiMo Code'
BEGIN
    INSERT INTO sessions (id, client, directory, project, title, parent_id, first_ts, last_ts) VALUES (NEW.id, 'MiMo Code', NEW.directory, NEW.project, NEW.title, NEW.parent_id, NEW.first_ts, NEW.last_ts) ON CONFLICT(id,client) DO UPDATE SET
	 directory=excluded.directory,
	 project=excluded.project,
	 title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE sessions.title END,
	 parent_id=excluded.parent_id,
	 first_ts=CASE WHEN sessions.first_ts=0 OR (excluded.first_ts>0 AND excluded.first_ts<sessions.first_ts) THEN excluded.first_ts ELSE sessions.first_ts END,
	 last_ts=CASE WHEN excluded.last_ts>sessions.last_ts THEN excluded.last_ts ELSE sessions.last_ts END;
    INSERT INTO sync_state(client,source,cursor_value,cursor_id,updated_at)
    VALUES('mimocode','split_reconcile_v5',1,'',datetime('now'))
    ON CONFLICT(client,source) DO UPDATE SET
     cursor_value = cursor_value + 1,
     cursor_id = '',
     updated_at = datetime('now');
    SELECT RAISE(IGNORE);
END`,

	// ③ split trigger（messages）：session 已知 Desktop 时 'MiMo Code' 写入
	// 改写为 'MiMo Desktop'（不置 pending——正常 CLI 写入高频，pending 只由
	// 旧名链与 v5 migration 置位）。
	`CREATE TRIGGER IF NOT EXISTS messages_mimo_split_rewrite
BEFORE INSERT ON messages
WHEN NEW.client = 'MiMo Code'
 AND NOT EXISTS(SELECT 1 FROM sync_state WHERE client='mimocode' AND source='split_reconcile_bypass')
 AND (EXISTS(SELECT 1 FROM messages WHERE session_id = NEW.session_id AND client = 'MiMo Desktop')
   OR EXISTS(SELECT 1 FROM sessions WHERE id = NEW.session_id AND client = 'MiMo Desktop'))
BEGIN
    INSERT INTO messages (id, session_id, client, date, ts, model, provider, router_provider, router_model, router_name, directory, project, input_tokens, fresh_input_tokens, output_tokens, cache_read_tokens, cache_create_tokens, reasoning_tokens, total_tokens) VALUES (NEW.id, NEW.session_id, 'MiMo Desktop', NEW.date, NEW.ts, NEW.model, NEW.provider, NEW.router_provider, NEW.router_model, NEW.router_name, NEW.directory, NEW.project, NEW.input_tokens, NEW.fresh_input_tokens, NEW.output_tokens, NEW.cache_read_tokens, NEW.cache_create_tokens, NEW.reasoning_tokens, NEW.total_tokens) ON CONFLICT(client, id) DO UPDATE SET
		ts = CASE WHEN excluded.ts < messages.ts THEN excluded.ts ELSE messages.ts END,
		date = CASE WHEN excluded.ts < messages.ts THEN excluded.date ELSE messages.date END,
		session_id = CASE WHEN excluded.ts < messages.ts THEN excluded.session_id ELSE messages.session_id END,
		directory = CASE WHEN excluded.ts < messages.ts THEN excluded.directory ELSE messages.directory END,
		project = CASE WHEN excluded.ts < messages.ts THEN excluded.project ELSE messages.project END,
		model = excluded.model,
		provider = excluded.provider,
		router_provider = CASE WHEN excluded.router_provider != '' THEN excluded.router_provider ELSE messages.router_provider END,
		router_model = CASE WHEN excluded.router_model != '' THEN excluded.router_model ELSE messages.router_model END,
		router_name = CASE WHEN excluded.router_name != '' THEN excluded.router_name ELSE messages.router_name END,
		input_tokens = excluded.input_tokens,
		fresh_input_tokens = excluded.fresh_input_tokens,
		output_tokens = excluded.output_tokens,
		cache_read_tokens = excluded.cache_read_tokens,
		cache_create_tokens = excluded.cache_create_tokens,
		reasoning_tokens = excluded.reasoning_tokens,
		total_tokens = excluded.total_tokens;
    SELECT RAISE(IGNORE);
END`,
	// ③ split trigger（sessions）。
	`CREATE TRIGGER IF NOT EXISTS sessions_mimo_split_rewrite
BEFORE INSERT ON sessions
WHEN NEW.client = 'MiMo Code'
 AND NOT EXISTS(SELECT 1 FROM sync_state WHERE client='mimocode' AND source='split_reconcile_bypass')
 AND (EXISTS(SELECT 1 FROM sessions WHERE id = NEW.id AND client = 'MiMo Desktop')
   OR EXISTS(SELECT 1 FROM messages WHERE session_id = NEW.id AND client = 'MiMo Desktop'))
BEGIN
    INSERT INTO sessions (id, client, directory, project, title, parent_id, first_ts, last_ts) VALUES (NEW.id, 'MiMo Desktop', NEW.directory, NEW.project, NEW.title, NEW.parent_id, NEW.first_ts, NEW.last_ts) ON CONFLICT(id,client) DO UPDATE SET
	 directory=excluded.directory,
	 project=excluded.project,
	 title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE sessions.title END,
	 parent_id=excluded.parent_id,
	 first_ts=CASE WHEN sessions.first_ts=0 OR (excluded.first_ts>0 AND excluded.first_ts<sessions.first_ts) THEN excluded.first_ts ELSE sessions.first_ts END,
	 last_ts=CASE WHEN excluded.last_ts>sessions.last_ts THEN excluded.last_ts ELSE sessions.last_ts END;
    SELECT RAISE(IGNORE);
END`,

	v5ReconcilePendingUpsert,

	`PRAGMA user_version = 5`,
}

// migrateV5PostStatementsHook 仅供测试注入：在全部 v5 语句执行成功之后、
// PRAGMA user_version 之前执行，返回错误时整个迁移事务回滚（trigger、pending
// 行、版本号三者整体回滚，不留半套）。生产恒为 nil。
var migrateV5PostStatementsHook func() error

// migrateV5 赋予库 MiMo Desktop 拆分能力：重建 legacy trigger 为增强版
// （改写语义不变 + 旧名写入重置 reconciliation pending）、创建 split
// trigger（session 已知 Desktop 时 'MiMo Code' 写入改写为 'MiMo Desktop'）、
// 写入初始 reconciliation pending（engine 发现后自动执行全量无损重归属，
// 独立于普通增量 cursor）、最后提升 user_version=5。单事务：任一步失败整体
// 回滚保持 v4，重试幂等（user_version 门控 + DROP/IF NOT EXISTS）。
func migrateV5(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	lastIdx := len(v5MigrationStatements) - 1
	for i, stmt := range v5MigrationStatements {
		if i == lastIdx {
			// 版本号最后设置：此前全部语句成功。
			if migrateV5PostStatementsHook != nil {
				if err := migrateV5PostStatementsHook(); err != nil {
					return fmt.Errorf("迁移中段注入失败: %w", err)
				}
			}
		}
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, stmt)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移事务失败: %w", err)
	}
	return nil
}

// migrateV6PostAlterHook 仅供测试注入：在两条 ALTER 全部成功后、PRAGMA
// user_version 之前执行，返回错误时整个迁移事务回滚（验证中段失败原子性——
// ALTER 若不在事务内，注入失败后列已存在，重试会报 duplicate column）。
// 生产恒为 nil。
var migrateV6PostAlterHook func() error

// migrateV6 为 sessions 加两列：title_source（非空约束，默认空字符串，值域见
// model.TitleSource* 常量）与 title_index_ts（INTEGER NOT NULL DEFAULT 0，已应用
// 索引记录的 updated_at UnixNano）。存量行保持零值（来源未知/无已应用索引记录）：
// 首次 Codex 标题同步以有效索引覆盖命中行、未命中保留原值；title_index_ts 使
// 索引截断/重建回旧快照时已同步的新标题不被旧记录倒退（严格大于才覆盖）。
// 不做数据回填（回填是运行期同步步骤的职责，迁移只扩 schema）。
// 单事务：任一步失败保持 v5，下一次打开重试；重试幂等（user_version 门控）。
func migrateV6(db *sql.DB) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN title_source TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN title_index_ts INTEGER NOT NULL DEFAULT 0`,
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, stmt)
		}
	}
	if migrateV6PostAlterHook != nil {
		if err := migrateV6PostAlterHook(); err != nil {
			return fmt.Errorf("迁移中段注入失败: %w", err)
		}
	}
	if _, err := tx.Exec(`PRAGMA user_version = 6`); err != nil {
		return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, `PRAGMA user_version = 6`)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移事务失败: %w", err)
	}
	return nil
}

// migrateV7PostAlterHook 供迁移中段注入失败（测试验证原子性）。
var migrateV7PostAlterHook func() error

// migrateV7 为 messages 加 duration_ms 列（估算时长，0=未记录）。语句为
// migration-local 冻结字面量：不随运行期 DAO 演进，行为由升级合同测试锁定。
// 单事务：ALTER 后、版本号提升前注入失败则整体回滚保持 v6；重试幂等
// （user_version 门控）。
func migrateV7(db *sql.DB) error {
	stmts := []string{
		`ALTER TABLE messages ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0`,
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, stmt)
		}
	}
	if migrateV7PostAlterHook != nil {
		if err := migrateV7PostAlterHook(); err != nil {
			return fmt.Errorf("迁移中段注入失败: %w", err)
		}
	}
	if _, err := tx.Exec(`PRAGMA user_version = 7`); err != nil {
		return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, `PRAGMA user_version = 7`)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移事务失败: %w", err)
	}
	return nil
}

// migrateV8PostAlterHook 仅供测试注入：在 ALTER/INDEX 成功后、PRAGMA 之前执行，
// 用于验证失败整体回滚（回滚后库保持 v7、列与索引均不存在）。
var migrateV8PostAlterHook func() error

// migrateV8 为 messages 与 sessions 加 agent_parent_id 列并建索引（Codex
// 子代理归因家族匹配；存量行保持空串=主会话/未知，不做数据回填——重采自然
// 补齐是既定范围选择）。sessions 侧是家族关系的权威来源：即使子代理本身没有
// 可入库消息（如中间层代理），其会话元数据仍携带父关系，保证多层家族的父链
// 不断裂；messages 侧冗余用于归因匹配时直接取用。v8 语句为 migration-local
// 冻结字面量，不随运行期 DAO 演进。
func migrateV8(db *sql.DB) error {
	stmts := []string{
		`ALTER TABLE messages ADD COLUMN agent_parent_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX idx_messages_agent_parent ON messages(agent_parent_id)`,
		`ALTER TABLE sessions ADD COLUMN agent_parent_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX idx_sessions_agent_parent ON sessions(agent_parent_id)`,
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, stmt)
		}
	}
	if migrateV8PostAlterHook != nil {
		if err := migrateV8PostAlterHook(); err != nil {
			return fmt.Errorf("迁移中段注入失败: %w", err)
		}
	}
	if _, err := tx.Exec(`PRAGMA user_version = 8`); err != nil {
		return fmt.Errorf("执行 SQL 失败: %w\nSQL: %s", err, `PRAGMA user_version = 8`)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移事务失败: %w", err)
	}
	return nil
}
