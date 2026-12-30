package homeassistant

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/internal/managedstackkit"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"slices"
	"strconv"
	"strings"
	"time"
)

// EnrollmentStore persists only already authenticated, canonically validated
// runtime requests. Pending capture cannot mutate HA or accept credentials.
type EnrollmentStore struct {
	DB                  *sql.DB
	Encryptor           *auth.SecretEncryptor
	VerifyFreshEndpoint func(context.Context, string, string, string, string, string) error
	// Files are the connections of the operator file, as loaded at start.
	Files []OwnerBinding
	// Managed lists the Home Assistants of a tenant that kombify operates.
	Managed func(ctx context.Context, tenant string) ([]ManagedInstallation, error)
	// Now overrides the UTC clock for deterministic tests; defaults to time.Now.
	Now func() time.Time
}

func (s *EnrollmentStore) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// ErrObservedAttachmentDisallowed refuses persisting or resolving a stored
// Home Assistant access token for an observed DB-backed binding. Observed
// reads use the owner-approved narrow local read instead; managed instances
// and explicitly configured operator-file entries remain distinct.
var ErrObservedAttachmentDisallowed = errors.New("observed Home Assistant access uses the owner-approved local read instead of a stored token")

// storedBindingPrefix starts the reference of every stored attachment.
const storedBindingPrefix = "ha-owner-"

// leaseBindingPrefix starts the reference a new installation keeps its records
// under, whatever plan it is bound by.
const leaseBindingPrefix = "ha-lease/"

type PendingOwner struct {
	BindingRef      string `json:"binding_ref"`
	StackID         string `json:"stack_id"`
	Origin          string `json:"origin"`
	ManagementScope string `json:"management_scope"`
	Bound           bool   `json:"bound"`
}
type AttachOwner struct {
	LifecycleGrants           Grants                `json:"lifecycle_grants"`
	DependencyAssessmentRef   string                `json:"dependency_assessment_ref"`
	RecoveryBindingRef        string                `json:"recovery_binding_ref"`
	RecoveryBackupOperationID string                `json:"recovery_backup_operation_id"`
	StackID                   string                `json:"stack_id"`
	BindingRef                string                `json:"binding_ref"`
	URL                       string                `json:"url"`
	Token                     string                `json:"token"`
	LeaseID                   string                `json:"lease_id,omitempty"`
	ConfigureGranted          bool                  `json:"configure_granted"`
	Settings                  BaselineSettings      `json:"settings"`
	ExpectedEffect            *ExpectedEffectConfig `json:"expected_effect,omitempty"`
}

type attachedOwnerSettings struct {
	// Installation answered when an existing/imported instance was attached.
	// Only that active installation may be used later.
	Installation              string                `json:"installation,omitempty"`
	Baseline                  BaselineSettings      `json:"baseline"`
	Grants                    Grants                `json:"grants"`
	DependencyAssessmentRef   string                `json:"dependency_assessment_ref"`
	RecoveryBindingRef        string                `json:"recovery_binding_ref"`
	RecoveryBackupOperationID string                `json:"recovery_backup_operation_id"`
	ExpectedEffect            *ExpectedEffectConfig `json:"expected_effect,omitempty"`
}

func (s *EnrollmentStore) transaction(ctx context.Context, tenant string) (*sql.Tx, error) {
	if s == nil || s.Encryptor == nil {
		return nil, ErrUnauthorized
	}
	return s.tenantTransaction(ctx, tenant)
}

func (s *EnrollmentStore) tenantTransaction(ctx context.Context, tenant string) (*sql.Tx, error) {
	if s == nil || s.DB == nil || tenant == "" {
		return nil, ErrUnauthorized
	}
	// A statement after a lock wait must see what the previous holder committed,
	// whatever isolation the database defaults to.
	tx, err := tenantcontext.Database(ctx, s.DB).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	if err = tenantcontext.ApplyTenant(ctx, tx, tenant); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}
func (s *EnrollmentStore) Resolve(ctx context.Context, input managedstackkit.OperationsRequest, origin, scope string) (*OwnerBinding, error) {
	if input.TenantID == "" || input.StackID == "" || input.RuntimeAgentID == "" {
		return nil, ErrUnauthorized
	}
	if scope != managementScopeManaged {
		return nil, ErrObservedAttachmentDisallowed
	}
	if err := input.Request.Validate(); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(input.TenantID + "\x00" + input.StackID + "\x00" + input.RuntimeAgentID + "\x00" + input.Request.PlanHash + "\x00" + input.Request.RuntimeTargets[0].InstanceRef))
	ref := storedBindingPrefix + hex.EncodeToString(sum[:])
	raw, err := json.Marshal(input.Request)
	if err != nil {
		return nil, err
	}
	tx, err := s.transaction(ctx, input.TenantID)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO home_assistant_owner_bindings(tenant_id,binding_ref,stack_id,runtime_agent_id,plan_hash,origin,management_scope,request_json)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8::jsonb WHERE EXISTS(SELECT 1 FROM stacks WHERE tenant_id=$1 AND id=$3) AND EXISTS(SELECT 1 FROM workers WHERE tenant_id=$1 AND id=$4 AND approved AND lower(btrim(status)) NOT IN ('rejected','revoked')) AND EXISTS(SELECT 1 FROM nodes WHERE tenant_id=$1 AND stack_id=$3 AND worker_id=$4) ON CONFLICT DO NOTHING`, input.TenantID, ref, input.StackID, input.RuntimeAgentID, input.Request.PlanHash, origin, scope, raw)
	if err != nil {
		return nil, err
	}
	var storedRaw, settingsRaw []byte
	var endpoint, encrypted, leaseID sql.NullString
	var configure bool
	var owner string
	err = tx.QueryRowContext(ctx, `SELECT b.request_json,b.settings_json,b.endpoint,b.token_enc,b.configure_granted,b.lease_id,s.owner_subject_id FROM home_assistant_owner_bindings b JOIN stacks s ON s.tenant_id=b.tenant_id AND s.id=b.stack_id AND s.deleted_at IS NULL WHERE b.tenant_id=$1 AND b.binding_ref=$2 AND b.origin=$3 AND b.management_scope=$4 AND EXISTS(SELECT 1 FROM workers w WHERE w.tenant_id=b.tenant_id AND w.id=b.runtime_agent_id AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked')) AND EXISTS(SELECT 1 FROM nodes n WHERE n.tenant_id=b.tenant_id AND n.stack_id=b.stack_id AND n.worker_id=b.runtime_agent_id)`, input.TenantID, ref, origin, scope).Scan(&storedRaw, &settingsRaw, &endpoint, &encrypted, &configure, &leaseID, &owner)
	if err != nil {
		return nil, err
	}
	var retained managedstackkit.OperationsRequest
	retained.TenantID = input.TenantID
	retained.StackID = input.StackID
	retained.RuntimeAgentID = input.RuntimeAgentID
	if json.Unmarshal(storedRaw, &retained.Request) != nil || retained.Request.RequestDigest != input.Request.RequestDigest {
		return nil, ErrUnauthorized
	}
	var settings attachedOwnerSettings
	var activeInstallation string
	var reqScope inventoryInstallationScope
	if encrypted.Valid {
		if json.Unmarshal(settingsRaw, &settings) != nil {
			return nil, ErrUnauthorized
		}
		if origin != instanceOriginNew {
			if !installationID.MatchString(settings.Installation) {
				return nil, ErrInstallationUnproven
			}
			reqScope = requestInventoryScope(input.TenantID, owner, input.StackID, input.RuntimeAgentID, storedRaw)
			reqScope.InstallationIdentity = settings.Installation
			activeInstallation, err = activeInventoryInstallationTx(ctx, tx, reqScope)
			if err != nil {
				return nil, err
			}
			if activeInstallation, err = requireKnownInstallation(activeInstallation, settings.Installation); err != nil {
				return nil, err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if !encrypted.Valid {
		return nil, errors.New("home Assistant owner enrollment awaits explicit authenticated instance attachment")
	}
	if origin == "new" {
		if !leaseID.Valid || s.VerifyFreshEndpoint == nil {
			return nil, ErrUnauthorized
		}
		if err = s.VerifyFreshEndpoint(ctx, input.TenantID, owner, input.StackID, leaseID.String, endpoint.String); err != nil {
			return nil, err
		}
	}
	token, err := s.Encryptor.Decrypt(encrypted.String)
	if err != nil {
		return nil, err
	}
	core, err := NewLocalClient(ctx, endpoint.String, token)
	if err != nil {
		return nil, err
	}
	if origin != instanceOriginNew {
		if _, err = core.proveInstallation(ctx, settings.Installation, activeInstallation); err != nil {
			core.Close()
			return nil, err
		}
	}
	custodyRef := ref
	if origin == "new" {
		if !leaseID.Valid || leaseID.String == "" {
			core.Close()
			return nil, ErrUnauthorized
		}
		custodyRef = leaseBindingPrefix + leaseID.String
	}
	// Plan generations change sealed targets, never the instance's configuration
	// ownership journal. Rebinding must retain intervening user customizations.
	instance := &InstanceBinding{Entry: []string{input.TenantID, input.StackID, custodyRef}, BindingRef: custodyRef, Origin: origin, ManagementScope: scope, Core: core, Settings: settings.Baseline, ConfigureGranted: configure, Custody: &Journal{DB: s.DB, Encryptor: s.Encryptor, TenantID: input.TenantID}, DependencyAssessmentRef: settings.DependencyAssessmentRef, RecoveryBackupOperationID: settings.RecoveryBackupOperationID}
	if settings.ExpectedEffect != nil {
		effect, err := settings.ExpectedEffect.ExpectedEffect()
		if err != nil {
			core.Close()
			return nil, ErrUnauthorized
		}
		instance.ExpectedEffect = effect
	}
	if scope == "managed" {
		instance.Supervisor, err = NewSupervisorViaCore(ctx, endpoint.String, token, settings.Grants)
		if err != nil {
			core.Close()
			return nil, err
		}
		if settings.Grants.Backup || settings.Grants.Restore || settings.Grants.Update {
			instance.Archives, err = stackArchive(s.DB, s.Encryptor, input.TenantID, input.StackID)
			if err != nil {
				instance.Supervisor.Close()
				core.Close()
				return nil, err
			}
		}
	}
	binding := &OwnerBinding{RecoveryBindingRef: settings.RecoveryBindingRef, TenantID: input.TenantID, StackID: input.StackID, RuntimeAgentID: input.RuntimeAgentID, Target: input.Request.RuntimeTargets[0], Health: input.Request.HealthTargets, Instance: instance}
	if instance.requiresObservedInstallation() {
		pinned := settings.Installation
		instance.verifyInstallationFn = func(ctx context.Context) (string, error) {
			return verifyScopedBindingInstallation(ctx, s.DB, binding, reqScope, pinned)
		}
	}
	return binding, nil
}

// Owned loads the retained request; the lifecycle caller cannot supply a target.
func (s *EnrollmentStore) Owned(ctx context.Context, tenant, owner, ref, stack string) (*OwnerBinding, error) {
	tx, err := s.transaction(ctx, tenant)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var input managedstackkit.OperationsRequest
	input.TenantID = tenant
	var raw []byte
	var origin, scope string
	err = tx.QueryRowContext(ctx, `SELECT b.stack_id,b.runtime_agent_id,b.request_json,b.origin,b.management_scope FROM home_assistant_owner_bindings b JOIN stacks s ON s.tenant_id=b.tenant_id AND s.id=b.stack_id AND s.deleted_at IS NULL WHERE b.tenant_id=$1 AND b.binding_ref=$2 AND b.management_scope='managed' AND s.owner_subject_id=$3 AND EXISTS(SELECT 1 FROM nodes n WHERE n.tenant_id=b.tenant_id AND n.stack_id=b.stack_id AND n.worker_id=b.runtime_agent_id) AND EXISTS(SELECT 1 FROM workers w WHERE w.tenant_id=b.tenant_id AND w.id=b.runtime_agent_id AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked'))`, tenant, ref, owner).Scan(&input.StackID, &input.RuntimeAgentID, &raw, &origin, &scope)
	if err != nil || scope != managementScopeManaged || stack != "" && input.StackID != stack {
		return nil, ErrUnauthorized
	}
	if json.Unmarshal(raw, &input.Request) != nil {
		return nil, ErrUnauthorized
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	binding, err := s.Resolve(ctx, input, origin, scope)
	if err == nil {
		binding.OwnerID = owner
	}
	return binding, err
}

// ErrManagedAttachment refuses to withdraw the access of an instance kombify
// operates: its release returns the management first.
var ErrManagedAttachment = errors.New("a managed Home Assistant attachment is not detached here")

// Detach withdraws the stored read access of one observed attachment: its
// token, address, settings and grants. It never contacts the instance and needs
// neither its server nor its worker, so access can also be withdrawn when they
// are gone. A new read needs the owner's local confirmation. Every other observed
// attachment of the same stack to the same address goes with it: an earlier plan
// generation keeps its own copy of the token. An entry of the operator file is
// disconnected alone, see Admit, and loses its backup approval for good; the
// file stays as it is. Ending that approval is the owner's own decision, so
// without inPerson such an entry is refused before anything changes. It answers
// the references it cleared, none when nothing was attached.
func (s *EnrollmentStore) Detach(ctx context.Context, tenant, owner, stack, ref string, inPerson bool) ([]string, error) {
	tx, err := s.tenantTransaction(ctx, tenant)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = lockStackAttachments(ctx, tx, tenant, stack); err != nil {
		return nil, err
	}
	// Excludes the removal of the stack, which clears the same rows.
	if err = controlplane.LockStackJobsTx(ctx, tx, tenant, stack); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.binding_ref,b.management_scope,COALESCE(b.endpoint,''),b.token_enc IS NOT NULL FROM home_assistant_owner_bindings b JOIN stacks s ON s.tenant_id=b.tenant_id AND s.id=b.stack_id WHERE b.tenant_id=$1 AND b.stack_id=$2 AND s.owner_subject_id=$3 ORDER BY b.binding_ref`, tenant, stack, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type attachment struct {
		ref, scope, endpoint string
		stored               bool
	}
	var all []attachment
	named := -1
	for rows.Next() {
		var item attachment
		if err = rows.Scan(&item.ref, &item.scope, &item.endpoint, &item.stored); err != nil {
			return nil, err
		}
		if item.ref == ref {
			named = len(all)
		}
		all = append(all, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	inFile, err := s.namedFile(ctx, tx, tenant, owner, stack, ref)
	if err != nil {
		return nil, err
	}
	if named < 0 && !inFile {
		return nil, ErrUnauthorized
	}
	if named >= 0 && all[named].scope != "observed" {
		return nil, ErrManagedAttachment
	}
	if inFile && !inPerson {
		personal, err := s.carriesBackupApproval(ctx, tx, tenant, stack, ref)
		if err != nil {
			return nil, err
		}
		if personal {
			return nil, ErrPersonalDecision
		}
	}
	cleared := []string{}
	if inFile {
		result, err := tx.ExecContext(ctx, `INSERT INTO home_assistant_operations(tenant_id,operation_key,receipt) VALUES($1,$2,'{"detached":true}'::jsonb) ON CONFLICT(tenant_id,operation_key) DO UPDATE SET receipt=EXCLUDED.receipt,updated_at=now() WHERE home_assistant_operations.receipt IS DISTINCT FROM EXCLUDED.receipt`, tenant, detachmentKey(stack, ref))
		if err != nil {
			return nil, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if changed > 0 {
			cleared = append(cleared, ref)
		}
		if err = endBackupApproval(ctx, tx, tenant, stack, ref); err != nil {
			return nil, err
		}
	}
	if named >= 0 {
		// An attachment still being verified may be to this address. It must not
		// outlive the withdrawal, so finishAttach refuses every one of the stack.
		if _, err = tx.ExecContext(ctx, `UPDATE home_assistant_owner_bindings SET settings_json='{}'::jsonb WHERE tenant_id=$1 AND stack_id=$2 AND management_scope='observed' AND token_enc IS NULL AND settings_json<>'{}'::jsonb`, tenant, stack); err != nil {
			return nil, err
		}
	}
	for _, item := range all {
		if named < 0 || !item.stored || item.scope != "observed" || (item.ref != ref && !SameEndpoint(item.endpoint, all[named].endpoint)) {
			continue
		}
		if _, err = tx.ExecContext(ctx, `UPDATE home_assistant_owner_bindings SET endpoint=NULL,token_enc=NULL,settings_json='{}'::jsonb,configure_granted=false,lease_id=NULL WHERE tenant_id=$1 AND binding_ref=$2`, tenant, item.ref); err != nil {
			return nil, err
		}
		if !slices.Contains(cleared, item.ref) {
			cleared = append(cleared, item.ref)
		}
	}
	return cleared, tx.Commit()
}

// lockStackAttachments serializes attaching and detaching within one stack, so
// both see each other's rows. It is held only while the database is read and
// written, never while an instance is contacted.
func lockStackAttachments(ctx context.Context, tx *sql.Tx, tenant, stack string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, stackAttachmentsKey(tenant, stack))
	return err
}

func stackAttachmentsKey(tenant, stack string) string {
	return "homelab:home-assistant-attachments:" + strconv.Itoa(len(tenant)) + ":" + tenant + ":" + stack
}

// ObservedConnectionTx names the one read-only connection a check of target uses,
// and keeps it from being attached, replaced, detached or cleared with its stack
// until tx ends. The caller already holds other rows, so it never waits here: a
// connection somebody is changing right now cannot be named.
func (s *EnrollmentStore) ObservedConnectionTx(ctx context.Context, tx *sql.Tx, target AdoptedTarget) (string, error) {
	if s == nil || target.TenantID == "" || target.StackID == "" || target.OwnerID == "" || !hasTargetAnchor(target) {
		return "", ErrUnauthorized
	}
	var locked bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, stackAttachmentsKey(target.TenantID, target.StackID)).Scan(&locked); err != nil {
		return "", err
	}
	if !locked {
		return "", ErrUnavailable
	}
	// The removal of a stack clears its rows without the lock above.
	var liveStack int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM stacks WHERE tenant_id=$1 AND id=$2 AND owner_subject_id=$3 AND deleted_at IS NULL FOR SHARE NOWAIT`, target.TenantID, target.StackID, target.OwnerID).Scan(&liveStack); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrUnauthorized
		}
		return "", err
	}
	resolved, candidates, err := s.observedCandidatesTx(ctx, tx, target)
	if err != nil {
		return "", err
	}
	selected, refusal := selectObservedCandidate(candidates, resolved, s.now())
	if refusal != nil {
		return "", ErrUnauthorized
	}
	activeID, err := verifyObservedCandidateInstallationTx(ctx, tx, resolved, selected)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{"operator-file", selected.BindingRef, selected.RuntimeAgentID, selected.InstanceRef, selected.ContainerID, activeID, selected.Endpoint}, "\x00")))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (s *EnrollmentStore) List(ctx context.Context, tenant, owner, stack string) ([]PendingOwner, error) {
	tx, err := s.transaction(ctx, tenant)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT b.binding_ref,b.stack_id,b.origin,b.management_scope,b.token_enc IS NOT NULL FROM home_assistant_owner_bindings b JOIN stacks s ON s.tenant_id=b.tenant_id AND s.id=b.stack_id WHERE b.tenant_id=$1 AND b.stack_id=$2 AND b.management_scope='managed' AND s.owner_subject_id=$3 ORDER BY b.created_at`, tenant, stack, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingOwner{}
	for rows.Next() {
		var p PendingOwner
		if err = rows.Scan(&p.BindingRef, &p.StackID, &p.Origin, &p.ManagementScope, &p.Bound); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Attach stores the access to an instance after checking it there. The instance
// may answer slowly, so no transaction is open meanwhile: beginAttach authorizes
// the person and marks the attempt, finishAttach authorizes again and stores only
// if the mark is still there. A detachment, a removal of the stack or a newer
// attempt in between takes the mark away.
func (s *EnrollmentStore) Attach(ctx context.Context, tenant, owner string, req AttachOwner, resolveWallet func() (string, error)) error {
	if _, err := req.Settings.values(); err != nil {
		return err
	}
	if req.ExpectedEffect != nil {
		if _, err := req.ExpectedEffect.ExpectedEffect(); err != nil {
			return err
		}
	}
	origin, attempt, expectedInstallation, err := s.beginAttach(ctx, tenant, owner, req)
	if err != nil {
		return err
	}
	if req.LifecycleGrants.Backup || req.LifecycleGrants.Restore || req.LifecycleGrants.Update {
		archives, e := stackArchive(s.DB, s.Encryptor, tenant, req.StackID)
		if e != nil {
			return e
		}
		if _, err = archives.Bind(ctx); err != nil {
			return err
		}
	}
	if origin == "new" {
		if err = s.VerifyFreshEndpoint(ctx, tenant, owner, req.StackID, req.LeaseID, req.URL); err != nil {
			return err
		}
	}
	// Resolve a Wallet reference only after checking the pending enrollment,
	// its owner, scope and installation. Never hold a row lock across the call.
	if resolveWallet != nil {
		if req.Token != "" {
			return ErrUnauthorized
		}
		req.Token, err = resolveWallet()
		if err != nil {
			return err
		}
		defer func() { req.Token = "" }()
	}
	core, err := NewLocalClient(ctx, req.URL, req.Token)
	if err != nil {
		return err
	}
	defer core.Close()
	observed, err := core.Observe(ctx)
	if err != nil {
		return err
	}
	if err = observed.RequireSupportedVersion(); err != nil {
		return err
	}
	if req.ExpectedEffect != nil {
		inventory, failure := core.Effects(ctx)
		if failure != nil {
			return errors.New("home Assistant could not be read to confirm the expected effect")
		}
		if _, err = req.ExpectedEffect.confirmIn(inventory); err != nil {
			return err
		}
	}
	installation := ""
	if origin == "new" {
		supervisor, e := NewSupervisorViaCore(ctx, req.URL, req.Token, Grants{})
		if e != nil {
			return e
		}
		defer supervisor.Close()
		if _, err = supervisor.Observe(ctx); err != nil {
			return err
		}
		if err = s.VerifyFreshEndpoint(ctx, tenant, owner, req.StackID, req.LeaseID, req.URL); err != nil {
			return err
		}
	} else {
		if installation, err = core.proveInstallation(ctx, expectedInstallation); err != nil {
			return err
		}
	}
	return s.finishAttach(ctx, tenant, owner, req, attempt, core.Endpoint(), installation)
}

func (s *EnrollmentStore) beginAttach(ctx context.Context, tenant, owner string, req AttachOwner) (origin, attempt, expectedInstallation string, err error) {
	tx, err := s.transaction(ctx, tenant)
	if err != nil {
		return "", "", "", err
	}
	defer tx.Rollback()
	origin, _, runtimeAgentID, reqRaw, err := s.lockAttachable(ctx, tx, tenant, owner, req)
	if err != nil {
		return "", "", "", err
	}
	if origin != instanceOriginNew {
		expectedInstallation, err = activeInventoryInstallationTx(ctx, tx, requestInventoryScope(tenant, owner, req.StackID, runtimeAgentID, reqRaw))
		if err != nil {
			return "", "", "", err
		}
	}
	attempt = rand.Text()
	if _, err = tx.ExecContext(ctx, `UPDATE home_assistant_owner_bindings SET settings_json=jsonb_build_object('attach_attempt',$3::text) WHERE tenant_id=$1 AND binding_ref=$2`, tenant, req.BindingRef, attempt); err != nil {
		return "", "", "", err
	}
	return origin, attempt, expectedInstallation, tx.Commit()
}

func (s *EnrollmentStore) finishAttach(ctx context.Context, tenant, owner string, req AttachOwner, attempt, endpoint, installation string) error {
	encrypted, err := s.Encryptor.Encrypt(req.Token)
	if err != nil {
		return err
	}
	settings, err := json.Marshal(attachedOwnerSettings{Installation: installation, Baseline: req.Settings, Grants: req.LifecycleGrants, DependencyAssessmentRef: req.DependencyAssessmentRef, RecoveryBindingRef: req.RecoveryBindingRef, RecoveryBackupOperationID: req.RecoveryBackupOperationID, ExpectedEffect: req.ExpectedEffect})
	if err != nil {
		return err
	}
	tx, err := s.transaction(ctx, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	origin, marked, runtimeAgentID, reqRaw, err := s.lockAttachable(ctx, tx, tenant, owner, req)
	if err != nil {
		return err
	}
	if marked != attempt {
		return errors.New("the attachment was withdrawn or replaced while it was verified")
	}
	if origin != instanceOriginNew {
		currentExpected, err := activeInventoryInstallationTx(ctx, tx, requestInventoryScope(tenant, owner, req.StackID, runtimeAgentID, reqRaw))
		if err != nil {
			return err
		}
		if _, err = requireKnownInstallation(currentExpected, installation); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE home_assistant_owner_bindings SET endpoint=$3,token_enc=$4,settings_json=$5::jsonb,configure_granted=$6,lease_id=NULLIF($7,'') WHERE tenant_id=$1 AND binding_ref=$2 AND management_scope='managed'`, tenant, req.BindingRef, endpoint, encrypted, settings, req.ConfigureGranted, req.LeaseID)
	if err != nil {
		return err
	}
	if changed, err := res.RowsAffected(); err != nil {
		return err
	} else if changed != 1 {
		return ErrObservedAttachmentDisallowed
	}
	return tx.Commit()
}

// lockAttachable locks the pending enrollment and checks everything the database
// knows about the person's right to attach this request. It answers the origin
// and the mark of the running attempt. Only managed enrollments may attach a
// stored Home Assistant access token; observed enrollments fail closed here.
func (s *EnrollmentStore) lockAttachable(ctx context.Context, tx *sql.Tx, tenant, owner string, req AttachOwner) (origin, attempt, runtimeAgentID string, reqRaw []byte, err error) {
	if err = lockStackAttachments(ctx, tx, tenant, req.StackID); err != nil {
		return "", "", "", nil, err
	}
	// Taken before the binding row, as the removal of the stack does.
	if err = controlplane.LockLiveStackTx(ctx, tx, tenant, req.StackID); err != nil {
		return "", "", "", nil, err
	}
	var scope string
	var bound bool
	err = tx.QueryRowContext(ctx, `SELECT b.origin,b.management_scope,b.token_enc IS NOT NULL,COALESCE(b.settings_json->>'attach_attempt',''),b.runtime_agent_id,b.request_json FROM home_assistant_owner_bindings b JOIN stacks s ON s.tenant_id=b.tenant_id AND s.id=b.stack_id WHERE b.tenant_id=$1 AND b.binding_ref=$2 AND b.stack_id=$3 AND s.owner_subject_id=$4 AND EXISTS(SELECT 1 FROM nodes n WHERE n.tenant_id=b.tenant_id AND n.stack_id=b.stack_id AND n.worker_id=b.runtime_agent_id) AND EXISTS(SELECT 1 FROM workers w WHERE w.tenant_id=b.tenant_id AND w.id=b.runtime_agent_id AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked')) FOR UPDATE OF b`, tenant, req.BindingRef, req.StackID, owner).Scan(&origin, &scope, &bound, &attempt, &runtimeAgentID, &reqRaw)
	if err != nil {
		return "", "", "", nil, ErrUnauthorized
	}
	if scope != managementScopeManaged {
		return "", "", "", nil, ErrObservedAttachmentDisallowed
	}
	if bound {
		return "", "", "", nil, errors.New("existing attachment must not be overwritten")
	}
	if (req.LifecycleGrants.Backup || req.LifecycleGrants.Restore || req.LifecycleGrants.Update) && (origin == "existing" || req.DependencyAssessmentRef == "") {
		return "", "", "", nil, ErrUnauthorized
	}
	if origin != "new" {
		if req.ConfigureGranted {
			return "", "", "", nil, ErrUnauthorized
		}
		return origin, attempt, runtimeAgentID, reqRaw, nil
	}
	if s.VerifyFreshEndpoint == nil {
		return "", "", "", nil, errors.New("fresh HAOS endpoint requires native guest identity verification")
	}
	var granted bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM substrate_guest_leases g JOIN techstack_vm_leases l ON l.tenant_id=g.tenant_id AND l.id=g.lease_id WHERE g.tenant_id=$1 AND g.lease_id=$2 AND l.owner_subject_id=$3 AND l.lease_json #>> '{metadata,stack_id}'=$4 AND l.lease_json #>> '{metadata,runtime_offering_id}'='haos')`, tenant, req.LeaseID, owner, req.StackID).Scan(&granted)
	if err != nil {
		return "", "", "", nil, err
	}
	if !granted {
		return "", "", "", nil, ErrUnauthorized
	}
	return origin, attempt, runtimeAgentID, reqRaw, nil
}
