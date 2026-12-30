// Package grpcserver — agent enrollment registry.
//
// AgentEnrollmentStore is the SaaS-only Agent → (Tenant, Cert, Policy)
// mapping that backs the Phase-7.1 mTLS-identity binding. Records live in
// the Homelab runtime database (kombify-runtime-db in SaaS; any self-host
// Postgres), RLS-scoped on tenant_id; see the postgres_store
// implementation for the persistent layer. The MemoryStore is used by tests
// and by single-tenant standalone mode.
//
// Wire-up: connection.go Register() consults the store after extracting the
// peer's TLS client cert, and command_dispatch.go enforces the per-agent
// AllowedCommandClasses before queueing any command.
package grpcserver

import (
	"context"
	"errors"
	"time"
)

// ErrEnrollmentNotFound is returned when no enrollment row matches the
// (tenant, agent) pair.
var ErrEnrollmentNotFound = errors.New("agent enrollment not found")

// AgentEnrollment is the per-agent enrollment record.
//
// AgentID matches the cert Common Name (set by pkg/auth.CertManager when
// the cert is issued). TenantID is the kombify-Cloud tenant the agent
// belongs to and is what RLS policies on `techstack_agent_enrollments`
// match against. CertSerial pins the specific cert that was registered;
// re-issuing a cert under the same CN requires re-enrolling so a stolen
// older cert cannot impersonate the agent.
type AgentEnrollment struct {
	AgentID               string
	TenantID              string
	CertSerial            string
	CertFingerprint       string
	AllowedCommandClasses []string
	EnrolledAt            time.Time
	RevokedAt             *time.Time
	EnrolledBy            string
}

// IsAllowed reports whether cmdClass appears in AllowedCommandClasses.
// An empty AllowedCommandClasses slice means "no commands permitted",
// not "all commands permitted" — the caller must explicitly enroll an agent
// for each command class it should accept.
func (e *AgentEnrollment) IsAllowed(cmdClass string) bool {
	if e == nil {
		return false
	}
	for _, c := range e.AllowedCommandClasses {
		if c == cmdClass {
			return true
		}
	}
	return false
}

// AgentEnrollmentStore reads and writes agent enrollment rows. Get backs the
// gRPC Register path; Upsert backs certificate issuance (the mint-and-enroll
// flow pins the issued cert's serial here). Revocation stays a concrete helper
// on each implementation until the operator API formalizes it.
type AgentEnrollmentStore interface {
	// Get returns the enrollment for the (tenant, agent) pair. Returns
	// ErrEnrollmentNotFound if no row exists. Implementations must apply
	// tenant-isolation (RLS or in-memory filtering) so cross-tenant lookups
	// fail closed.
	Get(ctx context.Context, tenantID, agentID string) (*AgentEnrollment, error)

	// Upsert inserts or refreshes the enrollment for (tenant, agent). Used by
	// the issuance flow to pin the freshly minted cert's serial/fingerprint.
	// TenantID and AgentID must both be non-empty.
	Upsert(ctx context.Context, e AgentEnrollment) error
}
