package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"reliefledger/migrations"
)

// ensureSchema bootstraps an empty managed Postgres database (e.g. Render/Railway)
// without modifying already-migrated databases.
func ensureSchema(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	var hasCore *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.pps_centers')::text`).Scan(&hasCore); err != nil {
		return err
	}
	if hasCore == nil {
		for _, file := range []string{"001_init.sql", "002_seed.sql"} {
			sqlBytes, err := migrations.FS.ReadFile(file)
			if err != nil {
				return fmt.Errorf("read %s: %w", file, err)
			}
			if _, err := pool.Exec(ctx, string(sqlBytes)); err != nil {
				return fmt.Errorf("apply %s: %w", file, err)
			}
			logger.Info("migration_applied", "file", file)
		}
	}

	var hasAlerts *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.community_alerts')::text`).Scan(&hasAlerts); err != nil {
		return err
	}
	if hasAlerts == nil {
		sqlBytes, err := migrations.FS.ReadFile("003_myrelief_platform.sql")
		if err != nil {
			return fmt.Errorf("read 003_myrelief_platform.sql: %w", err)
		}
		if _, err := pool.Exec(ctx, string(sqlBytes)); err != nil {
			return fmt.Errorf("apply 003_myrelief_platform.sql: %w", err)
		}
		logger.Info("migration_applied", "file", "003_myrelief_platform.sql")
	}
	return nil
}

type communityAlert struct {
	ID            int64     `json:"id"`
	District      string    `json:"district"`
	AlertType     string    `json:"alert_type"`
	Title         string    `json:"title"`
	Description   string    `json:"description"`
	Severity      string    `json:"severity"`
	ReportedBy    string    `json:"reported_by"`
	Latitude      float64   `json:"latitude"`
	Longitude     float64   `json:"longitude"`
	Confirmations int       `json:"confirmations"`
	Status        string    `json:"status"`
	ExpiresAt     time.Time `json:"expires_at"`
	CreatedAt     time.Time `json:"created_at"`
}

type createAlertRequest struct {
	District    string   `json:"district"`
	AlertType   string   `json:"alert_type"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Severity    string   `json:"severity"`
	ReportedBy  string   `json:"reported_by"`
	Latitude    *float64 `json:"latitude"`
	Longitude   *float64 `json:"longitude"`
}

type safeZone struct {
	ID        int64   `json:"id"`
	District  string  `json:"district"`
	Name      string  `json:"name"`
	ZoneType  string  `json:"zone_type"`
	Address   string  `json:"address"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Notes     string  `json:"notes"`
}

type areaRisk struct {
	ID        int64     `json:"id"`
	District  string    `json:"district"`
	AreaName  string    `json:"area_name"`
	RiskLevel string    `json:"risk_level"`
	Headline  string    `json:"headline"`
	Advice    string    `json:"advice"`
	UpdatedAt time.Time `json:"updated_at"`
}

var errNoAlert = errors.New("alert not found")

func validAlertType(t string) bool {
	switch t {
	case "FLOOD", "LANDSLIDE", "WATER_CUT", "FIRE", "FALLEN_TREE":
		return true
	}
	return false
}

func inferDistrictAndCoords(hint string, explicitDistrict string) (string, float64, float64) {
	s := strings.ToLower(hint + " " + explicitDistrict)
	district := strings.TrimSpace(explicitDistrict)
	lat, lng := 3.0738, 101.5000 // Shah Alam default

	switch {
	case strings.Contains(s, "sri muda"):
		if district == "" {
			district = "Klang"
		}
		lat, lng = 3.0285, 101.5365
	case strings.Contains(s, "bukit raja"):
		if district == "" {
			district = "Klang"
		}
		lat, lng = 3.0885, 101.4665
	case strings.Contains(s, "klang") || strings.Contains(s, "meru"):
		if district == "" {
			district = "Klang"
		}
		lat, lng = 3.0520, 101.4540
	case strings.Contains(s, "hulu langat") || strings.Contains(s, "sungai lui") || strings.Contains(s, "batu 18") || strings.Contains(s, "kajang"):
		if district == "" {
			district = "Hulu Langat"
		}
		lat, lng = 3.1705, 101.8690
	case strings.Contains(s, "gombak") || strings.Contains(s, "melawati") || strings.Contains(s, "batu caves"):
		if district == "" {
			district = "Gombak"
		}
		lat, lng = 3.2165, 101.7390
	case strings.Contains(s, "subang"):
		if district == "" {
			district = "Shah Alam"
		}
		lat, lng = 3.1585, 101.5335
	case strings.Contains(s, "seksyen 13"):
		if district == "" {
			district = "Shah Alam"
		}
		lat, lng = 3.0765, 101.5430
	default:
		if district == "" {
			district = "Shah Alam"
		}
	}

	// Deterministic small offset so nearby text reports don't overlap on the exact same pixel.
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(hint))))
	hv := int(h.Sum32() % 100)
	dLat := (float64(hv%10) - 4.5) * 0.0014
	dLng := (float64(hv/10) - 4.5) * 0.0014
	return district, lat + dLat, lng + dLng
}

func listActiveAlerts(ctx context.Context, pool *pgxpool.Pool) ([]communityAlert, error) {
	rows, err := pool.Query(ctx, `
		SELECT id, district, alert_type, title, description, severity, reported_by,
		       latitude, longitude, confirmations, status, expires_at, created_at
		FROM community_alerts
		WHERE status = 'ACTIVE' AND expires_at > NOW()
		ORDER BY (severity = 'DANGER') DESC, created_at DESC
		LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	alerts := []communityAlert{}
	for rows.Next() {
		var a communityAlert
		if err := rows.Scan(&a.ID, &a.District, &a.AlertType, &a.Title, &a.Description,
			&a.Severity, &a.ReportedBy, &a.Latitude, &a.Longitude, &a.Confirmations,
			&a.Status, &a.ExpiresAt, &a.CreatedAt); err != nil {
			return nil, err
		}
		alerts = append(alerts, a)
	}
	return alerts, rows.Err()
}

func createCommunityAlert(ctx context.Context, pool *pgxpool.Pool, req createAlertRequest, idemKey string) (*communityAlert, bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)

	var reqHash string
	if idemKey != "" {
		sum := sha256.Sum256([]byte(fmt.Sprintf("ALERT %s %s %s", req.AlertType, req.Title, req.ReportedBy)))
		reqHash = hex.EncodeToString(sum[:])

		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, idemKey); err != nil {
			return nil, false, err
		}
		var storedHash string
		var storedStatus int
		var storedBody []byte
		err = tx.QueryRow(ctx,
			`SELECT request_hash, response_status, response_body FROM idempotency_keys WHERE key = $1`, idemKey).
			Scan(&storedHash, &storedStatus, &storedBody)
		if err == nil {
			if storedHash != reqHash {
				return nil, true, errIdemMismatch
			}
			var prev communityAlert
			if err := json.Unmarshal(storedBody, &prev); err != nil {
				return nil, true, err
			}
			return &prev, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, err
		}
	}

	district, defLat, defLng := inferDistrictAndCoords(req.Title+" "+req.Description, req.District)
	lat, lng := defLat, defLng
	if req.Latitude != nil && req.Longitude != nil {
		lat, lng = *req.Latitude, *req.Longitude
	}

	severity := strings.ToUpper(strings.TrimSpace(req.Severity))
	if severity != "WATCH" && severity != "DANGER" {
		switch req.AlertType {
		case "FLOOD", "LANDSLIDE", "FIRE":
			severity = "DANGER"
		default:
			severity = "WATCH"
		}
	}
	reporter := strings.TrimSpace(req.ReportedBy)
	if reporter == "" {
		reporter = "Neighbour"
	}

	var a communityAlert
	err = tx.QueryRow(ctx, `
		INSERT INTO community_alerts (district, alert_type, title, description, severity, reported_by, latitude, longitude, confirmations, status, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1, 'ACTIVE', NOW() + INTERVAL '3 hours')
		RETURNING id, district, alert_type, title, description, severity, reported_by,
		          latitude, longitude, confirmations, status, expires_at, created_at`,
		district, req.AlertType, req.Title, req.Description, severity, reporter, lat, lng).
		Scan(&a.ID, &a.District, &a.AlertType, &a.Title, &a.Description, &a.Severity,
			&a.ReportedBy, &a.Latitude, &a.Longitude, &a.Confirmations, &a.Status, &a.ExpiresAt, &a.CreatedAt)
	if err != nil {
		return nil, false, err
	}

	if idemKey != "" {
		bodyBytes, err := json.Marshal(a)
		if err != nil {
			return nil, false, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO idempotency_keys (key, request_hash, response_status, response_body)
			 VALUES ($1, $2, $3, $4::jsonb)`,
			idemKey, reqHash, http.StatusCreated, string(bodyBytes)); err != nil {
			return nil, false, err
		}
	}

	toast := fmt.Sprintf("New Alert: %s (%s)", a.Title, a.District)
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, formatNotifyPayload(toast)); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return &a, false, nil
}

func confirmCommunityAlert(ctx context.Context, pool *pgxpool.Pool, alertID int64) (*communityAlert, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var a communityAlert
	err = tx.QueryRow(ctx, `
		UPDATE community_alerts
		SET confirmations = confirmations + 1,
		    expires_at = GREATEST(expires_at, NOW()) + INTERVAL '60 minutes'
		WHERE id = $1 AND status = 'ACTIVE'
		RETURNING id, district, alert_type, title, description, severity, reported_by,
		          latitude, longitude, confirmations, status, expires_at, created_at`, alertID).
		Scan(&a.ID, &a.District, &a.AlertType, &a.Title, &a.Description, &a.Severity,
			&a.ReportedBy, &a.Latitude, &a.Longitude, &a.Confirmations, &a.Status, &a.ExpiresAt, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoAlert
	}
	if err != nil {
		return nil, err
	}

	toast := fmt.Sprintf("Still happening: %s (%d neighbours confirmed)", a.Title, a.Confirmations)
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, formatNotifyPayload(toast)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &a, nil
}

func clearCommunityAlert(ctx context.Context, pool *pgxpool.Pool, alertID int64) (*communityAlert, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var a communityAlert
	err = tx.QueryRow(ctx, `
		UPDATE community_alerts
		SET status = 'CLEARED'
		WHERE id = $1
		RETURNING id, district, alert_type, title, description, severity, reported_by,
		          latitude, longitude, confirmations, status, expires_at, created_at`, alertID).
		Scan(&a.ID, &a.District, &a.AlertType, &a.Title, &a.Description, &a.Severity,
			&a.ReportedBy, &a.Latitude, &a.Longitude, &a.Confirmations, &a.Status, &a.ExpiresAt, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoAlert
	}
	if err != nil {
		return nil, err
	}

	toast := fmt.Sprintf("Cleared ✓ %s is now safe", a.Title)
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, formatNotifyPayload(toast)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &a, nil
}

// expireAlertsBatch clears active alerts past their expires_at timestamp.
func expireAlertsBatch(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		UPDATE community_alerts
		SET status = 'CLEARED'
		WHERE id IN (
			SELECT id FROM community_alerts
			WHERE status = 'ACTIVE' AND expires_at <= NOW()
			FOR UPDATE SKIP LOCKED
			LIMIT 50
		)`)
	if err != nil {
		// If 003_myrelief_platform.sql hasn't been applied yet on an old DB, ignore gracefully.
		return 0, nil
	}
	n := int(tag.RowsAffected())
	if n == 0 {
		return 0, nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, 'state_changed')`, pgNotifyChannel); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return n, nil
}

func getPreventionData(ctx context.Context, pool *pgxpool.Pool) ([]areaRisk, []safeZone, error) {
	riskRows, err := pool.Query(ctx, `
		SELECT id, district, area_name, risk_level, headline, advice, updated_at
		FROM area_risk
		ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	defer riskRows.Close()

	risks := []areaRisk{}
	for riskRows.Next() {
		var ar areaRisk
		if err := riskRows.Scan(&ar.ID, &ar.District, &ar.AreaName, &ar.RiskLevel, &ar.Headline, &ar.Advice, &ar.UpdatedAt); err != nil {
			return nil, nil, err
		}
		risks = append(risks, ar)
	}
	if err := riskRows.Err(); err != nil {
		return nil, nil, err
	}

	zoneRows, err := pool.Query(ctx, `
		SELECT id, district, name, zone_type, address, latitude, longitude, notes
		FROM safe_zones
		ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	defer zoneRows.Close()

	zones := []safeZone{}
	for zoneRows.Next() {
		var sz safeZone
		if err := zoneRows.Scan(&sz.ID, &sz.District, &sz.Name, &sz.ZoneType, &sz.Address, &sz.Latitude, &sz.Longitude, &sz.Notes); err != nil {
			return nil, nil, err
		}
		zones = append(zones, sz)
	}
	return risks, zones, zoneRows.Err()
}

func simulateWeatherStep(ctx context.Context, pool *pgxpool.Pool, targetDistrict string) (*areaRisk, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var ar areaRisk
	if targetDistrict != "" && !strings.EqualFold(targetDistrict, "All") && !strings.EqualFold(targetDistrict, "All Areas") {
		err = tx.QueryRow(ctx, `
			SELECT id, district, area_name, risk_level, headline, advice, updated_at
			FROM area_risk WHERE LOWER(district) = LOWER($1) FOR UPDATE`, targetDistrict).
			Scan(&ar.ID, &ar.District, &ar.AreaName, &ar.RiskLevel, &ar.Headline, &ar.Advice, &ar.UpdatedAt)
	} else {
		err = tx.QueryRow(ctx, `
			SELECT id, district, area_name, risk_level, headline, advice, updated_at
			FROM area_risk ORDER BY id LIMIT 1 FOR UPDATE`).
			Scan(&ar.ID, &ar.District, &ar.AreaName, &ar.RiskLevel, &ar.Headline, &ar.Advice, &ar.UpdatedAt)
	}
	if err != nil {
		return nil, err
	}

	var nextLevel, headline, advice, friendlyLevel string
	switch ar.RiskLevel {
	case "CALM":
		nextLevel = "HEADS_UP"
		friendlyLevel = "Heads Up"
		headline = fmt.Sprintf("Heavy rain building upstream near %s", ar.District)
		advice = "Move cars from ground-level bays to high-ground parking before 8 PM and charge power banks."
	case "HEADS_UP":
		nextLevel = "ACT_NOW"
		friendlyLevel = "Act Now"
		headline = fmt.Sprintf("Fast-rising water reported in %s low-lying roads", ar.District)
		advice = "Move vehicles to safe elevated lots right now, pack IC & family meds, and check on elderly neighbours."
	default:
		nextLevel = "CALM"
		friendlyLevel = "All Clear"
		headline = fmt.Sprintf("Rain easing across %s — drains clearing steadily", ar.District)
		advice = "Roads are reopening. Keep drinking water stocked at home and watch community pins for leftover puddles."
	}

	err = tx.QueryRow(ctx, `
		UPDATE area_risk
		SET risk_level = $1, headline = $2, advice = $3, updated_at = NOW()
		WHERE id = $4
		RETURNING updated_at`,
		nextLevel, headline, advice, ar.ID).Scan(&ar.UpdatedAt)
	if err != nil {
		return nil, err
	}
	ar.RiskLevel = nextLevel
	ar.Headline = headline
	ar.Advice = advice

	toast := fmt.Sprintf("Weather Alert (%s): %s — %s", ar.District, friendlyLevel, headline)
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, formatNotifyPayload(toast)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &ar, nil
}

func registerPlatformRoutes(mux *http.ServeMux, pool *pgxpool.Pool, logger *slog.Logger) {
	mux.HandleFunc("GET /alerts", func(w http.ResponseWriter, r *http.Request) {
		alerts, err := listActiveAlerts(r.Context(), pool)
		if err != nil {
			logger.Error("list_alerts_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load alerts"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"alerts": alerts})
	})

	mux.HandleFunc("POST /alerts", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req createAlertRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
			return
		}
		req.AlertType = strings.ToUpper(strings.TrimSpace(req.AlertType))
		req.Title = strings.TrimSpace(req.Title)
		req.Description = strings.TrimSpace(req.Description)
		req.District = strings.TrimSpace(req.District)

		if !validAlertType(req.AlertType) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "please choose a valid alert type"})
			return
		}
		if req.Title == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "please enter what is happening and where"})
			return
		}

		alert, _, err := createCommunityAlert(r.Context(), pool, req, "")
		if err != nil {
			logger.Error("create_alert_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save alert"})
			return
		}
		writeJSON(w, http.StatusCreated, alert)
	})

	mux.HandleFunc("POST /alerts/{id}/confirm", func(w http.ResponseWriter, r *http.Request) {
		alertID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || alertID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid alert id"})
			return
		}
		alert, err := confirmCommunityAlert(r.Context(), pool, alertID)
		if errors.Is(err, errNoAlert) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "this alert has already cleared"})
			return
		}
		if err != nil {
			logger.Error("confirm_alert_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update alert"})
			return
		}
		writeJSON(w, http.StatusOK, alert)
	})

	mux.HandleFunc("POST /alerts/{id}/clear", func(w http.ResponseWriter, r *http.Request) {
		alertID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || alertID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid alert id"})
			return
		}
		alert, err := clearCommunityAlert(r.Context(), pool, alertID)
		if errors.Is(err, errNoAlert) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "alert not found"})
			return
		}
		if err != nil {
			logger.Error("clear_alert_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not clear alert"})
			return
		}
		writeJSON(w, http.StatusOK, alert)
	})

	mux.HandleFunc("GET /prevention", func(w http.ResponseWriter, r *http.Request) {
		risks, zones, err := getPreventionData(r.Context(), pool)
		if err != nil {
			logger.Error("get_prevention_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load safety guide"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"area_risks": risks,
			"safe_zones": zones,
		})
	})

	mux.HandleFunc("POST /prevention/simulate", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			District string `json:"district"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
		}
		updated, err := simulateWeatherStep(r.Context(), pool, strings.TrimSpace(body.District))
		if err != nil {
			logger.Error("simulate_prevention_failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not run weather test"})
			return
		}
		writeJSON(w, http.StatusOK, updated)
	})
}
