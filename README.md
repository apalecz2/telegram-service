# telegram-service

Telegram messaging extracted from navi. It holds the bot token, sends messages,
and receives the bot's webhook. It is stateless, has its own `go.mod`, uses only
the standard library, and imports nothing from navi, so the folder can be moved.

## Run

```sh
cp .env.example .env    # every uncommented variable is required
docker compose up -d --build
```

This joins the `navi` network, which navi's own compose file creates.

Tests: `go test ./...`

## Endpoints

| Route | Auth | Purpose |
|---|---|---|
| `POST /messages` | `Authorization: Bearer $API_TOKEN` | Send a message |
| `POST /webhook/telegram` | Telegram's secret header, then the sender allowlist | Receive updates |
| `GET /healthz` | none | Liveness |
| `GET /metrics` | none | Prometheus counters for dropped updates |

Only `/webhook/telegram` needs to be reachable from the internet.

### Sending

```json
{
  "body": "Vitamins",
  "subject_id": "01ARZ3NDEKTSV4RRFFQ69G5FAV",
  "priority": 3,
  "actions": [
    {"id": "complete", "label": "Done"},
    {"id": "snooze", "label": "Snooze"},
    {"id": "skip", "label": "Skip"}
  ]
}
```

Only `body` is required. Buttons appear only when both `subject_id` (an occurrence
id) and `actions` are set. Priority 1 and 2 deliver silently.

`buttons` replaces `actions` with rows of buttons whose meaning only navi knows:
`"buttons": [[{"label": "Read", "data": "w1:t:..."}]]`. `data` is at most 64 bytes and
must not start with `n1:`, which marks this service's own buttons.

Returns `200 {"external_id": "<message id>"}`, or `{"error", "message"}` with `400`,
`401`, or `502` when Telegram failed. Each call makes one attempt; the caller retries.

## What it calls

**Button taps** use routes navi already has: `POST /api/occurrences/{id}/resolve`,
`POST /api/occurrences/{id}/snooze`, and `GET /api/today` for the device timezone.

**Taps on `buttons`** are POSTed to navi's `/internal/buttons` as `{"data": "..."}`, with
the same bearer token. navi answers `{"toast", "body", "buttons"}`: the toast is shown,
and a non-empty body replaces the message and its buttons.

**Chat messages** are POSTed to `MESSAGE_URL` (navi's `/internal/messages`) with the same bearer token:

```json
{
  "sender_id": "111",
  "text": "remind me to stretch",
  "transport": "telegram",
  "external_id": "<telegram update id>",
  "received_at": "2026-12-21T15:04:05Z"
}
```

The receiver must answer 2xx quickly (the timeout is 10 seconds) once the message is
stored, and deduplicate on `(transport, external_id)`. Any other answer makes
Telegram redeliver the update.

## Switching navi over

navi sends through this service instead of an adapter of its own. Deploy both together:

1. Move `TELEGRAM_BOT_TOKEN`, `TELEGRAM_WEBHOOK_SECRET` and `ALLOWED_SENDER_ID` from
   navi's `.env` to this one. Generate `API_TOKEN` and set the same value as
   `TELEGRAM_SERVICE_TOKEN` in navi's `.env`.
2. Start navi, then this service.
3. In the Cloudflare tunnel, route `/webhook/telegram` to
   `http://telegram-service:8000`, above the rule for navi. The public URL does not
   change, so `setWebhook` does not need to be called again.
