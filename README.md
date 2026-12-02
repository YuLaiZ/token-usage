# token-usage

> [简体中文](README.zh-CN.md) | English

A local LLM usage analytics CLI. It collects token usage from the AI clients you use, keeps each model invocation as an independent record, turns the data into reusable reports without SQL, and ships a local web interface with Usage and Config pages.

## Highlights

- **Visual analytics built in.** Hourly and weekday distributions, a weekday-by-hour heat matrix, and a live watch mode, plus a local web server (`token-usage serve start`) with an embedded interactive Usage page — preset and custom date ranges, seven headline metrics, the four built-in dimensions with a single trailing "other" row, range-matched heat maps (hour cells, date-by-hour, 4-hour slots, and a GitHub-style calendar), custom views from `query.subqueries`, top sessions with original titles, and a Config page that edits the full user configuration through the same locked, revision-checked write chain as `config set` — bilingual (Chinese/English) with five accent palettes and light/dark themes, served over a loopback, same-origin HTTP surface whose only write path is the config save. See the [Web Interface Guide](docs/dashboard.md) for the full page and API contract.
- **Build the report you actually want — no SQL required.** Define a named multi-dimensional view from `client`, `model`, `provider`, `project`, `day`, `month`, `hour`, or `weekday`; then compose built-in and custom views into a reusable, ordered report group. Set it as the default, discover it with `query list`, run it by name, and choose the metric columns in table-based reports and their order. Dimension grouping is case-insensitive across every view: case-only variants of a value merge into one row showing the spelling with the most requests (`model` rows always display upper-cased).
- Message/API-request-level accounting, including accurate attribution across dates, models, branches, and rewinds.
- Collectors for Claude Code/Desktop, OpenCode, Codex, WorkBuddy, ZCode, Zhipu-AutoClaw, MiMo Code + MiMo Desktop (two clients attributed from one shared local database via session version markers), Antigravity App / CLI / IDE (three clients covered by one config key, attributed by their data directories), DeepSeek Harness (DSH), and Gemini CLI. Claude collection covers both Code-tab JSONL and Desktop Cowork transcripts from `local-agent-mode-sessions`; Desktop-family entrypoints (including Cowork's `local-agent`) are normalized to `Claude Desktop`, with mixed-entrypoint files classified by any Desktop line.
- CC-Switch router attribution for the Claude family and Codex, backfilling the actual provider and model from proxy logs.
- Auto-discovery of CC Switch's Claude multi-account session directories, no configuration needed; see the [architecture doc](docs/architecture.md) for the coverage scope.
- Estimated per-request duration and output speed for Claude and Codex, plus per-request duration for Antigravity (taken from the client's native timing records instead of being estimated), available as optional metric columns in table reports and on the Usage page (rows without a recorded duration show `—`; only requests with output ≥ 200 tokens and a 1s–1h duration take part).
- One-off commands or a real-time background monitoring daemon (`token-usage daemon start`), with macOS launchd and Windows Registry autostart.
- A pure-Go, single-binary CLI for macOS and Windows.

*The screenshots below preview the v0.2.5 interface with demo data.*

![token-usage v0.2.5 usage page with demo data](docs/images/dashboard.en.png)

<details>
<summary>See the usage trend, heatmap, and shareable screenshot</summary>

The built-in screenshot sharing combines the overview metrics, usage trend, and heatmap into one PNG, with the selected date range and version included.

![v0.2.5 usage trend and heatmap with demo data](docs/images/dashboard-sharing.en.png)

</details>

## Quick Start

### 1. Install and Update

The official installer downloads the latest stable Release, verifies its SHA256 checksum, installs the binary under `~/.token-usage/bin`, and configures your user PATH. It needs neither `sudo` nor administrator privileges.

**Paste this into an AI agent** (it installs and verifies):

```text
Install token-usage on this machine with the appropriate official installer:

- macOS: curl -fsSL https://raw.githubusercontent.com/YuLaiZ/token-usage/main/scripts/install.sh | bash
- Windows PowerShell:
  irm https://raw.githubusercontent.com/YuLaiZ/token-usage/main/scripts/install.ps1 -OutFile "$env:TEMP\install.ps1"
  powershell -ExecutionPolicy Bypass -File "$env:TEMP\install.ps1"

Open a new terminal, run `token-usage --help` to see the commands, and verify the installation with `token-usage version`.
```

macOS:

```bash
curl -fsSL https://raw.githubusercontent.com/YuLaiZ/token-usage/main/scripts/install.sh | bash
```

Windows PowerShell:

```powershell
irm https://raw.githubusercontent.com/YuLaiZ/token-usage/main/scripts/install.ps1 -OutFile "$env:TEMP\install.ps1"
powershell -ExecutionPolicy Bypass -File "$env:TEMP\install.ps1"
```

Open a new terminal, then verify the installation:

```bash
token-usage version
```

Both the installer and a manually SHA256-verified official Release asset update themselves in place:

```bash
token-usage update                  # latest stable Release
token-usage update --check          # check only; makes no local changes
token-usage update --version vX.Y.Z # a specific Release
```

`update` prints its progress step by step — version check, current/target version, download, verify, install, daemon and web server switch — and on an interactive terminal the download shows a live single-line indicator (percentage, transferred/total bytes, average speed); redirected output keeps only the step lines. A daemon that was running before the update is stopped and restarted automatically on the new binary; a daemon that was stopped stays stopped (the success output points to `token-usage daemon start`). The local web server is preserved the same way: a web server that answers on `/api/meta` before the update is stopped for the replacement and then restored in the background at its original address with the new binary (the browser is never opened automatically); a stopped one is not started. A missing, corrupt, or stale `serve.json` counts as not running and is left untouched, a web server that cannot be stopped aborts the update before the binary is replaced, and any failure rolls the update back to the old binary and the pre-update daemon/web server state.

For a re-signed official asset, a source build (`Version = dev`), or `go install` of a tagged release, run `token-usage update --force` once to replace it with an official Release asset; later updates work normally. Symlinked copies and non-official tags cannot be converted this way.

When a successful `update` first crosses a version that ships installer-managed shell completion, the success output appends a one-time migration notice with the official installer command — re-running it sets up Tab completion automatically (on zsh it asks interactively). See the [CLI Reference](docs/cli.md) for the exact trigger conditions.

For manual installation, a pinned version, source builds, update trust rules, uninstall, migration, and platform-specific notes, see the [Installation Guide](docs/install.md).

### 2. Configure in the TUI and Collect

All clients start disabled. We recommend the guided configuration TUI: it initializes the configuration on first use, lets you enable the clients you use, and can also configure routers, the daemon, logs, and query settings (view definitions, output columns, and aliases).

```bash
token-usage config
```

After saving the TUI configuration, collect the history of enabled clients:

```bash
token-usage collect all
```

`collect all` scans all enabled clients and includes router attribution backfill where configured. It bypasses `collection_log` date deduplication and is safe to rerun because messages are upserted by `(client, id)`. To keep new data current, start the daemon:

```bash
token-usage daemon start
```

### 3. Query and Build Your Own Reports

```bash
token-usage query             # today's default report (client when unconfigured)
token-usage query model       # group by model
token-usage query day         # usage by day
token-usage query month       # usage by month
token-usage query hour        # usage by hour
token-usage query weekday     # usage by weekday
token-usage query 20260701-20260721
```

Dates are positional: `YYYYMMDD` for one day, `YYYYMM` for one month, `YYYY` for one year (single arg only), or a day/month range like `202607-202608`. Any form expands to at most 366 days (one leap year); split longer ranges into multiple runs.

The real payoff is making a report fit the question you return to. In the TUI, open **Query** (press `v` in the main menu) to create a named multi-dimensional view, combine views into an ordered report group, select its default, and choose which metric columns every table shows. You can also define portable views in `~/.token-usage/config.toml`:

```toml
[query]
default = "daily_stack"

[query.subqueries]
model_provider_client = "model,provider,client"

[query.groups]
daily_stack = "client,model,provider,model_provider_client"

# One global, ordered metric-column layout for every query table
# (optional; the default keeps today's seven columns).
[query.output]
columns = ["requests", "input", "output", "total", "cache_hit"]
```

```bash
token-usage query model_provider_client
token-usage query daily_stack 20260701-20260721
token-usage query list
```

`query list` reads only configuration (the configuration file must exist — run `config init` first on a fresh machine) and never opens the usage database, so it is a safe way to discover built-in and configured views. The optional `[query.output]` layout picks which metric columns appear — and in which order — in every query table (`cache_create` is available but hidden by default; `query summary` keeps its complete summary). The [CLI Reference](docs/cli.md#configurable-query-views) describes the validation rules and complete command contract.

## Command Cheat Sheet

| Command | Purpose |
|---|---|
| `config` / `config init` | Open the configuration TUI / create initial configuration and database. |
| `config set <key> <value>` | Change one configuration value. |
| `collect [date]` | Incrementally collect today or a date range. |
| `collect all` | Collect all history without `collection_log` date deduplication; safe to rerun. |
| `collect retry` | Retry unresolved collection failures. |
| `query [date]` | Run the default report. |
| `query client/model/provider/project/day/month/hour/weekday/heatmap/session/summary [date]` | Run a built-in report. |
| `query <name> [date]` | Run a configured view or group. |
| `query list` | List views without opening the usage database. |
| `errors [date]` | Show collection failures for a date or range (`--format json` emits machine-readable output). |
| `watch [date]` | Refresh the `query` output at a fixed interval (`--once` for a single frame; view selection matches `query` — `--by` takes a built-in view or a configured view name, default view follows `query.default`). |
| `doctor` | Run read-only health checks. |
| `daemon start/status/stop/restart` | Manage the collection daemon: start in the background, inspect status, stop, restart. |
| `serve start/status/stop/restart` | Manage the local web server in the background — usage data is read-only and the only write path is the config save (`serve start --open` launches a browser; bare `serve` only prints help). |
| `version` / `--version` | Show detailed / one-line version information. |
| `completion <shell>` | Print a Bash, Zsh, Fish, or PowerShell completion script. |
| `update` | Self-update an official Release asset in place; use `update --force` once to switch an eligible re-signed, source-built, or `go install` binary. |

### Migrating from v0.1.8

v0.1.9 is a deliberate breaking CLI change (details in the [CLI Reference](docs/cli.md#migrating-from-v018-breaking-changes)). The chart, compare, export, forecast, report, and top commands have been removed. Terminal reports stay on `query` / `watch`; on the Usage page, the session table carries the top-session ranking forward, while the SVG chart endpoints, usage forecasts, and period comparisons were removed with the v0.2.0 redesign and have no replacement entry point (see the [Web Interface Guide](docs/dashboard.md)). The machine-readable CLI export contract and the offline HTML report bundle were removed intentionally and have no full replacement. The top-level `start`/`status`/`stop`/`restart` commands have moved into the `daemon` group, and bare `serve` no longer runs a foreground server.

| v0.1.8 | now |
|---|---|
| `token-usage start` / `status` / `stop` / `restart` | `token-usage daemon start` / `daemon status` / `daemon stop` / `daemon restart` |
| `token-usage serve` (foreground) | `token-usage serve start` (background) |
| `token-usage top` | `token-usage serve start` — the usage page's session table (top 20, original titles) |
| `token-usage chart` | `token-usage serve start` — the usage page's trend chart and heat map cover the visual breakdowns; the per-chart SVG export is gone |
| `token-usage forecast` / `compare` | Removed with the v0.2.0 usage page redesign — the forecast and period-comparison panels have no replacement entry point |
| `token-usage export` / `report` | Terminal queries stay on `query` / `watch`. The usage page's early CSV export was removed with the v0.2.0 redesign; the machine-readable CLI export and the offline report bundle are gone without a full replacement. |

Run `token-usage --help` for a command overview, or read the [CLI Reference](docs/cli.md) for flags, exit codes, side-effect boundaries, configuration behavior, and both service lifecycles.

## Shell Completion

`completion` writes a shell-completion script to standard output. For example, load Zsh completion in the current session:

```bash
source <(token-usage completion zsh)
```

Per-shell prerequisites: **zsh** requires the completion system (`compinit`) to be initialized first — loading the script without it fails with `compdef: command not found`, so add `autoload -U compinit; compinit` to your rc file before the load line (some setups intentionally skip `compinit`; check your rc file first). **bash** requires the bash-completion package (macOS ships bash 3.2 without it — install bash 4+ and `bash-completion@2` via Homebrew). **fish** and **PowerShell** have no prerequisites.

On zsh, `compinit` may report insecure directories (group/other-writable completion directories — most common on old Homebrew installs) and ask whether to continue. Three ways to handle it: answer `y` at the prompt (it reappears in each new shell), repair the directories once with `chmod go-w <dir>` (the fix Homebrew itself recommends), or switch to `compinit -u` to skip the security check permanently.

The official installer script sets all of this up automatically (on zsh it asks interactively); see the [Installation Guide](docs/install.md). For persistent setup, run `token-usage completion <bash|zsh|fish|powershell> --help`.

## Documentation

| Document | What it covers |
|---|---|
| [Installation Guide](docs/install.md) | All installation methods, self-update, uninstall, migration, PATH, and platform notes. |
| [CLI Reference](docs/cli.md) | Command tree, arguments, flags, examples, configuration, and daemon behavior. |
| [Web Interface Guide](docs/dashboard.md) | The Usage and Config pages, privacy masking and screenshot sharing, and the HTTP API. |
| [Architecture](docs/architecture.md) | Data flow, storage, process control, update design, and extension points. |
| [Contributing Guide](CONTRIBUTING.md) | Development setup, tests, documentation, commits, and pull requests. |

## Platform Support

| Platform | Build | Daemon | Autostart |
|---|---|---|---|
| macOS | Yes | Yes | launchd |
| Windows | Yes | Yes | Registry Run key |

## Development

```bash
make build
go test ./...
go test -race ./...
```

Use `make build-all` for the supported macOS and Windows targets. See the [Contributing Guide](CONTRIBUTING.md) for the full development workflow.

## License

This project is released under the [MIT License](LICENSE).
