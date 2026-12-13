package ledger

import (
	"context"
	"encoding/json"
)

type Exposure struct {
	Scope     string      `json:"scope"`
	Budget    int64       `json:"budget"`
	Settled   json.Number `json:"settled"`
	Reserved  json.Number `json:"reserved"`
	Available json.Number `json:"available"`
	Currency  string      `json:"currency"`
	Decimals  int         `json:"decimals"`
	Period    string      `json:"period"`
}

func (s *Store) Exposure(ctx context.Context, scope string) (Exposure, error) {
	if !identifier.MatchString(scope) {
		return Exposure{}, ErrInput
	}
	e := Exposure{Scope: scope, Currency: "USDC", Decimals: 6}
	err := s.db.QueryRowContext(ctx, `WITH config AS (
 SELECT document->'scopes'->$1::text AS p FROM grump_policy
 ), amounts AS (
 SELECT (p->>'Budget')::bigint AS budget,
 coalesce(nullif(p->>'BudgetPeriod',''),'cumulative') AS period,
 coalesce(x.reserved,0) AS reserved,
 CASE WHEN p->>'BudgetPeriod'='daily' THEN coalesce(d.settled,0) ELSE coalesce(x.settled,0) END AS settled
 FROM config LEFT JOIN grump_exposure x ON x.scope=$1
 LEFT JOIN grump_daily d ON d.scope=$1 AND d.day=(statement_timestamp() AT TIME ZONE 'UTC')::date
 WHERE p IS NOT NULL)
 SELECT budget,period,reserved::text,settled::text,greatest(0,budget-reserved-settled)::text FROM amounts`, scope).
		Scan(&e.Budget, &e.Period, &e.Reserved, &e.Settled, &e.Available)
	return e, err
}
