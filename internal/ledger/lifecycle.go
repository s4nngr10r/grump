package ledger

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"grump/internal/x402"
)

type Signer interface {
	Sign(context.Context, x402.Authorization) (string, error)
}

func (s *Store) Sign(ctx context.Context, agent, id string, signer Signer) (Payment, string, error) {
	if signer == nil {
		return Payment{}, "", ErrState
	}
	var p Payment
	claimed := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		p, err = scan(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM grump_payment WHERE agent=$1 AND id=$2", agent, id))
		if err != nil {
			return err
		}
		if allowed, err := signingOpen(ctx, tx, p.ValidBefore); err != nil {
			return err
		} else if !allowed {
			return ErrState
		}
		var currentPolicy bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM grump_event e JOIN grump_policy p ON p.version=e.version WHERE e.payment=$1 AND e.state='reserved' AND e.seq > coalesce((SELECT max(seq) FROM grump_event WHERE state='policy_updated'),0))`, id).Scan(&currentPolicy); err != nil {
			return err
		}
		if !currentPolicy {
			return ErrState
		}
		switch p.State {
		case "unknown":
			// Older ledgers may have demoted a signed payment during reconciliation.
			if p.signature == "" || !p.authorization(s.policy.Payer).Verify(p.signature) {
				return ErrState
			}
			p.State, p.Reason = "signed", ""
			return s.transition(ctx, tx, p, agent)
		case "signed":
			return nil
		case "reserved":
			// Commit uncertainty before calling the signer. A retry never makes a second call.
			claimed = true
			p.State, p.Reason = "unknown", "signing_unconfirmed"
			return s.transition(ctx, tx, p, agent)
		default:
			return ErrState
		}
	})
	if err != nil {
		return p, "", err
	}
	if claimed {
		authorization := p.authorization(s.policy.Payer)
		sig, err := signer.Sign(ctx, authorization)
		if err != nil || !authorization.Verify(sig) {
			return p, "", errors.New("signer outcome unconfirmed")
		}
		var allowed bool
		err = s.write(ctx, func(tx *sql.Tx) error {
			current, err := scan(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM grump_payment WHERE id=$1", id))
			if err != nil {
				return err
			}
			if current.State != "unknown" {
				return ErrState
			}
			current.signature, current.State, current.Reason = sig, "signed", ""
			if err := s.transition(ctx, tx, current, agent); err != nil {
				return err
			}
			p = current
			allowed, err = signingOpen(ctx, tx, p.ValidBefore)
			if err == nil && allowed {
				err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM grump_event WHERE state='policy_updated' AND seq > (SELECT max(seq) FROM grump_event WHERE payment=$1 AND state='reserved'))`, id).Scan(&allowed)
			}
			return err
		})
		if err != nil {
			return p, "", err
		}
		if !allowed {
			return p, "", ErrState
		}
	}
	header, err := p.Intent.SignatureHeader(p.authorization(s.policy.Payer), p.signature)
	return p, header, err
}

func signingOpen(ctx context.Context, tx *sql.Tx, deadline int64) (bool, error) {
	var allowed bool
	err := tx.QueryRowContext(ctx, "SELECT NOT paused AND extract(epoch FROM clock_timestamp()) < $1::bigint FROM grump_policy", deadline).Scan(&allowed)
	return allowed, err
}

func (s *Store) transition(ctx context.Context, tx *sql.Tx, p Payment, actor string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE grump_payment SET state=$2,reason=$3,signature=$4,tx_hash=$5,settled_at=CASE WHEN $2='settled' THEN to_timestamp($6::bigint) ELSE settled_at END WHERE id=$1", p.ID, p.State, p.Reason, p.signature, p.TxHash, p.settledAt); err != nil {
		return err
	}
	if p.State == "settled" || p.State == "expired" {
		settled := int64(0)
		if p.State == "settled" {
			settled = p.Amount
		}
		if _, err := tx.ExecContext(ctx, `UPDATE grump_exposure e SET reserved=e.reserved-$2,settled=e.settled+$3
          FROM grump_scope s WHERE s.payment=$1 AND s.scope=e.scope`, p.ID, p.Amount, settled); err != nil {
			return err
		}
		if settled > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO grump_daily(scope,day,settled)
              SELECT scope,(to_timestamp($3::bigint) AT TIME ZONE 'UTC')::date,$2 FROM grump_scope WHERE payment=$1
              ON CONFLICT(scope,day) DO UPDATE SET settled=grump_daily.settled+excluded.settled`, p.ID, settled, p.settledAt); err != nil {
				return err
			}
		}
	}
	return s.event(ctx, tx, p.ID, actor, p.State, p.Reason)
}

const expiryBatch = 16

func (s *Store) expireUnsigned(ctx context.Context) (int, error) {
	var due []Payment
	err := s.write(ctx, func(tx *sql.Tx) error {
		// Sign moves a reservation to unknown under this same lock before contacting the signer.
		rows, err := tx.QueryContext(ctx, "SELECT "+columns+` FROM grump_payment
 WHERE state='reserved' AND valid_before <= floor(extract(epoch FROM statement_timestamp()))::bigint
 ORDER BY reconcile_after,id LIMIT $1`, expiryBatch)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scan(rows)
			if err != nil {
				return err
			}
			due = append(due, p)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, p := range due {
			p.State, p.Reason = "expired", "unsigned_expired"
			if err := s.transition(ctx, tx, p, "reconciler"); err != nil {
				return err
			}
		}
		return nil
	})
	return len(due), err
}

// Reconcile trusts only finalized Base evidence obtained by the configured RPC.
func (s *Store) Reconcile(ctx context.Context, agent, id, hash string, chain x402.RPC) (Payment, error) {
	if hash != "" && !x402.ValidHash(hash) {
		return Payment{}, ErrInput
	}
	p, err := s.Get(ctx, agent, id)
	if err != nil {
		return p, err
	}
	switch p.State {
	case "settled", "expired":
		return p, nil
	case "reserved", "signed", "unknown":
	default:
		return p, ErrState
	}
	var lease sql.NullTime
	if err := s.db.QueryRowContext(ctx, "SELECT grump_claim_rpc($1,$2)", id, agent).Scan(&lease); err != nil {
		return p, err
	}
	if !lease.Valid {
		return p, ErrRateLimit
	}
	defer s.releaseRPC(id, lease.Time)
	call, cancel := context.WithTimeout(ctx, 32*time.Second)
	defer cancel()
	evidence, err := chain.Outcome(call, p.authorization(s.policy.Payer), hash)
	if err != nil {
		return p, err
	}
	return s.applyOutcome(ctx, p, agent, hash, evidence)
}

func (s *Store) applyOutcome(ctx context.Context, p Payment, actor, hash string, evidence x402.Evidence) (Payment, error) {
	id := p.ID
	state, reason := evidence.State, evidence.Reason
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		p, err = scan(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM grump_payment WHERE id=$1", id))
		if err != nil {
			return err
		}
		if p.State == "settled" || p.State == "expired" {
			return nil
		}
		if state == "unknown" && p.State != "unknown" {
			return nil
		}
		if p.State == state && p.Reason == reason {
			return nil
		}
		p.State, p.Reason = state, reason
		if state == "settled" {
			p.TxHash, p.settledAt = hash, evidence.SettledAt
		}
		return s.transition(ctx, tx, p, actor)
	})
	return p, err
}
