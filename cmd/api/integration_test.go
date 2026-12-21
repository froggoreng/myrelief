package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type testEnv struct {
	pool   *pgxpool.Pool
	dsn    string
	server *httptest.Server
	hub    *sseHub
	m      *metrics
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://relief:relief@localhost:5434/relief?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 30
	cfg.MinConns = 5
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		if os.Getenv("REQUIRE_DB") == "1" {
			t.Fatalf("connect db: %v", err)
		}
		t.Skipf("skipping integration test: db connect failed: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		if os.Getenv("REQUIRE_DB") == "1" {
			t.Fatalf("ping db: %v", err)
		}
		t.Skipf("skipping integration test: db unreachable: %v", err)
	}

	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	m := newMetrics()
	hub := newSSEHub(m)
	srv := httptest.NewServer(newHandler(pool, hub, m, logger, nil, ""))

	t.Cleanup(func() {
		srv.Close()
		pool.Close()
	})
	return &testEnv{pool: pool, dsn: dsn, server: srv, hub: hub, m: m}
}

func createTestNeed(t *testing.T, pool *pgxpool.Pool, qty int) int64 {
	t.Helper()
	ctx := context.Background()
	centerName := fmt.Sprintf("Test PPS %d", time.Now().UnixNano())
	var centerID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO pps_centers (name, area) VALUES ($1, 'CI') RETURNING id`, centerName).Scan(&centerID); err != nil {
		t.Fatalf("insert test center: %v", err)
	}
	var needID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO supply_needs (center_id, item_name, quantity_needed) VALUES ($1, 'Test Power Banks', $2) RETURNING id`,
		centerID, qty).Scan(&needID); err != nil {
		t.Fatalf("insert test need: %v", err)
	}
	return needID
}

func TestConcurrentClaims_NoDoubleClaim(t *testing.T) {
	env := setupTestEnv(t)
	needID := createTestNeed(t, env.pool, 40)

	const workers = 50
	const perClaim = 10
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: workers, MaxConnsPerHost: workers},
	}

	var (
		wg                     sync.WaitGroup
		mu                     sync.Mutex
		created, conflict, bad int
	)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{
				"need_id":        needID,
				"volunteer_name": fmt.Sprintf("ci-hammer-%02d", i),
				"quantity":       perClaim,
			})
			<-start
			resp, err := client.Post(env.server.URL+"/claims", "application/json", bytes.NewReader(body))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				bad++
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
			switch resp.StatusCode {
			case http.StatusCreated:
				created++
			case http.StatusConflict:
				conflict++
			default:
				bad++
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if created != 4 || conflict != 46 || bad != 0 {
		t.Fatalf("expected 4x201, 46x409, 0 bad; got %d created, %d conflict, %d bad", created, conflict, bad)
	}

	var needed, claimed, delivered int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT quantity_needed, quantity_claimed, quantity_delivered FROM supply_needs WHERE id = $1`, needID).
		Scan(&needed, &claimed, &delivered); err != nil {
		t.Fatalf("query supply_needs: %v", err)
	}
	if claimed != 40 || (needed-claimed-delivered) != 0 {
		t.Fatalf("expected claimed=40 remaining=0, got claimed=%d remaining=%d", claimed, needed-claimed-delivered)
	}
}

func TestIdempotentDelivery_ConcurrentRetries(t *testing.T) {
	env := setupTestEnv(t)
	needID := createTestNeed(t, env.pool, 10)

	body, _ := json.Marshal(map[string]any{
		"need_id":        needID,
		"volunteer_name": "ci-idem",
		"quantity":       3,
	})
	resp, err := http.Post(env.server.URL+"/claims", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("create claim: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
	var cr claimResponse
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		t.Fatalf("decode claim: %v", err)
	}

	idemKey := fmt.Sprintf("ci-idem-%d", time.Now().UnixNano())
	const retries = 5
	var wg sync.WaitGroup
	errs := make(chan error, retries)
	start := make(chan struct{})

	for i := 0; i < retries; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/claims/%d/deliver", env.server.URL, cr.ID), nil)
			req.Header.Set("Idempotency-Key", idemKey)
			<-start
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- fmt.Errorf("retry %d: %w", i, err)
				return
			}
			defer r.Body.Close()
			b, _ := io.ReadAll(r.Body)
			if r.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("retry %d: status %d body %s", i, r.StatusCode, string(b))
				return
			}
			var dr claimResponse
			if err := json.Unmarshal(b, &dr); err != nil || dr.Status != "DELIVERED" {
				errs <- fmt.Errorf("retry %d: unexpected body %s", i, string(b))
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	var delivered int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT quantity_delivered FROM supply_needs WHERE id = $1`, needID).Scan(&delivered); err != nil {
		t.Fatalf("query delivered: %v", err)
	}
	if delivered != 3 {
		t.Fatalf("expected quantity_delivered=3, got %d", delivered)
	}

	var events int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM ledger_events WHERE claim_id = $1 AND event_type = 'DELIVERED'`, cr.ID).Scan(&events); err != nil {
		t.Fatalf("query ledger_events: %v", err)
	}
	if events != 1 {
		t.Fatalf("expected 1 DELIVERED ledger event, got %d", events)
	}
}

func TestExpiryWorker_ReleasesStock(t *testing.T) {
	env := setupTestEnv(t)
	needID := createTestNeed(t, env.pool, 10)

	claim, _, _, err := createClaim(context.Background(), env.pool, claimRequest{
		NeedID:        needID,
		VolunteerName: "ci-ghost",
		Quantity:      4,
	}, 1, "")
	if err != nil {
		t.Fatalf("createClaim: %v", err)
	}

	time.Sleep(1200 * time.Millisecond)

	expired, err := expireClaimsBatch(context.Background(), env.pool)
	if err != nil {
		t.Fatalf("expireClaimsBatch: %v", err)
	}
	if expired < 1 {
		t.Fatalf("expected at least 1 expired claim, got %d", expired)
	}

	var status string
	if err := env.pool.QueryRow(context.Background(), `SELECT status FROM claims WHERE id = $1`, claim.ID).Scan(&status); err != nil {
		t.Fatalf("query claim status: %v", err)
	}
	if status != "EXPIRED" {
		t.Fatalf("expected EXPIRED, got %s", status)
	}

	var claimed int
	if err := env.pool.QueryRow(context.Background(), `SELECT quantity_claimed FROM supply_needs WHERE id = $1`, needID).Scan(&claimed); err != nil {
		t.Fatalf("query supply_needs: %v", err)
	}
	if claimed != 0 {
		t.Fatalf("expected quantity_claimed=0 after expiry, got %d", claimed)
	}

	var expiredEvents int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM ledger_events WHERE claim_id = $1 AND event_type = 'EXPIRED'`, claim.ID).Scan(&expiredEvents); err != nil {
		t.Fatalf("query ledger_events: %v", err)
	}
	if expiredEvents != 1 {
		t.Fatalf("expected 1 EXPIRED event, got %d", expiredEvents)
	}
}

func TestIdempotencyCleanup(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	oldKey := fmt.Sprintf("ci-old-%d", time.Now().UnixNano())
	freshKey := fmt.Sprintf("ci-fresh-%d", time.Now().UnixNano())

	if _, err := env.pool.Exec(ctx,
		`INSERT INTO idempotency_keys (key, request_hash, response_status, response_body, created_at)
		 VALUES ($1, 'h1', 200, '{}'::jsonb, NOW() - INTERVAL '8 days'),
		        ($2, 'h2', 200, '{}'::jsonb, NOW())`,
		oldKey, freshKey); err != nil {
		t.Fatalf("insert test idempotency keys: %v", err)
	}
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.Background(), `DELETE FROM idempotency_keys WHERE key IN ($1, $2)`, oldKey, freshKey)
	})

	if _, err := pruneIdempotencyKeys(ctx, env.pool, 7*24*time.Hour); err != nil {
		t.Fatalf("pruneIdempotencyKeys: %v", err)
	}

	var oldExists, freshExists bool
	_ = env.pool.QueryRow(ctx, `SELECT exists(SELECT 1 FROM idempotency_keys WHERE key = $1)`, oldKey).Scan(&oldExists)
	_ = env.pool.QueryRow(ctx, `SELECT exists(SELECT 1 FROM idempotency_keys WHERE key = $1)`, freshKey).Scan(&freshExists)
	if oldExists {
		t.Fatalf("expected old key %s to be pruned", oldKey)
	}
	if !freshExists {
		t.Fatalf("expected fresh key %s to remain", freshKey)
	}
}

func TestPostgresListenNotify_FansOutToSSE(t *testing.T) {
	env := setupTestEnv(t)
	needID := createTestNeed(t, env.pool, 5)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	go runPostgresListener(ctx, env.dsn, env.hub, env.m, logger)

	ch, unsub := env.hub.subscribe()
	defer unsub()

	// Give LISTEN a moment to register.
	time.Sleep(300 * time.Millisecond)

	if _, _, _, err := createClaim(ctx, env.pool, claimRequest{
		NeedID:        needID,
		VolunteerName: "ci-notify",
		Quantity:      1,
	}, 60, ""); err != nil {
		t.Fatalf("createClaim: %v", err)
	}

	select {
	case ev := <-ch:
		if ev != "state_changed" {
			t.Fatalf("expected state_changed, got %q", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pg_notify -> SSE broadcast")
	}
}

func TestMetricsAndRequestID(t *testing.T) {
	env := setupTestEnv(t)

	resp, err := http.Get(env.server.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	resp.Body.Close()
	if resp.Header.Get("X-Request-Id") == "" {
		t.Fatal("expected X-Request-Id response header")
	}

	mResp, err := http.Get(env.server.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer mResp.Body.Close()
	body, _ := io.ReadAll(mResp.Body)
	text := string(body)
	for _, metric := range []string{
		"relief_claims_created_total",
		"relief_claims_conflict_total",
		"relief_claim_duration_seconds",
		"relief_active_holds",
		"relief_sse_clients_connected",
		"relief_claims_expired_total",
	} {
		if !strings.Contains(text, metric) {
			t.Fatalf("expected metric %q in /metrics output", metric)
		}
	}
}
