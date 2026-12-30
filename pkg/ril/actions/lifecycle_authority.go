package actions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/stackkits/contracts/runtimelease"
)

// LifecycleAuthorityKind names what admits a server's runtime for one RIL
// action: the VM lease of a leased offering, or the owner's own admitted
// server of an owner-operated offering.
type LifecycleAuthorityKind string

const (
	LifecycleAuthorityVMLease     LifecycleAuthorityKind = "vm-lease"
	LifecycleAuthorityOwnerServer LifecycleAuthorityKind = "owner-server"
)

// ownerServerGenerationNamespace names the stable UUID that records an
// owner-operated server's generation identity in the admission's resource
// generation column. It identifies `server:<id>:<generation>`; it is never a
// VM lease row.
var ownerServerGenerationNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte("https://kombify.io/homelab/ril-owner-server-generation/v1"))

// LifecycleAuthority is a server's one admitted runtime authority. A leased
// offering (substrate_vm, managed_vps) is admitted by its running, uncancelled,
// currently valid VM lease; an owner-operated server without a lease is
// admitted by the owner's own admitted server for a bounded window. Such a
// server is classified (self_owned_device, external_vps) or was enrolled by its
// owner without a classification (controlplane.OwnerEnrolledServer). Every
// other combination refuses.
type LifecycleAuthority struct {
	Kind              LifecycleAuthorityKind
	ServerID          string
	WorkerID          string
	InventoryRevision int64
	ServerRevision    int64
	ServerGeneration  int64
	// ID is the VM lease id, or `server:<server id>`.
	ID string
	// Revision is the lease revision, or the server generation.
	Revision int64
	// GenerationRef is the lease's resource generation id, or
	// `server:<server id>:<generation>`.
	GenerationRef string
	// GenerationID is the UUID persisted with the admission: the lease's
	// resource generation, or the name-based UUID of GenerationRef.
	GenerationID string
	ValidUntil   time.Time
}

// OwnerServerGenerationID is the stable UUID of an owner-operated server's
// generation identity.
func OwnerServerGenerationID(serverID string, generation int64) string {
	return uuid.NewSHA1(ownerServerGenerationNamespace, []byte(ownerServerGenerationRef(serverID, generation))).String()
}

func ownerServerGenerationRef(serverID string, generation int64) string {
	return "server:" + serverID + ":" + strconv.FormatInt(generation, 10)
}

// LockLifecycleAuthorityTx row-locks the active, desired-running, connected
// server of the owner and stack and, for a leased offering, its VM lease, and
// returns the one admitted runtime authority at now. The caller's transaction
// must carry the tenant scope.
func LockLifecycleAuthorityTx(ctx context.Context, tx *sql.Tx, tenantID, ownerID, serverID, stackID string, now time.Time) (LifecycleAuthority, error) {
	return lockLifecycleAuthorityTx(ctx, tx, tenantID, ownerID, serverID, stackID, now, false)
}

// Only the managed failure checks can use a degraded connection. They
// must prove the current critical daemon failure under the same server lock.
func lockLifecycleAuthorityTx(ctx context.Context, tx *sql.Tx, tenantID, ownerID, serverID, stackID string, now time.Time, managedRestart bool) (LifecycleAuthority, error) {
	if tx == nil || tenantID == "" || ownerID == "" || serverID == "" || stackID == "" {
		return LifecycleAuthority{}, fmt.Errorf("%w: lifecycle authority binding incomplete", ErrExecutionAdmission)
	}
	var (
		authority                     = LifecycleAuthority{ServerID: serverID}
		lifecycle, desired, connected string
		offering, leaseID, evidence   string
		target                        serverregistry.RuntimeTarget
		role                          string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT inventory_revision, revision, generation, COALESCE(worker_id, ''),
		       lifecycle_state, desired_state, connection_state,
		       COALESCE(offering, ''), COALESCE(lease_id, ''), COALESCE(runtime_target_evidence_ref, ''),
		       environment_class, COALESCE(provider_id, ''), COALESCE(provider_target_ref, ''),
		       COALESCE(availability_owner, ''), COALESCE(operations_owner, ''), runtime_target_observed_at,
		       COALESCE(metadata_json->>$5, '')
		FROM servers
		WHERE tenant_id = $1 AND owner_subject_id = $2 AND id = $3 AND stack_id = $4
		  AND decommissioned_at IS NULL
		FOR UPDATE
	`, tenantID, ownerID, serverID, stackID, nodehandoff.KeyServerNodeRole).Scan(
		&authority.InventoryRevision, &authority.ServerRevision, &authority.ServerGeneration, &authority.WorkerID,
		&lifecycle, &desired, &connected, &offering, &leaseID, &evidence,
		&target.EnvironmentClass, &target.ProviderID, &target.ProviderTargetRef,
		&target.AvailabilityOwner, &target.OperationsOwner, &target.ObservedAt, &role,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return LifecycleAuthority{}, fmt.Errorf("%w: current inventory binding not found", ErrExecutionAdmission)
	}
	if err != nil {
		return LifecycleAuthority{}, fmt.Errorf("load lifecycle authority: %w", err)
	}
	if authority.InventoryRevision < 1 || authority.ServerRevision < 1 || authority.ServerGeneration < 1 {
		return LifecycleAuthority{}, fmt.Errorf("%w: current inventory or server revision is missing", ErrExecutionAdmission)
	}
	reachable := connected == "connected" || managedRestart && connected == "degraded"
	if lifecycle != "active" || desired != "running" || !reachable || strings.TrimSpace(authority.WorkerID) == "" {
		return LifecycleAuthority{}, fmt.Errorf("%w: runtime server is not active, desired-running, and connected", ErrExecutionAdmission)
	}
	var stackAlive int
	if err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM stacks
		WHERE tenant_id = $1 AND id = $2 AND owner_subject_id = $3 AND deleted_at IS NULL
		FOR SHARE
	`, tenantID, stackID, ownerID).Scan(&stackAlive); errors.Is(err, sql.ErrNoRows) {
		return LifecycleAuthority{}, fmt.Errorf("%w: runtime stack is not active", ErrExecutionAdmission)
	} else if err != nil {
		return LifecycleAuthority{}, fmt.Errorf("load lifecycle stack authority: %w", err)
	}
	var workerApproved bool
	var workerStatus string
	if err := tx.QueryRowContext(ctx, `
		SELECT approved, COALESCE(status, '')
		FROM workers
		WHERE tenant_id = $1 AND id = $2
		FOR SHARE
	`, tenantID, strings.TrimSpace(authority.WorkerID)).Scan(&workerApproved, &workerStatus); errors.Is(err, sql.ErrNoRows) {
		return LifecycleAuthority{}, fmt.Errorf("%w: runtime worker is not registered", ErrExecutionAdmission)
	} else if err != nil {
		return LifecycleAuthority{}, fmt.Errorf("load lifecycle worker authority: %w", err)
	}
	normalizedStatus := strings.ToLower(strings.TrimSpace(workerStatus))
	if !workerApproved || normalizedStatus == "rejected" || normalizedStatus == "revoked" {
		return LifecycleAuthority{}, fmt.Errorf("%w: runtime worker is not approved or has been revoked", ErrExecutionAdmission)
	}
	var identityState string
	var identityRevoked bool
	if err := tx.QueryRowContext(ctx, `
		SELECT state, revoked_at IS NOT NULL
		FROM worker_identities
		WHERE tenant_id = $1 AND worker_id = $2
		FOR SHARE
	`, tenantID, strings.TrimSpace(authority.WorkerID)).Scan(&identityState, &identityRevoked); err == nil {
		if identityRevoked || strings.EqualFold(strings.TrimSpace(identityState), "revoked") {
			return LifecycleAuthority{}, fmt.Errorf("%w: runtime worker identity has been revoked", ErrExecutionAdmission)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return LifecycleAuthority{}, fmt.Errorf("load lifecycle worker identity authority: %w", err)
	}
	target.Offering, target.EvidenceRef = serverregistry.Offering(offering), evidence
	switch {
	case (offering == "substrate_vm" || offering == "managed_vps") && leaseID != "":
		return lockVMLeaseAuthority(ctx, tx, tenantID, ownerID, leaseID, authority, now)
	case (offering == "self_owned_device" || offering == "external_vps") && leaseID == "" && evidence != "",
		controlplane.OwnerEnrolledServer(target, leaseID, role):
		authority.Kind = LifecycleAuthorityOwnerServer
		authority.ID = "server:" + serverID
		authority.Revision = authority.ServerGeneration
		authority.GenerationRef = ownerServerGenerationRef(serverID, authority.ServerGeneration)
		authority.GenerationID = OwnerServerGenerationID(serverID, authority.ServerGeneration)
		authority.ValidUntil = now.UTC().Add(rilaction.MaxAuthorityValidity)
		return authority, nil
	default:
		return LifecycleAuthority{}, fmt.Errorf("%w: server offering has no admitted lifecycle authority", ErrExecutionAdmission)
	}
}

func lockVMLeaseAuthority(ctx context.Context, tx *sql.Tx, tenantID, ownerID, leaseID string, authority LifecycleAuthority, now time.Time) (LifecycleAuthority, error) {
	var (
		revision              int64
		generationID, desired string
		validFrom, validUntil time.Time
		cancelledAt           sql.NullTime
	)
	err := tx.QueryRowContext(ctx, `
		SELECT lease_revision, resource_generation_id::text, desired_state, valid_from, valid_until, cancelled_at
		FROM techstack_vm_leases
		WHERE tenant_id = $1 AND id = $2 AND server_id = $3 AND owner_subject_id = $4
		FOR UPDATE
	`, tenantID, leaseID, authority.ServerID, ownerID).Scan(&revision, &generationID, &desired, &validFrom, &validUntil, &cancelledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return LifecycleAuthority{}, fmt.Errorf("%w: runtime lease binding not found", ErrExecutionAdmission)
	}
	if err != nil {
		return LifecycleAuthority{}, fmt.Errorf("load runtime lease authority: %w", err)
	}
	if revision < 1 || desired != string(runtimelease.DesiredStateRunning) {
		return LifecycleAuthority{}, fmt.Errorf("%w: runtime lease is not running", ErrExecutionAdmission)
	}
	parsed, err := uuid.Parse(strings.TrimSpace(generationID))
	if err != nil || parsed.String() != generationID {
		return LifecycleAuthority{}, fmt.Errorf("%w: runtime lease generation is not canonical", ErrExecutionAdmission)
	}
	lease := runtimelease.Lease{
		ID: runtimelease.LeaseID(leaseID), Revision: uint64(revision),
		TenantID: tenantID, OwnerID: ownerID,
		ServerID:             runtimelease.RuntimeServerID(authority.ServerID),
		ResourceGenerationID: runtimelease.ResourceGenerationID(generationID),
		DesiredState:         runtimelease.DesiredState(desired),
		ValidFrom:            validFrom, ValidUntil: validUntil,
	}
	if cancelledAt.Valid {
		lease.CancelledAt = &cancelledAt.Time
	}
	if err := lease.Validate(now); err != nil {
		return LifecycleAuthority{}, fmt.Errorf("%w: %v", ErrExecutionAdmission, err)
	}
	authority.Kind = LifecycleAuthorityVMLease
	authority.ID = leaseID
	authority.Revision = revision
	authority.GenerationRef = generationID
	authority.GenerationID = generationID
	authority.ValidUntil = validUntil.UTC()
	return authority, nil
}

// MatchesAdmission reports whether this authority is still the one an execution
// was admitted under. The inventory revision, which moves with every material
// change, the generation and the authority itself must be the same. The server
// revision counts every accepted heartbeat, so it may only have moved forward.
func (a LifecycleAuthority) MatchesAdmission(admission ExecutionAdmission) bool {
	return a.InventoryRevision == admission.InventoryRevision && a.ServerRevision >= admission.ServerRevision &&
		a.ServerGeneration == admission.ServerGeneration && a.ID == admission.LifecycleAuthorityID &&
		a.Revision == admission.LifecycleRevision && a.GenerationID == admission.LifecycleGenerationID
}

// ContinuesAdmission is MatchesAdmission for a restart that waited for its
// home: the inventory may have moved forward too. The caller admits the target
// again on that inventory (ReadmitRestart).
func (a LifecycleAuthority) ContinuesAdmission(admission ExecutionAdmission) bool {
	admission.InventoryRevision = max(admission.InventoryRevision, a.InventoryRevision)
	return a.MatchesAdmission(admission)
}
