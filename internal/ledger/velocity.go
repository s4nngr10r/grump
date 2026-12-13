package ledger

import (
	"context"
	"database/sql"
	"log"
	"time"
)

const velocityBatch = 4096

func (s *Store) pruneVelocity(ctx context.Context) (int64, error) {
	var count int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		// Use the reservation clock and lock so an in-flight decision keeps its full window.
		result, err := tx.ExecContext(ctx, `DELETE FROM grump_velocity WHERE ctid IN (
            SELECT ctid FROM grump_velocity
            WHERE second <= floor(extract(epoch FROM statement_timestamp()))::bigint - 60
            ORDER BY second LIMIT $1
        )`, velocityBatch)
		if err != nil {
			return err
		}
		count, err = result.RowsAffected()
		return err
	})
	return count, err
}

func (s *Store) RunCleanup(ctx context.Context) {
	for ctx.Err() == nil {
		expired, expiryErr := s.expireUnsigned(ctx)
		if expiryErr != nil && ctx.Err() == nil {
			log.Printf("unsigned expiry failed (%T)", expiryErr)
		}
		n, err := s.pruneVelocity(ctx)
		delay := time.Minute
		if err != nil && ctx.Err() == nil {
			log.Printf("velocity cleanup failed (%T)", err)
		}
		if (expiryErr == nil && expired == expiryBatch) || (err == nil && n == velocityBatch) {
			delay = 250 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
