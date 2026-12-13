package ledger

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"grump/internal/testutil"
	"grump/internal/x402"
)

func TestReservationAdmissionAndReplay(t *testing.T) {
	db := testutil.DB(t)
	cfg := policy(2, 10)
	scope := cfg.Scopes["a0"]
	scope.PerMinute = 2
	cfg.Scopes["a0"] = scope
	a, b := open(t, db, cfg), open(t, db, cfg)
	quote := testutil.Quote(1)
	first := reserve(t, a, "a0", "original", quote)
	if err := a.Pause(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE grump_request_quota SET attempts=29 WHERE actor='a0'"); err != nil {
		t.Fatal(err)
	}
	denied := reserve(t, b, "a0", "last", quote)
	if denied.Reason != "circuit_open" {
		t.Fatal(denied)
	}
	if _, err := a.Reserve(t.Context(), "a0", "next", quote); !errors.Is(err, ErrRateLimit) {
		t.Fatal(err)
	}
	if got := reserve(t, b, "a0", "original", quote); got.ID != first.ID {
		t.Fatal(got)
	}
	if got := reserve(t, b, "a0", "last", quote); got.ID != denied.ID {
		t.Fatal(got)
	}
	var payments, events int
	if err := db.QueryRow("SELECT (SELECT count(*) FROM grump_payment),(SELECT count(*) FROM grump_event WHERE payment IS NOT NULL)").Scan(&payments, &events); err != nil || payments != 2 || events != 4 {
		t.Fatal(payments, events, err)
	}
	if err := a.Pause(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if got := reserve(t, b, "a1", "other", quote); got.State != "reserved" {
		t.Fatal(got)
	}
	if _, err := db.Exec("UPDATE grump_request_quota SET resets_at=now() WHERE actor='a0'"); err != nil {
		t.Fatal(err)
	}
	if got := reserve(t, b, "a0", "next", quote); got.State != "reserved" {
		t.Fatal(got)
	}
}

func TestRPCSlotsAndQuotas(t *testing.T) {
	db := testutil.DB(t)
	s := open(t, db, policy(1, 10))
	claim := func(payment string, actor any, want bool) time.Time {
		t.Helper()
		var lease sql.NullTime
		if err := db.QueryRow("SELECT grump_claim_rpc($1,$2)", payment, actor).Scan(&lease); err != nil || lease.Valid != want {
			t.Fatalf("claim %s valid=%v err=%v", payment, lease.Valid, err)
		}
		return lease.Time
	}
	old := claim("first", "a0", true)
	claim("first", "a0", false)
	claim("first", nil, false)
	for _, id := range []string{"second", "third", "fourth"} {
		claim(id, "a0", true)
	}
	claim("fifth", "a0", false)
	claim("worker", nil, true)
	claim("another-worker", nil, false)
	s.releaseRPC("first", old)
	next := claim("first", "a0", true)
	s.releaseRPC("first", old)
	claim("first", "a0", false)
	s.releaseRPC("first", next)
	if _, err := db.Exec("UPDATE grump_request_quota SET attempts=12 WHERE actor='a0' AND operation='rpc'"); err != nil {
		t.Fatal(err)
	}
	claim("other", "a0", false)
	lease := claim("other", "a1", true)
	s.releaseRPC("other", lease)
	if _, err := db.Exec("UPDATE grump_request_quota SET attempts=120 WHERE actor='' AND operation='rpc'"); err != nil {
		t.Fatal(err)
	}
	claim("other", "a1", false)
}

func TestLegacySignedReplay(t *testing.T) {
	s := open(t, testutil.DB(t), policy(1, 10))
	p := reserve(t, s, "a0", "legacy", testutil.Quote(1))
	calls := 0
	signer := signFunc(func(_ context.Context, a x402.Authorization) (string, error) {
		calls++
		return testutil.Signature(a), nil
	})
	signed, expected, err := s.Sign(t.Context(), "a0", p.ID, signer)
	if err != nil {
		t.Fatal(err)
	}
	// This is the persisted representation produced by the previous release.
	signed.State, signed.Reason = "unknown", "settlement_unconfirmed"
	if err := s.write(t.Context(), func(tx *sql.Tx) error { return s.transition(t.Context(), tx, signed, "a0") }); err != nil {
		t.Fatal(err)
	}
	if err := s.Pause(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Sign(t.Context(), "a0", p.ID, signer); !errors.Is(err, ErrState) {
		t.Fatal(err)
	}
	if err := s.Pause(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	got, header, err := s.Sign(t.Context(), "a0", p.ID, signer)
	if err != nil || got.State != "signed" || header != expected || calls != 1 {
		t.Fatalf("state=%s calls=%d err=%v", got.State, calls, err)
	}
}

func TestConcurrentReconcileSharesPaymentSlot(t *testing.T) {
	db := testutil.DB(t)
	cfg := policy(2, 10)
	first, second := open(t, db, cfg), open(t, db, cfg)
	p := reserve(t, first, "a0", "pending", testutil.Quote(1))
	entered := make(chan struct{})
	release, finish := context.WithCancel(t.Context())
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release.Done():
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	defer finish()
	chain := x402.RPC{URL: upstream.URL}
	done := make(chan error, 1)
	go func() { _, err := first.Reconcile(t.Context(), "a0", p.ID, "", chain); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("first check stopped before RPC: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first check did not reach provider")
	}
	if _, err := second.Reconcile(t.Context(), "a1", p.ID, "", chain); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if _, err := second.Reconcile(t.Context(), "a0", p.ID, "", chain); !errors.Is(err, ErrRateLimit) {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("duplicate provider call")
	}
	finish()
	if err := <-done; err == nil {
		t.Fatal("expected unavailable provider")
	}
}
