package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/featureflags"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/internal/executioncustody"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// Public metadata linked by the original protected artifact producer. It is not
// an environment admission switch and grants no tenant or execution authority.
var compiledBackupRuntimeContractDigest string

// Qualification shares the production verifiers, but starts no server, policy,
// scanner, provider lifecycle or worker. Every connection is session read-only;
// the only context is a fresh real Gateway token verified by Stage PostgreSQL.
func runExecutionQualification(parent context.Context) error {
	if err := checkQualificationProfile(); err != nil {
		return err
	}
	grant, err := backupJourneyOwner()
	if err != nil {
		return qualificationFailure("OWNER")
	}
	token, err := qualificationToken()
	if err != nil {
		return err
	}
	if err = configureQualificationDatabases(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 75*time.Second)
	defer cancel()
	app, err := openQualificationDatabase(ctx, "DATABASE_URL", db.HostedApplicationRole)
	if err != nil {
		return err
	}
	defer closeQualificationDatabase(app)
	if db.VerifyPrivateExecutionApplicationRole(ctx, app.DB) != nil || app.VerifyMigrations(ctx) != nil {
		return qualificationFailure("APPLICATION_ROLE")
	}
	if _, err = db.VerifyStagingApplicationBinding(ctx, app.DB); err != nil {
		return qualificationFailure("DATABASE_BINDING")
	}
	contextScope := tenantdb.NewContextWithToken(ctx, token)
	if !verifyQualificationContext(ctx, contextScope, app, grant) {
		return qualificationFailure("CONTEXT")
	}
	return qualifyExecutionRoles(ctx, contextScope, app, grant)
}

func qualificationFailure(code string) error { return errors.New("EXECUTION_QUALIFY_" + code) }

func checkQualificationProfile() error {
	if len(os.Args) != 2 || config.ReleaseChannel() != "preview" || !db.DeclaresStagingDatabaseBinding() ||
		os.Getenv(backupWorkerModeEnv) != "execution" || os.Getenv(db.EnvDatabaseMigrationMode) != "verify" ||
		os.Getenv(db.EnvAllowDBGenesis) != "false" || os.Getenv(db.EnvMigrationDatabaseURL) != "" ||
		os.Getenv("HOMELAB_MANAGED_TEST_ADMIN_DATABASE_URL") != "" || "" != "" {
		return qualificationFailure("PROFILE")
	}
	return checkQualificationSource()
}

func checkQualificationSource() error {
	if !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(buildRevision) || os.Getenv("HOMELAB_EXECUTION_EXPECTED_SOURCE_SHA") != buildRevision ||
		!regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(compiledBackupRuntimeContractDigest) ||
		os.Getenv("HOMELAB_EXECUTION_EXPECTED_BACKUP_CONTRACT") != compiledBackupRuntimeContractDigest {
		return qualificationFailure("SOURCE")
	}
	runtimeConfig, err := config.Load("")
	if err != nil || !runtimeConfig.DeploymentMode.IsSaaS() {
		return qualificationFailure("HOSTED_BINDING")
	}
	return nil
}

func qualificationToken() (string, error) {
	var input struct {
		ContextToken string `json:"context_token"`
	}
	limited := io.LimitReader(os.Stdin, 16385)
	raw, err := io.ReadAll(limited)
	if err != nil || len(raw) > 16384 {
		return "", qualificationFailure("CONTEXT")
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || len(input.ContextToken) > 4096 ||
		!regexp.MustCompile(`^v1\.homelab-stage-context-g1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{43}$`).MatchString(input.ContextToken) {
		return "", qualificationFailure("CONTEXT")
	}
	return input.ContextToken, nil
}

func configureQualificationDatabases() error {
	// The public CA is prepared by the existing source-pinned Stage projection.
	// No arbitrary pathname or credential file can become a native trust root.
	for _, name := range []string{"DATABASE_URL", db.EnvBackupWorkerDatabaseURL, backupEntitlementsDSNEnv, db.EnvAdvancedIssuerDatabaseURL, providerControlRuntimeDatabaseURLEnv} {
		if err := configureQualificationDatabase(name); err != nil {
			return err
		}
	}
	return nil
}

func configureQualificationDatabase(name string) error {
	const postgresScheme = "postgresql"
	u, parseErr := url.Parse(os.Getenv(name))
	if parseErr != nil || u == nil || u.Scheme != postgresScheme || u.User == nil || u.User.Username() == "" || u.Fragment != "" ||
		!verifiedDatabaseTransport(u) {
		return qualificationFailure("DATABASE_BINDING")
	}
	q := u.Query()
	if q.Has("options") || q.Has("role") || q.Has("session_authorization") || q.Has("default_transaction_read_only") {
		return qualificationFailure("DATABASE_BINDING")
	}
	if failure := pinExecutionCA(u, q); failure != "" {
		return qualificationFailure(failure)
	}
	// The Common projection opener already installs read-only before either
	// its posture query or its independent evaluator connection is opened.
	if name != backupEntitlementsDSNEnv {
		q.Set("default_transaction_read_only", "on")
	}
	u.RawQuery = q.Encode()
	if os.Setenv(name, u.String()) != nil {
		return qualificationFailure("DATABASE_BINDING")
	}
	return nil
}

func closeQualificationDatabase(pool *db.DB) { _ = pool.Close() }

func openQualificationDatabase(ctx context.Context, name, role string) (*db.DB, error) {
	u, parseErr := url.Parse(os.Getenv(name))
	if parseErr != nil || u.User.Username() != role {
		return nil, qualificationFailure("DATABASE_BINDING")
	}
	pool, openErr := db.OpenContext(ctx, db.Config{Backend: db.StoreBackendPostgres, DriverName: db.PostgresDriverName,
		DSN: u.String(), MaxOpenConns: 1, MaxIdleConns: 1})
	if openErr != nil {
		return nil, qualificationFailure("DATABASE_BINDING")
	}
	var readOnly bool
	if pool.QueryRowContext(ctx, `SELECT current_setting('transaction_read_only')='on'`).Scan(&readOnly) != nil || !readOnly ||
		db.VerifyExpectedDatabaseIdentity(ctx, pool.DB) != nil {
		_ = pool.Close()
		return nil, qualificationFailure("DATABASE_BINDING")
	}
	return pool, nil
}

func verifyQualificationContext(ctx, contextScope context.Context, app *db.DB, grant executioncustody.CallerGrant) bool {
	tx, beginErr := app.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if beginErr != nil {
		return false
	}
	defer tx.Rollback()
	if tenantcontext.ApplyTenant(contextScope, tx, grant.TenantID) != nil {
		return false
	}
	var subject, tenant, key string
	var fresh bool
	if tx.QueryRowContext(ctx, `SELECT subject,org_id,key_id,expires_at>statement_timestamp()
		 FROM kombify_ctx.verified_context()`).Scan(&subject, &tenant, &key, &fresh) != nil {
		return false
	}
	return subject == grant.OwnerID && tenant == grant.TenantID && key == "homelab-stage-context-g1" && fresh
}

func qualifyExecutionRoles(ctx, contextScope context.Context, app *db.DB, grant executioncustody.CallerGrant) error {
	worker, err := openQualificationDatabase(ctx, db.EnvBackupWorkerDatabaseURL, db.BackupWorkerRole)
	if err != nil {
		return err
	}
	defer closeQualificationDatabase(worker)
	if err = verifyQualificationWorker(ctx, worker); err != nil {
		return err
	}
	issuer, err := openQualificationDatabase(ctx, db.EnvAdvancedIssuerDatabaseURL, "techstack_advanced_issuer")
	if err != nil {
		return err
	}
	defer closeQualificationDatabase(issuer)
	if db.VerifyAdvancedIssuerRuntimePrivileges(ctx, issuer.DB, "techstack_advanced_issuer", db.HostedApplicationRole) != nil {
		return qualificationFailure("ISSUER_ROLE")
	}
	provider, err := openProviderControlRuntimeDatabase(ctx, app.DB)
	if err != nil {
		return qualificationFailure("PROVIDER_ROLE")
	}
	defer closeQualificationDatabase(provider)
	if _, err = db.VerifyStagingRuntimeBinding(ctx, provider.DB); err != nil {
		return qualificationFailure("PROVIDER_ROLE")
	}
	projection, err := openBackupEntitlements(ctx)
	if err != nil {
		return qualificationFailure("PROJECTION_ROLE")
	}
	defer projection.Close()
	if err = verifyQualificationEntitlements(ctx, projection, grant.OwnerID); err != nil {
		return err
	}
	// Recheck the real verifier's expiry after every independent SQL/Common read;
	// a token that became stale while qualifying cannot produce current proof.
	if !verifyQualificationContext(ctx, contextScope, app, grant) {
		return qualificationFailure("CONTEXT")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"schema": "homelab.execution-qualification/v1", "status": "verified", "source_sha": buildRevision,
		"contract_digest": compiledBackupRuntimeContractDigest, "worker_role": db.BackupWorkerRole,
		"worker_identity": os.Getenv(db.EnvExpectedDatabaseIdentity), "projection_role": backupEntitlementsRole,
		"projection_identity": os.Getenv(backupEntitlementsIdentityEnv), "stage_owner_subject_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(grant.OwnerID))),
		"role_qualified": true, "fresh_entitlements_qualified": true, "stage_context_key_id": "homelab-stage-context-g1",
		"stage_context_registered": true, "lease_job_contract_qualified": true, "issuer_role_qualified": true, "provider_role_qualified": true,
	})
}

func verifyQualificationWorker(ctx context.Context, worker *db.DB) error {
	owner, err := db.ApplicationAuthorityOwner(ctx, worker.DB)
	if err != nil || db.VerifyBackupWorkerRuntimeRole(ctx, worker.DB) != nil || worker.VerifyMigrations(ctx) != nil ||
		db.VerifyApplicationPrivileges(ctx, worker.DB, db.ApplicationPrincipal{Role: db.BackupWorkerRole, AuthorityOwner: owner}, true) != nil {
		return qualificationFailure("WORKER_ROLE")
	}
	return nil
}

func verifyQualificationEntitlements(ctx context.Context, projection *featureflags.Client, ownerID string) error {
	decision, err := readBackupEntitlements(ctx, projection, ownerID, true)
	if err != nil {
		var reason backupEntitlementsError
		if errors.As(err, &reason) {
			return qualificationFailure(string(reason))
		}
		return qualificationFailure("ENTITLEMENTS")
	}
	for _, feature := range monthlyruntime.RequiredFeatureKeysForBackup(true) {
		if !decision.enabled[feature] {
			return qualificationFailure("ENTITLEMENTS_DISABLED")
		}
	}
	return nil
}
