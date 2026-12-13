package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"grump/internal/testutil"
	"grump/internal/x402"
)

func TestPolicyUpdateAndDailyExposure(t *testing.T) {
	db := testutil.DB(t)
	p := policy(2, 10)
	a, b := open(t, db, p), open(t, db, p)
	held := reserve(t, a, "a0", "hold", testutil.Quote(7))
	current, version, err := a.Policy(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	scope := current.Scopes["org"]
	scope.Budget = 5
	scope.BudgetPeriod = "daily"
	scope.Merchants = []Merchant{{"seller.example", testutil.Recipient, 5}}
	current.Scopes["org"] = scope
	next, err := a.UpdatePolicy(t.Context(), version, current)
	if err != nil || next == version {
		t.Fatal(next, err)
	}
	if _, err := b.UpdatePolicy(t.Context(), version, p); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, _, err := b.Sign(t.Context(), "a0", held.ID, signFunc(func(context.Context, x402.Authorization) (string, error) {
		t.Error("old reservation reached signer")
		return "", nil
	})); !errors.Is(err, ErrState) {
		t.Fatal(err)
	}
	if got := reserve(t, b, "a1", "deny", testutil.Quote(1)); got.Reason != "budget_exceeded" {
		t.Fatal(got)
	}
	yesterday := "(statement_timestamp() AT TIME ZONE 'UTC')::date-1"
	if _, err := db.Exec("INSERT INTO grump_daily VALUES ('org'," + yesterday + ",9); UPDATE grump_scope SET reserved_at=reserved_at-interval '1 day'"); err != nil {
		t.Fatal(err)
	}
	e, err := b.Exposure(t.Context(), "org")
	if err != nil || e.Period != "daily" || e.Reserved != "7" || e.Settled != "0" || e.Available != "0" {
		t.Fatal(e, err)
	}
	if _, err := b.Reconcile(t.Context(), "a0", held.ID, "", testutil.MockChain(t, held.ValidAfter, held.ValidBefore, held.Amount, held.Nonce, "expired")); err != nil {
		t.Fatal(err)
	}
	malformed := testutil.Quote(5)
	malformed.Resource = "https://seller.example.evil.test/data"
	if got := reserve(t, b, "a1", "merchant", malformed); got.Reason != "merchant_denied" {
		t.Fatal(got)
	}
	paid := reserve(t, b, "a1", "paid", testutil.Quote(5))
	if paid.State != "reserved" {
		t.Fatal(paid)
	}
	txHash := "0x" + strings.Repeat("b", 64)
	if _, err := a.Reconcile(t.Context(), "a1", paid.ID, txHash, testutil.MockChain(t, paid.ValidAfter, paid.ValidBefore, paid.Amount, paid.Nonce, "settle")); err != nil {
		t.Fatal(err)
	}
	e, err = b.Exposure(t.Context(), "org")
	if err != nil || e.Reserved != "0" || e.Settled != "5" || e.Available != "0" {
		t.Fatal(e, err)
	}
	boot := open(t, db, p)
	if _, v, err := boot.Policy(t.Context()); err != nil || v != next {
		t.Fatal(v, err)
	}
}

func TestAuditWaitsForEarlierUncommittedSequence(t *testing.T) {
	db := testutil.DB(t)
	s := open(t, db, policy(1, 10))
	early, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer early.Rollback()
	if _, err := early.Exec("SELECT pg_advisory_xact_lock_shared(74240202)"); err != nil {
		t.Fatal(err)
	}
	if _, err := early.Exec("INSERT INTO grump_event(actor,version,state,detail) VALUES ('earlier','test','reserved','')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO grump_event(actor,version,state,detail) VALUES ('later','test','reserved','')"); err != nil {
		t.Fatal(err)
	}

	result := make(chan []Event, 1)
	go func() {
		events, err := s.Audit(t.Context(), 0)
		if err != nil {
			t.Error(err)
		}
		result <- events
	}()
	select {
	case events := <-result:
		t.Fatalf("audit skipped an in-flight sequence: %+v", events)
	case <-time.After(30 * time.Millisecond):
	}
	if err := early.Commit(); err != nil {
		t.Fatal(err)
	}
	events := <-result
	if len(events) != 2 || events[0].Actor != "earlier" || events[1].Actor != "later" {
		t.Fatalf("audit lost an event: %+v", events)
	}
}

func TestStoreInitializesOnceAndRetainsLedger(t *testing.T) {
	db := testutil.DB(t)
	config := policy(1, 10)
	var starts sync.WaitGroup
	for range 4 {
		starts.Go(func() {
			if _, err := Open(t.Context(), db, config); err != nil {
				t.Error(err)
			}
		})
	}
	starts.Wait()
	first := open(t, db, config)
	p := reserve(t, first, "a0", "initial", testutil.Quote(4))
	if p.State != "reserved" {
		t.Fatal(p)
	}
	if err := first.Pause(t.Context(), true); err != nil {
		t.Fatal(err)
	}

	second := open(t, db, config)
	got := reserve(t, second, "a0", "initial", testutil.Quote(4))
	if got.ID != p.ID || got.State != "reserved" {
		t.Fatal(got)
	}
	if got := reserve(t, second, "a0", "paused", testutil.Quote(1)); got.Reason != "circuit_open" {
		t.Fatal(got)
	}
	exposure, err := second.Exposure(t.Context(), "org")
	if err != nil || exposure.Reserved != "4" {
		t.Fatal(exposure, err)
	}
}

func TestStoreKeepsVelocityAcrossRestarts(t *testing.T) {
	db := testutil.DB(t)
	config := policy(1, 10)
	scope := config.Scopes["org"]
	scope.PerMinute = 1
	config.Scopes["org"] = scope
	s := open(t, db, config)
	if got := reserve(t, s, "a0", "initial", testutil.Quote(1)); got.State != "reserved" {
		t.Fatal(got)
	}

	s = open(t, db, config)
	if got := reserve(t, s, "a0", "blocked", testutil.Quote(1)); got.Reason != "velocity_exceeded" {
		t.Fatal(got)
	}
	if _, err := db.Exec("UPDATE grump_velocity SET second=second-120"); err != nil {
		t.Fatal(err)
	}
	if got := reserve(t, s, "a0", "allowed", testutil.Quote(1)); got.State != "reserved" {
		t.Fatal(got)
	}
}

func TestVelocityCleanupKeepsLiveBuckets(t *testing.T) {
	db := testutil.DB(t)
	config := policy(1, 10)
	scope := config.Scopes["org"]
	scope.PerMinute = 1
	config.Scopes["org"] = scope
	s := open(t, db, config)
	if got := reserve(t, s, "a0", "held", testutil.Quote(1)); got.State != "reserved" {
		t.Fatal(got)
	}
	if _, err := db.Exec("INSERT INTO grump_velocity SELECT 'org', -i, 1 FROM generate_series(1, $1::integer) i", velocityBatch+1); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{velocityBatch, 1, 0} {
		n, err := s.pruneVelocity(t.Context())
		if err != nil || n != want {
			t.Fatalf("pruned %d, want %d: %v", n, want, err)
		}
	}
	if got := reserve(t, s, "a0", "blocked", testutil.Quote(1)); got.Reason != "velocity_exceeded" {
		t.Fatal(got)
	}
}

func TestPolicyJSONCompatibility(t *testing.T) {
	// Pre-existing policy JSON, including field order used by policy version digests.
	const stored = `{"payer":"wallet","scopes":{"org":{"BudgetPeriod":"daily","Merchants":[{"Domain":"seller.example","Recipient":"recipient","MaxPayment":2}],"Kind":"organization","Parent":"","Budget":10,"MaxPayment":4,"Pending":6,"PerMinute":3,"Recipients":["recipient"],"Reference":2,"DeviationBPS":100}}}`
	var policy Policy
	if err := json.Unmarshal([]byte(stored), &policy); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(policy)
	if err != nil || string(got) != stored {
		t.Fatalf("policy contract changed: %s (%v)", got, err)
	}
}

func TestLegacyOversizedPolicy(t *testing.T) {
	db := testutil.DB(t)
	config := policy(1, 10)
	old := policy(1, 10)
	scope := old.Scopes["org"]
	for len(scope.Recipients) < 95000 {
		scope.Recipients = append(scope.Recipients, testutil.Recipient)
	}
	old.Scopes["org"] = scope
	if _, err := Open(t.Context(), db, old); !errors.Is(err, ErrPolicyTooLarge) {
		t.Fatalf("oversized bootstrap: %v", err)
	}

	s := open(t, db, config)
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	version := digest(raw)
	if err := s.write(t.Context(), func(tx *sql.Tx) error { return persistPolicy(t.Context(), tx, version, raw) }); err != nil {
		t.Fatal(err)
	}
	s = open(t, db, config)
	limit, err := s.PolicyRequestLimit(t.Context())
	if err != nil || limit < int64(len(raw)+100) {
		t.Fatalf("legacy request limit %d for %d bytes: %v", limit, len(raw), err)
	}
	if v, err := s.UpdatePolicy(t.Context(), version, old); err != nil || v != version {
		t.Fatal(v, err)
	}
	scope.Recipients = scope.Recipients[:len(scope.Recipients)-1]
	old.Scopes["org"] = scope
	next, err := s.UpdatePolicy(t.Context(), version, old)
	if err != nil || next == version {
		t.Fatal(next, err)
	}
	scope.Recipients = append(scope.Recipients, testutil.Recipient)
	old.Scopes["org"] = scope
	if _, err := s.UpdatePolicy(t.Context(), next, old); !errors.Is(err, ErrPolicyTooLarge) {
		t.Fatalf("oversized growth: %v", err)
	}
}
