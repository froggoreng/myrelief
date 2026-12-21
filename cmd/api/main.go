package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"reliefledger/web"
)

type claimRequest struct {
	NeedID        int64  `json:"need_id"`
	VolunteerName string `json:"volunteer_name"`
	Quantity      int    `json:"quantity"`
	TTLSeconds    *int   `json:"ttl_seconds"`
}

type claimResponse struct {
	ID            int64     `json:"id"`
	NeedID        int64     `json:"need_id"`
	VolunteerName string    `json:"volunteer_name"`
	Quantity      int       `json:"quantity"`
	Status        string    `json:"status"`
	ExpiresAt     time.Time `json:"expires_at"`
	CreatedAt     time.Time `json:"created_at"`
}

var (
	errInsufficient    = errors.New("insufficient")
	errNoNeed          = errors.New("no need")
	errNoClaim         = errors.New("no claim")
	errClaimNotClaimed = errors.New("claim not claimed")
	errIdemMismatch    = errors.New("idempotency key mismatch")
)

type deliveryResult struct {
	Status int
	Body   json.RawMessage
}

// deliverClaim marks a CLAIMED claim as DELIVERED inside a single transaction,
// guarded by an advisory lock on the Idempotency-Key and row locks on claims/supply_needs.
func deliverClaim(ctx context.Context, pool *pgxpool.Pool, claimID int64, idemKey string) (*deliveryResult, string, bool, error) {
	sum := sha256.Sum256([]byte(fmt.Sprintf("POST /claims/%d/deliver", claimID)))
	reqHash := hex.EncodeToString(sum[:])

	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, "", false, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, idemKey); err != nil {
		return nil, "", false, err
	}

	var storedHash string
	var storedStatus int
	var storedBody []byte
	err = tx.QueryRow(ctx,
		`SELECT request_hash, response_status, response_body
		 FROM idempotency_keys WHERE key = $1`, idemKey).
		Scan(&storedHash, &storedStatus, &storedBody)
	if err == nil {
		if storedHash != reqHash {
			return nil, "", true, errIdemMismatch
		}
		return &deliveryResult{Status: storedStatus, Body: storedBody}, "", true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, "", false, err
	}

	var needID int64
	var volunteer string
	var qty int
	var status string
	var expiresAt, createdAt time.Time
	err = tx.QueryRow(ctx,
		`SELECT need_id, volunteer_name, quantity, status, expires_at, created_at
		 FROM claims WHERE id = $1 FOR UPDATE`, claimID).
		Scan(&needID, &volunteer, &qty, &status, &expiresAt, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", false, errNoClaim
	}
	if err != nil {
		return nil, "", false, err
	}
	if status != "CLAIMED" {
		return nil, status, false, errClaimNotClaimed
	}

	var itemName, unitLabel, centerName string
	if err = tx.QueryRow(ctx,
		`SELECT n.item_name, COALESCE(n.unit_label, 'units'), c.name
		 FROM supply_needs n JOIN pps_centers c ON c.id = n.center_id
		 WHERE n.id = $1 FOR UPDATE OF n`, needID).Scan(&itemName, &unitLabel, &centerName); err != nil {
		return nil, "", false, err
	}

	if _, err = tx.Exec(ctx,
		`UPDATE claims SET status = 'DELIVERED', updated_at = NOW() WHERE id = $1`, claimID); err != nil {
		return nil, "", false, err
	}

	if _, err = tx.Exec(ctx,
		`UPDATE supply_needs
		 SET quantity_claimed = quantity_claimed - $1,
		     quantity_delivered = quantity_delivered + $1
		 WHERE id = $2`, qty, needID); err != nil {
		return nil, "", false, err
	}

	if _, err = tx.Exec(ctx,
		`INSERT INTO ledger_events (need_id, claim_id, event_type, quantity, actor, metadata)
		 VALUES ($1, $2, 'DELIVERED', $3, $4, jsonb_build_object('idempotency_key', $5::text))`,
		needID, claimID, qty, volunteer, idemKey); err != nil {
		return nil, "", false, err
	}

	respObj := claimResponse{
		ID:            claimID,
		NeedID:        needID,
		VolunteerName: volunteer,
		Quantity:      qty,
		Status:        "DELIVERED",
		ExpiresAt:     expiresAt,
		CreatedAt:     createdAt,
	}
	bodyBytes, err := json.Marshal(respObj)
	if err != nil {
		return nil, "", false, err
	}

	if _, err = tx.Exec(ctx,
		`INSERT INTO idempotency_keys (key, request_hash, response_status, response_body)
		 VALUES ($1, $2, $3, $4::jsonb)`,
		idemKey, reqHash, http.StatusOK, string(bodyBytes)); err != nil {
		return nil, "", false, err
	}

	toast := fmt.Sprintf("%s dropped off %d %s of %s at %s ✓", volunteer, qty, unitLabel, itemName, centerName)
	if _, err = tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, formatNotifyPayload(toast)); err != nil {
		return nil, "", false, err
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, "", false, err
	}
	return &deliveryResult{Status: http.StatusOK, Body: bodyBytes}, "", false, nil
}

type expiredClaim struct {
	id     int64
	needID int64
	qty    int
}

// cancelClaim voluntarily releases a CLAIMED hold back into remaining stock inside one transaction.
func cancelClaim(ctx context.Context, pool *pgxpool.Pool, claimID int64) (*claimResponse, string, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback(ctx)

	var needID int64
	var volunteer string
	var qty int
	var status string
	var expiresAt, createdAt time.Time
	err = tx.QueryRow(ctx,
		`SELECT need_id, volunteer_name, quantity, status, expires_at, created_at
		 FROM claims WHERE id = $1 FOR UPDATE`, claimID).
		Scan(&needID, &volunteer, &qty, &status, &expiresAt, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", errNoClaim
	}
	if err != nil {
		return nil, "", err
	}
	if status != "CLAIMED" {
		return nil, status, errClaimNotClaimed
	}

	var itemName, unitLabel, centerName string
	if err = tx.QueryRow(ctx,
		`SELECT n.item_name, COALESCE(n.unit_label, 'units'), c.name
		 FROM supply_needs n JOIN pps_centers c ON c.id = n.center_id
		 WHERE n.id = $1 FOR UPDATE OF n`, needID).Scan(&itemName, &unitLabel, &centerName); err != nil {
		return nil, "", err
	}

	if _, err = tx.Exec(ctx,
		`UPDATE claims SET status = 'CANCELLED', updated_at = NOW() WHERE id = $1`, claimID); err != nil {
		return nil, "", err
	}

	if _, err = tx.Exec(ctx,
		`UPDATE supply_needs SET quantity_claimed = quantity_claimed - $1 WHERE id = $2`, qty, needID); err != nil {
		return nil, "", err
	}

	if _, err = tx.Exec(ctx,
		`INSERT INTO ledger_events (need_id, claim_id, event_type, quantity, actor, metadata)
		 VALUES ($1, $2, 'CANCELLED', $3, $4, '{}'::jsonb)`,
		needID, claimID, qty, volunteer); err != nil {
		return nil, "", err
	}

	toast := fmt.Sprintf("%s released %d %s of %s back to %s", volunteer, qty, unitLabel, itemName, centerName)
	if _, err = tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, formatNotifyPayload(toast)); err != nil {
		return nil, "", err
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, "", err
	}
	return &claimResponse{
		ID:            claimID,
		NeedID:        needID,
		VolunteerName: volunteer,
		Quantity:      qty,
		Status:        "CANCELLED",
		ExpiresAt:     expiresAt,
		CreatedAt:     createdAt,
	}, "", nil
}

type createNeedRequest struct {
	CenterID       int64    `json:"center_id"`
	CenterName     string   `json:"center_name"`
	Area           string   `json:"area"`
	District       string   `json:"district"`
	Latitude       *float64 `json:"latitude"`
	Longitude      *float64 `json:"longitude"`
	Lat            *float64 `json:"lat"`
	Lng            *float64 `json:"lng"`
	Category       string   `json:"category"`
	UnitLabel      string   `json:"unit_label"`
	ItemName       string   `json:"item_name"`
	QuantityNeeded int      `json:"quantity_needed"`
	RequestedBy    string   `json:"requested_by"`
}

var errNoCenter = errors.New("no center")
var errDuplicateItem = errors.New("duplicate item")

func createNeed(ctx context.Context, pool *pgxpool.Pool, req createNeedRequest) (*need, int64, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback(ctx)

	centerID := req.CenterID
	var centerName string
	if centerID <= 0 {
		district := req.District
		if district == "" {
			district = req.Area
		}
		if district == "" {
			district = "Shah Alam"
		}
		area := req.Area
		if area == "" {
			area = district
		}
		lat, lng := req.Latitude, req.Longitude
		if lat == nil && req.Lat != nil {
			lat = req.Lat
		}
		if lng == nil && req.Lng != nil {
			lng = req.Lng
		}
		if lat == nil || lng == nil {
			_, dLat, dLng := inferDistrictAndCoords(req.CenterName+" "+area, district)
			lat, lng = &dLat, &dLng
		}
		err = tx.QueryRow(ctx,
			`INSERT INTO pps_centers (name, area, district, latitude, longitude)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (name) DO UPDATE SET area = pps_centers.area
			 RETURNING id, name`,
			req.CenterName, area, district, lat, lng).Scan(&centerID, &centerName)
		if err != nil {
			return nil, 0, err
		}
	} else {
		err = tx.QueryRow(ctx, `SELECT name FROM pps_centers WHERE id = $1`, centerID).Scan(&centerName)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, errNoCenter
		}
		if err != nil {
			return nil, 0, err
		}
	}

	cat := strings.ToUpper(strings.TrimSpace(req.Category))
	if cat == "" {
		cat = "ITEMS"
	}
	unit := strings.TrimSpace(req.UnitLabel)
	if unit == "" {
		switch cat {
		case "VOLUNTEER":
			unit = "people"
		default:
			unit = "units"
		}
	}

	var n need
	err = tx.QueryRow(ctx,
		`INSERT INTO supply_needs (center_id, item_name, quantity_needed, category, unit_label)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (center_id, item_name) DO NOTHING
		 RETURNING id, item_name, category, unit_label, quantity_needed, quantity_claimed, quantity_delivered`,
		centerID, req.ItemName, req.QuantityNeeded, cat, unit).
		Scan(&n.NeedID, &n.Item, &n.Category, &n.UnitLabel, &n.QuantityNeeded, &n.QuantityClaimed, &n.QuantityDelivered)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, errDuplicateItem
	}
	if err != nil {
		return nil, 0, err
	}
	n.QuantityRemaining = n.QuantityNeeded - n.QuantityClaimed - n.QuantityDelivered

	actor := strings.TrimSpace(req.RequestedBy)
	if actor == "" {
		actor = "coordinator"
	}
	if _, err = tx.Exec(ctx,
		`INSERT INTO ledger_events (need_id, event_type, quantity, actor, metadata)
		 VALUES ($1, 'NEED_OPENED', $2, $3, '{}'::jsonb)`,
		n.NeedID, n.QuantityNeeded, actor); err != nil {
		return nil, 0, err
	}

	toast := fmt.Sprintf("New help request at %s: %d %s of %s", centerName, n.QuantityNeeded, n.UnitLabel, n.Item)
	if _, err = tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, formatNotifyPayload(toast)); err != nil {
		return nil, 0, err
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, 0, err
	}
	return &n, centerID, nil
}

// expireClaimsBatch expires up to 50 claims whose expires_at has passed.
func expireClaimsBatch(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx,
		`SELECT id, need_id, quantity
		 FROM claims
		 WHERE status = 'CLAIMED' AND expires_at <= NOW()
		 FOR UPDATE SKIP LOCKED
		 LIMIT 50`)
	if err != nil {
		return 0, err
	}

	var batch []expiredClaim
	for rows.Next() {
		var ec expiredClaim
		if err := rows.Scan(&ec.id, &ec.needID, &ec.qty); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, ec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(batch) == 0 {
		return 0, nil
	}

	for _, ec := range batch {
		if _, err := tx.Exec(ctx,
			`UPDATE claims SET status = 'EXPIRED', updated_at = NOW() WHERE id = $1`, ec.id); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE supply_needs SET quantity_claimed = quantity_claimed - $1 WHERE id = $2`,
			ec.qty, ec.needID); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO ledger_events (need_id, claim_id, event_type, quantity, actor, metadata)
			 VALUES ($1, $2, 'EXPIRED', $3, 'expiry_worker', '{}'::jsonb)`,
			ec.needID, ec.id, ec.qty); err != nil {
			return 0, err
		}
	}

	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, 'state_changed')`, pgNotifyChannel); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(batch), nil
}

// pruneIdempotencyKeys deletes idempotency records older than maxAge so the table stays bounded.
func pruneIdempotencyKeys(ctx context.Context, pool *pgxpool.Pool, maxAge time.Duration) (int64, error) {
	tag, err := pool.Exec(ctx,
		`DELETE FROM idempotency_keys WHERE created_at < NOW() - make_interval(secs => $1)`,
		maxAge.Seconds())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// createClaim runs the whole claim inside one transaction, holding a row lock
// on the supply_needs row so concurrent claims are serialized by Postgres.
// When idemKey is non-empty (e.g. Telegram update deduplication), it also checks
// and records idempotency_keys inside the same transaction.
func createClaim(ctx context.Context, pool *pgxpool.Pool, req claimRequest, ttl int, idemKey string) (*claimResponse, int, bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	defer tx.Rollback(ctx)

	var reqHash string
	if idemKey != "" {
		sum := sha256.Sum256([]byte(fmt.Sprintf("CLAIM %d %s %d %d", req.NeedID, req.VolunteerName, req.Quantity, ttl)))
		reqHash = hex.EncodeToString(sum[:])

		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, idemKey); err != nil {
			return nil, 0, false, err
		}

		var storedHash string
		var storedStatus int
		var storedBody []byte
		err = tx.QueryRow(ctx,
			`SELECT request_hash, response_status, response_body
			 FROM idempotency_keys WHERE key = $1`, idemKey).
			Scan(&storedHash, &storedStatus, &storedBody)
		if err == nil {
			if storedHash != reqHash {
				return nil, 0, true, errIdemMismatch
			}
			var prev claimResponse
			if err := json.Unmarshal(storedBody, &prev); err != nil {
				return nil, 0, true, err
			}
			return &prev, 0, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, false, err
		}
	}

	var needed, claimed, delivered int
	var itemName, unitLabel, centerName string
	err = tx.QueryRow(ctx,
		`SELECT n.quantity_needed, n.quantity_claimed, n.quantity_delivered,
		        n.item_name, COALESCE(n.unit_label, 'units'), c.name
		 FROM supply_needs n
		 JOIN pps_centers c ON c.id = n.center_id
		 WHERE n.id = $1 FOR UPDATE OF n`, req.NeedID).
		Scan(&needed, &claimed, &delivered, &itemName, &unitLabel, &centerName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, false, errNoNeed
	}
	if err != nil {
		return nil, 0, false, err
	}

	remaining := needed - claimed - delivered
	if remaining < req.Quantity {
		return nil, remaining, false, errInsufficient
	}

	var c claimResponse
	err = tx.QueryRow(ctx,
		`INSERT INTO claims (need_id, volunteer_name, quantity, status, expires_at)
		 VALUES ($1, $2, $3, 'CLAIMED', NOW() + make_interval(secs => $4))
		 RETURNING id, need_id, volunteer_name, quantity, status, expires_at, created_at`,
		req.NeedID, req.VolunteerName, req.Quantity, float64(ttl)).
		Scan(&c.ID, &c.NeedID, &c.VolunteerName, &c.Quantity, &c.Status, &c.ExpiresAt, &c.CreatedAt)
	if err != nil {
		return nil, 0, false, err
	}

	if _, err = tx.Exec(ctx,
		`UPDATE supply_needs SET quantity_claimed = quantity_claimed + $1 WHERE id = $2`,
		req.Quantity, req.NeedID); err != nil {
		return nil, 0, false, err
	}

	if _, err = tx.Exec(ctx,
		`INSERT INTO ledger_events (need_id, claim_id, event_type, quantity, actor, metadata)
		 VALUES ($1, $2, 'CLAIMED', $3, $4, jsonb_build_object('ttl_seconds', $5::int))`,
		req.NeedID, c.ID, req.Quantity, req.VolunteerName, ttl); err != nil {
		return nil, 0, false, err
	}

	if idemKey != "" {
		bodyBytes, err := json.Marshal(c)
		if err != nil {
			return nil, 0, false, err
		}
		if _, err = tx.Exec(ctx,
			`INSERT INTO idempotency_keys (key, request_hash, response_status, response_body)
			 VALUES ($1, $2, $3, $4::jsonb)`,
			idemKey, reqHash, http.StatusCreated, string(bodyBytes)); err != nil {
			return nil, 0, false, err
		}
	}

	toast := fmt.Sprintf("%s is on the way with %d %s of %s to %s", req.VolunteerName, req.Quantity, unitLabel, itemName, centerName)
	if _, err = tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, formatNotifyPayload(toast)); err != nil {
		return nil, 0, false, err
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, 0, false, err
	}
	return &c, 0, false, nil
}

type need struct {
	NeedID            int64  `json:"need_id"`
	Item              string `json:"item"`
	Category          string `json:"category"`
	UnitLabel         string `json:"unit_label"`
	QuantityNeeded    int    `json:"quantity_needed"`
	QuantityClaimed   int    `json:"quantity_claimed"`
	QuantityDelivered int    `json:"quantity_delivered"`
	QuantityRemaining int    `json:"quantity_remaining"`
}

type center struct {
	ID           int64    `json:"id"`
	Name         string   `json:"name"`
	Area         string   `json:"area"`
	District     string   `json:"district"`
	Latitude     *float64 `json:"latitude,omitempty"`
	Longitude    *float64 `json:"longitude,omitempty"`
	EvacueeCount int      `json:"evacuee_count"`
	BedCapacity  int      `json:"bed_capacity"`
	IsOpen       bool     `json:"is_open"`
	Needs        []need   `json:"needs"`
}

type claimListItem struct {
	ID            int64     `json:"id"`
	NeedID        int64     `json:"need_id"`
	CenterName    string    `json:"center_name"`
	District      string    `json:"district"`
	Item          string    `json:"item"`
	Category      string    `json:"category"`
	UnitLabel     string    `json:"unit_label"`
	VolunteerName string    `json:"volunteer_name"`
	Quantity      int       `json:"quantity"`
	Status        string    `json:"status"`
	ExpiresAt     time.Time `json:"expires_at"`
	CreatedAt     time.Time `json:"created_at"`
}

type ledgerItem struct {
	ID         int64     `json:"id"`
	NeedID     int64     `json:"need_id"`
	ClaimID    *int64    `json:"claim_id"`
	CenterName string    `json:"center_name"`
	Item       string    `json:"item"`
	EventType  string    `json:"event_type"`
	Quantity   int       `json:"quantity"`
	Actor      *string   `json:"actor"`
	CreatedAt  time.Time `json:"created_at"`
}

func listNeeds(ctx context.Context, pool *pgxpool.Pool) ([]center, error) {
	rows, err := pool.Query(ctx, `
		SELECT c.id, c.name, c.area, c.district, c.latitude, c.longitude,
		       c.evacuee_count, c.bed_capacity, c.is_open,
		       n.id, n.item_name, n.category, n.unit_label,
		       n.quantity_needed, n.quantity_claimed, n.quantity_delivered
		FROM pps_centers c
		LEFT JOIN supply_needs n ON n.center_id = c.id
		ORDER BY c.id, n.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	centers := []center{}
	idx := map[int64]int{}
	for rows.Next() {
		var cid int64
		var cname, area, district string
		var lat, lng *float64
		var evacuees, capacity int
		var isOpen bool
		var nid *int64
		var item, category, unitLabel *string
		var needed, claimed, delivered *int
		if err := rows.Scan(&cid, &cname, &area, &district, &lat, &lng, &evacuees, &capacity, &isOpen,
			&nid, &item, &category, &unitLabel, &needed, &claimed, &delivered); err != nil {
			return nil, err
		}
		i, ok := idx[cid]
		if !ok {
			centers = append(centers, center{
				ID: cid, Name: cname, Area: area, District: district,
				Latitude: lat, Longitude: lng,
				EvacueeCount: evacuees, BedCapacity: capacity, IsOpen: isOpen,
				Needs: []need{},
			})
			i = len(centers) - 1
			idx[cid] = i
		}
		if nid != nil {
			cat := "ITEMS"
			if category != nil && *category != "" {
				cat = *category
			}
			unit := "units"
			if unitLabel != nil && *unitLabel != "" {
				unit = *unitLabel
			}
			centers[i].Needs = append(centers[i].Needs, need{
				NeedID: *nid, Item: *item, Category: cat, UnitLabel: unit,
				QuantityNeeded: *needed, QuantityClaimed: *claimed, QuantityDelivered: *delivered,
				QuantityRemaining: *needed - *claimed - *delivered,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return centers, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func newHandler(pool *pgxpool.Pool, hub *sseHub, m *metrics, logger *slog.Logger, tc *tgClient, tgWebhookSecret string) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /events", hub.serveHTTP)
	mux.HandleFunc("GET /metrics", m.handler(pool))

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := pool.Ping(c); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "db_unreachable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("POST /claims", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req claimRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		ttl := 7200
		if req.TTLSeconds != nil {
			ttl = *req.TTLSeconds
		}
		req.VolunteerName = strings.TrimSpace(req.VolunteerName)
		switch {
		case req.NeedID <= 0:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "need_id must be a positive integer"})
			return
		case req.VolunteerName == "":
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "volunteer_name must not be empty"})
			return
		case req.Quantity <= 0:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "quantity must be greater than 0"})
			return
		case ttl <= 0 || ttl > 30*24*3600:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ttl_seconds must be between 1 and 2592000"})
			return
		}

		start := time.Now()
		claim, remaining, replayed, err := createClaim(r.Context(), pool, req, ttl, "")
		m.observeClaimDuration(time.Since(start))

		switch {
		case errors.Is(err, errNoNeed):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "supply need not found"})
		case errors.Is(err, errInsufficient):
			m.claimsConflict.Add(1)
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":              "insufficient remaining quantity for this need",
				"quantity_requested": req.Quantity,
				"quantity_remaining": remaining,
			})
		case err != nil:
			logger.Error("claim_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		default:
			if !replayed {
				m.claimsCreated.Add(1)
			}
			writeJSON(w, http.StatusCreated, claim)
		}
	})

	mux.HandleFunc("POST /claims/{id}/deliver", func(w http.ResponseWriter, r *http.Request) {
		claimID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || claimID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid claim id"})
			return
		}
		idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if idemKey == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Idempotency-Key header is required"})
			return
		}

		res, currentStatus, replayed, err := deliverClaim(r.Context(), pool, claimID, idemKey)
		switch {
		case errors.Is(err, errIdemMismatch):
			writeJSON(w, http.StatusConflict, map[string]string{"error": "Idempotency-Key already used for a different request"})
		case errors.Is(err, errNoClaim):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "claim not found"})
		case errors.Is(err, errClaimNotClaimed):
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":  "claim cannot be delivered in its current status",
				"status": currentStatus,
			})
		case err != nil:
			logger.Error("deliver_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		default:
			if replayed {
				m.deliveriesReplay.Add(1)
			} else {
				m.deliveriesOK.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(res.Status)
			w.Write(res.Body)
		}
	})

	mux.HandleFunc("POST /claims/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		claimID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || claimID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid hold id"})
			return
		}
		claim, currentStatus, err := cancelClaim(r.Context(), pool, claimID)
		switch {
		case errors.Is(err, errNoClaim):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "hold not found"})
		case errors.Is(err, errClaimNotClaimed):
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":  "this hold has already closed",
				"status": currentStatus,
			})
		case err != nil:
			logger.Error("cancel_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		default:
			m.claimsCancelled.Add(1)
			writeJSON(w, http.StatusOK, claim)
		}
	})

	mux.HandleFunc("POST /needs", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req createNeedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		req.CenterName = strings.TrimSpace(req.CenterName)
		req.Area = strings.TrimSpace(req.Area)
		req.District = strings.TrimSpace(req.District)
		req.Category = strings.ToUpper(strings.TrimSpace(req.Category))
		req.UnitLabel = strings.TrimSpace(req.UnitLabel)
		req.ItemName = strings.TrimSpace(req.ItemName)

		if req.Category == "" {
			req.Category = "ITEMS"
		}
		switch {
		case req.CenterID <= 0 && req.CenterName == "":
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "please choose a shelter or enter a new shelter name"})
			return
		case req.Category != "ITEMS" && req.Category != "GEAR" && req.Category != "VOLUNTEER":
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "category must be ITEMS, GEAR, or VOLUNTEER"})
			return
		case req.ItemName == "":
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "please enter what is needed"})
			return
		case req.QuantityNeeded <= 0:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "quantity needed must be at least 1"})
			return
		}

		created, centerID, err := createNeed(r.Context(), pool, req)
		switch {
		case errors.Is(err, errNoCenter):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "centre not found"})
		case errors.Is(err, errDuplicateItem):
			writeJSON(w, http.StatusConflict, map[string]string{"error": "that item is already listed at this centre"})
		case err != nil:
			logger.Error("create_need_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		default:
			writeJSON(w, http.StatusCreated, map[string]any{
				"center_id": centerID,
				"need":      created,
			})
		}
	})

	mux.HandleFunc("POST /telegram/webhook", func(w http.ResponseWriter, r *http.Request) {
		if tc == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "telegram bot is not configured"})
			return
		}
		if tgWebhookSecret != "" {
			got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
			if len(got) != len(tgWebhookSecret) || subtle.ConstantTimeCompare([]byte(got), []byte(tgWebhookSecret)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid webhook secret"})
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var upd tgUpdate
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid telegram update JSON"})
			return
		}
		handleTelegramUpdate(r.Context(), pool, m, tc, upd)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		w.Write(web.IndexHTML)
	})

	mux.HandleFunc("GET /manifest.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.WriteHeader(http.StatusOK)
		w.Write(web.ManifestJSON)
	})

	mux.HandleFunc("GET /icon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		w.Write(web.IconSVG)
	})

	mux.HandleFunc("GET /claims", func(w http.ResponseWriter, r *http.Request) {
		rows, err := pool.Query(r.Context(), `
			SELECT cl.id, cl.need_id, c.name, c.district, n.item_name, n.category, n.unit_label,
			       cl.volunteer_name, cl.quantity, cl.status, cl.expires_at, cl.created_at
			FROM claims cl
			JOIN supply_needs n ON n.id = cl.need_id
			JOIN pps_centers c ON c.id = n.center_id
			ORDER BY cl.id DESC
			LIMIT 50`)
		if err != nil {
			logger.Error("list_claims_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		defer rows.Close()

		claims := []claimListItem{}
		for rows.Next() {
			var item claimListItem
			if err := rows.Scan(&item.ID, &item.NeedID, &item.CenterName, &item.District,
				&item.Item, &item.Category, &item.UnitLabel,
				&item.VolunteerName, &item.Quantity, &item.Status, &item.ExpiresAt, &item.CreatedAt); err != nil {
				logger.Error("scan_claim_failed", "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
				return
			}
			claims = append(claims, item)
		}
		if err := rows.Err(); err != nil {
			logger.Error("claims_rows_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"claims": claims})
	})

	mux.HandleFunc("GET /ledger", func(w http.ResponseWriter, r *http.Request) {
		rows, err := pool.Query(r.Context(), `
			SELECT l.id, l.need_id, l.claim_id, c.name, n.item_name, l.event_type, l.quantity, l.actor, l.created_at
			FROM ledger_events l
			JOIN supply_needs n ON n.id = l.need_id
			JOIN pps_centers c ON c.id = n.center_id
			ORDER BY l.id DESC
			LIMIT 50`)
		if err != nil {
			logger.Error("list_ledger_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		defer rows.Close()

		events := []ledgerItem{}
		for rows.Next() {
			var ev ledgerItem
			if err := rows.Scan(&ev.ID, &ev.NeedID, &ev.ClaimID, &ev.CenterName, &ev.Item,
				&ev.EventType, &ev.Quantity, &ev.Actor, &ev.CreatedAt); err != nil {
				logger.Error("scan_ledger_failed", "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
				return
			}
			events = append(events, ev)
		}
		if err := rows.Err(); err != nil {
			logger.Error("ledger_rows_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
	})

	mux.HandleFunc("GET /needs", func(w http.ResponseWriter, r *http.Request) {
		centers, err := listNeeds(r.Context(), pool)
		if err != nil {
			logger.Error("list_needs_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"centers": centers})
	})

	registerPlatformRoutes(mux, pool, logger)

	return withObservability(mux, logger, m)
}

func main() {
	logger := initLogger()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://relief:relief@localhost:5434/relief?sslmode=disable"
	}
	addr := os.Getenv("ADDR")
	if addr == "" {
		if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
			addr = ":" + port
		} else {
			addr = ":8080"
		}
	}
	idemTTL := 7 * 24 * time.Hour
	if v := strings.TrimSpace(os.Getenv("IDEMPOTENCY_TTL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			logger.Error("invalid_idempotency_ttl", "value", v, "error", err)
			os.Exit(1)
		}
		idemTTL = d
	}

	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		logger.Error("db_config_failed", "error", err)
		os.Exit(1)
	}
	cfg.MaxConns = 30
	cfg.MinConns = 5
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		logger.Error("db_connect_failed", "error", err)
		os.Exit(1)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		logger.Error("db_ping_failed", "error", err)
		os.Exit(1)
	}

	if err := ensureSchema(ctx, pool, logger); err != nil {
		logger.Error("db_migrate_failed", "error", err)
		os.Exit(1)
	}

	tgToken := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	tgWebhookSecret := os.Getenv("TELEGRAM_WEBHOOK_SECRET")
	tgMode := strings.ToLower(strings.TrimSpace(os.Getenv("TELEGRAM_MODE")))

	var tc *tgClient
	if tgToken != "" {
		tc = newTGClient(tgToken)
	} else {
		logger.Info("telegram_bot_disabled", "reason", "TELEGRAM_BOT_TOKEN not set")
	}

	m := newMetrics()
	hub := newSSEHub(m)
	handler := newHandler(pool, hub, m, logger, tc, tgWebhookSecret)

	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	listenerDone := make(chan struct{})
	go func() {
		defer close(listenerDone)
		runPostgresListener(sigCtx, dsn, hub, m, logger)
	}()

	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sigCtx.Done():
				return
			case <-ticker.C:
				c, cancel := context.WithTimeout(sigCtx, 5*time.Second)
				n, err := expireClaimsBatch(c, pool)
				aCount, _ := expireAlertsBatch(c, pool)
				cancel()
				if err != nil && !errors.Is(err, context.Canceled) {
					logger.Error("expiry_worker_failed", "error", err)
				} else if n > 0 {
					m.claimsExpired.Add(int64(n))
					logger.Info("expiry_worker_expired", "count", n)
				}
				if aCount > 0 {
					logger.Info("expiry_worker_cleared_alerts", "count", aCount)
				}
			}
		}
	}()

	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		runPrune := func() {
			c, cancel := context.WithTimeout(sigCtx, 10*time.Second)
			n, err := pruneIdempotencyKeys(c, pool, idemTTL)
			cancel()
			if err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("idempotency_cleanup_failed", "error", err)
			} else if n > 0 {
				m.idemKeysPruned.Add(n)
				logger.Info("idempotency_keys_pruned", "count", n, "max_age", idemTTL.String())
			}
		}
		runPrune()
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-sigCtx.Done():
				return
			case <-ticker.C:
				runPrune()
			}
		}
	}()

	tgDone := make(chan struct{})
	if tc != nil && tgMode != "webhook" {
		go func() {
			defer close(tgDone)
			runTelegramPolling(sigCtx, pool, m, tc)
		}()
	} else {
		close(tgDone)
		if tc != nil {
			logger.Info("telegram_webhook_mode_active", "path", "/telegram/webhook")
		}
	}

	srv := &http.Server{Addr: addr, Handler: handler}
	go func() {
		<-sigCtx.Done()
		logger.Info("server_shutting_down")
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			logger.Error("http_shutdown_failed", "error", err)
		}
	}()

	logger.Info("server_listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server_failed", "error", err)
		os.Exit(1)
	}
	<-listenerDone
	<-workerDone
	<-cleanupDone
	<-tgDone
	logger.Info("shutdown_complete")
}
