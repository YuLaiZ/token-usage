# Architecture

> [简体中文](architecture.zh-CN.md) | English

## Overview

**Purpose**: a local LLM usage analytics tool that collects, analyzes, and queries token usage across AI clients. It is distributed as a single binary and supports macOS and Windows.

**Technology stack**:

| Layer | Component |
|----|------|
| Language | Go |
| CLI | `spf13/cobra` |
| Configuration | `spf13/viper` + `pelletier/go-toml/v2` (reads TOML comments; `config set` and TUI saves fully rewrite configuration and do not preserve comments) |
| Database | `modernc.org/sqlite` (pure-Go SQLite; no CGO) |
| File monitoring | `fsnotify/fsnotify` |
| File locking | `gofrs/flock` |
| TUI | `charmbracelet/bubbletea` + `bubbles` + `lipgloss` |

**Collection granularity**: message/API-request level. Every actual model invocation is stored as an independent `messages` row instead of aggregating tokens by session.

**Core modules**:

| Directory | Responsibility |
|------|------|
| `cmd/token-usage/` | Program entry point (`main.go` only assembles the root command and calls `Execute`; an error maps to exit code 1). |
| `internal/buildinfo/` | Normalizes version and build metadata (`Current()`/`Info.Short()`/`Info.Detail()`); the `version` command and `--version` flag share the same snapshot. |
| `internal/cli/` | Cobra command assembly (config/collect/query/errors/watch/doctor/daemon/serve/update/version, built-in help and completion, and hidden `_run`/`_serve-run`/`_update-helper`/`_update-cleanup`). |
| `internal/configapp/` | Configuration application layer: `ApplyConfig` atomically orchestrates revision protection, writing, autostart synchronization, and action suggestions under the control lock; `AnalyzeConfigEffects` is the impact matrix. |
| `internal/runtimecfg/` | Configuration parsing boundary: `LoadEffectiveConfig` expands `~`, fills defaults and registry paths; also provides `ValidateUserConfig` and user-layer snapshots. |
| `internal/config/` | User-configuration read/write, dotted-key get/set, and the default template. Keeps the raw `[query]` section as an opaque carrier (`RawQuery` plus mutually exclusive `RawQueryTopLevelIssues`) so query semantics are never validated on the global load path. |
| `internal/querydef/` | Pure-function parser that turns the raw query state into validated, read-only definitions (built-in dimensions, subqueries, groups, default, plus the `[query.output]` column layout); it exposes one full `Parse` and two isolated read entries (`ParseViews` for view definitions, `ParseOutputLayout` for the output layout) that ignore each other's errors and share the top-level-issue precondition; errors are structured `ValidationError` diagnostics (stable path + closed kind set). No file or DB access, and `internal/config` does not depend on it. |
| `internal/control/` | Process-control layer: control lock, `Manager` Start/Stop/Restart/Inspect, and parent-child control leases. |
| `internal/daemon/` | Daemon core: daemon lock, PID, detached spawn, `startupCoordinator` (monitor ready → catch-up → interruption resolve), and the cross-generation `daemon-observation.json` exit evidence (active run, stop intent, last exit) written at startup and the exit boundary. |
| `internal/daemonstatus/` | Read-side collection-status evaluation shared by `daemon status` and `GET /api/daemon-status`: current-instance phase, interruption evidence from the observation file and unresolved monitor errors, and catch-up state. Pure evaluation — it never writes files or the database. |
| `internal/runmeta/` | Daemon metadata protocols: PID file, runtime-state JSON, and `daemon-observation.json` (atomic replace; the observation file survives generation cleanup). |
| `internal/fileutil/` | Cross-platform complete-file replacement through `ReplaceCompleteFile`, plus temporary-file cleanup. |
| `internal/service/` | Cross-platform autostart service-definition management (macOS launchd / Windows Registry), decoupling definition and runtime layers. |
| `internal/update/` | Self-update core (non-CLI): version parsing, platform asset mapping, the `SHA256SUMS` manifest, GitHub Release lookup, download, source verification, and install orchestration. Does not depend on `internal/cli`. |
| `internal/model/` | Data models such as Message, Session, SyncCursor, and RouterLog. |
| `internal/db/` | SQLite connections, schema migration, and table DAOs. |
| `internal/collector/` | Collection engine: ten client collectors plus the CC Switch router adapter. |
| `internal/engine/` | Collection orchestration: dependency assembly, main loop, transactional writes, retries, and result validation. |
| `internal/analyzer/` | Daemon real-time monitoring: JSONL watcher, SQLite poller, debounce, and serialization lock. |
| `internal/querier/` | Query engine that aggregates directly from `messages`. |
| `internal/web/` | Local web server — usage data is read-only and the only write path is the config save; includes embedded static assets and JSON endpoints, with charts rendered client-side from numeric rows. |
| `internal/serve/` | Shared web server lifecycle layer: the `serve.json` state file, the three lifecycle file locks, the `/api/meta` liveness probe, and background stop/start orchestration; used by the `serve` command family and `update`. |
| `internal/charts/` | Legacy SVG chart package kept in the tree; no Go code imports it since the web server moved chart rendering client-side. |
| `internal/fmtx/` | Shared display formatting for usage page change values. |
| `internal/ui/` | Bilingual message helpers (`Bi`), framed tables with display-width alignment, and the query output-column registry shared by `query`, `watch`, and the web server. |
| `internal/tui/` | Interactive configuration-editing TUI (bubbletea; saves through `ApplyConfig`). |
| `internal/logger/` | Built on log/slog, with daily rotation and automatic cleanup. |

**Data sources**:

| Client | Source type | Default path |
|--------|-----------|---------|
| Claude Code/Desktop | JSONL (full scan by file); Desktop entrypoint family (`claude-desktop`, `claude-desktop-3p`, `local-agent`, `local_agent`) maps to `Claude Desktop`, any other value to `Claude Code`; a file mixing entrypoints is classified as Desktop if any line is a Desktop entrypoint | `~/.claude/projects`, plus Claude Desktop Cowork transcripts under `<Claude data dir>/local-agent-mode-sessions` |
| OpenCode | SQLite, layout-aware: the pre-2.x `message` + `event` pair or the 2.x `session_message` + `session_v2` pair (both present ⇒ V2; the layout is detected per scan) | `~/.local/share/opencode/opencode.db` |
| Codex | SQLite state DB (primary token source) + rollout JSONL, plain or compressed `*.jsonl.zst` (secondary; replay deduplication in the parser; compressed rollouts are streamed through zstd decode) | `~/.codex`, `~/.codex/sessions` |
| WorkBuddy | JSONL (primary source) + SQLite (per-session metadata: title, custom title, cwd, mode, is_playground, expert_id) | `~/.workbuddy/projects`, `~/.workbuddy/workbuddy.db` |
| ZCode | SQLite | `~/.zcode/cli/db/db.sqlite` |
| Zhipu-AutoClaw | JSONL (full scan by file) | `~/.openclaw-autoclaw/agents` |
| MiMo Code + MiMo Desktop (one shared database) | SQLite; sessions are attributed per product via `session.version` (strict `desktop-<hash>` → MiMo Desktop, everything else → MiMo Code) | `~/.local/share/mimocode/mimocode.db` |
| DeepSeek Harness (DSH) | JSONL with concatenated zstd frames (full scan by file); the session header carries cwd/parentSession/isSeeded, assistant records carry four-bucket usage; `plugin:*` records with complete usage are also read (routing is used for attribution when present; plugin usage written into session logs is merged into the DSH total); valid `compaction/summary` records are also read (context-compaction summaries; manual `/compact` and automatic compaction follow the same rule; each valid summary counts as one request merged into the DSH total) | `~/.dsh/sessions` |
| Antigravity App / CLI / IDE | JSONL transcript (periodic full scan by file) + companion native SQLite databases (exact model and duration) | `~/.gemini/antigravity`, `~/.gemini/antigravity-cli`, `~/.gemini/antigravity-ide` |
| Gemini CLI | Whole-file JSON or append-only JSONL, with cached parsing for unchanged session files | `~/.gemini/tmp` |

> **Antigravity companion directories**: the three path keys (`app_dir`/`cli_dir`/`ide_dir`) are independent — configure only the surfaces you use and leave the rest at their defaults, since a missing directory is silently skipped. Beyond `cli_dir` itself, the collector also picks up a sibling `antigravity-acp` directory as long as the last path element of `cli_dir` is `antigravity-cli`; when `cli_dir` is at its default `~/.gemini/antigravity-cli`, it additionally auto-discovers `~/.cc-switch/agy/*/antigravity-cli` and `<t3_home>/{userdata,dev}/providers/antigravity/*/antigravity-acp` (`<t3_home>` resolves from the `T3CODE_HOME` environment variable and `~/.t3`). Sessions from all of these directories are attributed to `Antigravity CLI`, and the `antigravity-backup` upgrade-backup directory is never scanned.

> **OpenCode 2.x status**: the V2 read path is verified against synthetic test data plus a source-level audit of OpenCode 2.0.28 (`session_v2` columns, migration behavior, event usage, and the token schema). OpenCode 2's `TokenUsage` has no `total` field, so a terminal V2 message whose `tokens.total` key is missing or `null` gets its total derived from the upstream aggregation formula (input + output + reasoning + cache read + cache write); when the key is present the reported value is taken as-is (a reported 0 is booked as 0). Boundary behavior: date-less incremental collection performs a full sweep with a message-cursor rebuild whenever it detects a layout transition; explicit-date collection keeps its date range and never writes the layout marker or advances cursors.

> **Codex compressed rollouts**: Codex's local history compression turns 7-day-idle rollouts into `*.jsonl.zst` files and deletes the originals, while the state DB keeps pointing at the plain logical path. Both discovery paths accept the two forms: the directory scan reads them with same-name dedup (when both siblings exist, only the `.jsonl` is read — it is the copy Codex is appending to), and the state-DB `rollout_path` is resolved to whichever sibling form exists on disk. The support is verified against the single-frame zstd format observed from Codex 0.162.0 (an under-development feature); other compression layouts are not handled.

> **Claude multi-account session directories**: besides `projects_dir` (the single configured root, whose semantics are unchanged), the Claude collector auto-discovers CC Switch's per-account session roots at `~/.cc-switch/claude-accounts/*/config/projects`. CC Switch 4.0.21's multi-account "Open Terminal" pins `CLAUDE_CONFIG_DIR` to each account directory, so those sessions' JSONL lands there instead of `~/.claude/projects`. The daemon's file watcher also watches the account root (`~/.cc-switch/claude-accounts`) on top of `projects_dir`, so appends to account sessions trigger incremental collection at runtime, and account directories created while the daemon is running are taken over dynamically by the watcher. Account directories come and go with the account lifecycle; zero matches is a silent no-op, non-directory matches are skipped, and a file reachable through both the configured root and discovery is read once (path-level dedup). Coverage boundary: this covers the CC Switch layout only — sessions written under other manually configured `CLAUDE_CONFIG_DIR` locations are not discovered.

> **Claude Desktop Cowork sessions**: in addition to Code-tab JSONL under the projects roots, the Claude collector scans Desktop Cowork transcripts under `<Claude data dir>/local-agent-mode-sessions/<account>/<profile>/` — both the `session/<id>.jsonl` form (short-named session directory) and the `local_<uuid>/.claude/projects/<cwd-encoded>/<id>.jsonl` form (which may hold several transcripts in one session directory). A transcript is admitted only under the controlled `.claude/projects/...` layout (exactly three path segments before `.claude`); `audit.jsonl`, `usage-ledger/*.ndjson`, `uploads/*.jsonl`, and `skills-plugin/` are excluded. Session metadata (`id`, `title`, `directory`, `project`) comes from a session-directory-level mapping JSON (`folderMountNames` supplies `project`, falling back to empty when absent); a corrupt mapping skips the whole session directory and counts as a partial failure (that round writes no date completion record and retries once the mapping is fixed), and a transcript with no mapping falls back to its filename as id with an empty title. When several profiles expose the same `cliSessionId`, the collector groups all existing transcripts by logical session ID before writing: full scans, startup catch-up, and `ChangedFile` all review the same group in absolute-path lexical order, and the first file that actually yields usage (an assistant line with non-zero token counts) supplies the session metadata. Other copies only contribute messages and never produce a session row; the candidate set includes unmapped copies that fall back to their filename. A group with more than one existing file is re-read as a whole regardless of scan-gate state, and the metadata source is decided on the complete transcript (independent of the requested dates), so its title and project cannot differ between collection entry points, gate outcomes, or date filtering; date-filtered rounds only narrow the usage written this round and never reselect a copy. If the source copy has no message inside the requested dates but another copy in the group has messages to persist, a session row is generated from the source copy's complete-session skeleton (messages are still filtered by date), so an empty database's first date-only collection never writes messages without a session row. A single-file group keeps using the scan gate. A copy without usage therefore cannot borrow another copy's messages to overwrite the title and project. A mapping usually lands after its transcript: on a scan-gate hit the session-metadata UPDATE-only path fills `directory`/`project` for both the session row and its messages, and a re-read fills empty attribution through the message UPSERT, so session lists and per-project usage stay consistent. Cowork sessions are always attributed to `Claude Desktop` regardless of entrypoint. Coverage boundary: the local on-disk layout is auto-discovered with no configuration; 1P macOS Cowork has no local sample yet, Desktop Chat tab is cloud-only and is not collected, and Cowork subagents are out of scope for this iteration.

**Router middleware**:

- **CC Switch** (`RouterAdapter`): queries CC Switch's `proxy_request_logs` and `providers` tables to backfill the actual provider/model into messages. Attribution uses two paths: Claude-family logs (`app_type` `claude`/`claude-desktop`) match by `message_id`, while Codex proxy logs (`app_type` `codex`, `data_source='proxy'`) match by session ID plus a 300s time window (CC Switch prefixes Codex session IDs with `codex_`; stripping it yields the rollout filename UUID; `codex_session` sync rows carry no routing value and are excluded). Raw logs for other clients are still written to `raw_router_logs`, but they do not participate in message-level attribution. The Claude family additionally has a cross-client fallback: after a message is reclassified to the other client (its old row removed by convergence), a late log carrying the old `app_type` still backfills the single remaining row with the same `message_id` when the exact match misses — filling empty columns only, never creating rows.

## Data Flow

`messages` is the sole source of truth for tokens. `sessions` stores only metadata (`directory`/`project`/`title`/`title_source`/`title_index_ts`/`parent_id`/`first_ts`/`last_ts`) and has no token columns. `title_source` records where a Codex session title came from (`index` from the Codex title index, `native` from the state DB/rollout parse, `fallback` for the stable child-thread placeholder) and drives the source-priority merge that keeps re-collection from reverting an App-renamed title back to the prompt title. `title_index_ts` stores the `updated_at` of the applied index record: an index row only overwrites when its record time is strictly newer, so a truncated or rebuilt index that temporarily contains only an older snapshot cannot roll an already-synced title back. Queries aggregate from `messages` in real time and do not depend on a materialized summary table.

```mermaid
graph TB
    A["10 client session data sources"] --> C[Collectors]
    R["CC Switch SQLite"] --> RA[RouterAdapter]
    C --> M[("messages: token source of truth")]
    C --> S[("sessions: metadata")]
    RA --> RR[(raw_router_logs)]
    RR --> M
    M --> Q["querier: live aggregation"]
    S --> Q
    SS[(sync_state)] --> C
    SS --> RA
```

**Notes**:

- Collectors read the ten client sources and produce `[]model.Message` plus `[]model.Session`; both are written to `messages` and `sessions` in one transaction.
- The RouterAdapter reads CC Switch SQLite and produces `[]model.RouterLog`, which is written to `raw_router_logs`; it then queries attribution — by `message_id` for the Claude family, or by session ID plus a 300s time window for Codex — and backfills `router_provider`/`router_model`/`router_name` in `messages`. For a client with a router configured that supports attribution, collection rounds also recompute attribution against the already-staged `raw_router_logs` rows after their messages are persisted (Claude by `message_id`; Codex queries both sides in full for the touched sessions — every proxy row and every Codex message — so any later round touching a session repairs cross-day interleavings); this is not limited to the CLI date mode, so daemon rounds cover the interleaving where router logs land before the message does.
- `sync_state` records the incremental cursor for every source of each client. Collectors and router adapters read and write their own sources independently. One internal key also lives here: the OpenCode layout marker (`client='opencode'`, `source='opencode_layout'`) stores the table layout of the latest successfully committed incremental collection (cursor_value 1/2 = V1/V2), so a layout switch is detected and committed atomically with the messages and cursors in the same write transaction.
- Full collection (`collect all`) passes `Dates=nil`, so it does not consult `collection_log` date deduplication. Repeated scans remain safe because `messages` uses `(client, id)` UPSERT.
- When part of a collector's sources fail, successfully parsed messages, sessions, and router data are still committed transactionally. However, it does not write `collection_log`, resolve historical errors, or advance `sync_state`; a later normal collection or retry idempotently replays the incomplete range with UPSERT.
- The query layer (`querier`) directly joins `messages` (plus `sessions` metadata) and aggregates in real time; there is no intermediate summary table. All grouped views share one dimension-based pipeline (`dimensions → raw aggregates → alias-merged, case-folded composite keys → stable sort → table`) and end with a `Total / 总计` row aggregated separately over the same date range; session details and the summary are exempt. The dashboard (`/api/dashboard`), bare/named/group queries and their `watch` paths when the target expands to more than one dimension table, `query session` and `watch --by session` share one range scan (`AggSpec`/`ScanRange`): it always computes the range totals and produces only the results declared by the caller — the dashboard declares dimension views, the day×hour matrix and session rows; multi-table CLI queries declare dimension views only; the session entry declares session rows only. Undeclared kinds are neither loaded nor queried. Single dimension tables, `summary` and `heatmap` keep the per-view SQL aggregation because it measured faster for them. Grouping keys are case-insensitive (Unicode simple case folding, the same equivalence `strings.EqualFold` uses): case-only variants of a value merge into one row, whose representative spelling is the variant with the most requests (ties break to the smallest spelling by byte order) — except that `model` rows always display upper-cased (the display key goes through `strings.ToUpper`; the dimension's grouping value takes the attribution-backfilled `router_model` when non-empty and falls back to the client-source `model`, mirroring the provider dimension, and the original request id stays in the `messages.model` column). Provider aliases merge rows before composite keys are formed, with a case-insensitive (`EqualFold`) fallback lookup when no exact key matches, without rewriting `messages`. Every table renders its metric columns through one ordered set of metric descriptors resolved from the global `[query.output]` layout (default seven columns; `cache_create`, `avg_dur`, and `speed` selectable but hidden) — headers, group rows, total rows, and session rows all walk the same descriptors, and `cache_hit` always reads the full aggregate including `cache_create`, so the layout changes display only, never statistics, sorting, or totals.
- The bare `query` runs the target configured in `[query]` (`default` falls back to client when unconfigured); `query <name>` dispatches positional args on the root command to a named subquery or group, sharing one execution chain with the explicit `query custom <name>`; `query list` renders configured views from the parsed definitions only and never opens the database. Definition names are lowercase identifiers that must not collide with `client`/`model`/`provider`/`project`/`session`/`summary`/`day`/`month`/`hour`/`weekday`/`heatmap`/`custom`/`list`. Semantic validation happens only on these paths (default, direct/custom name, list) and on TUI saves, via `internal/querydef` (full parse) — unrelated view-definition errors never block the nine layout-affected static table commands, which resolve the layout with the isolated `ParseOutputLayout` entry (a valid layout still applies; an invalid `query.output` fails them before the database opens; a top-level query problem silently falls back to the default columns). `query summary` never reads the layout. Invalid query configuration never blocks collection, `daemon status`, the daemon, `config set`, or `config show`, which keep propagating and rewriting the offending entries verbatim.
- The Codex rollout parser identifies a replay only when an event contains valid `total_token_usage`, using either the latest signature for the same `limit_id` or the complete `(total,last)` signature of the adjacent token event. It does not deduplicate the whole table, preserving legitimate counter resets. Deduplication only affects this in-memory parse and does not automatically clean historical duplicate messages already in the database.

## Database Tables

The schema is in `migrateV1` in `internal/db/schema.go` (`user_version=1`).

| Table | Purpose |
|----|------|
| `messages` | Primary token ledger, storing per-request tokens under the `(client, id)` key. |
| `sessions` | Session metadata (client/directory/project/title/title_source/title_index_ts/parent/time), with no token columns. |
| `sync_state` | Incremental-sync cursor, storing `cursor_value` and `cursor_id` by `(client, source)`. |
| `raw_router_logs` | Router-middleware staging table containing raw RouterLog records for attribution backfill. |
| `collection_log` | Collection-completion records, marking collected dates and message counts by `(date, source)`. |
| `collection_errors` | Collection-failure records with `retry_count` and `resolved` state. |
| `file_scan_log` | File-scan checkpoints (`mtime`/`size`/`last_line_offset`). |
| `raw_client_sessions` | Legacy session staging table; unused by the current production path. |

### Schema Migrations

`user_version` gates forward-only migrations, each committed in a single transaction: v2 rebuilt `file_scan_log` as the startup scan-gate state table; v3 added `raw_router_logs.data_source` (separating proxy-direct rows from `codex_session` sync rows); v4 renamed the stored mimocode client from the legacy `Xiaomi MiMo / MiMo Code` to `MiMo Code` in both `messages` and `sessions`; v5 adds the MiMo Desktop split: it recreates the legacy trigger with an extra side effect (a legacy-name write also re-arms the split-reconciliation pending marker), creates split triggers that rewrite `MiMo Code` writes into `MiMo Desktop` for sessions already known to be Desktop, and writes the initial reconciliation pending marker — all before bumping `user_version` to 5; v6 adds `sessions.title_source` (NOT NULL, default `''` for historical rows of unknown origin) and `title_index_ts` (NOT NULL, default 0) to carry the Codex title source-priority merge and the index-record anti-regression timestamp — no data backfill, the runtime title sync fills indexed rows and backfills stable child-thread fallback titles for still-empty legacy sessions; v7 adds `messages.duration_ms` (NOT NULL, default 0 = not recorded) for the estimated per-request duration — again no data backfill: rows collected before v7 keep 0 and are backfilled naturally whenever their source files are re-read. v4 and v5 ship together in v0.1.11. Because `client` is part of both tables' primary keys, v4 does not run a bare UPDATE: it folds legacy rows into `MiMo Code` rows via the same `ON CONFLICT` semantics as the DAO upserts (deterministic merge when the same id exists under both names — no primary-key conflict, no duplicated tokens), deletes the legacy rows, then creates two persistent `BEFORE INSERT` triggers that rewrite any legacy-name write coming from an older rolled-back binary into a `MiMo Code` upsert, and finally bumps `user_version` to 4.

### Client Identity

The mimocode source produces two canonical clients: `MiMo Code` (CLI) and `MiMo Desktop` (the desktop app), mirroring Claude Code/Claude Desktop under the single `mimocode` config key (config.toml, CLI flags, and the config TUI — the config UI never shows the client names). Attribution is decided per session from `session.version` in the shared SQLite database (`model.MiMoSessionClient`): a strict `desktop-<hex-hash>` version belongs to `MiMo Desktop`; every other form — `0.x` CLI versions, the `2.1.x` series, empty or unseen version shapes — belongs to `MiMo Code`; provider/model never participate. After a v5 upgrade an automatic, resumable, lossless reconciliation re-keys existing rows by these rules on the next mimocode collection, including daemon startup catch-up (batched, each batch a single transaction: merge opposite-client history → upsert current source values → delete merged source rows → advance the pending cursor → commit; sessions that no longer exist in the source database keep their stored identity untouched). Every later mimocode write batch also builds a target client per touched session, merges all opposite-client history before writing current values, then deletes the source side in the same transaction; the split-trigger bypass protects the Desktop-to-Code direction. This makes session-version changes safe in both directions without duplicate `(client,id)` rows or token double counting. An explicit `collect all --client mimocode` re-arms pending and reruns the complete assignment reconciliation, including sessions with no remaining source messages. A query may install the migration but does not read the MiMo source database, so it leaves reconciliation pending. Rollback compatibility works through the trigger chain legacy name → `MiMo Code` → `MiMo Desktop`, with legacy writes re-arming the pending marker so a rolled-back period self-heals on the next mimocode collection. The legacy long name survives only as `model.LegacyClientXiaomiMiMoCode` for the migrations, the compatibility triggers, and a defensive display fallback — it is not a current client name.

The `antigravity` source follows the same one-key-many-clients pattern with three canonical clients — `Antigravity App`, `Antigravity CLI`, and `Antigravity IDE`: sessions are attributed by the data root they live under (`app_dir`/`cli_dir`/`ide_dir`), `collect --client antigravity` collects all three surfaces in one pass, and `query client` shows them separately. One source copy wins by valid-request count, then latest time, then App > CLI > IDE. An unfiltered scan moves previously collected requests unique to another surface into the winning session and removes duplicate rows in the same transaction. A date-filtered scan reconciles the message IDs collected in that run. Antigravity's `provider` is fixed to `Google` and does not participate in router attribution.

The `gemini` source records requests as `Gemini CLI` with provider `Google`. It reads project `chats/` directories and legacy `session-*` files. Project attribution comes from `.project_root`, the adjacent `projects.json` slug mapping, or the first recorded workspace directory, in that order. Later JSONL records of the same message replace its usage, `$patch` records carry no new usage, and `$rewindTo` preserves requests already made. Daemon catch-up reads existing sessions at startup and then polls at `daemon.poll_interval`.

Gemini CLI uses the reported total to detect whether input already includes cache reads. Tool prompt tokens count as fresh input. `input_tokens` is fresh input plus cache reads, `output_tokens` is visible output, and `reasoning_tokens` records thoughts. The total sums fresh input, cache reads, visible output, and thoughts. A record with only a reported total keeps that value. Cache creation and duration are recorded as zero.

### Token Columns in `messages`

| Column | Meaning |
|----|------|
| `input_tokens` | Raw input, including cache. |
| `fresh_input_tokens` | Actual fresh input after removing cache (`model.SubtractCache` calculates it for WorkBuddy/ZCode/Codex; input for AutoClaw/Antigravity/Claude/OpenCode/MiMo is already fresh and is used directly). |
| `output_tokens` | Output tokens. |
| `cache_read_tokens` | Cache-hit reads. |
| `cache_create_tokens` | Cache-creation writes. |
| `reasoning_tokens` | Reasoning tokens, retained as a detail field. |
| `total_tokens` | Total tokens. |
| `duration_ms` | Estimated per-request duration in milliseconds (0 = not recorded). Estimated from Claude and Codex session logs — Claude by walking the parent chain of the reply's first block to the request start, Codex by an event-order state machine over boundaries, model outputs, and usage records; both cover the whole request including the first-token wait and only record a value when output ≥ 200 tokens and the duration is between 1s and 1h. Antigravity instead takes the client's native record — first-token wait plus streaming output in milliseconds, read from the companion native database — and records it under the same output/duration gate (output ≥ 200 tokens, duration between 1s and 1h). |

Queries directly SUM `fresh_input_tokens` and `total_tokens`: values come from the source, are not inferred by client, and reasoning is not added again. Duration metrics never average averages: `avg_dur` and `speed` are computed from three additive per-group components (duration sum / count of requests with a duration / output sum of those requests), so merged rows and totals stay exact; groups without any recorded duration show `—`.

## Module Responsibilities

| Module | Responsibility | Key interfaces |
|------|------|----------|
| `buildinfo/` | Normalizes version/build metadata: injected values → `debug.BuildInfo`/VCS fallback → `dev`/`unknown`; shared by the version subcommand and `--version` flag. | `Current()`, `Info.Short()`, `Info.Detail()` |
| `cli/` | Cobra command assembly, including version/config show; the `daemon` group uses `control.Manager`, the `serve` group manages the web server lifecycle, and config set/TUI use `configapp.Application`. | `NewRootCmd()` |
| `configapp/` | Configuration application layer: `ApplyConfig` atomically orchestrates revision protection, writing, autostart synchronization, stale cleanup, and action suggestions under a lock; `AnalyzeConfigEffects` is the impact matrix. | `Application.ApplyConfig()`, `AnalyzeConfigEffects()`, `Revision()` |
| `runtimecfg/` | Configuration parsing boundary: effective parsing, validation, registry default paths, and user-layer snapshots. | `LoadEffectiveConfig()`, `ResolveEffectiveConfig()`, `ValidateUserConfig()`, `ConfigPath()` |
| `control/` | Process-control layer: fixed control lock, Start/Stop/Restart/Inspect, and parent-child leases. | `Manager.Start/Stop/Restart/Inspect()`, `WithLock()`, `ParseParentLease()` |
| `daemon/` | Daemon core, daemon lock, PID, detached spawn, and startup catch-up. | `Run()`, `AcquireLock()`, `IsDaemonRunning()`, `SpawnDetached()` |
| `runmeta/` | Two-file metadata protocol: PID plus runtime-state, using complete-file replacement. | `WritePIDFile()`, `WriteRuntimeState()`, `ReadPIDFile()`, `CleanupStaleMetadata()` |
| `fileutil/` | Cross-platform complete-file replacement and temporary-file cleanup. | `ReplaceCompleteFile()`, `CleanupKnownTempFiles()` |
| `service/` | Cross-platform autostart-definition management, decoupled from the runtime layer. | `SyncWith()`, `AutoStartManager.Status()`, `StopCurrent()` |
| `update/` | Self-update core (non-CLI): version parsing, platform asset mapping, the `SHA256SUMS` manifest, GitHub Release lookup, download, source verification, and install orchestration. Directly imports `config`/`control`/`fileutil` plus the standard library, with the `buildinfo` version literal and `runtimecfg` effective config injected via seams; does **not** depend on `internal/cli`, and the CLI only parses flags, assembles dependencies, and formats results. | `Service.Check()`, `Service.Apply()`, `ParseVersion()`, `ParseManifest()`, `AssetName()`, `VerifyProvenance()` |
| `config/` | User-configuration read/write, dotted-key get/set, and default template. | `LoadUserConfigAuto()`, `Set()`, `Get()`, `MarshalUserConfig()`, `DefaultConfigTemplate()` |
| `model/` | Shared structures including Message, Session, SyncCursor, and RouterLog. | `Message`, `Session`, `SyncCursor`, `SubtractCache()` |
| `db/` | SQLite connection management, schema migration, and table DAOs. | `Open()`, `UpsertMessages()`, `UpsertSessionMeta()`, `SetSyncCursors()`, `QueryRouterLogsByMessageIDs()`, `BackfillRouterFields()` |
| `collector/` | Parses raw data from each source and returns `CollectResult`. | `Collector.Collect()`, `RouterAdapter.CollectLogs()` |
| `engine/` | Collection orchestration: dependency assembly, main loop, transactional writing, retries, and result validation. | `NewDeps()`, `RunCollect()`, `RunRetryWithDeps()`, `RunRouterBackfill()`, `ValidateResult()` |
| `analyzer/` | Daemon monitoring: ChangedFile/Incremental/router-source collection triggers, debounced merging, and a serialization lock. | `NewFromConfig()`, `JSONLWatcher`, `SQLitePoller` |
| `querier/` | Real-time aggregation from messages and formatted output. | `ByClient()`, `ByModel()`, `ByProject()`, `ByHour()`, `ByWeekday()`, `Heatmap()`, `HeatmapMatrix()`, `RunDimensionView()`, `RenderDimensionView()`, `Sessions()`, `RenderSessions()`, `Summary()`, `StatsBetween()`, `ScanRange()` |
| `web/` | Local web server of the `serve` command group — usage data is read-only, the only write path is the config save: the embedded HTML page (charts rendered client-side from numeric rows) and JSON endpoints (`/api/meta`, `/api/dashboard`, `/api/config`). All queries of one request share a single read-transaction snapshot and `/api/dashboard` returns final server-shaped rows, so the browser never re-truncates or re-aggregates (the full payload contract lives in the [Web Interface Guide](dashboard.md)). | `NewServer()` |
| `charts/` | Legacy SVG chart package (bars, lines, pies, weekday-by-hour heatmap) with no remaining callers; retained until its removal is decided. | — |
| `querydef/` | Query view vocabulary: builtin dimension constants, builtin view names, and the reserved-name list shared by the query/watch view-name parsing in `cli`. | `BuiltinDimensionNames()`, `IsReservedName()` |
| `fmtx/` | Shared display-formatting helpers: thousands separators, signed K/M/B tokens, change coloring classes, and change percentages. | `Thousands()`, `SignedTokens()`, `CountChange()`, `ChangeClass()`, `ChangePercent()` |
| `tui/` | Interactive configuration-editing TUI (dual edit/display models; manual saves use `ApplyConfig`; includes autostart toggle). | `Run()` |
| `logger/` | Built on log/slog, with daily rotation and automatic cleanup. | `Init()` |

## Run Modes

### CLI Mode (One-Off Execution)

```
User runs a command → load configuration → collect/query/edit configuration → print results → exit
```

Command groups: `version` (five-line detailed output), Cobra's built-in `help` and `completion`, `config` (interactive TUI with `show`/`init`/`get`/`set` subcommands), `collect` (with `all`/`router`/`retry`), `query` (with `client`/`model`/`provider`/`project`/`day`/`month`/`hour`/`weekday`/`heatmap`/`session`/`summary` plus `custom <name>` and the read-only `list`), `errors`, `watch` (interval-refreshed `query` output), `doctor` (read-only health check), the `daemon` group (`start`/`status`/`stop`/`restart` managing the collection daemon), the `serve` group (`start`/`status`/`stop`/`restart` managing the local web server — usage data read-only, the config save its only write path; bare `serve` only prints help), `update` (self-update to the latest or a given version), and the hidden internal `_run`, `_serve-run`, `_update-helper`, and `_update-cleanup`. The root command also has the `-v, --version` flag for one-line short output. The former top-level `start`/`status`/`stop`/`restart` commands and the analysis commands `chart`/`compare`/`export`/`forecast`/`report`/`top` were removed in the command-surface consolidation (see the [CLI Reference](cli.md) migration section).

Running `token-usage` with no arguments only prints help; it neither starts the TUI nor the daemon. See the [CLI Reference](cli.md) for the full command tree, arguments, flags, exit codes, and examples.

Use cases: manual invocation, scheduled cron jobs, and script integration.

### Daemon Mode (Real-Time Monitoring)

```
daemon start spawns _run → parent-child lease grants authority → child obtains daemon lock → starts monitor goroutines
                                      │                         + starts startupCoordinator
                                      ├── fsnotify watches Claude JSONL (ChangedFile source)
                                      ├── fsnotify watches Codex rollout JSONL (ChangedFile source)
                                      │   + periodically polls the Codex state DB (Incremental source)
                                      │   + periodically polls the Codex title index (SyncTitles source)
                                      ├── fsnotify watches WorkBuddy JSONL (ChangedFile source)
                                      ├── periodically polls the OpenCode DB (Incremental source)
                                      ├── periodically polls the ZCode DB (Incremental source)
                                      └── periodically polls the CC Switch DB (router source)
```

Use cases: real-time usage inspection and continuous background monitoring.

**Trigger semantics** (distinguished by `CollectRequest` fields):

- **ChangedFile**: triggered by JSONLWatcher (fsnotify watches `.jsonl` changes and debounce merges frequent write events); also back-submitted for files already present in a directory the watcher takes over at runtime (newly created, moved in, or recovered after a fault) — those writes predate the watch registration and produce no events. Scans only the changed single file. Covers claude / codex sessions / workbuddy projects / autoclaw agents.
- **Incremental**: triggered by SQLitePoller (periodically polls mtime; in WAL mode it uses max(db, -wal)); reads incrementally using `sync_state` cursors. Covers opencode / zcode / mimocode / Codex state DB.
- **router source** (`Source=router`): triggered by the router DB poller; backfills router fields only and does not call a client collector. It is assembled from enabled clients that declare a Router configuration (currently only the `cc_switch` case). When the whole round succeeds, collection errors previously recorded for the same source whose message matches a router stage prefix are resolved automatically within the same transaction, regardless of the date they were recorded on.
- **SyncTitles**: submitted unconditionally on every poll of the Codex title-index poller (a bounded periodic poll, not change-triggered); it syncs `session_index.jsonl` hits into `sessions` (UPDATE-only, guarded by the title-source priority and the applied-record timestamp — a rebuilt older snapshot cannot regress a synced title) and backfills the stable child-thread fallback for legacy sessions that are still untitled (the incremental cursor never revisits old threads and the scan gate may skip unchanged rollouts), without calling a collector. The periodic form also guarantees retry after a failed sync without depending on the file changing again. Additionally, every RunCollect round that attempts codex runs the same title sync after collection, covering CLI manual collects and daemon catch-up.

Claude's configured root (`projects_dir`) keeps the original watch-failure semantics; the auto-discovered CC Switch account root is attached as an optional watch root, so a registration or traversal failure only logs a warning while the main root stays monitored. The Claude Desktop Cowork roots (`<Claude data dir>/local-agent-mode-sessions`, including the 3P `-3p` variant) are attached as optional watch roots in the same way: only `.jsonl` files under the controlled `.claude/projects/...` transcript layout trigger incremental collection, while `audit.jsonl`, `usage-ledger/*.ndjson`, `uploads/*.jsonl`, and `skills-plugin/` events are discarded; a missing or failed Cowork root is a silent no-op. Cowork mapping JSON files are not watched — metadata is refreshed on the next transcript change or full sweep, not in real time. Watch takeover follows directory symlinks inside the Cowork coverage area (the watch is registered on the resolved real path while enumeration, the controlled-layout check, and event reporting stay on the logical path under the configured root), matching the full sweep's per-level `os.Stat` coverage, so writes still trigger incremental collection when a session directory's `.claude` or `projects/session/` points outside the watched surface — including when that target is created while the watcher runs. A directory symlink created for the first time at runtime (for example `.claude`) reuses the same takeover rule (watch the real target, enumerate and report on the logical path, register the alias), so a `projects/session/` directory and transcript created later inside the link target still trigger collection. When the watch registration for the real target fails it is deferred (a failed retarget is deferred too), and ticker retries still watch the real target while enumerating the logical path; the retry state is cleared only after registration succeeds. Directory symlinks of other clients (e.g. Codex) are not followed, so a target outside the configured root never widens the watch or collection scope. The link mapping only applies when an event has no native collectability of its own — if the link target already sits inside another watched root (say a session's `uploads/` pointing at Claude's `projects_dir`), the event keeps its original root instead of being rewritten. When several logical entries share one real directory (a legal `projects/session/` link and another session's `uploads/` link pointing at the same outside target), the event is rewritten through the first entry that has collectability rather than simply the last one registered, so a non-transcript entry such as `uploads/` can never shadow the legal entry. If a deeper non-collectable entry (an `uploads/` link targeting a subdirectory of the same tree) has no collectable path, the rewrite falls back to shallower matching prefixes; file events and new-directory takeover follow the same rule. Directory takeover classifies candidates by the controlled layout's valid ancestors (including a `.claude` or session directory whose `projects/` has not been created yet), so a newly created layout cannot fall back to an `uploads/` entry; the native Claude subagent layout (`<proj>/<session>/subagents[/workflows/<runId>]`, which only admits `agent-*.jsonl`) also counts as takeover-eligible, so a subagents directory cannot be taken over through a Cowork alias and lose its parent session and title; a directory create/move event keeps its native entry only when that native path really is eligible for directory takeover (typically an `uploads/` link to Claude's `projects_dir`: a directory moved into the main root is taken over as the main root and its existing transcripts are back-submitted). A path that merely sits inside a watched root but in an excluded location such as `uploads/` is not eligible, so the lookup continues to legal aliases (for example another session's `.claude/projects/session/`) instead of letting the Cowork alias block the legal entry. After a link is deleted or retargeted, events still delivered by the stale target watch are dropped because they no longer have a valid attribution. When the watcher takes over a runtime-created, moved-in, or recovered directory, it back-submits the session files already present in that tree; the pre-existing stock at startup is covered by the startup catch-up. Failed directories are recorded as minimal subtrees and retried for watch takeover every 10 seconds by default — on success the subtree is collected once more and leaves the retry set, so a persistent fault never re-collects healthy sibling sessions periodically. Watch takeover and transcript enumeration skip links back to a real directory on the current recursion path. Separate logical entries can still share a target. The watcher tracks each entry’s ownership of the resolved watch path and releases that watch when its last owner is removed.

For a client with a router configured that supports attribution, every round (ChangedFile / Incremental / CLI date mode) also recomputes attribution against the already-staged `raw_router_logs` rows once its messages are persisted — the Claude family by `message_id`, Codex by session ID plus a 300s time window over both sides in full for the touched sessions — so an attribution is still backfilled when the router log arrived before the message (the router round's UPDATE missed it and the cursor already moved past) or across midnight boundaries. Rounds of other clients — without a router, or with a legacy router configuration on a non-router-capable client — neither query nor backfill; legacy configurations keep writing raw logs only.

WorkBuddy's SQLite database provides per-session metadata — title, custom title, working directory, mode, and expert identity (`is_playground`, `expert_id`) — which feeds project attribution, expert-client identity, and title resolution, and is a hard dependency of collection (a missing database path, a file that cannot be opened or read, or a missing column fails the whole round). It has no poller; instead, a purely time-based full-review submitter re-submits a full WorkBuddy review on every tick, so metadata-only changes (expert, title, playground flag) and source-database recovery are processed even when no JSONL file changed.

**Concurrency protection**: CLI collection and the daemon are mutually exclusive through the daemon lock (`<data_dir>/token-usage.lock`) so they cannot write SQLite simultaneously. Before opening the database, `collect` pre-checks the daemon lock and rejects collection when it is held; the daemon's serialization lock executes all collection work in order. `daemon start`/`daemon stop`/`daemon restart`/`config set` instead serialize control operations through the control lock (described below).

## Process-Control Architecture

Daemon control uses two locks, a parent-child lease protocol, two-file metadata, and a complete-file replacement contract. Together they preserve both “definition layer decoupled from runtime layer” and atomic control operations.

### Control Lock and Daemon Lock

| Lock | Path | Held for | Purpose |
|----|------|--------|------|
| **control lock** | Fixed at `~/.token-usage/token-usage.control.lock` | Short term (hundreds of milliseconds to seconds) | Serializes control operations such as daemon start/stop/restart and `ApplyConfig`; its fixed path does not change with `data_dir`, decoupling control signals from the data directory. |
| **daemon lock** | `<data_dir>/token-usage.lock` | Long term (the daemon lifetime) | The **only source of truth for daemon liveness**; holding it means “running.” |

They are different concepts and are never directly nested in one process:

- Under the control lock, `control.Manager` uses `daemon.IsDaemonRunning(lockPath)` only to **detect** the daemon lock (it does not acquire the lock or probe a process), then decides whether to spawn, stop, or inspect.
- The `_run` child is considered successfully started only after committing the daemon lock; acquiring and releasing the control lock is separate from the daemon lock.
- Control-lock acquisition waits for at most 15 seconds (polling every 100ms). Proactive context cancellation returns `Canceled`; a timeout (from the operation or the supplied context deadline) is uniformly mapped to `ErrControlLockTimeout` so callers can handle it consistently.

### Parent-Child Control Lease (Avoids `daemon start` Deadlock)

When `daemon start`/`daemon restart` spawns `_run`, the parent holds the control lock while it waits roughly five seconds for readiness. If the child also needed that lock, a deadlock would occur. The parent-child lease solves this:

- While holding the control lock, the parent (`daemon start`/`daemon restart`) creates a one-time `instanceID` and an anonymous unidirectional pipe. The parent holds the write end; the child inherits the read end (the file descriptor is passed through `os/exec` `ExtraFiles` on POSIX and an inheritable handle on Windows). The pipe carries no business data: EOF on its read end only means that the parent control lease has disappeared.
- The `instanceID` plus read-end identifier are conveyed through three internal environment variables (`TOKEN_USAGE_START_INSTANCE` plus `TOKEN_USAGE_LEASE_FD` on POSIX or `TOKEN_USAGE_LEASE_HANDLE` on Windows). Before spawn, these internal variables are removed from the child environment to prevent stale values from being misinterpreted.
- The child starts a lease watcher that blocks reading the read end. The watcher and the daemon-lock acquisition path commit through the same mutex state machine (`LeaseStateMachine`):
  - If EOF occurs first and the daemon lock was not acquired, the child cancels startup, writes neither PID nor runtime-state, and exits with code 0 (`ErrParentLeaseLost`).
  - If the child acquires the daemon lock first (commit), later EOF only means that the parent command has ended and does not stop the daemon.

Both `_run` startup paths meet the invariant that “a control lease exists continuously from reading effective configuration through acquiring the daemon lock”:

- **Parent-lease path** (`_run` spawned by `daemon start`): the parent authorizes the child while holding the control lock; the child does not acquire it.
- **Independent path** (started directly by launchd/the Registry): without a valid parent lease, it acquires the control lock itself (15-second timeout). On timeout it exits successfully with code 0 instead of entering the main loop, avoiding conflict with an in-progress control operation and preventing launchd KeepAlive from immediately relaunching it on macOS.

### Two-File Metadata (PID + Runtime-State)

The daemon lock is the sole liveness source of truth. PID/runtime-state are **best-effort** location/status metadata: when they cannot be read, callers degrade safely (`daemon status` shows “PID metadata unavailable” / “startup phase unknown”; daemon start/stop take the safe error path) and never return a half-ready “ready” state.

| File | Path | Content |
|------|------|------|
| PID file | `<data_dir>/token-usage.pid` | Text `"<pid> <instanceID>"` (the old `"<pid>"` form remains readable, but it cannot satisfy the instanceID ready handshake). |
| runtime-state | `<data_dir>/token-usage.runtime.json` | `RuntimeState` JSON: `pid`/`instance_id`/`monitor_ready`/`catch_up`/`catch_up_failures`. |

`control.Inspect` combines daemon-lock liveness with `runmeta` reads of PID/state. `PhaseAvailable=true` only when the runtime-state PID and instanceID both exactly match the PID file; otherwise it degrades. Phase information is display-only and does not participate in autostart drift detection.

Cleanup has two forms: `CleanupStaleMetadata` cleans PID + state + precise temporary files according to the stale protocol after confirming the daemon lock is not held; `CleanupOwnedMetadata` cleans them on normal exit after confirming instanceID ownership. It independently checks ownership for PID and state so PID reuse cannot delete another generation's file.

### Complete-File Replacement Contract

All persistent metadata/configuration writes use `fileutil.ReplaceCompleteFile`, avoiding partial or torn writes:

- It creates a temporary file (`.<base>.tmp-*`) in the target's **same directory and volume**, writes the complete bytes, then `Sync`s/`Chmod`s/`Close`s it before atomically replacing the target.
- POSIX uses same-directory `rename`; Windows uses `MoveFileEx` with `MOVEFILE_REPLACE_EXISTING`.
- Callers cannot pass a temporary path or replace the underlying operation. Any failing step attempts temporary-file cleanup; if both replace and cleanup fail, `errors.Join` retains the primary cause.

This contract covers PID files, runtime-state, and `config.toml` (written by `ApplyConfig`). Remaining temporary files (for example after a crash) are removed by `CleanupKnownTempFiles` using an **exact basename prefix** only (never similar names, directories, or symlink targets), and only on a lock-held path.

### Runtime State (`daemon start`/`daemon stop`/`daemon restart`/`daemon status`)

`daemon start`: under the control lock, load configuration → determine liveness from the daemon lock → if already running, return its PID idempotently → otherwise detached-spawn `_run` with a parent lease → wait until all six readiness conditions hold (PID/instanceID in the PID file, daemon lock, and PID/instanceID/`monitor_ready` in runtime-state; poll for five seconds) → success. On timeout, it attempts to terminate only this child and cleans metadata only when the lock has been released and ownership still matches.

`daemon stop`: under the control lock, load configuration → determine liveness from the daemon lock → if not running, return idempotently → if running, stop by platform (macOS: always first idempotently try `bootout` for the current label, then send SIGTERM to the exact read PID if the lock remains held; Windows: `taskkill` the exact PID) → define success as **daemon lock released** (poll for five seconds), never by deleting a PID file to simulate success.

`daemon restart`: stops the old daemon and starts a new one within one control-lock acquisition. If none is running, it returns `ErrRestartNotRunning` and suggests `daemon start`. macOS tradeoff: after `bootout`, the new process runs detached and loses KeepAlive management for the current login session. The plist remains and reloads at the next login. Saving configuration only maintains the definition file; it does not proactively bootstrap the current job.

`daemon status`: read-only (`Inspect` does not acquire the control lock). It returns a consistent snapshot of runtime state, startup phase, data directory/poll interval, and five-state autostart drift detection.

### Autostart State (Definition Layer Decoupled from Runtime Layer)

`internal/service` splits autostart into two layers:

- **Definition layer** (`SyncWith` / `AutoStartManager.Status`): only writes or deletes the service definition; it **never touches the current process**.
  - macOS: a LaunchAgent plist under `~/Library/LaunchAgents/` (does not call `launchctl bootstrap`; it loads automatically at login).
  - Windows: an `HKCU\...\Run` Registry value (does not spawn; Disable does not taskkill).
- **Runtime layer** (`daemon start` / `daemon stop` / `daemon restart`): only manages the current process—`daemon start` explicitly performs a detached spawn and `daemon stop` explicitly stops it while retaining the definition.

`config set daemon.autostart` and TUI saves both call `ApplyConfig`, which idempotently converges `service.SyncWith`. **Flipping autostart never starts or stops the current daemon**: enabling only writes the definition (the current process is unchanged; it takes effect next login), and disabling only deletes it (the current daemon keeps running; it does not start next login). Apply it in the current session manually with `daemon stop` then `daemon start` (or `daemon restart`).

**Drift detection**: `daemon status` read-only compares configuration (autostart on/off) with the actual service state (`Exists` + `SpecMatches`) and distinguishes five states: enabled / autostart on but definition missing / content differs / autostart off but definition remains / not enabled. It only suggests saving configuration again; it never writes anything.

### ApplyConfig (Configuration Application Orchestration)

`configapp.Application.ApplyConfig` is the common entry point for `config set` and TUI saves. Under the control lock, it atomically completes ten stages: clean configuration temp files → reread raw configuration to calculate revision and compare it to `expectedRevision` (mismatch → `ErrConfigChangedExternally`, no write) → parse previous/current effective configurations → validate and check data-directory migration prerequisites → inspect runtime state → marshal once and decide whether to write/no-op based on raw changes → run `service.SyncWith` to synchronize autostart definitions (failures go to `PartialErrors` and do not roll back) → clean old stale metadata when `data_dir` changes → produce action suggestions with `AnalyzeConfigEffects` → release the lock.

**Configuration impact matrix** (`AnalyzeConfigEffects`) outputs actions based on effective-configuration changes:

- client disabled → enabled or path changed → `collect all --client X` (the new `collect all` already includes the router phase, so the same client is not added twice to the router list).
- client router changed (empty → R or R1 → R2), or a router `db_path` change → `collect router --client X` for affected enabled clients. A `provider_aliases` change is query-only and triggers neither collection nor router backfill.
- daemon `poll_interval`, log fields, or any client/router/path change (excluding autostart alone) → `RuntimeChanged` (a running daemon needs restart).
- only `daemon.autostart` changed → **not** a runtime change (it affects only the next-login definition).
- only `[refresh]` query-refresh intervals changed → effective config **changed** (so saves are reported as saved) but **not** a runtime change: the intervals are consumed by the web usage page and `watch`, never by the collection daemon.

**Action suggestions** (merged by runtime state): if the daemon is running and collection is needed, use `daemon stop` → all collection commands → `daemon start`; if only `RuntimeChanged` applies while it is running, use `daemon restart`. Warnings (historical data at the old path is not deleted; old router associations are not removed when rebinding, and so on) are printed as explanations.

**stdout/stderr contract**: the stable success line `✓ <key> = <value>` goes to stdout; action suggestions, explanations, and warnings go to stderr. A revision conflict writes no success line to stdout and exits nonzero (a retry automatically rereads); a partial failure writes the success line because configuration was persisted, writes failures to stderr, and exits nonzero. A `data_dir` migration requires `--confirm-migrate` and a stopped old daemon.

**Read-only effective-reading path**: `config show` reuses `cli.loadConfig()` → `runtimecfg.LoadEffectiveConfig` (the single parsing boundary of `LoadUserConfigSnapshot` → `ValidateUserConfig` → `ResolveEffectiveConfig`) and serializes TOML to stdout. It does not duplicate defaulting logic; it is read-only with no runtime side effects—it creates no config/database/log/daemon metadata, acquires no process lock, and does not synchronize autostart. In contrast, `config get` reads only raw user-configuration values (without expanding `~` or filling defaults).

### Startup Catch-Up (Closes the daemon stop → collect → daemon start Data Window)

`daemon.startupCoordinator` sequences monitor readiness → runtime-state → catch-up so incremental data created during daemon stop → collect → daemon start is not missed:

1. Wait for every analyzer monitor to be ready (the ready barrier); if the context is canceled, write no state and perform no catch-up.
2. Write ready state (`monitor_ready=true, catch_up=pending`); a failure is fatal, and the daemon immediately cancels the analyzer.
3. Write running state (`catch_up=running`); on failure, log the failure, keep the daemon running, and continue with catch-up.
4. Submit catch-up work in order through the analyzer serialization lock, following enabled client names in ascending order. For each client, send the client-source request first (opencode/zcode/mimocode use incremental cursors; claude/workbuddy/autoclaw/dsh/antigravity/gemini scan existing sessions with no date; Codex does state increment first then a full rollout scan), then the client's router incremental request if configured. Any failure is counted once for that request and does not skip later work.
5. Write final state: zero failures means `succeeded`; otherwise `failed` plus the exact failure count. Failures do not stop the daemon.

Catch-up covers the window from the last manual collection until monitoring is ready. As long as the daemon starts successfully and finishes catch-up, incremental data created in that window is collected. Partial catch-up failure appears in `daemon status` (`catch_up=failed`) and `errors`.

## Self-Update Architecture

`internal/update` carries the self-update core. The `update` CLI command only parses flags, assembles dependencies, and formats results — it calls `update.Service` through a narrow `Check`/`Apply` interface. The package directly imports `config`, `control`, `fileutil`, and the standard library, with the `buildinfo` version literal and `runtimecfg` effective config injected via seams rather than imported; it does **not** depend on `internal/cli`, keeping the core testable without cobra.

### Official-Source Verification

The sole trusted repository is `YuLaiZ/token-usage`. Download URLs are reconstructed from a fixed prefix plus the verified tag and the expected asset name; the Release JSON's `browser_download_url` is never trusted. All HTTP is HTTPS-only with a fixed `User-Agent`, bounded timeouts, a response-size cap, and status-code checks.

### Update Trust Chain

If a restricted same-directory POSIX transaction journal already exists, `Apply` resolves that local transaction before version comparison or source verification. This path introduces no new binary or download: its paths are derived from the current executable and journal nonce, and recovery rechecks the recorded hashes before it restores a consistent file and daemon state.

For a new replacement, a run proceeds only when every link holds:

1. The requested tag is parsed strictly (`vMAJOR.MINOR.PATCH[-rc.N]`; no leading zeros).
2. The target version is strictly higher than the current one.
3. The current binary's source is verified — its SHA256 must equal the official asset hash for the current version. A `dev`/pseudo version, a non-regular file or symlink, or a hash mismatch marks the source untrusted and yields manual-install guidance instead of an overwrite. A hash mismatch (e.g. a re-signed binary or `go install pkg@vX.Y.Z`) or a dev build can be overridden explicitly with `--force`: structural and target-asset checks still run, `consume`/`sweep` remain trusted-only, and the result is reported as forced, never as trusted. Symlinked copies and non-official tags cannot be forced.
4. The target asset is downloaded with streaming SHA256 and compared against the `SHA256SUMS` manifest (`ParseManifest`).
5. The staged binary is re-checked with `--version` (second check) before it may replace the live binary.
6. Replacement happens inside the control lock (see below).

By default only the latest **stable** Release is selected; a prerelease is reached only through an explicit `--version v…-rc.N`.

### Transaction and Daemon Coordination

`control.Session` exposes lock-held `Stop` and `StartWithExecutable` (the latter takes an explicit new target path). Within one control-lock callback, `update` performs `Inspect` → (if running) `Stop` → install → (if it was running) `StartWithExecutable`, or rollback-restart. It does **not** nest `Manager.Start`/`Stop`/`Restart` inside the lock callback, which avoids self-deadlock. `update --check` creates no `control.Manager`, acquires no control lock, and creates no `~/.token-usage` configuration directory.

### POSIX vs Windows Replacement

- **POSIX**: same-directory atomic rename. The installer writes a backup, renames the new binary into place, `fsync`s, and on failure rolls back; an interrupted run is recovered from its journal on the next `update` invocation.
- **Windows**: staged replacement. The parent process (the running `update`) writes a helper plan, copies a hidden helper executable, captures the parent's process identity, and spawns the hidden helper; the parent then returns the sentinel `ErrDeferredToHelper`. `Apply` carries this as `ApplyResult.Deferred`, so the CLI can explicitly report that background replacement has been queued rather than confuse it with an incomplete installation. After the parent exits, the helper takes the control lock, replaces the running `.exe` with `MoveFileEx`, restarts the daemon if needed, and writes its result; a cleanup step (a hidden command on the new target) then removes the temporary files once the helper has exited. The helper waits on the parent/helper via explicit process identity (PID plus creation time), avoiding PID-reuse TOCTOU. The `_update-helper` and `_update-cleanup` commands are hidden internal commands (absent from `--help`) and must not be invoked directly.

Windows staged replacement is implemented (the code path is wired through `update.NewWindowsInstaller()` and the helper runner), but real-machine acceptance is performed during the release-candidate stage; on Windows the command therefore reports an asynchronous result and never claims completion.

## Package Dependencies

Dependencies flow from top to bottom; reverse dependencies are forbidden:

```text
cmd/token-usage → cli

cli → control / configapp / runtimecfg / daemon / config / querier / engine / collector / analyzer / model / service / fileutil / db / logger / buildinfo / update / querydef / web / tui / ui
tui → configapp / runtimecfg / config
configapp → control / runtimecfg / service / fileutil / config
control → daemon / runmeta / runtimecfg / config
daemon → runmeta / fileutil / analyzer / engine / db / logger
update → control / config / fileutil (buildinfo version literal and runtimecfg effective config injected via seams, not imported)
runmeta → fileutil
runtimecfg → config
web → config / configapp / control / querier / querydef / runtimecfg / service / ui
charts → querier / ui
querydef → ui
fmtx → querier
buildinfo → standard library (runtime / runtime/debug)
fileutil → standard library (+ golang.org/x/sys on Windows)
```

Key points:

- `cli` is the top-level composition layer; `tui` does not import `control` or `service` directly (it is decoupled through `configapp`'s `ApplyFunc`).
- `cli → buildinfo`: root-command assembly calls `buildinfo.Current()` once to take a snapshot shared by the `--version` flag and `version` subcommand. `buildinfo` is a leaf package that depends only on the standard library and is not imported back into lower-level business packages.
- `cli → update`: the `update` command assembles a real `*update.Service` through a narrow `Check`/`Apply` interface; `update` depends on `control`/`config`/`fileutil` directly, while the `buildinfo` version literal and `runtimecfg` effective config are injected via seams. `update` does not import `internal/cli`, keeping the self-update core testable without cobra.
- `control` depends on daemon lock liveness and detached spawn (`daemon.IsDaemonRunning` / `daemon.SpawnDetached`), but it does not call `daemon.Run`.
- `runmeta`, `runtimecfg`, `fileutil`, and `buildinfo` are lower-level leaf packages and must avoid reverse business-package imports.
- Complete-file replacement (`fileutil.ReplaceCompleteFile`) is the shared persistence contract of `runmeta` and `configapp`.

## CLI Commands

See the [CLI Reference](cli.md) for command-level details (arguments, flags, exit codes, and examples). Command implementations live at:

| Command | Implementation |
|------|----------|
| `version` subcommand + `--version`/`-v` flag | `internal/cli/version.go` + `internal/cli/root.go` (`buildinfo.Current()` is called once during root assembly). |
| `completion <bash|zsh|fish|powershell>` | Cobra built-in command that writes shell completion scripts to stdout. |
| `collect` / `collect all` / `collect router` / `collect retry` | `internal/cli/collect*.go` |
| `query` / `query <name>` / `query custom <name>` / `query list` | `internal/cli/query.go` (dimension aggregation in `internal/querier`; view definitions in `internal/querydef`) |
| `errors` | `internal/cli/errors.go` |
| `config` / `config show` / `config get` / `config set` / `config init` | `internal/cli/config_cmd.go` / `config_tui.go` / `config_show.go` / `config_get.go` / `config_set.go` / `init.go` |
| `daemon` / `daemon start` / `daemon status` / `daemon stop` / `daemon restart` | `internal/cli/daemon.go` |
| `update` / `update --check` / `update --version` / `update --force` | `internal/cli/update.go` (core in `internal/update`; the hidden `_update-helper`/`_update-cleanup` helpers live in `internal/cli/update_helper*.go`) |
| `serve` / `serve start` / `serve status` / `serve stop` / `serve restart` | `internal/cli/serve*.go` (background body `_serve-run` in `serve_run.go`; HTTP data surface in `internal/web`) |
| `_run` (hidden) / `_serve-run` (hidden) | `internal/cli/run_internal.go` / `internal/cli/serve_run.go` |

> Historical change: the former `token-usage run --daemon` command was removed and replaced by `start` plus hidden `_run` (today `token-usage daemon start`). Scripts written for older versions must migrate to `token-usage daemon start`.

## Configuration

The configuration file is `~/.token-usage/config.toml` in TOML format, and you may add comments manually. `config set` and TUI saves use `go-toml/v2` to fully rewrite user configuration, so existing comments and map-key ordering are not retained.

All clients are disabled by default: enable the ones you use with `clients.<name>.enabled = true`; the `runtimecfg` registry fills data-source paths from each tool's default location. Use a dotted key in the same section style to override a default for personalization.

The example below shows clients in the enabled state; the default template generated by `config init` ships with every client `enabled = false` (plus a commented `router` line and provider-alias example).

```toml
# Data directory for the database, logs, PID, and locks
data_dir = "~/.token-usage"

[clients.claude]
enabled = true
router = "cc_switch"          # Router attribution (Claude family and Codex)

[clients.opencode]
enabled = true

[clients.codex]
enabled = true
# paths.state_dir = "~/.codex"  # Codex state root; discovers state_*.sqlite in this directory and the sqlite/ subdirectory. Example dotted-key override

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

# Router middleware: its table name is the implementation type. For a future router,
# add its table and add a case to the assembly switch.
[routers.cc_switch]
# Omit db_path to use the default ~/.cc-switch/cc-switch.db

[provider_aliases]
"Zhipu AI Coding Plan" = "Zhipu GLM"

[daemon]
poll_interval = 30            # Collection polling interval in seconds
autostart = false             # Autostart (macOS launchd / Windows Registry)

[refresh]
dashboard_interval = 30       # Web usage page auto refresh interval (seconds; 0 = default 30)
watch_interval = 30           # Default interval for `watch` without --interval (seconds; 0 = default 30)

[log]
level = "info"
dir = "~/.token-usage/logs"
max_days = 7
```

> **Current router-attribution support**: Claude (Code/Desktop) and Codex configured with `router = "cc_switch"` receive message-level attribution backfill. Claude-family logs match by `message_id`; Codex matches proxy rows (`data_source='proxy'`) by session ID (CC Switch's `codex_` prefix stripped, matching the rollout filename UUID) with a nearest-neighbor 300s time window between the proxy row's `created_at` (seconds) and the message timestamp (milliseconds), normalized to milliseconds before comparison. Codex attribution was verified with synthetic fixtures only — no live third-party Codex routing was exercised locally; the 300s window is an engineering estimate and the first tuning point if mismatch reports arrive. Later rounds recompute the touched sessions in full and correct earlier partial-round attributions by overwriting with non-empty values, but backfill never clears an existing attribution — a message left unmatched after a correction keeps its previous value until it is matched again. Configuration entry points reject a non-empty `router` on other clients (`config set` fails up front; the TUI neither offers nor saves one); existing configurations that already contain such a value are still read without errors — their raw logs are still written to `raw_router_logs` with `MessageID` extracted per source-row `app_type` (Claude-family rows keep a usable `MessageID`), and `messages` are not backfilled because backfill runs only for router-capable clients, not because the logs lack a `MessageID`. Adding router attribution for another client requires log-protocol parsing, a poller/cursor, an `app_type→client` mapping, backfill logic, and tests; configuration alone cannot add it.

`query provider` chooses router attribution first, then the collector value. Historical empty values remain unattributed: the query never infers a provider from the client. `provider_aliases` maps any resulting provider value to a display label. The query applies aliases after choosing the effective provider and merges equal labels; the mapping never writes to `messages` or triggers re-attribution. Maintain it through the aliases page in the TUI or `config set 'provider_aliases."raw name"' 'display name'`.

## Extensibility

### Add a Data Source

Adding a client collector requires all of the following; configuration alone cannot add one:

1. Implement the `Collector` interface in `internal/collector/` (`Name()`, `SyncSources()`, `Collect(CollectRequest) CollectResult`).
2. Add the client configuration structure in `config/` and its default paths in `defaults.go`.
3. Register the collector instance in `NewDeps` in `internal/engine/deps.go`.
4. Register its monitor source in `setupFromConfig` in `internal/analyzer/analyzer.go` (a JSONLWatcher or SQLitePoller). Periodic-polling clients such as DSH, Antigravity, and Gemini CLI instead register a periodic submitter and are added to the daemon's startup catch-up request matrix.
5. Design the log protocol (source structure), poller/cursor mechanism, and `app_type→client` mapping if router association is involved.
6. Add corresponding tests (collector unit tests and daemon integration tests).

### Add Router Middleware

1. Implement the `RouterAdapter` interface in `internal/collector/`.
2. Declare `RouterCapabilities` (availability of provider/model/token data).
3. Add router configuration in `config/`: conventionally its table is `[routers.xxx]`, and **the table name is the router implementation type** (there is no redundant `type` field).
4. Change both table-name dispatch assembly switches:
   - `NewDeps` in `internal/engine/deps.go` (for collection triggers).
   - `setupFromConfig` in `internal/analyzer/analyzer.go` (for daemon polling).
5. To provide message-level attribution for a client, implement log-protocol parsing (`message_id` extraction), the `app_type→client` mapping, attribution backfill, and tests. `db.QueryRouterLogsByMessageIDs` currently recognizes only `claude`/`claude-desktop` `app_type` values.
6. No database-layer change is required; all routers share `raw_router_logs`.

### Configuration-Combination Constraints

- Multiple routers can be configured globally (multiple `[routers.xxx]` sections), but each client can currently select at most one router (`clients.<name>.router` is a single value).
- Router chains (a router feeding another router) and pre-aggregated/materialized summary tables are unsupported.

## Platform Support

| Platform | Builds | Daemon | Autostart |
|------|------|----------|----------|
| macOS (darwin) | ✅ | ✅ detached spawn (`Setsid`) | ✅ launchd LaunchAgent plist |
| Windows | ✅ | ✅ detached spawn | ✅ `HKCU\...\Run` Registry key |

Cross-compilation with `make build-all` produces darwin (arm64/amd64) and windows (amd64) artifacts.

### Builds

The three Makefile targets `make build`, `make build-all`, and `make install` consistently inject `Version`, `Commit`, and `BuildTime` into `internal/buildinfo` with `-ldflags -X` (default `VERSION=dev`). `buildinfo.Current()` takes one snapshot during root-command assembly, shared by the `--version`/`-v` flag and `version` subcommand.

Without injected ldflags, values resolve through the following fallback chains (`debug.ReadBuildInfo`):

- **version**: injected value → `debug.BuildInfo.Main.Version` (provided by the module version under `go install @version`) → `dev`.
- **commit**: injected value → `vcs.revision` from `debug.BuildInfo` (full revision; the display layer truncates to the first 12 characters) → `unknown`. A modified worktree (`vcs.modified=true`) appends `-dirty`.
- **build_time**: injected value only; it **does not use `vcs.time`** because that is the commit time, not the build time. Without injection, direct `go build` reports version `dev` and build time `unknown`; commit still follows the VCS-revision fallback and is `unknown` only without VCS metadata.

Direct `go build` normally embeds VCS metadata; the temporary cached executable used by direct `go run` may not contain `vcs.revision`, so its `commit` may be `unknown`. Use Makefile targets for stable, complete build metadata.

`version` and `--version` are purely static commands: they do not read configuration, open the database, initialize logging, or access the network.
