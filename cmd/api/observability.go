package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type ctxKeyRequestID struct{}

func initLogger() *slog.Logger {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)
	return logger
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// metrics holds lock-free counters and a small latency histogram exported in
// Prometheus text format at GET /metrics without extra dependencies.
type metrics struct {
	claimsCreated     atomic.Int64
	claimsConflict    atomic.Int64
	deliveriesOK      atomic.Int64
	deliveriesReplay  atomic.Int64
	claimsExpired     atomic.Int64
	claimsCancelled   atomic.Int64
	idemKeysPruned    atomic.Int64
	sseClients        atomic.Int64
	pgNotifyReceived  atomic.Int64
	pgNotifyReconnect atomic.Int64

	mu           sync.Mutex
	httpRequests map[string]int64
	claimBuckets []float64
	claimCounts  []int64
	claimSum     float64
	claimTotal   int64
}

func newMetrics() *metrics {
	buckets := []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5}
	return &metrics{
		httpRequests: make(map[string]int64),
		claimBuckets: buckets,
		claimCounts:  make([]int64, len(buckets)),
	}
}

func (m *metrics) recordHTTP(method, pattern string, status int) {
	key := fmt.Sprintf(`method="%s",path="%s",status="%d"`, method, pattern, status)
	m.mu.Lock()
	m.httpRequests[key]++
	m.mu.Unlock()
}

func (m *metrics) observeClaimDuration(d time.Duration) {
	sec := d.Seconds()
	m.mu.Lock()
	m.claimSum += sec
	m.claimTotal++
	for i, b := range m.claimBuckets {
		if sec <= b {
			m.claimCounts[i]++
		}
	}
	m.mu.Unlock()
}

func (m *metrics) handler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var activeHolds int64
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		_ = pool.QueryRow(c, `SELECT count(*) FROM claims WHERE status = 'CLAIMED'`).Scan(&activeHolds)
		cancel()

		var b strings.Builder
		writeCounter := func(name, help string, v int64) {
			fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, v)
		}
		writeGauge := func(name, help string, v int64) {
			fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, v)
		}

		writeCounter("relief_claims_created_total", "Total successful claims created.", m.claimsCreated.Load())
		writeCounter("relief_claims_conflict_total", "Total claim conflicts (contention / insufficient stock).", m.claimsConflict.Load())
		writeCounter("relief_deliveries_confirmed_total", "Total deliveries confirmed.", m.deliveriesOK.Load())
		writeCounter("relief_deliveries_replayed_total", "Total idempotent delivery replays.", m.deliveriesReplay.Load())
		writeCounter("relief_claims_expired_total", "Total claims expired by background worker.", m.claimsExpired.Load())
		writeCounter("relief_claims_cancelled_total", "Total claims voluntarily released/cancelled.", m.claimsCancelled.Load())
		writeCounter("relief_idempotency_keys_pruned_total", "Total idempotency keys pruned by TTL cleanup.", m.idemKeysPruned.Load())
		writeCounter("relief_pg_notify_received_total", "Total PostgreSQL NOTIFY messages received.", m.pgNotifyReceived.Load())
		writeCounter("relief_pg_notify_reconnects_total", "Total PostgreSQL LISTEN reconnect attempts.", m.pgNotifyReconnect.Load())
		writeGauge("relief_sse_clients_connected", "Number of connected SSE dashboard clients.", m.sseClients.Load())
		writeGauge("relief_active_holds", "Current number of active CLAIMED holds in PostgreSQL.", activeHolds)

		m.mu.Lock()
		b.WriteString("# HELP relief_http_requests_total Total HTTP requests by method, path, and status.\n")
		b.WriteString("# TYPE relief_http_requests_total counter\n")
		keys := make([]string, 0, len(m.httpRequests))
		for k := range m.httpRequests {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "relief_http_requests_total{%s} %d\n", k, m.httpRequests[k])
		}

		b.WriteString("# HELP relief_claim_duration_seconds Latency of claim transactions in seconds.\n")
		b.WriteString("# TYPE relief_claim_duration_seconds histogram\n")
		for i, le := range m.claimBuckets {
			fmt.Fprintf(&b, "relief_claim_duration_seconds_bucket{le=\"%g\"} %d\n", le, m.claimCounts[i])
		}
		fmt.Fprintf(&b, "relief_claim_duration_seconds_bucket{le=\"+Inf\"} %d\n", m.claimTotal)
		fmt.Fprintf(&b, "relief_claim_duration_seconds_sum %g\n", m.claimSum)
		fmt.Fprintf(&b, "relief_claim_duration_seconds_count %d\n", m.claimTotal)
		m.mu.Unlock()

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(b.String()))
	}
}

func normalizeMetricPath(p string) string {
	if strings.HasPrefix(p, "/claims/") {
		if strings.HasSuffix(p, "/deliver") {
			return "/claims/{id}/deliver"
		}
		if strings.HasSuffix(p, "/cancel") {
			return "/claims/{id}/cancel"
		}
	}
	if strings.HasPrefix(p, "/alerts/") {
		if strings.HasSuffix(p, "/confirm") {
			return "/alerts/{id}/confirm"
		}
		if strings.HasSuffix(p, "/clear") {
			return "/alerts/{id}/clear"
		}
	}
	return p
}

func withObservability(next http.Handler, logger *slog.Logger, m *metrics) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if reqID == "" {
			reqID = newRequestID()
		}
		w.Header().Set("X-Request-Id", reqID)
		ctx := context.WithValue(r.Context(), ctxKeyRequestID{}, reqID)
		r = r.WithContext(ctx)

		// Don't wrap SSE responses in duration logging until disconnect, just pass through with request_id.
		if r.URL.Path == "/events" {
			next.ServeHTTP(w, r)
			return
		}

		start := time.Now()
		sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sr, r)
		dur := time.Since(start)

		pattern := normalizeMetricPath(r.URL.Path)
		m.recordHTTP(r.Method, pattern, sr.status)

		if r.URL.Path != "/metrics" {
			logger.Info("http_request",
				"request_id", reqID,
				"method", r.Method,
				"path", r.URL.Path,
				"status", sr.status,
				"duration_ms", dur.Milliseconds(),
			)
		}
	})
}
