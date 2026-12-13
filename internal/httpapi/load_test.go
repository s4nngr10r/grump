package httpapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"grump/internal/httpapi"
	"grump/internal/testutil"
)

// Opt in explicitly. The ordinary race suite does not enforce hardware-dependent timings.
func TestReservationLoad(t *testing.T) {
	rpsText := os.Getenv("GRUMP_LOAD_RPS")
	if rpsText == "" {
		t.Skip("set GRUMP_LOAD_RPS to run the HTTP load test")
	}
	rps, err := strconv.Atoi(rpsText)
	if err != nil || rps < 1 || rps > 10000 {
		t.Fatal("GRUMP_LOAD_RPS must be between 1 and 10000")
	}
	duration := 10 * time.Second
	if value := os.Getenv("GRUMP_LOAD_DURATION"); value != "" {
		duration, err = time.ParseDuration(value)
		if err != nil || duration < time.Second || duration > 2*time.Minute {
			t.Fatal("GRUMP_LOAD_DURATION must be between 1s and 2m")
		}
	}
	total := int(duration * time.Duration(rps) / time.Second)
	db := testutil.DB(t)
	db.SetMaxIdleConns(12)
	for _, setting := range []string{"fsync", "synchronous_commit", "full_page_writes"} {
		var value string
		if err := db.QueryRow("SHOW " + setting).Scan(&value); err != nil || value != "on" {
			t.Fatalf("benchmark requires %s=on, got %q (%v)", setting, value, err)
		}
	}
	config := policy(8, int64(total)+1)
	orgs := 1
	if raw := os.Getenv("GRUMP_LOAD_ORGS"); raw != "" {
		orgs, err = strconv.Atoi(raw)
		if err != nil || orgs < 1 || orgs > 8 {
			t.Fatal("GRUMP_LOAD_ORGS must be between 1 and 8")
		}
	}
	agents := map[string]string{}
	for i := range orgs {
		parent := ""
		for _, base := range []string{"org", "project", "workflow"} {
			scope := config.Scopes[base]
			scope.Parent, scope.PerMinute = parent, int64(total)+1
			parent = fmt.Sprintf("%s%d", base, i)
			config.Scopes[parent] = scope
		}
	}
	for i := range 8 {
		id := fmt.Sprintf("a%d", i)
		agents[id] = "load-token-agent-" + id
		scope := config.Scopes[id]
		scope.Parent, scope.PerMinute = fmt.Sprintf("workflow%d", i%orgs), int64(total)+1
		config.Scopes[id] = scope
	}
	for _, base := range []string{"org", "project", "workflow"} {
		delete(config.Scopes, base)
	}
	s := open(t, db, config)
	h, err := (httpapi.API{Store: s, Agents: agents, Operator: "test-operator-credential"}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	defer server.Close()
	transport := &http.Transport{MaxIdleConnsPerHost: 32, MaxConnsPerHost: 32}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	body, err := json.Marshal(map[string]string{"payment_required": testutil.Challenge(testutil.Quote(1))})
	if err != nil {
		t.Fatal(err)
	}
	type job struct {
		index int
		due   time.Time
	}
	jobs := make(chan job, total)
	latencies := make([]time.Duration, total)
	dispatchDelays := make([]time.Duration, total)
	var workers sync.WaitGroup
	var failures atomic.Int64
	for range 32 {
		workers.Go(func() {
			for j := range jobs {
				req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/payments", bytes.NewReader(body))
				if err != nil {
					t.Error(err)
					failures.Add(1)
					continue
				}
				req.Header.Set("Authorization", "Bearer "+agents[fmt.Sprintf("a%d", j.index%8)])
				req.Header.Set("Idempotency-Key", strconv.Itoa(j.index))
				dispatchDelays[j.index] = time.Since(j.due)
				resp, err := client.Do(req)
				if err != nil {
					failures.Add(1)
					continue
				}
				_, readErr := io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 || readErr != nil {
					failures.Add(1)
				}
				latencies[j.index] = time.Since(j.due)
			}
		})
	}
	start := time.Now()
	for i := range total {
		due := start.Add(time.Duration(i) * time.Second / time.Duration(rps))
		if delay := time.Until(due); delay > 0 {
			time.Sleep(delay)
		}
		jobs <- job{i, due}
	}
	close(jobs)
	workers.Wait()
	elapsed := time.Since(start)
	if failures.Load() != 0 {
		t.Fatalf("%d HTTP requests failed", failures.Load())
	}
	expected := make([]int, orgs)
	for i := range total {
		expected[(i%8)%orgs]++
	}
	for i, want := range expected {
		e, err := s.Exposure(t.Context(), fmt.Sprintf("org%d", i))
		if err != nil || e.Reserved.String() != strconv.Itoa(want) {
			t.Fatalf("expected %d holds in org %d: %+v, %v", want, i, e, err)
		}
	}
	var auditCount int
	if err := db.QueryRow("SELECT count(*) FROM grump_event").Scan(&auditCount); err != nil || auditCount != 2*total {
		t.Fatalf("expected %d audit events, got %d: %v", 2*total, auditCount, err)
	}
	slices.Sort(latencies)
	slices.Sort(dispatchDelays)
	percentile := func(p int) time.Duration { return latencies[(total*p+99)/100-1] }
	throughput := float64(total) / elapsed.Seconds()
	t.Logf("%d reservations across %d organizations, %d offered/s, %.1f completed/s, p50 %s, p95 %s, p99 %s, max %s",
		total, orgs, rps, throughput, percentile(50), percentile(95), percentile(99), latencies[total-1])
	t.Logf("p99 dispatch delay %s", dispatchDelays[(total*99+99)/100-1])
	if os.Getenv("GRUMP_LOAD_ASSERT") == "1" && (throughput < 1000 || percentile(99) >= 10*time.Millisecond) {
		t.Fatal("target is at least 1000 completed reservations/s and p99 under 10 ms")
	}
}
