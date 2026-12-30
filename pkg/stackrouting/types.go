// Package stackrouting owns the tenant-scoped desired routing state for a
// StackKit rollout. Routing is an overlay on the immutable user intent: the
// overlay is applied only while deriving rollout artifacts.
package stackrouting

import (
	"context"
	"errors"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
)

const (
	ModeCustomDomain = "custom-domain"

	RolloutNotRequested = "not_requested"
	RolloutPending      = "pending"
	RolloutCompleted    = "completed"
	RolloutFailed       = "failed"

	ReasonRolloutNotDispatched = "routing_rollout_not_dispatched"
	ReasonRolloutFailed        = "routing_rollout_failed"
)

var (
	ErrNotFound            = errors.New("stackrouting: not found")
	ErrForbidden           = errors.New("stackrouting: forbidden")
	ErrInvalid             = errors.New("stackrouting: invalid request")
	ErrUnavailable         = errors.New("stackrouting: unavailable")
	ErrRevisionConflict    = errors.New("stackrouting: revision conflict")
	ErrIdempotencyConflict = errors.New("stackrouting: idempotency conflict")
	ErrRolloutInProgress   = errors.New("stackrouting: rollout in progress")
	// ErrChangeUnfinished: an earlier change of the stack must finish first;
	// the routing is saved and its rollout waits for the same request again.
	ErrChangeUnfinished = errors.New("stackrouting: an earlier change is unfinished")
)

// Principal is trusted request identity after the product auth boundary.
type Principal struct {
	TenantID       string
	OwnerSubjectID string
}

// Provenance records why and through which DNS authority a custom domain was
// selected. It intentionally carries references, never provider credentials.
type Provenance struct {
	Source           string `json:"source"`
	DNSProvider      string `json:"dns_provider"`
	ZoneID           string `json:"zone_id,omitempty"`
	ExternalDomainID string `json:"external_domain_id,omitempty"`
}

// AdditionalDomain is a further custom domain served beside the homelab's
// primary address (D-2026-12-16-07). Adding one keeps the home's sign-in
// address untouched so passkeys and existing sessions keep working.
type AdditionalDomain struct {
	Domain     string     `json:"domain"`
	Provenance Provenance `json:"provenance"`
}

// DesiredState is the durable, revisioned routing overlay for exactly one
// stack/server/lease tuple.
type DesiredState struct {
	TenantID                 string             `json:"-"`
	StackID                  string             `json:"stack_id"`
	OwnerSubjectID           string             `json:"-"`
	ServerID                 string             `json:"server_id"`
	LeaseID                  string             `json:"lease_id,omitempty"`
	Revision                 int64              `json:"revision"`
	Mode                     string             `json:"mode"`
	Domain                   string             `json:"domain"`
	AdditionalDomains        []AdditionalDomain `json:"additional_domains,omitempty"`
	RemovedAdditionalDomains []string           `json:"removed_additional_domains,omitempty"`
	Provenance               Provenance         `json:"provenance"`
	Expectations             Expectations       `json:"expectations"`
	RolloutStatus            string             `json:"rollout_status"`
	RolloutJobID             string             `json:"rollout_job_id,omitempty"`
	ReasonCode               string             `json:"reason_code,omitempty"`
	CreatedAt                time.Time          `json:"created_at"`
	UpdatedAt                time.Time          `json:"updated_at"`
}

// HasDomain reports whether domain is either the primary domain or one of the
// additional domains served by this routing state.
func (s *DesiredState) HasDomain(domain string) bool {
	if s == nil {
		return false
	}
	target := normalizeDomainName(domain)
	if target == "" {
		return false
	}
	if normalizeDomainName(s.Domain) == target {
		return true
	}
	return s.hasAdditionalDomain(target)
}

func (s *DesiredState) hasAdditionalDomain(domain string) bool {
	if s == nil {
		return false
	}
	target := normalizeDomainName(domain)
	for _, extra := range s.AdditionalDomains {
		if normalizeDomainName(extra.Domain) == target {
			return true
		}
	}
	return false
}

// AdditionalDomainNames returns the normalized additional domain names in
// deterministic order.
func (s *DesiredState) AdditionalDomainNames() []string {
	if s == nil || len(s.AdditionalDomains) == 0 {
		return nil
	}
	names := make([]string, 0, len(s.AdditionalDomains))
	seen := make(map[string]struct{}, len(s.AdditionalDomains))
	for _, extra := range s.AdditionalDomains {
		name := normalizeDomainName(extra.Domain)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// RemovedAdditionalDomainNames returns the normalized additional domains that
// were explicitly detached from this routing state so rollouts strip their
// routes.*.addresses entries while preserving unrelated node-local addresses.
func (s *DesiredState) RemovedAdditionalDomainNames() []string {
	if s == nil || len(s.RemovedAdditionalDomains) == 0 {
		return nil
	}
	names := make([]string, 0, len(s.RemovedAdditionalDomains))
	seen := make(map[string]struct{}, len(s.RemovedAdditionalDomains))
	for _, raw := range s.RemovedAdditionalDomains {
		name := normalizeDomainName(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// RemoveAdditionalDomainInput detaches one previously attached additional
// custom domain without moving the homelab's primary sign-in domain.
type RemoveAdditionalDomainInput struct {
	Domain        string
	EnsureRollout bool
}

// EnsureInput is the API/application-service input. Idempotency and optimistic
// concurrency are transport metadata and are therefore kept separate.
type EnsureInput struct {
	ServerID      string
	LeaseID       string
	Mode          string
	Domain        string
	Provenance    Provenance
	Expectations  *Expectations
	EnsureRollout bool
	// RequireLease is set by managed service-to-service handovers. Public
	// user-owned/local routing leaves it false and still rejects an invented
	// lease when the exact server has none.
	RequireLease bool
}

type MutationOptions struct {
	IdempotencyKey   string
	ExpectedRevision *int64
}

// PutRequest is the normalized atomic persistence command.
type PutRequest struct {
	DesiredState
	IdempotencyKey       string
	RequestHash          string
	ExpectedRevision     *int64
	PreserveExpectations bool
}

type PutResult struct {
	State  *DesiredState
	Replay bool
}

// View makes desired, observed, and rollout truth explicit. Persisting desired
// state never implies that DNS/TLS/runtime state has already converged.
type View struct {
	Desired          DesiredState  `json:"desired"`
	Observed         ObservedState `json:"observed"`
	Rollout          RolloutState  `json:"rollout"`
	IdempotentReplay bool          `json:"idempotent_replay,omitempty"`
}

type ObservedState struct {
	Status          string `json:"status"`
	Applied         bool   `json:"applied"`
	AppliedRevision int64  `json:"applied_revision"`
}

type RolloutState struct {
	Status     string `json:"status"`
	JobID      string `json:"job_id,omitempty"`
	ReasonCode string `json:"reason_code,omitempty"`
}

type Store interface {
	Get(ctx context.Context, tenantID, stackID string) (*DesiredState, error)
	Put(ctx context.Context, req PutRequest) (*PutResult, error)
	MarkRolloutDispatched(ctx context.Context, tenantID, stackID string, expectedRevision int64, jobID string) (*DesiredState, error)
	MarkRolloutFinished(ctx context.Context, tenantID, stackID string, expectedRevision int64, jobID, terminalStatus, reasonCode string) (*DesiredState, error)
}

// ManagedLeaseLister is the read-only authority seam used to validate one
// explicitly supplied managed RuntimeLease. Implementations may return a
// tenant list; routing still resolves only the requested lease ID and never
// auto-selects a target.
type ManagedLeaseLister interface {
	ListByTenant(ctx context.Context, tenantID string) ([]vmlease.Lease, error)
}

type RolloutRequest struct {
	TenantID        string
	OwnerSubjectID  string
	StackID         string
	ServerID        string
	LeaseID         string
	RoutingRevision int64
	IdempotencyKey  string
}

type RolloutResult struct {
	JobID string
}

// Target is an explicit owner-visible routing destination. Listing targets is
// discovery only: callers must choose and send the complete tuple back.
type Target struct {
	StackID         string `json:"stack_id"`
	ServerID        string `json:"server_id"`
	LeaseID         string `json:"lease_id"`
	Role            string `json:"role"`
	Provider        string `json:"provider"`
	Address         string `json:"address,omitempty"`
	LifecycleState  string `json:"lifecycle_state"`
	ConnectionState string `json:"connection_state"`
}

// RolloutDispatcher must reuse the exact validated server/lease target. A
// dispatcher may enqueue existing deploy machinery, but must fail instead of
// selecting a different lease or creating provider infrastructure.
type RolloutDispatcher interface {
	DispatchRoutingRollout(ctx context.Context, req RolloutRequest) (*RolloutResult, error)
}
