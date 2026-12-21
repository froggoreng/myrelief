package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	centerName    = "Dewan Bukit Raja"
	altCenterName = "PPS Bukit Raja"
	itemName      = "Power banks"
	workers       = 50
	perClaim      = 10
)

type need struct {
	NeedID            int64  `json:"need_id"`
	Item              string `json:"item"`
	QuantityNeeded    int    `json:"quantity_needed"`
	QuantityClaimed   int    `json:"quantity_claimed"`
	QuantityRemaining int    `json:"quantity_remaining"`
}

type needsResp struct {
	Centers []struct {
		Name  string `json:"name"`
		Needs []need `json:"needs"`
	} `json:"centers"`
}

func fetchNeed(base string) (*need, error) {
	resp, err := http.Get(base + "/needs")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var nr needsResp
	if err := json.NewDecoder(resp.Body).Decode(&nr); err != nil {
		return nil, err
	}
	for _, c := range nr.Centers {
		if c.Name != centerName && c.Name != altCenterName {
			continue
		}
		for i := range c.Needs {
			if c.Needs[i].Item == itemName {
				return &c.Needs[i], nil
			}
		}
	}
	return nil, fmt.Errorf("%s / %s not found in /needs", centerName, itemName)
}

func main() {
	base := os.Getenv("API_URL")
	if base == "" {
		base = "http://localhost:8080"
	}

	before, err := fetchNeed(base)
	if err != nil {
		fmt.Println("setup error:", err)
		os.Exit(2)
	}
	if before.QuantityClaimed != 0 || before.QuantityRemaining != before.QuantityNeeded {
		fmt.Printf("need is not fresh (claimed=%d, remaining=%d). Reset the DB first (see instructions).\n",
			before.QuantityClaimed, before.QuantityRemaining)
		os.Exit(2)
	}
	expectSuccess := before.QuantityNeeded / perClaim
	fmt.Printf("Target: %s -> %s (need_id=%d, needed=%d)\n", centerName, itemName, before.NeedID, before.QuantityNeeded)

	client := &http.Client{
		Timeout:   30 * time.Second,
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
				"need_id":        before.NeedID,
				"volunteer_name": fmt.Sprintf("hammer-%02d", i),
				"quantity":       perClaim,
			})
			<-start
			resp, err := client.Post(base+"/claims", "application/json", bytes.NewReader(body))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				bad++
				fmt.Printf("worker %d error: %v\n", i, err)
				return
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			switch resp.StatusCode {
			case http.StatusCreated:
				created++
			case http.StatusConflict:
				conflict++
			default:
				bad++
				fmt.Printf("worker %d unexpected status %d\n", i, resp.StatusCode)
			}
		}(i)
	}

	t0 := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(t0)

	after, err := fetchNeed(base)
	if err != nil {
		fmt.Println("verify error:", err)
		os.Exit(2)
	}

	fmt.Println("---------------- SUMMARY ----------------")
	fmt.Printf("Total requests:    %d\n", workers)
	fmt.Printf("201 Created:       %d\n", created)
	fmt.Printf("409 Conflict:      %d\n", conflict)
	fmt.Printf("Unexpected errors: %d\n", bad)
	fmt.Printf("Elapsed:           %s\n", elapsed)
	fmt.Printf("quantity_claimed:  %d\n", after.QuantityClaimed)
	fmt.Printf("quantity_remaining:%d\n", after.QuantityRemaining)

	failed := false
	check := func(ok bool, msg string) {
		if !ok {
			fmt.Println("INVARIANT VIOLATED:", msg)
			failed = true
		}
	}
	check(created == expectSuccess, fmt.Sprintf("expected %d x 201, got %d", expectSuccess, created))
	check(conflict == workers-expectSuccess, fmt.Sprintf("expected %d x 409, got %d", workers-expectSuccess, conflict))
	check(bad == 0, "unexpected errors occurred")
	check(after.QuantityRemaining == 0, "quantity_remaining != 0")
	check(after.QuantityClaimed == before.QuantityNeeded, fmt.Sprintf("quantity_claimed != %d", before.QuantityNeeded))
	if failed {
		os.Exit(1)
	}
	fmt.Println("PASS: no double-claims, all invariants hold.")
}
