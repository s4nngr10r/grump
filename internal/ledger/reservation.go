package ledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"

	"grump/internal/x402"
)

func (s *Store) Reserve(ctx context.Context, agent, key string, intent x402.Intent) (Payment, error) {
	if s.policy.Scopes[agent].Kind != "agent" || !identifier.MatchString(key) {
		return Payment{}, ErrInput
	}
	amount, err := intent.Validate()
	if err != nil {
		return Payment{}, err
	}
	raw, err := json.Marshal(intent)
	if err != nil {
		return Payment{}, err
	}
	fingerprint := digest(raw)
	scopes := make([]string, 0, 4)
	for scope := agent; scope != ""; scope = s.policy.Scopes[scope].Parent {
		scopes = append(scopes, scope)
	}
	id := hex.EncodeToString(randBytes(16))
	nonce := "0x" + hex.EncodeToString(randBytes(32))
	for range 3 {
		snapshot := s.active.Load()
		reasons := make([]string, len(scopes))
		for i, scope := range scopes {
			reasons[i] = check(snapshot.policy.Scopes[scope], amount, intent)
		}
		result := s.submitReservation(ctx, reservationRequest{
			Agent: agent, Key: key, Fingerprint: fingerprint, Amount: amount, Recipient: intent.Requirement.PayTo,
			Intent: raw, ID: id, Nonce: nonce, TTL: intent.Requirement.MaxTimeoutSeconds, Version: snapshot.version,
			Scopes: scopes, Denials: reasons,
		})
		if result.err != nil {
			return Payment{}, result.err
		}

		switch result.state {
		case "existing":
			var prior Payment
			err := json.Unmarshal(result.existing, &prior)
			return prior, err
		case "throttled":
			return Payment{}, ErrRateLimit
		case "conflict":
			return Payment{}, ErrConflict
		case "refresh":
			if err := s.refreshPolicy(ctx, result.version); err != nil {
				return Payment{}, err
			}
		case "reserved", "rejected":
			return Payment{ID: id, Agent: agent, Amount: amount, Intent: intent, State: result.state, Reason: result.reason, Nonce: nonce,
				ValidAfter: result.now - 1, ValidBefore: result.now + intent.Requirement.MaxTimeoutSeconds}, nil
		default:
			return Payment{}, errors.New("unrecognized reservation result")
		}
	}
	return Payment{}, errors.New("policy changed during reservation")
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}
