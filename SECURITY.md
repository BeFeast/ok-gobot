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

### Shell execution (`local` tool)
- Commands run as the OS user that started ok-gobot.
- Dangerous commands require explicit inline-keyboard approval (see `internal/bot/approval.go`).

### Emergency stop
- `/estop on` blocks the `local`, `exec`, `ssh`, `browser`, `cron`, and `message` tool families. The cron tool still allows listing, removing, and explicitly pausing jobs (`toggle` with `state: off`).
- Scheduled exec, LLM, role, and native jobs skip new fires while estop is on or its state cannot be read. Skipped fires are not replayed; enabled schedules resume on the next matching tick after `/estop off`.
- `/estop on` cancels pending approvals, but does not cancel runs, durable jobs, or commands already in progress.

### SSH (`ssh` tool)
- Connects to hosts defined in the operator's soul/TOOLS.md.
- Uses `StrictHostKeyChecking=accept-new` (trust-on-first-use).
- Subject to the same approval flow as local shell.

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
- Default mode is `open` -- any Telegram user can interact.
- Switch to `allowlist` or `pairing` mode for restricted access.
- Auth check is fail-closed: unknown modes deny access.
- Pairing codes have brute-force protection (5 attempts / 15-minute lockout).

### Skills
- Static safety audit before skill installation: rejects symlinks, scripts, pipe-to-shell patterns, and escaping links.
- Executable bits stripped from installed skill files.
- `.git` directories removed during install.

### Known Limitations

- **No WASM sandbox.** Tool execution (local, ssh) runs in the host process. Use capability policy and estop to limit blast radius.
- **Budget enforcement is incomplete.** Tool-call and duration limits are implemented, but token/cost budget enforcement and the central policy gateway are not complete. Set conservative `allowed_tools`, role `tools`, `max_tool_calls`, and `max_duration` for scheduled roles.
- **No audit log.** Autonomous actions (tool calls, cron runs, evolution promotions) are logged but not stored in a tamper-evident format. This is planned for Phase 5.

## Safe Defaults

ok-gobot ships with conservative defaults:

| Setting | Default | Notes |
|---------|---------|-------|
| `api.enabled` | `false` | HTTP API is off |
| `control.enabled` | `false` | WebSocket control server is off |
| `api.bind_addr` | `127.0.0.1` | Loopback only when enabled |
| `auth.mode` | `open` | Convenient but not hardened; see `doctor` warnings |
| `memory.mcp.enabled` | `false` | MCP server is off |
| `memory.mcp.host` | `127.0.0.1` | Loopback only when enabled |

Run `ok-gobot doctor` to check for risky configurations. The doctor command warns when:
- `auth.mode` is `open` while the API or control server is enabled.
- The API server is enabled without an API key.
- The control server is enabled without a token.
- The API server binds to a non-loopback address.

## Hardening Checklist

1. Set `auth.mode` to `allowlist` or `pairing` and configure `auth.admin_id`.
2. If enabling `api`, set a strong `api.api_key` and keep `api.bind_addr` as `127.0.0.1`.
3. If enabling `control`, protect the generated `control-token` file or set a strong `control.token`.
4. Review tool access per agent via `agents[].capabilities` policies.
5. Use `/estop on` to disable dangerous tool families when not needed.
6. For scheduled roles, copy only the roles you need into `roles_path`, set explicit `tools`, and add `max_tool_calls` plus `max_duration`.

## Automated Security Checks

- **gitleaks**: blocks Forgejo pull requests and `main` pushes when secrets are detected (`.forgejo/workflows/ci.yml`).
- **govulncheck**: blocks Forgejo pull requests and `main` pushes when Go dependencies or the standard library contain a reachable known vulnerability.
- **Go verification**: formatting, module integrity, build, `go vet`, generated schema freshness, focused auth concurrency stress, race checks, and the full test suite are required by the same workflow.

## Prior Security Work

See [docs/SECURITY-FIXES.md](docs/SECURITY-FIXES.md) for the detailed changelog of security hardening applied to the codebase.
