package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/auth/testidentity"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db"
)

const (
	deliverySchemaField    = "schema"
	deliverySourceField    = "source_sha"
	deliveryTenantField    = "tenant_id"
	deliverySchema         = "homelab.database-delivery/v1"
	deliveryApply          = "apply"
	deliveryVerify         = "verify"
	deliveryInspect        = "inspect"
	deliveryOperationField = "operation"
	deliveryRoleField      = "application_role"
	deliveryEnvTrue        = "true"
)

var errDatabaseDeliveryAdmission = errors.New("database delivery requires the owning compiled production publish authority")

var stagingDeliveryHost, stagingDeliveryIdentity = db.StagingDeliveryTarget()

func verifiedDatabaseTransport(u *url.URL) bool {
	q, err := url.ParseQuery(u.RawQuery)
	ca := q.Get("sslrootcert")
	return err == nil && (u.Port() == "" || u.Port() == "5432" || u.Port() == "6432") &&
		len(q["sslmode"]) == 1 && q.Get("sslmode") == "verify-full" && len(q["sslrootcert"]) == 1 &&
		ca != "" && (ca == "system") == strings.HasSuffix(strings.ToLower(u.Hostname()), ".pg.psdb.cloud")
}

// The existing governed staging runner may inspect/forward the exact product
// manifest without pretending to hold production publication authority.
func stagingDeliveryContext() error {
	if !stagingDeliveryRunner() {
		return errDatabaseDeliveryAdmission
	}
	if !stagingDeliverySource() {
		return errDatabaseDeliveryAdmission
	}
	switch os.Getenv("HOMELAB_DATABASE_CONTEXT") {
	case "stage-development":
		if os.Getenv("HOMELAB_DATABASE_PLAN_DIGEST") != "" || os.Getenv("HOMELAB_DATABASE_RELEASE_ID") != "" {
			return errDatabaseDeliveryAdmission
		}
	case "release":
		if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(os.Getenv("HOMELAB_DATABASE_PLAN_DIGEST")) ||
			!regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`).MatchString(os.Getenv("HOMELAB_DATABASE_RELEASE_ID")) {
			return errDatabaseDeliveryAdmission
		}
	default:
		return errDatabaseDeliveryAdmission
	}
	return nil
}

func stagingDeliveryRunner() bool {
	// GitHub's immutable repository ID survives an owner/repository rename and
	// keeps hosted admission out of the public source's private organization map.
	workspace := os.Getenv("GITHUB_REPOSITORY_ID") == "1252283457" &&
		os.Getenv("GITHUB_WORKFLOW_REF") == os.Getenv("GITHUB_REPOSITORY")+"/.github/workflows/privileged-managed-pg.yml@refs/heads/main"
	inlineExpand := os.Getenv("GITHUB_REPOSITORY_ID") == "1129956899" && os.Getenv("GITHUB_REPOSITORY") == "kombifyio/Homelab" &&
		os.Getenv("GITHUB_WORKFLOW_REF") == "kombifyio/Homelab/.github/workflows/early-access-merge.yml@refs/heads/main" &&
		os.Getenv("GITHUB_SHA") == buildRevision && os.Getenv("HOMELAB_DATABASE_CONTEXT") == "stage-development"
	return stagingDeliveryHost != "" && stagingDeliveryIdentity != "" && os.Getenv("GITHUB_ACTIONS") == deliveryEnvTrue && (workspace || inlineExpand) &&
		os.Getenv("GITHUB_REF") == "refs/heads/main" && os.Getenv("GITHUB_RUN_ATTEMPT") == "1"
}

func stagingDeliverySource() bool {
	return regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`).MatchString(os.Getenv("GITHUB_REPOSITORY")) &&
		regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(buildRevision) && os.Getenv("HOMELAB_DATABASE_SOURCE_SHA") == buildRevision &&
		os.Getenv("HOMELAB_DATABASE_MANIFEST_SHA256") == db.DeliveryForwardManifestDigest() &&
		os.Getenv(db.EnvExpectedDatabaseIdentity) == stagingDeliveryIdentity
}

func stagingDeliveryBinding(dsn, role string) error {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil || u.User.Username() != role || u.Hostname() != stagingDeliveryHost ||
		!verifiedDatabaseTransport(u) || u.Path != "/kombify_runtime" || u.Fragment != "" ||
		(u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return errDatabaseDeliveryAdmission
	}
	if password, ok := u.User.Password(); !ok || password == "" {
		return errDatabaseDeliveryAdmission
	}
	return checkStagingDeliveryQuery(u.Query())
}

func checkStagingDeliveryQuery(query url.Values) error {
	for name, values := range query {
		if len(values) != 1 || values[0] == "" {
			return errDatabaseDeliveryAdmission
		}
		switch name {
		case "sslmode", "sslrootcert", "application_name", "connect_timeout", "channel_binding":
		default:
			return errDatabaseDeliveryAdmission
		}
	}
	return nil
}

func runDatabaseDelivery(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errDatabaseDeliveryAdmission
	}
	operation := args[0]
	if operation == "merge-expand" {
		return runDatabaseMergeExpand(ctx)
	}
	staging := strings.HasPrefix(operation, "staging-")
	if staging {
		if err := stagingDeliveryContext(); err != nil {
			return err
		}
		operation = strings.TrimPrefix(operation, "staging-")
		switch operation {
		case "fixture":
			return prepareStagingPreviewFixture(ctx)
		case "local-tenant":
			return prepareStagingLocalTenant(ctx)
		}
	} else if operation == "contract" {
		return runContractMigrations(ctx)
	}
	switch operation {
	case deliveryInspect, deliveryApply, deliveryVerify:
		delivery := databaseDelivery{operation: operation, staging: staging}
		return delivery.run(ctx)
	default:
		return errDatabaseDeliveryAdmission
	}
}

type databaseDelivery struct {
	operation  string
	staging    bool
	contextKey databaseContextKeyRegistration
	batch      []db.ForwardMigrationArtifact
	evidence   map[string]any
}

func (d *databaseDelivery) run(ctx context.Context) error {
	apply := d.operation == deliveryApply
	if apply {
		var err error
		d.contextKey, err = databaseContextKeyFromMigrationEnv()
		if err != nil {
			return err
		}
	}
	if err := admitDatabaseDelivery(apply, d.staging); err != nil {
		return err
	}
	batch, err := db.DeliveryForwardBatch()
	if err != nil {
		return err
	}
	d.batch = batch
	d.evidence = map[string]any{"manifest_sha256": db.DeliveryForwardManifestDigest(), "phase": "production"}
	if d.staging {
		if err = d.bindStaging(); err != nil {
			return err
		}
		if d.operation == deliveryVerify {
			return d.verifyStaging(ctx)
		}
		if err = stagingDeliveryBinding(os.Getenv(db.EnvMigrationDatabaseURL), "kombify_runtime_user"); err != nil {
			return err
		}
	}
	cfg, err := advancedIssuerBootstrapConfigFromEnv()
	if err != nil {
		return err
	}
	if err = checkDeliveryTargets(cfg, d.staging); err != nil {
		return err
	}
	authority, err := db.OpenContext(ctx, cfg.migration)
	if err != nil {
		return err
	}
	defer func() { _ = authority.Close() }()
	if err := db.VerifyExpectedDatabaseIdentity(ctx, authority.DB); err != nil {
		return err
	}
	return d.execute(ctx, authority, cfg)
}

func admitDatabaseDelivery(apply, staging bool) error {
	if os.Getenv(db.EnvAllowDBGenesis) != "false" || config.RejectRetiredReleaseChannel() != nil {
		return errDatabaseDeliveryAdmission
	}
	// Production applies its own expand migrations inside its own Delivery.
	// A staging run is no antecedent (D-2026-10-27-06, platform-c1ez5):
	// merge-time expand-only lint and the old-binary-on-new-schema check
	// carry the safety, and the schema floor admits any newer ledger.
	if apply && !staging {
		if err := admitProductionApply(); err != nil {
			return err
		}
	} else if (apply && os.Getenv(db.EnvDatabaseMigrationMode) != deliveryApply) || (!apply && os.Getenv(db.EnvDatabaseMigrationMode) != deliveryVerify) {
		return errDatabaseDeliveryAdmission
	}
	pin, pinned, err := db.ExpectedDatabaseIdentityFromEnv()
	if err != nil || !pinned || pin.SystemIdentifier == "" {
		return errDatabaseDeliveryAdmission
	}
	return nil
}

func admitProductionApply() error {
	if os.Getenv(db.EnvDatabaseMigrationMode) != deliveryApply || os.Getenv("DELIVERY_OPERATION") != "publish" ||
		os.Getenv("DELIVERY_ARTIFACT") != "database-schema" || os.Getenv("SOURCE_REPOSITORY") != "kombify-StackKits" ||
		os.Getenv("SOURCE_SHA") != buildRevision || !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(buildRevision) ||
		!regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(os.Getenv("DELIVERY_PLAN_DIGEST")) ||
		os.Getenv("DELIVERY_DATABASE_ADMITTED") != deliveryEnvTrue {
		return errDatabaseDeliveryAdmission
	}
	return nil
}

func (d *databaseDelivery) bindStaging() error {
	evidence := d.evidence
	evidence["phase"] = "staging"
	evidence["context"] = os.Getenv("HOMELAB_DATABASE_CONTEXT")
	evidence["plan_digest"] = os.Getenv("HOMELAB_DATABASE_PLAN_DIGEST")
	evidence["release_id"] = os.Getenv("HOMELAB_DATABASE_RELEASE_ID")
	for name, role := range map[string]string{"DATABASE_URL": db.HostedApplicationRole, "HOMELAB_ADVANCED_ISSUER_DATABASE_URL": "techstack_advanced_issuer"} {
		if err := stagingDeliveryBinding(os.Getenv(name), role); err != nil {
			return err
		}
	}
	return nil
}

func (d *databaseDelivery) verifyStaging(ctx context.Context) error {
	batch, evidence := d.batch, d.evidence
	if os.Getenv(db.EnvMigrationDatabaseURL) != "" {
		return errDatabaseDeliveryAdmission
	}
	appConfig, err := db.ConfigFromEnv()
	if err != nil {
		return err
	}
	application, err := db.OpenContext(ctx, appConfig)
	if err != nil {
		return err
	}
	state, err := application.InspectForwardBatch(ctx, batch)
	_ = application.Close()
	if err != nil {
		return err
	}
	evidence[deliverySchemaField] = deliverySchema
	evidence[deliveryOperationField] = deliveryVerify
	evidence["migrations"] = batch
	evidence["database_effects"] = false
	evidence["issuer_preserved"] = true
	evidence["forward"] = state
	return verifyAdvancedIssuerRuntimeWithEvidence(ctx, evidence)
}

func checkDeliveryTargets(cfg advancedIssuerBootstrapConfig, staging bool) error {
	host, err := db.DeliveryForwardDatabaseHost()
	if err != nil {
		return err
	}
	if staging {
		host = stagingDeliveryHost
	}
	for _, dsn := range []string{cfg.application.DSN, cfg.migration.DSN, cfg.issuerDSN} {
		uri, err := url.Parse(dsn)
		if err != nil || uri.Hostname() != host || !verifiedDatabaseTransport(uri) {
			return errors.New("database delivery target or transport differs")
		}
	}
	return nil
}

type deliveryPrincipals struct {
	application, backup db.ApplicationPrincipal
}

func (d *databaseDelivery) verifyPosture(ctx context.Context, tx *sql.Tx, roles deliveryPrincipals) error {
	principal, backupPrincipal := roles.application, roles.backup
	if err := verifyDeliveryMigrationPosture(ctx, tx); err != nil {
		return err
	}
	if d.operation == deliveryApply {
		// The exact migration and the capabilities it removes from PUBLIC
		// commit together. No role provisioning, blanket grant or owner login
		// enters the application pool.
		if err := db.InstallApplicationCapabilities(ctx, tx, principal); err != nil {
			return err
		}
		if err := db.InstallApplicationCapabilities(ctx, tx, backupPrincipal); err != nil {
			return err
		}
		// Register only in this governed migration transaction, after the
		// canonical schema exists. Runtime/fixture/verify children never
		// receive issuer custody, and an existing key is never reactivated.
		return registerDatabaseContextKey(ctx, tx, d.contextKey)
	}
	if err := db.VerifyApplicationPrivileges(ctx, tx, principal, true); err != nil {
		return err
	}
	return db.VerifyApplicationPrivileges(ctx, tx, backupPrincipal, true)
}

// Keep the verification transaction open through application checks and the
// final receipt. It rolls back before the caller closes the authority pool.
func (d *databaseDelivery) execute(ctx context.Context, authority *db.DB, cfg advancedIssuerBootstrapConfig) error {
	issuerID, keyID, err := verifyRetainedIssuerBeforePreparation(ctx, authority, cfg)
	if err != nil {
		return err
	}
	owner, err := db.ApplicationAuthorityOwner(ctx, authority.DB)
	if err != nil {
		return err
	}
	principal := db.ApplicationPrincipal{Role: cfg.appRole, AuthorityOwner: owner}
	backupPrincipal := db.ApplicationPrincipal{Role: db.BackupWorkerRole, AuthorityOwner: owner}
	before, err := authority.InspectForwardBatch(ctx, d.batch)
	if err != nil {
		return err
	}
	roles := deliveryPrincipals{application: principal, backup: backupPrincipal}
	verify := func(ctx context.Context, tx *sql.Tx) error {
		return d.verifyPosture(ctx, tx, roles)
	}
	switch d.operation {
	case deliveryApply:
		if err := authority.MigrateForwardBatch(ctx, d.batch, verify); err != nil {
			return err
		}
		if err := authority.VerifyMigrations(ctx); err != nil {
			return err
		}
	case deliveryVerify:
		if err := authority.VerifyMigrations(ctx); err != nil {
			return err
		}
		tx, err := authority.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := verify(ctx, tx); err != nil {
			return err
		}
	}
	if d.operation != deliveryInspect {
		application, err := db.OpenContext(ctx, cfg.application)
		if err != nil {
			return err
		}
		defer func() { _ = application.Close() }()
		if err := verifyDeliveryApplication(ctx, application, principal); err != nil {
			return err
		}
	}
	return d.finish(ctx, authority, cfg, issuerID, keyID, before)
}

func verifyDeliveryApplication(ctx context.Context, application *db.DB, principal db.ApplicationPrincipal) error {
	if err := db.VerifyExpectedDatabaseIdentity(ctx, application.DB); err != nil {
		return err
	}
	if err := db.VerifyRuntimeRolePosture(ctx, application.DB, db.RuntimeRoleHosted); err != nil {
		return err
	}
	return db.VerifyApplicationPrivileges(ctx, application.DB, principal, true)
}

func (d *databaseDelivery) finish(ctx context.Context, authority *db.DB, cfg advancedIssuerBootstrapConfig, issuerID, keyID string, before db.ForwardBatchState) error {
	batch, evidence := d.batch, d.evidence
	apply := d.operation == deliveryApply
	observedIssuer, observedKey, err := verifyRetainedIssuerBeforePreparation(ctx, authority, cfg)
	if err != nil {
		return err
	}
	// Migration 199 moves the label of the same key from techstack[.<uuid>] to
	// homelab[.<uuid>] inside this very apply; that one transition is the
	// migration's outcome, not a changed issuer.
	if observedKey != keyID || (observedIssuer != issuerID && observedIssuer != forwardIssuerLabel(issuerID)) {
		return errors.New("database delivery retained issuer changed")
	}
	state, err := authority.InspectForwardBatch(ctx, batch)
	if err != nil {
		return err
	}
	evidence["forward"] = state
	if d.staging && d.operation == deliveryInspect && os.Getenv("HOMELAB_DATABASE_CONTEXT") == "stage-development" {
		posture, postureErr := authority.InspectStageForwardPosture(ctx, batch, state)
		if postureErr != nil {
			return postureErr
		}
		evidence["forward_posture"] = posture
	}
	if apply {
		d.recordApply(before)
	}
	receipt := map[string]any{
		deliverySchemaField: deliverySchema, deliveryOperationField: d.operation, deliverySourceField: buildRevision,
		"migrations": batch, "database_effects": apply, "status": "acknowledged", "plan_digest": os.Getenv("DELIVERY_PLAN_DIGEST"),
		"database_identity": os.Getenv(db.EnvExpectedDatabaseIdentity), "issuer_id": issuerID, "key_id": keyID,
		"issuer_preserved": true, "wrapping_verified": true, "role_or_provider_mutations": false,
	}
	for name, value := range evidence {
		receipt[name] = value
	}
	return json.NewEncoder(os.Stdout).Encode(receipt)
}

func (d *databaseDelivery) recordApply(before db.ForwardBatchState) {
	evidence := d.evidence
	evidence["forward_before"] = before
	for _, pending := range before.Pending {
		if pending.Version == "183_ril_queue_proof_expiry.sql" {
			evidence["execution_adapter"] = db.RILQueueAdapterEvidence()
			break
		}
		if pending.Version == "190_substrate_failed_provision_guest_absence.sql" {
			evidence["execution_adapter"] = db.SubstrateAbsenceAdapterEvidence()
			break
		}
	}
	evidence["db_context_key_id"] = d.contextKey.id
	evidence["db_context_registered"] = true
}

// Only the governed development operation can materialize the canonical test
// user's normal owner-tenant projection. It holds the application login only;
// no migration, signing, provider authority or server startup enters this path.
func prepareStagingPreviewFixture(ctx context.Context) error {
	subject := os.Getenv("HOMELAB_STAGE_FIXTURE_SUBJECT")
	if subject == "" {
		subject = os.Getenv(testidentity.EnvFixtureSubject)
	}
	tenantID := testidentity.OwnerTenant(subject)
	if err := admitPreviewFixture(subject, tenantID); err != nil {
		return err
	}
	cfg, err := db.ConfigFromEnv()
	if err != nil {
		return err
	}
	application, err := db.OpenContext(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = application.Close() }()
	if err := db.VerifyExpectedDatabaseIdentity(ctx, application.DB); err != nil {
		return err
	}
	if err := db.VerifyRuntimeRolePosture(ctx, application.DB, db.RuntimeRoleHosted); err != nil {
		return err
	}
	if err := application.VerifyMigrations(ctx); err != nil {
		return err
	}
	store := controlplane.NewPostgresStore(application.DB)
	created, err := ensurePreviewOwner(ctx, store, tenantID, subject)
	if err != nil {
		return err
	}
	serverCreated, err := ensureStagingPreviewFixtureServer(ctx, store, tenantID, subject)
	if err != nil {
		return err
	}
	created = created || serverCreated
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		deliverySchemaField: deliverySchema, deliveryOperationField: "fixture", "status": "acknowledged",
		deliverySourceField: buildRevision, "manifest_sha256": db.DeliveryForwardManifestDigest(),
		"phase": "staging", "context": "stage-development", "database_identity": stagingDeliveryIdentity,
		"fixture_subject": subject, deliveryTenantField: tenantID, deliveryRoleField: db.HostedApplicationRole,
		"migration_mode": deliveryVerify, "genesis": false, "database_effects": created,
		"plan_digest": "", "release_id": "",
	})
}

func admitPreviewFixture(subject, tenantID string) error {
	if os.Getenv("HOMELAB_DATABASE_CONTEXT") != "stage-development" ||
		!regexp.MustCompile(`^auth0\|[A-Za-z0-9_-]{1,128}$`).MatchString(subject) ||
		os.Getenv(testidentity.EnvSubjects) != subject || testidentity.Admit(subject, tenantID) != nil ||
		os.Getenv(db.EnvAllowDBGenesis) != "false" || os.Getenv(db.EnvDatabaseMigrationMode) != deliveryVerify ||
		config.RejectRetiredReleaseChannel() != nil {
		return errDatabaseDeliveryAdmission
	}
	for _, name := range []string{db.EnvMigrationDatabaseURL, "HOMELAB_ADVANCED_ISSUER_DATABASE_URL",
		"HOMELAB_PROVIDER_CONTROL_RUNTIME_DATABASE_URL", "HOMELAB_ENCRYPTION_KEY"} {
		if os.Getenv(name) != "" {
			return errDatabaseDeliveryAdmission
		}
	}
	return stagingDeliveryBinding(os.Getenv("DATABASE_URL"), db.HostedApplicationRole)
}

func ensurePreviewOwner(ctx context.Context, store *controlplane.PostgresStore, tenantID, subject string) (bool, error) {
	_, err := store.GetMembership(ctx, tenantID, subject)
	created := false
	if errors.Is(err, controlplane.ErrNotFound) {
		// Reuse the login/request projection, including its test-tenant fence.
		// A repeat verifies existing authority instead of overwriting grants.
		_, err = bootstrapIdentityTenantProjection(ctx, store, &identity.Identity{UserID: subject}, tenantID, subject)
		created = err == nil
	}
	if err != nil {
		return false, err
	}
	return created, verifyPreviewOwner(ctx, store, tenantID, subject)
}

func verifyPreviewOwner(ctx context.Context, store *controlplane.PostgresStore, tenantID, subject string) error {
	tenant, err := store.GetTenant(ctx, tenantID)
	if err != nil {
		return err
	}
	membership, err := store.GetMembership(ctx, tenantID, subject)
	if err != nil {
		return err
	}
	if tenant.ID != tenantID || tenant.Kind != "saas" || tenant.Status != "active" ||
		membership.TenantID != tenantID || membership.UserID != subject || membership.SubjectID != subject ||
		membership.ProviderKey != "cloud" || membership.Status != "active" || membership.RoleKey != "member" {
		return errors.New("staging preview fixture differs from its canonical owner projection")
	}
	return nil
}

// The Preview has no enrolled host of its own (the Stage Execution host is
// gone), so the owner fixture carries one synthetic, never-connected server in
// one draft stack. IDs derive from the subject, so a repeat changes nothing.
func ensureStagingPreviewFixtureServer(ctx context.Context, store *controlplane.PostgresStore, tenantID, subject string) (bool, error) {
	stackID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("homelab-stage-fixture-stack:"+subject)).String()
	serverID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("homelab-stage-fixture-server:"+subject)).String()
	created := false
	if _, err := store.GetStack(ctx, tenantID, stackID); errors.Is(err, controlplane.ErrNotFound) {
		if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: stackID, TenantID: tenantID,
			OwnerSubjectID: subject, Name: "Preview fixture", Description: "Synthetic Stage fixture stack"}); err != nil {
			return false, err
		}
		created = true
	} else if err != nil {
		return false, err
	}
	if _, err := store.GetServerRuntime(ctx, tenantID, serverID); errors.Is(err, controlplane.ErrNotFound) {
		if _, err := store.UpsertServerRuntime(ctx, controlplane.ServerRuntime{ID: serverID, TenantID: tenantID,
			StackID: stackID, OwnerSubjectID: subject, Name: "preview-fixture"}); err != nil {
			return false, err
		}
		created = true
	} else if err != nil {
		return false, err
	}
	return created, nil
}

func verifyDeliveryMigrationPosture(ctx context.Context, tx *sql.Tx) error {
	var safe bool
	err := tx.QueryRowContext(ctx, `SELECT NOT rolsuper AND NOT rolbypassrls
		FROM pg_roles WHERE rolname=current_user`).Scan(&safe)
	if err != nil {
		return err
	}
	if !safe {
		return errors.New("database migration owner bypasses tenant authority")
	}
	// Migration157 closes the helper's implicit PUBLIC EXECUTE. Verify that
	// effective capability before the entire batch and ledger can commit.
	err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS (
		SELECT 1 FROM pg_proc p, LATERAL aclexplode(COALESCE(p.proacl,acldefault('f',p.proowner))) a
		WHERE p.oid='public.techstack_subject_ref(text)'::regprocedure
		AND a.grantee=0 AND a.privilege_type='EXECUTE')`).Scan(&safe)
	if err != nil {
		return err
	}
	if !safe {
		return errors.New("subject helper retains public execution")
	}
	return nil
}

// forwardIssuerLabel is the label migration 199 gives a 0.49.19 issuer label.
func forwardIssuerLabel(label string) string {
	if label == "techstack" {
		return "homelab"
	}
	if rest, ok := strings.CutPrefix(label, "techstack."); ok {
		return "homelab." + rest
	}
	return label
}
