package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type need struct {
	NeedID            int64  `json:"need_id"`
	Item              string `json:"item"`
	QuantityNeeded    int    `json:"quantity_needed"`
	QuantityClaimed   int    `json:"quantity_claimed"`
	QuantityDelivered int    `json:"quantity_delivered"`
	QuantityRemaining int    `json:"quantity_remaining"`
}

type needsResp struct {
	Centers []struct {
		Name  string `json:"name"`
		Needs []need `json:"needs"`
	} `json:"centers"`
}

type claimResp struct {
	ID       int64  `json:"id"`
	NeedID   int64  `json:"need_id"`
	Quantity int    `json:"quantity"`
	Status   string `json:"status"`
}

func fetchNeeds(base string) (*needsResp, error) {
	resp, err := http.Get(base + "/needs")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /needs status %d", resp.StatusCode)
	}
	var nr needsResp
	if err := json.NewDecoder(resp.Body).Decode(&nr); err != nil {
		return nil, err
	}
	return &nr, nil
}

func findNeedByID(nr *needsResp, needID int64) (string, *need, error) {
	for _, c := range nr.Centers {
		for i := range c.Needs {
			if c.Needs[i].NeedID == needID {
				return c.Name, &c.Needs[i], nil
			}
		}
	}
	return "", nil, fmt.Errorf("need_id %d not found", needID)
}

func pickNeedWithRemaining(base string, minQty int) (string, *need, error) {
	nr, err := fetchNeeds(base)
	if err != nil {
		return "", nil, err
	}
	for _, c := range nr.Centers {
		for i := range c.Needs {
			if c.Needs[i].QuantityRemaining >= minQty {
				return c.Name, &c.Needs[i], nil
			}
		}
	}
	return "", nil, fmt.Errorf("no need found with quantity_remaining >= %d (reset DB if needed)", minQty)
}

func createClaim(base string, needID int64, volunteer string, qty int, ttl *int) (*claimResp, error) {
	payload := map[string]any{
		"need_id":        needID,
		"volunteer_name": volunteer,
		"quantity":       qty,
	}
	if ttl != nil {
		payload["ttl_seconds"] = *ttl
	}
	b, _ := json.Marshal(payload)
	resp, err := http.Post(base+"/claims", "application/json", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("POST /claims status %d: %s", resp.StatusCode, string(body))
	}
	var cr claimResp
	if err := json.Unmarshal(body, &cr); err != nil {
		return nil, err
	}
	return &cr, nil
}

func assert(cond bool, msg string) {
	if !cond {
		fmt.Println("FAIL:", msg)
		os.Exit(1)
	}
}

func main() {
	base := os.Getenv("API_URL")
	if base == "" {
		base = "http://localhost:8080"
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://relief:relief@localhost:5434/relief?sslmode=disable"
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Println("db connect error:", err)
		os.Exit(2)
	}
	defer pool.Close()

	// ---------------- Test A: Idempotency ----------------
	fmt.Println("=== Test A: Flaky Connection / Idempotent Delivery ===")
	centerA, beforeA, err := pickNeedWithRemaining(base, 2)
	assert(err == nil, fmt.Sprintf("pick need for Test A: %v", err))
	fmt.Printf("Target: %s -> %s (need_id=%d, delivered_before=%d)\n",
		centerA, beforeA.Item, beforeA.NeedID, beforeA.QuantityDelivered)

	claimA, err := createClaim(base, beforeA.NeedID, "verify3-idempotency", 2, nil)
	assert(err == nil, fmt.Sprintf("create claim A: %v", err))
	fmt.Printf("Created claim id=%d (qty=%d)\n", claimA.ID, claimA.Quantity)

	idemKey := fmt.Sprintf("verify3-idem-%d", time.Now().UnixNano())
	deliverURL := fmt.Sprintf("%s/claims/%d/deliver", base, claimA.ID)
	client := &http.Client{Timeout: 10 * time.Second}

	for i := 1; i <= 5; i++ {
		req, _ := http.NewRequest(http.MethodPost, deliverURL, nil)
		req.Header.Set("Idempotency-Key", idemKey)
		resp, err := client.Do(req)
		assert(err == nil, fmt.Sprintf("deliver attempt %d error: %v", i, err))
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assert(resp.StatusCode == http.StatusOK,
			fmt.Sprintf("deliver attempt %d expected 200 OK, got %d: %s", i, resp.StatusCode, string(body)))
		var dr claimResp
		assert(json.Unmarshal(body, &dr) == nil, "decode deliver response")
		assert(dr.Status == "DELIVERED", fmt.Sprintf("expected DELIVERED status, got %s", dr.Status))
	}
	fmt.Println("All 5 duplicate deliver requests returned 200 OK (DELIVERED).")

	nrA, err := fetchNeeds(base)
	assert(err == nil, fmt.Sprintf("fetch needs after Test A: %v", err))
	_, afterA, err := findNeedByID(nrA, beforeA.NeedID)
	assert(err == nil, fmt.Sprintf("find need after Test A: %v", err))
	assert(afterA.QuantityDelivered == beforeA.QuantityDelivered+2,
		fmt.Sprintf("expected quantity_delivered=%d, got %d", beforeA.QuantityDelivered+2, afterA.QuantityDelivered))

	var deliveredEvents int
	err = pool.QueryRow(ctx,
		`SELECT count(*) FROM ledger_events WHERE claim_id = $1 AND event_type = 'DELIVERED'`, claimA.ID).
		Scan(&deliveredEvents)
	assert(err == nil, fmt.Sprintf("query ledger_events for claim A: %v", err))
	assert(deliveredEvents == 1, fmt.Sprintf("expected 1 DELIVERED ledger event, got %d", deliveredEvents))
	fmt.Println("PASS Test A: quantity_delivered increased once (+2) and ledger_events has 1 DELIVERED entry.")

	// ---------------- Test B: Auto-Expiry ----------------
	fmt.Println("\n=== Test B: Ghost Volunteer / Auto-Expiry ===")
	centerB, beforeB, err := pickNeedWithRemaining(base, 3)
	assert(err == nil, fmt.Sprintf("pick need for Test B: %v", err))
	fmt.Printf("Target: %s -> %s (need_id=%d, remaining_before=%d)\n",
		centerB, beforeB.Item, beforeB.NeedID, beforeB.QuantityRemaining)

	ttl := 3
	claimB, err := createClaim(base, beforeB.NeedID, "verify3-ghost", 3, &ttl)
	assert(err == nil, fmt.Sprintf("create claim B: %v", err))
	fmt.Printf("Created claim id=%d (qty=%d, ttl=%ds)\n", claimB.ID, claimB.Quantity, ttl)

	nrMid, err := fetchNeeds(base)
	assert(err == nil, fmt.Sprintf("fetch needs mid Test B: %v", err))
	_, midB, err := findNeedByID(nrMid, beforeB.NeedID)
	assert(err == nil, fmt.Sprintf("find need mid Test B: %v", err))
	assert(midB.QuantityRemaining == beforeB.QuantityRemaining-3,
		fmt.Sprintf("expected remaining to drop to %d, got %d", beforeB.QuantityRemaining-3, midB.QuantityRemaining))
	fmt.Printf("Confirmed quantity_remaining dropped to %d. Waiting 5s for expiry worker...\n", midB.QuantityRemaining)

	time.Sleep(5 * time.Second)

	var claimBStatus string
	err = pool.QueryRow(ctx, `SELECT status FROM claims WHERE id = $1`, claimB.ID).Scan(&claimBStatus)
	assert(err == nil, fmt.Sprintf("query claim B status: %v", err))
	assert(claimBStatus == "EXPIRED", fmt.Sprintf("expected claim status EXPIRED, got %s", claimBStatus))

	nrAfter, err := fetchNeeds(base)
	assert(err == nil, fmt.Sprintf("fetch needs after Test B: %v", err))
	_, afterB, err := findNeedByID(nrAfter, beforeB.NeedID)
	assert(err == nil, fmt.Sprintf("find need after Test B: %v", err))
	assert(afterB.QuantityRemaining == beforeB.QuantityRemaining,
		fmt.Sprintf("expected remaining to bounce back to %d, got %d", beforeB.QuantityRemaining, afterB.QuantityRemaining))

	var expiredEvents int
	err = pool.QueryRow(ctx,
		`SELECT count(*) FROM ledger_events WHERE claim_id = $1 AND event_type = 'EXPIRED'`, claimB.ID).
		Scan(&expiredEvents)
	assert(err == nil, fmt.Sprintf("query ledger_events for claim B: %v", err))
	assert(expiredEvents == 1, fmt.Sprintf("expected 1 EXPIRED ledger event, got %d", expiredEvents))

	fmt.Println("PASS Test B: claim EXPIRED, quantity_remaining restored, and EXPIRED event logged.")
	fmt.Println("\nALL ITERATION 3 CHECKS PASSED.")
}
