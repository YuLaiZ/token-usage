# 架构设计

> 简体中文 | [English](architecture.md)

## 快速概览

**定位**：本地 LLM 使用数据统计工具，采集、分析和查询各 AI 客户端的 token 使用情况。单二进制分发，支持 macOS 与 Windows。

**技术栈**：

| 层 | 组件 |
|----|------|
| 语言 | Go |
| CLI | `spf13/cobra` |
| 配置 | `spf13/viper` + `pelletier/go-toml/v2`（读取 TOML 注释；`config set`/TUI 保存会完整重写配置，不保留注释） |
| 数据库 | `modernc.org/sqlite`（纯 Go SQLite，无需 CGO） |
| 文件监控 | `fsnotify/fsnotify` |
| 文件锁 | `gofrs/flock` |
| TUI | `charmbracelet/bubbletea` + `bubbles` + `lipgloss` |

**采集粒度**：消息/API 请求级。每次实际模型调用独立入库为一条 `messages` 行，不再按会话聚合 token。

**核心模块**：

| 目录 | 职责 |
|------|------|
| `cmd/token-usage/` | 程序入口（`main.go`，仅装配 root cmd 并 `Execute`；error → 退出码 1） |
| `internal/buildinfo/` | 规范化版本与构建元数据（`Current()`/`Info.Short()`/`Info.Detail()`，供 `version` 命令与 `--version` flag 复用同一份快照） |
| `internal/cli/` | Cobra 命令组装配（config/collect/query/errors/watch/doctor/daemon/serve/update/version、内置 help/completion + Hidden `_run`/`_serve-run`/`_update-helper`/`_update-cleanup`） |
| `internal/configapp/` | 配置应用层：`ApplyConfig` 在 control lock 内原子编排（revision 保护、写盘、自启同步、动作建议）；`AnalyzeConfigEffects` 影响矩阵 |
| `internal/runtimecfg/` | 配置解析边界：`LoadEffectiveConfig`（展开 `~`、补默认值、补 registry 默认路径）、`ValidateUserConfig`、用户层 snapshot |
| `internal/config/` | 用户配置读写、dotted key get/set、默认模板。`[query]` 段以 raw 载体原样保留（`RawQuery` 与互斥的 `RawQueryTopLevelIssues`），全局加载链不做 query 语义校验 |
| `internal/querydef/` | 纯函数解析器：raw query 状态 → 已校验只读定义（内置维度、子查询、组合查询、默认视图与 `[query.output]` 列布局）；提供一次完整 `Parse` 与两个互相隔离错误的局部入口（`ParseViews` 只读视图定义、`ParseOutputLayout` 只读输出布局，共享顶层问题共同前置）；错误为结构化 `ValidationError` 诊断（稳定路径 + 封闭类别集合）。不读文件不碰 DB，`internal/config` 不依赖它 |
| `internal/control/` | 进程控制层：control lock、`Manager` 的 Start/Stop/Restart/Inspect、父子 control lease |
| `internal/daemon/` | 守护进程主体：daemon lock、PID、detached spawn、`startupCoordinator`（monitor ready → catch-up → 中断结案），以及跨代保留的 `daemon-observation.json` 退出证据（active、停止意图、最近退出），在启动与退出边界写入 |
| `internal/daemonstatus/` | 供 `daemon status` 与 `GET /api/daemon-status` 共用的读端采集状态判定：当前实例阶段、来自 observation 文件与未结案监控中断的中断证据、补采状态；纯判定，不写文件、不写数据库 |
| `internal/runmeta/` | 守护进程元数据协议：PID 文件、runtime-state JSON 与 `daemon-observation.json`（原子替换；observation 文件不随旧代清理） |
| `internal/fileutil/` | 跨平台「完整文件替换」`ReplaceCompleteFile` 与 temp 清理 |
| `internal/service/` | 跨平台开机自启服务定义管理（macOS launchd / Windows 注册表），定义层与运行层解耦 |
| `internal/update/` | 自更新核心（非 CLI）：版本解析、平台资产映射、`SHA256SUMS` 清单、GitHub Release 查询、下载、来源校验、安装编排。不依赖 `internal/cli` |
| `internal/model/` | 数据模型（Message、Session、SyncCursor、RouterLog 等） |
| `internal/db/` | SQLite 连接、Schema 迁移、各表 DAO |
| `internal/collector/` | 采集引擎（10 个 client collector + CC Switch router adapter） |
| `internal/engine/` | 采集编排（依赖装配、主循环、事务化写入、重试、结果校验） |
| `internal/analyzer/` | 守护进程实时监控（JSONL watcher、SQLite poller、debounce、串行化锁） |
| `internal/querier/` | 查询引擎（从 messages 实时聚合） |
| `internal/web/` | 本地 Web 服务——用量数据只读、唯一写路径是配置保存；含内嵌静态资源与 JSON 接口，图表由前端按数值行自绘 |
| `internal/serve/` | 本地 Web 服务共用生命周期层：`serve.json` 状态文件、三把生命周期文件锁、`/api/meta` 探活与后台停止/启动编排；供 `serve` 命令族与 `update` 共用 |
| `internal/charts/` | 遗留 SVG 图表包；本地 Web 服务图表改为前端自绘后已无 Go 代码引用 |
| `internal/fmtx/` | 用量统计页变化值共用的显示格式化 |
| `internal/ui/` | 双语输出助手（`Bi`）、按显示宽度对齐的框线表格，以及 `query`/`watch`/本地 Web 服务共用的查询输出列注册表 |
| `internal/tui/` | 配置交互编辑 TUI（bubbletea；保存经 `ApplyConfig`） |
| `internal/logger/` | 基于 log/slog，按天轮转，自动清理 |

**数据源**：

| 客户端 | 数据源类型 | 默认路径 |
|--------|-----------|---------|
| Claude Code/Desktop | JSONL（全量按文件扫描）；Desktop entrypoint 家族（`claude-desktop`、`claude-desktop-3p`、`local-agent`、`local_agent`）归 `Claude Desktop`，其他值归 `Claude Code`；同一文件混合 entrypoint 时任一行 Desktop 即整份归 Desktop | `~/.claude/projects`，以及 `<Claude 数据目录>/local-agent-mode-sessions` 下的 Desktop Cowork transcript |
| OpenCode | SQLite，按表布局自动适配：2.x 前的 `message` + `event` 双源或 2.x 的 `session_message` + `session_v2`（两表同存判定为 V2；每次扫描探测布局） | `~/.local/share/opencode/opencode.db` |
| Codex | SQLite state DB（token 主源）+ rollout JSONL（明文或压缩 `*.jsonl.zst`；辅助源，解析层重播去重，压缩形态经 zstd 流式解码） | `~/.codex`、`~/.codex/sessions` |
| WorkBuddy | JSONL（主源）+ SQLite（逐会话元数据：title、自定义标题、cwd、mode、is_playground、expert_id） | `~/.workbuddy/projects`、`~/.workbuddy/workbuddy.db` |
| ZCode | SQLite | `~/.zcode/cli/db/db.sqlite` |
| Zhipu-AutoClaw | JSONL（全量按文件扫描） | `~/.openclaw-autoclaw/agents` |
| MiMo Code + MiMo Desktop（共用同一数据库） | SQLite；按 `session.version` 区分产品归属（严格 `desktop-<hash>` → MiMo Desktop，其余全部 → MiMo Code） | `~/.local/share/mimocode/mimocode.db` |
| DeepSeek Harness (DSH) | 拼接 zstd 帧的 JSONL（全量按文件扫描）；会话 header 带 cwd/parentSession/isSeeded，assistant 记录带四桶 usage；同时读取带完整用量的 `plugin:*` 记录（路由有值时参与归属；插件写入会话日志的用量并入 DSH 总量）；读取有效的 `compaction/summary` 记录（上下文压缩摘要；手动 `/compact` 与自动压缩同规则；每条有效摘要单独计一次请求，并入 DSH 总量） | `~/.dsh/sessions` |
| Antigravity App / CLI / IDE | JSONL transcript（周期全量按文件扫描）+ 伴生 SQLite 原生库（精确模型与耗时） | `~/.gemini/antigravity`、`~/.gemini/antigravity-cli`、`~/.gemini/antigravity-ide` |
| Gemini CLI | 整文件 JSON 或追加式 JSONL，周期轮询时复用未变化会话的解析结果 | `~/.gemini/tmp` |

> **Antigravity 伴生目录**：三个路径键（`app_dir`/`cli_dir`/`ide_dir`）各自独立——装了哪端就配哪端，未安装的端保留默认值即可，目录不存在会被静默跳过。`cli_dir` 之外，只要 `cli_dir` 的末段目录名是 `antigravity-cli`，采集器还会自动纳入同层的 `antigravity-acp` 目录；仅当 `cli_dir` 为默认值 `~/.gemini/antigravity-cli` 时，额外自动发现 `~/.cc-switch/agy/*/antigravity-cli` 与 `<t3_home>/{userdata,dev}/providers/antigravity/*/antigravity-acp`（`<t3_home>` 取环境变量 `T3CODE_HOME` 与 `~/.t3`）。这些目录的会话全部归 `Antigravity CLI`；升级备份目录 `antigravity-backup` 永不扫描。

> **OpenCode 2.x 状态**：V2 读取路径经合成测试数据验证，并对照 OpenCode 2.0.28 源码核实了 `session_v2` 列结构、迁移行为、event 用法与 token 结构。OpenCode 2 的 `TokenUsage` 无 `total` 字段，因此 `tokens.total` 键缺失或为 `null` 的终态 V2 消息按上游聚合公式回退 total（input + output + reasoning + cache read + cache write）；键存在时直取源报值（源报 0 按 0 入账）。边界行为：无日期的增量采集在发现布局转换时执行全量兜底并重建 message 游标；显式日期采集保持其日期范围，从不写布局标记、不推进游标。

> **Codex 压缩 rollout**：Codex 本地历史压缩把 7 天未动的 rollout 变为 `*.jsonl.zst` 并删除原文件，state DB 仍指向明文逻辑路径。两条发现路径都接受双形态：目录全扫按同逻辑名去重读取（双形态并存时只读 `.jsonl`——它是 Codex 正在追加的那份），state DB 的 `rollout_path` 按磁盘上实际存在的兄弟形态解析。支持范围以 Codex 0.162.0 实测的单帧 zstd 格式为准（该 feature 上游仍在开发中）；其他压缩布局不在处理范围。

> **Claude 多账号会话目录**：在 `projects_dir`（唯一配置根，语义不变）之外，Claude 采集器自动发现 CC Switch 的各账号会话根 `~/.cc-switch/claude-accounts/*/config/projects`。CC Switch 4.0.21 的多账号「Open Terminal」把 `CLAUDE_CONFIG_DIR` 固定到各账号目录，这些会话的 JSONL 写在那里而非 `~/.claude/projects`。daemon 的文件 watcher 在 `projects_dir` 之外同时监视账号根（`~/.cc-switch/claude-accounts`），账号会话的追加在运行期即触发增量采集，daemon 运行中新创建的账号目录由 watcher 动态接管。账号目录随账号增删生灭；零匹配静默跳过，非目录匹配项跳过，同时被配置根与发现面覆盖的文件只读一次（路径级去重）。覆盖边界：仅覆盖 CC Switch 布局——按其他手动配置的 `CLAUDE_CONFIG_DIR` 位置写入的会话不在发现范围。

> **Claude Desktop Cowork 会话**：除 projects 根下的 Code tab JSONL 外，Claude 采集器还扫描 `<Claude 数据目录>/local-agent-mode-sessions/<账号>/<profile>/` 下的 Desktop Cowork transcript——既有 `session/<id>.jsonl` 形态（短名会话目录），也有 `local_<uuid>/.claude/projects/<cwd 编码>/<id>.jsonl` 形态（同一会话目录可含多个 transcript）。只有受控 `.claude/projects/...` 布局（`.claude` 之前恰好三段）内的 transcript 才被采集；`audit.jsonl`、`usage-ledger/*.ndjson`、`uploads/*.jsonl`、`skills-plugin/` 被排除。会话元数据（`id`/`title`/`directory`/`project`）来自会话目录级映射 JSON（`folderMountNames` 提供 `project`，缺失时留空）；损坏映射整目录跳过并计入部分失败（该轮不写日期完成记录，映射修复后会重试），无映射以文件名兜底、标题留空。同一 `cliSessionId` 可能有多份现存 transcript（不同 profile 或会话目录共享同一个会话 ID）。采集器在写入前按逻辑会话 ID 分组：全扫、启动补采与 `ChangedFile` 都把同一组现存文件放在一起，按绝对路径字典序核对，以第一份实际产出用量（带非零 usage 的 assistant 行）的文件提供会话元数据，其余副本只贡献消息、不产出会话行；候选范围包含按文件名兜底的无映射副本。组内有多份现存文件时整组重读，来源裁决基于完整 transcript（与请求日期无关），因此同一组文件的标题与项目不会因采集入口、门状态或日期过滤而变化；日期采集只过滤本轮写入的用量，不会改选副本。来源副本在请求日期内没有消息、而同组其他副本有消息待入库时，用来源副本的完整会话骨架生成会话行（消息仍按日期筛选），避免空库首次按日期采集只写消息、不写会话行。组内只有一份时继续使用跳过门。无用量副本因此无法借同 id 的消息覆盖有效副本的标题与项目。映射晚于 transcript 落盘是常态：跳过门命中时经会话元数据 UPDATE-only 通道同时补齐会话行与消息行的 `directory`/`project`，重读文件时消息 UPSERT 也会补齐原本为空的归因，保证会话列表与按项目汇总的用量口径一致。Cowork 会话一律归 `Claude Desktop`，不依赖 entrypoint。覆盖边界：本地落盘布局零配置自动发现；1P macOS Cowork 暂时无本地样本，Desktop Chat tab 仅云端不采集，Cowork 子代理一期不采。

**路由中间件**：

- **CC Switch**（`RouterAdapter`）：查询 CC-Switch 的 `proxy_request_logs` + `providers` 表，为 messages 回填真实 provider/model。归因分两条路径：Claude 系日志（`app_type` 为 `claude`/`claude-desktop`）按 `message_id` 匹配；Codex proxy 日志（`app_type` 为 `codex`、`data_source='proxy'`）按 session ID 加 300s 时间窗匹配（CC Switch 给 Codex session ID 加 `codex_` 前缀，剥掉即 rollout 文件名 UUID；`codex_session` 同步行无路由价值、被排除）。其他客户端的原始日志仍写入 `raw_router_logs` 但不参与消息级归因。Claude 系另有跨 client 兜底：一条消息被改判到另一侧（旧行已随收敛删除）后，按旧 `app_type` 晚到的日志在精确匹配落空时仍会回填到同 `message_id` 唯一保留的那一行，只填空列、不新建行。

## 数据流

`messages` 是 token 的唯一真相源，`sessions` 只保存元数据（directory/project/title/title_source/title_index_ts/parent_id/first_ts/last_ts），不存储 token 列。`title_source` 记录 Codex 会话标题的来源（`index`＝Codex 标题索引、`native`＝state DB/rollout 解析、`fallback`＝子线程稳定兜底），驱动来源优先级合并，防止重采把 App 改名标题打回 prompt 标题。`title_index_ts` 记录已应用索引记录的 `updated_at`：索引行仅在记录时间严格更新时覆盖，索引截断/重建后暂时只含旧快照也不会把已同步标题倒退。查询从 `messages` 实时聚合，不依赖物化汇总表。

```mermaid
graph TB
    A[10 个客户端会话数据源] --> C[Collectors]
    R[CC Switch SQLite] --> RA[RouterAdapter]
    C --> M[(messages token 唯一真相)]
    C --> S[(sessions metadata)]
    RA --> RR[(raw_router_logs)]
    RR --> M
    M --> Q[querier 实时聚合]
    S --> Q
    SS[(sync_state)] --> C
    SS --> RA
```

**说明**：

- Collectors 读取 10 个客户端源，输出 `[]model.Message` + `[]model.Session`，在单事务内写入 `messages` 和 `sessions`。
- RouterAdapter 读取 CC Switch SQLite，输出 `[]model.RouterLog`，写入 `raw_router_logs`；随后查询归因——Claude 系按 `message_id`、Codex 按 session ID 加 300s 时间窗——把 `router_provider/router_model/router_name` 回填到 `messages`。对已配置 router 且支持归因的 client，其采集轮在 messages 入库后同样基于已入库的 `raw_router_logs` 行重算归因（Claude 按 `message_id`；Codex 对触达的 session 查两侧全量——该 session 的全部 proxy 行与全部 Codex messages——任何后续触达该 session 的采集轮都能修复跨日交错）——不限于 CLI 日期模式，daemon 轮因此覆盖「router 日志先入库、message 后入库」的交错。
- `sync_state` 记录每个 client 各 source 的增量游标，collector 和 router adapter 各自读写自己的 source。另有一个内部键存于此：OpenCode 布局标记（`client='opencode'`、`source='opencode_layout'`）以 cursor_value 1/2（V1/V2）记录最近一次成功提交的增量采集所对应的表布局，布局切换据此检出，并与消息、游标在同一写事务内原子提交。
- 全量采集（`collect all`）传入 `Dates=nil`，不使用 `collection_log` 的日期去重；`messages` 按 `(client, id)` UPSERT，因此可安全重复扫描。
- collector 部分源失败时，已成功解析的消息、会话和 router 数据仍事务落库，但不写 `collection_log`、不解决历史错误、不推进 `sync_state`；后续普通采集或 retry 会按幂等 UPSERT 重放仍有缺口的区间。
- 查询层（querier）直接 JOIN `messages`（+ `sessions` 元数据）实时聚合，无中间汇总表。全部分组视图共用一条维度化管线（维度 → 原始聚合 → alias 合并、大小写折叠后的复合键 → 稳定排序 → 表格），末行输出同一日期范围独立聚合的 `Total / 总计`；会话明细与总览摘要不追加。用量统计页（`/api/dashboard`）、默认/具名/group 查询及对应 `watch`（目标展开为多于一个维度表时）、`query session` 与 `watch --by session` 共享一次区间扫描（`AggSpec`/`ScanRange`）：始终计算区间总计，并按调用方声明的规格产出所需结果——dashboard 声明维度、日期×小时矩阵与会话，普通多表查询只声明维度，会话入口只声明会话；未声明的类型不加载、不查询。单个维度表、`summary` 与 `heatmap` 仍走逐视图 SQL 聚合，因为实测更快。分组键不区分大小写（Unicode 简单折叠，与 `strings.EqualFold` 同一等价语义）：仅大小写不同的值合并为一行，行内代表拼写取组内请求数最多的变体（平手取字节序最小拼写）——例外是 `model` 行恒以大写显示（显示键经 `strings.ToUpper` 归一；其分组值取 `router_model` 非空优先、客户端源 `model` 兜底，与 provider 维度同构，原始请求 id 保留在 `messages.model` 列）。供应商别名在组合键形成前合并行，精确键未命中时按大小写不敏感（`EqualFold`）兜底查找，不回写 `messages`。每张表的指标列由同一组按全局 `[query.output]` 布局解析出的有序指标描述符渲染（默认七列；`cache_create`、`avg_dur`、`speed` 可选但默认隐藏）——表头、分组行、总计行与会话行遍历同一描述符，`cache_hit` 始终读取含 `cache_create` 的完整聚合值，布局只改显示，不改统计、排序与总计。
- 裸 `query` 执行 `[query]` 配置的默认对象（未配置回退 client）；`query <name>` 在根命令上按位置参数分派到具名子查询/组合查询，与显式写法 `query custom <name>` 共用同一条具名执行链；`query list` 只依据已解析定义渲染配置视图，绝不打开数据库。定义名称为小写标识符，不能与 `client`/`model`/`provider`/`project`/`session`/`summary`/`day`/`month`/`hour`/`weekday`/`heatmap`/`custom`/`list` 冲突。语义校验只发生在这些路径（默认、直接/显式具名、list）与 TUI 保存前，由 `internal/querydef` 完成完整解析——无关的视图定义错误不阻塞九个受布局影响的静态表格命令，它们经隔离的 `ParseOutputLayout` 入口解析布局（合法布局仍生效；`query.output` 自身在开库前使它们失败；顶层 query 问题静默回退默认列）。`query summary` 不读取布局。query 配置无效不会阻塞采集、`daemon status`、守护进程本体、`config set` 与 `config show`，它们继续透传并原样写回问题项。
- Codex rollout 解析器仅在事件含有效 `total_token_usage` 时，以同一 `limit_id` 最近签名或紧邻 token 事件的完整 `(total,last)` 签名识别重播；不做全表去重，以保留合法计数器重置。去重只影响本次内存解析，不会自动清理既有数据库中的历史重复消息。

## 数据库表

Schema 位于 `internal/db/schema.go` 的 `migrateV1`（user_version=1）。

| 表 | 用途 |
|----|------|
| `messages` | token 账本主表，按 (client, id) 主键存逐请求 token |
| `sessions` | 会话元数据（client/directory/project/title/title_source/title_index_ts/parent/时间），不含 token 列 |
| `sync_state` | 增量同步游标，按 (client, source) 存 cursor_value + cursor_id |
| `raw_router_logs` | 路由中间件 staging 表，存原始 RouterLog 用于归因回填 |
| `collection_log` | 采集完成记录，按 (date, source) 标记已采集日期与消息数 |
| `collection_errors` | 采集失败记录，带 retry_count/resolved 状态 |
| `file_scan_log` | 文件扫描断点（mtime/size/last_line_offset） |
| `raw_client_sessions` | 旧版 session staging 表，当前生产路径不使用 |

### Schema 迁移

`user_version` 门控向前迁移，每个迁移单事务提交：v2 重建 `file_scan_log` 为 startup 跳过门状态表；v3 为 `raw_router_logs` 加 `data_source` 列（区分 proxy 直录与 `codex_session` 同步行）；v4 把 `messages` 与 `sessions` 中存量 mimocode client 从 legacy 长名 `Xiaomi MiMo / MiMo Code` 改名为 `MiMo Code`；v5 增加 MiMo Desktop 拆分能力：重建 legacy trigger 并附加副作用（旧名写入同时重置拆分 reconciliation pending 标记）、创建 split trigger（会话已知 Desktop 时把 `MiMo Code` 写入改写为 `MiMo Desktop`）、写入初始 reconciliation pending，最后才把 `user_version` 提升到 5；v6 为 `sessions` 加 `title_source`（NOT NULL，存量行默认 `''` 表示来源未知）与 `title_index_ts`（NOT NULL，默认 0）两列，承载 Codex 标题来源优先级合并与索引记录防倒退时间戳——不做数据回填，运行期标题同步负责填充索引命中行并回填存量空标题子线程的稳定兜底；v7 为 `messages` 加 `duration_ms`（NOT NULL，默认 0 = 未记录）承载逐请求估算时长——同样不做数据回填，v7 之前采集的行保持 0，源文件被重新读取时自然补齐。v4 与 v5 同属一个 v0.1.11。由于 `client` 是两表主键成分，v4 不是裸 UPDATE：先按与 DAO upsert 相同的 `ON CONFLICT` 语义把 legacy 行折叠进 `MiMo Code` 行（同 id 新旧名并存时确定性合并——不报主键冲突、token 不重复计数），删除 legacy 行，再创建两个持久化 `BEFORE INSERT` trigger 把旧版回滚二进制写入的 legacy 名改写为 `MiMo Code` upsert，最后才把 `user_version` 提升到 4。

### Client 身份

mimocode 数据源产生两个正式 client：`MiMo Code`（CLI）与 `MiMo Desktop`（桌面应用），与 Claude Code/Claude Desktop 在单一 `mimocode` 配置键下的模式一致（config.toml、CLI 参数与配置 TUI——配置界面只显示配置键，不显示 client 名）。归属按共用 SQLite 库的 `session.version` 判定（`model.MiMoSessionClient`）：严格 `desktop-<hex-hash>` 归 `MiMo Desktop`；其余一切形态——`0.x` CLI 版本、`2.1.x` 序列、空值与未见过的形态——归 `MiMo Code`；provider/model 永不参与。v5 升级后会在下一次 mimocode 采集（包括 daemon 启动补采）自动执行可恢复、无损的 reconciliation，按上述规则重归属存量行（分批执行，每批单事务：合并另一侧历史行 → upsert 当前源值 → 删除已合并源侧行 → 推进 pending 游标 → 提交；源库中已消失的会话保持库内身份不动）。此后每个 mimocode 写批次还会按本轮触达会话的目标 client，先合并另一侧全部历史、再写当前值并在同一事务删除源侧；Desktop→Code 方向由 split-trigger bypass 保护，因此 session.version 双向变化都不会留下 `(client,id)` 双侧行或 token 双计。显式 `collect all --client mimocode` 会重新置 pending 并完整重跑 assignments reconciliation，包括源消息已删除的会话。query 可以安装迁移，但不会读取 MiMo 源库，因此会保留 pending 等待下一次 mimocode 采集。回滚兼容经「旧长名 → `MiMo Code` → `MiMo Desktop`」trigger 链生效，旧名写入会重置 pending 标记使回滚期在下一次 mimocode 采集时自愈。旧长名仅以 `model.LegacyClientXiaomiMiMoCode` 形式存在于迁移、兼容 trigger 与防御性展示兜底中，不是当前 client 名。

`antigravity` 数据源遵循同一「一键多 client」模式，产生三个正式 client——`Antigravity App`、`Antigravity CLI` 与 `Antigravity IDE`：按会话所属数据根目录（`app_dir`/`cli_dir`/`ide_dir`）归属显示名，`collect --client antigravity` 一次采集三端，`query client` 分别展示。多端副本按有效请求数 → 最新时间 → App > CLI > IDE 裁决。无日期全量轮在同一事务内把旧端已入库的独有请求迁到赢家会话，并清理重复行。按日采集收敛本轮采到的消息 ID。Antigravity 的 `provider` 固定为 `Google`，不参与 router 归因。

`gemini` 源按请求写入 `Gemini CLI`，供应商为 `Google`。从项目的 `chats/` 以及旧版的 `session-*` 直存布局读取会话。项目路径依次取 `.project_root`、相邻 `projects.json` 的项目目录名映射、会话的 `directories[0]`。JSONL 中后续同 ID 消息覆盖用量，`$patch` 不计费，`$rewindTo` 保留已发生的请求。守护进程启动补采，随后按 `daemon.poll_interval` 轮询。

Gemini CLI 根据源总量判定输入是否已含缓存读。工具提示 token 并入新鲜输入，`input_tokens` 为新鲜输入加缓存读，`output_tokens` 为可见输出，`reasoning_tokens` 保留思考用量。总量为新鲜输入、缓存读、可见输出和思考之和。只有源总量时保留该值。缓存创建和耗时记为 0。

### messages 表 token 字段

| 列 | 含义 |
|----|------|
| `input_tokens` | 原始 input（含 cache） |
| `fresh_input_tokens` | 扣除 cache 后的真正 fresh input（WorkBuddy/ZCode/Codex 由 `model.SubtractCache` 计算；AutoClaw/Antigravity/Claude/OpenCode/MiMo 的 input 已是 fresh，直接取 input 不扣减） |
| `output_tokens` | 输出 token |
| `cache_read_tokens` | 缓存命中读取 |
| `cache_create_tokens` | 缓存创建写入 |
| `reasoning_tokens` | 推理 token（明细） |
| `total_tokens` | 总计 token |
| `duration_ms` | 逐请求估算时长（毫秒，0 = 未记录）。由 Claude / Codex 会话日志估算——Claude 沿回复首块的消息父链推导请求起点，Codex 用边界/模型输出/用量记录的事件序状态机估算；两者都覆盖含等待首 token 的请求全程，且仅在 output ≥ 200 token、时长在 1s–1h 之间时记录。Antigravity 则取客户端原生记录——等待首 token + 流式输出的毫秒和，读自伴生原生库——同样仅在 output ≥ 200 token、时长在 1s–1h 之间时记录。 |

查询聚合时直接 SUM `fresh_input_tokens` 与 `total_tokens`，取源值、不按 client 推断、不叠加 reasoning。时长指标绝不平均平均值：`avg_dur` 与 `speed` 由每分组三个可加分量（时长和 / 有时长的请求数 / 这些请求的 output 和）计算，合并行与总计保持精确；无有效时长的分组显示 `—`。

## 模块职责

| 模块 | 职责 | 关键接口 |
|------|------|----------|
| `buildinfo/` | 规范化版本与构建元数据：注入变量 → `debug.BuildInfo`/VCS 降级 → `dev`/`unknown`；供 version 子命令与 `--version` flag 复用 | `Current()`, `Info.Short()`, `Info.Detail()` |
| `cli/` | Cobra 命令组装配（含 version/config show）；`daemon` 组经 `control.Manager`，`serve` 组管理本地 Web 服务生命周期，config set/TUI 经 `configapp.Application` | `NewRootCmd()` |
| `configapp/` | 配置应用层：`ApplyConfig` 锁内原子编排（revision 保护、写盘、自启同步、stale 清理、动作建议）；`AnalyzeConfigEffects` 影响矩阵 | `Application.ApplyConfig()`, `AnalyzeConfigEffects()`, `Revision()` |
| `runtimecfg/` | 配置解析边界：effective 解析、校验、registry 默认路径、用户层 snapshot | `LoadEffectiveConfig()`, `ResolveEffectiveConfig()`, `ValidateUserConfig()`, `ConfigPath()` |
| `control/` | 进程控制层：固定 control lock + Start/Stop/Restart/Inspect + 父子 lease | `Manager.Start/Stop/Restart/Inspect()`, `WithLock()`, `ParseParentLease()` |
| `daemon/` | 守护进程主体、daemon lock、PID、detached spawn、startup catch-up | `Run()`, `AcquireLock()`, `IsDaemonRunning()`, `SpawnDetached()` |
| `runmeta/` | 双文件元数据协议：PID + runtime-state，完整文件替换 | `WritePIDFile()`, `WriteRuntimeState()`, `ReadPIDFile()`, `CleanupStaleMetadata()` |
| `fileutil/` | 跨平台完整文件替换 + temp 清理 | `ReplaceCompleteFile()`, `CleanupKnownTempFiles()` |
| `service/` | 跨平台开机自启定义管理（定义层与运行层解耦） | `SyncWith()`, `AutoStartManager.Status()`, `StopCurrent()` |
| `update/` | 自更新核心（非 CLI）：版本解析、平台资产映射、`SHA256SUMS` 清单、GitHub Release 查询、下载、来源校验、安装编排。直接 import `config`/`control`/`fileutil` 与标准库，`buildinfo` 版本字面量与 `runtimecfg` effective 配置经 seam 注入；**不**依赖 `internal/cli`，CLI 只解析参数、装配依赖、格式化结果 | `Service.Check()`, `Service.Apply()`, `ParseVersion()`, `ParseManifest()`, `AssetName()`, `VerifyProvenance()` |
| `config/` | 用户配置读写、dotted key get/set、默认模板 | `LoadUserConfigAuto()`, `Set()`, `Get()`, `MarshalUserConfig()`, `DefaultConfigTemplate()` |
| `model/` | 定义 Message、Session、SyncCursor、RouterLog 等共享结构体 | `Message`, `Session`, `SyncCursor`, `SubtractCache()` |
| `db/` | SQLite 连接管理、Schema 迁移、各表 DAO | `Open()`, `UpsertMessages()`, `UpsertSessionMeta()`, `SetSyncCursors()`, `QueryRouterLogsByMessageIDs()`, `BackfillRouterFields()` |
| `collector/` | 从各数据源解析原始数据，输出 `CollectResult` | `Collector.Collect()`, `RouterAdapter.CollectLogs()` |
| `engine/` | 采集编排：依赖装配、主循环、事务化写入、重试、结果校验 | `NewDeps()`, `RunCollect()`, `RunRetryWithDeps()`, `RunRouterBackfill()`, `ValidateResult()` |
| `analyzer/` | 守护进程监控：ChangedFile/Incremental/router source 触发采集，debounce 合并，串行化锁 | `NewFromConfig()`, `JSONLWatcher`, `SQLitePoller` |
| `querier/` | 从 messages 实时聚合查询，格式化输出 | `ByClient()`, `ByModel()`, `ByProject()`, `ByHour()`, `ByWeekday()`, `Heatmap()`, `HeatmapMatrix()`, `RunDimensionView()`, `RenderDimensionView()`, `Sessions()`, `RenderSessions()`, `Summary()`, `StatsBetween()`, `ScanRange()` |
| `web/` | serve 命令组的本地 Web 服务——用量数据只读、唯一写路径是配置保存：go:embed 内嵌 HTML 页面（图表由前端按数值行自绘）、JSON 接口（`/api/meta`、`/api/dashboard`、`/api/config`）。单请求全部查询在同一读事务快照完成；`/api/dashboard` 在响应前完成整理，浏览器不再截断或重聚合（完整载荷合同见[Web 界面指南](dashboard.zh-CN.md)） | `NewServer()` |
| `charts/` | 遗留 SVG 图表包（柱状、折线、饼图、星期×小时热力矩阵），当前无调用方，保留待裁决 | — |
| `querydef/` | query 视图词表：内置维度常量、内置视图名与保留名清单，由 cli 的 query/watch 视图名解析共用 | `BuiltinDimensionNames()`, `IsReservedName()` |
| `fmtx/` | 跨命令共享的显示格式化助手：千分位、带符号 K/M/B、差值着色 class 与变化百分比 | `Thousands()`, `SignedTokens()`, `CountChange()`, `ChangeClass()`, `ChangePercent()` |
| `tui/` | 配置交互编辑 TUI（双模型 edit/display + 手动保存经 `ApplyConfig` + 自启 toggle） | `Run()` |
| `logger/` | 基于 log/slog，按天轮转，自动清理 | `Init()` |

## 运行模式

### CLI 模式（单次执行）

```
用户执行命令 → 加载配置 → 执行采集/查询/配置编辑 → 输出结果 → 退出
```

命令组：`version`（五行详细输出）、Cobra 内置 `help`/`completion`、`config`（交互式 TUI，子命令 `show`/`init`/`get`/`set`）、`collect`（子命令 `all`/`router`/`retry`）、`query`（子命令 `client`/`model`/`provider`/`project`/`day`/`month`/`hour`/`weekday`/`heatmap`/`session`/`summary`，另加 `custom <name>` 与只读的 `list`）、`errors`、`watch`（定间隔刷新的 `query` 输出）、`doctor`（只读健康自检）、`daemon` 命令组（`start`/`status`/`stop`/`restart` 管理采集守护进程）、`serve` 命令组（`start`/`status`/`stop`/`restart` 管理本地 Web 服务——用量数据只读，唯一写路径是配置保存；裸 `serve` 只显示帮助）、`update`（自更新到最新或指定版本），以及 Hidden 内部命令 `_run`/`_serve-run`/`_update-helper`/`_update-cleanup`。根命令另带 `-v, --version` flag（单行短输出）。原顶层 `start`/`status`/`stop`/`restart` 与分析命令 `chart`/`compare`/`export`/`forecast`/`report`/`top` 已在命令面收敛中删除（见 [CLI 参考](cli.zh-CN.md)迁移章节）。

直接执行 `token-usage`（不带任何参数）只会打印帮助信息，既不启动 TUI 也不启动守护进程。命令树、参数、标志、退出码与示例的完整参考见 [CLI 参考](cli.zh-CN.md)。

适用场景：手动触发、cron 定时任务、脚本集成。

### 守护进程模式（实时监控）

```
`daemon start` spawn 拉起 `_run` → 父子 lease 授权 → child 获 daemon lock → 启动监控 goroutine
                            │                  + 启动 startupCoordinator
                            ├── fsnotify 监控 Claude JSONL（ChangedFile source）
                            ├── fsnotify 监控 Codex rollout JSONL（ChangedFile source）
                            │   + 定时轮询 Codex state DB（Incremental source）
                            │   + 定时轮询 Codex 标题索引（SyncTitles source）
                            ├── fsnotify 监控 WorkBuddy JSONL（ChangedFile source）
                            ├── 定时轮询 OpenCode DB（Incremental source）
                            ├── 定时轮询 ZCode DB（Incremental source）
                            └── 定时轮询 CC Switch DB（router source）
```

适用场景：实时查看使用情况、后台持续监控。

**触发语义**（由 `CollectRequest` 字段区分）：

- **ChangedFile**：JSONLWatcher 触发（fsnotify 监听 `.jsonl` 变化，debounce 合并高频写事件）；运行期接管目录（新建、移入或故障恢复）时，对树内已有会话文件也会补发单文件采集——这些写入早于监听注册、不产生事件。只扫描变更的单个文件。覆盖 claude / codex sessions / workbuddy projects / autoclaw agents。
- **Incremental**：SQLitePoller 触发（定时轮询 mtime，WAL 模式取 max(db, -wal)），按 `sync_state` 游标增量读取。覆盖 opencode / zcode / mimocode / codex state DB。
- **router source**（`Source=router`）：router DB poller 触发，只补 router 字段，不调用 client collector。按启用且声明 Router 的 client 配置装配（当前只有 `cc_switch` case）。整轮成功时，在同一事务内自动结案同一来源此前登记的 router 阶段采集错误（按 message 阶段前缀匹配，不限登记日期）。
- **SyncTitles**：Codex 标题索引 poller 的每 tick 无条件提交（有界周期轮询，非变化触发），把 `session_index.jsonl` 命中同步进 `sessions`（仅 UPDATE，受标题来源优先级与已应用记录时间戳保护——重建回旧快照不倒退），并为存量仍空标题的子线程会话回填稳定兜底（增量游标不会重触达旧线程、跳过门可能略过未变 rollout），不调用 collector。周期形态同时保证同步失败后的重试不依赖文件再次变化。此外每个尝试过 codex 的 RunCollect 轮在采集后追加同一同步，覆盖 CLI 手动采集与 daemon catch-up。

Claude 的配置根保持原有监控失败语义；自动发现的 CC Switch 账号根作为可选监控根，注册或遍历失败时记录警告并保留主根监控。Claude Desktop Cowork 根（`<Claude 数据目录>/local-agent-mode-sessions`，含 3P `-3p` 变体）同样作为可选监控根：只采集受控 `.claude/projects/...` 布局下的 `.jsonl` transcript，`audit.jsonl`、`usage-ledger/*.ndjson`、`uploads/*.jsonl`、`skills-plugin/` 事件一律丢弃；Cowork 根缺失或注册失败静默跳过，不影响主根监控。Cowork 映射 JSON 不被监视——元数据在 transcript 下次变化或全扫时刷新，而非实时。监听接管递归时会在 Cowork 覆盖范围内跟随目录符号链接（监听挂在解析后的真实路径上，枚举、受控判定与事件上报仍按采集根之下的逻辑路径），与全扫逐层 `os.Stat` 的覆盖范围一致——会话目录的 `.claude` 或 `projects/session/` 指向采集面之外、且目标在运行期才创建时，写入同样触发增量采集。运行期首次创建的 `.claude` 等目录链接也复用同一接管规则（监听挂真实目标、枚举与上报走逻辑路径、登记别名），链接目标里后续新建的 `projects/session/` 与 transcript 仍能触发采集。真实目标的监听注册失败时进入 deferred（重指失败同样进入），ticker 重试仍以真实目标为监听路径、逻辑路径为枚举路径，注册成功后才清除重试状态。普通客户端（如 Codex）的目录链接不跟随，配置根之外的目标不会扩大监听与采集范围。链接映射只在事件本身没有原生采集资格时生效——链接目标若已落在另一个监控根内（例如会话里的 `uploads/` 链到 Claude 的 `projects_dir`），事件仍归属原采集根，不被改写。同一真实目录被多个逻辑入口共享时（一个会话的合法 `projects/session/` 链接与另一个会话的 `uploads/` 链接指向同一个根外目标），事件按第一个具备采集资格的入口改写，而不是按最后登记的入口，因此 `uploads/` 这类非转录入口不会遮蔽合法入口；较深的非采集入口（`uploads/` 指向目标子目录）没有可用入口时继续回退到较浅的匹配前缀，文件事件与新目录接管同口径；目录接管按受控布局的合法祖先判定（含尚未创建 `projects/` 的 `.claude` 与会话目录），避免新建布局被误判为不可采集而回退到 `uploads/` 入口；原生 Claude 子代理布局（`<proj>/<session>/subagents[/workflows/<runId>]`，只放行 `agent-*.jsonl`）也计入目录接管资格，避免 subagents 目录被 Cowork 别名接走后父会话与标题丢失；目录创建/移入事件在原生路径确实具备目录接管资格时保留原生入口（典型是 `uploads/` 链接到 Claude `projects_dir`，主根里移入的目录按主根接管并补采存量）；仅位于某个监控根内但处于 `uploads/` 等受控排除位置时继续查找合法别名（例如另一会话的 `.claude/projects/session/`），不被 Cowork 别名挡住合法入口。链接被删除或重指后，旧目标残留的监听送来的事件因不再有有效归属而被丢弃。运行期接管新建、移入或恢复的目录时，会对已有会话文件补发采集；启动存量由 startup catch-up 负责。失败目录按最小子树记录，默认每 10 秒重试监听接管，成功后补采并退出重试范围，健康兄弟目录不会随故障持续而被周期性重复采集。 监听接管和 transcript 枚举都会跳过指回当前递归链上真实目录的链接。不同逻辑入口仍可共享同一目标。watcher 按真实路径记录各逻辑入口的监听所有权，最后一个所有者移除后才释放监听。

对已配置 router 且支持归因的 client，每个采集轮（ChangedFile / Incremental / CLI 日期模式）在 messages 入库后同样基于已入库的 `raw_router_logs` 行重算归因——Claude 系按 `message_id`，Codex 按 session ID 加 300s 时间窗对触达的 session 查两侧全量——router 日志先于 message 到达（router 轮的 UPDATE 落空且 cursor 已推过）或跨午夜交错时，归因仍能补上。未配置 router、或在不支持 router 的 client 上持存量 router 配置的轮既不查表也不回填；存量配置仍只写原始日志。

WorkBuddy 的 SQLite 提供逐会话元数据——标题、自定义标题、工作目录（cwd）、mode 与专家身份（`is_playground`、`expert_id`）——参与项目归属、专家客户端身份与标题判定，且是采集的强依赖（库路径未配置、文件打开或读取失败、必要列缺失时本轮整体失败）。不建 poller；由纯定时的周期全量复核提交器每个 tick 无条件提交一次 WorkBuddy 全量复核，即使 JSONL 没有变化，仅元数据变化（专家、标题、playground 标记）与源库故障恢复也会被处理。

**并发保护**：CLI 的 collect 与守护进程通过 daemon lock（`<data_dir>/token-usage.lock`）互斥，避免同时写 SQLite——collect 在打开数据库前预检 daemon lock，运行中则拒绝采集；守护进程内串行化锁保证所有采集顺序执行。daemon start/daemon stop/daemon restart/config set 则通过 control lock 串行化控制操作（见下文）。

## 进程控制架构

守护进程的控制涉及两把锁、一套父子 lease、双文件元数据与完整文件替换契约，共同保证「定义层与运行层解耦」且「控制操作原子」。

### control lock 与 daemon lock

| 锁 | 路径 | 持有期 | 用途 |
|----|------|--------|------|
| **control lock** | 固定 `~/.token-usage/token-usage.control.lock` | 短期（数百毫秒~秒级） | 串行化 daemon start/stop/restart 与 `ApplyConfig` 等控制操作；路径固定不随 `data_dir` 变化，控制信号与数据目录解耦 |
| **daemon lock** | `<data_dir>/token-usage.lock` | 长期（守护进程生命周期） | 守护进程**存活唯一真相源**；持有即「在运行」 |

二者是不同概念，不在同一进程中直接嵌套抢锁：

- `control.Manager` 在 control lock 内通过 `daemon.IsDaemonRunning(lockPath)` **只检测** daemon lock（不抢锁、不探测进程），据此决定 spawn/stop/inspect。
- `_run` 子进程在 daemon lock commit 后才视为启动成功；control lock 的获取/释放与 daemon lock 分离。
- control lock 抢锁等待上限 15s（100ms 轮询）；context 主动取消返回 `Canceled`，超时（自身或传入 context 的 deadline）统一映射为 `ErrControlLockTimeout`，便于调用方统一判断。

### 父子 control lease（避免 daemon start 死锁）

`daemon start`/`daemon restart` spawn `_run` 时，父进程持 control lock（约 5s 等 ready），若 child 也需获取 control lock 会形成死锁。父子 lease 解决该问题：

- 父进程（`daemon start`/`daemon restart`）在持 control lock 时生成一次性 `instanceID`，创建匿名单向 pipe；父持 write end，child 继承 read end（POSIX 经 `os/exec` 的 `ExtraFiles` 传递 fd，Windows 经可继承 handle）。pipe 不传业务数据，read end 的 EOF 只表示「父级 control lease 已消失」。
- `instanceID` + read end 标识经三个内部环境变量传递（`TOKEN_USAGE_START_INSTANCE` + POSIX `TOKEN_USAGE_LEASE_FD` / Windows `TOKEN_USAGE_LEASE_HANDLE`）；spawn 前会先从 child env 过滤这些内部变量，避免残留误判。
- child 启动 lease watcher 阻塞读 read end；watcher 与 daemon-lock 获取路径经同一互斥状态机（`LeaseStateMachine`）提交：
  - EOF 先发生且 daemon lock 未获得 → child 取消启动，不写 PID/runtime-state，退出码 0（`ErrParentLeaseLost`）。
  - child 先获取 daemon lock（commit）→ 之后 EOF 只表示父命令结束，不再停止 daemon。

两条 `_run` 启动路径都满足不变量「从读取 effective config 到获取 daemon lock 期间始终存在 control lease」：

- **父 lease 路径**（`daemon start` spawn 的 `_run`）：父进程持 control lock 授权 child，child 不抢锁。
- **独立路径**（launchd/注册表直接拉起）：无合法父 lease 时自行获取 control lock（15s 超时）；超时则成功退出码 0 不进入主循环，避免与正在进行的控制操作冲突，并在 macOS 上避免 launchd KeepAlive 立即重拉。

### 双文件元数据（PID + runtime-state）

daemon lock 是存活唯一真相源，PID/runtime-state 是**可降级**的定位/状态元数据：读失败由调用方降级（status 显示「PID 元数据不可用」/「启动阶段未知」；start/stop 走安全错误），绝不返回「ready」半成品。

| 文件 | 路径 | 内容 |
|------|------|------|
| PID 文件 | `<data_dir>/token-usage.pid` | 文本 `"<pid> <instanceID>"`（兼容旧 `"<pid>"`，但旧格式不满足 instanceID ready 握手） |
| runtime-state | `<data_dir>/token-usage.runtime.json` | `RuntimeState` JSON：`pid`/`instance_id`/`monitor_ready`/`catch_up`/`catch_up_failures` |

`control.Inspect` 组合「daemon lock 判活 + runmeta 读 PID/state」：仅当 runtime-state 的 PID+instanceID 与 PID 文件全匹配时 `PhaseAvailable=true`（启动阶段可信），否则降级。阶段信息只用于展示，不参与 autostart 漂移判断。

清理分两种：`CleanupStaleMetadata`（确认 daemon lock 未持有时按 stale 协议清理 PID+state+精确 temp）、`CleanupOwnedMetadata`（确认 instanceID 所有权后正常退出清理，PID 与 state 分独立判断归属，防止 PID 复用误删他代文件）。

### 完整文件替换契约

所有元数据/配置的持久化写入统一经 `fileutil.ReplaceCompleteFile`，避免半写/撕裂：

- 在 target **同目录同卷**创建 temp（`.<base>.tmp-*`），写完整 bytes 并 `Sync`/`Chmod`/`Close` 后再原子替换。
- POSIX 用同目录 `rename`；Windows 用 `MoveFileEx` + `MOVEFILE_REPLACE_EXISTING`。
- 调用方不能传入 temp 路径或替换底层操作；任一步失败都尝试清理 temp，replace 与清理同时失败用 `errors.Join` 保留主因。

该契约覆盖：PID 文件、runtime-state、`config.toml`（`ApplyConfig` 写盘）。残留 temp（如崩溃）由 `CleanupKnownTempFiles` 按**精确 basename 前缀**清理（不删近似名/目录/symlink target），在持锁路径调用。

### 运行态（`daemon start`/`daemon stop`/`daemon restart`/`daemon status`）

`daemon start`：control lock 内 load config → 以 daemon lock 判活 → 已运行幂等返回 PID → 未运行 detached spawn `_run`（含父 lease）→ 等六项 ready 条件（PID 文件的 PID/instanceID、daemon lock、runtime-state 的 PID/instanceID/monitor_ready）全部成立（5s 轮询）→ 成功；超时尽力终止本次子进程，仅在 lock 已释放且归属仍匹配时清理元数据。

`daemon stop`：control lock 内 load config → daemon lock 判活 → 未运行幂等返回 → 运行中按平台停止（macOS：始终先幂等尝试当前 label 的 bootout，lock 仍持有时再对准确 PID 发 SIGTERM；Windows：taskkill 精确 PID）→ **以 daemon lock 释放**为成功条件（5s 轮询），不靠删 PID 文件伪装成功。

`daemon restart`：单次 control lock 内 stop 旧 + start 新；未运行返回 `ErrRestartNotRunning`（提示用 `daemon start`）。macOS 取舍：bootout 后新进程以 detached 方式运行，本次登录会话失去 KeepAlive；plist 仍保留，并在下次登录时重新加载。重新保存配置只维护定义文件，不会主动 bootstrap 当前 job。

`daemon status`：只读（`Inspect` 不抢 control lock），返回一致快照：运行状态 + 启动阶段 + 数据目录/轮询间隔 + 开机自启漂移检测（5 态）。

### 自启态（定义层与运行层解耦）

`internal/service` 把开机自启拆为两层：

- **定义层**（`SyncWith` / `AutoStartManager.Status`）：只写/删服务定义文件，**绝不碰当前进程**。
  - macOS：`~/Library/LaunchAgents/` 下的 LaunchAgent plist（不调 `launchctl bootstrap`，登录时自动加载）。
  - Windows：注册表 `HKCU\...\Run` 键值（不 spawn，Disable 不 taskkill）。
- **运行层**（`daemon start` / `daemon stop` / `daemon restart`）：只管控当前进程——`daemon start` 显式 detached spawn，`daemon stop` 显式停止（保留定义）。

`config set daemon.autostart` 与 TUI 保存都经 `ApplyConfig` 触发幂等收敛 `service.SyncWith`，**不会因翻转自启开关而启停当前守护进程**：开启只写定义（当前不变，下次登录生效），关闭只删定义（当前继续运行，下次不再自启）。要让当前会话生效需手动 `daemon stop` + `daemon start`（或 `daemon restart`）。

**漂移检测**：`daemon status` 只读对比配置（autostart 开/关）与服务实际状态（`Exists` + `SpecMatches`），区分「已启用 / autostart=开但定义缺失 / 内容不一致 / autostart=关但定义残留 / 未启用」5 态，只提示「建议重新保存配置」，不触发任何写操作。

### ApplyConfig（配置应用编排）

`configapp.Application.ApplyConfig` 是 `config set` 与 TUI 保存的共用入口，在 control lock 内原子完成十步：清理 config temp → 重读 raw 算 revision 与 expectedRevision 比较（不一致 → `ErrConfigChangedExternally`，本次不写）→ 解析 previous/current effective → 校验 + data_dir 迁移前置 → Inspect 运行状态 → Marshal 一次并按 raw 是否变化决定写盘/no-op → `service.SyncWith` 同步自启定义（失败进 PartialErrors 不回滚）→ data_dir 变化时清理旧 stale metadata → `AnalyzeConfigEffects` 生成动作建议 → 释放锁。

**配置影响矩阵**（`AnalyzeConfigEffects`）按 effective config 变化输出：

- client disabled→enabled / 路径变化 → `collect all --client X`（新版 `collect all` 已含 router 阶段，同一 client 不重复进 router 列表）。
- client router 变化（空→R 或 R1→R2）或 router db_path 变化 → 受影响已启用且配 router 的 client 执行 `collect router --client X`。`provider_aliases` 变化仅影响查询展示，不触发采集或 router 回填。
- daemon poll_interval / log 字段 / 任一 client-router-path 变化（不含纯 autostart）→ `RuntimeChanged`（运行中需 daemon restart）。
- 仅 `[refresh]` 查询刷新间隔变化 → 有效配置**已变化**（保存照常报「已保存」）但**不**属于运行时变化：刷新间隔只被用量统计页与 `watch` 消费，与采集 daemon 无关。
- 仅 `daemon.autostart` 变化 → **不算** runtime changed（只影响下次登录定义）。

**动作建议**（按运行态合并）：daemon 运行中且有 collect → `daemon stop` → 全部 collect → `daemon start`；运行中仅 RuntimeChanged → `daemon restart`。警告（旧路径历史不删、router 重绑旧关联不清理等）作为说明输出。

**stdout/stderr 合同**：成功稳定行 `✓ <key> = <value>` 写 stdout；动作建议、说明、warning 写 stderr。revision 冲突（stdout 不写成功行、退出非零，重试自动重读）与部分失败（配置已落盘但同步/清理失败，stdout 仍写成功行、stderr 写失败、退出非零）均按合同输出。data_dir 迁移需 `--confirm-migrate` 且旧 daemon 已停。

**只读 effective 读取链路**：`config show` 复用 `cli.loadConfig()` → `runtimecfg.LoadEffectiveConfig`（即 `LoadUserConfigSnapshot` → `ValidateUserConfig` → `ResolveEffectiveConfig` 的单一解析边界），序列化为 TOML 写 stdout。它不复制默认值逻辑，只读、零运行时副作用——不创建 config/DB/日志/daemon 元数据、不抢进程锁、不同步自启。`config get` 则只读用户配置层原值（不展开 `~`、不补默认值），与 `config show` 的 effective 解析路径区分。

### startup catch-up（关闭 daemon stop→collect→daemon start 数据窗口）

`daemon.startupCoordinator` 串联 monitor ready → runtime-state → catch-up，保证 daemon stop→collect→daemon start 之间产生的增量数据不遗漏：

1. 等待 analyzer 所有 monitor 就绪（ready barrier）；ctx 取消则不写 state、不 catch-up。
2. 写 ready state（`monitor_ready=true, catch_up=pending`）；失败回传 fatal，daemon 立即取消 analyzer。
3. 写 running state（`catch_up=running`）；失败时记录日志，不停 daemon，并继续 catch-up。
4. 顺序 Submit catch-up（经 analyzer 串行化锁，与实时触发同一路径）：按已启用 client 名升序，每个 client 先发 client-source 请求（opencode/zcode/mimocode 增量 cursor；claude/workbuddy/autoclaw/dsh/antigravity/gemini 无日期扫描现存会话；codex 先 state 增量再 rollout 全扫），再发该 client 的 router 增量请求（若配置）。任一失败只累计该请求一次，不跳过后续。
5. 写 final state：0 失败 = `succeeded`，否则 = `failed` + 准确失败数；失败不停 daemon。

catch-up 覆盖「最后一次手工 collect 到监听 ready」的窗口，因此只要 daemon 成功启动并完成 catch-up，期间产生的增量会被补采。catch-up 部分失败会在 `daemon status`（`catch_up=failed`）与 `errors` 中体现。

## 自更新架构

`internal/update` 承载自更新核心。`update` CLI 命令只解析参数、装配依赖、格式化结果——经窄接口 `Check`/`Apply` 调用 `update.Service`。该包直接 import `config`、`control`、`fileutil` 与标准库，`buildinfo` 版本字面量与 `runtimecfg` effective 配置经 seam 注入而非直接 import；**不**依赖 `internal/cli`，使核心可在无 cobra 环境下测试。

### 官方来源验证

唯一受信仓库为 `YuLaiZ/token-usage`。下载 URL 由固定前缀 + 已验证 tag + 预期资产名重构，不信任 Release JSON 的 `browser_download_url`。所有 HTTP 强制 HTTPS、固定 `User-Agent`、有限超时、响应大小上限、状态码检查。

### 更新信任链

若同目录已存在受限的 POSIX 事务 journal，`Apply` 会在版本比较和来源校验之前先处理该本地事务。这一路径不引入新二进制或下载：路径由当前 executable 与 journal nonce 推导，恢复会重新校验已记录的 hash 后才恢复一致的文件和 daemon 状态。

对于新的二进制替换，一次运行只有在每一环都成立时才继续：

1. 请求的 tag 严格解析（`vMAJOR.MINOR.PATCH[-rc.N]`，无前导零）。
2. 目标版本严格高于当前版本。
3. 校验当前二进制来源——其 SHA256 必须等于当前版本的官方资产 hash。当前为 `dev`/伪版本、非普通文件或 symlink、或 hash 不匹配，即判定来源不可信，输出人工安装指引而不覆盖。其中 hash 失配（如已重签的二进制或 `go install pkg@vX.Y.Z` 产物）与 dev 本地构建可经 `--force` 显式覆盖：结构前置与目标资产校验照常执行，consume/sweep 仍仅可信来源执行，结果标记为 forced 而绝不标记为 trusted。软链副本与非官方 tag 不可被 force。
4. 下载目标资产并流式 SHA256，与 `SHA256SUMS` 清单（`ParseManifest`）比对。
5. stage 后的二进制用 `--version` 二次校验通过后才允许替换在用二进制。
6. 替换在 control lock 内完成（见下文）。

默认只选择最新**稳定** Release；只有显式 `--version v…-rc.N` 才会触达预发布版。

### 事务与 daemon 协调

`control.Session` 提供 lock 内 `Stop` 与 `StartWithExecutable`（后者取显式新 target 路径）。`update` 在同一 control lock 回调内执行 `Inspect` →（若运行则）`Stop` → install →（若原运行则）`StartWithExecutable`，或回滚 restart。它**不**在 lock 回调内嵌套调用 `Manager.Start`/`Stop`/`Restart`，以避免自死锁。`update --check` 不创建 `control.Manager`、不获取 control lock、不创建 `~/.token-usage` 配置目录。

### POSIX 与 Windows 替换差异

- **POSIX**：同目录原子 rename。installer 写 backup → rename 新二进制到位 → `fsync`，失败回滚；中断的运行会在下一次 `update` 调用按 journal 恢复。
- **Windows**：分阶段替换（staged replacement）。父进程（运行中的 `update`）写 helper plan、复制隐藏 helper.exe、捕获父进程身份、spawn 隐藏 helper；父进程随后返回 sentinel `ErrDeferredToHelper`。`Apply` 将其传递为 `ApplyResult.Deferred`，因此 CLI 能明确说明「后台替换已排队」，而不会与安装未完成混淆。父进程退出后，helper 取 control lock、用 `MoveFileEx` 替换运行中的 `.exe`、按需重启 daemon 并写 result；cleanup 步骤（新 target 上的隐藏命令）等 helper 退出后清理临时文件。helper 经显式进程身份（PID + 创建时间）等待父/helper 退出，避免 PID 复用 TOCTOU。`_update-helper` 与 `_update-cleanup` 是隐藏内部命令（`--help` 不可见），勿直接调用。

Windows staged replacement 已实现（代码经 `update.NewWindowsInstaller()` 与 helper runner 接线），但实机验收在发布候选（RC）阶段进行；因此 Windows 上命令报告异步结果，绝不声称已完成。

## 包依赖

依赖方向自上而下，禁止反向依赖：

```text
cmd/token-usage → cli

cli → control / configapp / runtimecfg / daemon / config / querier / engine / collector / analyzer / model / service / fileutil / db / logger / buildinfo / update / querydef / web / tui / ui
tui → configapp / runtimecfg / config
configapp → control / runtimecfg / service / fileutil / config
control → daemon / runmeta / runtimecfg / config
daemon → runmeta / fileutil / analyzer / engine / db / logger
update → control / config / fileutil（buildinfo 版本字面量与 runtimecfg effective 配置经 seam 注入，不直接 import）
runmeta → fileutil
runtimecfg → config
web → config / configapp / control / querier / querydef / runtimecfg / service / ui
charts → querier / ui
querydef → ui
fmtx → querier
buildinfo → 标准库（runtime / runtime/debug）
fileutil → 标准库（+ Windows 经 golang.org/x/sys）
```

要点：

- `cli` 是装配顶层；`tui` 不直接 import `control`/`service`（经 `configapp` 的 `ApplyFunc` 解耦）。
- `cli → buildinfo`：根命令装配处调用一次 `buildinfo.Current()` 取快照，供 `--version` flag 与 `version` 子命令共享。`buildinfo` 是叶子包（仅依赖标准库），不被任何底层业务包反向引入。
- `cli → update`：`update` 命令经窄接口 `Check`/`Apply` 装配真实 `*update.Service`；`update` 直接依赖 `control`/`config`/`fileutil`，`buildinfo` 版本字面量与 `runtimecfg` effective 配置经 seam 注入。`update` 不 import `internal/cli`，使自更新核心可在无 cobra 环境下测试。
- `control` 依赖 `daemon` 的 lock 判活与 detached spawn（`daemon.IsDaemonRunning` / `daemon.SpawnDetached`），但不调用 `daemon.Run`。
- `runmeta`/`runtimecfg`/`fileutil`/`buildinfo` 是底层叶子包，避免反向引入业务包。
- 完整文件替换（`fileutil.ReplaceCompleteFile`）是 `runmeta`/`configapp` 的共享持久化契约。

## CLI 命令

命令级细节（参数、标志、退出码、示例）见 [CLI 参考](cli.zh-CN.md)。各命令实现位置：

| 命令 | 实现位置 |
|------|----------|
| `version`（子命令） + `--version`/`-v`（flag） | `internal/cli/version.go` + `internal/cli/root.go`（`buildinfo.Current()` 在 root 装配处取一次） |
| `completion <bash|zsh|fish|powershell>` | Cobra 内置命令，向 stdout 生成 Shell 补全脚本 |
| `collect` / `collect all` / `collect router` / `collect retry` | `internal/cli/collect*.go` |
| `query` / `query <name>` / `query custom <name>` / `query list` | `internal/cli/query.go`（维度聚合在 `internal/querier`，视图定义在 `internal/querydef`） |
| `errors` | `internal/cli/errors.go` |
| `config` / `config show` / `config get` / `config set` / `config init` | `internal/cli/config_cmd.go` / `config_tui.go` / `config_show.go` / `config_get.go` / `config_set.go` / `init.go` |
| `daemon` / `daemon start` / `daemon status` / `daemon stop` / `daemon restart` | `internal/cli/daemon.go` |
| `update` / `update --check` / `update --version` / `update --force` | `internal/cli/update.go`（核心在 `internal/update`；隐藏的 `_update-helper`/`_update-cleanup` 在 `internal/cli/update_helper*.go`） |
| `serve` / `serve start` / `serve status` / `serve stop` / `serve restart` | `internal/cli/serve*.go`（后台主体 `_serve-run` 在 `serve_run.go`；HTTP 数据面在 `internal/web`） |
| `_run`（Hidden）/ `_serve-run`（Hidden） | `internal/cli/run_internal.go` / `internal/cli/serve_run.go` |

> 历史变更：原 `token-usage run --daemon` 命令已删除，由 `start` + Hidden `_run` 取代（即今天的 `token-usage daemon start`）。旧版用户脚本需迁移至 `token-usage daemon start`。

## 配置

配置文件路径：`~/.token-usage/config.toml`，TOML 格式，可手工添加注释。`config set` 与 TUI 保存使用 `go-toml/v2` 完整重写用户配置，因此不保留原有注释或 map 键书写顺序。

所有客户端默认关闭：用 `clients.<name>.enabled = true` 开启需要的客户端，数据源路径由 `runtimecfg` registry 按各工具默认位置统一填充；个性化时用 dotted key 同段写法覆盖默认。

下方示例展示的是客户端已启用状态；`config init` 生成的默认模板中所有客户端 `enabled = false`（`router` 行与 provider 别名均为注释示例）。

```toml
# 数据目录（数据库、日志、PID、锁存放位置）
data_dir = "~/.token-usage"

[clients.claude]
enabled = true
router = "cc_switch"          # 路由归因（Claude 系列与 Codex 生效）

[clients.opencode]
enabled = true

[clients.codex]
enabled = true
# paths.state_dir = "~/.codex"  # Codex 状态根目录；同时发现根目录与 sqlite/ 子目录下的 state_*.sqlite。dotted key 覆盖默认示例

[clients.workbuddy]
enabled = true

[clients.zcode]
enabled = true

[clients.autoclaw]
enabled = true

[clients.mimocode]
enabled = true

[clients.dsh]
enabled = true

[clients.antigravity]
enabled = true

[clients.gemini]
enabled = false

[clients.gemini.paths]
data_dir = "~/.gemini/tmp"

# 路由中间件（表名即实现类型，未来加新路由约定表名并在装配 switch 增 case）
[routers.cc_switch]
# db_path 不写即用默认 ~/.cc-switch/cc-switch.db

[provider_aliases]
"Zhipu AI Coding Plan" = "Zhipu GLM"

[daemon]
poll_interval = 30            # 周期采集轮询间隔（秒）
autostart = false             # 开机自启（macOS launchd / Windows 注册表）

[refresh]
dashboard_interval = 30       # 用量统计页自动刷新间隔（秒；0 = 默认 30）
watch_interval = 30           # `watch` 无 --interval 时的缺省间隔（秒；0 = 默认 30）

[log]
level = "info"
dir = "~/.token-usage/logs"
max_days = 7
```

> **路由归因现状**：Claude（Code/Desktop）与 Codex 配置 `router = "cc_switch"` 会做消息级归因回填。Claude 系日志按 `message_id` 匹配；Codex 按 session ID（剥 CC Switch 的 `codex_` 前缀后即 rollout 文件名 UUID）对 proxy 行（`data_source='proxy'`）做最近邻时间窗匹配，窗口 300s，proxy 行 `created_at` 为秒、message 时间戳为毫秒，比较前统一归一为毫秒。Codex 归因仅经合成 fixture 验证——本机未接入真实第三方 Codex 路由；300s 窗口是工程估值，收到错配/漏配反馈时为第一调参点。后续轮次对触达的 session 全量重算，经非空新值覆盖纠正早期子集轮次的归因；但回填从不清除既有归因——被纠偏挤出的 message 保留旧值，直到再次被匹配。配置入口会拒绝其他客户端设置非空 `router`（`config set` 直接报错，TUI 不提供该字段且保存校验拒绝）；存量配置中已存在的值读取不受影响——原始日志仍会写入 `raw_router_logs`，`MessageID` 按源行 `app_type` 照常提取（Claude 系行仍带可用的 `MessageID`）；`messages` 不回填是因为回填仅对支持 router 的 client 执行，而非日志缺少 `MessageID`。新增其他客户端的路由归因需要日志协议解析、poller/cursor、`app_type→client` 映射和对应测试，不能仅靠配置自动接入。

`query provider` 先选用路由归因，再选用采集器值。历史空值保持未归因，查询不会依据客户端推断供应商。`provider_aliases` 将取得的供应商值映射为显示名。查询在选定有效供应商后应用别名并合并同名行；映射不会写入 `messages`，也不会触发重新归因。可通过 TUI 的 aliases 页面或 `config set 'provider_aliases."原始名"' '显示名'` 维护。

## 扩展性

### 添加新数据源

新增一个 client 采集器需要以下全部步骤，不能仅靠配置自动接入：

1. 在 `internal/collector/` 实现 `Collector` 接口（`Name()`、`SyncSources()`、`Collect(CollectRequest) CollectResult`）。
2. 在 `config/` 添加客户端配置结构，在 `defaults.go` 补默认路径。
3. 在 `internal/engine/deps.go` 的 `NewDeps` 注册采集器实例。
4. 在 `internal/analyzer/analyzer.go` 的 `setupFromConfig` 注册对应的监控源（JSONLWatcher 或 SQLitePoller）。周期轮询型客户端（如 DSH、Antigravity、Gemini CLI）改为注册 periodic submitter，并加入 daemon 的 startup catch-up 请求矩阵。
5. 设计日志协议（数据源结构）、poller/cursor 机制、`app_type→client` 映射（如涉及 router 关联）。
6. 补齐对应测试（collector 单元测试、daemon 集成测试）。

### 添加新路由中间件

1. 在 `internal/collector/` 实现 `RouterAdapter` 接口。
2. 声明 `RouterCapabilities`（provider/model/token 可用性）。
3. 在 `config/` 添加路由配置：约定其表名（如 `[routers.xxx]`），**表名即该路由的实现类型**（无冗余 `type` 字段）。
4. 改两处按表名分发的装配 switch：
   - `internal/engine/deps.go` 的 `NewDeps`（采集触发用）
   - `internal/analyzer/analyzer.go` 的 `setupFromConfig`（守护轮询用）
5. 若该路由要与某 client 做消息级归因，必须实现日志协议解析（`message_id` 提取）、`app_type→client` 映射、归因回填逻辑及对应测试。当前 `db.QueryRouterLogsByMessageIDs` 只识别 `claude`/`claude-desktop` 的 `app_type`。
6. 无需修改数据库层（共用 `raw_router_logs` 表）。

### 配置组合约束

- 全局可配置多个 router（`[routers.xxx]` 多段），但每个 client 当前至多选择一个 router（`clients.<name>.router` 单值）。
- 不支持多 router 链（router 串联 router）和预聚合/物化汇总表。

## 平台支持

| 平台 | 编译 | 守护进程 | 开机自启 |
|------|------|----------|----------|
| macOS（darwin） | ✅ | ✅ detached spawn（Setsid） | ✅ launchd LaunchAgent plist |
| Windows | ✅ | ✅ detached spawn | ✅ 注册表 `HKCU\...\Run` 键 |

交叉编译（`make build-all`）产 darwin（arm64/amd64）+ windows（amd64）。

### 构建

`make build`/`make build-all`/`make install` 三个 target 统一经 `-ldflags -X` 注入 `internal/buildinfo` 包的 `Version`/`Commit`/`BuildTime`（默认 `VERSION=dev`）。`buildinfo.Current()` 在根命令装配处取一次快照，供 `--version`/`-v` flag 与 `version` 子命令共享。

未注入 ldflags 时按以下降级链解析（`debug.ReadBuildInfo`）：

- **version**：注入值 → `debug.BuildInfo.Main.Version`（`go install @version` 时由 module 版本提供）→ `dev`。
- **commit**：注入值 → `debug.BuildInfo` 的 `vcs.revision`（完整 revision，展示层截断前 12 位）→ `unknown`。工作树有改动（`vcs.modified=true`）追加 `-dirty`。
- **build_time**：仅取注入值；**不用 `vcs.time`**（那是 commit 时间，非构建时间）。直接 `go build` 未注入时 version 为 `dev`、build_time 固定为 `unknown`；commit 仍按上面的链路回退为 VCS revision（无 VCS 信息时才为 `unknown`）。

直接 `go build` 通常会写入 VCS 信息；直接 `go run` 的临时缓存可执行文件则可能没有 `vcs.revision`，因此其 `commit` 可以是 `unknown`。需获得稳定的完整构建元数据时使用 Makefile target。

`version`/`--version` 是纯静态命令：不读配置、不开数据库、不初始化日志、不访问网络。
