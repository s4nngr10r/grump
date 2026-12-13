package ledger

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
)

//go:embed sql/schema.sql
var schema string

//go:embed sql/reserve.sql
var reserveQuery string

//go:embed sql/request_limits.sql
var requestLimits string

var (
	ErrRateLimit = errors.New("request limit reached")
	ErrConflict  = errors.New("idempotency key already used for a different intent")
	ErrState     = errors.New("operation unavailable in current state")
	ErrInput     = errors.New("invalid input")
)

type Store struct {
	db           *sql.DB
	policy       Policy // Payer and scope topology are fixed for the lifetime of the ledger.
	active       atomic.Pointer[policySnapshot]
	reservations map[string]*reservationQueue
	reserveBatch *sql.Stmt
}

func Open(ctx context.Context, db *sql.DB, policy Policy) (*Store, error) {
	if err := policy.validate(); err != nil {
		return nil, err
	}
	s := &Store{db: db}
	err := s.write(ctx, func(tx *sql.Tx) error {
		var initialized bool
		if err := tx.QueryRowContext(ctx, `SELECT to_regclass('grump_policy') IS NOT NULL`).Scan(&initialized); err != nil {
			return err
		}
		if !initialized {
			if _, err := tx.ExecContext(ctx, schema); err != nil {
				return err
			}
			raw, err := json.Marshal(policy)
			if err != nil {
				return err
			}
			if len(raw) > MaxPolicyBytes {
				return ErrPolicyTooLarge
			}
			version := digest(raw)
			if _, err := tx.ExecContext(ctx, `INSERT INTO grump_policy_version(version,document) VALUES($1,$2)`, version, string(raw)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO grump_policy(singleton,version,document) VALUES(true,$1,$2)`, version, string(raw)); err != nil {
				return err
			}
		}

		// Install the tables and replacement procedure atomically for new and existing ledgers.
		var limitsInstalled bool
		if err := tx.QueryRowContext(ctx, "SELECT to_regclass('grump_request_quota') IS NOT NULL").Scan(&limitsInstalled); err != nil {
			return err
		}
		if !limitsInstalled {
			if _, err := tx.ExecContext(ctx, requestLimits+reserveQuery); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS grump_velocity_second ON grump_velocity(second)"); err != nil {
			return err
		}

		var current []byte
		var stored string
		if err := tx.QueryRowContext(ctx, "SELECT version,document FROM grump_policy").Scan(&stored, &current); err != nil {
			return fmt.Errorf("read grump schema: %w", err)
		}
		if len(current) == 0 {
			return errors.New("grump schema has no stored policy; start with an empty database")
		}
		if err := json.Unmarshal(current, &s.policy); err != nil {
			return err
		}
		if !sameTopology(policy, s.policy) {
			return errors.New("bootstrap YAML payer or scope topology differs from the ledger")
		}
		s.active.Store(&policySnapshot{stored, s.policy})
		return s.policy.validate()
	})
	if err != nil {
		return nil, err
	}
	s.reservations = make(map[string]*reservationQueue)
	for id, scope := range s.policy.Scopes {
		if scope.Kind == "organization" {
			s.reservations[id] = new(reservationQueue)
		}
	}
	s.reserveBatch, err = db.PrepareContext(ctx, "SELECT * FROM grump_reserve_batch($1)")
	return s, err
}

func (s *Store) write(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Policy and lifecycle writes take the exclusive side of the reservation gate.
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(74240202), set_config('grump.velocity_writer','1',true)"); err != nil {
		return err
	}
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Store) HasAgent(name string) bool { return s.policy.Scopes[name].Kind == "agent" }
