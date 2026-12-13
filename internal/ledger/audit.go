package ledger

import (
	"context"
	"database/sql"
	"encoding/json"

	"grump/internal/x402"
)

type Event struct {
	Sequence int64        `json:"sequence"`
	Payment  string       `json:"payment,omitempty"`
	Actor    string       `json:"actor"`
	Policy   string       `json:"policy"`
	State    string       `json:"state"`
	Detail   string       `json:"detail,omitempty"`
	At       string       `json:"at"`
	Intent   *x402.Intent `json:"intent,omitempty"`
}

func (s *Store) Audit(ctx context.Context, after int64) ([]Event, error) {
	result := []Event{}
	// Let in-flight writers finish before issuing a cursor past their sequence numbers.
	err := s.write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT e.seq,coalesce(e.payment,''),e.actor,e.version,e.state,e.detail,e.at::text,p.intent
 FROM grump_event e LEFT JOIN grump_payment p ON p.id=e.payment WHERE e.seq>$1 ORDER BY e.seq LIMIT 100`, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e Event
			var raw []byte
			if err := rows.Scan(&e.Sequence, &e.Payment, &e.Actor, &e.Policy, &e.State, &e.Detail, &e.At, &raw); err != nil {
				return err
			}
			if len(raw) > 0 {
				e.Intent = new(x402.Intent)
				if err := json.Unmarshal(raw, e.Intent); err != nil {
					return err
				}
			}
			result = append(result, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) event(ctx context.Context, tx *sql.Tx, id any, actor, state, detail string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO grump_event(payment,actor,version,state,detail) SELECT $1,$2,version,$3,$4 FROM grump_policy", id, actor, state, detail)
	return err
}
