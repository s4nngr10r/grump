package httpapi_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"grump/internal/ledger"
	"grump/internal/testutil"
)

const tokenA = "test-credential-agent-a"
const tokenB = "test-credential-agent-b"

func policy(n int, budget int64) ledger.Policy {
	p := ledger.Policy{Payer: testutil.Payer, Scopes: map[string]ledger.Scope{}}
	scope := ledger.Scope{Kind: "organization", Budget: budget, MaxPayment: budget, Pending: budget, PerMinute: 10000, Recipients: []string{testutil.Recipient}}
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

func open(t testing.TB, db *sql.DB, p ledger.Policy) *ledger.Store {
	t.Helper()
	s, err := ledger.Open(context.Background(), db, p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
