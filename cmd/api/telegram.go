package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgMessage struct {
	MessageID int64  `json:"message_id"`
	From      tgUser `json:"from"`
	Chat      tgChat `json:"chat"`
	Text      string `json:"text"`
}

type tgUser struct {
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

type tgChat struct {
	ID int64 `json:"id"`
}

type tgGetUpdatesResp struct {
	OK          bool       `json:"ok"`
	Result      []tgUpdate `json:"result"`
	Description string     `json:"description"`
}

type tgClient struct {
	token string
	http  *http.Client
}

func newTGClient(token string) *tgClient {
	return &tgClient{
		token: token,
		http:  &http.Client{Timeout: 35 * time.Second},
	}
}

func (tc *tgClient) apiURL(method string) string {
	return "https://api.telegram.org/bot" + tc.token + "/" + method
}

func (tc *tgClient) sendMessage(ctx context.Context, chatID int64, text string) error {
	body, _ := json.Marshal(map[string]any{
		"chat_id": chatID,
		"text":    text,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tc.apiURL("sendMessage"), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := tc.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("telegram sendMessage status %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

func (tc *tgClient) deleteWebhook(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tc.apiURL("deleteWebhook"), nil)
	if err != nil {
		return err
	}
	resp, err := tc.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("telegram deleteWebhook status %d", resp.StatusCode)
	}
	return nil
}

func (tc *tgClient) getUpdates(ctx context.Context, offset int64, timeoutSec int) ([]tgUpdate, error) {
	u := fmt.Sprintf("%s?offset=%d&timeout=%d", tc.apiURL("getUpdates"), offset, timeoutSec)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := tc.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var parsed tgGetUpdatesResp
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	if !parsed.OK {
		return nil, fmt.Errorf("telegram getUpdates error: %s", parsed.Description)
	}
	return parsed.Result, nil
}

func normalizeToken(s string) string {
	s = strings.ToLower(s)
	return strings.ReplaceAll(strings.ReplaceAll(s, " ", ""), "-", "")
}

type matchedNeed struct {
	CenterName string
	Need       need
}

func matchNeeds(centers []center, itemKW, centerKW string) []matchedNeed {
	ik := normalizeToken(itemKW)
	ck := normalizeToken(centerKW)
	var matches []matchedNeed
	for _, c := range centers {
		cn := normalizeToken(c.Name + " " + c.District + " " + c.Area)
		if ck != "" && !strings.Contains(cn, ck) {
			continue
		}
		for _, n := range c.Needs {
			in := normalizeToken(n.Item)
			if ik != "" && !strings.Contains(in, ik) {
				continue
			}
			matches = append(matches, matchedNeed{CenterName: c.Name, Need: n})
		}
	}
	return matches
}

func formatVolunteer(u tgUser) string {
	if s := strings.TrimSpace(u.Username); s != "" {
		return "@" + s
	}
	if s := strings.TrimSpace(u.FirstName); s != "" {
		return s
	}
	return "Neighbour"
}

func formatNeedsList(centers []center) string {
	var b strings.Builder
	b.WriteString("MyRelief — Open Shelter Requests:\n")
	for _, c := range centers {
		dist := c.District
		if dist == "" {
			dist = c.Area
		}
		fmt.Fprintf(&b, "\n%s (%s)\n", c.Name, dist)
		for _, n := range c.Needs {
			unit := n.UnitLabel
			if unit == "" {
				unit = "units"
			}
			fmt.Fprintf(&b, "  #%d %s — %d %s still needed\n", n.NeedID, n.Item, n.QuantityRemaining, unit)
		}
	}
	b.WriteString("\nHelp out: /claim <qty> <item> <shelter>\nReport hazard: /report <flood|landslide|water_cut|fire|tree> <location>")
	return b.String()
}

const tgHelpText = `MyRelief Community Bot

Commands:
/needs — see open shelter requests across Selangor
/claim <qty> <item> <shelter> — pledge items, gear, or shifts
  Example: /claim 10 water seksyen7
  Example: /claim 1 generator seksyen7
  Or by ID: /claim 10 2
/deliver <id> — confirm you dropped it off
  Example: /deliver 12
/report <type> <location> — drop a live community alert pin on the map
  Types: flood, landslide, water_cut, fire, tree
  Example: /report flood Jalan Sungai Rasau
  Example: /report tree Persiaran Bukit Raja
/help — show this guide`

func parseTelegramReportType(raw string) (string, string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "flood", "banjir":
		return "FLOOD", "Flooded Road", true
	case "landslide", "slope":
		return "LANDSLIDE", "Landslide Warning", true
	case "water_cut", "watercut", "water":
		return "WATER_CUT", "Water Disruption", true
	case "fire", "api":
		return "FIRE", "Fire Hazard", true
	case "tree", "fallen_tree", "pokok":
		return "FALLEN_TREE", "Fallen Tree", true
	default:
		return "", "", false
	}
}

func handleTelegramUpdate(ctx context.Context, pool *pgxpool.Pool, m *metrics, tc *tgClient, upd tgUpdate) {
	if upd.Message == nil {
		return
	}
	text := strings.TrimSpace(upd.Message.Text)
	if text == "" || !strings.HasPrefix(text, "/") {
		return
	}

	reply := func(msg string) {
		if err := tc.sendMessage(ctx, upd.Message.Chat.ID, msg); err != nil {
			slog.Error("telegram_reply_failed", "error", err)
		}
	}

	fields := strings.Fields(text)
	cmd := strings.ToLower(fields[0])
	if i := strings.IndexByte(cmd, '@'); i != -1 {
		cmd = cmd[:i]
	}

	idemKey := fmt.Sprintf("tg-update-%d", upd.UpdateID)

	switch cmd {
	case "/start", "/help":
		reply(tgHelpText)

	case "/needs":
		centers, err := listNeeds(ctx, pool)
		if err != nil {
			slog.Error("telegram_needs_failed", "error", err)
			reply("Could not load requests right now. Please try again.")
			return
		}
		reply(formatNeedsList(centers))

	case "/claim":
		if len(fields) < 3 {
			reply("Usage: /claim <qty> <item> <shelter>\nExample: /claim 10 water seksyen7\nOr: /claim 10 <id>")
			return
		}
		qty, err := strconv.Atoi(fields[1])
		if err != nil || qty <= 0 {
			reply("Quantity must be a positive number.\nExample: /claim 10 water seksyen7")
			return
		}

		centers, err := listNeeds(ctx, pool)
		if err != nil {
			slog.Error("telegram_claim_list_needs_failed", "error", err)
			reply("Could not load requests right now. Please try again.")
			return
		}

		var chosen *matchedNeed
		if len(fields) == 3 {
			if nid, err := strconv.ParseInt(fields[2], 10, 64); err == nil && nid > 0 {
				for _, c := range centers {
					for _, n := range c.Needs {
						if n.NeedID == nid {
							mn := matchedNeed{CenterName: c.Name, Need: n}
							chosen = &mn
						}
					}
				}
				if chosen == nil {
					reply(fmt.Sprintf("No request found with ID #%d. Send /needs to see open requests.", nid))
					return
				}
			}
		}

		if chosen == nil {
			var itemKW, centerKW string
			if len(fields) == 3 {
				itemKW = fields[2]
			} else {
				itemKW = fields[2]
				centerKW = strings.Join(fields[3:], " ")
			}
			matches := matchNeeds(centers, itemKW, centerKW)
			if len(matches) == 0 {
				reply(fmt.Sprintf("No matching request for %q %q.\nSend /needs to see available items.", itemKW, centerKW))
				return
			}
			if len(matches) > 1 {
				var b strings.Builder
				b.WriteString("Multiple matches found. Please be more specific or use the #ID:\n")
				for _, mn := range matches {
					fmt.Fprintf(&b, "- #%d %s @ %s (%d still needed)\n",
						mn.Need.NeedID, mn.Need.Item, mn.CenterName, mn.Need.QuantityRemaining)
				}
				fmt.Fprintf(&b, "Example: /claim %d %d", qty, matches[0].Need.NeedID)
				reply(b.String())
				return
			}
			chosen = &matches[0]
		}

		start := time.Now()
		volunteer := formatVolunteer(upd.Message.From)
		claim, remaining, replayed, err := createClaim(ctx, pool, claimRequest{
			NeedID:        chosen.Need.NeedID,
			VolunteerName: volunteer,
			Quantity:      qty,
		}, 7200, idemKey)
		if m != nil {
			m.observeClaimDuration(time.Since(start))
		}

		switch {
		case errors.Is(err, errNoNeed):
			reply(fmt.Sprintf("Request #%d not found.", chosen.Need.NeedID))
		case errors.Is(err, errInsufficient):
			if m != nil {
				m.claimsConflict.Add(1)
			}
			reply(fmt.Sprintf("Cannot pledge %d of %s at %s — only %d still needed.",
				qty, chosen.Need.Item, chosen.CenterName, remaining))
		case errors.Is(err, errIdemMismatch):
			reply("This message was already processed.")
		case err != nil:
			slog.Error("telegram_claim_failed", "error", err)
			reply("Could not save your pledge right now. Please try again.")
		default:
			if !replayed && m != nil {
				m.claimsCreated.Add(1)
			}
			reply(fmt.Sprintf(
				"You're on the way! (#%d)\n%d x %s -> %s\nHelper: %s\nArrive before: %s\n\nOnce dropped off, send:\n/deliver %d",
				claim.ID, claim.Quantity, chosen.Need.Item, chosen.CenterName,
				claim.VolunteerName, claim.ExpiresAt.Local().Format("15:04"), claim.ID,
			))
		}

	case "/deliver":
		if len(fields) != 2 {
			reply("Usage: /deliver <id>\nExample: /deliver 12")
			return
		}
		claimID, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || claimID <= 0 {
			reply("Please provide a valid drop ID.\nExample: /deliver 12")
			return
		}

		res, currentStatus, replayed, err := deliverClaim(ctx, pool, claimID, idemKey)
		switch {
		case errors.Is(err, errNoClaim):
			reply(fmt.Sprintf("Drop #%d not found.", claimID))
		case errors.Is(err, errClaimNotClaimed):
			reply(fmt.Sprintf("Drop #%d is already closed (%s).", claimID, strings.ToLower(currentStatus)))
		case errors.Is(err, errIdemMismatch):
			reply("This message was already processed.")
		case err != nil:
			slog.Error("telegram_deliver_failed", "error", err)
			reply("Could not confirm drop-off right now. Please try again.")
		default:
			if m != nil {
				if replayed {
					m.deliveriesReplay.Add(1)
				} else {
					m.deliveriesOK.Add(1)
				}
			}
			var cr claimResponse
			_ = json.Unmarshal(res.Body, &cr)
			reply(fmt.Sprintf("Thank you! Drop #%d (%d units) is marked Dropped Off ✓", cr.ID, cr.Quantity))
		}

	case "/report":
		if len(fields) < 3 {
			reply("Usage: /report <flood|landslide|water_cut|fire|tree> <location>\nExample: /report flood Jalan Sungai Rasau")
			return
		}
		alertType, prefix, ok := parseTelegramReportType(fields[1])
		if !ok {
			reply("Choose one of: flood, landslide, water_cut, fire, tree\nExample: /report flood Jalan Sungai Rasau")
			return
		}
		location := strings.TrimSpace(strings.Join(fields[2:], " "))
		title := fmt.Sprintf("%s: %s", prefix, location)
		reporter := formatVolunteer(upd.Message.From)

		alert, _, err := createCommunityAlert(ctx, pool, createAlertRequest{
			AlertType:   alertType,
			Title:       title,
			Description: "Shared by a neighbour on Telegram.",
			ReportedBy:  reporter,
		}, idemKey)
		if err != nil {
			slog.Error("telegram_report_failed", "error", err)
			reply("Could not post alert right now. Please try again.")
			return
		}
		reply(fmt.Sprintf("Pinned on the live MyRelief map! (#%d)\n%s (%s)\nNeighbours nearby can confirm or mark it cleared when safe.",
			alert.ID, alert.Title, alert.District))

	default:
		reply("Unknown command. Send /help to see all MyRelief commands.")
	}
}

func runTelegramPolling(ctx context.Context, pool *pgxpool.Pool, m *metrics, tc *tgClient) {
	delCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	if err := tc.deleteWebhook(delCtx); err != nil {
		slog.Warn("telegram_delete_webhook_failed", "error", err)
	}
	cancel()

	slog.Info("telegram_polling_started", "timeout_sec", 25)
	var offset int64
	for {
		select {
		case <-ctx.Done():
			slog.Info("telegram_polling_stopped")
			return
		default:
		}

		updates, err := tc.getUpdates(ctx, offset, 25)
		if err != nil {
			if ctx.Err() != nil {
				slog.Info("telegram_polling_stopped")
				return
			}
			slog.Error("telegram_get_updates_failed", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}

		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			handleTelegramUpdate(ctx, pool, m, tc, upd)
		}
	}
}
