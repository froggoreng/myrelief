# User Guide — Shah Alam Flood Relief Supply Board

This guide is for **volunteers and PPS coordinators** using the live dashboard or the Telegram bot. No technical background needed.

---

## How it works (3 steps)

1. **Pick a need & place a hold**
   - Open the dashboard at **http://localhost:8080** (or message the Telegram bot).
   - Choose a supply item that shows **still needed** under a relief centre (PPS).
   - Reserve the quantity you plan to bring and select how long you need to deliver it (default **2 hours**).
   - Your hold immediately locks those units so other volunteers won't buy the exact same thing twice.

2. **Deliver before the timer runs out**
   - Every active hold appears in **Volunteer holds** with a countdown bar that shifts from **green → orange → red**.
   - If you don't confirm delivery before the timer hits zero, the system automatically **releases** those units back into **Still needed** so someone else can help.

3. **Confirm delivery**
   - Once you hand over the items at the centre, click **Delivered** on the dashboard (or send `/deliver <id>` in Telegram).
   - **Weak internet?** It is safe to tap **Delivered** again—the system guarantees a delivery is never counted twice.

---

## Using the dashboard

| Section | What it shows |
| :--- | :--- |
| **Top cards** | Quick totals: **Still needed**, **On hold by volunteers**, **Delivered to centres**, and **Holds expiring soon** (next 15 minutes). |
| **Centre stock** | All open requests grouped by PPS centre. Green = delivered, orange = on hold, grey = still needed. Click **+ Hold** to reserve stock. |
| **Volunteer holds** | Active holds sorted by earliest expiry first, plus recently closed (Delivered / Released) holds. |
| **Activity log** | Permanent, read-only timeline of every request, hold, delivery, and expiry. |

### Top-bar controls
- **Live updates pill** — Changes from any volunteer or Telegram message appear automatically.
- **Pause / Play** — Freeze live updates while reading without losing data.
- **Refresh** — Pull the latest numbers manually.
- **`?` button** — Opens this quick guide inside the app.
- **Sun / Moon** — Switch between Light and Dark mode (remembered on your device).

---

## Using the Telegram bot

Open the bot in Telegram, tap **Start**, and send any of these commands:

| Command | What it does | Example |
| :--- | :--- | :--- |
| `/help` | Shows all commands and examples | `/help` |
| `/needs` | Lists every PPS centre, item ID, and remaining quantity | `/needs` |
| `/claim <qty> <item> <centre>` | Places a 2-hour hold using keywords | `/claim 10 water seksyen7` |
| `/claim <qty> <item_id>` | Places a 2-hour hold using the exact `#ID` from `/needs` | `/claim 10 2` |
| `/deliver <hold_id>` | Confirms delivery for that hold | `/deliver 12` |

> **Tip:** If a keyword matches more than one item (for example, water is needed at two centres), the bot will reply with the exact `#ID` options so you can pick the right one.

---

## Common questions

**Why is the `+ Hold` button disabled on an item?**
All requested units for that item are already either **delivered** or **on hold**. Check back later in case an active hold expires and is released.

**What if I tap `Delivered` twice on a slow phone connection?**
Nothing breaks—the first request updates the stock, and the retry safely returns the same confirmation without double-counting.

**Can someone edit or delete old entries in the Activity log?**
No. Every movement is recorded permanently for transparency during relief operations.
