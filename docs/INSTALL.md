# Installation & Configuration Guide

## Prerequisites

- **Go 1.26+** (with CGO enabled for SQLite)
- **Telegram bot token** from [@BotFather](https://t.me/BotFather)
- **AI provider access** — one or more of:
  - **OpenRouter** (default, API key from openrouter.ai)
  - **Anthropic** (OAuth via Claude MAX subscription, or API key)
  - **ChatGPT Codex** (ChatGPT subscription auth owned and refreshed by the official Codex CLI)
  - **Google Gemini** (API key from Google AI Studio)
  - **OpenAI** (API key from platform.openai.com)
  - Any **OpenAI-compatible** API with a custom base URL

### Platform-Specific Dependencies

| Platform | CGO Dependency | Notes |
|----------|---------------|-------|
| macOS | Xcode CLT (`xcode-select --install`) | Apple Silicon and Intel supported |
| Linux | `gcc`, `libc-dev` | `apt install build-essential` (Debian/Ubuntu) or `dnf groupinstall "Development Tools"` (Fedora) |
| Windows | MinGW-w64 or TDM-GCC | Required for `go-sqlite3`. Set `CC=gcc` in env |

Optional:
- **Google Chrome / Chromium** — for browser automation tool
- **ffmpeg** — for TTS audio conversion

---

## Installation

### From Forgejo Release

Download the Linux AMD64 archive from [Forgejo Releases](https://git.oklabs.uk/BeFeast/ok-gobot/releases). Release archives are produced once by the tagged Forgejo workflow and each archive has a matching SHA-256 checksum file.

```bash
version=v0.4.0
artifact=ok-gobot_${version}_linux_amd64.tar.gz

curl -LO "https://git.oklabs.uk/BeFeast/ok-gobot/releases/download/${version}/${artifact}"
curl -LO "https://git.oklabs.uk/BeFeast/ok-gobot/releases/download/${version}/${artifact}.sha256"
sha256sum -c "${artifact}.sha256"

tar -xzf "${artifact}"
sudo install -m 0755 ok-gobot /usr/local/bin/ok-gobot
ok-gobot version
```

The Release also includes `checksums.txt`. Build from source on macOS; the
Forgejo release workflow currently publishes only `linux_amd64`.

Run `ok-gobot version --check-release` to compare the embedded version and
commit with a published stable Forgejo Release and its tag. The command
reports `published` when the metadata matches, `unpublished` when it has no
match, or `unknown` when Forgejo cannot provide a definitive answer. It exits
non-zero for `unpublished` and `unknown`. A local build of the same tag can
also match. To verify the binary itself, compare its SHA-256 with the
published checksum, as the production installer does.

### From Source

```bash
git clone https://git.oklabs.uk/BeFeast/ok-gobot.git
cd ok-gobot

make build
# Binary: bin/ok-gobot

# Stripped binary (smaller):
make build-small
```

The Makefile builds with `-tags sqlite_fts5`. Building by hand without that tag
produces a binary whose SQLite has no FTS5 module, and every lexical memory or
vault search then degrades to an unranked `LIKE` scan. If you invoke `go build`
directly, pass the tag:

```bash
go build -tags sqlite_fts5 -o bin/ok-gobot ./cmd/ok-gobot
```

### Cross-Compilation

```bash
make build-linux     # Linux AMD64
make build-darwin    # macOS Intel + Apple Silicon
make build-all       # All platforms
```

### Install to PATH

```bash
# Local user install:
mkdir -p ~/.local/bin
cp bin/ok-gobot ~/.local/bin/ok-gobot
export PATH="$HOME/.local/bin:$PATH"

# Or keep using the checkout-local binary:
export PATH="$PWD/bin:$PATH"
```

---

## Directory Layout

ok-gobot uses a separated layout — source code, config, and workspace live in
different directories. The recommended structure:

```
ok-gobot/                         # source code (git repo)
ok-gobot-assets/
  config/                         # config.yaml + oauth credentials
  workspace/                      # personality, tools, memory
    SOUL.md
    IDENTITY.md
    USER.md
    AGENTS.md
    TOOLS.md
    MEMORY.md
    HEARTBEAT.md
    memory/                       # daily memory notes
    skills/                       # optional skill plugins
```

### Personality messages

Add an optional `messages.yaml` next to `SOUL.md` to customize video summary
notices and image generation responses. The bot reads it at startup.

```yaml
video_summary.started: "🎬 On it. I’ll send the Scribe link when it’s ready."
video_summary.queued: "📬 Queued in Scribe: {queue_link}"
image_gen.generated: |-
  🖼️ Image ready
  Prompt: {prompt}
  File: {file}
```

Values are plain text and must include all named placeholders for their key.
Use only the keys and placeholders defined in the built-in catalog at
`internal/messages/catalog.go`. Missing or invalid entries use built-in wording,
and startup logs report invalid entries. A YAML syntax error falls back to the
entire built-in catalog.

### Initial Setup

```bash
# 1. Create the assets structure
mkdir -p ok-gobot-assets/config
mkdir -p ok-gobot-assets/workspace/memory
mkdir -p ok-gobot-assets/workspace/skills

# 2. Scaffold personality files into the workspace
cd ok-gobot
ok-gobot onboard --path ../ok-gobot-assets/workspace
```

`ok-gobot onboard` creates or preserves `~/.ok-gobot/config.yaml` and sets `soul_path`
to the workspace you passed. If you manage config in a separate assets directory,
symlink `~/.ok-gobot/config.yaml` yourself and keep file permissions at `0600`.

To set the workspace manually:

```yaml
soul_path: "/absolute/path/to/ok-gobot-assets/workspace"
```

Or use the environment variable:

```bash
export OKGOBOT_SOUL_PATH="/absolute/path/to/ok-gobot-assets/workspace"
```

---

## AI Provider Configuration

### OpenRouter (API Key, Default)

OpenRouter is the default provider in generated config.

```bash
ok-gobot config set ai.provider openrouter
ok-gobot config set ai.api_key <your-openrouter-key>
ok-gobot config set ai.model moonshotai/kimi-k2.5
```

```yaml
ai:
  provider: "openrouter"
  api_key: "<your-openrouter-key>"
  model: "moonshotai/kimi-k2.5"
```

### Anthropic (OAuth — Claude MAX)

The recommended approach for Claude MAX subscribers. No API key needed — uses
browser-based OAuth with PKCE and auto-refreshing tokens.

```bash
ok-gobot auth anthropic login
```

This will:
1. Open a browser to `claude.ai/oauth/authorize`
2. Ask you to paste the callback code
3. Save OAuth credentials to `~/.ok-gobot/oauth/anthropic.json` (0600)
4. Set `ai.provider: anthropic` and `ai.api_key: oauth:<token>` in config

```bash
# Check status / expiry
ok-gobot auth anthropic status

# Remove credentials
ok-gobot auth anthropic logout
```

Config (auto-set by `auth anthropic login`):
```yaml
ai:
  provider: "anthropic"
  api_key: "oauth:<auto-populated>"
  model: "claude-sonnet-4-5-20250929"
```

### ChatGPT Codex (Codex-Owned Auth Cache)

Install the official [OpenAI Codex CLI](https://github.com/openai/codex), then
authenticate it with the device flow. Codex remains the sole owner of the OAuth
exchange and refresh credentials; ok-gobot never asks you to copy a browser
token.

```bash
codex login --device-auth
```

```yaml
ai:
  provider: "chatgpt"
  base_url: "https://chatgpt.com/backend-api"
  model: "gpt-5.6-sol"
  default_thinking: "high"
  chatgpt:
    # All three settings are optional. Defaults shown here:
    auth_file: ""       # $CODEX_HOME/auth.json, otherwise ~/.codex/auth.json
    codex_home: ""      # $CODEX_HOME, otherwise ~/.codex
    binary_path: "codex"
```

ok-gobot reads `access_token` and `account_id` fresh from the Codex cache for
each request and checks the JWT expiry. Near expiry, or after one HTTP 401, it
invokes only the official Codex CLI to refresh that cache, using an ephemeral,
read-only, no-shell, no-web-search execution. Refresh is process-global per auth
cache, so concurrent clients produce a single refresh. The request is retried
once after a 401. If Codex fails or leaves the same near-expiry token in place,
ok-gobot fails closed instead of continuing with stale credentials.

`ai.api_key` remains supported for an explicitly managed static bearer token,
but do not paste ChatGPT browser session tokens into configuration.

### Google Gemini (API Key)

Uses Google's OpenAI-compatible endpoint with a Gemini API key from
[Google AI Studio](https://aistudio.google.com/apikey).

```yaml
ai:
  provider: "custom"
  api_key: "<your-gemini-api-key>"
  base_url: "https://generativelanguage.googleapis.com/v1beta/openai"
  model: "gemini-2.5-pro"
```

Or via environment:
```bash
export OKGOBOT_AI_PROVIDER=custom
export OKGOBOT_AI_API_KEY="<your-gemini-api-key>"
export OKGOBOT_AI_BASE_URL="https://generativelanguage.googleapis.com/v1beta/openai"
export OKGOBOT_AI_MODEL="gemini-2.5-pro"
```

### OpenAI (API Key)

```yaml
ai:
  provider: "openai"
  api_key: "<your-openai-api-key>"
  model: "gpt-4o"
```

### Droid Provider (CLI Agent Transport)

The `droid` provider uses an external CLI agent as the AI backend. ok-gobot spawns
the agent binary as a subprocess per request, passing the conversation as a prompt.
The agent handles model selection, tool execution, and MCP tools internally.

This enables using any installed CLI agent as a transport layer:

| Agent | Binary | Install |
|-------|--------|---------|
| Factory Droid | `droid` | [factory.ai](https://factory.ai) |
| Claude Code | `claude` | `npm install -g @anthropic-ai/claude-code` |
| OpenAI Codex CLI | `codex` | `npm install -g @openai/codex` |
| Gemini CLI | `gemini` | Install separately from Gemini CLI docs |
| Cline | `cline` | VS Code extension / CLI |
| OpenCode | `opencode` | `go install github.com/opencode-ai/opencode@latest` |

**Prerequisite:** The chosen CLI agent must be installed and authenticated
(OAuth, API key, etc.) independently before ok-gobot can use it as a transport.

```yaml
ai:
  provider: "droid"
  model: "claude-sonnet-4-5-20250929"  # model hint passed to the agent
  droid:
    binary_path: "droid"               # or: claude, codex, gemini, opencode
    auto_level: "low"                  # autonomy: low, medium, high
    work_dir: ""                       # working directory for agent execution
```

The agent binary receives the full message history formatted as a single prompt
and streams JSON events back. Tool definitions are not forwarded -- the agent
discovers tools from its own configuration (e.g., MCP servers, built-in tools).

### Failover Models

Configure automatic fallback when the primary model returns 429/5xx or network
errors:

```yaml
ai:
  provider: "anthropic"
  model: "claude-sonnet-4-5-20250929"
  fallback_models:
    - "claude-haiku-3-5-20241022"
```

Backend health is preflighted before runs start. Unavailable or rate-limited
models can fall through the configured order; auth, quota, and missing-tool
failures stop immediately so they do not burn retry attempts. Fallback models
share the same provider and API key as the primary.

---

## Core Configuration

### Telegram

```yaml
telegram:
  token: "YOUR_BOT_TOKEN"       # from @BotFather
```

### Authentication

```yaml
auth:
  mode: "pairing"                # recommended for production
  admin_id: 123456789            # your Telegram user ID
```

| Mode | Description |
|------|-------------|
| `pairing` | Users pair via a 6-digit code from the admin. Five failed guesses lock that user out of pairing for 15 minutes. |
| `allowlist` | The admin, configured `allowed_users`, and users authorized in the database can interact. |
| `open` | Any Telegram user can interact. Requires `auth.allow_open: true`; startup warns. It does not grant other users host-command access. |

`onboard` and `config init` generate `allowlist` configs. Pass `--admin-id` to set
your Telegram user ID, or start the bot and DM it to get your ID from the denial
reply. Set `auth.admin_id` and restart. This ID alone grants the admin access in
both restricted modes, including access to `/auth pair` on a fresh install.

When upgrading an existing config with no `auth.mode`, set `auth.mode` to
`allowlist` or `pairing` before restarting. Without an explicit opt-in to open
access, startup refuses both a missing mode and `mode: open`, including in a
last-good snapshot. Auth changes require a restart.

Only the configured admin's private chat can use `local`, `exec`, `ssh`,
`host_task`, `frontend_verify`, or cron `type: exec` jobs. See the
[security policy](../SECURITY.md#host-command-access) for the approval rules.

### Control Server (TUI/Web UI)

Disabled by default for security. Enable when you need TUI or web UI access:

```yaml
control:
  enabled: true
  port: 8787
  web_ui_port: 8788  # Set to 0 to disable the web UI port
  token: ""  # Empty provisions a random token on first startup
```

- Binds to `127.0.0.1` only
- Origin header validated (CSWSH protection)
- For a custom web UI port, set `control.web_ui_port` in the config used by both the bot and `ok-gobot web`. The `web --addr` flag must use that port.
- The TUI and web CLI read the generated `control-token` file beside the config. If `ok-gobot web --no-browser` is used, open the single-use URL printed by the command.

### TTS (Text-to-Speech)

```yaml
tts:
  provider: "edge"               # "openai" or "edge"
  default_voice: "en-US-GuyNeural"
```

### Memory (Semantic Search)

```yaml
memory:
  enabled: true
  embeddings_api_key: ""         # reuses ai.api_key if empty
  embeddings_model: "text-embedding-3-small"
```

### Multi-Agent

```yaml
agents:
  - name: "default"
    soul_path: "/path/to/ok-gobot-assets/workspace"
    allowed_tools: []             # empty = all tools

  - name: "coder"
    soul_path: "/path/to/ok-gobot-assets/workspace-coder"
    model: "claude-sonnet-4-5-20250929"
    allowed_tools: ["local", "file", "patch", "grep"]
```

---

## Running

### Validate & Start

```bash
ok-gobot doctor    # check config, dependencies, connectivity
ok-gobot start     # run in foreground
```

### As a systemd Service (Linux)

Create `/etc/systemd/system/ok-gobot.service`:

```ini
[Unit]
Description=ok-gobot Telegram AI Bot
After=network.target

[Service]
Type=simple
User=okgobot
ExecStart=/usr/local/bin/ok-gobot start
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now ok-gobot
```

### As a launchd Service (macOS)

Create `~/Library/LaunchAgents/com.okgobot.plist`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.okgobot</string>
  <key>ProgramArguments</key>
  <array>
    <string>/usr/local/bin/ok-gobot</string>
    <string>start</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>/tmp/ok-gobot.log</string>
  <key>StandardErrorPath</key>
  <string>/tmp/ok-gobot.err</string>
</dict>
</plist>
```

```bash
launchctl load ~/Library/LaunchAgents/com.okgobot.plist
```

### On Windows

```powershell
# Run directly
.\ok-gobot.exe start

# Or as a service via NSSM (https://nssm.cc):
nssm install ok-gobot "C:\path\to\ok-gobot.exe" start
nssm start ok-gobot
```

Windows requires MinGW-w64 for the CGO SQLite dependency during build.

---

## Environment Variables

All config keys can be overridden via `OKGOBOT_` prefix:

```bash
export OKGOBOT_TELEGRAM_TOKEN="your-token"
export OKGOBOT_AI_PROVIDER="anthropic"
export OKGOBOT_AI_API_KEY="oauth:..."
export OKGOBOT_AI_MODEL="claude-sonnet-4-5-20250929"
export OKGOBOT_SOUL_PATH="/path/to/ok-gobot-assets/workspace"
export OKGOBOT_AUTH_MODE="pairing"
```

---

## File Locations

| Path | Purpose |
|------|---------|
| `~/.ok-gobot/config.yaml` | Main configuration (symlink to assets) |
| `~/.ok-gobot/ok-gobot.db` | SQLite database (sessions, auth, messages) |
| `~/.ok-gobot/oauth/anthropic.json` | Anthropic OAuth credentials (0600) |
| `~/.ok-gobot/screenshots/` | Browser tool screenshots |
| `~/.ok-gobot/chrome-profile/` | Chrome automation profile |
| `ok-gobot-assets/workspace/` | Personality files, tools, memory |

---

## Security Recommendations

1. Use `auth.mode: "pairing"` or `"allowlist"` in production -- never `"open"`.
2. Keep `control.enabled: false` unless actively using TUI/web UI.
3. If enabling control server, set a strong `control.token`.
4. Config file permissions should be `0600` (set automatically by `config init`).
5. OAuth credentials stored in `~/.ok-gobot/oauth/` are automatically set to `0600`.
6. Set conservative `capabilities`, role `tools`, `max_tool_calls`, and `max_duration` for scheduled roles. Token/cost enforcement and the central policy gateway are not complete yet.
7. See [SECURITY.md](../SECURITY.md) for vulnerability reporting and [SECURITY-FIXES.md](SECURITY-FIXES.md) for the hardening changelog.

---

## Prebuilt Roles

ok-gobot ships four prebuilt role manifests that operators can use as starting
points for scheduled workflows. They are embedded in the binary and visible in
role listings, but no bundled role schedule is auto-registered by default.

### Available prebuilt roles

| Role | Default schedule | Description |
|------|-----------------|-------------|
| `researcher` | Manual only | Searches the web and compiles a bounded research brief |
| `monitor` | Every 30 minutes once copied to `roles_path` | Checks service/URL health and reports status |
| `release-watch` | 10:00 UTC every Monday once copied to `roles_path` | Tracks software releases for configured projects |
| `homelab-runbook` | Manual only | Turns operator requests into checklist/runbook notes |

### Enabling roles

**Step 1 — Set `roles_path` in your config:**

```yaml
roles_path: "/path/to/ok-gobot-assets/workspace/roles"
```

Or via environment variable:

```bash
export OKGOBOT_ROLES_PATH="/path/to/ok-gobot-assets/workspace/roles"
```

Also set `auth.admin_id` to your Telegram user ID so the bot knows where to
deliver scheduled reports:

```yaml
auth:
  admin_id: 123456789
```

**Step 2 — Copy and customise a prebuilt role:**

For source installs, copy the templates from `internal/role/prebuilt/*.md` into
your `roles_path` directory. Each `.md` file in the directory is a role manifest.

You can write a role manifest from scratch — it is a markdown file with optional
YAML frontmatter:

```markdown
---
worker: standard
tools: [web_fetch, search]
schedule: "0 0 9 * * *"
approval: auto
---
# My Researcher

You are a research agent. Search for news about Go releases and compile a
daily digest. Keep reports under 3000 characters.
```

**Step 3 — Restart ok-gobot.**

On startup the bot reads every `.md` file in `roles_path`. For each role that
defines a `schedule`, a cron job is automatically registered (idempotent across
restarts). Reports are delivered to `auth.admin_id`.

### Role manifest fields

| Field | Type | Description |
|-------|------|-------------|
| `worker` | string | Cost tier: `premium`, `standard`, `cheap`, `local` |
| `tools` | list | Allowed tools. Empty = all tools permitted |
| `schedule` | string | 6-field cron expression (seconds included). Empty = no schedule |
| `approval` | string | `auto` (default), `always`, or `never` |
| `report_template` | string | Go `text/template` for report formatting |
| `max_tool_calls` | integer | Maximum tool executions for the run |
| `max_duration` | duration | Wall-clock timeout for the run, such as `5m` |
| `max_tokens` | integer | Declared token budget; runtime enforcement is planned |
| `max_cost_usd` | number | Declared cost budget; runtime enforcement is planned |
| `memory_policy` | string | `inherit`, `read_only`, or `allow_writes` |
| `model` | string | Optional model override for the delegated run |

### Cron expression format

Schedules use a 6-field format with seconds: `second minute hour dom month dow`.

```
"0 0 9 * * *"    → 09:00:00 UTC every day
"0 */30 * * * *" → every 30 minutes
"0 0 10 * * 1"   → 10:00:00 UTC every Monday
```

---

## Model Aliases

Built-in shortcuts for the `/model` command and TUI picker:

| Alias | Model |
|-------|-------|
| `sonnet` | `claude-sonnet-4-5-20250929` |
| `opus` | `claude-opus-4-5-20251101` |
| `haiku` | `claude-haiku-3-5-20241022` |
| `gpt4` | `openai/gpt-4o` |
| `gpt4m` | `openai/gpt-4o-mini` |
| `gemini` | `google/gemini-2.5-pro` |
| `flash` | `google/gemini-2.5-flash` |
| `deepseek` | `deepseek/deepseek-chat-v3-0324` |

Custom aliases in config:
```yaml
model_aliases:
  mymodel: "provider/model-name"
```
