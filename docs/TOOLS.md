# ok-gobot Tools Reference

## Shell & File Tools

The host-command tools (`local`, `exec`, `ssh`, `host_task`, `frontend_verify`)
and cron `type: exec` jobs are restricted to `auth.admin_id` in its private
Telegram chat. Workers inherit the parent run's permission, and tool and
capability restrictions still apply.

### local
Execute local shell commands. Commands matching the built-in danger substrings
prompt in the originating Telegram chat. Only the requester or the configured bot
admin can approve or deny. If there is no Telegram chat, no eligible approver,
delivery fails, the run is cancelled, or the prompt expires after one minute,
the matching command does not run. Commands outside the list run without a
prompt; the substring check is a heuristic, not a security boundary. Command
execution has a separate one-minute limit after the approval check.

```
local <command>
```

Dangerous patterns (require approval): `rm -rf`, `kill`, `shutdown`, `reboot`, `dd`, `mkfs`, `DROP TABLE`, `DELETE FROM`, `passwd`, `chmod 777`, etc.

### ssh
Execute commands on remote hosts via SSH without per-command approval. Hosts
are configured in the operator's `TOOLS.md`.

```
ssh <command>
```

### exec and host_task
`host_task` delegates host work to a worker that can use `exec`. Neither tool
prompts for per-command approval. `exec` reports `snapshot=readonly` for
read-only calls. For changes it reports `snapshot=none` if no snapshotter ran,
`snapshot=FAILED` if no backend captured a restore point, or the observed
backend outcomes. Partial btrfs results list captured roots and their restore
paths separately from failed roots. Not all changes are covered; a revert is
not guaranteed.

### file
Read and write files within the allowed directory. Path traversal protection enforced.

```
file read <path>
file write <path> <content>
```

### patch
Apply unified diff patches to files. Path traversal protection enforced.

```
patch <filepath>
<unified diff content>
```

### grep
Recursive regex file search. Skips binary files, `.git`, `node_modules`. Max 50 results.

```
grep <pattern> [directory]
```

### obsidian
Access Obsidian vault notes. Auto-adds `.md` extension and `created` frontmatter on write.
The tool is registered only when `obsidian.vault_dir` or
`OKGOBOT_OBSIDIAN_VAULT_DIR` points to an existing directory. Explicit file
extensions such as `.yaml` are preserved.

```
obsidian read <path>
obsidian write <path> <content>
obsidian list [directory]
obsidian search <term>
```

---

## Web Tools

### search
Web search using Brave Search or Exa API. Returns 5 results with title, URL, snippet.

```
search <query>
```

Requires `BRAVE_API_KEY` or `EXA_API_KEY` in the process environment. When
both are configured, Brave is primary and Exa is the automatic fallback. Set
`OKGOBOT_SEARCH_ENGINE=exa` to reverse that order.

### web_fetch
Fetch and extract content from URLs. Uses Mozilla Readability for article extraction, falls back to basic HTML parsing. SSRF protection blocks private IPs.

```
web_fetch <url>
```

Features: 12KB content limit, 30s timeout, 5 redirect limit, metadata extraction (title, author, excerpt).

### browser
Chrome automation via ChromeDP. Persistent profile in `~/.ok-gobot/chrome-profile`
when Chrome is launched locally, or one remote CDP browser per configured
account profile (see `browser.profiles` in the config schema, `docs/ARCHITECTURE.md`).

Account selection: every browser tool (`browser`, `browser_task`,
`frontend_verify`) accepts an optional `account` parameter holding an email or
profile name. Matching is case-insensitive. Omitting it selects
`browser.default_profile`; an unknown value is an error that lists the known
profiles, the call is never redirected to the default. Each profile owns its
own browser connection and tab state, so pass the same `account` on every call
of one session. The legacy single `browser.debug_url` behaves as one profile
named `default`.

```
browser start
browser stop
browser navigate <url>
browser click <selector>
browser fill <selector> <value>
browser screenshot
browser wait <selector>
browser text <selector>
```

Requires Google Chrome installed.

---

## Reasoning Tools

### deep_think
Hand the current request to a stronger reasoning tier (or an explicitly
requested model) and return its answer into the conversation. Registered for
main chat agents only when `ai.deep_think.escalation.enabled` is true; sub-agents
never receive it, so an escalation cannot escalate again.

```
deep_think {"request": "<self-contained question with all context>", "reason": "<why>", "tier": "premium"}
deep_think {"request": "...", "reason": "...", "model": "claude-opus-5-5"}
```

When to use it: hard analysis, multi-step reasoning, careful comparison of
options, or the user asking to think carefully. Not for chit-chat, lookups, or
work another tool already does.

Guardrails (all deterministic, from config):
- `tier` must be one of `ai.deep_think.escalation.tiers` (runtime.cost_tiers names); empty selects the first configured tier.
- `model` must be in `escalation.models`, or in `escalation.on_request_models` **and** named in the user's own message (id or alias, case-insensitive). The tool's own arguments are never taken as evidence that the user asked.
- At most one escalation per turn; a refused target does not consume the budget.
- The worker runs as a read-only sub-agent (`web_fetch`, `search`, `memory_search`, `memory_get`, `obsidian`, `grep`, `search_file`; 20 tool calls, 10 minutes, memory read-only) and does not see the conversation history: everything it needs must be in `request`.

The result starts with `deep_think: tier=<tier> model=<model> thinking=<level>`;
the bot renders it as a `🧠 deep_think → <model> · <level>` line under the reply.
The journal records `[deep_think] escalate chat=… tier=… model=… thinking=… reason=…`.

The related trigger phrases (`ai.deep_think.triggers`, e.g. "подумай хорошо: …"
or "… think hard") promote a turn without the model's involvement; see
`docs/FEATURES.md` → "Deep Think".

---

## Media Tools

### image_gen
Generate images using DALL-E 3.

```
image_gen <prompt> [--size 1024x1024] [--quality standard|hd] [--style vivid|natural]
```

Sizes: 1024x1024 (default), 1792x1024, 1024x1792. Requires OpenAI API key.

### tts
Text-to-speech with multiple providers.

```
tts <text> [--voice <name>] [--speed <0.25-4.0>]
tts edge:<text>           # Force Edge TTS
tts openai:<text>         # Force OpenAI TTS
```

**OpenAI voices:** alloy, echo, fable, onyx, nova, shimmer
**Edge voices:** ru-RU-DmitryNeural, ru-RU-SvetlanaNeural, en-US-GuyNeural, en-US-JennyNeural, en-US-AriaNeural

Edge TTS is free (no API key). Requires `edge-tts` CLI (`pip install edge-tts`).
OGG conversion for Telegram requires `ffmpeg`.

---

## Memory & Communication Tools

### memory_search
Semantic search over indexed markdown memory chunks (`MEMORY.md` and `memory/*.md`).

```
memory_search <query> [limit]
```

### memory_get
Read markdown memory content by source and optional header path.

```
memory_get <source> [header_path]
```

Requires `memory.enabled: true` in config and an embeddings API key for `memory_search`.

### message
Send messages to other Telegram chats. Allowlist-based security.

```
message <to> <text>
```

`<to>` can be a numeric chat ID or a configured alias.

### cron
Schedule recurring tasks with cron expressions.

```
cron add <expression> <task>
cron list
cron remove <job_id>
cron toggle <job_id> [on|off]
```

Expression format: `minute hour day month weekday` (5-field). Examples:
- `0 9 * * *` — daily at 9:00
- `*/30 * * * *` — every 30 minutes
- `0 18 * * 1-5` — weekdays at 18:00

---

## Tool Configuration

Tools are loaded from `~/ok-gobot-soul/TOOLS.md`:

```markdown
## SSH

| Alias | Host | User | Notes |
|-------|------|------|-------|
| server1 | 192.168.1.100 | admin | Main server |

## API Keys

Store in environment variables:
- OPENAI_API_KEY — for image_gen and tts
- BRAVE_API_KEY — for search (Brave)
- EXA_API_KEY — for search (Exa)
- OKGOBOT_SEARCH_ENGINE — optional search preference (`brave` or `exa`)
```

## Adding Custom Tools

Implement the `Tool` interface:

```go
type Tool interface {
    Name() string
    Description() string
    Execute(ctx context.Context, args ...string) (string, error)
}

registry.Register(&MyCustomTool{})
```

For native tool calling, optionally implement `ToolSchema` to provide custom JSON Schema parameters.
