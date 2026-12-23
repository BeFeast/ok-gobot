# ok-gobot Features

## AI & LLM

### Multi-Provider Support
Provider backends with automatic failover:

| Provider | Auth | Default Model |
|----------|------|---------------|
| OpenRouter | API key | moonshotai/kimi-k2.5 |
| Anthropic | OAuth (Claude MAX) or API key | claude-sonnet-4-5-20250929 |
| ChatGPT Codex | Codex-owned ChatGPT login cache | gpt-5.6-sol (`high` reasoning recommended on Plus) |
| OpenAI | API key | gpt-4o |
| Droid | CLI agent transport | glm-5 |
| Custom | API key + base URL | any OpenAI-compatible, including Gemini, Ollama/vLLM, and Hermes models |

**Files:** `internal/ai/anthropic_client.go`, `internal/ai/chatgpt_client.go`, `internal/ai/client.go`, `internal/ai/hermes_client.go`, `internal/ai/droid_client.go`

### Native OpenAI Tool Calling
Uses the structured `tools` API parameter instead of parsing JSON from text responses. Supports parallel tool calls and iterative multi-step workflows (up to 10 rounds). Falls back to text-based parsing for models without tool support. Hermes models get a native tool call parser.

**Files:** `internal/ai/types.go`, `internal/ai/client.go`, `internal/agent/tool_agent.go`

### Model Failover
Automatic fallback chain when the primary model fails. Retryable errors: 429, 500-504, context_length_exceeded. Models go on 60-second cooldown after failure. Thread-safe.

**Config:** `ai.fallback_models: ["claude-haiku-3-5-20241022"]`
**Files:** `internal/ai/failover.go`

### Deep Think: Trigger Phrase and Model-Initiated Escalation
Two ways to run one chat turn on a stronger setting than the fast default, both off until configured.

**Trigger phrase.** A configured phrase at the *start or end* of a message (case-insensitive, surrounding punctuation ignored, never mid-sentence) promotes that single turn to a `runtime.cost_tiers` tier (typically `premium`) or to a thinking level. The phrase is removed from the request before the model sees it, the tier's model and thinking apply as hard overrides for that turn (above session `/model` and `/think`, past any fast lane), and the reply ends with an indicator such as `🧠 gpt-6-sol · high` built from the model that actually ran. If the target fails backend preflight the turn degrades to the default lane instead of failing, and the indicator says so. `"подумай хорошо: сколько будет 2+2?"` runs on premium; `"я не подумал хорошо о …"` does not.

**Escalation tool.** With `escalation.enabled`, main chat agents get a `deep_think` tool: the model hands a self-contained request to an allowed tier or model and relays the answer. Guardrails are deterministic: allowed tiers/models come from config, strong models listed in `on_request_models` are accepted only when the user's own message names them, and the tool runs at most once per turn. Sub-agents never get the tool, so there is no recursion. The reply shows `🧠 deep_think → gpt-6-sol · high`; the journal logs `[deep_think] escalate … tier= model= thinking= reason=`. See `docs/TOOLS.md` → `deep_think`.

**Config:**
```yaml
runtime:
  cost_tiers:
    premium: { model: gpt-6-sol, thinking: high }
ai:
  deep_think:
    triggers: ["подумай хорошо", "подумай как следует", "подумай глубоко", "think hard", "think carefully", "ultrathink"]
    tier: premium            # or thinking: high to only raise thinking on the current model
    escalation:
      enabled: true
      tiers: [premium]
      on_request_models: [claude-opus-5-5, claude-fable-5-1, gpt-6-astra]
```
**Files:** `internal/deepthink/`, `internal/bot/deep_think.go`, `internal/tools/deep_think.go`, `internal/agent/resolver.go`

### Multi-Model Routing by Task Type
Routes requests to different models based on task type tags in messages:
- `[task:vision]` -- image/vision tasks
- `[task:coding]` -- code generation/review
- `[task:summarize]` -- fast/cheap summarization
- `[task:reasoning]` -- complex reasoning

Falls back to the default model when no tag is present. Tags are stripped before sending to the AI.

**Files:** `internal/ai/router.go`

### Per-Session Model Override
Each chat can use a different model. The `/model` command sets, clears, or lists models. Stored in SQLite.

**Commands:** `/model`, `/model list`, `/model <name>`, `/model clear`
**Files:** `internal/bot/bot.go`, `internal/storage/sqlite.go`

### Multi-Agent System
Multiple agent profiles can have separate personality files, models, and tool restrictions. A single default agent is used if no profiles are configured. Telegram profile switching is not shipped: `/agent` appears in the menu and help, but no handler is registered.

**Config:**
```yaml
agents:
  - name: "default"
    soul_path: "~/ok-gobot-soul"
  - name: "coder"
    soul_path: "~/ok-gobot-soul-coder"
    model: "claude-sonnet-4-5-20250929"
    allowed_tools: ["local", "file", "grep", "patch"]
    capabilities:
      shell: true
      network: false
      file_write_scope: "full"
```
**Files:** `internal/agent/registry.go`, `internal/bot/agent_command.go`, `internal/bot/agent_handler.go`

### Streaming Responses
SSE streaming with rate-limited Telegram message editing (1 edit/second). Automatic fallback to non-streaming on failure.

`runtime.turn_timeout_seconds` defaults to 1800 seconds for interactive turns.
`ai.stream_idle_timeout_seconds` defaults to 300 seconds without a parsed model
event, including the wait for the first event after headers. SSE keepalives do
not reset the idle timer.

**Files:** `internal/ai/client.go`, `internal/bot/stream_editor.go`

### Context Compaction
AI-powered summarization when conversation approaches 80% of model context limit. Model-aware token limits (GPT-4o 128K, Claude 200K, Gemini 1M, Kimi 131K).

**Files:** `internal/agent/compactor.go`, `internal/agent/tokens.go`

---

## Roles, Jobs, and Skills

### Markdown-First Roles
Roles are single `.md` files with optional YAML frontmatter. They define bounded workflows that can run manually or on a schedule and deliver reports.

**Manifest format:**
```markdown
---
worker: standard
tools: [web_fetch, search]
schedule: "0 0 9 * * *"
approval: auto
---
# My Researcher

You are a research agent. Search for news about Go releases...
```

**Prebuilt roles:**

| Role | Default Schedule | Description |
|------|-----------------|-------------|
| `researcher` | Manual only | Web search + bounded research brief |
| `monitor` | Every 30 minutes once copied to `roles_path` | Service/URL health checks + status report |
| `release-watch` | Weekly once copied to `roles_path` | Software release tracking for configured projects |
| `homelab-runbook` | Manual only | Turn requests into checklist/runbook notes |

Bundled roles are templates. They are listed by CLI and Telegram commands, but only manifests copied into `roles_path` are auto-registered as scheduled cron jobs. No bundled role schedules run by default.

Roles respect capability policy, explicit `tools` allowlists, estop, and per-run tool-call/duration limits. Token/cost budget enforcement and the centralized policy gateway are still roadmap work, so scheduled autonomy should be treated as experimental.

**Files:** `internal/role/manifest.go`, `internal/role/bundled.go`, `internal/role/loader.go`

### Durable Jobs
Scheduled roles create durable jobs tracked by the runtime. Jobs produce standardized reports delivered to the admin chat. Job history is persisted in SQLite.

**CLI:** `ok-gobot jobs list|inspect|cancel|retry|tail|export` -- manage job history, events, and artifacts.

**Telegram:** `/jobs`, `/job <id>`, `/job_cancel <id>`.

**Files:** `internal/cron/scheduler.go`, `internal/cron/roles.go`, `internal/cron/report.go`

### Skills System
Skills are markdown-only knowledge bases installable from local paths or git URLs. A static safety audit runs before installation:

- Rejects symlinks
- Blocks script files (.sh, .py, .rb, .pl, .js, etc.)
- Detects pipe-to-shell patterns (`curl | sh`, `wget | bash`)
- Blocks markdown links escaping the skill root (`../`)

Skills are tracked by utility score. The skill router selects relevant skills per query based on accumulated scores.

**CLI:** `ok-gobot skills list|install|remove|audit|history|rollback`

**Files:** `internal/bootstrap/skills.go`, `internal/bootstrap/skills_test.go`

### Executable Skills
A skill becomes executable when its `SKILL.md` frontmatter or a `skill.yaml`
beside it declares an entrypoint. Skills without one stay markdown-only.

```yaml
entrypoint: run.sh            # .sh, .bash, .py or .js, inside the skill
capabilities: [shell]         # read_only, workspace_write, network, shell
timeout: 45s                  # default 30s, at most 5m
args_schema:                  # optional; without it no arguments are accepted
  type: object
  properties:
    city: {type: string}
  required: [city]
```

- **Audit:** rejects symlinks, parent-directory paths, credential paths, `sudo`,
  destructive commands, downloads piped into an interpreter, and network, process
  or delete calls whose capability is not declared. It matches known patterns and
  does not prove a script safe, so read a skill before approving it.
- **Approval:** an executable skill is off until an operator approves it. The
  approval covers the exact files; any later change turns the skill off again.
- **Runner:** refuses to start unless the audit passes, the skill is enabled and
  every declared capability is granted. The entrypoint gets its arguments as JSON
  on stdin, a minimal environment, a time limit and capped output. Files written
  to `$SKILL_OUTPUT_DIR` are returned as artifacts. `args_schema` supports flat
  properties with `type` and `enum`; unknown arguments are refused unless
  `additionalProperties` is true.

Capabilities are a permission check, not an operating-system sandbox: a running
skill has the bot user's file and network access. The runner is a library for now;
no agent tool or command starts it.

Every skill can be enabled or disabled through the Mission Control API. A disabled
skill is left out of the prompt and the command menu.

**Files:** `internal/skills/`, `internal/storage/skill_proposals.go`, `internal/api/skills.go`

### Skill Commands in the Telegram Menu
Every installed skill is exposed as a Telegram slash command next to the
built-in menu. The command name is derived from the skill directory name with
dashes turned into underscores (`media-request` -> `/media_request`), so
existing skills need no `SKILL.md` changes.

Frontmatter overrides:

```yaml
---
name: media-request
description: Download a movie via Radarr ...
command: plex                 # optional: use /plex instead of /media_request
command_description: Ask Plex # optional: menu text (defaults to description, cut to 256 chars)
---
```

`command: ""` opts a skill out of the menu. Names must match `[a-z0-9_]{1,32}`;
a skill whose command is invalid, collides with a built-in command or another
skill, or does not fit under Telegram's 100-command limit is skipped with a
`[skills] command skipped` log line. Blocked skills never get a command.

`/<command> <request>` is an ordinary agent turn with that skill pre-selected:
the model is told to read the skill's `SKILL.md` and follow it for `<request>`.
Sending the command without a request opens a guided `ForceReply` asking what
the skill should do.

The menu is re-registered at startup, on `/reload`, and whenever the bootstrap
watcher sees a skill installed or removed.

**Files:** `internal/bootstrap/skill_commands.go`, `internal/bot/skill_commands.go`

### Skill Versioning
Skills support version history with rollback. Each modification creates a versioned snapshot that can be restored.

### Skill Suggestion From Jobs
Distill a reviewable `SKILL.md` draft from a successful durable job. The draft
is written under `<soul>/skill-drafts/<id>/<skill-name>/`, runs the same static
safety audit installs run, and is never installed automatically — an admin must
explicitly approve it. Each draft is recorded as a pending proposal that can be
approved or rejected through the Mission Control API; `ok-gobot skills install
<draft-dir>` still works for markdown-only drafts.

**Commands:** `/skill_suggest <job-id>` (Telegram, admin-only)
**Files:** `internal/bootstrap/skill_suggest.go`, `internal/bot/skill_suggest.go`

---

## Intelligence and Feedback Loops

### Model-Decided Chat Turns
The transport decides which messages to answer; the model decides what to do with them:
- **direct messages** -- every non-command message is an agent turn
- **groups** -- answered on @-mention or reply to the bot (standby), or always (active mode)
- **slash commands** -- dispatch to their own handlers, unchanged

There is no keyword classifier in front of the model. An answered message becomes a full agent turn with tools available, and the model chooses whether to use them. Explicit background work is requested with `/task`.

**Files:** `internal/bot/chat_routing.go`, `internal/bot/groups.go`

### Automatic Reflection (Not Shipped)
Experimental failure analysis exists, but the live runtime does not attach the reflector. It does not change prompts or behavior.

**Files:** `internal/agent/reflection.go`

### Self-Evolution (Not Shipped)
The optional experimental engine records task metrics and can write analysis notes, but it does not change live prompts or behavior.

**CLI:** `ok-gobot evolution` -- check status and history.

**Files:** `internal/evolution/engine.go`

### Agent Lifecycle Hooks
Four hook points for custom behavior: `SessionStart`, `PreToolUse`, `PostToolUse`, `SessionEnd`.

---

## Tools

### Shell & Files
- **local** -- Execute shell commands. Only commands matching the built-in danger list require Telegram button approval.
- **exec** -- Run shell commands in a worker without per-command approval.
- **host_task** -- Delegate host work to a worker with `exec`. Snapshots are best-effort, not a guarantee that changes can be reverted.
- **ssh** -- Remote execution for hosts configured in `TOOLS.md`, without per-command approval.
- **file** -- Read/write within the configured workspace with path traversal protection.
- **patch** -- Apply unified diffs within the configured workspace.
- **grep** -- Recursive regex search, skips binary files and `.git`/`node_modules`. Max 50 results.
- **obsidian** -- Obsidian vault CRUD and search when `obsidian.vault_dir` (or `OKGOBOT_OBSIDIAN_VAULT_DIR`) points to an existing vault. Empty configuration disables the tool.

### Web
- **search** -- Brave Search or Exa API when a search API key is configured. Returns 5 results with title/URL/snippet.
- **web_fetch** -- Fetch URLs with Mozilla Readability extraction (go-shiori/go-readability). Falls back to basic HTML stripping. SSRF protection blocks private IPs. 12KB content limit.
- **browser** -- Chrome automation via ChromeDP: navigate, click, fill, screenshot, wait, extract text.
- **browser_task** -- Composite browser tasks as isolated sub-agent runs.
- **frontend_verify** -- CDP screenshot + LLM visual comparison for UI testing.

### Reasoning
- **deep_think** -- Escalate the current request to a stronger cost tier or an explicitly requested model, once per turn, under a config allowlist (`ai.deep_think.escalation`). Main chat agents only; see "Deep Think" above.

### Media
- **image_gen** -- DALL-E 3 when an OpenAI-compatible image API key is configured. Sizes: 1024x1024, 1792x1024, 1024x1792. Quality: standard/hd.
- **tts** -- Two providers when TTS is configured: OpenAI (paid, 6 voices) and Edge TTS (free, Russian/English voices). Auto OGG conversion for Telegram.
- **video_summary** -- Telegram `/video_summary <url>` submits a summary job to the configured Scribe API, polls `/jobs/{id}`, downloads the authenticated Markdown artifacts, and writes them under `Clippings/Videos/YYYY/MM/DD/` (full transcripts in its `@transcripts/` subfolder; base folder set by `video_summary.notes_dir`) in the configured Obsidian vault. A message containing only an HTTP(S) URL enters this native workflow directly, before the general agent. Scribe/yt-dlp decides extraction support (including generic sources); unsupported sources return a workflow failure rather than a model-written submission claim. URLs embedded in conversational text stay with the general agent.
- **youtube_karaoke** -- Telegram `/youtube_karaoke <youtube_url>` submits a job to the configured Karaoke coordinator, polls `/jobs/{id}/status`, downloads the available audio/lyrics artifacts through the unlisted share token, and sends the primary karaoke artifact back to Telegram.

### Memory & Scheduling
- **memory_search** -- Semantic vector search over indexed markdown memory.
- **memory_get** -- Read markdown memory source by section path.
- **cron** -- 5-field expressions are accepted by the tool and stored as 6-field cron entries with seconds. Persistent in SQLite. Enable/disable without deletion.
- **message** -- Send to other chats by ID or alias. Allowlist-based security.

### Policy & Routing
- **recommend_roles** -- Suggest appropriate roles for a given task.
- **denial** -- DENY/ALLOW policy decision logging.

---

## Security & Control

### Per-Agent Capability Policy
Fine-grained declarative restrictions per agent profile:

| Capability | Type | Description |
|-----------|------|-------------|
| `shell` | bool | Allow shell tools (local, ssh) |
| `network` | bool | Allow network tools (web_fetch, search, browser) |
| `network_allowlist` | list | Restrict network to specific public hostnames |
| `allow_internal_networks` | bool | Allow loopback/private/link-local targets; blocked by default |
| `cron` | bool | Allow cron scheduling |
| `memory_write` | bool | Allow memory write tools |
| `spawn` | bool | Allow sub-agent/job spawning |
| `filesystem_roots` | list | Restrict filesystem access to specific paths |
| `file_write_scope` | enum | `full` or `read_only` |

Default: fully permissive (backward compatible). Denied actions return structured messages.

**Files:** `internal/config/config.go`, `internal/agent/registry.go`

### Emergency Stop
`/estop on` blocks new calls in the `local`, `exec` (including `host_task`), `ssh`, `browser` (including `browser_task` and `frontend_verify`), `cron`, and `message` tool families. It does not stop scheduled `type: exec` jobs. `/estop off` re-enables tool calls. State is visible in `/status` and the TUI. CLI: `ok-gobot estop on|off|status`.

**Files:** `internal/cli/estop.go`, `internal/tools/tools.go`

### Host-Command Access and Local Approval
Only the configured `auth.admin_id` user's private chat can use `local`, `exec`, `ssh`, `host_task`, `frontend_verify`, or cron `type: exec` jobs, subject to tool and capability policy. Workers inherit the parent run's permission.

Only `local` prompts with Telegram Approve/Deny buttons when the command matches the built-in danger list. Only the requester or admin can respond; the prompt expires after 60 seconds. `exec`, `host_task`, and `ssh` have no such step.

**Files:** `internal/bot/approval.go`, `internal/bot/bot_approval.go`

### DM Authorization
Three modes:
- **open** -- anyone can interact, but only the admin's private chat has host-command access; startup requires `auth.allow_open: true`
- **allowlist** -- the admin, configured user IDs, and DB-authorized users (mode used in generated configs)
- **pairing** -- requires pairing code from admin (`/auth pair` generates 6-digit code, `/pair <code>` to activate)

Unknown/misconfigured modes are denied (fail-closed).

**Files:** `internal/bot/auth.go`

### Group Activation Modes
- **active** -- bot responds to all messages
- **standby** -- bot responds only to @mentions, replies to its messages, or messages starting with its name

Per-group, stored in DB. Commands: `/activate`, `/standby`.

**Files:** `internal/bot/groups.go`

### Rate Limiting & Debouncing
- Per-chat rate limiter: 10 requests/minute sliding window
- Message debouncer: 1.5s window batches rapid messages into single AI request

**Files:** `internal/bot/ratelimit.go`, `internal/bot/debounce.go`

### SSRF Protection
web_fetch validates URLs before requests: blocks localhost, private IPs (10.x, 172.16-31.x, 192.168.x, fc00::/7), resolves DNS first to prevent rebinding.

**Files:** `internal/tools/web_fetch.go`

### Log Redaction
Masks sensitive patterns in log output: API keys (sk-...), Bearer tokens, bot tokens, long hex/base64 strings.

**Files:** `internal/redact/redact.go`

### Message Sanitization
- `SanitizeShellArg` -- escapes shell metacharacters
- `SanitizeTelegramMarkdown` -- escapes MarkdownV2 special chars
- `StripControlChars` -- removes non-printable characters

**Files:** `internal/sanitize/sanitize.go`

---

## Infrastructure

### HTTP API
REST API with API key authentication (`X-API-Key` header or Bearer token). Endpoints:
- `GET /api/health` -- no auth
- `GET /api/status` -- bot status
- `POST /api/send` -- send message to chat
- `POST /api/webhook` -- forward event to configured chat

See [API.md](API.md) for full reference.

### Mission Control API
Monitoring endpoints for the operator dashboard, served by the authenticated HTTP API when `api.enabled` is true:
- `GET /api/mission/roles` -- list registered agent profiles with metadata
- `GET /api/mission/schedules` -- list scheduled jobs with next run time
- `GET /api/mission/runs` -- recent job runs with status and summary
- `GET /api/mission/stats` -- daily token/message/session statistics
- `GET /api/mission/estop` -- current emergency-stop state
- `GET /api/mission/providers` -- active AI provider and model

See [MISSION-CONTROL.md](MISSION-CONTROL.md) for the concept overview.

### Config Hot-Reload
Watches `config.yaml` with fsnotify. 500ms debounce, validates before applying. Manual reload via `/reload` (admin only).

**Files:** `internal/config/watcher.go`

### Daemon Management
Install as system service: launchd plist on macOS, systemd user unit on Linux. Auto-restart on failure.

```bash
ok-gobot daemon install
ok-gobot daemon start|stop|status|logs|uninstall
```

### Doctor Diagnostics
Validates config, Telegram token, AI API key, API reachability, storage path. Checks optional deps: pdftotext, whisper, ffmpeg, Chrome.

```bash
ok-gobot doctor
```

---

## Message Processing

### Debug Logging
Level-aware logging system with `debug`, `info`, `warn`, `error` levels. Set via `config set log_level debug`. Automatically updates on config hot-reload.

**Files:** `internal/logger/logger.go`

### Token Tracking
Per-chat accumulation of prompt/completion tokens from API responses. Displayed in `/status` and optional usage footer after each response.

**Files:** `internal/bot/usage.go`, `internal/bot/agent_handler.go`

### Fragment Buffering
Reassembles long messages that Telegram splits into multiple fragments. Detects continuation by same user, message ID gap <= 1, time gap <= 1.5s. Buffers up to 12 parts / 50K chars.

**Files:** `internal/bot/fragment_buffer.go`

### Queue Modes
Controls how incoming messages are handled during an active AI run:
- **interrupt** (default) -- cancel current run, process new message fresh
- **collect** -- buffer silently, process after run completes
- **steer** -- feed new messages as steering input to the active run

Commands: `/queue collect|steer|interrupt [debounce_ms]`

**Files:** `internal/bot/queue.go`

### Usage Footer
Optional token usage display appended to AI responses. Modes: `off` (default), `tokens`, `full`.

Commands: `/usage off|tokens|full`

**Files:** `internal/bot/usage.go`

---

## Media Handling

### Photos
Downloads from Telegram, extracts dimensions and size, processes through AI pipeline with caption. Supports media groups (multiple photos sent together) via timer-based buffering.

### Voice Messages
Receives voice messages. Transcription via Whisper API (OpenAI-compatible endpoint).

### Audio to Scribe and a Skill
Off by default. With `video_summary.audio_summary_skill` set, voice notes, audio messages (for example an `.m4a` forwarded from WhatsApp) and `audio/*` documents skip the STT path. The bot downloads the file (Telegram's 20 MB bot limit applies), uploads it to Scribe (`POST /jobs/upload`), polls until the transcript is done, and then starts an agent turn with that skill pre-selected and the transcript id as the request. The bot decides to run the skill; the model does not. Scribe rejections (413/422/429/503), failed jobs and timeouts are reported in the chat with the cause.

```yaml
video_summary:
  scribe_url: "http://scribe.internal:13120"
  audio_summary_skill: "scribe-summary"
```

**Files:** `internal/bot/scribe_audio.go`, `internal/videosummary/videosummary.go` (`WaitForTranscript`)

### Gmail Triage Digest
Off by default. With `gmail_triage.enabled`, each profile maps one Gmail mailbox (a `gog` account plus a search such as `in:inbox` or `label:name`) to one Telegram chat. On a schedule and on `/triage`, the bot fetches new threads, sorts them into buckets and sends a digest: a header with counts, then one card per thread that needs the user, each with a one-line reason. Count-only mail (Bulk / Ignore) is listed in the header with a button that opens the full list. A scheduled digest with nothing for the user is not sent; its quiet mail rolls into the next one.

Sorting runs in this order: the user's sender and domain rules, a deterministic pre-filter (Gmail Promotions, `List-Unsubscribe`, `List-Id`, `Precedence: bulk`; the owner lens also uses `Auto-Submitted`, no-reply senders and Gmail Updates/Social/Forums), then one tool-free LLM completion per batch with the skill's `SKILL.md` as instructions. Email content goes to the model wrapped as untrusted data, and the classification pass has no tools. "Waiting on others" is computed, not guessed: the owner wrote last, more than `waiting_workdays` Sun–Thu workdays ago. Threads are tracked by their newest message, so an item reappears only when the thread changes.

Two taxonomies: `owner` (reply / action-deadline / waiting / meetings / FYI / bulk) and `sales` (sales / urgent / needs reply / ignore).

Policy is in code:
- `read_only` profiles never get a mailbox writer, and their `gog` client refuses every command outside `gmail search`, `gmail thread get` and `gmail labels list` before exec. Pair them with a `gmail.readonly` token so Google enforces the same boundary.
- `assistant` profiles label every thread (`Triage/<bucket>`). Bulk mail that is in the inbox is archived and marked read; Bulk that a Gmail filter already kept out of the inbox only gets the label, and its read state is left alone. Mail from people stays in the inbox, and moving a thread out of Bulk returns it to the inbox only if triage archived it. Trash and send exist only as card buttons. Each button carries a one-time pending action (72 h, bound to the chat and to what the card showed: newest message, recipient and draft). Pressing it consumes the action, so a double tap cannot repeat it, and a button whose thread, recipient or draft changed since the card was sent does nothing. A Reply-To that differs from the sender is shown on the card. Senders whose address is not a plain address (for example a quoted local part) are treated as unknown. `Reply` cards carry a short draft with Send / Edit / Skip; Edit asks for the new text and retires the old Send button.

Learning: every card has "other bucket" (then: only this email, always from this sender, or the whole domain; public mail providers cannot be domain rules) and a "correct" button. Corrections become rules and few-shot examples; one example is kept per message and kind, so pressing a button twice does not duplicate it. Rules match an address, a domain (`*@example.com`, subdomains included) or a local part on any domain (`root@*`); the most specific wins. A new rule immediately re-sorts the open digest items it covers (Gmail labels included). A text reply to a card is saved as an example and handed to the agent, which can turn "always ignore these" into a rule and says exactly what the rule covers; the note follows the item to its new bucket.

The `gmail_triage` agent tool (bound to the chat's profile) runs a digest, shows status, sets or resets the schedule (`times`, `days`, `timezone`), pauses and resumes scheduled digests, and lists, adds or removes rules. Schedule and pause overrides live in SQLite, survive restarts and rebuild the cron entries immediately; config only gives the default. The tool cannot read out, send or delete mail.

```yaml
gmail_triage:
  enabled: true
  gog_binary: "gog"
  skill: "gmail-triage"
  profiles:
    - name: shared
      mode: read_only
      taxonomy: sales
      language: en
      account: "team@example.com"
      query: "label:shared-inbox"
      chat_id: 987654321
      initial_lookback_days: 90
```

**Files:** `internal/gmailtriage/`, `internal/bot/gmail_triage.go`, `internal/tools/gmail_triage.go`, `internal/app/gmail_triage.go`, `skills/gmail-triage/SKILL.md`

### Stickers
Extracts emoji from sticker, processes through AI pipeline.

### Documents
Extracts filename and size, processes through AI pipeline with caption.

### Media Group Buffering
Collects photos that arrive as a Telegram media group (same `media_group_id`). Waits 1.5s for more photos before flushing as a batch. Max file size: 10MB.

**Files:** `internal/bot/media_handler.go`

---

## Session Management

### Session Fork/Branch
Fork a session to explore alternatives without losing the original conversation. Useful for comparing different approaches to a problem.

### Side Queries (`/btw`)
Ask questions during active task execution without interrupting the running task.

---

## Telegram Commands

### Extended Commands
Beyond the core commands (`/start`, `/help`, `/status`, `/clear`, `/model`), the bot registers:

| Command | Description |
|---------|-------------|
| `/whoami` | Show your user ID, username, and chat ID |
| `/new` | Reset session (clear history + model override + agent) |
| `/note <text>` | Append a quick note directly to today's memory file |
| `/stop` | Cancel the currently running AI request |
| `/abort` | Abort the currently running AI request |
| `/commands` | List all registered commands |
| `/usage` | Set usage footer mode (off/tokens/full) |
| `/context` | Show context window usage percentage |
| `/compact` | Force context compaction |
| `/think` | Set thinking level (off/low/medium/high/adaptive) |
| `/verbose` | Toggle verbose mode |
| `/queue` | Set queue mode (collect/steer/interrupt) |
| `/tts` | Set TTS voice |
| `/task` | Spawn a sub-agent task |
| `/roles` | List available roles |
| `/role <name>` | Show role details |
| `/role_run <name> [input]` | Run a role as a durable job (admin) |
| `/jobs` | List recent durable jobs |
| `/job <id>` | Show job details |
| `/job_cancel <id>` | Cancel a durable job (admin) |
| `/skill_suggest <job-id>` | Draft a reviewable skill from a successful job (admin) |
| `/<skill_command> [request]` | Run an installed skill with the skill pre-selected (see Skill Commands) |
| `/btw` | Side query during active task |
| `/estop` | Toggle dangerous tool families on/off/status (admin for on/off) |
| `/restart` | Restart the bot process (admin only) |

**Files:** `internal/bot/commands.go`, `internal/bot/role_commands.go`, `internal/bot/status.go`

### Roles CLI

Manage roles from the command line:

```bash
ok-gobot roles list                         # List all roles (disk + bundled)
ok-gobot roles show <name>                  # Show role details and prompt
ok-gobot roles run <name> [--input "..."]   # Run role as a durable job
ok-gobot roles enable <name>                # Enable a scheduled role's cron job
ok-gobot roles disable <name>               # Disable a scheduled role's cron job
```

**Files:** `internal/cli/roles.go`

### BotFather Registration
Core commands are registered with BotFather on startup via `bot.api.SetCommands()`, enabling Telegram slash autocomplete. `/commands` lists the full runtime command set, including role/job handlers that may not be in the BotFather autocomplete list.

---

## Group Migration

Handles Telegram group-to-supergroup migration events. When a group becomes a supergroup, the chat ID changes. The bot automatically migrates session data, model overrides, active agents, and group mode to the new chat ID.

**Files:** `internal/bot/migration.go`

---

## Personality & Memory

### File-Based Personality
Loads from configurable directory: IDENTITY.md, SOUL.md, USER.md, AGENTS.md, TOOLS.md, MEMORY.md.

### File-Based Memory
Daily notes in `memory/YYYY-MM-DD.md`. Long-term memory in MEMORY.md (loaded only in private sessions).

### Semantic Memory
Vector embeddings stored in SQLite. Cosine similarity search in Go. OpenAI-compatible embeddings API.

### Heartbeat System
Periodic background checks: context usage warnings. Custom checker registration. Email is handled by Gmail triage, not the heartbeat.

**Files:** `internal/agent/heartbeat.go`

---

## Prebuilt Roles

ok-gobot ships a small pack of prebuilt role manifests as markdown files with YAML frontmatter. Roles are disabled by default — operators copy them to their `roles_path` directory to activate.

Each role defines allowed tools, a default budget (max tool calls per run), a report template, and an approval mode.

| Role | Purpose | Default tools | Schedule |
|---|---|---|---|
| `release-watch` | Watch repos/releases and report changes | `web_fetch`, `search`, `memory_get`, `memory_search` | Weekly (disabled by default) |
| `monitor` | Check URLs/services and post status changes | `web_fetch` | Every 30 min (disabled by default) |
| `researcher` | Run bounded research and produce a brief | `search`, `web_fetch`, `memory_search` | Manual only |
| `homelab-runbook` | Turn requests into checklist/runbook notes | `obsidian`, `memory_get`, `memory_search` | Manual only |

### Usage

1. Copy bundled role templates from `internal/role/prebuilt/` into your roles directory.

2. Set `roles_path` in `config.yaml`:
   ```yaml
   roles_path: ~/my-roles
   ```

3. Roles with a `schedule` field are auto-registered as cron jobs on startup.
   Manual-only roles (no schedule) are available via `/role_run <name>` or `ok-gobot roles run <name>`.

4. Customise tools, budget, schedule, or prompt in your copy — the bundled
   originals are never modified.

**Files:** `internal/role/prebuilt/`, `internal/role/bundled.go`, `internal/role/loader.go`
