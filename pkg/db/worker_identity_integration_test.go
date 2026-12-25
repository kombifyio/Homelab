package db_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	pgkdb "github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestIntegrationWorkerIdentityIsTenantScopedAtomicAndReplayProof(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("HOMELAB_TEST_POSTGRES_URL"))
	if dsn == "" {
		t.Skip("HOMELAB_TEST_POSTGRES_URL not set; skipping Postgres integration test")
	}
	database, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: dsn, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	store := controlplane.NewPostgresStore(database.DB)
	suffix := uuid.NewString()
	tenantID, workerID := "identity-tenant-"+suffix, "identity-worker-"+suffix
	claim := controlplane.WorkerEnrollmentClaim{
		Binding: controlplane.WorkerEnrollmentBinding{TenantID: tenantID, WorkerID: workerID, OwnerSubjectID: "owner-1", ServerID: "server-" + suffix, RuntimeAgentID: workerID},
		Worker: controlplane.Worker{
			ID: workerID, TenantID: tenantID, OwnerSubjectID: "owner-1", Hostname: "node", Status: "pending", Type: "runtime",
			Capabilities: map[string]any{"server_id": "server-" + suffix, "runtime_agent_id": workerID},
		},
	}
	if _, err := store.ClaimWorkerEnrollment(t.Context(), claim); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	issue := controlplane.WorkerIdentityIssue{
		TenantID: tenantID, WorkerID: workerID, AttemptID: "attempt-0123456789ab", PairingTokenHash: "pairing-" + suffix,
		Thumbprint: "thumbprint-a", PublicKeyJWK: `{"crv":"Ed25519","kty":"OKP","x":"a"}`, CredentialSHA256: strings.Repeat("a", 64), IssuedAt: now,
	}
	if identity, err := store.IssueWorkerIdentity(t.Context(), issue); err != nil || identity.State != controlplane.WorkerIdentityIssuedUnconfirmed {
		t.Fatalf("issue = %+v, %v", identity, err)
	}

	// Concurrent repetitions serialize on the identity row: every one replaces
	// its predecessor, so exactly the credential stored last remains valid.
	const repetitions = 8
	hashes := make([]string, repetitions)
	var group sync.WaitGroup
	for index := range repetitions {
		hashes[index] = strings.Repeat(string(rune('b'+index)), 64)
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := store.ReissueUnconfirmedWorkerIdentity(t.Context(), controlplane.WorkerIdentityReissue{
				TenantID: tenantID, WorkerID: workerID, AttemptID: issue.AttemptID, PairingTokenHash: issue.PairingTokenHash,
				Thumbprint: issue.Thumbprint, NewCredentialSHA256: hashes[index], Now: now, Deadline: now.Add(time.Minute),
			}); err != nil {
				t.Errorf("reissue %d: %v", index, err)
			}
		}()
	}
	group.Wait()
	worker, err := store.GetWorker(t.Context(), tenantID, workerID)
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := worker.Resources[controlplane.WorkerCredentialTokenSHA256ResourceKey].(string)
	matches := 0
	for _, hash := range hashes {
		if hash == stored {
			matches++
		}
	}
	identity, err := store.GetWorkerIdentity(t.Context(), tenantID, workerID)
	if err != nil || matches != 1 || identity.CredentialEpoch != 1+repetitions {
		t.Fatalf("stored credential matches %d submitted hashes, epoch %v, err %v", matches, identity, err)
	}

	// Confirmation closes the redemption; a late repetition is refused, and so
	// is one after the deadline.
	if _, err := store.ConfirmWorkerIdentity(t.Context(), tenantID, workerID, issue.Thumbprint, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReissueUnconfirmedWorkerIdentity(t.Context(), controlplane.WorkerIdentityReissue{
		TenantID: tenantID, WorkerID: workerID, AttemptID: issue.AttemptID, PairingTokenHash: issue.PairingTokenHash,
		Thumbprint: issue.Thumbprint, NewCredentialSHA256: strings.Repeat("f", 64), Now: now, Deadline: now.Add(time.Minute),
	}); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("reissue after confirmation = %v, want conflict", err)
	}

	// Another tenant sees no binding, and cannot consume or read proofs.
	if _, err := store.GetWorkerIdentity(t.Context(), "other-tenant-"+suffix, workerID); !errors.Is(err, controlplane.ErrNotFound) {
		t.Fatalf("cross-tenant read = %v, want not found", err)
	}

	// A proof identifier is accepted once and expires with its window.
	jti := "proof-" + suffix + "-0123456789"
	if err := store.ConsumeWorkerProof(t.Context(), tenantID, workerID, jti, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.ConsumeWorkerProof(t.Context(), tenantID, workerID, jti, now.Add(time.Minute)); !errors.Is(err, controlplane.ErrWorkerProofReplayed) {
		t.Fatalf("replayed proof = %v", err)
	}
	expired := "expired-" + suffix + "-0123456789"
	if err := store.ConsumeWorkerProof(t.Context(), tenantID, workerID, expired, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.ConsumeWorkerProof(t.Context(), tenantID, workerID, jti+"-next", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.ConsumeWorkerProof(t.Context(), tenantID, workerID, expired, now.Add(time.Minute)); err != nil {
		t.Fatalf("an expired identifier was kept instead of pruned: %v", err)
	}

	// Rotation keeps the predecessor for a bounded overlap; revocation ends it.
	rotated, err := store.RotateWorkerIdentity(t.Context(), controlplane.WorkerIdentityRotation{
		TenantID: tenantID, WorkerID: workerID, OldThumbprint: issue.Thumbprint, NewThumbprint: "thumbprint-b",
		NewPublicJWK: `{"crv":"Ed25519","kty":"OKP","x":"b"}`, Now: now, Overlap: time.Minute,
	})
	if err != nil || rotated.Thumbprint != "thumbprint-b" || !rotated.AcceptsThumbprint("thumbprint-a", now) ||
		rotated.AcceptsThumbprint("thumbprint-a", now.Add(2*time.Minute)) {
		t.Fatalf("rotation = %+v, %v", rotated, err)
	}
	if err := store.RevokeWorkerIdentity(t.Context(), tenantID, workerID, now); err != nil {
		t.Fatal(err)
	}
	if revoked, err := store.GetWorkerIdentity(t.Context(), tenantID, workerID); err != nil || revoked.AcceptsThumbprint("thumbprint-b", now) {
		t.Fatalf("revoked identity = %+v, %v", revoked, err)
	}

	// A legacy bearer worker's key is held pending for the exact credential that
	// authenticated the request; only the owner's approval of that key binds it,
	// a second key waits behind the first, and a stale credential is refused.
	legacyID := "identity-legacy-" + suffix
	legacyClaim := claim
	legacyClaim.Binding.WorkerID, legacyClaim.Binding.RuntimeAgentID, legacyClaim.Binding.ServerID = legacyID, legacyID, "server-legacy-"+suffix
	legacyClaim.Worker.ID = legacyID
	legacyClaim.Worker.Capabilities = map[string]any{"server_id": "server-legacy-" + suffix, "runtime_agent_id": legacyID}
	legacyClaim.Worker.Resources = map[string]any{controlplane.WorkerCredentialTokenSHA256ResourceKey: strings.Repeat("c", 64)}
	if _, err := store.ClaimWorkerEnrollment(t.Context(), legacyClaim); err != nil {
		t.Fatal(err)
	}
	bind := controlplane.WorkerIdentityBind{
		TenantID: tenantID, WorkerID: legacyID, AttemptID: "attempt-legacy-0123456789", Thumbprint: "thumbprint-legacy",
		PublicKeyJWK: `{"crv":"Ed25519","kty":"OKP","x":"legacy"}`, ExpectedCredentialSHA256: strings.Repeat("d", 64), Now: now,
	}
	if _, err := store.BindWorkerIdentity(t.Context(), bind); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("bind with a stale credential = %v, want conflict", err)
	}
	bind.ExpectedCredentialSHA256 = strings.Repeat("c", 64)
	if pending, err := store.BindWorkerIdentity(t.Context(), bind); err != nil || pending.State != controlplane.WorkerIdentityUpgradePending ||
		pending.AcceptsThumbprint("thumbprint-legacy", now) {
		t.Fatalf("bind = %+v, %v; want a pending key that authenticates nothing", pending, err)
	}
	if _, err := store.BindWorkerIdentity(t.Context(), bind); err != nil {
		t.Fatalf("repeating the same bind must be idempotent: %v", err)
	}
	other := bind
	other.Thumbprint, other.PublicKeyJWK = "thumbprint-other", `{"crv":"Ed25519","kty":"OKP","x":"other"}`
	if _, err := store.BindWorkerIdentity(t.Context(), other); !errors.Is(err, controlplane.ErrWorkerIdentityUpgradePending) {
		t.Fatalf("a second key while one is pending = %v", err)
	}
	if listed, err := store.ListWorkerIdentityUpgrades(t.Context(), tenantID); err != nil || len(listed) != 1 || listed[0].Thumbprint != "thumbprint-legacy" {
		t.Fatalf("pending list = %+v, %v", listed, err)
	}
	decision := controlplane.WorkerIdentityUpgradeDecision{TenantID: tenantID, WorkerID: legacyID, Thumbprint: "thumbprint-other", ActorID: "owner-1", Now: now}
	if _, err := store.ApproveWorkerIdentityUpgrade(t.Context(), decision); !errors.Is(err, controlplane.ErrNotFound) {
		t.Fatalf("approving a key that is not pending = %v", err)
	}
	decision.Thumbprint = "thumbprint-legacy"
	lapsed := decision
	lapsed.Now = now.Add(controlplane.WorkerIdentityUpgradeWindow + time.Minute)
	if _, err := store.ApproveWorkerIdentityUpgrade(t.Context(), lapsed); !errors.Is(err, controlplane.ErrNotFound) {
		t.Fatalf("approving an expired request = %v", err)
	}
	approved, err := store.ApproveWorkerIdentityUpgrade(t.Context(), decision)
	if err != nil || approved.State != controlplane.WorkerIdentityBound || approved.ApprovedBy != "owner-1" || !approved.AcceptsThumbprint("thumbprint-legacy", now) {
		t.Fatalf("approval = %+v, %v", approved, err)
	}
	if _, err := store.BindWorkerIdentity(t.Context(), other); !errors.Is(err, controlplane.ErrWorkerIdentityBound) {
		t.Fatalf("second key after approval = %v, want already bound", err)
	}
	if err := store.RejectWorkerIdentityUpgrade(t.Context(), tenantID, legacyID); err != nil {
		t.Fatal(err)
	}
	if kept, err := store.GetWorkerIdentity(t.Context(), tenantID, legacyID); err != nil || kept.State != controlplane.WorkerIdentityBound {
		t.Fatalf("rejecting must not touch a bound key: %+v, %v", kept, err)
	}
}

// Sensitive auth boundary (platform-m09kf.13.19.24): prove post-upgrade
// requalification preserves immutable historical Apply facts, admits a real
// first-generation pairing-enrolled host (agent_token_sha256 present,
// credential_generation absent, host_key bound), refuses unknown/legacy/
// rotated/revoked/stale/downgrade/repack states, and supports online Verify
// placement recovery for deployments predating placement capture.
func TestIntegrationGuardUpgradeRequalificationAndFirstGenHostIdentity(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("HOMELAB_TEST_POSTGRES_URL"))
	if dsn == "" {
		t.Skip("HOMELAB_TEST_POSTGRES_URL not set; skipping Postgres integration test")
	}
	database, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: dsn, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	store := controlplane.NewPostgresStore(database.DB)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	tenantID := "req-tenant-" + suffix
	ownerID := "auth0|owner-" + suffix
	stackID := "stack-" + suffix
	instanceID := "skinst-" + suffix
	serverID := "srv-" + suffix
	workerID := "wrk-" + suffix
	serviceID := "svc-" + suffix
	const (
		nodeRef     = "node-1"
		siteRef     = "site-1"
		channelRef  = "local"
		useCase     = "vaultwarden"
		moduleRef   = "vaultwarden"
		workloadRef = "vaultwarden"
		serviceKey  = "vaultwarden"
		workDir     = "/var/lib/kombify/stack"
		specPath    = "stack-spec.yaml"
		issuerID    = "homelab"
	)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyID := wire.KeyID(pub)
	ownerRef := "owner/local/" + strings.Repeat("a", 32)
	planHash := "sha256:" + strings.Repeat("b", 64)
	applyHash := "sha256:" + strings.Repeat("c", 64)
	specHash := "sha256:" + strings.Repeat("d", 64)
	intentDigest := "sha256:" + strings.Repeat("e", 64)
	oldImageDigest := "sha256:" + strings.Repeat("1", 64)
	oldPlatformDigest := "sha256:" + strings.Repeat("2", 64)
	targetIndexDigest := "sha256:" + strings.Repeat("3", 64)
	targetPlatformDigest := "sha256:" + strings.Repeat("4", 64)
	receiptSHA := "sha256:" + strings.Repeat("5", 64)
	bundleSHA := "sha256:" + strings.Repeat("6", 64)
	thumbA := "thumb-a-" + suffix
	thumbB := "thumb-b-" + suffix

	pinOld := &agentpb.StackKitReleasePin{
		Version: "v0.64.15", PlatformOs: "linux", PlatformArch: "amd64",
		ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64),
	}
	pinNew := &agentpb.StackKitReleasePin{
		Version: "v0.64.16", PlatformOs: "linux", PlatformArch: "amd64",
		ArchiveSha256: strings.Repeat("c", 64), ReleaseIndexSha256: strings.Repeat("d", 64),
	}

	withTx := func(fn func(*sql.Tx) error) error {
		tx, err := tenantcontext.Begin(ctx, database.DB, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, tenantID)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}

	now := time.Now().UTC().Truncate(time.Second)

	// 1. Seed tenant, stack, server, service, trust binding, and pairing-enrolled first-gen worker.
	if err := withTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO techstack_tenants (id, display_name, kind, status) VALUES ($1, $1, 'saas', 'active')`, tenantID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO stacks (id, tenant_id, owner_subject_id, name, status, stackkit_instance_id)
			VALUES ($1, $2, $3, 'Requalify Stack', 'active', $4)`,
			stackID, tenantID, ownerID, instanceID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO advanced_trust_bindings (tenant_id, stack_id, stackkit_stack_id, owner_ref, bundle_sha256, issuer_id, key_id, imported_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			tenantID, stackID, instanceID, ownerRef, bundleSHA, issuerID, keyID, now.Add(-time.Hour)); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	behavior := map[string]any{
		"behavior": "automatic",
		"set_by":   ownerID,
		"set_at":   now.Add(-time.Hour).Format(time.RFC3339),
		"application_window": map[string]any{
			"days": []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}, "start_hour": 0, "duration_hours": 24, "timezone": "UTC",
		},
	}
	claim := controlplane.WorkerEnrollmentClaim{
		Binding: controlplane.WorkerEnrollmentBinding{
			TenantID: tenantID, WorkerID: workerID, OwnerSubjectID: ownerID,
			StackID: stackID, ServerID: serverID, RuntimeAgentID: workerID,
		},
		Worker: controlplane.Worker{
			ID: workerID, TenantID: tenantID, OwnerSubjectID: ownerID, StackID: stackID,
			Hostname: nodeRef, Status: "connected", Approved: true, Type: "runtime",
			Capabilities: map[string]any{
				"server_id":             serverID,
				"runtime_agent_id":      workerID,
				"identity_binding":      controlplane.IdentityBindingHostKey,
				"stackkit_capabilities": []string{stackkitcommand.AutomaticApplicationUpdateCapability, stackkitcommand.UpdateInspectionCapability},
			},
			Resources: map[string]any{
				"stackkits_update_behavior": behavior,
			},
		},
	}
	if _, err := store.ClaimWorkerEnrollment(ctx, claim); err != nil {
		t.Fatal(err)
	}
	// Owner explicitly opts this server into Automatic updates (ClaimWorkerEnrollment strips update behavior).
	behaviorJSON, err := json.Marshal(behavior)
	if err != nil {
		t.Fatal(err)
	}
	if err := withTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE workers SET resources_json = COALESCE(resources_json, '{}'::jsonb) || jsonb_build_object('stackkits_update_behavior', $3::jsonb)
			WHERE tenant_id=$1 AND id=$2`, tenantID, workerID, string(behaviorJSON))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Real pairing path: IssueWorkerIdentity writes agent_token_sha256 and leaves credential_generation absent!
	pairingTokenHash := strings.Repeat("9", 64)
	if _, err := store.IssueWorkerIdentity(ctx, controlplane.WorkerIdentityIssue{
		TenantID: tenantID, WorkerID: workerID, AttemptID: "attempt-0123456789ab",
		PairingTokenHash: "pair-" + suffix, Thumbprint: thumbA, PublicKeyJWK: `{"crv":"Ed25519","kty":"OKP","x":"a"}`,
		CredentialSHA256: pairingTokenHash, IssuedAt: now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmWorkerIdentity(ctx, tenantID, workerID, thumbA, now.Add(-9*time.Minute)); err != nil {
		t.Fatal(err)
	}

	if err := withTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO servers (id, tenant_id, stack_id, owner_subject_id, worker_id, name, lifecycle_state, desired_state, connection_state, generation, inventory_revision, last_heartbeat_at, metadata_json)
			VALUES ($1, $2, $3, $4, $5, 'node-1', 'active', 'running', 'connected', 1, 1, $6, '{"service_projection_expected":"1"}'::jsonb)`,
			serverID, tenantID, stackID, ownerID, workerID, now.Add(-5*time.Second)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO services (id, tenant_id, stack_id, server_id, target_kind, name, service_key, source, management_state, mutation_lock_state, desired_state, observed_state, health_state, revision, capabilities_json, metadata_json)
			VALUES ($1, $2, $3, $4, 'server', 'Vaultwarden', $5, $6, 'managed', 'unlocked', 'running', 'running', 'healthy', 1, '["restart"]'::jsonb, '{"inventory_observed":true,"inventory_revision":1}'::jsonb)`,
			serviceID, tenantID, stackID, serverID, serviceKey, serviceregistry.SourceStackKitsInventory); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Record original verified Apply on v0.64.15 at generation 0 (first-gen host).
	applyCmdID := "cmd-apply-" + suffix
	applyCmd := &agentpb.StackKitCommand{
		CommandId: applyCmdID, Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY,
		WorkingDirectory: workDir, SpecPath: specPath, StackkitInstanceId: instanceID,
		Release: pinOld, LocalNodeRef: nodeRef, LocalSiteRef: siteRef, LocalExecutionChannelRef: channelRef,
	}
	applyCmdJSON, err := protojson.Marshal(applyCmd)
	if err != nil {
		t.Fatal(err)
	}
	applyDigest, err := guardbinding.DigestOf(applyCmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := withTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO typed_agent_commands (command_id, tenant_id, agent_id, command_json, result_json, state, expires_at, contract_version, payload_digest, worker_generation)
			VALUES ($1, $2, $3, $4::jsonb, '{"success":true}'::jsonb, 'completed', $5, $6, $7, 0)`,
			applyCmdID, tenantID, workerID, string(applyCmdJSON), now.Add(time.Hour), guardbinding.ContractVersion, applyDigest)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	applyTime := now.Add(-5 * time.Minute)
	if err := store.RecordAppliedStateVerification(ctx, controlplane.AppliedStateVerification{
		TenantID: tenantID, StackID: stackID, ScopeNodeRef: nodeRef,
		ServerIDs: map[string]string{nodeRef: serverID},
		NodeWorkloads: map[string][]controlplane.AppliedWorkload{
			nodeRef: {{WorkloadRef: workloadRef, ModuleRefs: []string{moduleRef}, State: "applied", UseCase: useCase, Alternative: moduleRef, Resolution: "catalog"}},
		},
		Release:         controlplane.AppliedRelease{Version: pinOld.Version, ArchiveSHA256: pinOld.ArchiveSha256, IndexSHA256: pinOld.ReleaseIndexSha256},
		PlanHash:        planHash,
		ApplyResultHash: applyHash,
		AppliedAt:       &applyTime,
		ObservedAt:      applyTime,
		SourceJobID:     "job-apply-" + suffix,
		SourceOperation: "apply",
		SourceCommandID: applyCmdID,
	}); err != nil {
		t.Fatalf("RecordAppliedStateVerification(Apply): %v", err)
	}

	// Capture original historical Apply facts to prove they stay immutable across upgrade requalification.
	var origVersion, origArchive, origIndex, origSource string
	if err := withTx(func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT release_version, release_archive_sha256, release_index_sha256, inspection_source::text
			FROM stack_applied_states WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3`,
			tenantID, stackID, nodeRef).Scan(&origVersion, &origArchive, &origIndex, &origSource)
	}); err != nil {
		t.Fatalf("load captured inspection_source: %v", err)
	}
	if origVersion != pinOld.Version || origArchive != pinOld.ArchiveSha256 || origIndex != pinOld.ReleaseIndexSha256 || origSource == "" {
		t.Fatalf("unexpected initial applied state: version=%q source=%q", origVersion, origSource)
	}

	// Helper to set automatic_update_support on the worker row.
	setSupport := func(gen *int64, hostThumb, guardVer string, pin *agentpb.StackKitReleasePin, measuredAt, observedAt, heartbeatAt time.Time) {
		t.Helper()
		support := map[string]any{
			"schema":      "homelab.guard-update-support/v1",
			"server":      serverID,
			"host":        hostThumb,
			"observed_at": observedAt,
			"proof": stackkitcommand.InstalledUpdateSupport{
				GuardVersion: guardVer, Version: pin.Version, PlatformOS: pin.PlatformOs, PlatformArch: pin.PlatformArch,
				ArchiveSHA256: pin.ArchiveSha256, ReleaseIndexSHA256: pin.ReleaseIndexSha256, MeasuredAt: measuredAt,
			},
		}
		if gen != nil {
			support["generation"] = *gen
		}
		raw, err := json.Marshal(support)
		if err != nil {
			t.Fatal(err)
		}
		if err := withTx(func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				UPDATE workers SET capabilities_json = jsonb_set(capabilities_json, '{automatic_update_support}', $3::jsonb)
				WHERE tenant_id=$1 AND id=$2`, tenantID, workerID, string(raw)); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE servers SET last_heartbeat_at=$3 WHERE tenant_id=$1 AND id=$2`, tenantID, serverID, heartbeatAt)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Signed Guard + StackKits upgrade to v0.64.16 on the first-gen pairing host (gen 0, agent_token_sha256 present, credential_generation absent).
	gen0 := int64(0)
	setSupport(&gen0, thumbA, "v0.60.2", pinNew, now.Add(-10*time.Second), now.Add(-5*time.Second), now.Add(-2*time.Second))

	var offered *agentpb.StackKitCommand
	if err := withTx(func(tx *sql.Tx) error {
		var offerErr error
		offered, _, offerErr = controlplane.OfferUpdateInspectionTx(ctx, tx, tenantID, workerID, serverID, 0)
		return offerErr
	}); err != nil {
		t.Fatalf("OfferUpdateInspectionTx after upgrade on first-gen pairing host: %v", err)
	}
	if offered == nil || offered.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE ||
		offered.Release == nil || offered.Release.Version != pinNew.Version || offered.Release.ArchiveSha256 != pinNew.ArchiveSha256 {
		t.Fatalf("offered inspection = %+v, want inspect-update on %s", offered, pinNew.Version)
	}

	// Record fresh inspection measurement for v0.64.16.
	recordMeasurement := func(cmd *agentpb.StackKitCommand, generation int64) error {
		observedAt := time.Unix(cmd.UpdateInspection.IssuedAtUnix, 0).UTC().Add(time.Second)
		if observedAt.After(time.Now().UTC()) {
			observedAt = time.Now().UTC().Truncate(time.Second)
		}
		env, err := json.Marshal(map[string]any{
			"schemaVersion": stackkitcommand.CommandResultVersion,
			"command":       stackkitcommand.ResultCommandName(cmd.Operation),
			"status":        "success",
			"data": stackkitcommand.UpdateInspection{
				APIVersion:     "stackkit.application-update-inspection/v1",
				Observation:    "measured",
				ObservedAt:     observedAt,
				StackID:        instanceID,
				NodeRef:        nodeRef,
				WorkloadRef:    workloadRef,
				Module:         moduleRef,
				ServiceKey:     serviceKey,
				UseCase:        useCase,
				Kit:            "basement-kit",
				OSPin:          "ubuntu-24.04",
				Arch:           "amd64",
				SpecHash:       specHash,
				PlanHash:       planHash,
				ApplyHash:      applyHash,
				Intent:         "running",
				IntentRevision: 1,
				IntentDigest:   intentDigest,
				Version:        "1.37.2",
				Image:          "ghcr.io/dani-garcia/vaultwarden:1.37.2",
				ImageDigest:    oldImageDigest,
				PlatformDigest: oldPlatformDigest,
				Health:         "healthy",
				StartedAt:      observedAt.Add(-time.Minute),
			},
		})
		if err != nil {
			return err
		}
		res := &agentpb.StackKitResult{
			CommandId:                  cmd.CommandId,
			Success:                    true,
			CommandResultSchemaVersion: stackkitcommand.CommandResultVersion,
			CommandResultJson:          env,
			Release:                    cmd.Release,
		}
		report := guardbinding.ResultReport{State: guardbinding.ReportTerminal, Revision: 1, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(env))}
		return withTx(func(tx *sql.Tx) error {
			return controlplane.RecordUpdateInspectionTx(ctx, tx, tenantID, workerID, serverID, generation, cmd, report, res)
		})
	}
	if err := recordMeasurement(offered, 0); err != nil {
		t.Fatalf("RecordUpdateInspectionTx on upgraded release: %v", err)
	}

	// Verify historical Apply facts remained 100% immutable!
	var afterVersion, afterArchive, afterIndex, afterSource string
	if err := withTx(func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT release_version, release_archive_sha256, release_index_sha256, inspection_source::text
			FROM stack_applied_states WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3`,
			tenantID, stackID, nodeRef).Scan(&afterVersion, &afterArchive, &afterIndex, &afterSource)
	}); err != nil {
		t.Fatal(err)
	}
	if afterVersion != origVersion || afterArchive != origArchive || afterIndex != origIndex || afterSource != origSource {
		t.Fatalf("historical Apply facts mutated!\nbefore: %s %s %s %s\nafter:  %s %s %s %s", origVersion, origArchive, origIndex, origSource, afterVersion, afterArchive, afterIndex, afterSource)
	}

	// Verify CurrentUpdateInspectionTx and InstalledApplicationEvidenceTx return fresh evidence for the upgraded runtime.
	if err := withTx(func(tx *sql.Tx) error {
		sample, err := controlplane.CurrentUpdateInspectionTx(ctx, tx, tenantID, workerID, serverID, 0, serviceID, workloadRef)
		if err != nil {
			return fmt.Errorf("CurrentUpdateInspectionTx: %w", err)
		}
		if sample.PlatformDigest != oldPlatformDigest {
			return fmt.Errorf("unexpected platform digest: %q", sample.PlatformDigest)
		}
		if err := store.LockInstalledApplicationTx(ctx, tx, tenantID, stackID, serverID); err != nil {
			return fmt.Errorf("LockInstalledApplicationTx: %w", err)
		}
		raw, err := store.InstalledApplicationEvidenceTx(ctx, tx, tenantID, stackID, serverID, workerID, serviceID, serviceKey)
		if err != nil {
			return fmt.Errorf("InstalledApplicationEvidenceTx: %w", err)
		}
		var doc struct {
			GuardVersion string `json:"guard_version"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || doc.GuardVersion != "v0.60.2" {
			return fmt.Errorf("unexpected evidence: %s (%v)", string(raw), err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify BindAutomaticUpdateTx admits upgraded v0.64.16 at both enqueue and offer (gen 0) and refuses old v0.64.15.
	deadline := now.Add(15 * time.Minute).UTC().Truncate(time.Second)
	grantIssued := now.Add(-time.Minute).UTC().Truncate(time.Second)
	grantExpires := now.Add(10 * time.Minute).UTC().Truncate(time.Second)
	capID := uuid.Must(uuid.NewV7()).String()
	claimID := "app-update-" + suffix
	grant := &wire.Capability{
		SchemaVersion:     wire.SchemaVersion,
		Audience:          wire.Audience,
		CapabilityID:      capID,
		IssuerID:          issuerID,
		KeyID:             keyID,
		UIManagerRef:      "urn:kombify:homelab:deployment:" + stackID,
		RILRef:            "urn:kombify:homelab:ril:" + stackID,
		StackID:           instanceID,
		OwnerRef:          ownerRef,
		AllowedOperations: []string{wire.OperationApplicationReleaseUpdate},
		IssuedAt:          grantIssued.Format(time.RFC3339),
		ExpiresAt:         grantExpires.Format(time.RFC3339),
		ApplicationRelease: &wire.ApplicationRelease{
			UseCaseRef:                        useCase,
			TargetRelease:                     "1.37.5",
			TargetDigest:                      targetIndexDigest,
			ReleaseKind:                       "tested",
			ExpectedOldPlatformManifestDigest: oldPlatformDigest,
			ExecuteBefore:                     deadline.Format(time.RFC3339),
		},
	}
	if err := grant.ValidateClaims(); err != nil {
		t.Fatalf("grant.ValidateClaims: %v", err)
	}
	grant.Sign(priv)
	capBytes := grant.Canonical()
	jobPayload, err := json.Marshal(map[string]any{
		"operation":                             "application_update",
		"tenant_id":                             tenantID,
		"owner_id":                              ownerID,
		"stackkit_instance_id":                  instanceID,
		"agent_id":                              workerID,
		"managed_runtime_server_id":             serverID,
		"service_id":                            serviceID,
		"service_key":                           serviceKey,
		"workload_ref":                          workloadRef,
		"automatic_policy_authorized":           true,
		"owner_approved":                        false,
		"automatic_policy_claim_id":             claimID,
		"durable_job_id":                        claimID,
		"use_case":                              useCase,
		"application_version":                   "1.37.5",
		"application_digest":                    targetIndexDigest,
		"expected_old_platform_manifest_digest": oldPlatformDigest,
		"automatic_execute_before":              deadline.Format(time.RFC3339),
		"working_directory":                     workDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := withTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_update_tenant_breakers (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING`, tenantID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO app_update_policy_claims (id, tenant_id, server_id, workload_ref, status, expected_old_platform_manifest_digest, target_index_digest, target_platform_manifest_digest, qualification_receipt_sha256, execute_before, application_module, target_version, created_at)
			VALUES ($1, $2, $3, $4, 'dispatched', $5, $6, $7, $8, $9, $10, '1.37.5', $11)`,
			claimID, tenantID, serverID, workloadRef, oldPlatformDigest, targetIndexDigest, targetPlatformDigest, receiptSHA, deadline, moduleRef, now.Add(-30*time.Second)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO advanced_capability_issuances (tenant_id, capability_id, stack_id, stackkit_stack_id, owner_ref, operations, issuer_id, key_id, issued_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, ARRAY['application-release.update']::text[], $6, $7, $8, $9)`,
			tenantID, capID, stackID, instanceID, ownerRef, issuerID, keyID, grantIssued, grantExpires); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, started_at, execution_owner_id, execution_lease_expires_at)
			VALUES ($1, $2, $3, 'stackkit_lifecycle', 'running', $4::jsonb, $5, $6, $7)`,
			claimID, tenantID, stackID, string(jobPayload), now.Add(-20*time.Second), controlplane.ProcessExecutionOwnerID(), now.Add(5*time.Minute))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	makeUpdateCmd := func(pin *agentpb.StackKitReleasePin) *agentpb.StackKitCommand {
		return &agentpb.StackKitCommand{
			CommandId:                 claimID,
			Operation:                 agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE,
			WorkingDirectory:          workDir,
			SpecPath:                  specPath,
			StackkitInstanceId:        instanceID,
			Release:                   pin,
			LocalNodeRef:              nodeRef,
			LocalSiteRef:              siteRef,
			LocalExecutionChannelRef:  channelRef,
			UseCase:                   useCase,
			ApplicationVersion:        "1.37.5",
			ApplicationDigest:         targetIndexDigest,
			AutomaticPolicyAuthorized: true,
			AdvancedCapability:        capBytes,
		}
	}
	// Stale pre-upgrade release command MUST be refused!
	if err := withTx(func(tx *sql.Tx) error {
		_, err := controlplane.BindAutomaticUpdateTx(ctx, tx, tenantID, workerID, makeUpdateCmd(pinOld), nil)
		return err
	}); !errors.Is(err, controlplane.ErrAutomaticDispatchMismatch) {
		t.Fatalf("BindAutomaticUpdateTx with stale pre-upgrade release = %v, want ErrAutomaticDispatchMismatch", err)
	}
	// Upgraded release command succeeds at enqueue AND at first offer with generation 0!
	if err := withTx(func(tx *sql.Tx) error {
		_, err := controlplane.BindAutomaticUpdateTx(ctx, tx, tenantID, workerID, makeUpdateCmd(pinNew), nil)
		return err
	}); err != nil {
		t.Fatalf("BindAutomaticUpdateTx(enqueue) on upgraded release: %v", err)
	}
	if err := withTx(func(tx *sql.Tx) error {
		_, err := controlplane.BindAutomaticUpdateTx(ctx, tx, tenantID, workerID, makeUpdateCmd(pinNew), &controlplane.AutomaticOffer{
			ServerID: serverID, Generation: 0, AuthorityExpiresAt: grantExpires,
		})
		return err
	}); err != nil {
		t.Fatalf("BindAutomaticUpdateTx(offer, gen 0) on upgraded release: %v", err)
	}

	// 4. Negative controls: every refusal is sandwiched between explicit passing assertions.
	expectAdmitted := func(name string, gen int64) {
		t.Helper()
		if err := withTx(func(tx *sql.Tx) error {
			_, err := controlplane.CurrentUpdateInspectionTx(ctx, tx, tenantID, workerID, serverID, gen, serviceID, workloadRef)
			return err
		}); err != nil {
			t.Fatalf("%s: CurrentUpdateInspectionTx = %v, want nil", name, err)
		}
	}
	expectRefused := func(name string, gen int64) {
		t.Helper()
		err := withTx(func(tx *sql.Tx) error {
			_, err := controlplane.CurrentUpdateInspectionTx(ctx, tx, tenantID, workerID, serverID, gen, serviceID, workloadRef)
			return err
		})
		if !errors.Is(err, controlplane.ErrInspectionMismatch) {
			t.Errorf("%s: CurrentUpdateInspectionTx = %v, want ErrInspectionMismatch", name, err)
		}
	}
	setIdentityBinding := func(binding string) {
		t.Helper()
		if err := withTx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE workers SET capabilities_json = jsonb_set(capabilities_json, '{identity_binding}', to_jsonb($3::text)) WHERE tenant_id=$1 AND id=$2`, tenantID, workerID, binding)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	expectAdmitted("gen-0 baseline before negative controls", 0)

	// 4a. Downgrade refused; valid proof restores admittance.
	downgradePin := &agentpb.StackKitReleasePin{
		Version: "v0.64.14", PlatformOs: "linux", PlatformArch: "amd64",
		ArchiveSha256: strings.Repeat("e", 64), ReleaseIndexSha256: strings.Repeat("f", 64),
	}
	setSupport(&gen0, thumbA, "v0.60.2", downgradePin, now.Add(-10*time.Second), now.Add(-5*time.Second), now.Add(-2*time.Second))
	expectRefused("downgrade release", 0)
	setSupport(&gen0, thumbA, "v0.60.2", pinNew, now.Add(-10*time.Second), now.Add(-5*time.Second), now.Add(-2*time.Second))
	expectAdmitted("restored after downgrade", 0)

	// 4b. Missing generation in heartbeat proof refused.
	setSupport(nil, thumbA, "v0.60.2", pinNew, now.Add(-10*time.Second), now.Add(-5*time.Second), now.Add(-2*time.Second))
	expectRefused("missing generation in heartbeat proof", 0)
	setSupport(&gen0, thumbA, "v0.60.2", pinNew, now.Add(-10*time.Second), now.Add(-5*time.Second), now.Add(-2*time.Second))
	expectAdmitted("restored after missing generation", 0)

	// 4c. Legacy bearer identity_binding at gen 0 refused.
	setIdentityBinding(controlplane.IdentityBindingLegacyBearer)
	expectRefused("legacy_bearer at gen 0", 0)
	setIdentityBinding(controlplane.IdentityBindingHostKey)
	expectAdmitted("restored after legacy_bearer at gen 0", 0)

	// 4d. Corrupted CAS rotation metadata without positive credential_generation refused.
	if err := withTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workers SET resources_json = resources_json || jsonb_build_object('enrollment_request_sha256', $3::text) WHERE tenant_id=$1 AND id=$2`, tenantID, workerID, strings.Repeat("7", 64))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	expectRefused("corrupted CAS rotation metadata at gen 0", 0)
	if err := withTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workers SET resources_json = resources_json - 'enrollment_request_sha256' WHERE tenant_id=$1 AND id=$2`, tenantID, workerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	expectAdmitted("restored after corrupted CAS metadata at gen 0", 0)

	// 4e. Unknown identity states (issued_unconfirmed, upgrade_pending) refused.
	for _, st := range []string{controlplane.WorkerIdentityIssuedUnconfirmed, controlplane.WorkerIdentityUpgradePending} {
		if err := withTx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE worker_identities SET state=$3 WHERE tenant_id=$1 AND worker_id=$2`, tenantID, workerID, st)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		expectRefused("unknown identity state "+st, 0)
	}
	if err := withTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE worker_identities SET state='bound' WHERE tenant_id=$1 AND worker_id=$2`, tenantID, workerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	expectAdmitted("restored after unknown identity states", 0)

	// 4f. Valid CAS credential rotation (gen 0 -> gen 1): stale gen-0 proof refused; fresh gen-1 requalifies;
	// then legacy_bearer MUST be refused even with a valid gen-1 measurement in place!
	if _, err := store.CompareAndSwapWorkerCredential(ctx, controlplane.WorkerCredentialCAS{
		TenantID: tenantID, WorkerID: workerID,
		Expected: controlplane.WorkerCredentialState{TokenSHA256: pairingTokenHash, Generation: 0},
		Next: controlplane.WorkerCredentialState{
			TokenSHA256: strings.Repeat("8", 64), RequestSHA256: strings.Repeat("7", 64),
			IdempotencySHA256: strings.Repeat("6", 64), Generation: 1,
		},
	}); err != nil {
		t.Fatalf("CompareAndSwapWorkerCredential 0->1: %v", err)
	}
	expectRefused("rotated credential with stale gen-0 proof", 0)
	expectRefused("rotated credential with stale gen-0 proof checked at gen 1", 1)

	gen1 := int64(1)
	setSupport(&gen1, thumbA, "v0.60.2", pinNew, now.Add(-8*time.Second), now.Add(-4*time.Second), now.Add(-1*time.Second))
	// Prior gen-0 measurement is invalidated by generation change, so a fresh gen-1 inspection is offered.
	expectRefused("gen-0 measurement after rotation to gen 1", 1)
	var gen1Offer *agentpb.StackKitCommand
	if err := withTx(func(tx *sql.Tx) error {
		var offerErr error
		gen1Offer, _, offerErr = controlplane.OfferUpdateInspectionTx(ctx, tx, tenantID, workerID, serverID, 1)
		return offerErr
	}); err != nil || gen1Offer == nil {
		t.Fatalf("OfferUpdateInspectionTx after rotation to gen 1: offer=%+v err=%v", gen1Offer, err)
	}
	if err := recordMeasurement(gen1Offer, 1); err != nil {
		t.Fatalf("RecordUpdateInspectionTx at gen 1: %v", err)
	}
	expectAdmitted("gen-1 baseline with fresh measurement", 1)

	// Flipping identity_binding to legacy_bearer at gen 1 MUST refuse an otherwise-passing gen-1 installation.
	setIdentityBinding(controlplane.IdentityBindingLegacyBearer)
	expectRefused("legacy_bearer at gen 1", 1)
	setIdentityBinding(controlplane.IdentityBindingHostKey)
	expectAdmitted("gen-1 restored after legacy_bearer", 1)

	// 4g. Held-dispatch release observation (lockHeldDispatch / OfferReleaseReadTx) enforces identity_binding='host_key'.
	if err := withTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE app_update_policy_claims SET status='outcome_unknown' WHERE tenant_id=$1 AND id=$2`, tenantID, claimID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE jobs SET payload_json = jsonb_set(payload_json, '{automatic_update_dispatch}',
				(payload_json->'automatic_update_dispatch') || jsonb_build_object('offered_at', $3::text, 'authority_expires_at', $4::text))
			WHERE tenant_id=$1 AND id=$2`, tenantID, claimID, now.Add(-5*time.Second).Format(time.RFC3339), now.Add(-time.Second).Format(time.RFC3339))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	setIdentityBinding(controlplane.IdentityBindingLegacyBearer)
	if err := withTx(func(tx *sql.Tx) error {
		obsCmd, _, err := controlplane.OfferReleaseReadTx(ctx, tx, tenantID, workerID, serverID, 1)
		if err != nil {
			return err
		}
		if obsCmd != nil {
			return fmt.Errorf("OfferReleaseReadTx under legacy_bearer = %+v, want nil", obsCmd)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	setIdentityBinding(controlplane.IdentityBindingHostKey)
	if err := withTx(func(tx *sql.Tx) error {
		obsCmd, _, err := controlplane.OfferReleaseReadTx(ctx, tx, tenantID, workerID, serverID, 1)
		if err != nil {
			return err
		}
		if obsCmd == nil || obsCmd.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE {
			return fmt.Errorf("OfferReleaseReadTx under host_key = %+v, want observe-release command", obsCmd)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 4h. Revoked host identity refused directly from a passing bound state.
	expectAdmitted("gen-1 passing before revocation", 1)
	if err := store.RevokeWorkerIdentity(ctx, tenantID, workerID, now); err != nil {
		t.Fatalf("RevokeWorkerIdentity: %v", err)
	}
	expectRefused("revoked host identity", 1)

	// Restore bound thumbA and re-assert passing before testing host-key rotation!
	if err := withTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE worker_identities SET state='bound', revoked_at=NULL WHERE tenant_id=$1 AND worker_id=$2`, tenantID, workerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	expectAdmitted("gen-1 restored before host-key rotation", 1)

	// 4i. Rotated host key thumbprint refused directly from a passing bound state.
	if _, err := store.RotateWorkerIdentity(ctx, controlplane.WorkerIdentityRotation{
		TenantID: tenantID, WorkerID: workerID, OldThumbprint: thumbA, NewThumbprint: thumbB,
		NewPublicJWK: `{"crv":"Ed25519","kty":"OKP","x":"b"}`, Now: now, Overlap: time.Minute,
	}); err != nil {
		t.Fatalf("RotateWorkerIdentity: %v", err)
	}
	setSupport(&gen1, thumbB, "v0.60.2", pinNew, now.Add(-6*time.Second), now.Add(-3*time.Second), now)
	expectRefused("rotated host key thumbprint", 1)

	// 5. Explicit recovery path for pre-placement-capture deployment (inspection_source IS NULL):
	// Also proves captureInspectionPlacement refuses legacy_bearer and corrupted gen-0 CAS metadata.
	if err := withTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE worker_identities SET state='bound', revoked_at=NULL, key_thumbprint=$3 WHERE tenant_id=$1 AND worker_id=$2`, tenantID, workerID, thumbA); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE stack_applied_states SET inspection_source=NULL, checked_at=NULL WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3`, tenantID, stackID, nodeRef)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	setSupport(&gen1, thumbA, "v0.60.2", pinNew, now.Add(-6*time.Second), now.Add(-3*time.Second), now)
	if err := withTx(func(tx *sql.Tx) error {
		cmd, _, err := controlplane.OfferUpdateInspectionTx(ctx, tx, tenantID, workerID, serverID, 1)
		if err != nil {
			return err
		}
		if cmd != nil {
			return fmt.Errorf("expected nil offer when inspection_source is absent, got %+v", cmd)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	insertVerifyCmd := func(cmdID string, gen int64) {
		t.Helper()
		verifyCmd := &agentpb.StackKitCommand{
			CommandId: cmdID, Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY,
			WorkingDirectory: workDir, SpecPath: specPath, StackkitInstanceId: instanceID,
			Release: pinOld, LocalNodeRef: nodeRef, LocalSiteRef: siteRef, LocalExecutionChannelRef: channelRef,
		}
		verifyCmdJSON, err := protojson.Marshal(verifyCmd)
		if err != nil {
			t.Fatal(err)
		}
		verifyDigest, err := guardbinding.DigestOf(verifyCmd)
		if err != nil {
			t.Fatal(err)
		}
		if err := withTx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO typed_agent_commands (command_id, tenant_id, agent_id, command_json, result_json, state, expires_at, contract_version, payload_digest, worker_generation)
				VALUES ($1, $2, $3, $4::jsonb, '{"success":true}'::jsonb, 'completed', $5, $6, $7, $8)`,
				cmdID, tenantID, workerID, string(verifyCmdJSON), now.Add(time.Hour), guardbinding.ContractVersion, verifyDigest, gen)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	runVerifyCapture := func(jobID, cmdID string, at time.Time) {
		t.Helper()
		if err := store.RecordAppliedStateVerification(ctx, controlplane.AppliedStateVerification{
			TenantID: tenantID, StackID: stackID, ScopeNodeRef: nodeRef, FromVerify: true,
			ServerIDs: map[string]string{nodeRef: serverID},
			NodeWorkloads: map[string][]controlplane.AppliedWorkload{
				nodeRef: {{WorkloadRef: workloadRef, ModuleRefs: []string{moduleRef}, State: "applied", UseCase: useCase, Alternative: moduleRef, Resolution: "catalog"}},
			},
			Release:         controlplane.AppliedRelease{Version: pinOld.Version, ArchiveSHA256: pinOld.ArchiveSha256, IndexSHA256: pinOld.ReleaseIndexSha256},
			PlanHash:        planHash,
			ApplyResultHash: applyHash,
			AppliedAt:       &applyTime,
			ObservedAt:      at,
			SourceJobID:     jobID,
			SourceOperation: "verify",
			SourceCommandID: cmdID,
		}); err != nil {
			t.Fatalf("RecordAppliedStateVerification(%s): %v", jobID, err)
		}
	}
	inspectionSourceCaptured := func() bool {
		t.Helper()
		var present bool
		if err := withTx(func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT inspection_source IS NOT NULL FROM stack_applied_states WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3`, tenantID, stackID, nodeRef).Scan(&present)
		}); err != nil {
			t.Fatal(err)
		}
		return present
	}

	// 5a. Verify capture under legacy_bearer MUST leave inspection_source NULL.
	verifyLegacyCmdID := "cmd-verify-legacy-" + suffix
	insertVerifyCmd(verifyLegacyCmdID, 1)
	setIdentityBinding(controlplane.IdentityBindingLegacyBearer)
	runVerifyCapture("job-verify-legacy-"+suffix, verifyLegacyCmdID, now.Add(-4*time.Minute))
	if inspectionSourceCaptured() {
		t.Fatal("captureInspectionPlacement captured placement under legacy_bearer")
	}
	setIdentityBinding(controlplane.IdentityBindingHostKey)

	// 5b. Verify capture under gen 0 with corrupted CAS rotation metadata MUST leave inspection_source NULL.
	verifyCorruptCmdID := "cmd-verify-corrupt-" + suffix
	insertVerifyCmd(verifyCorruptCmdID, 0)
	if err := withTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workers SET resources_json = resources_json - 'credential_generation' WHERE tenant_id=$1 AND id=$2`, tenantID, workerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runVerifyCapture("job-verify-corrupt-"+suffix, verifyCorruptCmdID, now.Add(-3*time.Minute))
	if inspectionSourceCaptured() {
		t.Fatal("captureInspectionPlacement captured placement under gen 0 with CAS rotation metadata")
	}
	if err := withTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workers SET resources_json = resources_json || '{"credential_generation":1}'::jsonb WHERE tenant_id=$1 AND id=$2`, tenantID, workerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 5c. Online Verify with original v0.64.15 release under bound host_key captures inspection_source without mutating Apply release facts.
	verifyCmdID := "cmd-verify-" + suffix
	insertVerifyCmd(verifyCmdID, 1)
	runVerifyCapture("job-verify-"+suffix, verifyCmdID, now.Add(-2*time.Minute))
	if !inspectionSourceCaptured() {
		t.Fatal("captureInspectionPlacement failed to capture placement on valid host_key Verify")
	}
	var recoveredOffer *agentpb.StackKitCommand
	if err := withTx(func(tx *sql.Tx) error {
		var offerErr error
		recoveredOffer, _, offerErr = controlplane.OfferUpdateInspectionTx(ctx, tx, tenantID, workerID, serverID, 1)
		return offerErr
	}); err != nil || recoveredOffer == nil || recoveredOffer.Release.Version != pinNew.Version {
		t.Fatalf("OfferUpdateInspectionTx after Verify placement recovery = %+v, err=%v", recoveredOffer, err)
	}
}

type recordingDispatchClient struct {
	mu      sync.Mutex
	events  []productnotifications.ProductEvent
	handler func(productnotifications.ProductEvent) (*productnotifications.DispatchResult, error)
}

func (c *recordingDispatchClient) DispatchProduct(_ context.Context, event productnotifications.ProductEvent) (*productnotifications.DispatchResult, error) {
	c.mu.Lock()
	h := c.handler
	c.mu.Unlock()
	if h != nil {
		res, err := h(event)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.events = append(c.events, event)
		c.mu.Unlock()
		return res, nil
	}
	c.mu.Lock()
	c.events = append(c.events, event)
	c.mu.Unlock()
	return &productnotifications.DispatchResult{
		DispatchID: uuid.NewString(),
		FeedItemID: uuid.NewString(),
		Status:     "delivered",
	}, nil
}

func (c *recordingDispatchClient) snapshot() []productnotifications.ProductEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]productnotifications.ProductEvent, len(c.events))
	copy(out, c.events)
	return out
}

func (c *recordingDispatchClient) setHandler(h func(productnotifications.ProductEvent) (*productnotifications.DispatchResult, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handler = h
}

func (c *recordingDispatchClient) forKey(key string) []productnotifications.ProductEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []productnotifications.ProductEvent
	for _, ev := range c.events {
		if ev.IdempotencyKey == key {
			out = append(out, ev)
		}
	}
	return out
}

// TestIntegrationAutomaticUpdateObservationFeedDelivery proves platform-m09kf.13.19.12
// end-to-end against real PostgreSQL FORCE-RLS non-owner roles, hosted webOrigin
// link resolution, system-database routing, signed Guard release reads, ordering,
// retries, deduplication, privacy safety, fail-closed tampering/conflict refusal,
// and cross-owner isolation while preserving the original alert and mutation hold.
func TestIntegrationAutomaticUpdateObservationFeedDelivery(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("HOMELAB_TEST_POSTGRES_URL"))
	if dsn == "" {
		t.Skip("HOMELAB_TEST_POSTGRES_URL not set; skipping Postgres integration test")
	}
	adminDB, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: dsn, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	ctx := t.Context()
	if err := adminDB.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// Provision two non-owner NOSUPERUSER NOBYPASSRLS roles:
	// - sysRole exercises FORCE-RLS tenant tables with finite runtime-system privileges.
	// - appRole has NO inventory privileges (modeling hosted techstack_application
	//   without an Edge context token under Migration 191), proving the outbox
	//   always routes claim/process/sweep through tenantcontext.WithSystemDatabase.
	var schema string
	if err := adminDB.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	roleSuffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	sysRole := "obs_sys_" + roleSuffix
	appRole := "obs_app_" + roleSuffix
	sysPass := strings.ReplaceAll(uuid.NewString(), "-", "")
	appPass := strings.ReplaceAll(uuid.NewString(), "-", "")
	qSys := pgx.Identifier{sysRole}.Sanitize()
	qApp := pgx.Identifier{appRole}.Sanitize()

	// Role creation requires CREATEROLE/superuser while Migrate requires the
	// non-bypass owner; use HOMELAB_TEST_POSTGRES_SUPERUSER_URL (targeted at the
	// same database) for role lifecycle when set.
	roleAdminDB := adminDB.DB
	if superDSN := strings.TrimSpace(os.Getenv("HOMELAB_TEST_POSTGRES_SUPERUSER_URL")); superDSN != "" {
		ownerCfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		superCfg, err := pgx.ParseConfig(superDSN)
		if err != nil {
			t.Fatal(err)
		}
		if ownerCfg.Database != "" {
			superCfg.Database = ownerCfg.Database
		}
		pool := stdlib.OpenDB(*superCfg)
		t.Cleanup(func() { _ = pool.Close() })
		roleAdminDB = pool
	}

	for _, stmt := range []string{
		"CREATE ROLE " + qSys + " LOGIN NOSUPERUSER NOBYPASSRLS NOINHERIT PASSWORD '" + sysPass + "'",
		"CREATE ROLE " + qApp + " LOGIN NOSUPERUSER NOBYPASSRLS NOINHERIT PASSWORD '" + appPass + "'",
	} {
		if _, err := roleAdminDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("role setup %q: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = roleAdminDB.ExecContext(cleanCtx, "DROP OWNED BY "+qSys)
		_, _ = roleAdminDB.ExecContext(cleanCtx, "DROP ROLE IF EXISTS "+qSys)
		_, _ = roleAdminDB.ExecContext(cleanCtx, "DROP OWNED BY "+qApp)
		_, _ = roleAdminDB.ExecContext(cleanCtx, "DROP ROLE IF EXISTS "+qApp)
	})

	var dbName string
	if err := adminDB.QueryRowContext(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatal(err)
	}
	quotedDB := pgx.Identifier{dbName}.Sanitize()

	for _, stmt := range []string{
		"GRANT CONNECT ON DATABASE " + quotedDB + " TO " + qSys + ", " + qApp,
		"GRANT USAGE ON SCHEMA " + quotedSchema + " TO " + qSys + ", " + qApp,
		"GRANT SELECT, INSERT, UPDATE ON TABLE " +
			quotedSchema + ".techstack_tenants, " +
			quotedSchema + ".techstack_notification_outbox, " +
			quotedSchema + ".app_update_policy_claims, " +
			quotedSchema + ".app_update_tenant_breakers, " +
			quotedSchema + ".jobs, " +
			quotedSchema + ".servers, " +
			quotedSchema + ".stacks, " +
			quotedSchema + ".workers, " +
			quotedSchema + ".worker_identities, " +
			quotedSchema + ".services, " +
			quotedSchema + ".advanced_capability_issuances, " +
			quotedSchema + ".advanced_trust_bindings, " +
			quotedSchema + ".stack_applied_states TO " + qSys,
		"GRANT EXECUTE ON FUNCTION " + quotedSchema + ".app_update_release_held(text,text,text,text,text,text) TO " + qSys,
	} {
		if _, err := adminDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("role grant %q: %v", stmt, err)
		}
	}

	openRolePool := func(user, pass string) *sql.DB {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.User = user
		cfg.Password = pass
		pool := stdlib.OpenDB(*cfg)
		pool.SetMaxOpenConns(8)
		t.Cleanup(func() { _ = pool.Close() })
		if err := pool.PingContext(ctx); err != nil {
			t.Fatalf("ping as %s: %v", user, err)
		}
		return pool
	}
	sysPool := openRolePool(sysRole, sysPass)
	appPool := openRolePool(appRole, appPass)

	// Confirm FORCE-RLS is genuinely active for sysPool (non-superuser, non-bypassrls).
	for _, table := range []string{"jobs", "servers", "stacks", "services", "workers", "worker_identities"} {
		var isSuper, bypass, rlsActive bool
		if err := sysPool.QueryRowContext(ctx, `
			SELECT r.rolsuper, r.rolbypassrls, row_security_active($1::regclass)
			FROM pg_roles r WHERE r.rolname = current_user`, schema+"."+table).Scan(&isSuper, &bypass, &rlsActive); err != nil {
			t.Fatalf("rls check %s: %v", table, err)
		}
		if isSuper || bypass || !rlsActive {
			t.Fatalf("sysPool on %s does not enforce RLS: super=%v bypass=%v active=%v", table, isSuper, bypass, rlsActive)
		}
	}

	const hostedOrigin = "https://homelab.kombify.io"
	sysCtx := tenantcontext.WithSystemDatabase(ctx, appPool, sysPool)
	client := &recordingDispatchClient{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	outbox := productnotifications.NewOutbox(appPool, client, logger, hostedOrigin)

	// Track all claims/outbox keys seeded by this test so cleanup leaves zero stale rows.
	var seededClaims []string
	var seededOutboxKeys []string
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, id := range seededClaims {
			_, _ = adminDB.ExecContext(cleanCtx, `DELETE FROM techstack_notification_outbox WHERE idempotency_key LIKE $1`, "homelab:application-update:"+id+":%")
			_, _ = adminDB.ExecContext(cleanCtx, `DELETE FROM app_update_policy_claims WHERE id=$1`, id)
		}
		for _, key := range seededOutboxKeys {
			_, _ = adminDB.ExecContext(cleanCtx, `DELETE FROM techstack_notification_outbox WHERE idempotency_key=$1`, key)
		}
	})

	// Deterministic sweep/drain helpers: poll until condition holds (up to 5s) instead of
	// relying on fixed wall-clock sleep budgets that can flake on loaded CI runners.
	sweepUntil := func(c context.Context, desc string, cond func() bool) {
		t.Helper()
		sweepCtx, cancel := context.WithTimeout(c, 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			outbox.RunAutomaticUpdateNotices(sweepCtx)
		}()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if cond() {
				cancel()
				<-done
				return
			}
			select {
			case <-sweepCtx.Done():
				<-done
				t.Fatalf("timed out waiting for notice sweep condition: %s", desc)
			case <-ticker.C:
			}
		}
	}
	drainUntil := func(c context.Context, desc string, cond func() bool) {
		t.Helper()
		runCtx, cancel := context.WithTimeout(c, 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			outbox.Run(runCtx)
		}()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if cond() {
				cancel()
				<-done
				return
			}
			select {
			case <-runCtx.Done():
				<-done
				t.Fatalf("timed out waiting for outbox drain condition: %s", desc)
			case <-ticker.C:
			}
		}
	}
	// drainSentinel enqueues a sentinel row ordered after all currently due rows and
	// waits for it to be dispatched, proving every earlier due row was processed.
	drainSentinel := func(c context.Context, tag string) {
		t.Helper()
		key := "homelab:test-sentinel:" + tag + ":" + uuid.NewString()
		seededOutboxKeys = append(seededOutboxKeys, key)
		if _, err := sysPool.ExecContext(ctx, `
			INSERT INTO techstack_notification_outbox (idempotency_key, tenant_id, auth0_user_id, topic_slug, payload_json, next_attempt_at)
			VALUES ($1, $2, $3, 'jobs.completed', '{"sentinel":true}'::jsonb, now() + interval '5 milliseconds')`,
			key, "obs-sentinel-"+roleSuffix, "auth0|sentinel"); err != nil {
			t.Fatal(err)
		}
		drainUntil(c, "sentinel "+tag, func() bool {
			return len(client.forKey(key)) == 1
		})
	}

	type heldFixture struct {
		tenantID, ownerID, stackID, serverID, workerID, serviceID, serviceKey, workloadRef string
		instanceID, nodeRef, siteRef, channelRef, workDir, specPath                        string
		claimID, capID, capSHA256, thumbprint, useCase, targetVersion, oldVersion          string
		oldPlatform, targetIndex, targetPlatform, containerID                              string
		pin                                                                                *agentpb.StackKitReleasePin
	}

	seedHeldClaim := func(label, tenantID, ownerID string) heldFixture {
		t.Helper()
		suf := label + "-" + uuid.NewString()[:8]
		claimID := "claim-" + suf
		if strings.HasPrefix(label, "zzz-") {
			claimID = suf
		}
		seededClaims = append(seededClaims, claimID)
		f := heldFixture{
			tenantID:       tenantID,
			ownerID:        ownerID,
			stackID:        "stk-" + suf,
			serverID:       "srv-" + suf,
			workerID:       "wrk-" + suf,
			serviceID:      "svc/" + suf, // includes '/' to verify URL escaping in deep_link/link_url
			serviceKey:     "vaultwarden:vaultwarden",
			workloadRef:    "wl:vaultwarden:" + suf,
			instanceID:     "inst-" + suf,
			nodeRef:        "node-" + suf,
			siteRef:        "site-" + suf,
			channelRef:     "chan-" + suf,
			workDir:        "/var/lib/kombify/stackkit-" + suf,
			specPath:       "/var/lib/kombify/stackkit-" + suf + "/stack-spec.yaml",
			claimID:        claimID,
			capID:          uuid.Must(uuid.NewV7()).String(),
			thumbprint:     "thumb-" + suf,
			useCase:        "vaultwarden",
			targetVersion:  "1.37.5",
			oldVersion:     "1.37.2",
			oldPlatform:    "sha256:" + strings.Repeat("1", 64),
			targetIndex:    "sha256:" + strings.Repeat("2", 64),
			targetPlatform: "sha256:" + strings.Repeat("3", 64),
			containerID:    strings.Repeat("c", 64),
			pin: &agentpb.StackKitReleasePin{
				Version: "v0.66.17", PlatformOs: "linux", PlatformArch: "amd64",
				ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64),
			},
		}
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Second)
		deadline := now.Add(5 * time.Minute)
		grantIssued := now.Add(-2 * time.Minute)
		grantExpires := now.Add(-2 * time.Second) // expired so OfferReleaseReadTx is immediately eligible
		offeredAt := now.Add(-30 * time.Second)
		ownerRef := "owner/local/" + strings.Repeat("a", 32)
		issuerID := "homelab"
		keyID := wire.KeyID(pub)
		bundleSHA := "sha256:" + strings.Repeat("6", 64)

		grant := &wire.Capability{
			SchemaVersion:     wire.SchemaVersion,
			Audience:          wire.Audience,
			CapabilityID:      f.capID,
			IssuerID:          issuerID,
			KeyID:             keyID,
			UIManagerRef:      "urn:kombify:homelab:deployment:" + f.stackID,
			RILRef:            "urn:kombify:homelab:ril:" + f.stackID,
			StackID:           f.instanceID,
			OwnerRef:          ownerRef,
			AllowedOperations: []string{wire.OperationApplicationReleaseUpdate},
			IssuedAt:          grantIssued.Format(time.RFC3339),
			ExpiresAt:         deadline.Format(time.RFC3339),
			ApplicationRelease: &wire.ApplicationRelease{
				UseCaseRef:                        f.useCase,
				TargetRelease:                     f.targetVersion,
				TargetDigest:                      f.targetIndex,
				ReleaseKind:                       "tested",
				ExpectedOldPlatformManifestDigest: f.oldPlatform,
				ExecuteBefore:                     deadline.Format(time.RFC3339),
			},
		}
		if err := grant.ValidateClaims(); err != nil {
			t.Fatal(err)
		}
		grant.Sign(priv)
		capBytes := grant.Canonical()
		f.capSHA256 = fmt.Sprintf("sha256:%x", sha256.Sum256(capBytes))

		dispatchObj := map[string]any{
			"release":              f.pin,
			"instance_id":          f.instanceID,
			"host_thumbprint":      f.thumbprint,
			"working_directory":    f.workDir,
			"spec_path":            f.specPath,
			"node_ref":             f.nodeRef,
			"site_ref":             f.siteRef,
			"channel_ref":          f.channelRef,
			"tenant_id":            f.tenantID,
			"stack_id":             f.stackID,
			"server_id":            f.serverID,
			"agent_id":             f.workerID,
			"workload_ref":         f.workloadRef,
			"command_id":           f.claimID,
			"capability_id":        f.capID,
			"capability_sha256":    f.capSHA256,
			"payload_digest":       strings.Repeat("d", 64),
			"expires_at":           deadline.Format(time.RFC3339Nano),
			"worker_generation":    int64(1),
			"offered_at":           offeredAt.Format(time.RFC3339Nano),
			"authority_expires_at": grantExpires.Format(time.RFC3339Nano),
		}
		jobPayload, err := json.Marshal(map[string]any{
			"operation":                             "application_update",
			"tenant_id":                             f.tenantID,
			"owner_id":                              f.ownerID,
			"stackkit_instance_id":                  f.instanceID,
			"agent_id":                              f.workerID,
			"managed_runtime_server_id":             f.serverID,
			"service_id":                            f.serviceID,
			"service_key":                           f.serviceKey,
			"workload_ref":                          f.workloadRef,
			"automatic_policy_authorized":           true,
			"owner_approved":                        false,
			"automatic_policy_claim_id":             f.claimID,
			"durable_job_id":                        f.claimID,
			"use_case":                              f.useCase,
			"application_version":                   f.targetVersion,
			"application_digest":                    f.targetIndex,
			"expected_old_platform_manifest_digest": f.oldPlatform,
			"automatic_execute_before":              deadline.Format(time.RFC3339),
			"working_directory":                     f.workDir,
			"automatic_update_dispatch":             dispatchObj,
		})
		if err != nil {
			t.Fatal(err)
		}

		tx, err := tenantcontext.Begin(sysCtx, appPool, nil, f.tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `INSERT INTO techstack_tenants (id, display_name, kind, status) VALUES ($1, $1, 'saas', 'active') ON CONFLICT DO NOTHING`, f.tenantID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO stacks (id, tenant_id, name, owner_subject_id, stackkit_instance_id, status)
			VALUES ($1, $2, $5, $3, $4, 'active')`, f.stackID, f.tenantID, f.ownerID, f.instanceID, "stack-"+suf); err != nil {
			t.Fatal(err)
		}
		workerCaps, _ := json.Marshal(map[string]any{
			"server_id":        f.serverID,
			"runtime_agent_id": f.workerID,
			"identity_binding": controlplane.IdentityBindingHostKey,
		})
		workerRes, _ := json.Marshal(map[string]any{
			controlplane.WorkerCredentialGenerationResourceKey: 1,
			"stackkits_update_behavior": map[string]any{
				"behavior": "automatic",
				"set_by":   f.ownerID,
				"set_at":   now.Add(-time.Hour).Format(time.RFC3339),
			},
		})
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workers (id, tenant_id, stack_id, owner_subject_id, hostname, status, type, approved, capabilities_json, resources_json)
			VALUES ($1, $2, $3, $4, 'node', 'online', 'runtime', true, $5::jsonb, $6::jsonb)`,
			f.workerID, f.tenantID, f.stackID, f.ownerID, string(workerCaps), string(workerRes)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO worker_identities (tenant_id, worker_id, state, key_thumbprint, public_key_jwk, confirmed_at)
			VALUES ($1, $2, 'bound', $3, '{"crv":"Ed25519","kty":"OKP","x":"a"}'::jsonb, now())`,
			f.tenantID, f.workerID, f.thumbprint); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO servers (id, tenant_id, stack_id, worker_id, owner_subject_id, name, lifecycle_state)
			VALUES ($1, $2, $3, $4, $5, 'srv', 'active')`,
			f.serverID, f.tenantID, f.stackID, f.workerID, f.ownerID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO services (id, tenant_id, stack_id, server_id, target_kind, service_key, source, name, management_state, mutation_lock_state, desired_state, observed_state, health_state)
			VALUES ($1, $2, $3, $4, 'server', $5, $6, 'Vaultwarden', 'managed', 'unlocked', 'running', 'running', 'healthy')`,
			f.serviceID, f.tenantID, f.stackID, f.serverID, f.serviceKey, serviceregistry.SourceStackKitsInventory); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO advanced_trust_bindings (tenant_id, stack_id, stackkit_stack_id, owner_ref, bundle_sha256, issuer_id, key_id, imported_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			f.tenantID, f.stackID, f.instanceID, ownerRef, bundleSHA, issuerID, keyID, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO advanced_capability_issuances (tenant_id, capability_id, stack_id, stackkit_stack_id, owner_ref, operations, issuer_id, key_id, issued_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, ARRAY['application-release.update']::text[], $6, $7, $8, $9)`,
			f.tenantID, f.capID, f.stackID, f.instanceID, ownerRef, issuerID, keyID, grantIssued, deadline); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_update_tenant_breakers (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING`, f.tenantID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO app_update_policy_claims (id, tenant_id, server_id, workload_ref, status, expected_old_platform_manifest_digest, target_index_digest, target_platform_manifest_digest, qualification_receipt_sha256, execute_before, application_module, target_version, reason, created_at)
			VALUES ($1, $2, $3, $4, 'outcome_unknown', $5, $6, $7, $8, $9, 'vaultwarden', $10, 'lost_reply', $11)`,
			f.claimID, f.tenantID, f.serverID, f.workloadRef, f.oldPlatform, f.targetIndex, f.targetPlatform, strings.Repeat("9", 64), deadline, f.targetVersion, now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, started_at)
			VALUES ($1, $2, $3, 'stackkit_lifecycle', 'failed', $4::jsonb, $5)`,
			f.claimID, f.tenantID, f.stackID, string(jobPayload), offeredAt); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return f
	}

	recordObservation := func(f heldFixture, kind, opState, version, platformDigest, reason string, rev int64) {
		t.Helper()
		tx, err := tenantcontext.Begin(sysCtx, appPool, nil, f.tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		cmd, _, err := controlplane.OfferReleaseReadTx(sysCtx, tx, f.tenantID, f.workerID, f.serverID, 1)
		if err != nil || cmd == nil {
			t.Fatalf("OfferReleaseReadTx(%s): cmd=%+v err=%v", f.claimID, cmd, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// Record the signed Guard read result via the real RecordReleaseReadTx path.
		var observedAt time.Time
		if err := sysPool.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&observedAt); err != nil {
			t.Fatal(err)
		}
		observedAt = observedAt.UTC()
		data := map[string]any{
			"apiVersion":        "stackkit.application-release-observation/v1",
			"observation":       kind,
			"observed_at":       observedAt.Format(time.RFC3339Nano),
			"capability_sha256": f.capSHA256,
		}
		if kind == "unresolved" {
			data["reason_code"] = reason
		} else {
			data["capability_id"] = f.capID
			data["operation_id"] = fmt.Sprintf("release.%s.%s", f.useCase, observedAt.Format("20060102T150405Z"))
			data["operation_state"] = opState
			data["node_ref"] = f.nodeRef
			data["workload_ref"] = f.workloadRef
			data["use_case"] = f.useCase
			data["target_digest"] = f.targetIndex
			data["prior_digest"] = "sha256:" + strings.Repeat("5", 64)
			data["applied_spec_hash"] = "sha256:" + strings.Repeat("6", 64)
			data["apply_receipt_hash"] = "sha256:" + strings.Repeat("7", 64)
			data["version"] = version
			data["runtime"] = map[string]any{
				"container_id":             f.containerID,
				"image_config_digest":      "sha256:" + strings.Repeat("8", 64),
				"started_at":               observedAt.Add(-10 * time.Second).Format(time.RFC3339Nano),
				"platform_manifest_digest": platformDigest,
				"os":                       "linux",
				"architecture":             "amd64",
				"health":                   "healthy",
			}
		}
		rawEnv, err := json.Marshal(map[string]any{"data": data})
		if err != nil {
			t.Fatal(err)
		}
		tx2, err := tenantcontext.Begin(sysCtx, appPool, nil, f.tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx2.Rollback() }()
		if err := controlplane.RecordReleaseReadTx(sysCtx, tx2, f.tenantID, f.workerID, f.serverID, 1, cmd,
			guardbinding.ResultReport{Revision: rev, Digest: strings.Repeat("e", 64)},
			&agentpb.StackKitResult{Success: true, CommandResultJson: rawEnv}); err != nil {
			t.Fatalf("RecordReleaseReadTx(%s, %s): %v", f.claimID, kind, err)
		}
		if err := tx2.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	claimState := func(tenantID, claimID string) (status, enqueuedFor string) {
		t.Helper()
		var nf sql.NullString
		if err := sysPool.QueryRowContext(ctx, `SELECT status, notice_enqueued_for FROM app_update_policy_claims WHERE tenant_id=$1 AND id=$2`, tenantID, claimID).Scan(&status, &nf); err != nil {
			t.Fatal(err)
		}
		return status, nf.String
	}

	outboxRow := func(key string) (status, lastErr string, attempts int, found bool) {
		t.Helper()
		var le sql.NullString
		err := sysPool.QueryRowContext(ctx, `SELECT status, last_error, attempts FROM techstack_notification_outbox WHERE idempotency_key=$1`, key).Scan(&status, &le, &attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", 0, false
		}
		if err != nil {
			t.Fatal(err)
		}
		return status, le.String, attempts, true
	}

	// sweepObservedPass runs RunAutomaticUpdateNotices until a lexicographically-last
	// sentinel claim ("zzz-sentinel-...") completes its observedRelease pass, proving
	// every earlier "claim-..." row was scanned in full without fixed sleep budgets.
	sweepObservedPass := func(tag string) {
		t.Helper()
		sentinelTenant := "obs-sentinel-" + roleSuffix
		sentinelOwner := "auth0|obs-sentinel-" + roleSuffix
		sent := seedHeldClaim("zzz-sentinel-"+tag, sentinelTenant, sentinelOwner)
		sweepUntil(sysCtx, "sentinel initial "+tag, func() bool {
			_, nf := claimState(sent.tenantID, sent.claimID)
			return nf == "outcome_unknown"
		})
		recordObservation(sent, "target_running", "checkpointed", sent.targetVersion, sent.targetPlatform, "", 1)
		sweepUntil(sysCtx, "sentinel observed "+tag, func() bool {
			_, nf := claimState(sent.tenantID, sent.claimID)
			return nf == "outcome_unknown:observed"
		})
		// Retire sentinel outbox rows so they don't pollute subsequent drains.
		_, _ = adminDB.ExecContext(ctx, `DELETE FROM techstack_notification_outbox WHERE idempotency_key LIKE $1`, "homelab:application-update:"+sent.claimID+":%")
		_, _ = adminDB.ExecContext(ctx, `DELETE FROM app_update_policy_claims WHERE id=$1`, sent.claimID)
	}

	// 1. Hosted webOrigin + WithSystemDatabase + target_running observation.
	// Also verifies original alerts remain intact, hold stays outcome_unknown, and output is privacy-safe.
	tenantA := "obs-tenant-a-" + roleSuffix
	ownerA := "auth0|obs-owner-a-" + roleSuffix
	fTarget := seedHeldClaim("target", tenantA, ownerA)

	// Step 1a: Initial sweep queues and delivers the original unresolved alert on both channels.
	sweepUntil(sysCtx, "fTarget initial alert", func() bool {
		_, nf := claimState(fTarget.tenantID, fTarget.claimID)
		return nf == "outcome_unknown"
	})
	drainUntil(sysCtx, "fTarget original alerts delivered", func() bool {
		st1, _, _, ok1 := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:in_app", fTarget.claimID))
		st2, _, _, ok2 := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:push", fTarget.claimID))
		return ok1 && ok2 && st1 == "delivered" && st2 == "delivered"
	})
	if st, nf := claimState(fTarget.tenantID, fTarget.claimID); st != "outcome_unknown" || nf != "outcome_unknown" {
		t.Fatalf("after initial alert: status=%q notice_enqueued_for=%q", st, nf)
	}

	// Step 1b: Guard observes target_running; concurrent sweeps + Outbox.Run deliver once per channel.
	recordObservation(fTarget, "target_running", "checkpointed", fTarget.targetVersion, fTarget.targetPlatform, "", 1)
	concCtx, concCancel := context.WithTimeout(sysCtx, 5*time.Second)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outbox.RunAutomaticUpdateNotices(concCtx)
		}()
	}
	waitTicker := time.NewTicker(10 * time.Millisecond)
	for {
		_, nf := claimState(fTarget.tenantID, fTarget.claimID)
		if nf == "outcome_unknown:observed" {
			break
		}
		select {
		case <-concCtx.Done():
			waitTicker.Stop()
			wg.Wait()
			t.Fatal("timed out waiting for concurrent observed_target enqueue")
		case <-waitTicker.C:
		}
	}
	waitTicker.Stop()
	concCancel()
	wg.Wait()

	drainUntil(sysCtx, "fTarget observed_target delivered", func() bool {
		st1, _, _, ok1 := outboxRow(fmt.Sprintf("homelab:application-update:%s:observed_target:in_app", fTarget.claimID))
		st2, _, _, ok2 := outboxRow(fmt.Sprintf("homelab:application-update:%s:observed_target:push", fTarget.claimID))
		return ok1 && ok2 && st1 == "delivered" && st2 == "delivered"
	})
	// A follow-up sweep + sentinel drain after delivery must be an idempotent no-op.
	sweepObservedPass("target-dedup")
	drainSentinel(sysCtx, "target-dedup")

	if st, nf := claimState(fTarget.tenantID, fTarget.claimID); st != "outcome_unknown" || nf != "outcome_unknown:observed" {
		t.Fatalf("after observed_target: status=%q notice_enqueued_for=%q (hold must stay outcome_unknown)", st, nf)
	}
	wantHostedLink := hostedOrigin + "/services?service=" + url.QueryEscape(fTarget.serviceID)
	for _, ch := range []string{"in_app", "push"} {
		key := fmt.Sprintf("homelab:application-update:%s:observed_target:%s", fTarget.claimID, ch)
		delivered := client.forKey(key)
		if len(delivered) != 1 {
			t.Fatalf("observed_target %s dispatch count = %d, want 1", ch, len(delivered))
		}
		ev := delivered[0]
		if ev.Topic != "application.update" || ev.SourceApp != "homelab" || ev.EventKey != "application.update.observed_target" ||
			ev.Priority != "normal" || ev.Auth0UserID != ownerA || ev.TenantID != tenantA ||
			ev.SubjectRef != "service:"+fTarget.serviceID || ev.GroupKey != "homelab:application-update:check:"+fTarget.claimID ||
			ev.DeepLink != wantHostedLink || ev.Payload["link_url"] != wantHostedLink ||
			ev.Payload["observed_version"] != fTarget.targetVersion || ev.Payload["service_id"] != fTarget.serviceID ||
			ev.Payload["job_id"] != fTarget.claimID || ev.Payload["use_case"] != fTarget.useCase {
			t.Fatalf("observed_target %s event mismatch: %+v", ch, ev)
		}
		if obsAt, _ := ev.Payload["observed_at"].(string); obsAt == "" {
			t.Fatalf("observed_target %s missing observed_at", ch)
		} else if _, err := time.Parse(time.RFC3339Nano, obsAt); err != nil {
			t.Fatalf("observed_target %s invalid observed_at %q: %v", ch, obsAt, err)
		}
		body, _ := ev.Payload["body"].(string)
		if !strings.Contains(body, "Guard saw vaultwarden 1.37.5 (the requested version) running.") ||
			!strings.Contains(body, "The update result is still unknown. Open Services to review the application.") ||
			strings.Contains(strings.ToLower(body), "completed") || strings.Contains(strings.ToLower(body), "rolled back") {
			t.Fatalf("observed_target %s body = %q", ch, body)
		}
		// Privacy-safe check: no host identity, capability digests, container IDs, raw digests or paths leak.
		rawPayload, _ := json.Marshal(ev.Payload)
		for _, secret := range []string{fTarget.thumbprint, fTarget.capSHA256, fTarget.capID, fTarget.containerID, fTarget.nodeRef, fTarget.workDir, fTarget.targetPlatform, fTarget.targetIndex} {
			if strings.Contains(string(rawPayload), secret) {
				t.Fatalf("observed_target %s leaked private field %q in %s", ch, secret, string(rawPayload))
			}
		}
		// Original alert row must still be retained intact.
		origKey := fmt.Sprintf("homelab:application-update:%s:unresolved:%s", fTarget.claimID, ch)
		if st, _, _, ok := outboxRow(origKey); !ok || st != "delivered" {
			t.Fatalf("original alert %s was altered: status=%q found=%v", origKey, st, ok)
		}
	}

	// 2. prior_running observation reports previous version without claiming rollback and preserves hold.
	fPrior := seedHeldClaim("prior", tenantA, ownerA)
	sweepUntil(sysCtx, "fPrior initial", func() bool {
		_, nf := claimState(fPrior.tenantID, fPrior.claimID)
		return nf == "outcome_unknown"
	})
	drainUntil(sysCtx, "fPrior original alerts", func() bool {
		st1, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:in_app", fPrior.claimID))
		st2, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:push", fPrior.claimID))
		return st1 == "delivered" && st2 == "delivered"
	})
	recordObservation(fPrior, "prior_running", "rolled-back", fPrior.oldVersion, fPrior.oldPlatform, "", 1)
	sweepUntil(sysCtx, "fPrior observed", func() bool {
		_, nf := claimState(fPrior.tenantID, fPrior.claimID)
		return nf == "outcome_unknown:observed"
	})
	drainUntil(sysCtx, "fPrior observed delivered", func() bool {
		st1, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:observed_prior:in_app", fPrior.claimID))
		st2, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:observed_prior:push", fPrior.claimID))
		return st1 == "delivered" && st2 == "delivered"
	})
	if st, nf := claimState(fPrior.tenantID, fPrior.claimID); st != "outcome_unknown" || nf != "outcome_unknown:observed" {
		t.Fatalf("after observed_prior: status=%q notice_enqueued_for=%q", st, nf)
	}
	for _, ch := range []string{"in_app", "push"} {
		key := fmt.Sprintf("homelab:application-update:%s:observed_prior:%s", fPrior.claimID, ch)
		delivered := client.forKey(key)
		if len(delivered) != 1 {
			t.Fatalf("observed_prior %s count = %d, want 1", ch, len(delivered))
		}
		body, _ := delivered[0].Payload["body"].(string)
		if delivered[0].Payload["observed_version"] != fPrior.oldVersion ||
			!strings.Contains(body, "Guard saw vaultwarden 1.37.2 (the previous version) running.") ||
			!strings.Contains(body, "The update result is still unknown.") ||
			strings.Contains(strings.ToLower(body), "rollback") {
			t.Fatalf("observed_prior %s payload=%+v", ch, delivered[0].Payload)
		}
	}

	// 3. Intermediate unresolved reads (1 & 2) produce zero noise; 3rd unresolved delivers observed_unresolved.
	fUnres := seedHeldClaim("unres", tenantA, ownerA)
	sweepUntil(sysCtx, "fUnres initial", func() bool {
		_, nf := claimState(fUnres.tenantID, fUnres.claimID)
		return nf == "outcome_unknown"
	})
	drainUntil(sysCtx, "fUnres original alerts", func() bool {
		st1, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:in_app", fUnres.claimID))
		st2, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:push", fUnres.claimID))
		return st1 == "delivered" && st2 == "delivered"
	})
	backdatePriorObservations := func(f heldFixture) {
		tx, err := tenantcontext.Begin(sysCtx, appPool, nil, f.tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		pastIssued := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339Nano)
		pastExpires := time.Now().UTC().Add(-4 * time.Minute).Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, `
			UPDATE jobs SET payload_json = jsonb_set(
				payload_json,
				'{automatic_update_dispatch,observations}',
				(SELECT jsonb_agg(elem || jsonb_build_object('issued_at', $3::text, 'expires_at', $4::text))
				 FROM jsonb_array_elements(payload_json#>'{automatic_update_dispatch,observations}') elem)
			) WHERE tenant_id=$1 AND id=$2`, f.tenantID, f.claimID, pastIssued, pastExpires); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for attempt := int64(1); attempt <= 2; attempt++ {
		recordObservation(fUnres, "unresolved", "", "", "", "container_starting", attempt)
		sweepObservedPass(fmt.Sprintf("unres-%d", attempt))
		if _, nf := claimState(fUnres.tenantID, fUnres.claimID); nf != "outcome_unknown" {
			t.Fatalf("intermediate unresolved attempt %d advanced notice_enqueued_for=%q", attempt, nf)
		}
		if _, _, _, found := outboxRow(fmt.Sprintf("homelab:application-update:%s:observed_unresolved:in_app", fUnres.claimID)); found {
			t.Fatalf("intermediate unresolved attempt %d enqueued premature follow-up", attempt)
		}
		backdatePriorObservations(fUnres)
	}
	recordObservation(fUnres, "unresolved", "", "", "", "container_missing", 3)
	sweepUntil(sysCtx, "fUnres 3rd attempt observed", func() bool {
		_, nf := claimState(fUnres.tenantID, fUnres.claimID)
		return nf == "outcome_unknown:observed"
	})
	drainUntil(sysCtx, "fUnres observed_unresolved delivered", func() bool {
		st1, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:observed_unresolved:in_app", fUnres.claimID))
		st2, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:observed_unresolved:push", fUnres.claimID))
		return st1 == "delivered" && st2 == "delivered"
	})
	if st, nf := claimState(fUnres.tenantID, fUnres.claimID); st != "outcome_unknown" || nf != "outcome_unknown:observed" {
		t.Fatalf("after 3rd unresolved read: status=%q notice_enqueued_for=%q", st, nf)
	}
	for _, ch := range []string{"in_app", "push"} {
		key := fmt.Sprintf("homelab:application-update:%s:observed_unresolved:%s", fUnres.claimID, ch)
		delivered := client.forKey(key)
		if len(delivered) != 1 {
			t.Fatalf("observed_unresolved %s count = %d, want 1", ch, len(delivered))
		}
		if _, hasVersion := delivered[0].Payload["observed_version"]; hasVersion {
			t.Fatalf("observed_unresolved %s must not carry observed_version: %+v", ch, delivered[0].Payload)
		}
		body, _ := delivered[0].Payload["body"].(string)
		if !strings.Contains(body, "Guard could not confirm which version of vaultwarden was running.") ||
			!strings.Contains(body, "The update result is still unknown.") {
			t.Fatalf("observed_unresolved %s body = %q", ch, body)
		}
	}

	// 4. Delayed original alert ordering, transient 503 retry, and terminal per-channel failure suppression.
	fDelay := seedHeldClaim("delay", tenantA, ownerA)
	origInApp := fmt.Sprintf("homelab:application-update:%s:unresolved:in_app", fDelay.claimID)
	origPush := fmt.Sprintf("homelab:application-update:%s:unresolved:push", fDelay.claimID)
	obsInApp := fmt.Sprintf("homelab:application-update:%s:observed_target:in_app", fDelay.claimID)
	obsPush := fmt.Sprintf("homelab:application-update:%s:observed_target:push", fDelay.claimID)

	// Enqueue initial alerts without delivering them yet.
	sweepUntil(sysCtx, "fDelay initial", func() bool {
		_, nf := claimState(fDelay.tenantID, fDelay.claimID)
		return nf == "outcome_unknown"
	})
	// Delay original in_app (retrying in future) and mark original push terminally failed.
	if _, err := sysPool.ExecContext(ctx, `UPDATE techstack_notification_outbox SET status='retrying', next_attempt_at=now() + interval '30 seconds' WHERE idempotency_key=$1`, origInApp); err != nil {
		t.Fatal(err)
	}
	if _, err := sysPool.ExecContext(ctx, `UPDATE techstack_notification_outbox SET status='failed', last_error='terminal push failure' WHERE idempotency_key=$1`, origPush); err != nil {
		t.Fatal(err)
	}
	recordObservation(fDelay, "target_running", "finalized", fDelay.targetVersion, fDelay.targetPlatform, "", 1)
	sweepUntil(sysCtx, "fDelay observed enqueue", func() bool {
		_, nf := claimState(fDelay.tenantID, fDelay.claimID)
		return nf == "outcome_unknown:observed"
	})
	// Push follow-up must be suppressed while in_app follow-up is queued waiting for origInApp.
	if _, _, _, found := outboxRow(obsPush); found {
		t.Fatal("push follow-up must be suppressed when original push alert failed")
	}
	if st, _, attempts, found := outboxRow(obsInApp); !found || st != "pending" || attempts != 0 {
		t.Fatalf("obsInApp before drain = (%q, attempts=%d, found=%v)", st, attempts, found)
	}
	// Draining while origInApp is retrying must reschedule obsInApp without spending attempts or overtaking origInApp.
	drainSentinel(sysCtx, "delay-ordering")
	if got := len(client.forKey(obsInApp)); got != 0 {
		t.Fatalf("obsInApp overtook delayed origInApp: dispatched %d times", got)
	}
	if st, _, attempts, _ := outboxRow(obsInApp); st != "pending" || attempts != 0 {
		t.Fatalf("obsInApp after reschedule = (%q, attempts=%d), want pending with 0 attempts", st, attempts)
	}
	// Deliver origInApp, then inject one transient 503 on obsInApp and confirm retry succeeds with same key.
	var transientInjected bool
	client.setHandler(func(ev productnotifications.ProductEvent) (*productnotifications.DispatchResult, error) {
		if ev.IdempotencyKey == obsInApp && !transientInjected {
			transientInjected = true
			return nil, &productnotifications.DispatchError{StatusCode: 503, Code: "upstream_unavailable", Retryable: true}
		}
		return &productnotifications.DispatchResult{DispatchID: uuid.NewString(), FeedItemID: uuid.NewString(), Status: "delivered"}, nil
	})
	if _, err := sysPool.ExecContext(ctx, `UPDATE techstack_notification_outbox SET next_attempt_at=now() - interval '1 second' WHERE idempotency_key IN ($1, $2)`, origInApp, obsInApp); err != nil {
		t.Fatal(err)
	}
	drainUntil(sysCtx, "obsInApp transient 503 recorded", func() bool {
		st, _, attempts, _ := outboxRow(obsInApp)
		return st == "retrying" && attempts == 1
	})
	if !transientInjected {
		t.Fatal("expected transient 503 to be exercised on obsInApp")
	}
	if _, err := sysPool.ExecContext(ctx, `UPDATE techstack_notification_outbox SET next_attempt_at=now() - interval '1 second' WHERE idempotency_key=$1`, obsInApp); err != nil {
		t.Fatal(err)
	}
	drainUntil(sysCtx, "obsInApp delivered after retry", func() bool {
		st, _, _, _ := outboxRow(obsInApp)
		return st == "delivered"
	})
	client.setHandler(nil)
	if len(client.forKey(obsInApp)) != 1 {
		t.Fatalf("obsInApp final delivered count = %d, want 1", len(client.forKey(obsInApp)))
	}

	// 5. Pre-authority forged RFC3339Nano timestamp, host thumbprint mismatch (sandwiched with positive restore),
	// and real pending-row claim-time tamper proofs (altered link_url, stripped envelope, removed after_delivery_key,
	// NULL tenant_id, and resolved claim status).
	fBad := seedHeldClaim("forged", tenantA, ownerA)
	sweepUntil(sysCtx, "fBad initial", func() bool {
		_, nf := claimState(fBad.tenantID, fBad.claimID)
		return nf == "outcome_unknown"
	})
	drainUntil(sysCtx, "fBad original alerts", func() bool {
		st1, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:in_app", fBad.claimID))
		st2, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:push", fBad.claimID))
		return st1 == "delivered" && st2 == "delivered"
	})
	recordObservation(fBad, "target_running", "checkpointed", fBad.targetVersion, fBad.targetPlatform, "", 1)

	// 5a. Move authority_expires_at AFTER observations[0].issued_at using canonical RFC3339Nano ->
	// reaches first.Before(authorityExpires) directly (not a parse error) and MUST refuse.
	futureAuthExp := time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339Nano)
	if err := func() error {
		tx, err := tenantcontext.Begin(sysCtx, appPool, nil, fBad.tenantID)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `
			UPDATE jobs SET payload_json = jsonb_set(payload_json, '{automatic_update_dispatch,authority_expires_at}', to_jsonb($3::text))
			WHERE tenant_id=$1 AND id=$2`, fBad.tenantID, fBad.claimID, futureAuthExp)
		if err != nil {
			return err
		}
		return tx.Commit()
	}(); err != nil {
		t.Fatal(err)
	}
	sweepObservedPass("forged-pre-authority")
	if _, nf := claimState(fBad.tenantID, fBad.claimID); nf != "outcome_unknown" {
		t.Fatalf("pre-authority forged RFC3339Nano observation was accepted: notice_enqueued_for=%q", nf)
	}

	// 5b. Restore valid RFC3339Nano authority_expires_at, then test host thumbprint mismatch (replacement Guard).
	validAuthExp := time.Now().UTC().Add(-20 * time.Second).Format(time.RFC3339Nano)
	if err := func() error {
		tx, err := tenantcontext.Begin(sysCtx, appPool, nil, fBad.tenantID)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `
			UPDATE jobs SET payload_json = jsonb_set(payload_json, '{automatic_update_dispatch,authority_expires_at}', to_jsonb($3::text))
			WHERE tenant_id=$1 AND id=$2`, fBad.tenantID, fBad.claimID, validAuthExp); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE worker_identities SET key_thumbprint='rotated-other-thumb' WHERE tenant_id=$1 AND worker_id=$2`, fBad.tenantID, fBad.workerID); err != nil {
			return err
		}
		return tx.Commit()
	}(); err != nil {
		t.Fatal(err)
	}
	sweepObservedPass("mismatched-thumbprint")
	if _, nf := claimState(fBad.tenantID, fBad.claimID); nf != "outcome_unknown" {
		t.Fatalf("mismatched host thumbprint observation was accepted: notice_enqueued_for=%q", nf)
	}

	// 5c. Positive sandwich: restoring the valid thumbprint proves the same RFC3339Nano fixture NOW enqueues cleanly!
	if err := func() error {
		tx, err := tenantcontext.Begin(sysCtx, appPool, nil, fBad.tenantID)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `UPDATE worker_identities SET key_thumbprint=$3 WHERE tenant_id=$1 AND worker_id=$2`, fBad.tenantID, fBad.workerID, fBad.thumbprint); err != nil {
			return err
		}
		return tx.Commit()
	}(); err != nil {
		t.Fatal(err)
	}
	sweepUntil(sysCtx, "fBad restored positive enqueue", func() bool {
		_, nf := claimState(fBad.tenantID, fBad.claimID)
		return nf == "outcome_unknown:observed"
	})

	// 5d. Real pending-row tamper proofs at claim time:
	// - Tamper 1 (in_app): alter link_url to an attacker origin -> hits observationChannel full payload_json check.
	// - Tamper 2 (push): strip _activity_envelope entirely -> hits isObservationNotice idempotency-key guard.
	badInApp := fmt.Sprintf("homelab:application-update:%s:observed_target:in_app", fBad.claimID)
	badPush := fmt.Sprintf("homelab:application-update:%s:observed_target:push", fBad.claimID)
	if _, err := sysPool.ExecContext(ctx, `
		UPDATE techstack_notification_outbox
		SET payload_json = jsonb_set(payload_json, '{link_url}', '"https://evil.example/hijack"'::jsonb)
		WHERE idempotency_key=$1`, badInApp); err != nil {
		t.Fatal(err)
	}
	if _, err := sysPool.ExecContext(ctx, `
		UPDATE techstack_notification_outbox
		SET payload_json = payload_json - '_activity_envelope'
		WHERE idempotency_key=$1`, badPush); err != nil {
		t.Fatal(err)
	}
	// - Tamper 3: NULL tenant_id row -> hits empty-tenant guard without poison-pilling queue.
	nullTenantKey := fmt.Sprintf("homelab:application-update:%s:observed_target:in_app", "tampered-"+roleSuffix)
	seededOutboxKeys = append(seededOutboxKeys, nullTenantKey)
	if _, err := sysPool.ExecContext(ctx, `
		INSERT INTO techstack_notification_outbox (idempotency_key, tenant_id, auth0_user_id, topic_slug, payload_json)
		VALUES ($1, NULL, $2, 'application.update', '{"job_id":"fake"}'::jsonb)`, nullTenantKey, ownerA); err != nil {
		t.Fatal(err)
	}
	drainSentinel(sysCtx, "tamper-checks")
	for _, tc := range []struct{ label, key string }{
		{"altered link_url", badInApp},
		{"stripped _activity_envelope", badPush},
		{"NULL tenant_id", nullTenantKey},
	} {
		if st, le, _, _ := outboxRow(tc.key); st != "failed" || !strings.Contains(le, "no longer matches") {
			t.Fatalf("%s (%s) = (%q, %q), want failed", tc.label, tc.key, st, le)
		}
		if len(client.forKey(tc.key)) != 0 {
			t.Fatalf("%s (%s) was dispatched", tc.label, tc.key)
		}
	}

	// - Tamper 4: real pending row with ONLY after_delivery_key deleted from _activity_envelope ->
	//   must still be rejected fail-closed at claim time!
	fNoAfter := seedHeldClaim("noafter", tenantA, ownerA)
	sweepUntil(sysCtx, "fNoAfter initial", func() bool {
		_, nf := claimState(fNoAfter.tenantID, fNoAfter.claimID)
		return nf == "outcome_unknown"
	})
	drainUntil(sysCtx, "fNoAfter original alerts", func() bool {
		st1, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:in_app", fNoAfter.claimID))
		st2, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:push", fNoAfter.claimID))
		return st1 == "delivered" && st2 == "delivered"
	})
	recordObservation(fNoAfter, "target_running", "checkpointed", fNoAfter.targetVersion, fNoAfter.targetPlatform, "", 1)
	sweepUntil(sysCtx, "fNoAfter observed enqueue", func() bool {
		_, nf := claimState(fNoAfter.tenantID, fNoAfter.claimID)
		return nf == "outcome_unknown:observed"
	})
	noAfterInApp := fmt.Sprintf("homelab:application-update:%s:observed_target:in_app", fNoAfter.claimID)
	noAfterPush := fmt.Sprintf("homelab:application-update:%s:observed_target:push", fNoAfter.claimID)
	if _, err := sysPool.ExecContext(ctx, `
		UPDATE techstack_notification_outbox
		SET payload_json = payload_json #- '{_activity_envelope,after_delivery_key}'
		WHERE idempotency_key=$1`, noAfterInApp); err != nil {
		t.Fatal(err)
	}
	drainUntil(sysCtx, "fNoAfter push delivered and tampered in_app failed", func() bool {
		stInApp, _, _, _ := outboxRow(noAfterInApp)
		stPush, _, _, _ := outboxRow(noAfterPush)
		return stInApp == "failed" && stPush == "delivered"
	})
	if len(client.forKey(noAfterInApp)) != 0 {
		t.Fatal("observation with removed after_delivery_key was dispatched")
	}

	// 6. Cross-owner isolation, recipient collision refusal, and ownership change before delivery.
	tenantB := "obs-tenant-b-" + roleSuffix
	ownerB := "auth0|obs-owner-b-" + roleSuffix
	fCross := seedHeldClaim("cross", tenantB, ownerB)
	sweepUntil(sysCtx, "fCross initial", func() bool {
		_, nf := claimState(fCross.tenantID, fCross.claimID)
		return nf == "outcome_unknown"
	})
	drainUntil(sysCtx, "fCross original alerts", func() bool {
		st1, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:in_app", fCross.claimID))
		st2, _, _, _ := outboxRow(fmt.Sprintf("homelab:application-update:%s:unresolved:push", fCross.claimID))
		return st1 == "delivered" && st2 == "delivered"
	})
	recordObservation(fCross, "target_running", "checkpointed", fCross.targetVersion, fCross.targetPlatform, "", 1)

	// Inject a colliding payload for fCross push observation with altered link_url -> MUST block both channels!
	crossObsPush := fmt.Sprintf("homelab:application-update:%s:observed_target:push", fCross.claimID)
	crossObsInApp := fmt.Sprintf("homelab:application-update:%s:observed_target:in_app", fCross.claimID)
	if _, err := sysPool.ExecContext(ctx, `
		INSERT INTO techstack_notification_outbox (idempotency_key, tenant_id, auth0_user_id, topic_slug, payload_json)
		VALUES ($1, $2, $3, 'application.update', '{"_delivery_channel":"push","link_url":"https://evil.example/hijack"}'::jsonb)`,
		crossObsPush, tenantB, ownerB); err != nil {
		t.Fatal(err)
	}
	sweepObservedPass("cross-collision")
	if _, nf := claimState(fCross.tenantID, fCross.claimID); nf != "outcome_unknown" {
		t.Fatalf("colliding observation payload advanced notice_enqueued_for=%q", nf)
	}
	if _, _, _, found := outboxRow(crossObsInApp); found {
		t.Fatal("in_app sibling must be rolled back when push observation key collides")
	}

	// Clean up colliding row, enqueue normally, then change owner BEFORE outbox delivery!
	// Delivery-time recheck MUST withhold the stale notice from ownerB.
	if _, err := adminDB.ExecContext(ctx, `DELETE FROM techstack_notification_outbox WHERE idempotency_key=$1`, crossObsPush); err != nil {
		t.Fatal(err)
	}
	sweepUntil(sysCtx, "fCross clean observed enqueue", func() bool {
		_, nf := claimState(fCross.tenantID, fCross.claimID)
		return nf == "outcome_unknown:observed"
	})
	newOwner := "auth0|obs-owner-new-" + roleSuffix
	if err := func() error {
		tx, err := tenantcontext.Begin(sysCtx, appPool, nil, fCross.tenantID)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `UPDATE stacks SET owner_subject_id=$3 WHERE tenant_id=$1 AND id=$2`, fCross.tenantID, fCross.stackID, newOwner); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE servers SET owner_subject_id=$3 WHERE tenant_id=$1 AND id=$2`, fCross.tenantID, fCross.serverID, newOwner); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workers SET owner_subject_id=$3 WHERE tenant_id=$1 AND id=$2`, fCross.tenantID, fCross.workerID, newOwner); err != nil {
			return err
		}
		return tx.Commit()
	}(); err != nil {
		t.Fatal(err)
	}
	drainUntil(sysCtx, "fCross owner-changed observations withheld", func() bool {
		st1, _, _, _ := outboxRow(crossObsInApp)
		st2, _, _, _ := outboxRow(crossObsPush)
		return st1 == "failed" && st2 == "failed"
	})
	for _, key := range []string{crossObsInApp, crossObsPush} {
		if st, le, _, _ := outboxRow(key); st != "failed" || !strings.Contains(le, "no longer matches") {
			t.Fatalf("owner-changed observation %s = (%q, %q), want failed", key, st, le)
		}
		if len(client.forKey(key)) != 0 {
			t.Fatalf("owner-changed observation %s leaked to former owner", key)
		}
	}

	// Verify strict cross-owner isolation across every recorded dispatch.
	for _, ev := range client.snapshot() {
		if ev.TenantID == tenantA && ev.Auth0UserID != ownerA {
			t.Fatalf("tenantA event dispatched to wrong owner: %+v", ev)
		}
		if ev.TenantID == tenantB && ev.Auth0UserID != ownerB {
			t.Fatalf("tenantB event dispatched to wrong owner: %+v", ev)
		}
	}
}
