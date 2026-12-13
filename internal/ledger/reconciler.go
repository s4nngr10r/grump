package ledger

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"grump/internal/x402"
)

func (s *Store) RunReconciler(ctx context.Context, chain x402.RPC) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		for range 16 {
			if ctx.Err() != nil {
				return
			}
			worked, err := s.reconcileNext(ctx, chain)
			if err != nil {
				log.Printf("automatic reconciliation failed (%T)", err)
			}
			if !worked {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Store) reconcileNext(ctx context.Context, chain x402.RPC) (bool, error) {
	// The lease survives a restart and is longer than the RPC deadline.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	p, err := scan(tx.QueryRowContext(ctx, `UPDATE grump_payment p SET reconcile_after=clock_timestamp()+interval '2 minutes'
 WHERE id=(SELECT id FROM grump_payment WHERE state IN ('reserved','unknown','signed')
  AND NOT EXISTS (SELECT 1 FROM grump_rpc_slot r WHERE r.payment=grump_payment.id AND r.lease_until>clock_timestamp())
  AND reconcile_after<=clock_timestamp() AND valid_before<=extract(epoch FROM clock_timestamp())
  ORDER BY reconcile_after,id LIMIT 1 FOR UPDATE SKIP LOCKED)
 RETURNING `+columns))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var lease sql.NullTime
	if err := tx.QueryRowContext(ctx, "SELECT grump_claim_rpc($1,NULL)", p.ID).Scan(&lease); err != nil {
		return false, err
	}
	if !lease.Valid {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	defer s.releaseRPC(p.ID, lease.Time)
	call, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	authorization := p.authorization(s.policy.Payer)
	evidence, err := chain.Outcome(call, authorization, "")
	if err != nil {
		return true, err
	}
	var hash string
	if evidence.State == "unknown" {
		hash, err = chain.FindTransfer(call, authorization)
		if err != nil || hash == "" {
			return true, err
		}
		evidence, err = chain.Outcome(call, authorization, hash)
		if err != nil || evidence.State != "settled" {
			return true, err
		}
	}
	_, err = s.applyOutcome(ctx, p, "reconciler", hash, evidence)
	return true, err
}

func (s *Store) releaseRPC(id string, deadline time.Time) {
	// Release even if the caller disconnected. An expired holder cannot release its successor.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, "UPDATE grump_rpc_slot SET payment=NULL,lease_until='-infinity' WHERE payment=$1 AND lease_until=$2", id, deadline); err != nil {
		log.Printf("RPC slot release failed (%T)", err)
	}
}
