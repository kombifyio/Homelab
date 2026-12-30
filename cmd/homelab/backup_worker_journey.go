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
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/internal/executioncustody"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/auth/testidentity"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/encoding/protojson"
)

// backupSchedulePolicySQL is a schedule row without what its runs record.
const backupSchedulePolicySQL = `(to_jsonb(b) - ARRAY['next_due_at','last_run_at','updated_at','remote_copy_denied_at','remote_copy_denied_reason','terms_checked_at',
	'copy_job_id','copy_running_since','first_copy_at','last_copy_at','last_copy_bytes','copy_failed_at','copy_error','copy_photos','recovery_key'])::text`

type backupJourneyInput struct {
	ContextToken         string `json:"context_token"`
	StackID              string `json:"stack_id"`
	ExecutionOwnerSHA256 string `json:"execution_owner_sha256"`
}

// The lock and every tenant transaction must use the same connection.
type backupJourney struct {
	conn  *sql.Conn
	input backupJourneyInput
	grant executioncustody.CallerGrant
}

func backupJourneyError(code string) error { return errors.New("BACKUP_JOURNEY_" + code) }

// This probe never starts a scanner, enqueues a job, claims a lease or submits
// a Guard result. The separately running private process must perform them.
// It changes only the due time of an existing owned test schedule and restores
// that schedule. Durable job/command/snapshot history remains as evidence.
func runBackupWorkerJourney(parent context.Context) error {
	if err := checkBackupJourneyProfile(); err != nil {
		return err
	}
	input, err := readBackupJourneyInput()
	if err != nil {
		return err
	}
	grant, err := backupJourneyOwner()
	if err != nil {
		return err
	}
	u, err := backupJourneyDatabase()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 220*time.Second)
	defer cancel()
	pool, err := db.OpenContext(ctx, db.Config{Backend: db.StoreBackendPostgres, DriverName: db.PostgresDriverName, DSN: u.String(), MaxOpenConns: 1, MaxIdleConns: 1})
	if err != nil {
		return backupJourneyError("DATABASE_BINDING")
	}
	defer func() { _ = pool.Close() }()
	if db.VerifyExpectedDatabaseIdentity(ctx, pool.DB) != nil || db.VerifyPrivateExecutionApplicationRole(ctx, pool.DB) != nil || pool.VerifyMigrations(ctx) != nil {
		return backupJourneyError("APPLICATION_ROLE")
	}
	if _, err = db.VerifyStagingApplicationBinding(ctx, pool.DB); err != nil {
		return backupJourneyError("DATABASE_BINDING")
	}
	conn, err := pool.Conn(ctx)
	if err != nil {
		return backupJourneyError("DATABASE_BINDING")
	}
	defer func() { _ = conn.Close() }()
	journey := backupJourney{conn: conn, input: input, grant: grant}
	return journey.run(parent, ctx)
}

func checkBackupJourneyProfile() error {
	if len(os.Args) != 2 || config.ReleaseChannel() != "preview" || !db.DeclaresStagingDatabaseBinding() ||
		os.Getenv(backupWorkerModeEnv) != "execution" || os.Getenv(db.EnvDatabaseMigrationMode) != "verify" ||
		os.Getenv(db.EnvAllowDBGenesis) != "false" || os.Getenv(db.EnvMigrationDatabaseURL) != "" ||
		os.Getenv("HOMELAB_MANAGED_TEST_ADMIN_DATABASE_URL") != "" || "" != "" ||
		!regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(buildRevision) || os.Getenv("HOMELAB_EXECUTION_EXPECTED_SOURCE_SHA") != buildRevision ||
		!regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(compiledBackupRuntimeContractDigest) ||
		os.Getenv("HOMELAB_EXECUTION_EXPECTED_BACKUP_CONTRACT") != compiledBackupRuntimeContractDigest {
		return backupJourneyError("PROFILE")
	}
	return checkBackupJourneyDeployment()
}

func checkBackupJourneyDeployment() error {
	runtimeConfig, err := config.Load("")
	if err != nil || !runtimeConfig.DeploymentMode.IsSaaS() {
		return backupJourneyError("HOSTED_BINDING")
	}
	return nil
}

func readBackupJourneyInput() (backupJourneyInput, error) {
	var input backupJourneyInput
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 16385))
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err != nil || len(raw) > 16384 || decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF ||
		!regexp.MustCompile(`^v1\.homelab-stage-context-g1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{43}$`).MatchString(input.ContextToken) ||
		!regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`).MatchString(input.StackID) ||
		!regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(input.ExecutionOwnerSHA256) {
		return input, backupJourneyError("FIXTURE_INPUT")
	}
	return input, nil
}

func backupJourneyOwner() (executioncustody.CallerGrant, error) {
	var grants map[string]executioncustody.CallerGrant
	decoder := json.NewDecoder(strings.NewReader(os.Getenv("HOMELAB_ADVANCED_ISSUER_CALLER_GRANTS")))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&grants) != nil || len(grants) != 1 || decoder.Decode(new(any)) != io.EOF {
		return executioncustody.CallerGrant{}, backupJourneyError("OWNER")
	}
	var grant executioncustody.CallerGrant
	for _, candidate := range grants {
		grant = candidate
	}
	if grant.Caller != "homelab-preview" || !testidentity.IsTestSubject(grant.OwnerID) || grant.TenantID != testidentity.OwnerTenant(grant.OwnerID) ||
		grant.DeploymentAdmission != "owned-records" || grant.OwnerRef != "" || grant.DeploymentIDs == nil || len(grant.DeploymentIDs) != 0 {
		return executioncustody.CallerGrant{}, backupJourneyError("OWNER")
	}
	return grant, nil
}

func backupJourneyDatabase() (*url.URL, error) {
	u, err := url.Parse(os.Getenv("DATABASE_URL"))
	if err != nil || u == nil || u.Scheme != "postgresql" || u.User == nil || u.User.Username() != db.HostedApplicationRole || u.Fragment != "" ||
		!verifiedDatabaseTransport(u) {
		return nil, backupJourneyError("DATABASE_BINDING")
	}
	q := u.Query()
	for _, key := range []string{"options", "role", "session_authorization", "default_transaction_read_only"} {
		if q.Has(key) {
			return nil, backupJourneyError("DATABASE_BINDING")
		}
	}
	if failure := pinExecutionCA(u, q); failure != "" {
		return nil, backupJourneyError(failure)
	}
	u.RawQuery = q.Encode()
	return u, nil
}

func (j *backupJourney) begin(operationContext context.Context, readOnly bool) (*sql.Tx, error) {
	conn, input, grant := j.conn, j.input, j.grant
	tx, e := conn.BeginTx(operationContext, &sql.TxOptions{ReadOnly: readOnly})
	if e != nil {
		return nil, e
	}
	if e = tenantcontext.ApplyTenant(tenantdb.NewContextWithToken(operationContext, input.ContextToken), tx, grant.TenantID); e != nil {
		_ = tx.Rollback()
		return nil, e
	}
	var owner, tenant, key string
	var expires time.Time
	if e = tx.QueryRowContext(operationContext, `SELECT subject,org_id,key_id,expires_at FROM kombify_ctx.verified_context()`).Scan(&owner, &tenant, &key, &expires); e != nil ||
		owner != grant.OwnerID || tenant != grant.TenantID || key != "homelab-stage-context-g1" || !expires.After(time.Now()) {
		_ = tx.Rollback()
		return nil, backupJourneyError("CONTEXT")
	}
	return tx, nil
}

func (j *backupJourney) run(parent, ctx context.Context) (returnErr error) {
	conn, input, grant := j.conn, j.input, j.grant
	var locked bool
	if conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1,0))`, "backup-journey:"+grant.TenantID+":"+input.StackID).Scan(&locked) != nil || !locked {
		return backupJourneyError("CONCURRENT_JOURNEY")
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1,0))`, "backup-journey:"+grant.TenantID+":"+input.StackID)
	tx, err := j.begin(ctx, false)
	if err != nil {
		return backupJourneyError("CONTEXT")
	}
	defer tx.Rollback()
	var fixture backupScheduleFixture
	if err = j.schedule(ctx, tx, &fixture); err != nil {
		return err
	}
	// Install cleanup before commit: an ambiguous commit also requires inspection.
	restorationAttempted := false
	defer func() {
		if !restorationAttempted {
			if restoreErr := j.restore(parent, fixture); restoreErr != nil {
				returnErr = restoreErr
			}
		}
	}()
	if tx.Commit() != nil {
		return backupJourneyError("SCHEDULE_EFFECT_UNKNOWN")
	}
	result, err := j.waitForBackup(ctx, fixture)
	if err != nil {
		return err
	}
	restorationAttempted = true
	if err := j.restore(parent, fixture); err != nil {
		return err
	}
	return j.writeReceipt(fixture, result)
}

type backupScheduleFixture struct {
	originalNext time.Time
	originalLast sql.NullTime
	policy       string
	schedule     backupjobs.Schedule
	agent        string
	slot         time.Time
	jobID        string
}

func (j *backupJourney) schedule(ctx context.Context, tx *sql.Tx, fixture *backupScheduleFixture) error {
	input, grant := j.input, j.grant
	var fresh bool
	if tx.QueryRowContext(ctx, `SELECT expires_at>statement_timestamp()+interval '230 seconds' FROM kombify_ctx.verified_context()`).Scan(&fresh) != nil || !fresh {
		return backupJourneyError("CONTEXT_TOO_SHORT")
	}
	var originalNext time.Time
	var originalLast sql.NullTime
	var policy string
	var schedule backupjobs.Schedule
	var cadence, agent string
	// Already-due schedules and active jobs are customer work, never a fixture.
	err := tx.QueryRowContext(ctx, `SELECT b.next_due_at,b.last_run_at,`+backupSchedulePolicySQL+`,
	 b.cadence,b.hour_utc,b.minute_utc,b.weekday_utc FROM stack_backup_schedules b JOIN stacks s ON s.id=b.stack_id AND s.tenant_id=b.tenant_id
	 WHERE b.tenant_id=$1 AND b.stack_id=$2 AND b.node_ref='' AND b.owner_id=$3 AND s.owner_subject_id=$3 AND b.enabled
	 AND b.next_due_at>statement_timestamp()+interval '5 minutes'
	 AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.tenant_id=b.tenant_id AND j.stack_id=b.stack_id AND j.state IN ('pending','running'))
	 FOR UPDATE OF b`, grant.TenantID, input.StackID, grant.OwnerID).Scan(&originalNext, &originalLast, &policy, &cadence, &schedule.HourUTC, &schedule.MinuteUTC, &schedule.WeekdayUTC)
	if err != nil {
		return backupJourneyError("EXISTING_IDLE_OWNED_SCHEDULE_REQUIRED")
	}
	schedule.Cadence = backupjobs.Cadence(cadence)
	err = tx.QueryRowContext(ctx, `SELECT min(id) FROM workers WHERE tenant_id=$1 AND stack_id=$2 AND owner_subject_id=$3 AND approved
	 AND last_seen_at>statement_timestamp()-interval '90 seconds' HAVING count(*)=1`, grant.TenantID, input.StackID, grant.OwnerID).Scan(&agent)
	if err != nil || agent == "" {
		return backupJourneyError("CONNECTED_STAGE_GUARD_REQUIRED")
	}
	var slot time.Time
	if tx.QueryRowContext(ctx, `SELECT date_trunc('microseconds',statement_timestamp())`).Scan(&slot) != nil {
		return backupJourneyError("CLOCK")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET next_due_at=$3 WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=''`, grant.TenantID, input.StackID, slot); err != nil {
		return backupJourneyError("SCHEDULE")
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("backup.schedule/v1:%d:%s%d:%s:%s", len(grant.TenantID), grant.TenantID, len(input.StackID), input.StackID, slot.UTC().Format(time.RFC3339Nano))))
	jobID := fmt.Sprintf("backup-%x", digest)
	*fixture = backupScheduleFixture{
		originalNext: originalNext, originalLast: originalLast, policy: policy,
		schedule: schedule, agent: agent, slot: slot, jobID: jobID,
	}
	return nil
}

func sameBackupRun(a, b sql.NullTime) bool {
	return a.Valid == b.Valid && (!a.Valid || a.Time.Equal(b.Time))
}

func (f backupScheduleFixture) canRestore(next time.Time, last sql.NullTime) bool {
	slot, schedule := f.slot, f.schedule
	untouched := next.Equal(slot) && sameBackupRun(last, f.originalLast)
	advanced := last.Valid && !last.Time.Before(slot) && last.Time.Before(slot.Add(190*time.Second)) && next.Equal(schedule.NextDue(last.Time))
	already := next.Equal(f.originalNext) && sameBackupRun(last, f.originalLast)
	return untouched || advanced || already
}

func (j *backupJourney) restore(parent context.Context, f backupScheduleFixture) error {
	input, grant := j.input, j.grant
	originalNext, originalLast, policy := f.originalNext, f.originalLast, f.policy
	// A cancelled read does not waive tenant authority or suppress cleanup.
	// The same actual SQL token must still be fresh; no expiry bypass exists.
	cleanupContext, cleanupCancel := context.WithTimeout(context.WithoutCancel(parent), 20*time.Second)
	defer cleanupCancel()
	cleanup, e := j.begin(cleanupContext, false)
	if e != nil {
		return backupJourneyError("RESTORE_CONTEXT")
	}
	defer cleanup.Rollback()
	var next time.Time
	var last sql.NullTime
	var currentPolicy string
	if cleanup.QueryRowContext(cleanupContext, `SELECT next_due_at,last_run_at,`+backupSchedulePolicySQL+` FROM stack_backup_schedules b WHERE tenant_id=$1 AND stack_id=$2 AND node_ref='' FOR UPDATE`, grant.TenantID, input.StackID).Scan(&next, &last, &currentPolicy) != nil || currentPolicy != policy {
		return backupJourneyError("RESTORE_CONCURRENT_CHANGE")
	}
	if !f.canRestore(next, last) {
		return backupJourneyError("RESTORE_CONCURRENT_CHANGE")
	}
	if _, e = cleanup.ExecContext(cleanupContext, `UPDATE stack_backup_schedules SET next_due_at=$3,last_run_at=$4 WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=''`, grant.TenantID, input.StackID, originalNext, originalLast); e != nil {
		return backupJourneyError("RESTORE_WRITE")
	}
	if e = cleanup.Commit(); e != nil {
		return backupJourneyError("RESTORE_UNKNOWN")
	}
	readback, e := j.begin(cleanupContext, true)
	if e != nil {
		return backupJourneyError("RESTORE_READBACK")
	}
	defer readback.Rollback()
	if readback.QueryRowContext(cleanupContext, `SELECT next_due_at,last_run_at,`+backupSchedulePolicySQL+` FROM stack_backup_schedules b WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=''`, grant.TenantID, input.StackID).Scan(&next, &last, &currentPolicy) != nil || !next.Equal(originalNext) || !sameBackupRun(last, originalLast) || currentPolicy != policy {
		return backupJourneyError("RESTORE_READBACK")
	}
	return nil
}

type backupJourneyResult struct {
	claimed      bool
	evidence     stackkitcommand.BackupRunEvidence
	resultDigest string
}

func (j *backupJourney) waitForBackup(ctx context.Context, f backupScheduleFixture) (backupJourneyResult, error) {
	deadline := time.Now().Add(180 * time.Second)
	var result backupJourneyResult
	for time.Now().Before(deadline) {
		read, err := j.begin(ctx, true)
		if err != nil {
			return result, backupJourneyError("CONTEXT")
		}
		state, err := j.readJob(ctx, read, f.jobID, &result)
		if err != nil {
			_ = read.Rollback()
			return result, err
		}
		if state == "completed" {
			if err := j.readEvidence(ctx, read, f, &result); err != nil {
				return result, err
			}
			break
		}
		_ = read.Rollback()
		select {
		case <-ctx.Done():
			return result, backupJourneyError("TIMEOUT")
		case <-time.After(250 * time.Millisecond):
		}
	}
	if result.evidence.SnapshotAnchorID == "" {
		return result, backupJourneyError("JOURNEY_TIMEOUT")
	}
	return result, nil
}

func (j *backupJourney) readJob(ctx context.Context, read *sql.Tx, jobID string, result *backupJourneyResult) (string, error) {
	input, grant := j.input, j.grant
	var state, owner string
	var lease sql.NullTime
	e := read.QueryRowContext(ctx, `SELECT state,COALESCE(execution_owner_id,''),execution_lease_expires_at FROM jobs WHERE tenant_id=$1 AND stack_id=$2 AND id=$3 AND type='backup' AND payload_json->>'owner_id'=$4`, grant.TenantID, input.StackID, jobID, grant.OwnerID).Scan(&state, &owner, &lease)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return "", backupJourneyError("JOB_READ")
	}
	if state == "running" && lease.Valid && lease.Time.After(time.Now()) {
		if fmt.Sprintf("%x", sha256.Sum256([]byte(owner))) != input.ExecutionOwnerSHA256 {
			return "", backupJourneyError("FOREIGN_EXECUTION_OWNER")
		}
		result.claimed = true
	}
	if state == "failed" || state == "cancelled" {
		return "", backupJourneyError("JOB_FAILED")
	}
	return state, nil
}

// Release the read transaction before parsing the command and its result.
func (j *backupJourney) readEvidence(ctx context.Context, read *sql.Tx, f backupScheduleFixture, observed *backupJourneyResult) error {
	grant, jobID, agent, slot := j.grant, f.jobID, f.agent, f.slot
	var commandJSON, resultJSON []byte
	// Generation 0 is a key-bound Guard that was never rotated; it counts
	// only while the worker still reads generation 0 and its bound host
	// key is its last proven identity (kombify-StackKits-4czp).
	e := read.QueryRowContext(ctx, `SELECT c.command_json,c.result_json,c.result_digest FROM typed_agent_commands c
			 JOIN typed_agent_command_revisions r ON r.command_id=c.command_id AND r.tenant_id=c.tenant_id AND r.revision=c.result_revision
			 WHERE c.tenant_id=$1 AND c.command_id=$2 AND c.agent_id=$3 AND c.state='completed' AND c.command_family='stackkit'
			 AND c.created_at >= $4 AND c.dispatched_at IS NOT NULL AND c.acked_at IS NOT NULL
			 AND (c.worker_generation>0 OR (c.worker_generation=0 AND `+controlplane.GenerationZeroKeyBoundSQL("c.tenant_id", "c.agent_id")+`))
			 AND c.result_generation=c.worker_generation AND r.worker_generation=c.worker_generation
			 AND r.state='terminal' AND NOT r.truncated AND r.digest=c.result_digest AND r.result_json=c.result_json`, grant.TenantID, jobID, agent, slot).Scan(&commandJSON, &resultJSON, &observed.resultDigest)
	_ = read.Rollback()
	command, result := new(agentpb.StackKitCommand), new(agentpb.StackKitResult)
	if e != nil || !observed.claimed || protojson.Unmarshal(commandJSON, command) != nil || protojson.Unmarshal(resultJSON, result) != nil || command.CommandId != jobID || stackkitcommand.ValidateResult(result, command) != nil {
		return backupJourneyError("TYPED_COMMAND_EVIDENCE")
	}
	observed.evidence, e = stackkitcommand.ParseBackupRunEvidence(command, result)
	if e != nil {
		return backupJourneyError("SNAPSHOT_EVIDENCE")
	}
	return nil
}

func (j *backupJourney) writeReceipt(f backupScheduleFixture, result backupJourneyResult) error {
	grant, input := j.grant, j.input
	jobID, slot := f.jobID, f.slot
	evidence, resultDigest, claimed := result.evidence, result.resultDigest, result.claimed
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"schema": "homelab.private-backup-journey/v1", "status": "verified", "source_sha": buildRevision, "contract_digest": compiledBackupRuntimeContractDigest,
		"stage_owner_subject_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(grant.OwnerID))), "stack_id": input.StackID, "job_id": jobID,
		"execution_owner_sha256": input.ExecutionOwnerSHA256, "command_result_digest": resultDigest, "snapshot_anchor_id": evidence.SnapshotAnchorID,
		"snapshot_operation_id": evidence.OperationID, "snapshot_plan_hash": evidence.PlanHash, "schedule_slot": slot.UTC(),
		"completed_at": time.Now().UTC(), "durable_claim_qualified": claimed, "typed_command_completed": true, "snapshot_recorded": true,
		"owned_schedule_restored": true, "application_data_restored": false,
	})
}

// pinExecutionCA preserves system trust for proxies and only substitutes
// the runner-owned certificate for known backend image paths.
func pinExecutionCA(u *url.URL, q url.Values) string {
	if strings.HasSuffix(strings.ToLower(u.Hostname()), ".pg.psdb.cloud") {
		return ""
	}
	if q.Get("sslrootcert") != "/app/clickhouse-pg-ca.pem" && q.Get("sslrootcert") != "/data/homelab-stg-ca.pem" {
		return "DATABASE_BINDING"
	}
	ca := os.Getenv("HOMELAB_EXECUTION_PUBLIC_CA_FILE")
	info, err := os.Lstat(ca) // #nosec G703 -- Lstat only; the path must equal RUNNER_TEMP/homelab-private-execution/clickhouse-pg-ca.pem in the next statement or the journey fails
	if !filepath.IsAbs(ca) || filepath.Clean(ca) != filepath.Join(os.Getenv("RUNNER_TEMP"), "homelab-private-execution", "clickhouse-pg-ca.pem") ||
		err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return "CA"
	}
	q.Set("sslrootcert", ca)
	return ""
}
