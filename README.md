# deadline-notifier

A Telegram bot that reminds you about upcoming assignment deadlines. Single-file Go app, pure-Go SQLite (no CGO), long-polling client (no inbound webhook required).

## Setup

1. Create a bot via [@BotFather](https://t.me/BotFather) and grab the token.
2. Drop a `config.json` next to the binary:

   ```json
   {"telegram_bot_token": "123456:ABC..."}
   ```

3. Define your deadlines in `deadlines.json` (schema below).
4. Run.

## Run

```sh
go build -o deadline-notifier .
./deadline-notifier
```

Or with hot-reload during development (requires [air](https://github.com/air-verse/air)):

```sh
air
```

Cross-compile for a Linux host:

```sh
GOOS=linux GOARCH=amd64 go build -o deadline-notifier-linux .
```

## `deadlines.json` schema

```json
{
  "courses": [
    {
      "subject": "Algorithm Design",
      "assignments": [
        {
          "name": "Graded Quiz: Weeks 1 and 2",
          "timestamp": "2026-03-25T23:59:00+05:30",
          "weight": "6%"
        }
      ]
    }
  ]
}
```

`timestamp` is RFC3339 with timezone offset. `weight` is optional.

Note: the file is read on every startup and `INSERT OR IGNORE`-ed into SQLite, keyed on `(subject, name)`. Adding new assignments works. Editing or removing an existing one does **not** propagate — update the row in `deadlines.db` directly, or delete the DB (loses all per-user completion + notification state) and restart.

## Bot commands

- `/start` — register and show the next 5 days
- `/upcoming` — assignments due in the next 5 days
- `/all` — every assignment, grouped by subject with status icons
- `/summary` — counts: total / done / pending / missed
- `/reset` — clear your completion and notification history
- `/help`

Each assignment card has a "Mark as Done" button (with an "Undo" after).

## Notifications

Reminders fire at 2d, 1d, 12h, 6h, 1h, 30m, 5m before the deadline, plus one after it passes. The notifier ticks every 30 seconds; idempotency is per `(user, assignment, threshold)` in SQLite, so restarts and transient Telegram failures don't double-send (or lose) reminders.

## Storage

`deadlines.db` (SQLite via `modernc.org/sqlite`). Four tables: `assignments`, `users`, `completed`, `sent_notifications`. Deadlines stored in UTC; rendered to users in IST (`time.FixedZone("IST", 5*3600+30*60)` in `main.go` — change if you're elsewhere).
