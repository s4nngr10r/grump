package httpapi_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"grump/internal/httpapi"
	"grump/internal/ledger"
	"grump/internal/testutil"
	"grump/internal/x402"
)

func TestIntegrationHTTP(t *testing.T) {
	db := testutil.DB(t)
	s := open(t, db, policy(2, 100))
	var calls atomic.Int64
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			PrimaryType string
			Domain      struct {
				ChainID           int
				VerifyingContract string
				Name              string
				Version           string
			}
			Message x402.Authorization
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
			request.PrimaryType != "TransferWithAuthorization" || request.Domain.ChainID != 8453 ||
			request.Domain.VerifyingContract != x402.Asset || request.Domain.Name != "USD Coin" || request.Domain.Version != "2" ||
			request.Message.To != testutil.Recipient || request.Message.Value != "100" || r.Header.Get("Authorization") != "Bearer local-signer-token" {
			t.Errorf("unexpected signer request %+v", request)
			w.WriteHeader(400)
			return
		}
		calls.Add(1)
		json.NewEncoder(w).Encode(map[string]string{"signature": testutil.Signature(request.Message)})
	}))
	defer signer.Close()
	api := httpapi.API{Store: s, Signer: x402.RemoteSigner{URL: signer.URL, Token: "local-signer-token"}, Agents: map[string]string{"a0": tokenA, "a1": tokenB}, Operator: "test-operator-credential"}
	request := func(method, path, token, key string, v any, status int) *httptest.ResponseRecorder {
		t.Helper()
		handler, err := api.Handler()
		if err != nil {
			t.Fatal(err)
		}
		var body io.Reader
		switch v := v.(type) {
		case nil:
		case io.Reader:
			body = v
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.NewReader(raw)
		}
		r := httptest.NewRequest(method, path, body)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, status, w.Body)
		}
		return w
	}
	txHash := "0x" + strings.Repeat("b", 64)
	offer := testutil.Quote(100)
	merchant := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("PAYMENT-SIGNATURE")
		if header == "" {
			i := offer
			i.Resource = "https://" + r.Host + r.URL.Path
			w.Header().Set("PAYMENT-REQUIRED", testutil.Challenge(i))
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		var p struct {
			Version int `json:"x402Version"`
			Payload struct {
				Authorization x402.Authorization
				Signature     string
			}
		}
		raw, err := base64.StdEncoding.DecodeString(header)
		if err != nil || json.Unmarshal(raw, &p) != nil || p.Version != 2 ||
			p.Payload.Authorization.Value != "100" || p.Payload.Authorization.To != testutil.Recipient ||
			!p.Payload.Authorization.Verify(p.Payload.Signature) {
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		settlement, _ := json.Marshal(map[string]any{"success": true, "transaction": txHash, "network": x402.Network, "payer": testutil.Payer})
		w.Header().Set("PAYMENT-RESPONSE", base64.StdEncoding.EncodeToString(settlement))
		w.WriteHeader(http.StatusOK)
	}))
	defer merchant.Close()
	initial, err := merchant.Client().Get(merchant.URL + "/data")
	if err != nil {
		t.Fatal(err)
	}
	initial.Body.Close()
	if initial.StatusCode != 402 {
		t.Fatal(initial.Status)
	}
	in := map[string]any{"payment_required": initial.Header.Get("PAYMENT-REQUIRED")}
	response := request("POST", "/v1/payments", tokenA, "demo", in, 200)
	var p ledger.Payment
	if err := json.Unmarshal(response.Body.Bytes(), &p); err != nil || p.State != "reserved" {
		t.Fatal(p, err)
	}
	path := "/v1/payments/" + p.ID
	request("GET", path, tokenB, "", nil, 404)
	request("POST", path+"/sign", tokenB, "", nil, 404)
	request("POST", "/v1/payments", tokenB, "blocked", in, 422)
	for _, body := range []any{
		map[string]any{"amount": 999, "payTo": tokenB, "digest": "arbitrary"},
		json.RawMessage("null"),
		io.NopCloser(strings.NewReader(" ")),
	} {
		w := request("POST", path+"/sign", tokenA, "", body, 400)
		if w.Header().Get("PAYMENT-SIGNATURE") != "" {
			t.Fatal("rejected request returned a signature")
		}
	}
	unchanged, err := s.Get(t.Context(), "a0", p.ID)
	if err != nil || unchanged.State != "reserved" || calls.Load() != 0 {
		t.Fatalf("invalid body affected payment or signer: state=%s calls=%d err=%v", unchanged.State, calls.Load(), err)
	}
	first := request("POST", path+"/sign", tokenA, "", nil, 200).Header().Get("PAYMENT-SIGNATURE")
	api.Chain = testutil.MockChain(t, p.ValidAfter, p.ValidBefore, p.Amount, p.Nonce, "pending")
	pending := request("POST", path+"/reconcile", tokenA, "", map[string]string{}, 200)
	if err := json.Unmarshal(pending.Body.Bytes(), &p); err != nil || p.State != "signed" {
		t.Fatal(p.State, err)
	}
	second := request("POST", path+"/sign", tokenA, "", nil, 200).Header().Get("PAYMENT-SIGNATURE")
	if first == "" || second != first || calls.Load() != 1 {
		t.Fatal("sign response was not idempotent")
	}
	var payload struct {
		Version int `json:"x402Version"`
		Payload struct {
			Authorization x402.Authorization
			Signature     string
		}
	}
	raw, err := base64.StdEncoding.DecodeString(first)
	if err != nil || json.Unmarshal(raw, &payload) != nil || payload.Version != 2 ||
		payload.Payload.Authorization.Nonce != p.Nonce || !payload.Payload.Authorization.Verify(payload.Payload.Signature) {
		t.Fatal("invalid x402 payment signature envelope")
	}
	purchase, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.Intent.Resource, nil)
	if err != nil {
		t.Fatal(err)
	}
	purchase.Header.Set("PAYMENT-SIGNATURE", first)
	paid, err := merchant.Client().Do(purchase)
	if err != nil {
		t.Fatal(err)
	}
	paid.Body.Close()
	raw, err = base64.StdEncoding.DecodeString(paid.Header.Get("PAYMENT-RESPONSE"))
	var settlement struct{ Transaction string }
	if paid.StatusCode != 200 || err != nil || json.Unmarshal(raw, &settlement) != nil || settlement.Transaction != txHash {
		t.Fatal("merchant did not report settlement")
	}
	api.Chain = testutil.MockChain(t, p.ValidAfter, p.ValidBefore, p.Amount, p.Nonce, "settle")
	response = request("POST", path+"/reconcile", tokenA, "", map[string]string{"transaction": settlement.Transaction}, 200)
	if err := json.Unmarshal(response.Body.Bytes(), &p); err != nil || p.State != "settled" {
		t.Fatal(p, err)
	}
	request("POST", "/v1/payments", tokenB, "still-blocked", in, 422)
	request("GET", "/v1/audit", tokenA, "", nil, 401)
	request("GET", "/v1/audit", api.Operator, "", nil, 200)
	t.Log("x402 challenge → reserve → external signer → replay same authorization → finalized receipt → settled")
}

func TestSeparatedHTTPListeners(t *testing.T) {
	api := httpapi.API{Store: open(t, testutil.DB(t), policy(1, 5)), Agents: map[string]string{"a0": tokenA}, Operator: "test-operator-credential"}
	agent, operator, err := api.Handlers()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		handler           http.Handler
		method, path, key string
		status            int
	}{
		{agent, "GET", "/v1/audit", api.Operator, 404},
		{agent, "PUT", "/v1/circuit-breaker", api.Operator, 404},
		{operator, "GET", "/v1/audit", tokenA, 401},
		{operator, "GET", "/v1/audit", api.Operator, 200},
		{operator, "POST", "/v1/payments/unknown/sign", tokenA, 404},
		{agent, "POST", "/v1/payments/unknown/sign", api.Operator, 401},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.key)
		res := httptest.NewRecorder()
		tc.handler.ServeHTTP(res, req)
		if res.Code != tc.status {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, res.Code, tc.status)
		}
	}
}
