package ledger

import (
	"context"
	"encoding/json"
	"strconv"

	"grump/internal/x402"
)

type Payment struct {
	ID          string      `json:"id"`
	Agent       string      `json:"agent"`
	Amount      int64       `json:"amount"`
	State       string      `json:"state"`
	Reason      string      `json:"reason,omitempty"`
	Intent      x402.Intent `json:"intent"`
	Nonce       string      `json:"nonce"`
	ValidAfter  int64       `json:"valid_after"`
	ValidBefore int64       `json:"valid_before"`
	TxHash      string      `json:"tx_hash,omitempty"`
	signature   string
	settledAt   int64
}

const columns = "id, agent, amount, state, reason, intent, nonce, valid_after, valid_before, tx_hash, signature"

func scan(row interface{ Scan(...any) error }) (p Payment, err error) {
	var raw []byte
	err = row.Scan(&p.ID, &p.Agent, &p.Amount, &p.State, &p.Reason, &raw, &p.Nonce, &p.ValidAfter, &p.ValidBefore, &p.TxHash, &p.signature)
	if err == nil {
		err = json.Unmarshal(raw, &p.Intent)
	}
	return
}

func (s *Store) Get(ctx context.Context, agent, id string) (Payment, error) {
	return scan(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM grump_payment WHERE agent=$1 AND id=$2", agent, id))
}

func (p Payment) authorization(payer string) x402.Authorization {
	return x402.Authorization{
		From: payer, To: p.Intent.Requirement.PayTo, Value: strconv.FormatInt(p.Amount, 10),
		ValidAfter: strconv.FormatInt(p.ValidAfter, 10), ValidBefore: strconv.FormatInt(p.ValidBefore, 10),
		Nonce: p.Nonce,
	}
}
