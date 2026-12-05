# Security Policy

## Supported Versions

| Version | Supported |
|---------|-----------|
| latest `main` | Yes |
| older releases | Best-effort |

ok-gobot follows a rolling-release model. Security fixes are applied to the latest `main` branch. If you are running an older checkout, pull the latest changes and rebuild.

## Reporting a Vulnerability

If you discover a security vulnerability, please report it responsibly:

1. **Do NOT open a public issue on Forgejo or its GitHub mirror.**
2. Email the maintainers at **security@befeast.dev** with:
   - A description of the vulnerability.
   - Steps to reproduce.
   - Any relevant logs or screenshots (redact secrets).
3. You will receive an acknowledgment within 72 hours.
4. A fix will be developed privately and disclosed after a patch is available.

## Threat Model

ok-gobot is a Telegram-first AI agent that runs tools on the operator's machine. The following surfaces are in scope:

### Host-command access
- `local`, `exec`, `ssh`, `host_task`, and `frontend_verify` are available only in the configured `auth.admin_id` user's private Telegram chat, subject to further tool and capability restrictions. Workers inherit the parent run's permission. Group chats and other authorized users do not get host-command access.
- Emergency stop (`/estop on` or `ok-gobot estop on`) blocks new calls to `local`, `exec`, `ssh`, `host_task`, `frontend_verify`, and other restricted tools, and scheduled jobs skip their fires while it is on (see Emergency stop below).

### Shell execution (`local` tool)
- Commands run as the OS user that started ok-gobot.
- Only commands matching a built-in danger substring require Telegram button approval from the requester or configured admin. Other commands run without prompting. This heuristic is not a security boundary.

### Host workers and scheduled commands (`exec`, `host_task`, cron `type: exec`)
- `host_task` delegates to a worker that can use `exec`. Neither tool asks for per-command approval. Cron `type: exec` jobs are checked against the configured admin's private chat at registration and execution and run without confirmation.
- `exec` can make per-file backups and attempt a run snapshot before the first change when the host has the expected btrfs or restic layout. It reports the actual outcome, including missing or failed snapshots and partial coverage. Neither backups nor snapshots guarantee a revert, and they do not protect cron `type: exec` jobs.

### Emergency stop
- `/estop on` blocks the `local`, `exec`, `ssh`, `browser`, `cron`, and `message` tool families. The cron tool still allows listing, removing, and explicitly pausing jobs (`toggle` with `state: off`).
- Scheduled exec, LLM, role, and native jobs skip new fires while estop is on or its state cannot be read. Skipped fires are not replayed; enabled schedules resume on the next matching tick after `/estop off`.
- `/estop on` cancels pending approvals, but does not cancel runs, durable jobs, or commands already in progress.

### SSH (`ssh` tool)
- Connects to hosts defined in the operator's soul/TOOLS.md.
- Uses `StrictHostKeyChecking=accept-new` (trust-on-first-use).
- Runs remote commands without per-command approval.

### Browser automation (`browser` tool)
- Page URLs must use HTTP(S), use an unambiguous hostname or IP, and resolve to public addresses unless a capability policy allows internal networks. The tools recheck the page URL after navigation and browser interactions.
- Configured CDP endpoints and browser profiles are unaffected. These checks do not cover subresource requests and cannot pin Chrome's destination IPs; use a filtering proxy or firewall where Chrome runs for network isolation.

### Network fetch (`web_fetch` tool)
- Restricted to HTTP(S). Checks every DNS answer, rejects private, loopback, shared, unspecified and NAT64 addresses by default, and applies the same check on redirects.
- Dials an already-checked IP directly and ignores environment proxies.

### Memory (`memory_search`, `memory_get` tools)
- Backed by a local SQLite database and markdown files on disk.
- Embeddings are sent to the configured embeddings API (default: OpenAI).
- The optional MCP server binds to loopback by default and requires a bearer token (`memory.mcp.token`). Its file reads cannot follow symlinks out of the memory root.

### HTTP API server (`api.*` config)
- Disabled by default (`api.enabled: false`).
- When enabled, binds to `127.0.0.1` by default.
- Requires an API key (`api.api_key`) for every endpoint except `/api/health`. JSON request bodies require `Content-Type: application/json`.
- CORS restricted to loopback origins.

### WebSocket control server (`control.*` config)
- Disabled by default (`control.enabled: false`).
- `/ws` and `/api/mission/*` require a loopback Host header and a token, even for loopback clients. Mission routes do not enable CORS.
- If `control.token` is unset, startup provisions a random `control-token` file with mode `0600` beside the config. The TUI and web command read it automatically; `control.allow_loopback_without_token` is ignored.
- WebSocket browser origins must be loopback HTTP origins with an explicit port. Non-browser clients may omit Origin. Non-raster mission artifacts are sandboxed attachments.

### DM authorization (`auth.*` config)
- Generated configs use `allowlist`. Startup refuses missing or `open` mode unless `auth.allow_open: true` is set.
- Open mode lets any Telegram user interact; it does not bypass the admin-only host-command rule. Use `allowlist` or `pairing` for restricted access.
- Auth check is fail-closed: unknown modes deny access.
- Pairing codes have brute-force protection (5 attempts / 15-minute lockout).

### Skills
- Static safety audit before skill installation: rejects symlinks, scripts, pipe-to-shell patterns, and escaping links.
- Executable bits stripped from installed skill files.
- `.git` directories removed during install.

### Known Limitations

- **No WASM sandbox.** `local`, `exec`, `host_task`, `ssh`, `frontend_verify`, and cron `type: exec` can invoke host processes; SSH commands execute with the configured remote account's privileges. Use capability policy to limit tool access and restrict the bot's OS privileges.
- **Budget enforcement is incomplete.** Tool-call and duration limits are implemented, but token/cost budget enforcement and the central policy gateway are not complete. Set conservative `allowed_tools`, role `tools`, `max_tool_calls`, and `max_duration` for scheduled roles.
- **No tamper-evident audit log.** Job evidence is recorded, but the ledger is not tamper-evident. This is planned for Phase 5.

## Safe Defaults

ok-gobot ships with conservative defaults:

| Setting | Default | Notes |
|---------|---------|-------|
| `api.enabled` | `false` | HTTP API is off |
| `control.enabled` | `false` | WebSocket control server is off |
| `api.bind_addr` | `127.0.0.1` | Loopback only when enabled |
| `auth.mode` | `allowlist` in generated configs | Missing or `open` mode requires explicit opt-in; open grants bot access, not host-command access, to other Telegram users |
| `memory.mcp.enabled` | `false` | MCP server is off |
| `memory.mcp.host` | `127.0.0.1` | Loopback only when enabled |

Run `ok-gobot doctor` to check for risky configurations. The doctor command warns when:
- `auth.mode` is `open` while the API or control server is enabled.
- The API server is enabled without an API key.
- The control server is enabled without a token.
- The API server binds to a non-loopback address.

## Hardening Checklist

1. Use `allowlist` or `pairing` and set `auth.admin_id` to a trusted Telegram account. Protect that account: its private chat can run host commands without per-command confirmation through `exec`, `host_task`, and `ssh`. Do not enable open access unless you intend to let anyone interact with the bot.
2. If enabling `api`, set a strong `api.api_key` and keep `api.bind_addr` as `127.0.0.1`.
3. If enabling `control`, protect the generated `control-token` file or set a strong `control.token`.
4. Review tool access per agent via `agents[].capabilities` policies.
5. Use `/estop on` to block dangerous tool calls and scheduled job fires when not needed. It does not cancel work already running.
6. For scheduled roles, copy only the roles you need into `roles_path`, set explicit `tools`, and add `max_tool_calls` plus `max_duration`.

## Automated Security Checks

The CI workflow runs on Forgejo pull requests and pushes to `main`. Maintain a green build and both green security checks before merging. There is no branch protection enforcing this on `main` (tracked in #45).

- **gitleaks**: fails the secret scan if it detects secrets (`.forgejo/workflows/ci.yml`).
- **govulncheck**: checks Go dependencies and the standard library for reachable known vulnerabilities.
- **Go verification**: formatting, module integrity, build, `go vet`, generated schema freshness, focused auth concurrency stress, race checks, and the full test suite run in the same workflow.

## Prior Security Work

See [docs/SECURITY-FIXES.md](docs/SECURITY-FIXES.md) for the detailed changelog of security hardening applied to the codebase.
