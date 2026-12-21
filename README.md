# MyRelief — Community Emergency & Neighbourhood Help Platform

**MyRelief** is a consumer-first, *"Waze + Grab + Prevention"* community emergency platform for Malaysia. Built so anyone's family can check flood/hazard alerts, find safe rooftop parking & clean water tankers, or drop off needed supplies at nearby shelters in 10 seconds—backed by concurrency-safe PostgreSQL row locking, idempotent confirmations, real-time Server-Sent Events (`LISTEN/NOTIFY`), and a live Telegram bot.

> Non-technical walkthrough: **[USER_GUIDE.md](./USER_GUIDE.md)**  
> Concurrency, locking & system design: **[ARCHITECTURE.md](./ARCHITECTURE.md)**

---

## What Makes MyRelief Different
- **Before It Hits (Prevention):** Area weather readiness pulse (`All Clear`, `Heads Up`, `Act Now`), interactive **Family Ready-to-Go Checklist**, and map pins for **High-Ground Safe Parking**, **Free Water Tankers**, and **Charging Hubs**.
- **Waze-Style Neighbourhood Alerts:** Drop live hazard pins (`Flooded Road`, `Water Cut`, `Landslide`, `Fallen Tree`, `Fire`) from the web map or Telegram (`/report`), with **"Still happening (+1)"** extensions and **"Cleared ✓"** crowd verification.
- **Grab-Style Shelter Help:** Three intuitive tabs (**Drop Off Items**, **Lend Gear**, **Lend a Hand**) + **My Active Drops** with live ETA countdowns (`15 mins`, `1 hour`, `2 hours`, or `15 sec Quick Demo`) and one-tap **"Dropped off ✓"** confirmation.
- **Rock-Solid Engineering Under the Hood:**
  - `SELECT ... FOR UPDATE` row-level locking prevents duplicate pledges under 50-request bursts (`cmd/hammer`).
  - `Idempotency-Key` + `pg_advisory_xact_lock` prevents double-counting on spotty 4G retries (`cmd/verify3`).
  - Background expiry worker (`FOR UPDATE SKIP LOCKED`) automatically returns unfulfilled holds and clears stale alerts.
  - Append-only `ledger_events` enforced via PostgreSQL triggers + `LISTEN/NOTIFY` multi-replica SSE push + Prometheus `/metrics`.

---

## Quickstart A: Local Dev (Windows PowerShell — Postgres in Docker + Go Live Run)

```powershell
cd C:\Users\User\.gemini\antigravity\scratch\shah-alam-flood-relief

# 1. Start PostgreSQL 16 (host port 5434)
docker compose up -d db

# 2. Apply migrations (safe to run on fresh or existing DB)
Get-Content migrations\001_init.sql -Raw | docker exec -i relief_db psql -U relief -d relief -v ON_ERROR_STOP=1
Get-Content migrations\002_seed.sql -Raw | docker exec -i relief_db psql -U relief -d relief -v ON_ERROR_STOP=1
Get-Content migrations\003_myrelief_platform.sql -Raw | docker exec -i relief_db psql -U relief -d relief -v ON_ERROR_STOP=1

# 3. (Optional) Enable live Telegram Bot long-polling
$env:TELEGRAM_BOT_TOKEN = "<YOUR_BOT_TOKEN_FROM_BOTFATHER>"

# 4. Run MyRelief API & embedded web app
go run ./cmd/api
```

Open **http://localhost:8080** in your browser.

### Open on Your Phone Over Local Wi-Fi (PWA)
1. Find your Windows PC's Wi-Fi IPv4 address:
   ```powershell
   Get-NetIPAddress -AddressFamily IPv4 -InterfaceAlias "Wi-Fi" | Select-Object IPAddress
   ```
2. Allow inbound port `8080` in **PowerShell (Run as Administrator)** if your Wi-Fi profile is Public:
   ```powershell
   New-NetFirewallRule -DisplayName "MyRelief Local 8080" -Direction Inbound -LocalPort 8080 -Protocol TCP -Action Allow -Profile Any
   ```
3. Connect your phone to the **same Wi-Fi** and open `http://<YOUR_PC_IP>:8080`.
4. Tap **Share → Add to Home Screen** (iOS) or **Install App** (Android) to launch **MyRelief** as a standalone mobile app.
*(Or preview phone mode right on your laptop in Chrome/Edge via `F12` → `Ctrl + Shift + M` → **iPhone 14 Pro**.)*

---

## Quickstart B: Full Docker Compose (`db` + `api`)

Boot the entire stack (PostgreSQL 16 + multi-stage Go container) with a single command:

```powershell
cd C:\Users\User\.gemini\antigravity\scratch\shah-alam-flood-relief

# Optional: pass Telegram token from your shell
$env:TELEGRAM_BOT_TOKEN = "<YOUR_BOT_TOKEN_FROM_BOTFATHER>"

docker compose up --build
```

*(On a brand-new `relief_pgdata` volume, Postgres automatically initializes all `migrations/*.sql` scripts.)*

---

## Telegram Bot Commands
- `/needs` — see open shelter requests across Selangor (`Shah Alam`, `Klang`, `Hulu Langat`, `Gombak`)
- `/claim <qty> <item> <shelter>` — pledge items, gear, or volunteer shifts (e.g. `/claim 10 water seksyen7`)
- `/deliver <id>` — confirm drop-off (retry-safe)
- `/report <flood|landslide|water_cut|fire|tree> <location>` — drop a live community alert pin onto the map (e.g. `/report flood Jalan Sungai Rasau`)
- `/help` — show all commands

---

## API Overview
| Method & Path | Purpose |
| :--- | :--- |
| `GET /` | Embedded **MyRelief** mobile-native PWA + desktop split-screen app (`web/index.html`) |
| `GET /manifest.json` & `GET /icon.svg` | Embedded PWA web app manifest and custom coral/teal SVG brand icon |
| `GET /needs` & `POST /needs` | List multi-district shelters & categorized needs (`ITEMS`, `GEAR`, `VOLUNTEER`), or post a new help request |
| `GET /alerts` & `POST /alerts` | List active Waze-style alerts or drop a new 3-hour hazard pin |
| `POST /alerts/{id}/confirm` | *"Still happening (+1)"* — increments confirmations & extends expiry by 60 mins |
| `POST /alerts/{id}/clear` | *"Cleared ✓"* — marks alert cleared immediately |
| `GET /prevention` | Area weather risk statuses (`CALM`, `HEADS_UP`, `ACT_NOW`) & safe zones (rooftop parking, water tankers, charging hubs) |
| `POST /prevention/simulate` | Cycles an area's weather readiness level and broadcasts a live banner toast |
| `GET /claims` & `POST /claims` | List active drops or place a concurrency-safe time-bound hold |
| `POST /claims/{id}/deliver` | Idempotent drop-off confirmation (requires `Idempotency-Key`) |
| `POST /claims/{id}/cancel` | Voluntarily release an active hold back to the open list |
| `GET /ledger` | Latest 50 immutable audit events |
| `GET /events` | Real-time SSE stream (`state_changed` + friendly toast payloads) |
| `GET /health` & `GET /metrics` | DB health check & Prometheus metrics |
| `POST /telegram/webhook` | Production Telegram webhook (`X-Telegram-Bot-Api-Secret-Token` verified) |

---

## Stress & Verification Suites

```powershell
# Automated integration test suite
go test -v ./cmd/api

# 50-goroutine thundering-herd hammer test (requires fresh Dewan Bukit Raja -> Power banks)
go run ./cmd/hammer

# Idempotent retry + 3s auto-expiry verification
go run ./cmd/verify3
```
