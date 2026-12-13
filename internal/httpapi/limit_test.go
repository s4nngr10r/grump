package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"grump/internal/httpapi"
	"grump/internal/testutil"
	"grump/internal/x402"
)

func TestHTTPAdmissionLimits(t *testing.T) {
	db := testutil.DB(t)
	s := open(t, db, policy(1, 10))
	intent := testutil.Quote(1)
	p, err := s.Reserve(t.Context(), "a0", "first", intent)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE grump_request_quota SET attempts=10000 WHERE actor='a0'; INSERT INTO grump_request_quota VALUES ('a0','rpc',now()+interval '1 minute',12)")
	if err != nil {
		t.Fatal(err)
	}
	api := httpapi.API{Store: s, Agents: map[string]string{"a0": tokenA}, Operator: "private-operator-token", Chain: x402.RPC{URL: "http://127.0.0.1:1"}}
	h, err := api.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1/payments", `{"payment_required":"` + testutil.Challenge(intent) + `"}`},
		{"/v1/payments/" + p.ID + "/reconcile", "{}"},
	} {
		r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+tokenA)
		r.Header.Set("Idempotency-Key", "new")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("%s status=%d", tc.path, w.Code)
		}
	}
}
