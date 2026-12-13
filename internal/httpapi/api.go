package httpapi

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"grump/internal/ledger"
	"grump/internal/x402"
)

const smallBodyLimit = 64 << 10

type API struct {
	Store    *ledger.Store
	Signer   ledger.Signer
	Chain    x402.RPC
	Agents   map[string]string
	Operator string
}

func (a API) Handler() (http.Handler, error) {
	agent, _, err := a.handlers(true)
	return agent, err
}

// Handlers keeps the operator surface off the agent listener in isolated deployments.
func (a API) Handlers() (agent, operator *http.ServeMux, err error) {
	return a.handlers(false)
}

func (a API) handlers(combined bool) (agent, operator *http.ServeMux, err error) {
	if len(a.Operator) < 16 || len(a.Agents) == 0 {
		return nil, nil, ledger.ErrInput
	}
	seen := map[string]bool{a.Operator: true}
	for agent, key := range a.Agents {
		if len(key) < 16 || seen[key] || !a.Store.HasAgent(agent) {
			return nil, nil, ledger.ErrInput
		}
		seen[key] = true
	}
	agent = http.NewServeMux()
	operator = agent
	if !combined {
		operator = http.NewServeMux()
	}
	agent.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := a.Store.Ping(r.Context()); err != nil {
			writeJSON(w, 503, map[string]string{"error": "ledger_unavailable"})
			return
		}
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})
	agent.HandleFunc("POST /v1/payments", a.agent(func(w http.ResponseWriter, r *http.Request, agent string) {
		var body struct {
			Challenge string `json:"payment_required"`
			Choice    int    `json:"choice"`
		}
		if !readJSON(w, r, &body, smallBodyLimit) {
			return
		}
		i, err := x402.DecodeChallenge(body.Challenge, body.Choice)
		if err != nil {
			apiError(w, err)
			return
		}
		p, err := a.Store.Reserve(r.Context(), agent, r.Header.Get("Idempotency-Key"), i)
		if err != nil {
			apiError(w, err)
			return
		}
		status := 200
		if p.State == "rejected" {
			status = 422
		}
		writeJSON(w, status, p)
	}))
	agent.HandleFunc("GET /v1/payments/{id}", a.agent(func(w http.ResponseWriter, r *http.Request, agent string) {
		p, err := a.Store.Get(r.Context(), agent, r.PathValue("id"))
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, 200, p)
	}))
	agent.HandleFunc("POST /v1/payments/{id}/sign", a.agent(func(w http.ResponseWriter, r *http.Request, agent string) {
		var firstByte [1]byte
		if _, err := io.ReadFull(r.Body, firstByte[:]); err != io.EOF {
			apiError(w, ledger.ErrInput)
			return
		}
		p, header, err := a.Store.Sign(r.Context(), agent, r.PathValue("id"), a.Signer)
		if err != nil {
			apiError(w, err)
			return
		}
		w.Header().Set("PAYMENT-SIGNATURE", header)
		writeJSON(w, 200, p)
	}))
	agent.HandleFunc("POST /v1/payments/{id}/reconcile", a.agent(func(w http.ResponseWriter, r *http.Request, agent string) {
		if a.Chain.URL == "" {
			apiError(w, ledger.ErrState)
			return
		}
		var body struct {
			Hash string `json:"transaction"`
		}
		if !readJSON(w, r, &body, smallBodyLimit) {
			return
		}
		p, err := a.Store.Reconcile(r.Context(), agent, r.PathValue("id"), body.Hash, a.Chain)
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, 200, p)
	}))
	operator.HandleFunc("PUT /v1/circuit-breaker", a.operator(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Paused *bool `json:"paused"`
		}
		if !readJSON(w, r, &body, smallBodyLimit) {
			return
		}
		if body.Paused == nil {
			apiError(w, ledger.ErrInput)
			return
		}
		if err := a.Store.Pause(r.Context(), *body.Paused); err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, 200, body)
	}))
	operator.HandleFunc("GET /v1/audit", a.operator(func(w http.ResponseWriter, r *http.Request) {
		after := int64(0)
		if q := r.URL.Query().Get("after"); q != "" {
			var err error
			after, err = strconv.ParseInt(q, 10, 64)
			if err != nil || after < 0 {
				apiError(w, ledger.ErrInput)
				return
			}
		}
		events, err := a.Store.Audit(r.Context(), after)
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, 200, events)
	}))
	operator.HandleFunc("GET /v1/exposure", a.operator(func(w http.ResponseWriter, r *http.Request) {
		scope := r.URL.Query().Get("scope")
		value, err := a.Store.Exposure(r.Context(), scope)
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, 200, value)
	}))
	operator.HandleFunc("GET /v1/policy", a.operator(func(w http.ResponseWriter, r *http.Request) {
		policy, version, err := a.Store.Policy(r.Context())
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"version": version, "policy": policy})
	}))
	operator.HandleFunc("PUT /v1/policy", a.operator(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Version string        `json:"version"`
			Policy  ledger.Policy `json:"policy"`
		}
		limit, err := a.Store.PolicyRequestLimit(r.Context())
		if err != nil {
			apiError(w, err)
			return
		}
		if !readJSON(w, r, &body, limit) {
			return
		}
		version, err := a.Store.UpdatePolicy(r.Context(), body.Version, body.Policy)
		if err != nil {
			apiError(w, err)
			return
		}
		writeJSON(w, 200, map[string]string{"version": version})
	}))
	return agent, operator, nil
}

func token(r *http.Request, key string) bool {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(value), []byte(key)) == 1
}

func (a API) agent(f func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for agent, key := range a.Agents {
			if token(r, key) {
				f(w, r, agent)
				return
			}
		}
		writeJSON(w, 401, map[string]string{"error": "unauthorized"})
	}
}

func (a API) operator(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token(r, a.Operator) {
			f(w, r)
			return
		}
		writeJSON(w, 401, map[string]string{"error": "unauthorized"})
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, target any, limit int64) bool {
	if r.ContentLength > limit {
		apiError(w, &http.MaxBytesError{Limit: limit})
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	d.DisallowUnknownFields()
	err := d.Decode(target)
	if err == nil {
		err = d.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	var oversized *http.MaxBytesError
	if errors.As(err, &oversized) {
		apiError(w, err)
	} else {
		apiError(w, ledger.ErrInput)
	}
	return false
}

func apiError(w http.ResponseWriter, err error) {
	var oversized *http.MaxBytesError
	switch {
	case errors.Is(err, ledger.ErrInput), errors.Is(err, x402.ErrInput):
		writeJSON(w, 400, map[string]string{"error": "invalid_input"})
	case errors.Is(err, ledger.ErrPolicyTooLarge), errors.As(err, &oversized):
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "payload_too_large"})
	case errors.Is(err, ledger.ErrRateLimit):
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
	case errors.Is(err, ledger.ErrConflict):
		writeJSON(w, 409, map[string]string{"error": "idempotency_conflict"})
	case errors.Is(err, ledger.ErrState):
		writeJSON(w, 409, map[string]string{"error": "operation_unavailable"})
	case errors.Is(err, sql.ErrNoRows):
		writeJSON(w, 404, map[string]string{"error": "not_found"})
	default:
		// Keep upstream URLs and authorization material out of response and shared logs.
		log.Printf("grump operation failed (%T)", err)
		writeJSON(w, 503, map[string]string{"error": "operation_failed"})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
