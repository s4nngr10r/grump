package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"grump/internal/testutil"
	"grump/internal/x402"
)

func policy(n int, budget int64) Policy {
	p := Policy{Payer: testutil.Payer, Scopes: map[string]Scope{}}
	scope := Scope{Kind: "organization", Budget: budget, MaxPayment: budget, Pending: budget, PerMinute: 10000, Recipients: []string{testutil.Recipient}}
	p.Scopes["org"] = scope
	scope.Kind, scope.Parent = "project", "org"
	p.Scopes["project"] = scope
	scope.Kind, scope.Parent = "workflow", "project"
	p.Scopes["workflow"] = scope
	scope.Kind, scope.Parent = "agent", "workflow"
	for i := range n {
		p.Scopes[fmt.Sprintf("a%d", i)] = scope
	}
	return p
}

func open(t testing.TB, db *sql.DB, p Policy) *Store {
	t.Helper()
	s, err := Open(context.Background(), db, p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func reserve(t testing.TB, s *Store, agent, key string, i x402.Intent) Payment {
	t.Helper()
	p, err := s.Reserve(context.Background(), agent, key, i)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type signFunc func(context.Context, x402.Authorization) (string, error)

func (s signFunc) Sign(ctx context.Context, a x402.Authorization) (string, error) { return s(ctx, a) }
