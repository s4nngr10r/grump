package httpapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"grump/internal/httpapi"
	"grump/internal/ledger"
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

func TestPolicyHTTPRoundTrip(t *testing.T) {
	config := policy(1000, 10)
	s := open(t, testutil.DB(t), config)
	api := httpapi.API{Store: s, Agents: map[string]string{"a0": tokenA}, Operator: "private-operator-token"}
	agent, operator, err := api.Handlers()
	if err != nil {
		t.Fatal(err)
	}
	request := func(h http.Handler, method, path, token string, body []byte, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.ContentLength = -1 // Exercise the streaming limit even without a length header.
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w.Body.Bytes()
	}
	const path = "/v1/policy"
	body := request(operator, "GET", path, api.Operator, nil, 200)
	if len(body) <= 64<<10 {
		t.Fatal("fixture fits the small-request limit")
	}
	request(operator, "PUT", path, api.Operator, body, 200)
	var edit struct {
		Policy  ledger.Policy `json:"policy"`
		Version string        `json:"version"`
	}
	if err := json.Unmarshal(body, &edit); err != nil {
		t.Fatal(err)
	}
	scope := edit.Policy.Scopes["a999"]
	scope.Budget = 9
	edit.Policy.Scopes["a999"] = scope
	data, err := json.Marshal(edit)
	if err != nil {
		t.Fatal(err)
	}
	request(operator, "PUT", path, api.Operator, data, 200)
	stored, version, err := s.Policy(t.Context())
	if err != nil || stored.Scopes["a999"].Budget != 9 || version == edit.Version {
		t.Fatal(version, err)
	}

	padded := append(data, bytes.Repeat([]byte(" "), ledger.MaxPolicyBytes)...)
	request(operator, "PUT", path, api.Operator, padded, 413)
	request(agent, "POST", "/v1/payments", tokenA, append([]byte("{}"), bytes.Repeat([]byte(" "), 64<<10)...), 413)
	request(operator, "PUT", path, api.Operator, []byte(`{"unexpected":1}`), 400)
}
