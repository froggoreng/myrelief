# Project: Shah Alam Flood Relief Resource Ledger

> Stack: Go + PostgreSQL + Docker for clean concurrency (swap Go for Node/TypeScript if preferred).

## Core Objective
Build a concurrency-safe disaster relief inventory and dispatch backend for Shah Alam temporary relief centers (PPS). Volunteers claim specific supply needs with a time-bound hold so donations aren't duplicated across centers.

## Non-Negotiable Engineering Rules
1. **No raw overwrites for stock:** All supply movements must be tracked via an append-only ledger/state machine (`OPEN` -> `CLAIMED` -> `DELIVERED` or `EXPIRED`).
2. **Database-level concurrency:** Prevent double-claims using PostgreSQL row-level locking (`SELECT ... FOR UPDATE`) inside transactions. Never rely on application-level `if stock > 0` checks alone.
3. **Idempotency:** Delivery confirmations must require an `Idempotency-Key` header so retried requests from flaky mobile connections never double-count.
4. **Iterative discipline:** ONLY build what is requested in the current iteration. Do not scaffold frontend UI, auth, or future endpoints early.
5. **Environment:** Windows PowerShell, Docker Compose, PostgreSQL 16, Go (standard `net/http` + `pgx/v5`).

## Domain Entities
- `pps_centers`: Relief centers (e.g., Seksyen 7, Setia Alam, Bukit Raja, Kampung Melayu Subang).
- `supply_needs`: Requested items per center (item name, quantity_needed, quantity_claimed, quantity_delivered).
- `claims`: Time-bound volunteer holds (`id`, `need_id`, `volunteer_name`, `quantity`, `status`, `expires_at`).
- `ledger_events`: Immutable audit log of every state change.
- `idempotency_keys`: Stores processed keys and responses for safe retries.
