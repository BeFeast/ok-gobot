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
- **Incident questions.** For threads watched only because of a showstopper, T3 must mark
  the follow-up itself with `urgency: "deferrable"` or `paging: "silent"`. An explicit
  `paging: "page"` on that question overrides deferrable urgency. Unmarked questions still
  get cards. The filter applies even if the watch expires while delivery is pending.
  If an omitted answer is required, the pager sends one notice directing the owner to
  complete the request in T3. Explicitly watched threads keep all question cards.
- **Pages.** Agents send milestones, artifacts and showstoppers to the page endpoint. Showstoppers
  are sent at once and never capped. Milestones and artifacts of one thread closer than
  `milestone_interval` are merged into one message; beyond `max_per_hour` they are held for the
  daily summary. Pages may carry up to four action buttons. A press relays the choice and
  page ID to the originating thread. The agent there acts with its own permissions.
- **Manual page actions.** A compatible running turn gets a targeted steer. An idle thread
  gets one new turn. While native steering is unsafe or unavailable, the pager retains the
  choice in SQLite and checks again on its regular tick. It never requests an interrupt or
  restart. If another run starts during dispatch, the pager can promote its own queued message
  into that run. Retries reuse the same message ID. Only a confirmed refusal permits a new
  dispatch command ID. The original page and summary show the choice and status instead of
  repeating the instruction. A queued message or an RPC acknowledgement alone leaves the
  choice pending. Confirmation means T3 started the turn or acknowledged the steer, without
  implying that the requested work is complete.
- **Stall watchdog** (`watchdog: true`). Agents often end a turn with a request written as prose
  («Что от тебя: сыграй…») or with a promise of more work, and then nobody looks. For every
  top-level thread (not delegated children, scheduled `thread:` threads, settled or snoozed
  threads, or `watchdog_exclude`) whose turn ended, the bot waits `delay`, reads the assistant
  messages of that run from `GET /api/orchestration/threads/:id/bounded` and asks a cheap model
  (`watchdog_model`, on the bot's own AI endpoint; a keyword fallback without one) to classify
  the ending:
  - **ask**: only when the thread is blocked until the owner acts or decides. Conditional,
    optional or advisory text («если…», «можешь…», tips, status) is never paged, and without a
    model no ask is paged at all. One page «🙋 Нужен ты» with a one-line ask about what the
    owner decides or physically does in plain words, never the agent's mechanical step (no
    commands, labels or approval tokens). A decision gets its real options as buttons, a
    physical step «Готово»; a press is relayed into the thread and the agent acts on it.
  - **Noise budget**: at most one ask or stall page per thread per hour and
    `watchdog_max_per_day` overall; the rest is held for the daily summary.
    `watchdog_only` limits the watchdog to listed threads for a test setup. A text reply to the page goes into the thread. The
    same ask repeated in later runs, with no message from the owner in between, is not paged
    again.
  - **promise**: when the thread then stays idle for `stall_after` (no run, no pending
    background task or delegated agent, no tracked background wait, no wait on another thread),
    the bot nudges the thread itself with a message: continue; take the reversible recommended
    default or park what needs the owner; set a tracked wait for external events; name a
    physical step for the owner in one line. If the nudge starts no run, or the run it started
    ends idle with another promise, the owner gets one page «⏸ Стоит» with a «Пнуть ещё раз»
    button.
  - **self**: the agent asks the owner for something an agent can do itself (close or restart
    an app, click in a UI it can drive, merge, check a status): the thread is nudged at once
    («сделай сам»), not the owner. If it insists after the nudge, the ask is paged.
  - **stopped**: the agent stopped without a genuine blocker («на ночь больше ничего», «до
    утра», «жду CI» or a scheduled task, «ресурс занят») and nothing runs: the thread is nudged
    at once; a second such stop without an owner message pages «⏸ Стоит». A page that follows a
    nudge keeps the nudge chain, so later stops of the same chain are not nudged again until the
    owner writes. Genuine blockers are a
    physical action by the owner, sudo, spending, a product decision, a restart of T3 or the
    model proxy, a login or a secret: those are asks.
  - **done**: nothing.
  Each stop (thread + run) is handled once (`t3pager_stops`); at startup only stops younger than
  `watchdog_backfill` are checked. Ask and stall pages are never capped or merged.
- **All top-level questions** (`watch_all_top_level: true`): formal questions of every top-level
  thread are paged, not only `threads` and `title_patterns`.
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
| `text` | Message text (plain text; longer than 2500 characters is cut). Button replies identify this page by ID and omit its text. |
| `link` | Optional URL shown under the text. When omitted, the pager uses the configured thread link. |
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

Set `thread_link` to an HTTPS template such as
`https://app.t3.codes/threads/<environment-id>/{thread}` to add a link to pending request cards
(including user-only notices), watchdog pages, and external pages without an explicit URL.
Use the owner's environment ID and leave `{thread}` as the placeholder for the percent-encoded
thread ID. The empty default disables generated links. Generated URLs longer than 500 bytes
are omitted.
