package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kombifyio/homelab/pkg/securityupdate"
)

// ErrSecurityUpdatePolicyUnavailable means the policy table cannot be read
// (for example before migration 221). EffectiveSecurityUpdateTier then applies
// the default tier; the policy routes answer 503.
var ErrSecurityUpdatePolicyUnavailable = errors.New("controlplane: security-update policy unavailable")

// SecurityUpdatePolicy is one stored security-update authorization: the
// tenant default (ServerID "") or a server's override (platform-d298i3).
type SecurityUpdatePolicy struct {
	ServerID string
	Tier     securityupdate.Tier
	SetBy    string
	SetAt    time.Time
}

// SecurityUpdatePolicyStore persists the customer's security-update
// authorization per tenant with a per-server override.
type SecurityUpdatePolicyStore interface {
	// SecurityUpdatePolicies returns the tenant default and, when serverID is
	// set, that server's override; nil means none is stored.
	SecurityUpdatePolicies(ctx context.Context, tenantID, serverID string) (tenantDefault, serverOverride *SecurityUpdatePolicy, err error)
	// SetSecurityUpdatePolicy stores a selectable tier for the tenant
	// (serverID "") or a server, with an audit record. An empty tier removes
	// the row: a server then follows the tenant default, a tenant the
	// default tier.
	SetSecurityUpdatePolicy(ctx context.Context, tenantID, serverID string, tier securityupdate.Tier, setBy string) error
}

func validSecurityUpdatePolicyWrite(tenantID string, tier securityupdate.Tier) error {
	if strings.TrimSpace(tenantID) == "" {
		return fmt.Errorf("controlplane: a security-update policy needs a tenant")
	}
	if tier == "" {
		return nil
	}
	if _, err := securityupdate.ParseSelectable(string(tier)); err != nil {
		return fmt.Errorf("controlplane: %w", err)
	}
	return nil
}

func undefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

func (s *PostgresStore) SecurityUpdatePolicies(ctx context.Context, tenantID, serverID string) (*SecurityUpdatePolicy, *SecurityUpdatePolicy, error) {
	if s == nil || s.db == nil {
		return nil, nil, ErrSecurityUpdatePolicyUnavailable
	}
	var tenantDefault, serverOverride *SecurityUpdatePolicy
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT server_id, tier, set_by, set_at FROM security_update_policies
			WHERE tenant_id = $1 AND server_id IN ('', $2)
		`, tenantID, strings.TrimSpace(serverID))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var policy SecurityUpdatePolicy
			var tier string
			if err := rows.Scan(&policy.ServerID, &tier, &policy.SetBy, &policy.SetAt); err != nil {
				return err
			}
			policy.Tier = securityupdate.Stored(tier)
			if policy.ServerID == "" {
				tenantDefault = &policy
			} else {
				serverOverride = &policy
			}
		}
		return rows.Err()
	})
	if undefinedTable(err) {
		return nil, nil, ErrSecurityUpdatePolicyUnavailable
	}
	if err != nil {
		return nil, nil, err
	}
	return tenantDefault, serverOverride, nil
}

func (s *PostgresStore) SetSecurityUpdatePolicy(ctx context.Context, tenantID, serverID string, tier securityupdate.Tier, setBy string) error {
	if s == nil || s.db == nil {
		return ErrSecurityUpdatePolicyUnavailable
	}
	if err := validSecurityUpdatePolicyWrite(tenantID, tier); err != nil {
		return err
	}
	serverID = strings.TrimSpace(serverID)
	// The policy and its audit record commit together: who changed which
	// scope's tier, from what and to what.
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var previous sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT tier FROM security_update_policies WHERE tenant_id = $1 AND server_id = $2 FOR UPDATE
		`, tenantID, serverID).Scan(&previous); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var err error
		if tier == "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM security_update_policies WHERE tenant_id = $1 AND server_id = $2`, tenantID, serverID)
		} else {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO security_update_policies (tenant_id, server_id, tier, set_by, set_at)
				VALUES ($1, $2, $3, $4, now())
				ON CONFLICT (tenant_id, server_id) DO UPDATE SET tier = EXCLUDED.tier, set_by = EXCLUDED.set_by, set_at = EXCLUDED.set_at
			`, tenantID, serverID, string(tier), strings.TrimSpace(setBy))
		}
		if err != nil {
			return err
		}
		resourceType, resourceID := "tenant", tenantID
		if serverID != "" {
			resourceType, resourceID = "worker", serverID
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO audit_events (tenant_id, actor_subject_id, action, resource_type, resource_id, details_json)
			VALUES ($1, NULLIF($2, ''), 'security_update_policy.changed', $3, $4,
				jsonb_build_object('from', $5::text, 'to', $6::text))
		`, tenantID, strings.TrimSpace(setBy), resourceType, resourceID, previous.String, string(tier))
		return err
	})
	if undefinedTable(err) {
		return ErrSecurityUpdatePolicyUnavailable
	}
	return err
}

func securityPolicyKey(tenantID, serverID string) string {
	return strings.TrimSpace(tenantID) + "\x00" + strings.TrimSpace(serverID)
}

func (s *MemoryStore) SecurityUpdatePolicies(_ context.Context, tenantID, serverID string) (*SecurityUpdatePolicy, *SecurityUpdatePolicy, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var tenantDefault, serverOverride *SecurityUpdatePolicy
	if policy, ok := s.securityPolicies[securityPolicyKey(tenantID, "")]; ok {
		tenantDefault = &policy
	}
	if strings.TrimSpace(serverID) != "" {
		if policy, ok := s.securityPolicies[securityPolicyKey(tenantID, serverID)]; ok {
			serverOverride = &policy
		}
	}
	return tenantDefault, serverOverride, nil
}

func (s *MemoryStore) SetSecurityUpdatePolicy(_ context.Context, tenantID, serverID string, tier securityupdate.Tier, setBy string) error {
	if err := validSecurityUpdatePolicyWrite(tenantID, tier); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := securityPolicyKey(tenantID, serverID)
	if tier == "" {
		delete(s.securityPolicies, key)
		return nil
	}
	if s.securityPolicies == nil {
		s.securityPolicies = map[string]SecurityUpdatePolicy{}
	}
	s.securityPolicies[key] = SecurityUpdatePolicy{ServerID: strings.TrimSpace(serverID), Tier: tier, SetBy: strings.TrimSpace(setBy), SetAt: s.now()}
	return nil
}

// EffectiveSecurityUpdateTier reads the tier that governs a server. It fails
// closed: no store, an unreadable policy or a missing row yields the default
// tier, which grants no remote action.
func EffectiveSecurityUpdateTier(ctx context.Context, store any, tenantID, serverID string) securityupdate.Tier {
	policies, ok := store.(SecurityUpdatePolicyStore)
	if !ok || policies == nil {
		return securityupdate.Default
	}
	tenantDefault, serverOverride, err := policies.SecurityUpdatePolicies(ctx, tenantID, serverID)
	if err != nil {
		return securityupdate.Default
	}
	var tenantTier, serverTier string
	if tenantDefault != nil {
		tenantTier = string(tenantDefault.Tier)
	}
	if serverOverride != nil {
		serverTier = string(serverOverride.Tier)
	}
	return securityupdate.Effective(tenantTier, serverTier)
}

// securityNodeObservedWindow is how long a node's last contact counts as
// fresh evidence; after it the node is offline and `unknown`
// (GUARD-RELIABILITY-SECURITY-TARGET.md §7: offline after 5 min).
const securityNodeObservedWindow = 5 * time.Minute

// SecurityNodeObserved reports whether a node is connected with fresh
// evidence. Anything else is `unknown` and receives no remote action.
func SecurityNodeObserved(worker *Worker, now time.Time) bool {
	return worker != nil && worker.Status == "connected" && worker.LastSeenAt != nil &&
		!worker.LastSeenAt.After(now) && now.Sub(*worker.LastSeenAt) < securityNodeObservedWindow
}
