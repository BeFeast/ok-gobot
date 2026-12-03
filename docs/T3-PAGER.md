# T3 pager

The T3 pager makes the bot the outward channel of a T3 Code server. It never thinks for the
agents: it carries their questions and milestones to the owner's Telegram chat and carries the
owner's answers back.

## What it does

- **Questions.** The bot follows the T3 shell stream (`orchestration.subscribeShell` over the
  WebSocket RPC, orchestration protocol 2). Every `Chunk` is acknowledged (T3 stops a stream after
  eight unacknowledged chunks); `snapshot-required` makes the bot resubscribe. When a watched thread waits on a `user_input` runtime
  request (an `AskUserQuestion`) for longer than `delay`, the bot reads the questions from
  `GET /api/orchestration/threads/:id/bounded` and sends one card per question with a button per
  option. Multi-select questions get toggles and a «Готово» button; a text reply to a card is a
  free-form answer unless the question sets `allowCustomAnswer: false`. When every card is
  answered, the bot dispatches `runtime-request.respond` with answers keyed by question ID: an
  option's `value` (or its label), a list for multi-select. Only `not_resumable` requests are
  answered with a normal message in the thread. A card that fails to reach Telegram is retried;
  the request counts as paged once every card arrived.
- **Closed elsewhere.** A request answered in T3 before the delay is never paged. A paged request
  resolved in T3 has its cards edited to «Закрыт в T3» and loses its buttons.
- **User-only requests** (secrets, sign-in links) and other request kinds produce a notice without
  buttons: they are answered in T3 only.
- **Which threads.** Thread IDs in `threads`, top-level threads whose title matches
  `title_patterns`, and any thread that sent a showstopper page during the last
  `showstopper_watch`. Delegated and child threads are not watched otherwise.
- **Pages.** Agents send milestones, artifacts and showstoppers to the page endpoint. Showstoppers
  are sent at once and never capped. Milestones and artifacts of one thread closer than
  `milestone_interval` are merged into one message; beyond `max_per_hour` they are held for the
  daily summary. Pages may carry up to four action buttons: a press becomes a message in the
  page's thread («… pressed “Merge” …»); the agent there performs the action with its own rights.
- **Daily summary** at `daily_summary`: open questions (re-sent with their buttons), pages of the
  last 24 hours, and threads that hit usage limits or provider errors, grouped by model.

Only the owner (`chat_id`, private chat) can press buttons or answer.

## Paging from an agent

`scripts/t3-page` wraps the call: `t3-page milestone "PR #12 is green" --link URL --action Merge --action Later --key pr-12`. It reads `PAGER_URL`, `PAGER_TOKEN` and optionally `PAGER_SSH` (SSH host of the bot; `PAGER_URL` is then the bot's loopback address) from `~/.config/t3-pager/notify.env`, and the thread from `T3CODE_THREAD_ID`. The raw request:

```bash
curl -fsS -X POST "$PAGER_URL/t3pager/notify" \
  -H "Authorization: Bearer $PAGER_TOKEN" -H "Content-Type: application/json" \
  -d "$(jq -n --arg t "$T3CODE_THREAD_ID" '{thread_id: $t, level: "milestone",
        text: "PR #12 is green", link: "https://forge.example/pr/12",
        actions: ["Merge", "Later"], key: "pr-12-green"}')"
```

| Field | Meaning |
|---|---|
| `thread_id` | The agent's T3 thread (T3 exports it as `T3CODE_THREAD_ID`). |
| `level` | `showstopper`, `milestone` or `artifact`. |
| `text` | Message text (plain text; longer than 2500 characters is cut). The shown text is exactly what an action relays. |
| `link` | Optional URL shown under the text. |
| `actions` | Optional button labels (up to 4, 32 characters each). |
| `key` | Optional idempotency key: a repeated key for the same thread is not sent again. |

The response is `{"id": N, "status": "sent" | "queued" | "held" | "duplicate"}`.

## Security

- The T3 URL must be `https` unless it is loopback: the token can dispatch commands.
- The page endpoint listens on loopback unless `notify_tls_cert_file`/`notify_tls_key_file` are
  set. Agents on another host reach a loopback endpoint through SSH: `scripts/t3-page` forwards a
  Unix socket in a fresh private directory when `PAGER_SSH` names the bot host. Without
  `PAGER_SSH` it requires an https (or loopback) URL and never follows redirects or proxies.
- The endpoint requires `Authorization: Bearer <token>`; buttons and replies are accepted only
  from `chat_id` in its private chat.

## Configuration

See `t3_pager` in `config.example.yaml` and `docs/ARCHITECTURE.md`. The T3 token needs
orchestration read access and permission to dispatch commands. State lives in the bot database
(`t3pager_*` tables), so a restart neither loses nor repeats pages.
