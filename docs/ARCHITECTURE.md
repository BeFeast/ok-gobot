# ok-gobot Architecture Contract

Last updated: April 29, 2026.

## 1. Scope

This document defines the active architecture contract for the chat/jobs runtime path.
For configuration, this document is the source of truth.

The legacy hub/subagent runtime (`internal/agent/runtime.go`, the Telegram
`hub_handler` flow, `browser_task`, and legacy control-server sub-agent surfaces)
is frozen for compatibility. It can receive bug fixes while the chat/jobs runtime
takes over, but new product surface area should target `internal/runtime`, durable
jobs, and the HTTP Mission Control API.

## 2. Active Runtime Contract

- Telegram chat ingress, TUI/control submissions, scheduled role runs, and durable jobs are the product execution surfaces.
- `internal/runtime` owns durable job lifecycle state.
- The compatibility `agent.RuntimeHub` still executes some chat and sub-agent runs while the runtime transition is in progress.
- Different session keys execute in parallel.
- Each session key executes one run at a time.
- Transport layers submit work; they do not execute model logic directly.

### 2.1 Chat Routing

Which messages the bot answers is decided by the transport; what to do with an
answered message is decided by the model.

| Surface | Answered when | Path |
|---------|---------------|------|
| **Direct message** | Always (every non-command message) | Agent turn |
| **Group, standby** | @-mention or reply to the bot | Agent turn |
| **Group, active** | Every message | Agent turn |
| **Slash command** | Always | Its own handler |

There is no content classifier. An answered message becomes a full agent turn
and the model decides whether it needs tools. Explicit background work is
requested with `/task`.

On eligible interactive turns, if a tool is still running at the foreground wait
limit, the runtime hands off the existing invocation and delivers its result
later. It does not call the tool again or launch a second agent run. The tool's
own deadline and cancellation still apply. This is separate from `/task`.

`runtime.turn_timeout_seconds` bounds chat turns and detached runs such as
`/btw`. Streaming models also have separate response-header and parsed-event
idle timeouts under `ai`; SSE comments do not reset the idle timeout.

**Files:** `internal/bot/chat_routing.go`, `internal/bot/groups.go`

### 2.2 Roles and Scheduled Jobs

Roles are markdown-first manifests (`.md` files with YAML frontmatter) loaded from
`roles_path`. Each copied role with a `schedule` field registers a cron job on
startup. Jobs produce standardized reports delivered to the admin chat.

Four prebuilt roles ship embedded in the binary: `researcher`, `monitor`,
`release-watch`, `homelab-runbook`. These are templates and are not auto-registered
as schedules until copied into `roles_path`.

Tool-call and duration limits are carried from role manifests into delegated runs
and durable job records. Token/cost budget enforcement and a centralized policy
gateway are not complete; scheduled autonomy should still use conservative tool
allowlists.

**Files:** `internal/role/`, `internal/cron/`

### 2.3 Skills

Skills installed via CLI (`ok-gobot skills install`) remain markdown-only knowledge
bases. A static safety audit runs before installation. Script-bearing skills already
mounted under `soul_path/skills` can be surfaced as trusted OpenClaw workspace
skills only when `skills.trust_workspace_scripts` or
`OKGOBOT_SKILLS_TRUST_WORKSPACE_SCRIPTS` is explicitly enabled. Runtime routing
labels every discovered skill as `native`, `trusted_workspace`, or `blocked`.

**Files:** `internal/bootstrap/skills.go`

### 2.4 Editable prompt guidance

Scaffold seeds the soul workspace with the embedded `HARNESS.md`. The bootstrap
watcher reloads edits like `SOUL.md`. Only full prompts use this file.
`bootstrap.ValidateHarnessDoc` accepts UTF-8 up to 32 KiB with exactly one
nonempty body for each of `## Execution`, `## Verification`, `## Failure recovery`,
`## Retry discipline` and `## Output discipline`. Use these literal headings on
separate lines, in any order, with no preamble or other headings except the
optional legacy labels below. Missing, unreadable or invalid files produce a
warning and use the entire embedded default without changing the disk file.

Execution contains the original `### Tool Usage Guidelines` and `### Tool Call Style`.
Output discipline contains the original `### Silent Replies` and `### Reply Tags`.
The renderer omits both wrapper headings and promotes these labels to level two
to preserve the original prompt bytes. Compiled Memory stays before Reply Tags
(or after Output discipline when that label is absent). Skills, Reactions,
Model Aliases and Reasoning also remain compiled.

Run `ok-gobot evolution mine` to persist ranked production failure patterns,
then `ok-gobot evolution propose` to draft candidates against the workspace
`HARNESS.md`. With no stored patterns the command exits successfully without
calling the model. When automatic evolution is enabled, the service also mines
and proposes at most once per 24 hours after the configured task threshold.

`evolution.proposal_width` defaults to 3 to give reviewers a small set of
alternatives from one completion. Each proposal can edit one declared
section body. The model sees stored production failure patterns, the harness,
recent passing-task summaries, and prior accepted and rejected proposal
summaries. The proposer has no benchmark input. It drops invalid edits,
duplicate sibling diffs, and previously rejected diffs.

Review the full proposed document, unified diff, and audit JSON in
`evolution_dir/candidates/<cycle-id>/<k>/` and inspect the sanitized
`proposal_created` events in `ok-gobot sessions evidence evolution:proposals`.
The command leaves the live workspace file untouched.


The following new baseline instructions are appended after the runtime line in
this order, regardless of file order. They do not enforce numeric runtime limits.

```markdown
## Verification

Check the requested outcome against observable evidence before reporting success. State what remains unverified.

## Failure recovery

Inspect the error and any partial effects. Preserve completed work and choose a safe alternative within the original authorization.

## Retry discipline

Retry only when the cause is transient or the inputs have changed. Check for prior success before repeating a side effect. Stop and report the blocker if the same failure persists.
```

## 3. Session Model

Canonical session keys:

- `agent:<agentId>:main`
- `agent:<agentId>:telegram:dm:<userId>` when DM scope is per-user
- `agent:<agentId>:telegram:group:<chatId>`
- `agent:<agentId>:telegram:group:<chatId>:thread:<topicId>`
- `agent:<agentId>:subagent:<runSlug>`

Sessions support fork/branch: an operator can fork a session to explore alternatives
without losing the original conversation.

## 4. Adapters and Workers

- Telegram, HTTP API, control/TUI, and jobs are adapters over chat/jobs requests and runtime events.
- Adapters handle input/output rendering and acknowledgments.
- Execution, queueing, cancellation, and child completion routing stay in `internal/runtime`.
- Background tasks run in isolated git worktrees when applicable.

## 5. Control Plane

The HTTP API provides REST access for status, send/webhook, jobs, routing, and
Mission Control. The control server provides loopback WebSocket access for TUI
status, session operations, streaming, abort, and approvals. Legacy sub-agent RPC
surfaces remain available only as frozen compatibility shims.

### 5.1 Mission Control API

The active Mission Control endpoints are registered by the HTTP API server when
`api.enabled` is true. They expose operational data for monitoring and dashboards:

- `GET /api/mission/roles` -- registered agent profiles with metadata
- `GET /api/mission/schedules` -- scheduled jobs with next run time
- `GET /api/mission/runs` -- recent job runs with status and summary
- `GET /api/mission/stats` -- daily token/message/session statistics
- `GET /api/mission/estop` -- emergency-stop state
- `GET /api/mission/providers` -- active AI provider and model

See [MISSION-CONTROL.md](MISSION-CONTROL.md) for the concept overview.

**Files:** `internal/api/mission.go`, `internal/control/mission.go`

## 6. Roles

Roles are markdown-first manifests (`internal/role`) with YAML frontmatter defining
worker tier, tools, schedule, report template, and approval mode. Roles are loaded
from the configured `roles_path` directory and from bundled prebuilt roles.

Operator surfaces:
- CLI: `ok-gobot roles list|show|run|enable|disable` (`internal/cli/roles.go`)
- Telegram: `/roles`, `/role`, `/role_run`, `/jobs`, `/job`, `/job_cancel` (`internal/bot/role_commands.go`)
- Jobs CLI: `ok-gobot jobs list|inspect|cancel|retry|tail|export` (`internal/cli/jobs.go`)

Running a role via CLI or Telegram creates a durable job via `internal/runtime.JobService`.
Scheduled roles are managed as cron jobs via `internal/cron/roles.go` after the
manifest is copied into `roles_path`.
Admin-only actions (`/role_run`, `/job_cancel`) require `IsAdmin` authorization.

## 7. Intelligence Subsystems

### 7.1 Multi-Model Routing

Task-type tags (`[task:vision]`, `[task:coding]`, `[task:summarize]`, `[task:reasoning]`)
route requests to configured models. Falls back to the default model.

**Files:** `internal/ai/router.go`

### 7.2 Reflection (Not Shipped)

The experimental reflector can analyze repeated tool failures, but it is not
attached to the live runtime and does not affect prompts or behavior.

**Files:** `internal/agent/reflection.go`

### 7.3 Self-Evolution (Experimental)

When enabled, the experimental engine observes task metrics, mines weakness
patterns, and drafts candidate harness edits for review (see §2.4).
An eligible cycle gives priority to a proposal staged in
`evolution_dir/candidate/` with a full replacement `candidate.md`, its
`audit.json`, and a split benchmark `gate-report.json`. Only
`decision: accept` reaches Telegram review. Replace or remove the staged
directory after review. Generated proposals are saved under
`evolution_dir/candidates/` for separate benchmark evaluation.

`evolution.enabled` defaults to false. The cycle, mining, proposal, benchmark,
promotion and apply stages check both `app_state` flags (`estop_enabled` and
`evolution_paused`). A blocked stage records one `evolution_skipped` event;
rollback remains available. Metrics collection continues while paused.
The manual `evolution mine`, `evolution propose`, and `evolution gate` commands
honor both flags and are available when the automatic loop is disabled.

Above `evolution.max_diff_percent` (default fraction 0.2) promotion is rejected
automatically. A single pending `proposal_decision` stores the exact candidate
and its accepted non-regression gate result. Only `auth.admin_id` in their own
Telegram chat can approve or reject it. Missing delivery never grants approval.
The cycle and callbacks check expiry
(`evolution.approval_timeout_hours`, default 24 to cover one daily review window).
The `evolution` evidence timeline records decisions, sources and UTC timestamps.

Run `ok-gobot evolution gate --candidate <dir> [--fail-on-reject]` with a
full proposed `HARNESS.md` stored as `candidate.md` in the candidate directory.
A standalone `HARNESS.md` also works. If both exist, they must match.
This explicit command uses
the configured AI provider even when automatic observation is disabled.
It evaluates the active workspace harness (including the embedded fallback)
and the candidate on the same frozen `splits.yaml`. Each attempt gets a fresh
workspace and only a relative-path artifact writer. All attempts for a task
share two minutes and a 64,000-token budget. Usage is checked after each
provider response and estimated when missing. An overrun aborts the gate.
A task stops at the first attempt that satisfies every check. SQLite caches
baseline reports by active version, document, benchmark inputs, backend and
attempts.

Exit zero requires no decrease on either split and an increase on at least
one. Rejection always returns nonzero, as do input and execution errors.
`gate-report.json` records `decision`, `baseline` and `candidate` (each with
`held_in` and `held_out` fractions), and signed `delta_held_in` and
`delta_held_out` in the same units. `gate-report.md` shows percentages and
attempts. The evidence session `evolution:gate` records each `gate_result`.
Neither artifact includes model responses or the hidden task prompts.

After a successful gate run, stage the same `candidate.md`, `audit.json` and
`gate-report.json` together under `evolution_dir/candidate/` for Telegram review.

Approval rechecks all three files and the live document against the reviewed
inputs. Each `evolution_dir/vN/` stores the previous HARNESS.md, audit, and a
manifest with SHA-256 hashes, gate report and parent version. An atomic rename
publishes the new document to the soul workspace for hot reload. SQLite tracks
the applied hash, manifest hash and evidence. A failed commit restores the
previous bytes. A process crash between rename and commit can leave drift.
Use `ok-gobot evolution status` to compare the live hash with the active row.

`ok-gobot evolution rollback` restores the latest pre-apply snapshot.
`rollback vN` undoes vN and its active descendants. An absent original override
returns to the embedded default. Rollback verifies snapshot integrity before
writing and remains available with evolution disabled, paused or stopped.

**Files:** `internal/evolution/engine.go`, `internal/evolution/harness.go`, `internal/evolution/approval.go`,
`internal/bot/evolution_approval.go`, `internal/storage/proposal.go`

### 7.4 Agent Lifecycle Hooks

Four hook points: `SessionStart`, `PreToolUse`, `PostToolUse`, `SessionEnd`.

## 8. Legacy Freeze Policy

- `internal/agent.RuntimeHub` and the Telegram `hub_handler` path are compatibility code during the runtime transition.
- `browser_task`, `/task`, TUI run submission, and legacy control-server sub-agent helpers may still depend on it today.
- Keep changes there limited to bug fixes, safety hardening, or removal prep; do not add new product surface area.

## 9. Persistence

SQLite remains the persistence layer for sessions, messages, routes, runtime metadata,
evolution metrics, job history, and skill utility scores.

## 10. Memory

Memory remains markdown-first (`MEMORY.md` + `memory/*.md`) with semantic indexing for retrieval.

## 11. Configuration Reference (Canonical)

`config.schema.json` is generated from the canonical JSON block below. This section is the
single source of truth for configuration keys, types, defaults, and descriptions.

<!-- CONFIG_CANONICAL:START -->
```json
{
  "type": "object",
  "default": {},
  "description": "Root ok-gobot configuration.",
  "properties": {
    "telegram": {
      "type": "object",
      "default": {},
      "description": "Telegram transport settings.",
      "properties": {
        "token": {
          "type": "string",
          "default": "",
          "description": "Bot token from @BotFather. Required to run Telegram transport."
        },
        "webhook": {
          "type": "string",
          "default": "",
          "description": "Optional webhook URL. Empty means polling mode."
        }
      }
    },
    "ai": {
      "type": "object",
      "default": {},
      "description": "Primary model provider configuration.",
      "properties": {
        "provider": {
          "type": "string",
          "default": "openrouter",
          "enum": [
            "openrouter",
            "openai",
            "anthropic",
            "chatgpt",
            "droid",
            "custom"
          ],
          "description": "AI provider backend."
        },
        "api_key": {
          "type": "string",
          "default": "",
          "description": "API key for the selected provider."
        },
        "model": {
          "type": "string",
          "default": "moonshotai/kimi-k2.5",
          "description": "Default model identifier."
        },
        "base_url": {
          "type": "string",
          "default": "",
          "description": "Base URL for custom OpenAI-compatible providers."
        },
        "fallback_models": {
          "type": "array",
          "default": [],
          "description": "Ordered model fallbacks for automatic failover.",
          "items": {
            "type": "string",
            "default": "",
            "description": "Fallback model identifier."
          }
        },
        "stream_header_timeout_seconds": {
          "type": "integer",
          "minimum": 0,
          "default": 180,
          "description": "Maximum wait for HTTP response headers from a streaming model. Zero uses the default. Applied at startup (restart required)."
        },
        "stream_idle_timeout_seconds": {
          "type": "integer",
          "minimum": 0,
          "default": 300,
          "description": "Maximum silence between parsed model events, including before the first event after headers. SSE comments do not count as progress. Zero uses the default. Applied at startup (restart required)."
        },
        "default_thinking": {
          "type": "string",
          "default": "",
          "description": "Default thinking level for providers/models that support it."
        },
        "interaction_model": {
          "type": "string",
          "default": "",
          "description": "Fast-lane model for plain text chat replies; media, jobs, /task runs, and custom agent profiles keep their defaults. Empty disables the lane. Session /model wins. A model failing preflight is skipped, not fatal. Applied at startup (restart required)."
        },
        "interaction_thinking": {
          "type": "string",
          "default": "",
          "enum": ["", "off", "low", "medium", "high", "xhigh", "max"],
          "description": "Fast-lane thinking level for plain text chat replies. Session /think wins. Applied at startup (restart required)."
        },
        "deep_think": {
          "type": "object",
          "default": {},
          "description": "Deep-think for one chat turn: a trigger phrase at the start or end of a message runs that turn on a stronger tier, and the deep_think tool lets the model escalate a hard request itself. Off until configured.",
          "properties": {
            "triggers": {
              "type": "array",
              "default": [],
              "description": "Phrases matched case-insensitively at the start or end of a message (never mid-sentence); the phrase is removed from the request. Empty disables the trigger.",
              "items": {
                "type": "string",
                "default": "",
                "description": "Trigger phrase, e.g. 'подумай хорошо' or 'think hard'."
              }
            },
            "tier": {
              "type": "string",
              "default": "",
              "enum": ["", "premium", "standard", "cheap", "local"],
              "description": "runtime.cost_tiers entry a triggered turn runs on; its model and thinking apply as hard overrides for that turn, above session /model and /think."
            },
            "thinking": {
              "type": "string",
              "default": "",
              "enum": ["", "off", "low", "medium", "high", "xhigh", "max"],
              "description": "Thinking level for a triggered turn. Alone it raises thinking on the current model; with tier it replaces the tier's thinking."
            },
            "escalation": {
              "type": "object",
              "default": {},
              "description": "Allowlist for the deep_think tool (model-initiated escalation, at most once per turn).",
              "properties": {
                "enabled": {
                  "type": "boolean",
                  "default": false,
                  "description": "Register the deep_think tool for main chat agents."
                },
                "tiers": {
                  "type": "array",
                  "default": [],
                  "description": "runtime.cost_tiers names the tool may escalate to; the first entry is the default target.",
                  "items": {
                    "type": "string",
                    "default": "",
                    "description": "Cost tier name."
                  }
                },
                "models": {
                  "type": "array",
                  "default": [],
                  "description": "Models the tool may request without the user naming them.",
                  "items": {
                    "type": "string",
                    "default": "",
                    "description": "Model id or alias."
                  }
                },
                "on_request_models": {
                  "type": "array",
                  "default": [],
                  "description": "Models allowed only when the current user message names the model or one of its aliases.",
                  "items": {
                    "type": "string",
                    "default": "",
                    "description": "Model id or alias."
                  }
                }
              }
            }
          }
        },
        "droid": {
          "type": "object",
          "default": {},
          "description": "Settings for factory.ai droid provider (provider=droid).",
          "properties": {
            "binary_path": {
              "type": "string",
              "default": "droid",
              "description": "Path to droid binary."
            },
            "auto_level": {
              "type": "string",
              "default": "",
              "enum": ["", "low", "medium", "high"],
              "description": "Droid autonomy level."
            },
            "work_dir": {
              "type": "string",
              "default": "",
              "description": "Working directory for droid execution."
            }
          }
        }
      }
    },
    "auth": {
      "type": "object",
      "default": {},
      "description": "Telegram access policy. Startup refuses missing or open mode unless allow_open is explicitly enabled.",
      "properties": {
        "mode": {
          "type": "string",
          "default": "open",
          "enum": [
            "open",
            "allowlist",
            "pairing"
          ],
          "description": "Access mode. Generated configs use allowlist; open mode requires allow_open."
        },
        "allow_open": {
          "type": "boolean",
          "default": false,
          "description": "Explicitly permit open mode, which allows any Telegram user to interact."
        },
        "allowed_users": {
          "type": "array",
          "default": [],
          "description": "Additional Telegram user IDs allowed in allowlist mode.",
          "items": {
            "type": "integer",
            "default": 0,
            "description": "Telegram user ID."
          }
        },
        "admin_id": {
          "type": "integer",
          "default": 0,
          "description": "Telegram user ID granted access and admin privileges. Zero leaves the admin unset."
        }
      }
    },
    "security": {
      "type": "object",
      "default": {},
      "description": "Bot-wide operator confirmation policy.",
      "properties": {
        "confirm_after_untrusted": {
          "type": "boolean",
          "default": true,
          "description": "Require operator confirmation for host actions after untrusted content. Set to false to restore legacy approval behavior, including the dangerous-command check for local. Restart the bot after changing this setting."
        }
      }
    },
    "api": {
      "type": "object",
      "default": {},
      "description": "HTTP API server settings.",
      "properties": {
        "enabled": {
          "type": "boolean",
          "default": false,
          "description": "Enable HTTP API server."
        },
        "port": {
          "type": "integer",
          "default": 8080,
          "description": "HTTP API listen port."
        },
        "api_key": {
          "type": "string",
          "default": "",
          "description": "Bearer API key for HTTP endpoints."
        },
        "webhook_chat": {
          "type": "integer",
          "default": 0,
          "description": "Default chat ID for API webhook forwarding."
        }
      }
    },
    "control": {
      "type": "object",
      "default": {},
      "description": "Loopback control server settings.",
      "properties": {
        "enabled": {
          "type": "boolean",
          "default": false,
          "description": "Enable control server (disabled by default for security)."
        },
        "port": {
          "type": "integer",
          "default": 8787,
          "description": "Control server listen port."
        },
        "web_ui_port": {
          "type": "integer",
          "default": 8788,
          "description": "Loopback port for the web UI and its allowed control WebSocket origin. Zero disables the web UI port."
        },
        "token": {
          "type": "string",
          "default": "",
          "description": "Bearer token for control endpoints. Empty provisions a local token file."
        },
        "allow_loopback_without_token": {
          "type": "boolean",
          "default": true,
          "description": "Deprecated and ignored; loopback clients always authenticate."
        }
      }
    },
    "maestro": {
      "type": "object",
      "default": {},
      "description": "Strict GitHub issue intake settings for worker selection dry-runs and status.",
      "properties": {
        "repo": {
          "type": "string",
          "default": "",
          "description": "GitHub repository in owner/name form. Empty lets the gh CLI infer the current repository."
        },
        "ready_label": {
          "type": "string",
          "default": "ready",
          "description": "Required label for default Maestro issue eligibility. Keep non-empty to avoid all-open-issues intake."
        },
        "hard_exclude_labels": {
          "type": "array",
          "default": ["blocked", "epic", "meta", "question", "wontfix", "duplicate", "invalid"],
          "description": "Labels that are hard-excluded by default during Maestro issue intake.",
          "items": {
            "type": "string",
            "default": "",
            "description": "Hard-exclude label."
          }
        },
        "limit": {
          "type": "integer",
          "default": 50,
          "description": "Number of open issues inspected by maestro dry-run/status commands."
        }
      }
    },
    "skills": {
      "type": "object",
      "default": {},
      "description": "Skill discovery and workspace compatibility settings.",
      "properties": {
        "trust_workspace_scripts": {
          "type": "boolean",
          "default": false,
          "description": "Allow script-bearing skills already rooted under soul_path/skills to be treated as trusted OpenClaw workspace skills. Does not change the strict markdown-only install audit and does not execute scripts automatically. Env override: OKGOBOT_SKILLS_TRUST_WORKSPACE_SCRIPTS."
        }
      }
    },
    "browser": {
      "type": "object",
      "default": {},
      "description": "Browser automation (browser, browser_task, frontend_verify tools). Without any remote endpoint the bot launches Chrome locally.",
      "properties": {
        "chrome_path": {
          "type": "string",
          "default": "",
          "description": "Explicit path to the Chrome/Chromium binary for local launches. Empty auto-detects."
        },
        "profile_path": {
          "type": "string",
          "default": "",
          "description": "User data directory for locally launched Chrome profiles. Empty uses ~/.ok-gobot/chrome-profile."
        },
        "debug_url": {
          "type": "string",
          "default": "",
          "description": "Legacy single remote CDP endpoint (e.g. http://127.0.0.1:9222). When profiles is empty it forms one profile named 'default'. Mutually exclusive with profiles."
        },
        "default_profile": {
          "type": "string",
          "default": "",
          "description": "Name of the profile used when a tool call carries no account. Required when profiles is non-empty."
        },
        "profiles": {
          "type": "object",
          "default": {},
          "description": "Named remote CDP browsers keyed by profile name, each signed in to one account. Tools select a profile through their account parameter (email or profile name, case-insensitive); unknown accounts fail with the list of known profiles instead of falling back. Not overridable through OKGOBOT_* environment variables.",
          "additionalProperties": {
            "type": "object",
            "default": {},
            "description": "One remote browser profile.",
            "properties": {
              "account": {
                "type": "string",
                "default": "",
                "description": "Email or alias of the account this browser is signed in to. Unique across profiles."
              },
              "debug_url": {
                "type": "string",
                "default": "",
                "description": "Remote debugging base URL of this browser (absolute http(s) URL)."
              }
            }
          }
        }
      }
    },
    "obsidian": {
      "type": "object",
      "default": {},
      "description": "Optional Obsidian vault integration.",
      "properties": {
        "vault_dir": {
          "type": "string",
          "default": "",
          "description": "Explicit Obsidian vault root. Empty disables the obsidian tool. Env override: OKGOBOT_OBSIDIAN_VAULT_DIR."
        },
        "read_only": {
          "type": "boolean",
          "default": false,
          "description": "Remove the write operation from the obsidian tool. The bot can still read, list and search the vault."
        }
      }
    },
    "video_summary": {
      "type": "object",
      "default": {},
      "description": "Native adapter for the Scribe jobs API used by /video_summary.",
      "properties": {
        "scribe_url": {
          "type": "string",
          "default": "",
          "description": "Scribe service base URL. No deployment-specific URL is assumed."
        },
        "api_token": {
          "type": "string",
          "default": "",
          "description": "Optional Scribe HTTP bearer token. Prefer OKGOBOT_VIDEO_SUMMARY_API_TOKEN."
        },
        "summary_prompt": {
          "type": "string",
          "default": "",
          "description": "Optional Scribe summary prompt override sent with the job."
        },
        "notes_dir": {
          "type": "string",
          "default": "Clippings/Videos",
          "description": "Vault-relative folder (under obsidian.vault_dir) for video summaries. Files go to <notes_dir>/YYYY/MM/DD/, full transcripts to its @transcripts/ subfolder. Must stay inside the vault."
        },
        "poll_interval": {
          "type": "string",
          "default": "5s",
          "description": "Polling interval for GET /jobs/{id}."
        },
        "timeout": {
          "type": "string",
          "default": "2h",
          "description": "Maximum end-to-end Scribe job duration."
        },
        "audio_summary_skill": {
          "type": "string",
          "default": "",
          "description": "Skill to run for audio attachments. When set, voice notes, audio messages and audio/* documents are uploaded to Scribe and the finished transcript id is handed to an agent turn with this skill pre-selected. Empty keeps the default per-kind handling."
        },
        "vault_notes": {
          "type": "boolean",
          "default": true,
          "description": "Write the video summary and transcript into the Obsidian vault. False leaves the vault untouched: the bot submits the link to Scribe, replies with the result and hands the transcript off to handoff_chat."
        },
        "handoff_chat": {
          "type": "string",
          "default": "",
          "description": "With vault_notes false: contacts alias or numeric chat ID that receives a plain-text '#scribe transcript <id>' message for each finished video. Empty sends nothing."
        },
        "summary_skill": {
          "type": "string",
          "default": "",
          "description": "With vault_notes false: skill to run for the finished video transcript (for example one that publishes a summary page). Empty replies with the Scribe link only."
        }
      }
    },
    "youtube_karaoke": {
      "type": "object",
      "default": {},
      "description": "Native adapter for the Karaoke coordinator jobs API.",
      "properties": {
        "base_url": {
          "type": "string",
          "default": "",
          "description": "Karaoke coordinator base URL. No deployment-specific URL is assumed."
        },
        "api_token": {
          "type": "string",
          "default": "",
          "description": "Optional Karaoke service bearer token. Prefer OKGOBOT_YOUTUBE_KARAOKE_API_TOKEN."
        },
        "output_dir": {
          "type": "string",
          "default": "~/.ok-gobot/youtube-karaoke",
          "description": "Local directory for downloaded Karaoke artifacts."
        },
        "poll_interval": {
          "type": "string",
          "default": "5s",
          "description": "Polling interval for GET /jobs/{id}/status."
        },
        "timeout": {
          "type": "string",
          "default": "2h",
          "description": "Maximum end-to-end Karaoke job duration."
        }
      }
    },
    "image_gen": {
      "type": "object",
      "default": {},
      "description": "Defaults for the native image generation tool. The tool prefers the AI backend's native image capability (ChatGPT subscription OAuth) and falls back to the DALL-E API key path.",
      "properties": {
        "model": {
          "type": "string",
          "default": "gpt-image-2",
          "description": "Image model requested through the backend image_generation tool."
        },
        "size": {
          "type": "string",
          "default": "1024x1024",
          "description": "Default image size: WIDTHxHEIGHT such as 1024x1024, 1536x1024, 1024x1536, or auto."
        },
        "quality": {
          "type": "string",
          "default": "",
          "enum": ["", "low", "medium", "high", "auto"],
          "description": "Default rendering quality: empty for the backend default, or low, medium, high, auto."
        }
      }
    },
    "evolution": {
      "type": "object",
      "default": {},
      "description": "Task observation and tool trace retention.",
      "properties": {
        "enabled": {
          "type": "boolean",
          "default": false,
          "description": "Enable the evolution engine."
        },
        "gate_attempts": {
          "type": "integer",
          "default": 2,
          "description": "Positive number of attempts per gate task. Two gives each task a retry while bounding evaluation cost."
        },
        "trace_retention_days": {
          "type": "integer",
          "default": 30,
          "description": "Keep tool traces for this many days even when evolution is disabled. Nonpositive values use 30 days. Restart to apply."
        },
        "proposal_width": {
          "type": "integer",
          "default": 3,
          "description": "Maximum review-only HARNESS.md candidates per cycle. Nonpositive values use 3."
        },
        "tasks_per_cycle": {
          "type": "integer",
          "default": 50,
          "description": "Tasks between evolution cycles."
        },
        "pass_threshold": {
          "type": "number",
          "default": 0.8,
          "description": "Legacy threshold retained for compatibility. The gate compares both splits directly."
        },
        "max_diff_percent": {
          "type": "number",
          "default": 0.2,
          "description": "Hard upper bound on prompt diff fraction."
        },
        "approval_timeout_hours": {
          "type": "integer",
          "default": 24,
          "description": "Hours until unanswered proposals are rejected."
        },
        "benchmarks_dir": {
          "type": "string",
          "default": "./benchmarks",
          "description": "Benchmark directory."
        },
        "evolution_dir": {
          "type": "string",
          "default": "~/.ok-gobot/evolution",
          "description": "Versioned configuration directory."
        }
      }
    },
    "runtime": {
      "type": "object",
      "default": {},
      "description": "Mailbox runtime settings for the active chat/jobs path.",
      "properties": {
        "session_queue_limit": {
          "type": "integer",
          "default": 100,
          "description": "Per-session queue capacity for chat/jobs mailbox execution."
        },
        "turn_timeout_seconds": {
          "type": "integer",
          "minimum": 0,
          "default": 1800,
          "description": "Overall backstop for chat turns and detached runs such as /btw. Explicit delegated job budgets and background tool deadlines remain in force. Zero uses the default. Applied at startup (restart required)."
        }
      }
    },
    "session": {
      "type": "object",
      "default": {},
      "description": "Session-key resolution settings.",
      "properties": {
        "dm_scope": {
          "type": "string",
          "default": "main",
          "enum": [
            "main",
            "per_user"
          ],
          "description": "DM session scope: shared main session or per-user session keys."
        }
      }
    },
    "groups": {
      "type": "object",
      "default": {},
      "description": "Group-chat behavior settings.",
      "properties": {
        "default_mode": {
          "type": "string",
          "default": "standby",
          "enum": [
            "active",
            "standby"
          ],
          "description": "Default group mode for new groups."
        }
      }
    },
    "tts": {
      "type": "object",
      "default": {},
      "description": "Text-to-speech provider settings.",
      "properties": {
        "provider": {
          "type": "string",
          "default": "openai",
          "enum": [
            "openai",
            "edge"
          ],
          "description": "Default TTS provider."
        },
        "default_voice": {
          "type": "string",
          "default": "",
          "description": "Provider-specific default TTS voice."
        }
      }
    },
    "memory": {
      "type": "object",
      "default": {},
      "description": "Semantic memory and embeddings settings.",
      "properties": {
        "enabled": {
          "type": "boolean",
          "default": false,
          "description": "Enable semantic memory index and tools."
        },
        "mcp": {
          "type": "object",
          "default": {},
          "description": "Optional MCP server for memory operations.",
          "properties": {
            "enabled": {"type": "boolean", "default": false, "description": "Enable the MCP listener."},
            "token": {"type": "string", "default": "", "description": "Bearer token, required when MCP is enabled."},
            "host": {"type": "string", "default": "127.0.0.1", "description": "MCP listener bind host."},
            "port": {"type": "integer", "default": 9233, "description": "MCP listener port."},
            "endpoint": {"type": "string", "default": "/mcp", "description": "MCP HTTP endpoint path."},
            "allow_writes": {"type": "boolean", "default": false, "description": "Permit the memory_capture tool to write notes."}
          }
        },
        "mode": {
          "type": "string",
          "default": "eager",
          "enum": ["", "eager", "retrieval_first", "startup_recent"],
          "description": "Memory prompt mode. eager: inline MEMORY.md + today's and yesterday's daily notes (current default). retrieval_first: inline MEMORY.md only; daily notes are reachable via memory_search/memory_get. startup_recent: inline MEMORY.md + today's daily note only."
        },
        "backend": {
          "type": "string",
          "default": "builtin",
          "enum": ["", "builtin", "qmd", "auto"],
          "description": "Memory search backend. builtin uses ok-gobot SQLite/FTS search. qmd and auto try QMD first and fall back to builtin when QMD is missing or unhealthy."
        },
        "embeddings_base_url": {
          "type": "string",
          "default": "https://api.openai.com/v1",
          "description": "Base URL for embeddings API."
        },
        "embeddings_api_key": {
          "type": "string",
          "default": "",
          "description": "Embeddings API key. Empty reuses ai.api_key."
        },
        "embeddings_model": {
          "type": "string",
          "default": "text-embedding-3-small",
          "description": "Embeddings model identifier."
        },
        "extra_paths": {
          "type": "array",
          "default": [],
          "description": "Named markdown roots indexed alongside the workspace memory (Obsidian vaults, shared-memory exports). Sources surface as 'extra:<name>/...' in memory_search and memory_get; missing/unmounted paths are reported in 'memory status' without crashing the bot.",
          "items": {
            "type": "object",
            "default": {},
            "description": "One additional markdown collection to index.",
            "properties": {
              "name": {
                "type": "string",
                "default": "",
                "description": "Collection identifier; must match [a-z0-9][a-z0-9_-]* and be unique."
              },
              "path": {
                "type": "string",
                "default": "",
                "description": "Absolute or '~/'-prefixed path to the markdown root. NFS/shared mounts supported."
              },
              "patterns": {
                "type": "array",
                "default": [],
                "description": "Glob patterns (relative to path). Defaults to ['**/*.md'] when empty.",
                "items": {
                  "type": "string",
                  "default": "",
                  "description": "Glob pattern; '**' matches any number of path segments."
                }
              },
              "read_only": {
                "type": "boolean",
                "default": true,
                "description": "Reserved for future write enablement; this issue never performs automatic writes."
              },
              "scope": {
                "type": "string",
                "default": "",
                "description": "Optional human-readable scope label, e.g. 'obsidian' or 'homelab'."
              }
            }
          }
        },
        "qmd": {
          "type": "object",
          "default": {},
          "description": "Optional QMD sidecar configuration. ok-gobot does not install QMD or download models automatically.",
          "properties": {
            "binary_path": {
              "type": "string",
              "default": "qmd",
              "description": "Path to the QMD CLI binary."
            },
            "index": {
              "type": "string",
              "default": "index",
              "description": "QMD index name passed to the CLI."
            },
            "index_path": {
              "type": "string",
              "default": "",
              "description": "Optional explicit QMD SQLite index path; maps to INDEX_PATH for QMD commands."
            },
            "search_mode": {
              "type": "string",
              "default": "search",
              "enum": ["", "search", "vsearch", "query"],
              "description": "QMD search mode. search is the model-safe default; vsearch/query may use local model-backed QMD features."
            },
            "timeout": {
              "type": "string",
              "default": "10s",
              "description": "Per-command QMD timeout."
            },
            "fallback_cooldown": {
              "type": "string",
              "default": "1m",
              "description": "How long QMD failures suppress retries before the built-in fallback tries QMD again."
            },
            "collections": {
              "type": "object",
              "default": {},
              "description": "Pre-existing QMD collection names mapped to ok-gobot memory roles.",
              "properties": {
                "workspace": {
                  "type": "string",
                  "default": "",
                  "description": "QMD collection rooted at the soul/workspace directory."
                },
                "daily_notes": {
                  "type": "string",
                  "default": "",
                  "description": "QMD collection rooted at soul/memory."
                },
                "session_transcripts": {
                  "type": "string",
                  "default": "",
                  "description": "QMD collection for exported session transcripts."
                },
                "extra_paths": {
                  "type": "array",
                  "default": [],
                  "description": "Additional pre-existing QMD collection names.",
                  "items": {
                    "type": "string",
                    "default": "",
                    "description": "QMD collection name."
                  }
                }
              }
            }
          }
        },
        "active": {
          "type": "object",
          "default": {},
          "description": "Pre-reply Active Memory recall (DM only). Bounded blocking step before the main model response.",
          "properties": {
            "enabled": {
              "type": "boolean",
              "default": false,
              "description": "Opt-in. Per-session toggle: /active_memory on|off|status."
            },
            "timeout_ms": {
              "type": "integer",
              "default": 1500,
              "description": "Max recall latency before falling through with no injection."
            },
            "max_snippets": {
              "type": "integer",
              "default": 5,
              "description": "Maximum recall snippets injected per turn."
            },
            "max_chars": {
              "type": "integer",
              "default": 2000,
              "description": "Maximum total characters of injected memory."
            },
            "history_turns": {
              "type": "integer",
              "default": 3,
              "description": "Recent user/assistant turns blended into the recall query."
            }
          }
        }
      }
    },
    "agents": {
      "type": "array",
      "default": [],
      "description": "Optional multi-agent profile definitions.",
      "items": {
        "type": "object",
        "default": {},
        "description": "Single agent profile.",
        "properties": {
          "name": {
            "type": "string",
            "default": "",
            "description": "Name of the configured agent profile."
          },
          "soul_path": {
            "type": "string",
            "default": "",
            "description": "Directory containing this agent's personality files."
          },
          "model": {
            "type": "string",
            "default": "",
            "description": "Optional model override for this agent."
          },
          "allowed_tools": {
            "type": "array",
            "default": [],
            "description": "Tool allowlist for this agent. Empty means all tools.",
            "items": {
              "type": "string",
              "default": "",
              "description": "Tool name."
            }
          },
          "capabilities": {
            "type": "object",
            "default": {},
            "description": "Optional fine-grained capability policy. Empty/absent = fully permissive.",
            "properties": {
              "shell": {
                "type": "boolean",
                "default": true,
                "description": "Allow shell execution tools (local, ssh)."
              },
              "network": {
                "type": "boolean",
                "default": true,
                "description": "Allow network tools (web_fetch, search, browser)."
              },
              "network_allowlist": {
                "type": "array",
                "default": [],
                "description": "Allowed public hostnames when network is true. Supports exact ('github.com') and wildcard subdomain ('*.github.com') matching. Empty = all public hosts allowed, but loopback, private, and link-local targets remain blocked unless allow_internal_networks is true. When non-empty, search and browser_task are denied because they cannot guarantee results stay within the allowlist.",
                "items": {
                  "type": "string",
                  "default": "",
                  "description": "Hostname or wildcard pattern (e.g. '*.github.com')."
                }
              },
              "allow_internal_networks": {
                "type": "boolean",
                "default": false,
                "description": "Allow requests to loopback, private, and link-local IP addresses. When false (default), such requests are blocked to prevent SSRF."
              },
              "cron": {
                "type": "boolean",
                "default": true,
                "description": "Allow cron scheduling."
              },
              "memory_write": {
                "type": "boolean",
                "default": true,
                "description": "Allow memory write tools."
              },
              "spawn": {
                "type": "boolean",
                "default": true,
                "description": "Allow sub-agent/job spawning (browser_task)."
              },
              "filesystem_roots": {
                "type": "array",
                "default": [],
                "description": "Allowed absolute filesystem paths. Empty = no restriction.",
                "items": {
                  "type": "string",
                  "default": "",
                  "description": "Absolute directory path."
                }
              },
              "file_write_scope": {
                "type": "string",
                "default": "full",
                "enum": ["full", "read_only"],
                "description": "File write scope: full allows read/write, read_only blocks writes."
              }
            }
          }
        }
      }
    },
    "model_aliases": {
      "type": "object",
      "default": {},
      "description": "Optional model alias overrides. Empty uses built-in aliases.",
      "additionalProperties": {
        "type": "string",
        "default": "",
        "description": "Model identifier for the alias key."
      }
    },
    "storage_path": {
      "type": "string",
      "default": "~/.ok-gobot/ok-gobot.db",
      "description": "SQLite database file path."
    },
    "log_level": {
      "type": "string",
      "default": "info",
      "enum": [
        "debug",
        "info",
        "warn",
        "error"
      ],
      "description": "Minimum log severity to emit."
    },
    "soul_path": {
      "type": "string",
      "default": "~/ok-gobot-soul",
      "description": "Default personality directory (deprecated; prefer agents[*].soul_path)."
    },
    "tessera": {
      "type": "object",
      "default": {},
      "description": "Optional provider-independent trusted Tessera connector.",
      "properties": {
        "endpoint": {
          "type": "string",
          "default": "",
          "description": "Numeric loopback endpoint of the fixed trusted connector tunnel."
        },
        "token_file": {
          "type": "string",
          "default": "",
          "description": "Credential file path; read at transport and never persisted in intent payloads."
        },
        "connector_id": {
          "type": "string",
          "default": "",
          "description": "Pinned server connector identity."
        },
        "instance_id": {
          "type": "string",
          "default": "",
          "description": "Pinned source instance identity."
        },
        "account_id": {
          "type": "string",
          "default": "",
          "description": "Pinned Telegram bot account identity."
        },
        "actor_id": {
          "type": "string",
          "default": "",
          "description": "Pinned canonical actor identity."
        },
        "sender_id": {
          "type": "string",
          "default": "",
          "description": "Allowed sender ID as a canonical numeric string."
        },
        "enabled": {
          "type": "boolean",
          "default": false,
          "description": "Enable deterministic Tessera connector commands and tools."
        },
        "poll_seconds": {
          "type": "integer",
          "default": 0,
          "description": "Attention polling interval; zero disables automatic polling."
        },
        "workspace": {
          "type": "object",
          "default": {},
          "description": "Exact canonical workspace identity.",
          "properties": {
            "brain_id": {
              "type": "string",
              "default": "",
              "description": "Canonical brain UUID."
            },
            "root": {
              "type": "string",
              "default": "",
              "description": "Server brain root."
            },
            "records_dir": {
              "type": "string",
              "default": "",
              "description": "Managed records directory."
            },
            "managed": {
              "type": "boolean",
              "default": false,
              "description": "Pinned managed workspace state."
            }
          }
        },
        "routes": {
          "type": "array",
          "default": [],
          "description": "Allowed Telegram chat/topic routes.",
          "items": {
            "type": "object",
            "default": {},
            "description": "One immutable delivery route.",
            "properties": {
              "chat_id": {
                "type": "string",
                "default": "",
                "description": "Canonical nonzero signed chat ID."
              },
              "topic_id": {
                "type": "string",
                "default": "",
                "description": "Canonical positive topic ID, or null for a non-topic chat.",
                "nullable": true
              }
            }
          }
        }
      }
    },
    "t3_pager": {
      "type": "object",
      "default": {},
      "description": "T3 pager: blocking questions of watched T3 threads reach the owner's Telegram chat with answer buttons; agents page milestones and artifacts over POST /t3pager/notify; a daily summary lists open questions, recent pages and model or limit problems. The bot only relays: answers go back into the asking thread and action buttons become messages there.",
      "properties": {
        "enabled": {
          "type": "boolean",
          "default": false,
          "description": "Enable the T3 pager."
        },
        "url": {
          "type": "string",
          "default": "",
          "description": "T3 server base URL; https is required unless the host is loopback, because the bearer token travels with every request."
        },
        "token_file": {
          "type": "string",
          "default": "",
          "description": "File with the T3 bearer token (one line); it needs orchestration read and dispatch access."
        },
        "chat_id": {
          "type": "integer",
          "default": 0,
          "description": "Telegram private chat that receives pages and owns the buttons."
        },
        "delay": {
          "type": "string",
          "default": "3m",
          "description": "Go duration a question waits before it is paged, so questions answered at the desk never reach the phone."
        },
        "threads": {
          "type": "array",
          "default": [],
          "description": "T3 thread IDs whose questions are always paged.",
          "items": {
            "type": "string",
            "default": "",
            "description": "Thread ID"
          }
        },
        "title_patterns": {
          "type": "array",
          "default": [],
          "description": "Regular expressions on thread titles; matching top-level threads are watched. Delegated and child threads match only through threads or a showstopper page.",
          "items": {
            "type": "string",
            "default": "",
            "description": "Regular expression"
          }
        },
        "showstopper_watch": {
          "type": "string",
          "default": "72h",
          "description": "Go duration a thread stays watched after it paged a showstopper."
        },
        "milestone_interval": {
          "type": "string",
          "default": "10m",
          "description": "Minimum gap between milestone or artifact pages of one thread; pages inside the gap are merged."
        },
        "max_per_hour": {
          "type": "integer",
          "default": 30,
          "description": "Cap on milestone and artifact pages per hour; questions and showstoppers are never capped, the excess appears in the daily summary."
        },
        "daily_summary": {
          "type": "string",
          "default": "",
          "description": "Local time (HH:MM) of the daily summary; empty disables it."
        },
        "timezone": {
          "type": "string",
          "default": "Asia/Jerusalem",
          "description": "IANA timezone of daily_summary."
        },
        "notify_listen": {
          "type": "string",
          "default": "",
          "description": "Listen address of POST /t3pager/notify; empty disables the endpoint. Must be loopback unless notify_tls_cert_file is set (remote agents use an SSH tunnel)."
        },
        "notify_token_file": {
          "type": "string",
          "default": "",
          "description": "File with the bearer token agents send to the page endpoint; required with notify_listen."
        },
        "notify_tls_cert_file": {
          "type": "string",
          "default": "",
          "description": "TLS certificate of the page endpoint; with notify_tls_key_file it allows a non-loopback notify_listen."
        },
        "notify_tls_key_file": {
          "type": "string",
          "default": "",
          "description": "TLS key of the page endpoint."
        },
        "watch_all_top_level": {
          "type": "boolean",
          "default": false,
          "description": "Page formal questions of every top-level thread, not only threads and title_patterns; delegated children still need threads or a showstopper page."
        },
        "watchdog": {
          "type": "boolean",
          "default": false,
          "description": "Stall watchdog: when a top-level thread's turn ends, classify its last assistant message; a prose request to the owner is paged, a promise of more work followed by an idle thread gets a nudge into the thread and, if it stays idle, a page."
        },
        "watchdog_model": {
          "type": "string",
          "default": "",
          "description": "Model that classifies turn endings on the bot's AI endpoint; empty uses ai.interaction_model, then ai.model. Without a model or API key a keyword fallback is used."
        },
        "stall_after": {
          "type": "string",
          "default": "15m",
          "description": "Go duration a thread that promised more work may stay idle (no run, background task or wait) before it is nudged, and again after a nudge before the owner is paged. At least 1m."
        },
        "watchdog_backfill": {
          "type": "string",
          "default": "2h",
          "description": "At startup, turn endings older than this are not checked."
        },
        "watchdog_only": {
          "type": "array",
          "default": [],
          "description": "Limits the watchdog to these thread IDs (a test setup); empty follows every eligible top-level thread.",
          "items": {
            "type": "string",
            "default": "",
            "description": "Thread ID"
          }
        },
        "watchdog_max_per_day": {
          "type": "integer",
          "default": 6,
          "description": "Cap on watchdog ask and stall pages per 24 hours (and never more than one per thread per hour); the rest waits for the daily summary."
        },
        "watchdog_exclude": {
          "type": "array",
          "default": [],
          "description": "Thread IDs the watchdog never reads or nudges.",
          "items": {
            "type": "string",
            "default": "",
            "description": "Thread ID"
          }
        },
        "thread_link": {
          "type": "string",
          "default": "",
          "description": "Optional HTTPS thread link template for pending request cards and pages without an explicit link. {thread} is replaced by the escaped thread ID."
        }
      }
    },
    "gmail_triage": {
      "type": "object",
      "default": {},
      "description": "Gmail triage digest. Policy is enforced in code: read_only profiles never call a mutating Gmail command; assistant profiles label every thread and archive Bulk, and trash or send only after a Telegram button press.",
      "properties": {
        "enabled": {
          "type": "boolean",
          "default": false,
          "description": "Enable the gmail_triage tool, /triage and scheduled digests."
        },
        "gog_binary": {
          "type": "string",
          "default": "gog",
          "description": "gog CLI used for Gmail access (path or name on PATH)."
        },
        "skill": {
          "type": "string",
          "default": "gmail-triage",
          "description": "Installed skill whose SKILL.md body guides the classifier (taxonomy, tone, format)."
        },
        "profiles": {
          "type": "array",
          "default": [],
          "description": "Mailboxes to triage; one profile per Telegram chat.",
          "items": {
            "type": "object",
            "default": {},
            "description": "One mailbox profile.",
            "properties": {
              "name": {
                "type": "string",
                "default": "",
                "description": "Stable profile name; keys stored state."
              },
              "mode": {
                "type": "string",
                "default": "read_only",
                "enum": [
                  "read_only",
                  "assistant"
                ],
                "description": "read_only never changes the mailbox; assistant labels, archives Bulk, and trashes or sends only on a confirmed button."
              },
              "taxonomy": {
                "type": "string",
                "default": "owner",
                "enum": [
                  "owner",
                  "sales"
                ],
                "description": "owner: reply/action/waiting/meetings/fyi/bulk. sales: sales/urgent/needs_reply/ignore."
              },
              "language": {
                "type": "string",
                "default": "en",
                "enum": [
                  "en",
                  "ru"
                ],
                "description": "Language of the digest, buttons and reasons."
              },
              "account": {
                "type": "string",
                "default": "",
                "description": "gog account (mailbox address)."
              },
              "query": {
                "type": "string",
                "default": "in:inbox",
                "description": "Gmail search selecting mail to triage, e.g. in:inbox or label:name."
              },
              "chat_id": {
                "type": "integer",
                "default": 0,
                "description": "Telegram chat that receives the digest and owns its buttons."
              },
              "schedule": {
                "type": "array",
                "default": [
                  "08:30",
                  "13:30",
                  "19:00"
                ],
                "description": "Default local digest times (HH:MM). The gmail_triage tool can override them from chat.",
                "items": {
                  "type": "string",
                  "default": "",
                  "description": "HH:MM"
                }
              },
              "days": {
                "type": "string",
                "default": "",
                "description": "Default weekdays, e.g. sun-thu or mon,wed,fri; empty means every day."
              },
              "timezone": {
                "type": "string",
                "default": "Asia/Jerusalem",
                "description": "IANA timezone of the schedule."
              },
              "initial_lookback_days": {
                "type": "integer",
                "default": 2,
                "description": "Days the first run covers; later runs only see new mail."
              },
              "waiting_workdays": {
                "type": "integer",
                "default": 3,
                "description": "Sun-Thu workdays after the owner's last message before a thread counts as Waiting."
              },
              "label_prefix": {
                "type": "string",
                "default": "Triage",
                "description": "Gmail label prefix used by assistant profiles."
              },
              "max_threads": {
                "type": "integer",
                "default": 150,
                "description": "Maximum threads fetched per search."
              },
              "max_items": {
                "type": "integer",
                "default": 50,
                "description": "Maximum attention items per digest; the rest wait for the next one."
              }
            }
          }
        }
      }
    }
  }
}
```
<!-- CONFIG_CANONICAL:END -->

### 11.1 PRD Extensions

PRD adds rollout-specific configuration extensions to the canonical reference:

- `session.dm_scope`
- `runtime.session_queue_limit`

These keys remain part of the canonical schema above and must stay synchronized with PRD language.

### 11.2 Compatibility Notes

Legacy `runtime.mode` values (`hub`, `legacy`) are still accepted on load as
ignored compatibility aliases for older config files, but they are not canonical
keys and are intentionally excluded from the schema.

Legacy `openai.api_key` and `openai.model` are still accepted as migration aliases,
but they are not canonical keys and are intentionally excluded from the schema.
