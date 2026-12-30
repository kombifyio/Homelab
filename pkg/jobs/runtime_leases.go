package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/guardbootstrap"
)

type ManagedLeaseRequest struct {
	ReplayOnly            bool              `json:"replay_only,omitempty"`
	StackID               string            `json:"stack_id"`
	StackName             string            `json:"stack_name"`
	StackKit              string            `json:"stackkit"`
	TenantID              string            `json:"tenant_id"`
	OwnerID               string            `json:"owner_id"`
	Provider              string            `json:"provider"`
	OperationKey          string            `json:"operation_key"`
	RuntimeSlotKey        string            `json:"runtime_slot_key"`
	RuntimeSlotGeneration uint64            `json:"runtime_slot_generation"`
	NodeRole              string            `json:"node_role"`
	Services              []string          `json:"services"`
	Metadata              map[string]string `json:"metadata"`
	// OwnOrder marks an order Homelab sends itself: no request of the owner,
	// which would carry the signed plan, stands behind it. The process that
	// admits the order reads the owner's plan at its source.
	OwnOrder bool `json:"own_order,omitempty"`
	// Replaces names the lease that gives way to the order. A preflight counts
	// without it; an admission counts what is held then.
	Replaces string `json:"replaces,omitempty"`
}

func ManagedLeaseRequestPayload(req ManagedLeaseRequest) map[string]interface{} {
	payload := map[string]interface{}{}
	raw, err := json.Marshal(req)
	if err == nil {
		_ = json.Unmarshal(raw, &payload)
	}
	return payload
}

func managedLeaseRequestFromPayload(value interface{}) (*ManagedLeaseRequest, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var req ManagedLeaseRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	return &req, nil
}

type ManagedLeaseResult struct {
	RuntimeSlotKey        string
	RuntimeSlotID         string
	RuntimeSlotGeneration uint64
	LeaseID               string
	RuntimeServerID       string
	ResourceGenerationID  string
	OperationID           string
	Provider              string
	DesiredState          string
	BillingMode           string
	Phase                 RuntimePhase
	// ProviderReadyAt is the durable present receipt time, never the poll time.
	ProviderReadyAt  time.Time
	IdempotentReplay bool
	Target           *ManagedRuntimeTarget
}

type ManagedLeaseManager interface {
	CreateOrBindLease(ctx context.Context, req ManagedLeaseRequest) (*ManagedLeaseResult, error)
}

// ManagedLeaseAdmissionPreflighter proves that a fresh managed-runtime request
// is currently eligible to reach durable job coordination. The check is
// read-only and never grants execution authority: CreateOrBindLease must repeat
// every mutable policy, capacity, and activation check transactionally.
type ManagedLeaseAdmissionPreflighter interface {
	PreflightCreateOrBindLease(ctx context.Context, req ManagedLeaseRequest) error
}

// ManagedRuntimeSlotGenerationRequest identifies one provider-neutral logical
// server slot without supplying provider handles or a lifecycle epoch.
type ManagedRuntimeSlotGenerationRequest struct {
	TenantID       string
	StackID        string
	RuntimeSlotKey string
}

// ManagedRuntimeSlotGeneration is the server-resolved lifecycle epoch used by
// all durable identities for one add-server attempt.
type ManagedRuntimeSlotGeneration struct {
	RuntimeSlotID      string
	GenerationOrdinal  uint64
	ExistingUnreleased bool
}

type ManagedRuntimeSlotGenerationResolver interface {
	ResolveManagedRuntimeSlotGeneration(
		context.Context,
		ManagedRuntimeSlotGenerationRequest,
	) (ManagedRuntimeSlotGeneration, error)
}

type ManagedLeaseDecommissionRequest struct {
	StackID                  string
	TenantID                 string
	OwnerID                  string
	LeaseID                  string
	ResourceGenerationDigest string
}

type ManagedLeaseDecommissionResult struct {
	LeaseIDs       []string
	Decommissioned int
	Skipped        int
	Proofs         []ManagedLeaseDecommissionProof
}

const (
	ManagedLeaseDecommissionObservedDecommissioned = "decommissioned"
	ManagedLeaseDecommissionObservedNotFound       = "not_found"
	ManagedRuntimeDecommissionRequiredField        = "managed_runtime_decommission_required"
)

// ManagedLeaseDecommissionProof is the exact terminal provider read-back that
// must precede any local stack/lease success marker. Counts, desired state, and
// a missing local workspace are never proof of provider cleanup.
type ManagedLeaseDecommissionProof struct {
	StackID                  string
	TenantID                 string
	LeaseID                  string
	ProviderID               string
	ResourceGenerationID     string
	ResourceGenerationDigest string
	ObservedState            string
	ReceiptRef               string
	ReceiptDigest            string
	VerifiedAt               time.Time
}

type ManagedLeaseDecommissioner interface {
	DecommissionManagedLeases(ctx context.Context, req ManagedLeaseDecommissionRequest) (*ManagedLeaseDecommissionResult, error)
}

type ManagedRuntimeTargetRequest struct {
	StackID   string
	StackName string
	StackKit  string
	TenantID  string
	OwnerID   string
	LeaseID   string
	Provider  string
	Metadata  map[string]string
}

// ManagedRuntimeExecutionTargetResolver resolves a target whose node credential
// use stays in the separately supervised native Execution authority. A resolved
// address is a projection, never a replacement SSH credential or provider grant.
type ManagedRuntimeExecutionTargetResolver interface {
	ResolveManagedRuntimeExecutionTarget(context.Context, ManagedRuntimeTargetRequest) (*ManagedRuntimeTarget, error)
}

// ManagedRuntimeTargetPreparer observes the existing managed host baseline
// without moving a node credential into the rollout's HTTP process.
type ManagedRuntimeTargetPreparer interface {
	PrepareManagedRuntimeTarget(context.Context, ManagedRuntimeTargetRequest) (*RuntimeTargetBootstrapResult, error)
}

type ManagedRuntimeTarget struct {
	Host                  string
	PublicIP              string
	PrivateIP             string
	SSHUser               string
	SSHPort               int
	SSHPrivateKey         string
	SSHClientPrivateKey   string
	SSHPassword           string
	SSHProviderPrivateKey string
	// SSHHostKey is provider/runtime custody evidence, never a key discovered
	// opportunistically by a browser session. Interactive access fails closed
	// when this value is absent.
	SSHHostKey string
	DockerHost string
	Source     string
}

type ManagedRuntimeTargetResolver interface {
	ResolveManagedRuntimeTarget(ctx context.Context, req ManagedRuntimeTargetRequest) (*ManagedRuntimeTarget, error)
}

type StaticManagedRuntimeTargetResolver struct {
	Target ManagedRuntimeTarget
}

func NewStaticManagedRuntimeTargetResolver(target ManagedRuntimeTarget) *StaticManagedRuntimeTargetResolver {
	return &StaticManagedRuntimeTargetResolver{Target: target}
}

func NewStaticManagedRuntimeTargetResolverFromEnv() *StaticManagedRuntimeTargetResolver {
	host := firstNonEmpty(
		os.Getenv("HOMELAB_DEV_MONTHLY_RUNTIME_TARGET_HOST"),
		os.Getenv("HOMELAB_DEV_MONTHLY_RUNTIME_TARGET_PUBLIC_IP"),
		os.Getenv("HOMELAB_DEV_MONTHLY_RUNTIME_TARGET_PRIVATE_IP"),
	)
	if host == "" {
		return nil
	}
	port := 0
	if raw := strings.TrimSpace(os.Getenv("HOMELAB_DEV_MONTHLY_RUNTIME_TARGET_SSH_PORT")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			port = parsed
		}
	}
	return NewStaticManagedRuntimeTargetResolver(ManagedRuntimeTarget{
		Host:      host,
		PublicIP:  firstNonEmpty(os.Getenv("HOMELAB_DEV_MONTHLY_RUNTIME_TARGET_PUBLIC_IP"), host),
		PrivateIP: os.Getenv("HOMELAB_DEV_MONTHLY_RUNTIME_TARGET_PRIVATE_IP"),
		SSHUser:   firstNonEmpty(os.Getenv("HOMELAB_DEV_MONTHLY_RUNTIME_TARGET_SSH_USER"), guardbootstrap.ExecutionChannelUser),
		SSHPort:   firstPositiveInt(port, 22),
		DockerHost: strings.TrimSpace(firstNonEmpty(
			os.Getenv("HOMELAB_DEV_MONTHLY_RUNTIME_TARGET_DOCKER_HOST"),
			os.Getenv("HOMELAB_E2E_LOCAL_DOCKER_HOST"),
		)),
		Source: "dev-static-target",
	})
}

func (r *StaticManagedRuntimeTargetResolver) ResolveManagedRuntimeTarget(context.Context, ManagedRuntimeTargetRequest) (*ManagedRuntimeTarget, error) {
	if r == nil {
		return nil, fmt.Errorf("static managed runtime target resolver is not configured")
	}
	target := r.Target
	if normalized := normalizeManagedRuntimeTarget(&target); normalized != nil {
		return normalized, nil
	}
	return nil, fmt.Errorf("static managed runtime target is missing a host")
}

type ManagedLeaseMetadataUpdater interface {
	UpdateLeaseMetadata(ctx context.Context, tenantID, leaseID string, metadata map[string]string) error
}
