package ledger

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"grump/internal/x402"
)

var (
	identifier = regexp.MustCompile("^[a-zA-Z0-9._-]{1,80}$")
)

const MaxPolicyBytes = 4 << 20

var ErrPolicyTooLarge = errors.New("policy exceeds size limit")

type Policy struct {
	Payer  string           `json:"payer" yaml:"payer"`
	Scopes map[string]Scope `json:"scopes" yaml:"scopes"`
}

type Scope struct {
	BudgetPeriod string     `json:"BudgetPeriod,omitempty" yaml:"budget_period"`
	Merchants    []Merchant `json:"Merchants,omitempty" yaml:"merchants"`
	Kind         string     `json:"Kind" yaml:"kind"`
	Parent       string     `json:"Parent" yaml:"parent"`
	Budget       int64      `json:"Budget" yaml:"budget"`
	MaxPayment   int64      `json:"MaxPayment" yaml:"max_payment"`
	Pending      int64      `json:"Pending" yaml:"pending"`
	PerMinute    int64      `json:"PerMinute" yaml:"per_minute"`
	Recipients   []string   `json:"Recipients" yaml:"recipients"`
	Reference    int64      `json:"Reference" yaml:"reference"`
	DeviationBPS int64      `json:"DeviationBPS" yaml:"deviation_bps"`
}

type Merchant struct {
	Domain     string `json:"Domain" yaml:"domain"`
	Recipient  string `json:"Recipient" yaml:"recipient"`
	MaxPayment int64  `json:"MaxPayment" yaml:"max_payment"`
}

var domainName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)

func (p Policy) validate() error {
	if !x402.ValidAddress(p.Payer) || len(p.Scopes) == 0 {
		return ErrInput
	}
	parents := map[string]string{"organization": "", "project": "organization", "workflow": "project", "agent": "workflow"}
	for id, s := range p.Scopes {
		parent, ok := parents[s.Kind]
		if !identifier.MatchString(id) || !ok || (parent == "" && s.Parent != "") ||
			(parent != "" && p.Scopes[s.Parent].Kind != parent) || s.Budget <= 0 ||
			s.MaxPayment <= 0 || s.Pending <= 0 || s.PerMinute <= 0 || len(s.Recipients) == 0 ||
			s.Reference < 0 || s.DeviationBPS < 0 || s.DeviationBPS > 10000 || (s.Reference == 0 && s.DeviationBPS != 0) {
			return fmt.Errorf("%w: scope %q", ErrInput, id)
		}
		if s.BudgetPeriod != "" && s.BudgetPeriod != "cumulative" && s.BudgetPeriod != "daily" {
			return ErrInput
		}
		for _, m := range s.Merchants {
			if !domainName.MatchString(m.Domain) || !x402.ValidAddress(m.Recipient) || m.MaxPayment <= 0 {
				return ErrInput
			}
		}
		for _, r := range s.Recipients {
			if !x402.ValidAddress(r) {
				return fmt.Errorf("%w: recipient in %q", ErrInput, id)
			}
		}
	}
	return nil
}

type policySnapshot struct {
	version string
	policy  Policy
}

func (s *Store) refreshPolicy(ctx context.Context, version string) error {
	snapshot := &policySnapshot{version: version}
	var raw []byte
	if err := s.db.QueryRowContext(ctx, "SELECT document FROM grump_policy_version WHERE version=$1", version).Scan(&raw); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &snapshot.policy); err != nil {
		return err
	}
	s.active.Store(snapshot)
	return nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func check(p Scope, amount int64, intent x402.Intent) string {
	recipient := intent.Requirement.PayTo
	if amount > p.MaxPayment {
		return "max_payment"
	}
	allowed := false
	for _, r := range p.Recipients {
		if strings.EqualFold(recipient, r) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "recipient_denied"
	}
	if len(p.Merchants) > 0 {
		resource, _ := url.Parse(intent.Resource) // validated before checking any scope
		approved := false
		for _, m := range p.Merchants {
			if strings.EqualFold(resource.Hostname(), m.Domain) && (resource.Port() == "" || resource.Port() == "443") &&
				strings.EqualFold(recipient, m.Recipient) && amount <= m.MaxPayment {
				approved = true
				break
			}
		}
		if !approved {
			return "merchant_denied"
		}
	}
	if p.Reference > 0 {
		// Split multiplication to keep the threshold in int64 for any configured reference.
		delta := p.Reference/10000*p.DeviationBPS + p.Reference%10000*p.DeviationBPS/10000
		if amount-p.Reference > delta || p.Reference-amount > delta {
			return "price_deviation"
		}
	}
	return ""
}

func sameTopology(a, b Policy) bool {
	if !strings.EqualFold(a.Payer, b.Payer) || len(a.Scopes) != len(b.Scopes) {
		return false
	}
	for id, s := range a.Scopes {
		if other, ok := b.Scopes[id]; !ok || other.Kind != s.Kind || other.Parent != s.Parent {
			return false
		}
	}
	return true
}

func persistPolicy(ctx context.Context, tx *sql.Tx, version string, raw []byte) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO grump_policy_version(version,document) VALUES($1,$2) ON CONFLICT DO NOTHING", version, string(raw)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE grump_policy SET version=$1,document=$2", version, string(raw))
	return err
}

func (s *Store) UpdatePolicy(ctx context.Context, expected string, policy Policy) (string, error) {
	if err := policy.validate(); err != nil {
		return "", err
	}
	if !sameTopology(s.policy, policy) {
		return "", ErrInput
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return "", err
	}
	version := digest(raw)
	err = s.write(ctx, func(tx *sql.Tx) error {
		var current string
		if err := tx.QueryRowContext(ctx, "SELECT version FROM grump_policy").Scan(&current); err != nil {
			return err
		}
		if current != expected {
			return ErrConflict
		}
		if current == version {
			return nil
		}
		if len(raw) > MaxPolicyBytes {
			// Older releases allowed arbitrarily large bootstrap policies. Permit edits
			// that fit the existing document, including reducing it in stages.
			var stored []byte
			if err := tx.QueryRowContext(ctx, "SELECT document FROM grump_policy").Scan(&stored); err != nil {
				return err
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, stored); err != nil {
				return err
			}
			if len(raw) > compact.Len() {
				return ErrPolicyTooLarge
			}
		}
		if err := persistPolicy(ctx, tx, version, raw); err != nil {
			return err
		}
		return s.event(ctx, tx, nil, "operator", "policy_updated", current)
	})
	return version, err
}

// PolicyRequestLimit leaves room for the version envelope and encoder newline.
func (s *Store) PolicyRequestLimit(ctx context.Context) (int64, error) {
	var limit int64
	err := s.db.QueryRowContext(ctx, "SELECT greatest($1, octet_length(document::text))::bigint + 1024 FROM grump_policy", MaxPolicyBytes).Scan(&limit)
	return limit, err
}

func (s *Store) Policy(ctx context.Context) (Policy, string, error) {
	var p Policy
	var version string
	var raw []byte
	err := s.db.QueryRowContext(ctx, "SELECT version,document FROM grump_policy").Scan(&version, &raw)
	if err == nil {
		err = json.Unmarshal(raw, &p)
	}
	return p, version, err
}

func (s *Store) Pause(ctx context.Context, paused bool) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE grump_policy SET paused=$1", paused); err != nil {
			return err
		}
		return s.event(ctx, tx, nil, "operator", "circuit_breaker", fmt.Sprint(paused))
	})
}
