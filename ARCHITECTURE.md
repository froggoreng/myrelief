# Architecture: Shah Alam Flood Relief Resource Ledger

## 1. Problem Statement
During monsoon flooding in Shah Alam, temporary relief centers (PPS — *Pusat Pemindahan Sementara*) such as Seksyen 7, Kampung Melayu Subang, and Bukit Raja publish urgent supply needs (baby milk formula, drinking water, dry blankets, power banks).

Without coordination, two failure modes happen simultaneously:
1. **Double-claims (oversupply):** Fifty volunteers see "40 power banks needed" at the same time and all buy 10, wasting scarce logistics capacity while other centers starve.
2. **Ghost claims & flaky mobile networks:** A volunteer claims supplies, then disappears (claim never arrives), or confirms delivery on a spotty 4G connection and retries the request multiple times, double-counting delivered stock.

This backend treats relief inventory as a **concurrency-safe state machine** backed by PostgreSQL transactions and an append-only audit ledger.

---

## 2. Concurrency Control: `SELECT ... FOR UPDATE` vs. App-Level Checks
An application-level check (`if remaining >= quantity`) is vulnerable to a classic TOCTOU (Time-of-Check to Time-of-Use) race condition: two concurrent requests both read `remaining = 40`, both pass the check, and both insert claims—oversubscribing the need.

Instead, `POST /claims` executes inside a single PostgreSQL transaction:
1. Locks the target `supply_needs` row with `SELECT quantity_needed, quantity_claimed, quantity_delivered FROM supply_needs WHERE id = $1 FOR UPDATE`.
2. Concurrent transactions targeting the same `need_id` block at the row lock until the active transaction commits or rolls back.
3. Computes `remaining := quantity_needed - quantity_claimed - quantity_delivered`. If `remaining < quantity`, rolls back and returns `409 Conflict`.
4. Inserts into `claims`, increments `supply_needs.quantity_claimed`, appends a `CLAIMED` row to `ledger_events`, and commits.

As a second line of defense, `supply_needs` enforces a database-level `CHECK (quantity_claimed + quantity_delivered <= quantity_needed)` constraint.

Verified under a 50-goroutine simultaneous burst (`cmd/hammer`), exactly 4 requests (`10` units each) succeed (`201 Created`) and 46 are rejected (`409 Conflict`).

---

## 3. Idempotent Delivery: `Idempotency-Key` + Advisory Locks
Volunteers confirming delivery at a relief center often have unstable mobile connections and may tap "Confirm Delivery" multiple times or have their HTTP client retry.

`POST /claims/{id}/deliver` requires an `Idempotency-Key` header and guarantees **at-most-once state mutation**:
1. Inside the transaction, it acquires a transaction-scoped advisory lock on the key: `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`. This serializes concurrent duplicate requests carrying the same key so they never collide on a `UNIQUE` insert (`500` error).
2. Checks `idempotency_keys` for the key. If found (and the request hash matches), it immediately returns the stored `response_status` and `response_body` without touching `claims`, `supply_needs`, or `ledger_events`.
3. Otherwise, it locks `claims` (`FOR UPDATE`), verifies `status == 'CLAIMED'` (`409 Conflict` if already `DELIVERED` or `EXPIRED`), locks `supply_needs` (`FOR UPDATE`), transitions the claim to `DELIVERED`, moves `quantity` from `quantity_claimed` to `quantity_delivered`, appends a `DELIVERED` ledger event, saves the response in `idempotency_keys`, and commits.

---

## 4. Background Expiry Worker: `FOR UPDATE SKIP LOCKED`
Every claim carries an `expires_at` timestamp (default 7,200 seconds / 2 hours, configurable via `ttl_seconds`). If a volunteer fails to deliver before the hold expires, the stock must return to the pool automatically.

A background goroutine in `cmd/api` ticks every 2 seconds (shutting down cleanly on `SIGINT`/`SIGTERM`) and runs:
```sql
SELECT id, need_id, quantity
FROM claims
WHERE status = 'CLAIMED' AND expires_at <= NOW()
FOR UPDATE SKIP LOCKED
LIMIT 50
```
- `FOR UPDATE SKIP LOCKED` ensures that even if multiple API replicas run this worker concurrently, or if a volunteer is actively delivering a claim at the exact same millisecond, the worker skips locked rows instead of blocking or double-expiring.
- For each expired claim, it updates `claims.status = 'EXPIRED'`, decrements `supply_needs.quantity_claimed`, and appends an `EXPIRED` event to `ledger_events`.

---

## 5. Immutable Audit Log: Append-Only `ledger_events`
Stock totals on `supply_needs` are never overwritten arbitrarily. Every state transition (`NEED_OPENED`, `CLAIMED`, `DELIVERED`, `EXPIRED`) appends a row to `ledger_events`.

Immutability is enforced at the database layer via PostgreSQL triggers in `migrations/001_init.sql`:
- `BEFORE UPDATE OR DELETE ON ledger_events` -> raises `ledger_events is append-only`
- `BEFORE TRUNCATE ON ledger_events` -> raises `ledger_events is append-only`

---

## 6. Real-Time Push: Server-Sent Events (`GET /events`) vs. Polling
Polling every 2 seconds wastes HTTP requests when nothing changes and introduces up to 2 seconds of stale UI latency after a claim, delivery, or expiry.

Instead, `cmd/api/sse.go` runs a thread-safe in-memory SSE hub (`sync.RWMutex` + buffered per-client channels):
- Clients connect to `GET /events` (`text/event-stream`), flushed immediately via `http.Flusher`.
- A 15-second heartbeat comment (`: ping\n\n`) keeps connections alive through proxies and load balancers.
- Immediately after any PostgreSQL **commit** that mutates state (`POST /claims`, `POST /claims/{id}/deliver`, the expiry worker, and Telegram `/claim` or `/deliver`), the hub broadcasts `event: state_changed` using non-blocking sends so a slow browser tab never stalls a transaction or other clients.
- The dashboard (`web/index.html`) uses `new EventSource('/events')` and calls `refreshAll()` the instant `state_changed` arrives, with Pause/Resume and automatic browser reconnection.

---

## 7. Telegram Bot Integration: Dual Transport & Security
`cmd/api/telegram.go` reuses the exact same `listNeeds`, `createClaim`, and `deliverClaim` Go functions as the HTTP API—zero duplicated SQL, identical `SELECT ... FOR UPDATE` and idempotency guarantees.

- **Local Development (Long-Polling):** When `TELEGRAM_BOT_TOKEN` is set and `TELEGRAM_MODE` is not `webhook`, the server calls `deleteWebhook` once on startup and runs a `getUpdates` long-polling goroutine (`timeout=25s`) that shuts down cleanly on `SIGINT`/`SIGTERM`—no ngrok or public tunnel required.
- **Production (Webhook):** `POST /telegram/webhook` accepts Telegram updates directly. When `TELEGRAM_WEBHOOK_SECRET` is configured, it verifies the `X-Telegram-Bot-Api-Secret-Token` header using constant-time comparison (`crypto/subtle.ConstantTimeCompare`), returning `401 Unauthorized` on mismatch.
- **Retry Idempotency:** Every Telegram `/claim` and `/deliver` passes `tg-update-<update_id>` as its `idempotency_key` into the same transaction that mutates stock and `ledger_events`. If Telegram retries a webhook delivery or update, PostgreSQL replays the stored result without double-claiming or double-delivering.

