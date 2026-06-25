# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

- `air` — run with hot-reload (config in `.air.toml`; builds to `tmp/main`)
- `go build -o deadline-notifier .` — build a release binary
- `GOOS=linux GOARCH=amd64 go build -o bits-deadline-linux .` — cross-compile for the Linux host
- No test suite exists.

## Runtime requirements

- `config.json` (gitignored) must exist alongside the binary with `{"telegram_bot_token": "..."}`. `loadConfig` `log.Fatal`s if it's missing or empty.
- `deadlines.json` is read fresh on every startup and `INSERT OR IGNORE`d into the `assignments` table — so editing an existing assignment's timestamp/weight in JSON has no effect on an existing row. To change a deadline, delete `deadlines.db` (you'll lose all user completion + notification state) or update the row in SQLite directly.
- The bot is a long-poll Telegram client, so the host just needs outbound HTTPS — no inbound webhook.

## Architecture

Single-file Go app (`main.go`) — one process with a Telegram update loop and a background notifier goroutine sharing a global `*sql.DB`.

**Storage** — pure-Go SQLite via `modernc.org/sqlite` (no CGO). Four tables in `deadlines.db`:
- `assignments` — keyed by `UNIQUE(subject, name)`; deadlines stored in UTC
- `users` — `chat_id` of everyone who ever `/start`ed
- `completed` — per-user done flags; `undo:` callbacks delete rows here
- `sent_notifications` — `(chat_id, assignment_id, notify_label)` idempotency key for the notifier; `notify_label` is one of `2d`/`1d`/`12h`/`6h`/`1h`/`30m`/`5m`/`overdue`

**Notifier** (`runNotifier`) — 30s ticker, fans out across all users × all not-yet-passed-by-more-than-1h assignments. For each assignment it checks `notifyBefore` thresholds (line 18) from largest to smallest; the first interval where `timeUntil <= interval` AND that label hasn't been sent yet fires. **Only marks the label as sent if `bot.Send` returned no error** — so a transient Telegram failure will retry on the next tick, but it also means a label may fire multiple times if `bot.Send` succeeds but the user blocked the bot (rare in practice).

**Telegram interaction** — uses long polling (`GetUpdatesChan`). Two entry points:
- Text commands (`/start`, `/upcoming`, `/all`, `/summary`, `/reset`, `/help`) — also matched against `/cmd@BotUsername` for group-chat use
- Inline keyboard callbacks with these prefixes: `done:<id>`, `undo:<id>`, `cmd:<name>` (re-dispatches to a handler), `reset:confirm`, `reset:cancel`

## Conventions to keep

- **MarkdownV2 escaping** — all outgoing messages use `ParseMode = "MarkdownV2"`. Any user-visible string interpolated into a message MUST go through `escapeMarkdown()` (line 285), including dates from `time.Format`. Forgetting this on a single field breaks the whole message.
- **Timezone split** — DB stores UTC; all user-facing dates are formatted in a hardcoded IST zone (`time.FixedZone("IST", 5*3600+30*60)`). Don't render `time.Time` without explicitly `.In(ist)`-ing it first.
- **Idempotency belongs to the table, not the code** — don't add in-memory "already sent" checks for notifications or completions; the `INSERT OR IGNORE` + primary-key pattern is the contract.
