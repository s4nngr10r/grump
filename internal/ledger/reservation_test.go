package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lib/pq"

	"grump/internal/testutil"
	"grump/internal/x402"
)

func TestSharedBudget1000(t *testing.T) {
	db := testutil.DB(t)
	config := policy(1000, 79)
	a, b := open(t, db, config), open(t, db, config)
	var admitted, denied atomic.Int64
	var group sync.WaitGroup
	for i := range 1000 {
		group.Go(func() {
			s := a
			if i%2 == 0 {
				s = b
			}
			p, err := s.Reserve(t.Context(), fmt.Sprintf("a%d", i), "same-agent-local-key", testutil.Quote(1))
			if err != nil {
				t.Error(err)
				return
			}
			switch {
			case p.State == "reserved":
				admitted.Add(1)
			case p.State == "rejected" && p.Reason == "budget_exceeded":
				denied.Add(1)
			default:
				t.Errorf("unexpected decision %s %s", p.State, p.Reason)
			}
		})
	}
	group.Wait()
	if admitted.Load() != 79 || denied.Load() != 921 {
		t.Fatalf("admitted %d, denied %d", admitted.Load(), denied.Load())
	}
	var allocations, events int
	if err := db.QueryRow("SELECT (SELECT count(*) FROM grump_scope),(SELECT count(*) FROM grump_event)").Scan(&allocations, &events); err != nil || allocations != 79*4 || events != 2000 {
		t.Fatalf("allocations=%d events=%d err=%v", allocations, events, err)
	}
	t.Logf("1,000 agents competed for 79 units: %d reserved, %d rejected", admitted.Load(), denied.Load())
}

func TestIdempotencyAndSignerFailure(t *testing.T) {
	db := testutil.DB(t)
	config := policy(1, 8)
	s := open(t, db, config)
	var group sync.WaitGroup
	ids := make(chan string, 32)
	for range cap(ids) {
		group.Go(func() {
			p, err := s.Reserve(t.Context(), "a0", "same", testutil.Quote(8))
			if err != nil {
				t.Error(err)
				return
			}
			ids <- p.ID
		})
	}
	group.Wait()
	close(ids)
	p := reserve(t, s, "a0", "same", testutil.Quote(8))
	for id := range ids {
		if id != p.ID {
			t.Fatal("duplicate payment")
		}
	}
	if _, err := s.Reserve(t.Context(), "a0", "same", testutil.Quote(7)); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	var calls atomic.Int64
	entered, release := make(chan struct{}), make(chan struct{})
	signer := signFunc(func(_ context.Context, a x402.Authorization) (string, error) {
		calls.Add(1)
		close(entered)
		<-release
		return "", context.DeadlineExceeded
	})
	done := make(chan error, 1)
	go func() { _, _, err := s.Sign(t.Context(), "a0", p.ID, signer); done <- err }()
	<-entered
	restarted := open(t, db, config)
	if _, _, err := restarted.Sign(t.Context(), "a0", p.ID, signer); !errors.Is(err, ErrState) {
		t.Error(err)
	}
	close(release)
	if <-done == nil || calls.Load() != 1 {
		t.Fatal("signer should be called once and fail")
	}
	held, err := restarted.Get(t.Context(), "a0", p.ID)
	if err != nil || held.State != "unknown" {
		t.Fatalf("lost signing claim: %+v, %v", held, err)
	}
	if q := reserve(t, restarted, "a0", "next", testutil.Quote(1)); q.Reason != "budget_exceeded" {
		t.Fatal(q)
	}
}

func TestRiskRules(t *testing.T) {
	for _, tt := range []struct {
		reason string
		change func(*Scope)
		amount int64
		again  bool
	}{
		{"max_payment", func(s *Scope) { s.MaxPayment = 3 }, 4, false},
		{"recipient_denied", func(s *Scope) { s.Recipients = []string{testutil.Payer} }, 1, false},
		{"price_deviation", func(s *Scope) { s.Reference = 4; s.DeviationBPS = 100 }, 3, false},
		{"pending_exceeded", func(s *Scope) { s.Pending = 5 }, 3, true},
		{"velocity_exceeded", func(s *Scope) { s.PerMinute = 1 }, 1, true},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			config := policy(1, 20)
			scope := config.Scopes["project"]
			tt.change(&scope)
			config.Scopes["project"] = scope
			s := open(t, testutil.DB(t), config)
			if tt.again {
				if got := reserve(t, s, "a0", "warmup", testutil.Quote(tt.amount)); got.State != "reserved" {
					t.Fatal(got)
				}
			}
			if got := reserve(t, s, "a0", "limited", testutil.Quote(tt.amount)); got.Reason != tt.reason {
				t.Fatal(got)
			}
			if err := s.Pause(t.Context(), true); err != nil {
				t.Fatal(err)
			}
			if got := reserve(t, s, "a0", "paused", testutil.Quote(1)); got.Reason != "circuit_open" {
				t.Fatal(got)
			}
			if err := s.Pause(t.Context(), false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func BenchmarkReserve(b *testing.B) {
	db := testutil.DB(b)
	s := open(b, db, policy(1, int64(b.N)+1))
	b.ResetTimer()
	for i := range b.N {
		p := reserve(b, s, "a0", strconv.Itoa(i), testutil.Quote(1))
		if p.State != "reserved" {
			b.Fatal(p)
		}
	}
	b.StopTimer()
}

func TestAuditFailureRollsBackReservation(t *testing.T) {
	db := testutil.DB(t)
	s := open(t, db, policy(1, 20))
	if _, err := db.Exec("ALTER TABLE grump_event ADD CONSTRAINT injected_fault CHECK(state <> 'reserved')"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(t.Context(), "a0", "retry", testutil.Quote(20)); err == nil {
		t.Fatal("reservation committed despite audit fault")
	}
	var payments, scopes int
	if err := db.QueryRow("SELECT (SELECT count(*) FROM grump_payment),(SELECT count(*) FROM grump_scope)").Scan(&payments, &scopes); err != nil || payments != 0 || scopes != 0 {
		t.Fatalf("partial reservation: payments=%d scopes=%d err=%v", payments, scopes, err)
	}
	if _, err := db.Exec("ALTER TABLE grump_event DROP CONSTRAINT injected_fault"); err != nil {
		t.Fatal(err)
	}
	if got := reserve(t, s, "a0", "retry", testutil.Quote(20)); got.State != "reserved" {
		t.Fatal(got)
	}
}

func TestReservationBatchRollsBackAllPayments(t *testing.T) {
	db := testutil.DB(t)
	s := open(t, db, policy(2, 10))
	if _, err := db.Exec("ALTER TABLE grump_event ADD CHECK (actor <> 'a1' OR state <> 'reserved')"); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(testutil.Quote(2))
	if err != nil {
		t.Fatal(err)
	}
	active := s.active.Load()
	requests := []reservationRequest{
		{Position: 0, Agent: "a0", Key: "first", ID: "first", Nonce: "first", Fingerprint: digest(raw),
			Amount: 2, Recipient: testutil.Recipient, Intent: raw, TTL: 60, Version: active.version,
			Scopes: []string{"a0", "workflow", "project", "org"}, Denials: make([]string, 4)},
		{Position: 1, Agent: "a1", Key: "second", ID: "second", Nonce: "second", Fingerprint: digest(raw),
			Amount: 2, Recipient: testutil.Recipient, Intent: raw, TTL: 60, Version: active.version,
			Scopes: []string{"a1", "workflow", "project", "org"}, Denials: make([]string, 4)},
	}
	var constraintError *pq.Error
	if _, err := s.executeReservations(requests); !errors.As(err, &constraintError) || constraintError.Code != "23514" {
		t.Fatalf("expected the second audit insert to fail its check constraint: %v", err)
	}
	for _, table := range []string{"grump_payment", "grump_event", "grump_scope", "grump_exposure", "grump_velocity"} {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s retained partial batch: %d, %v", table, count, err)
		}
	}
}
