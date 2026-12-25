package homerestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Phases of a restore, in their order.
const (
	PhaseNone              = "none"
	PhaseClosingOldServer  = "closing_old_server"
	PhaseRemovingOldServer = "removing_old_server"
	PhaseServerNeeded      = "server_needed"
	PhaseStartingServer    = "starting_server"
	PhaseReady             = "ready_to_restore"
	PhaseRestoring         = "restoring"
	PhaseRestored          = "restored"
)

// Who can open the copies of a home.
const (
	keyHeldByKombify = "kombify"
	keyHeldByOwner   = "owner"

	modernHomeNodeRef  = "home-main"
	modernCloudNodeRef = "cloud-edge"
)

// ErrServerNotFound is returned when a Modern Homelab request names a server_id
// that does not belong to that home.
var ErrServerNotFound = errors.New("server is not part of this home")

// Home names a home together with the Owner who asks. The caller has checked
// that the home is theirs. ServerID is optional and selects one server of a
// Modern Homelab for copy-key operations.
type Home struct{ TenantID, StackID, OwnerID, ServerID string }

// View is everything an Owner sees before, during and after a restore. Texts
// belong to the clients; every reason and item is a code.
type View struct {
	// Available: a start is possible now. Reason names why not.
	Available bool   `json:"available"`
	Reason    string `json:"reason_code,omitempty"`
	Phase     string `json:"phase"`
	// KeyHolder is "owner" when kombify cannot open the copies.
	KeyHolder string    `json:"key_holder,omitempty"`
	Copy      *CopyView `json:"copy,omitempty"`
	// Server is the one a restore replaces: the home's present server, or the
	// lost one while a restore runs.
	Server     *ServerView `json:"server,omitempty"`
	ComesBack  []string    `json:"comes_back"`
	StaysAway  []string    `json:"does_not_come_back"`
	Photos     []photoView `json:"photos"`
	Restore    *RunView    `json:"restore,omitempty"`
	NextAction *ActionView `json:"next,omitempty"`
	// Restart starts the present server again. It comes before a restore as long
	// as the provider still has the server.
	Restart *ActionView `json:"restart,omitempty"`
}

// CopyView is the copy a restore takes: the newest one that also holds the
// settings and keys of the lost server.
type CopyView struct {
	At        time.Time  `json:"at"`
	LastAt    *time.Time `json:"last_copy_at,omitempty"`
	SizeBytes *int64     `json:"size_bytes,omitempty"`
}

type ServerView struct {
	ServerID string `json:"server_id"`
	LeaseID  string `json:"lease_id"`
	Name     string `json:"name,omitempty"`
	Answers  bool   `json:"answers"`
	// Gone: the provider has removed the server. SwitchedOff: its Owner did.
	Gone        bool       `json:"gone"`
	SwitchedOff bool       `json:"switched_off"`
	LastSeenAt  *time.Time `json:"last_seen_at,omitempty"`
}

type photoView struct {
	App       string `json:"app"`
	ComesBack bool   `json:"comes_back"`
	Reason    string `json:"reason,omitempty"`
}

type RunView struct {
	ID         string          `json:"id"`
	StartedAt  time.Time       `json:"started_at"`
	Attempts   int             `json:"attempts"`
	OpenedAt   *time.Time      `json:"copy_opened_at,omitempty"`
	ServerID   string          `json:"server_id,omitempty"`
	LeaseID    string          `json:"lease_id,omitempty"`
	LastError  string          `json:"last_error,omitempty"`
	RestoredAt *time.Time      `json:"restored_at,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	// OldCopyKeptUntil is when the store of the lost server is emptied.
	OldCopyKeptUntil *time.Time `json:"old_copy_kept_until,omitempty"`
}

// ActionView is the one request that continues a restore. It is absent while
// there is only something to wait for.
type ActionView struct {
	Action string         `json:"action"`
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Body   map[string]any `json:"body"`
}

type server struct {
	id, lease, worker, node, name, lifecycle, connection, health string
	seen                                                         sql.NullTime
	created                                                      time.Time
	gone, held, off                                              bool
	// restore is the restore that ordered it; empty for every other server.
	// createFailed: provider control ended its creation without a server. A
	// server that was delivered and never answered is not that, whatever its
	// lifecycle says.
	restore      string
	createFailed bool
}

// silentFor is the time since the last sign of a server; one that never gave a
// sign counts from its creation.
func (s server) silentFor(now time.Time) time.Duration {
	if s.seen.Valid && s.seen.Time.After(s.created) {
		return now.Sub(s.seen.Time)
	}
	return now.Sub(s.created)
}

func (s server) answers(now time.Time) bool {
	if s.gone {
		return false
	}
	switch s.connection {
	case "connected", "degraded", "connecting":
		return true
	}
	return s.seen.Valid && now.Sub(s.seen.Time) < answersWithin
}

// takesSetUp says whether a deploy to the server is admitted now. It is stricter
// than answers, and the same rule the orchestrator refuses a deploy by.
func (s server) takesSetUp(now time.Time) bool {
	return !s.gone && orchestrator.GuardRuntimeDeployEligible(controlplane.ServerRuntime{
		LifecycleState: s.lifecycle, ConnectionState: s.connection, HealthState: s.health, LastHeartbeatAt: timePointer(s.seen),
	}, now)
}

// facts are what the rows say about a home, read in one transaction.
type facts struct {
	modern, ownKey, serverKey, photosInPlan, hasStore, busy bool
	// nodeRef is the backup store node of the server being read ('' for single-
	// server homes, home-main or cloud-edge for Modern Homelab).
	nodeRef string
	// homeServerID is the home server recorded on stack_federation_links for a
	// Modern Homelab, used when its server or worker row is gone.
	homeServerID string
	// oldRelease: the StackKits release this home would be set up with cannot
	// read a copy yet. withRelease sets it.
	oldRelease bool
	// never and notNow say why kombify cannot order the server again. withServer
	// sets them.
	never, notNow    string
	name             string
	bucket, endpoint string
	copyState        string
	lastCopy, record sql.NullTime
	bytes            sql.NullInt64
	photos           []byte
	servers          []server // the newest first
	run              *run
	// change: the key of the copies is changing hands. bucket and endpoint are
	// then the former store, which still holds the copies.
	change *backupstore.KeyChange
	// earlier: only the Owner opens it, and its server has lost its key.
	earlier *backupstore.EarlierStore
	// start is about the server the home has now or gets. withStart sets it.
	start monthlyruntime.StartState
	// failedSetUps are the set-ups that failed during the open restore, the
	// newest first.
	failedSetUps []failedSetUp
}

type failedSetUp struct {
	jobID string
	at    time.Time
	error string
}

// retryPauses is the wait after each failed set-up of a restored home before the
// next one starts by itself: two more at once, then three with growing pauses.
// After the last one only the Owner, or a Homelab process started since (a new
// version), starts another.
var retryPauses = []time.Duration{0, 0, 5 * time.Minute, 15 * time.Minute, time.Hour}

// processStarted is when this process began. Set-ups that failed before do not
// stop a restore: a new version may have repaired the cause.
var processStarted = time.Now()

// automaticSetUp says whether the next set-up is due without the Owner.
func automaticSetUp(failed int, sinceLast time.Duration) bool {
	return failed == 0 || failed <= len(retryPauses) && sinceLast >= retryPauses[failed-1]
}

// setUp says how the set-up of the new server stands. A failure of bringing the
// data back waits for the Owner: every try opens the copy again. Otherwise the
// failed set-ups of this process decide. lastError is why the next one is not
// due, and stopped is what StoppedRestore tells the Owner: only Homelab's
// longest pause or their Continue is left.
func (f *facts) setUp(next *server, now time.Time) (due, stopped bool, lastError string) {
	if f.run.lastError != "" && f.run.serverID == next.id {
		return false, true, f.run.lastError
	}
	failed, last := 0, failedSetUp{}
	for _, one := range f.failedSetUps {
		if one.at.After(processStarted) && one.at.After(next.created) {
			if failed == 0 {
				last = one
			}
			failed++
		}
	}
	if automaticSetUp(failed, now.Sub(last.at)) {
		return true, false, ""
	}
	return false, failed >= len(retryPauses), errorText(errors.New(last.error))
}

type run struct {
	id, state, key, oldLease, oldServer, oldWorker, storeToken, lastError, serverID, jobID string
	copyAt, recordAt, created                                                              time.Time
	closed, tokenRevoked, opened, restored, wipeAfter                                      sql.NullTime
	bytes                                                                                  sql.NullInt64
	photos, result                                                                         []byte
	attempts                                                                               int
	order                                                                                  []byte
	orderError                                                                             string
}

func isModernNodeRef(nodeRef string) bool {
	return nodeRef == modernHomeNodeRef || nodeRef == modernCloudNodeRef
}

// resolveCopyNode resolves the backup store node_ref for home. Every other home
// has the empty one regardless of ServerID. A Modern Homelab defaults to
// home-main when ServerID is empty, takes the node the server was bound to at
// the setup, else the one its host name spells (same rule as
// ListInventoryBackupFacts), else the link of both servers when the server row
// is gone, and refuses any unknown ServerID.
func resolveCopyNode(ctx context.Context, tx *sql.Tx, home Home) (modern bool, nodeRef, homeServerID string, err error) {
	if err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(s.config_json #>> ARRAY[$3, 'stackkit'], '') = 'modern-homelab'
		FROM stacks s
		WHERE s.tenant_id = $1 AND s.id = $2 AND s.owner_subject_id = $4 AND s.deleted_at IS NULL
	`, home.TenantID, home.StackID, jobs.StackKitRolloutBindingResultField, home.OwnerID).Scan(&modern); err != nil {
		return false, "", "", fmt.Errorf("read the copies of the home: %w", err)
	}
	if !modern {
		return false, "", "", nil
	}
	var homeNodeRef, cloudServerID, cloudNodeRef string
	err = tx.QueryRowContext(ctx, `
		SELECT home_server_id, home_node_ref, cloud_server_id, cloud_node_ref
		FROM stack_federation_links
		WHERE tenant_id = $1 AND stack_id = $2
	`, home.TenantID, home.StackID).Scan(&homeServerID, &homeNodeRef, &cloudServerID, &cloudNodeRef)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, "", "", fmt.Errorf("read the federation link of the home: %w", err)
	}
	serverID := strings.TrimSpace(home.ServerID)
	if serverID == "" {
		return true, modernHomeNodeRef, homeServerID, nil
	}
	var bound string
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(NULLIF(btrim(v.metadata_json->>'spec_node_id'), ''), w.hostname, '')
		FROM servers v
		LEFT JOIN workers w ON w.id = v.worker_id AND w.tenant_id = v.tenant_id
		WHERE v.tenant_id = $1 AND v.stack_id = $2 AND v.id = $3
	`, home.TenantID, home.StackID, serverID).Scan(&bound)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, "", homeServerID, fmt.Errorf("read the server of the home: %w", err)
	}
	if bound = strings.TrimSpace(bound); isModernNodeRef(bound) {
		return true, bound, homeServerID, nil
	}
	if serverID == homeServerID && isModernNodeRef(homeNodeRef) {
		return true, homeNodeRef, homeServerID, nil
	}
	if serverID == cloudServerID && isModernNodeRef(cloudNodeRef) {
		return true, cloudNodeRef, homeServerID, nil
	}
	return true, "", homeServerID, ErrServerNotFound
}

func readFacts(ctx context.Context, tx *sql.Tx, home Home) (*facts, error) {
	modern, nodeRef, homeServerID, err := resolveCopyNode(ctx, tx, home)
	if err != nil {
		return nil, err
	}
	f := &facts{modern: modern, nodeRef: nodeRef, homeServerID: homeServerID}
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(b.owner_keeps_key, false), COALESCE(b.server_key, false), COALESCE(b.include_photos, false),
			`+planStateSQL+`,
			b.last_copy_at, b.home_record_at, b.last_copy_bytes, COALESCE(b.copy_photos, '[]'::jsonb),
			o.stack_id IS NOT NULL, COALESCE(o.bucket, ''), COALESCE(o.endpoint, ''),
			EXISTS (SELECT 1 FROM jobs j WHERE j.tenant_id = s.tenant_id AND j.stack_id = s.id
				AND j.type IN ('deploy', 'provision', 'destroy') AND j.state NOT IN ('completed', 'failed', 'cancelled')),
			s.name
		FROM stacks s
		LEFT JOIN stack_backup_schedules b ON b.tenant_id = s.tenant_id AND b.stack_id = s.id AND b.node_ref = $4
		LEFT JOIN stack_backup_stores o ON o.tenant_id = s.tenant_id AND o.stack_id = s.id AND o.node_ref = $4
			AND o.wiped_at IS NULL AND (o.wipe_after IS NULL OR o.wipe_after > now() + interval '1 day')
		WHERE s.tenant_id = $1 AND s.id = $2 AND s.owner_subject_id = $3 AND s.deleted_at IS NULL
	`, home.TenantID, home.StackID, home.OwnerID, nodeRef).Scan(&f.ownKey, &f.serverKey, &f.photosInPlan,
		&f.copyState, &f.lastCopy, &f.record, &f.bytes, &f.photos, &f.hasStore, &f.bucket, &f.endpoint, &f.busy, &f.name)
	if err != nil {
		return nil, fmt.Errorf("read the copies of the home: %w", err)
	}
	if f.servers, err = readServers(ctx, tx, home); err != nil {
		return nil, fmt.Errorf("read the servers of the home: %w", err)
	}
	r := &run{}
	err = tx.QueryRowContext(ctx, `
		SELECT r.id, r.state, r.idempotency_key, r.old_lease_id, r.old_server_id, COALESCE(v.worker_id, ''), r.store_token_id, r.last_error,
			r.server_id, r.job_id, r.copy_at, r.home_record_at, r.created_at, r.old_server_closed_at, r.store_token_revoked_at, r.opened_at,
			r.restored_at, r.store_wipe_after, r.copy_bytes, r.copy_photos, r.result, r.attempts, r.new_server, r.new_server_error
		FROM stack_home_restores r
		LEFT JOIN servers v ON v.tenant_id = r.tenant_id AND v.id = r.old_server_id
		WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.old_server_id <> '' ORDER BY (r.state = 'open') DESC, r.created_at DESC LIMIT 1
	`, home.TenantID, home.StackID).Scan(&r.id, &r.state, &r.key, &r.oldLease, &r.oldServer, &r.oldWorker, &r.storeToken, &r.lastError,
		&r.serverID, &r.jobID, &r.copyAt, &r.recordAt, &r.created, &r.closed, &r.tokenRevoked, &r.opened,
		&r.restored, &r.wipeAfter, &r.bytes, &r.photos, &r.result, &r.attempts, &r.order, &r.orderError)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, fmt.Errorf("read the restore of the home: %w", err)
	default:
		f.run = r
	}
	if r.state == stateOpen {
		if f.failedSetUps, err = readFailedSetUps(ctx, tx, home, r.created); err != nil {
			return nil, fmt.Errorf("read the set-ups of the restored home: %w", err)
		}
	}
	if f.change, err = backupstore.PendingKeyChange(ctx, tx, home.TenantID, home.StackID, f.nodeRef); err != nil {
		return nil, err
	}
	if f.change != nil {
		f.hasStore, f.bucket, f.endpoint = f.change.Kept, f.change.Bucket, f.change.Endpoint
		// The row of the change speaks of that store alone.
		f.lastCopy, f.record = sql.NullTime{Time: f.change.CopyAt, Valid: true}, sql.NullTime{Time: f.change.RecordAt, Valid: true}
		f.bytes, f.photos = f.change.Bytes, f.change.Photos
	}
	if f.earlier, err = backupstore.NewestEarlierStore(ctx, tx, home.TenantID, home.StackID, f.nodeRef); err != nil {
		return nil, err
	}
	return f, nil
}

func readFailedSetUps(ctx context.Context, tx *sql.Tx, home Home, since time.Time) ([]failedSetUp, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(completed_at, updated_at), COALESCE(NULLIF(error, ''), NULLIF(message, ''), 'The set-up of the restored home failed.')
		FROM jobs WHERE tenant_id = $1 AND stack_id = $2 AND type = 'deploy' AND state = 'failed' AND created_at >= $3
		ORDER BY 2 DESC LIMIT $4
	`, home.TenantID, home.StackID, since, len(retryPauses)+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var failed []failedSetUp
	for rows.Next() {
		var one failedSetUp
		if err := rows.Scan(&one.jobID, &one.at, &one.error); err != nil {
			return nil, err
		}
		failed = append(failed, one)
	}
	return failed, rows.Err()
}

func readServers(ctx context.Context, tx *sql.Tx, home Home) ([]server, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT v.id, COALESCE(v.lease_id, ''), COALESCE(v.worker_id, ''),
			COALESCE(NULLIF(btrim(v.metadata_json->>'spec_node_id'), ''), w.hostname, ''), v.name, v.lifecycle_state, v.connection_state, v.health_state, v.last_heartbeat_at,
			v.decommissioned_at IS NOT NULL OR v.lifecycle_state = 'decommissioned',
			v.metadata_json ? $3::text AND COALESCE(v.metadata_json -> $3::text ->> 'state', '') <> 'reinstated',
			v.desired_state = 'stopped', v.created_at,
			COALESCE(l.lease_json #>> ARRAY['metadata', $4::text], ''), COALESCE(o.status = 'failed' OR o.phase = 'failed', false)
		FROM servers v
		LEFT JOIN workers w ON w.id = v.worker_id AND w.tenant_id = v.tenant_id
		LEFT JOIN managed_runtime_server_slot_generations g ON g.tenant_id = v.tenant_id AND g.lease_id = v.lease_id
		LEFT JOIN techstack_vm_leases l ON l.tenant_id = v.tenant_id AND l.id = v.lease_id
		LEFT JOIN provider_operations o ON o.tenant_id = g.tenant_id AND o.operation_id = g.provision_operation_id
		WHERE v.tenant_id = $1 AND v.stack_id = $2 ORDER BY v.created_at DESC, v.id
	`, home.TenantID, home.StackID, monthlyruntime.BillingHoldMetadataKey, vmlease.MetadataHomeRestoreID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var servers []server
	for rows.Next() {
		var s server
		if err := rows.Scan(&s.id, &s.lease, &s.worker, &s.node, &s.name, &s.lifecycle, &s.connection, &s.health, &s.seen, &s.gone, &s.held, &s.off, &s.created,
			&s.restore, &s.createFailed); err != nil {
			return nil, err
		}
		servers = append(servers, s)
	}
	return servers, rows.Err()
}

// modernHomeServer returns the home server of a Modern Homelab, or a synthetic
// gone server when its server row is already absent while its copy exists.
func (f *facts) modernHomeServer() *server {
	for i := range f.servers {
		if f.servers[i].node == modernHomeNodeRef || (f.homeServerID != "" && f.servers[i].id == f.homeServerID) {
			return &f.servers[i]
		}
	}
	if f.homeServerID != "" || f.earlier != nil || (f.lastCopy.Valid && f.record.Valid && f.hasStore) {
		return &server{id: f.homeServerID, gone: true}
	}
	return nil
}

// lost is the server a restore replaces: the home's only one that is still
// listed, or else the one it had last.
func (f *facts) lost() (*server, string) {
	if f.modern {
		return f.modernHomeServer(), ReasonOwnHardware
	}
	var found *server
	present := 0
	for i := range f.servers {
		if !f.servers[i].gone {
			present++
			found = &f.servers[i]
		}
	}
	if present > 1 {
		return found, ReasonSeveralServers
	}
	if found == nil && len(f.servers) > 0 {
		found = &f.servers[0]
	}
	if f.serverKey || found == nil || found.lease == "" {
		return found, ReasonOwnHardware
	}
	return found, ""
}

// refusal says why a restore cannot start. The order is the one that helps the
// Owner most: what can never work comes before what may change.
func (f *facts) refusal(now time.Time) (lost *server, reason string) {
	lost, reason = f.lost()
	if f.modern {
		// When the home server of a Modern Homelab is lost and its copy exists,
		// surface owner_holds_key so HomeRestore offers the owner's access file.
		ownerOpens := f.earlier != nil || f.lastCopy.Valid && f.record.Valid && f.hasStore
		away := lost != nil && (lost.gone || !lost.off && !lost.answers(now) && lost.silentFor(now) >= lostAfter)
		if ownerOpens && away {
			return lost, ReasonOwnerHoldsKey
		}
		return lost, ReasonOwnHardware
	}
	if reason != "" {
		return lost, reason
	}
	// The Owner's own key is news once the server is lost and a copy is there to
	// open. Until then the state of the server says what helps.
	ownerOpens := f.ownKey && (f.earlier != nil || f.lastCopy.Valid && f.record.Valid && f.hasStore)
	away := lost.gone || !lost.off && !lost.answers(now) && !f.starting(now) && lost.silentFor(now) >= lostAfter
	switch {
	case f.run != nil && f.run.state == stateOpen:
		return lost, ReasonRestoreRunning
	case ownerOpens && away:
		return lost, ReasonOwnerHoldsKey
	case f.never != "":
		return lost, f.never
	case lost.held:
		return lost, ReasonSubscriptionPaused
	case !lost.gone && lost.off:
		return lost, ReasonServerSwitchedOff
	case lost.answers(now):
		return lost, ReasonOldServerAnswers
	case !lost.gone && f.starting(now):
		return lost, ReasonServerStarting
	case !lost.gone && lost.silentFor(now) < lostAfter:
		return lost, ReasonServerRecentlySeen
	case f.run != nil && f.run.state == stateEnded && !f.lastCopy.Valid:
		return lost, ReasonNoCopy // also after a new plan: that copy does not come back
	case planStops(f.copyState) != "":
		return lost, planStops(f.copyState)
	case !f.lastCopy.Valid || !f.hasStore:
		return lost, ReasonNoCopy
	case !f.record.Valid:
		return lost, ReasonCopyWithoutRecord
	case f.ownKey: // whatever else holds, kombify never starts with this key
		return lost, ReasonOwnerHoldsKey
	case f.busy:
		return lost, ReasonServerSetupRunning
	case f.notNow != "":
		return lost, f.notNow
	case f.oldRelease:
		return lost, ReasonReleaseTooOld
	}
	return lost, ""
}

// withServer asks whether kombify could order the present server once more. It
// reads only what Homelab recorded and changes nothing.
func (s *Service) withServer(ctx context.Context, home Home, f *facts) {
	lost, reason := f.lost()
	if s.runtime == nil || reason != "" || f.run != nil && f.run.state == stateOpen {
		return
	}
	_, err := s.runtime.ReplacementIntent(ctx, monthlyruntime.RecreateRequest{TenantID: home.TenantID, UserID: home.OwnerID, LeaseID: vmlease.LeaseID(lost.lease)})
	switch {
	case err == nil:
	case errors.Is(err, monthlyruntime.ErrCustomerOperatedRuntime):
		f.never = ReasonOwnHardware
	case errors.Is(err, monthlyruntime.ErrRecreateNotReady):
		f.notNow = ReasonServerSetupRunning
	case errors.Is(err, monthlyruntime.ErrBillingSuspended):
		f.notNow = ReasonSubscriptionPaused
	case errors.Is(err, monthlyruntime.ErrCleanupReadbackUnavailable):
		f.notNow = ReasonRestoreNotConfigured
	default:
		slog.WarnContext(ctx, "home_restore_server_not_replaceable", "stack_id", home.StackID, "error", err)
		f.never = ReasonNotReplaceable
	}
}

// withStart asks about starting the silent server of the home: the present one,
// or the new one of an open restore.
func (s *Service) withStart(ctx context.Context, home Home, f *facts) {
	if s.runtime == nil {
		return
	}
	silent, _ := f.lost()
	lives := (*server).answers
	if f.run != nil && f.run.state == stateOpen {
		// progressWithServer asks for a start as soon as it takes no set-up.
		silent, lives = f.newServer(), (*server).takesSetUp
	}
	if silent == nil || silent.gone || silent.lease == "" || silent.createFailed || !silent.off && lives(silent, time.Now()) {
		return
	}
	// "failed" is also a server that was delivered and went silent too early.
	if silent.lifecycle != "active" && silent.lifecycle != string(serverregistry.LifecycleFailed) {
		return
	}
	f.start = s.runtime.StartState(ctx, home.TenantID, home.OwnerID, vmlease.LeaseID(silent.lease))
}

// starting: the server was started moments ago and may still be booting.
func (f *facts) starting(now time.Time) bool {
	return !f.start.LastAt.IsZero() && now.Sub(f.start.LastAt) < bootTime
}

// withRelease checks the release a deploy of this home would use now, the same
// one the job judges again.
func (s *Service) withRelease(ctx context.Context, home Home, fresh bool, f *facts) {
	f.oldRelease = !s.releaseAtLeast(ctx, home, fresh, stackkitcommand.MinHomeRestoreRelease)
}

func (s *Service) releaseAtLeast(ctx context.Context, home Home, fresh bool, minimum string) bool {
	if s.release == nil {
		return false
	}
	version, err := s.release(ctx, home.TenantID, home.StackID, fresh)
	if err != nil {
		slog.WarnContext(ctx, "home_restore_release_unreadable", "stack_id", home.StackID, "error", err)
	}
	return err == nil && stackkitcommand.ReleaseAtLeast(version, minimum)
}

func (s *Service) facts(ctx context.Context, home Home) (f *facts, err error) {
	err = s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) (err error) {
		f, err = readFacts(ctx, tx, home)
		return err
	})
	return f, err
}

// Read returns the preview of a home's restore, or its progress.
func (s *Service) Read(ctx context.Context, home Home) (*View, error) {
	f, err := s.facts(ctx, home)
	if err != nil {
		return nil, err
	}
	s.withStart(ctx, home, f)
	if f.run != nil && f.run.state == stateOpen {
		s.open.add(home)
	} else {
		s.withServer(ctx, home, f)
		s.withRelease(ctx, home, false, f)
	}
	return s.view(f, home)
}

// AlwaysShown reports whether the home needs its answer even where restores are
// not offered: a restore is open, or the server is lost and only the Owner can
// open the copies. That Owner chose the key without the offer, and the answer
// is their way to the access file once the server is off every list.
func (s *Service) AlwaysShown(ctx context.Context, home Home) (bool, error) {
	f, err := s.facts(ctx, home)
	if err != nil {
		return false, err
	}
	_, reason := f.refusal(time.Now())
	return f.run != nil && f.run.state == stateOpen || reason == ReasonOwnerHoldsKey, nil
}

// Start begins the restore the Owner saw as of copyAt and cuts the old server
// off. Everything that can refuse is asked first: the state of the home, whether
// kombify can order the server again, the StackKits release and whether the copy
// can be read. Only then does the home let go of its store and its server. While
// a restore is open, a request for the same copy continues that one, whatever
// its key.
func (s *Service) Start(ctx context.Context, home Home, idempotencyKey string, copyAt time.Time) (*View, error) {
	if s.runtime == nil {
		return nil, &Refusal{Reason: ReasonRestoreNotConfigured}
	}
	f, err := s.facts(ctx, home)
	if err != nil {
		return nil, err
	}
	if started, err := f.started(idempotencyKey, copyAt); err != nil {
		return nil, err
	} else if started {
		return s.resume(ctx, home, f)
	}
	s.withStart(ctx, home, f)
	s.withServer(ctx, home, f)
	s.withRelease(ctx, home, true, f)
	if err := f.startable(copyAt); err != nil {
		return nil, err
	}
	lost, _ := f.lost()
	if err := s.orderable(ctx, home, f, lost); err != nil {
		return nil, err
	}
	checked := *f
	if err := s.copyReadable(ctx, f.bucket, f.endpoint); err != nil {
		return nil, err
	}
	if f.change != nil {
		if err := s.closeFormerStore(ctx, home, f.change); err != nil {
			return nil, err
		}
	}
	if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) (err error) {
		// Two starts at the same time are one after the other, and what was true
		// before the copy was asked has to be true still.
		if _, err = lockHome(ctx, tx, home); err != nil {
			return err
		}
		if f, err = readFacts(ctx, tx, home); err != nil {
			return err
		}
		f.oldRelease, f.never, f.notNow, f.start = checked.oldRelease, checked.never, checked.notNow, checked.start
		if started, err := f.started(idempotencyKey, copyAt); err != nil || started {
			return err
		}
		if err = f.startable(copyAt); err != nil {
			return err
		}
		now, _ := f.lost()
		// A change of the key that began, ended or was not closed above: the next
		// try looks at the home again.
		if f.bucket != checked.bucket || f.endpoint != checked.endpoint || now.lease != lost.lease ||
			(f.change == nil) != (checked.change == nil) || f.change != nil && (f.change.ID != checked.change.ID || !f.change.TokenRevoked) {
			return &Refusal{Reason: ReasonCopyChanged}
		}
		if f.change != nil {
			// The home comes back from the copies there are: under the key of kombify.
			if err = backupstore.CancelKeyChange(ctx, tx, home.TenantID, home.StackID, f.change, time.Now()); err != nil {
				return err
			}
		}
		if err = begin(ctx, tx, home, idempotencyKey, f, now); err != nil {
			return err
		}
		f, err = readFacts(ctx, tx, home)
		return err
	}); err != nil {
		return nil, err
	}
	return s.resume(ctx, home, f)
}

// Continue goes on with the open restore of this home and never starts one.
func (s *Service) Continue(ctx context.Context, home Home, copyAt time.Time) (*View, error) {
	f, err := s.facts(ctx, home)
	switch {
	case err != nil:
		return nil, err
	case f.run != nil && f.run.state == stateEnded:
		return nil, &Refusal{Reason: ReasonNoCopy}
	case s.runtime == nil || f.run == nil || f.run.state != stateOpen:
		return nil, &Refusal{Reason: ReasonRestoreNotConfigured}
	case !copyAt.Equal(f.run.recordAt):
		return nil, &Refusal{Reason: ReasonCopyChanged}
	}
	return s.resume(ctx, home, f)
}

// startable refuses a start the state of the home does not allow, or one from
// another copy than the Owner saw.
func (f *facts) startable(copyAt time.Time) error {
	if _, reason := f.refusal(time.Now()); reason != "" {
		return &Refusal{Reason: reason}
	}
	if !copyAt.Equal(f.record.Time) {
		return &Refusal{Reason: ReasonCopyChanged}
	}
	return nil
}

// started reports a restore this request belongs to: the open one, or the one
// the same key started. Another copy than that restore takes is refused.
func (f *facts) started(idempotencyKey string, copyAt time.Time) (bool, error) {
	if f.run == nil || f.run.state != stateOpen && f.run.key != idempotencyKey {
		return false, nil
	}
	if !copyAt.Equal(f.run.recordAt) {
		return false, &Refusal{Reason: ReasonCopyChanged}
	}
	return true, nil
}

// resume takes the next step of a started restore now instead of at the next
// sweep, and gives up a new server that has been silent as long as a lost one.
func (s *Service) resume(ctx context.Context, home Home, f *facts) (*View, error) {
	if f.run.state != stateOpen {
		return s.view(f, home)
	}
	s.open.add(home)
	// A closed browser does not leave half a cut-off.
	step, cancel := context.WithTimeout(context.WithoutCancel(ctx), cutOffWait)
	defer cancel()
	if err := s.advance(step, home.TenantID, home.StackID, true); err != nil {
		return nil, err
	}
	return s.Read(ctx, home)
}

// copyReadable proves that the store of the home can be read and is not empty,
// the same way the restore reads it later: with a read-only access of its own.
// It lists one name and opens nothing, the key of the copies has no part in it.
func (s *Service) copyReadable(ctx context.Context, bucket, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, copyCheckWait)
	defer cancel()
	access, err := s.provider.IssueReadAccess(ctx, bucket, endpoint, copyCheckLifetime)
	if err == nil {
		defer func() {
			revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := s.provider.RevokeToken(revokeCtx, access.TokenID); err != nil {
				// The provider ends it by itself after copyCheckLifetime.
				slog.WarnContext(ctx, "home_restore_check_access_not_revoked", "error", err)
			}
		}()
		err = backupstore.AwaitReadAccess(ctx, bucket, endpoint, access)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, backupstore.ErrStoreEmpty):
		return &Refusal{Reason: ReasonNoCopy}
	default:
		slog.WarnContext(ctx, "home_restore_copy_not_readable", "bucket", bucket, "error", err)
		return &Refusal{Reason: ReasonCopyNotReadable}
	}
}

// begin moves the store of the lost server from the home to the restore. The
// home's next store is a new one with a new key, so nothing the lost server
// still holds opens what comes after it.
func begin(ctx context.Context, tx *sql.Tx, home Home, idempotencyKey string, f *facts, lost *server) error {
	var generation int
	if err := tx.QueryRowContext(ctx, `SELECT generation FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' FOR UPDATE`,
		home.TenantID, home.StackID).Scan(&generation); err != nil {
		return fmt.Errorf("read the store of the home: %w", err)
	}
	next, err := backupstore.NextStoreGeneration(ctx, tx, home.TenantID, home.StackID)
	if err != nil {
		return err
	}
	if err := exactlyOne(tx.ExecContext(ctx, `
		INSERT INTO stack_home_restores (id, tenant_id, stack_id, node_ref, idempotency_key, old_lease_id, old_server_id, copy_at, home_record_at,
			copy_bytes, copy_photos, store_ref, store_bucket, store_endpoint, store_password_enc, store_token_id, store_token_revoked_at, new_server_next_at)
		SELECT $3, b.tenant_id, b.stack_id, b.node_ref, $4, $5, $6, b.last_copy_at, b.home_record_at,
			b.last_copy_bytes, b.copy_photos, $7, o.bucket, o.endpoint, o.kopia_repo_password_enc, o.token_id, o.token_revoked_at, now()
		FROM stack_backup_schedules b JOIN stack_backup_stores o ON o.tenant_id = b.tenant_id AND o.stack_id = b.stack_id AND o.node_ref = b.node_ref
		WHERE b.tenant_id = $1 AND b.stack_id = $2 AND b.node_ref = ''
	`, home.TenantID, home.StackID, uuid.NewString(), idempotencyKey, lost.lease, lost.id, backupstore.StoreRef(home.StackID, generation))); err != nil {
		return fmt.Errorf("record the restore: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET generation = $3 WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
		home.TenantID, home.StackID, next); err != nil {
		return fmt.Errorf("give the home a new store: %w", err)
	}
	for _, statement := range []string{
		`UPDATE stack_backup_stores SET wiped_at = now(), token_revoked_at = now(), wipe_after = NULL,
			custody_attestation_evidence = NULL, attested_at = NULL,
			recipient_owner_public_key = NULL, recipient_owner_key_id = NULL, recipient_fingerprint = NULL, recipient_generation = NULL,
			recipient_site_ref = NULL, recipient_node_ref = NULL, recipient_pinned_at = NULL,
			node_backup_target_ref = NULL, node_custody_attestation_ref = NULL, node_binding_recorded_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
		`UPDATE stack_backup_schedules SET copy_job_id = '', copy_running_since = NULL, first_copy_at = NULL, last_copy_at = NULL,
			last_copy_bytes = NULL, copy_failed_at = NULL, copy_error = '', copy_photos = '[]'::jsonb, recovery_key = '', home_record_at = NULL,
			next_due_at = now() + interval '365 days'
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
		// The home has no server now; its next rollout is a first one.
		`UPDATE stacks SET status = 'pending', updated_at = now() WHERE tenant_id = $1 AND id = $2 AND status IN ('running', 'provisioning', 'error')`,
	} {
		if _, err := tx.ExecContext(ctx, statement, home.TenantID, home.StackID); err != nil {
			return fmt.Errorf("detach the lost server from the home: %w", err)
		}
	}
	return nil
}

// cutOff takes the old server's store key, its Homelab credential and its
// addresses away and has the provider remove it. Every step may be repeated.
// Until all of them are done no deploy carries the restore out.
func (s *Service) cutOff(ctx context.Context, home Home, r *run) (closed bool, err error) {
	message := errorText(s.closeOldServer(ctx, home, r))
	err = s.withTenant(context.WithoutCancel(ctx), home.TenantID, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `UPDATE stack_home_restores SET last_error = $3,
			old_server_closed_at = CASE WHEN $3 = '' THEN COALESCE(old_server_closed_at, now()) ELSE old_server_closed_at END
			WHERE tenant_id = $1 AND id = $2 AND state = 'open'`, home.TenantID, r.id, message)
		return execErr
	})
	// The view shows an unfinished cut-off with its error and the way on.
	return message == "", err
}

// errorText is an error as it may be kept and shown.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	message := secrets.Redact(err.Error())
	return strings.ToValidUTF8(message[:min(len(message), maximumError)], "")
}

func (s *Service) closeOldServer(ctx context.Context, home Home, r *run) error {
	if !r.tokenRevoked.Valid {
		if err := s.provider.RevokeToken(ctx, r.storeToken); err != nil {
			return fmt.Errorf("end the old server's access to the copies: %w", err)
		}
		if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET store_token_revoked_at = now() WHERE tenant_id = $1 AND id = $2`, home.TenantID, r.id)
			return err
		}); err != nil {
			return err
		}
	}
	worker := r.oldWorker
	if worker == "" {
		worker = runtimeidentity.LeaseRuntimeAgentID(home.TenantID, r.oldLease)
	}
	if err := s.guards.RevokeGuardAccess(ctx, home.TenantID, worker, time.Now()); err != nil {
		return fmt.Errorf("end the old server's access to Homelab: %w", err)
	}
	lease := vmlease.LeaseID(r.oldLease)
	status, err := s.runtime.CleanupStatus(ctx, home.TenantID, home.OwnerID, lease)
	if err != nil {
		return fmt.Errorf("read the state of the old server: %w", err)
	}
	if status.Lease.DesiredTerminal && status.ProviderOperation.Found && removalFailure(status) == "" {
		return nil // its removal runs already or is done
	}
	if _, err := s.runtime.Action(ctx, monthlyruntime.ActionRequest{TenantID: home.TenantID, UserID: home.OwnerID, LeaseID: lease,
		Action: serverruntime.RuntimeActionDecommission, Force: true}); err != nil {
		return fmt.Errorf("remove the old server: %w", err)
	}
	return nil
}

// removalFailure names why the provider's removal of a server ended without
// proof that the server is gone. It is empty while the removal runs and once it
// is proven.
func removalFailure(status *monthlyruntime.CleanupReadback) string {
	operation := status.ProviderOperation
	if !operation.Found || !operation.Terminal || operation.FailureReasonCode == "" && operation.AbsenceEvidenceRef != "" {
		return ""
	}
	if operation.FailureReasonCode == "" {
		return "provider.absence_unproven"
	}
	return operation.FailureReasonCode
}

// view builds what the Owner sees from the rows.
func (s *Service) view(f *facts, home Home) (*View, error) {
	now := time.Now()
	view := &View{Phase: PhaseNone, ComesBack: []string{}, StaysAway: []string{}, Photos: []photoView{}}
	lost, reason := f.refusal(now)
	view.Available, view.Reason = reason == "", reason
	if s.runtime == nil {
		view.Available, view.Reason = false, ReasonRestoreNotConfigured
	}
	if f.ownKey || f.serverKey || f.modern || reason == ReasonOwnHardware {
		view.KeyHolder = keyHeldByOwner
	} else {
		view.KeyHolder = keyHeldByKombify
	}
	if lost != nil {
		view.Server = serverView(*lost, now)
		if f.start.Possible && !f.starting(now) && reason != ReasonOwnHardware && reason != ReasonRestoreRunning {
			view.Restart = restart(*lost)
		}
	}
	copyAt, recordAt, bytes, photos := f.lastCopy, f.record, f.bytes, f.photos
	if f.run != nil && f.run.state == stateOpen {
		copyAt, recordAt = sql.NullTime{Time: f.run.copyAt, Valid: true}, sql.NullTime{Time: f.run.recordAt, Valid: true}
		bytes, photos = f.run.bytes, f.run.photos
		view.Server = &ServerView{ServerID: f.run.oldServer, LeaseID: f.run.oldLease}
		for _, candidate := range f.servers {
			if candidate.id == f.run.oldServer {
				view.Server = serverView(candidate, now)
			}
		}
	}
	if recordAt.Valid {
		view.Copy = &CopyView{At: recordAt.Time.UTC(), LastAt: timePointer(copyAt)}
		if bytes.Valid {
			view.Copy.SizeBytes = &bytes.Int64
		}
	}
	if view.Copy != nil && view.KeyHolder == keyHeldByKombify {
		view.ComesBack = []string{"app_data", "settings", "accounts_and_passkeys", "addresses"}
		view.StaysAway = []string{"changes_since_copy", "device_connections", "member_access", "recovery_code", "own_changes_on_server"}
		var err error
		if view.Photos, err = photoViews(photos, f.photosInPlan); err != nil {
			return nil, err
		}
	}
	if f.run == nil || f.run.state == stateEnded {
		return view, nil
	}
	s.progress(home, f, view, now)
	return view, nil
}

func serverView(s server, now time.Time) *ServerView {
	return &ServerView{ServerID: s.id, LeaseID: s.lease, Name: s.name, Answers: s.answers(now), Gone: s.gone, SwitchedOff: !s.gone && s.off, LastSeenAt: timePointer(s.seen)}
}

func restart(s server) *ActionView {
	return &ActionView{Action: "start_server", Method: "POST", Path: "/api/v1/monthly-runtimes/" + s.lease + "/start", Body: map[string]any{}}
}

func photoViews(raw []byte, inPlan bool) ([]photoView, error) {
	var libraries []struct {
		App   string    `json:"app"`
		State string    `json:"state"`
		Time  time.Time `json:"time"`
	}
	if err := json.Unmarshal(raw, &libraries); err != nil {
		return nil, fmt.Errorf("decode the photo copies of the home: %w", err)
	}
	views := make([]photoView, 0, len(libraries))
	for _, library := range libraries {
		photo := photoView{App: library.App, ComesBack: !library.Time.IsZero()}
		switch {
		case photo.ComesBack:
		case !inPlan:
			photo.Reason = "not_in_plan"
		default:
			photo.Reason = "no_copy_yet"
		}
		views = append(views, photo)
	}
	return views, nil
}

// progress says where a started restore is and which request continues it.
// Homelab removes the old server, orders the new one and tries again by itself;
// a request appears where the Owner can do more than wait.
func (s *Service) progress(home Home, f *facts, view *View, now time.Time) {
	r := f.run
	view.Restore = &RunView{ID: r.id, StartedAt: r.created.UTC(), Attempts: r.attempts, OpenedAt: timePointer(r.opened), ServerID: r.serverID,
		LastError: r.lastError, RestoredAt: timePointer(r.restored), OldCopyKeptUntil: timePointer(r.wipeAfter)}
	if len(r.result) > len("{}") {
		view.Restore.Result = json.RawMessage(r.result)
	}
	if r.state != stateOpen {
		view.Phase = PhaseRestored
		return
	}
	view.Reason = "" // from here on only what the restore lacks
	again := &ActionView{Action: "continue", Method: "POST", Path: "/api/v1/stacks/" + home.StackID + "/home-restore",
		Body: map[string]any{"confirmed": true, "copy_at": r.recordAt.UTC().Format(time.RFC3339Nano)}}
	if !r.closed.Valid {
		view.Phase, view.NextAction = PhaseClosingOldServer, again
		return
	}
	o := readOrder(r.order)
	next := f.newServer()
	if reason := f.unpaid(); next == nil && o.Waiting != "" {
		view.Reason = o.Waiting
	} else if reason != "" && !f.busy {
		view.Reason = reason
	}
	if next != nil {
		f.progressWithServer(home, view, next, again, now)
		return
	}
	view.Phase = PhaseRemovingOldServer
	if o.Request != nil || o.LeaseID != "" {
		view.Phase = PhaseServerNeeded
	}
	switch {
	case f.busy:
	case o.Waiting == ReasonServerLimit: // Homelab orders once the limit allows it
	case o.Waiting != "" || planStops(f.copyState) != "":
		view.NextAction = again // reads the plan now
	case view.Reason != "":
	case r.orderError != "":
		view.Restore.LastError, view.NextAction = r.orderError, again
	}
}

// progressWithServer is progress once the home has its new server. It offers a
// request only while Homelab would accept it: a deploy is refused at once unless
// the server takes one now.
func (f *facts) progressWithServer(home Home, view *View, next *server, again *ActionView, now time.Time) {
	view.Restore.ServerID, view.Restore.LeaseID = next.id, next.lease
	// An error appears only where Homelab waits with the next set-up or stopped.
	view.Restore.LastError = ""
	switch {
	case f.busy:
		view.Phase = PhaseRestoring
		if !f.run.opened.Valid && !next.answers(now) {
			view.Phase = PhaseStartingServer
		}
		return
	case next.takesSetUp(now):
		view.Phase = PhaseReady
		due, _, lastError := f.setUp(next, now)
		if due {
			lastError = f.run.orderError // the set-up could not be started
		}
		view.Restore.LastError = lastError
		if lastError != "" && f.unpaid() == "" {
			view.NextAction = &ActionView{Action: "restore", Method: "POST", Path: "/api/v1/stacks/" + home.StackID + "/deploy", Body: map[string]any{}}
		}
	default:
		view.Phase = PhaseStartingServer
		f.progressWithoutAnswer(view, next, again, now)
	}
	if planStops(f.copyState) != "" {
		view.NextAction = again // reads the plan now
	}
}

// progressWithoutAnswer says what helps while the new server takes no set-up.
// Homelab goes on by itself once it does, unless the set-up has stopped: then
// the Owner reads what it waits for, and gets a request only if one helps now.
func (f *facts) progressWithoutAnswer(view *View, next *server, again *ActionView, now time.Time) {
	_, stopped, lastError := f.setUp(next, now)
	starting, silent := f.starting(now), next.silentFor(now) >= lostAfter
	waitsFor := ""
	switch {
	case next.off:
		waitsFor = ReasonServerSwitchedOff
		if f.start.Possible && !starting {
			view.NextAction = restart(*next)
		}
	case f.run.orderError != "":
		lastError, stopped, view.NextAction = f.run.orderError, true, again
	case starting:
		if stopped {
			waitsFor, stopped = ReasonServerStarting, false
		}
	case silent && f.ordered(next) && !next.answers(now) && !next.held:
		view.NextAction = again // orders another one
	case silent || stopped:
		if !silent {
			waitsFor = ReasonServerRecentlySeen
		}
		if f.start.Possible {
			view.NextAction = restart(*next) // of a server the Owner added, they decide
		}
	}
	if stopped {
		view.Restore.LastError = lastError
	}
	if view.Reason == "" { // what the plan lacks comes first
		view.Reason = waitsFor
	}
}

// unpaid says what the plan lacks as far as the last hourly look at it knows.
// mayOrder decides about an order; this only tells the Owner early.
func (f *facts) unpaid() string {
	for _, s := range f.servers {
		if s.held && (!s.gone || s.id == f.run.oldServer && readOrder(f.run.order).Request == nil) {
			return ReasonSubscriptionPaused
		}
	}
	return planStops(f.copyState)
}

// ordered says whether this restore itself ordered the server: the order left
// its mark in the lease. A server without it is the Owner's and is never given
// back, wherever it stands and whatever became of an order.
func (f *facts) ordered(s *server) bool {
	return f.run != nil && s.restore != "" && s.restore == f.run.id
}

// failed says whether an order of this restore ended without a server.
func (f *facts) failed(s *server, now time.Time) bool {
	return s.createFailed && !s.answers(now) && f.ordered(s)
}

// newServer is the server that takes the place of the lost one, once there is one.
func (f *facts) newServer() *server {
	for i := range f.servers {
		if s := &f.servers[i]; s.id != f.run.oldServer && s.lease != "" && !s.gone && s.lifecycle != "decommissioning" && !f.failed(s, time.Now()) {
			return s
		}
	}
	return nil
}

// failedServer is the ordered server whose creation ended without one. It keeps
// its place until it is given back.
func (f *facts) failedServer() *server {
	for i := range f.servers {
		if s := &f.servers[i]; s.id != f.run.oldServer && !s.gone && s.lifecycle != "decommissioning" && f.failed(s, time.Now()) {
			return s
		}
	}
	return nil
}

func timePointer(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	at := value.Time.UTC()
	return &at
}
