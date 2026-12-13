package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const reservationBatchSize = 16
const reservationQueueLimit = 1024

type reservationRequest struct {
	Position    int             `json:"ordinal"`
	Agent       string          `json:"agent"`
	Key         string          `json:"idem"`
	Fingerprint string          `json:"fingerprint"`
	Amount      int64           `json:"amount"`
	Recipient   string          `json:"recipient"`
	Intent      json.RawMessage `json:"intent"`
	ID          string          `json:"id"`
	Nonce       string          `json:"nonce"`
	TTL         int64           `json:"ttl"`
	Version     string          `json:"version"`
	Scopes      []string        `json:"scopes"`
	Denials     []string        `json:"denials"`
}

type reservationResult struct {
	state    string
	reason   string
	now      int64
	existing []byte
	version  string
	err      error
}

type reservationJob struct {
	ctx     context.Context
	request reservationRequest
	done    chan reservationResult
}

type reservationQueue struct {
	mu      sync.Mutex
	pending []reservationJob
	running bool
}

func (s *Store) submitReservation(ctx context.Context, request reservationRequest) reservationResult {
	if err := ctx.Err(); err != nil {
		return reservationResult{err: err}
	}
	root := request.Scopes[len(request.Scopes)-1]
	queue := s.reservations[root]
	done := make(chan reservationResult, 1)
	queue.mu.Lock()
	if len(queue.pending) >= reservationQueueLimit {
		queue.mu.Unlock()
		return reservationResult{err: errors.New("reservation queue is full")}
	}
	queue.pending = append(queue.pending, reservationJob{ctx, request, done})
	if !queue.running {
		queue.running = true
		go s.drainReservations(queue)
	}
	queue.mu.Unlock()

	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		return reservationResult{err: ctx.Err()}
	}
}

func (s *Store) drainReservations(queue *reservationQueue) {
	for {
		var batch [reservationBatchSize]reservationJob
		queue.mu.Lock()
		if len(queue.pending) == 0 {
			queue.running = false
			queue.mu.Unlock()
			return
		}
		n := copy(batch[:], queue.pending)
		clear(queue.pending[:n])
		queue.pending = queue.pending[n:]
		queue.mu.Unlock()

		requests := make([]reservationRequest, 0, n)
		recipients := make([]chan reservationResult, 0, n)
		for _, job := range batch[:n] {
			if job.ctx.Err() != nil {
				continue
			}
			job.request.Position = len(requests)
			requests = append(requests, job.request)
			recipients = append(recipients, job.done)
		}
		if len(requests) == 0 {
			continue
		}
		results, err := s.executeReservations(requests)
		for i, recipient := range recipients {
			if err != nil {
				recipient <- reservationResult{err: err}
			} else {
				recipient <- results[i]
			}
		}
	}
}

func (s *Store) executeReservations(requests []reservationRequest) ([]reservationResult, error) {
	raw, err := json.Marshal(requests)
	if err != nil {
		return nil, err
	}
	// Once submitted, a batch commits or rolls back together. Callers that
	// disconnect can look up the outcome by retrying with the same idempotency key.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := s.reserveBatch.QueryContext(ctx, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := make([]reservationResult, len(requests))
	for rows.Next() {
		var i int
		var result reservationResult
		if err := rows.Scan(&i, &result.state, &result.reason, &result.now, &result.existing, &result.version); err != nil {
			return nil, err
		}
		if i < 0 || i >= len(results) || results[i].state != "" {
			return nil, errors.New("invalid reservation batch result")
		}
		results[i] = result
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, result := range results {
		if result.state == "" {
			return nil, errors.New("incomplete reservation batch result")
		}
	}
	return results, nil
}
