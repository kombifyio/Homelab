package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrAppliedStateNotProvisioned reports that migration 210 has not created
// stack_applied_states yet. Nothing can be recorded or read then: the writer
// skips (no row exists that a missed write could leave wrong) and the read
// answers unavailable.
var ErrAppliedStateNotProvisioned = errors.New("controlplane: applied-state record is not provisioned")

func appliedStateError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		return ErrAppliedStateNotProvisioned
	}
	return err
}

// Applied-state statuses of one node of a kit deployment (migration 210).
const (
	AppliedStateStatusVerified   = "verified"
	AppliedStateStatusUnverified = "unverified"
)

// AppliedWorkload is one workload the last verified Apply placed on a node.
// UseCase and Alternative are set only when the use-case catalog of the same
// StackKits release resolves the applied module; Resolution says why not.
type AppliedWorkload struct {
	WorkloadRef string   `json:"workload_ref"`
	UseCase     string   `json:"use_case,omitempty"`
	Alternative string   `json:"alternative,omitempty"`
	ModuleRefs  []string `json:"module_refs"`
	State       string   `json:"state"`
	Resolution  string   `json:"resolution"`
}

// AppliedRelease is the StackKits release that produced a verified result.
type AppliedRelease struct {
	Version       string `json:"version"`
	ArchiveSHA256 string `json:"archive_sha256,omitempty"`
	IndexSHA256   string `json:"release_index_sha256,omitempty"`
	Edition       string `json:"-"`
}

// StackAppliedState is one row of stack_applied_states: what the last
// verified Apply installed on one node, or that a later change left it
// unverified.
type StackAppliedState struct {
	TenantID        string
	StackID         string
	NodeRef         string
	ServerID        string
	Generation      int64
	Status          string
	ReasonCode      string
	Release         AppliedRelease
	PlanHash        string
	ApplyResultHash string
	AppliedAt       *time.Time
	VerifiedAt      *time.Time
	CheckedAt       *time.Time
	Workloads       []AppliedWorkload
	SourceJobID     string
	SourceOperation string
	ObservedAt      time.Time
}

// AppliedStateVerification records a verified Apply. NodeWorkloads holds the
// workloads per node and ServerIDs the server that holds each node now (a node
// without one is recorded without a server, which the read refuses).
// ScopeNodeRef names the one node a node-scoped job ran on (its row is written
// even when no workload was placed there). An empty ScopeNodeRef means the
// result covers the whole deployment: every other row of the deployment
// becomes unverified. OnlyNode says the deployment has one server and one node: rows
// under other names (older versions used the server's host name) are about the
// same node, so this newer proof replaces them. FromVerify marks a Verify of persisted Apply evidence:
// it only re-verifies an existing row whose recorded release equals Release,
// because the Verify names its own release, not the one that applied. After an
// update or a way back the row names none, and the Verify's release fills it.
type AppliedStateVerification struct {
	SourceCommandID string
	TenantID        string
	StackID         string
	ScopeNodeRef    string
	SourceAgentID   string
	NodeWorkloads   map[string][]AppliedWorkload
	ServerIDs       map[string]string
	Release         AppliedRelease
	PlanHash        string
	ApplyResultHash string
	AppliedAt       *time.Time
	OnlyNode        bool
	FromVerify      bool
	SourceJobID     string
	SourceOperation string
	ObservedAt      time.Time
}

// AppliedStateInvalidation marks rows unverified after a lifecycle change or
// a detected drift. An empty NodeRef invalidates every row of the deployment;
// a NodeRef writes that node's row even when none existed. Release is the
// release the changing typed operation ran with on the node, empty when it is
// not known (the row then keeps none).
type AppliedStateInvalidation struct {
	TenantID        string
	StackID         string
	NodeRef         string
	ReasonCode      string
	Release         AppliedRelease
	SourceJobID     string
	SourceOperation string
	ObservedAt      time.Time
}

// AppliedStateConfirmation records a clean drift check that started at
// CheckedAt, of NodeRef or (empty) of the whole deployment. It refreshes
// checked_at of verified rows verified before it and never changes the
// generation.
type AppliedStateConfirmation struct {
	TenantID  string
	StackID   string
	NodeRef   string
	CheckedAt time.Time
}

// AppliedStateWriter is the terminal-job observer's side of the record.
type AppliedStateWriter interface {
	RecordAppliedStateVerification(ctx context.Context, verification AppliedStateVerification) error
	RecordAppliedStateInvalidation(ctx context.Context, invalidation AppliedStateInvalidation) error
	RecordAppliedStateConfirmation(ctx context.Context, confirmation AppliedStateConfirmation) error
}

// AppliedStateReader is the server route's side of the record.
type AppliedStateReader interface {
	ListStackAppliedStates(ctx context.Context, tenantID, stackID string) ([]StackAppliedState, error)
	// StackChangeSince returns the newest job that can change what nodeRef
	// of the deployment runs, with its state, or "" when there is none. It
	// counts a job that started after since, still runs, or ended after since
	// without being the source of a row of the deployment (a typed lifecycle
	// job only for its own node, for the agent of the server that holds the
	// node (its job may name the host instead) or when it names none, and for
	// every node when nodeRef is empty; never an operation in unchanged, a
	// refusal whose reason is in unchanged, or a change of the home's address
	// that left it as it was),
	// a drift check after since that found drift, any unfinished
	// destroy, and jobs that name the deployment as an execution target
	// (a relocation into it). It covers what the terminal observer cannot
	// have recorded: a running job, and a job that ended without reaching the
	// observer (abandoned or reclaimed after its process died).
	StackChangeSince(ctx context.Context, tenantID, stackID, nodeRef string, since time.Time, unchanged []string) (jobID, state string, err error)
}

const appliedStateColumns = `tenant_id, stack_id, node_ref, COALESCE(server_id, ''), generation, status, COALESCE(reason_code, ''),
	COALESCE(release_version, ''), COALESCE(release_archive_sha256, ''), COALESCE(release_index_sha256, ''),
	COALESCE(CASE WHEN (release_version, release_archive_sha256, release_index_sha256) =
		(release_edition_binding->>0, release_edition_binding->>1, release_edition_binding->>2)
		THEN release_edition_binding->>3 END, ''),
	COALESCE(plan_hash, ''), COALESCE(apply_result_hash, ''), applied_at, verified_at, checked_at,
	workloads::text, source_job_id, source_operation, observed_at`

// appliedStateNewer is the write guard of every upsert: the same job never
// writes twice and an older job never replaces a newer row.
const appliedStateNewer = `stack_applied_states.source_job_id IS DISTINCT FROM EXCLUDED.source_job_id
	AND stack_applied_states.observed_at <= EXCLUDED.observed_at`

func (s *PostgresStore) RecordAppliedStateVerification(ctx context.Context, v AppliedStateVerification) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, stackID, jobID := strings.TrimSpace(v.TenantID), strings.TrimSpace(v.StackID), strings.TrimSpace(v.SourceJobID)
	if tenantID == "" || stackID == "" || jobID == "" || strings.TrimSpace(v.ApplyResultHash) == "" || v.ObservedAt.IsZero() {
		return fmt.Errorf("controlplane: applied-state verification requires tenant, deployment, job, result hash and time")
	}
	nodes := map[string][]AppliedWorkload{}
	for nodeRef, workloads := range v.NodeWorkloads {
		if nodeRef = strings.TrimSpace(nodeRef); nodeRef != "" {
			nodes[nodeRef] = append(nodes[nodeRef], workloads...)
		}
	}
	scope := strings.TrimSpace(v.ScopeNodeRef)
	if scope != "" {
		nodes = map[string][]AppliedWorkload{scope: nodes[scope]}
	}
	if len(nodes) == 0 {
		return fmt.Errorf("controlplane: applied-state verification names no node")
	}
	if v.FromVerify && (scope == "" || strings.TrimSpace(v.Release.Version) == "") {
		return fmt.Errorf("controlplane: a Verify re-verifies one node under its release")
	}
	editionBinding := ""
	if (v.Release.Edition == "public" || v.Release.Edition == "private") && v.Release.Version != "" && v.Release.ArchiveSHA256 != "" && v.Release.IndexSHA256 != "" {
		raw, err := json.Marshal([4]string{v.Release.Version, v.Release.ArchiveSHA256, v.Release.IndexSHA256, v.Release.Edition})
		if err != nil {
			return err
		}
		editionBinding = string(raw)
	}
	now := v.ObservedAt.UTC()
	return appliedStateError(s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		refs := make([]string, 0, len(nodes))
		for nodeRef, workloads := range nodes {
			if workloads == nil {
				workloads = []AppliedWorkload{}
			}
			raw, err := json.Marshal(workloads)
			if err != nil {
				return err
			}
			refs = append(refs, nodeRef)
			args := []any{tenantID, stackID, nodeRef, strings.TrimSpace(v.ServerIDs[nodeRef]), v.Release.Version, v.Release.ArchiveSHA256,
				v.Release.IndexSHA256, v.PlanHash, v.ApplyResultHash, nullableTime(v.AppliedAt), now, string(raw), jobID, v.SourceOperation, editionBinding}
			if v.FromVerify {
				// Only the release recorded for the node may verify it again. An
				// update or a way back leaves none: StackKits verifies only a
				// home its own release applied, so a Verify that passed names it.
				if _, err := tx.ExecContext(ctx, `
					UPDATE stack_applied_states SET
						server_id = NULLIF($4, ''), generation = generation + 1, status = 'verified', reason_code = NULL,
						release_version = $5, release_archive_sha256 = COALESCE(release_archive_sha256, NULLIF($6, '')),
						release_index_sha256 = COALESCE(NULLIF($7, ''), release_index_sha256),
						release_edition_binding = COALESCE(NULLIF($15, '')::jsonb, release_edition_binding), plan_hash = NULLIF($8, ''),
						apply_result_hash = $9, applied_at = $10, verified_at = $11, checked_at = NULL, workloads = $12::jsonb,
						source_job_id = $13, source_operation = $14, observed_at = $11, updated_at = now()
					WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
						AND ((release_version = $5 AND COALESCE(release_archive_sha256, '') = $6
								AND (release_index_sha256 IS NULL OR release_index_sha256 = NULLIF($7, '')))
							OR (release_version IS NULL AND status = 'unverified' AND source_operation IN ('upgrade', 'rollback')))
						AND source_job_id IS DISTINCT FROM $13 AND observed_at <= $11
						AND (status = 'unverified' OR apply_result_hash IS DISTINCT FROM $9 OR server_id IS DISTINCT FROM NULLIF($4, '')
							OR (release_index_sha256 IS NULL AND $7 <> '')
							OR ($15 <> '' AND release_edition_binding IS DISTINCT FROM NULLIF($15, '')::jsonb))`,
					args...); err != nil {
					return err
				}
				// The same result on the same server again is fresh evidence
				// of an unchanged node: it moves checked_at, not the generation.
				if _, err := tx.ExecContext(ctx, `
					UPDATE stack_applied_states SET checked_at = $3, updated_at = now()
					WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $4 AND status = 'verified'
						AND apply_result_hash = $5 AND server_id IS NOT DISTINCT FROM NULLIF($6, '')
						AND release_version = $7 AND COALESCE(release_archive_sha256, '') = $8 AND COALESCE(release_index_sha256, '') = $9
						AND verified_at <= $3 AND (checked_at IS NULL OR checked_at < $3)`,
					tenantID, stackID, now, nodeRef, v.ApplyResultHash, strings.TrimSpace(v.ServerIDs[nodeRef]), v.Release.Version, v.Release.ArchiveSHA256, v.Release.IndexSHA256); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO stack_applied_states (tenant_id, stack_id, node_ref, server_id, generation, status, reason_code,
					release_version, release_archive_sha256, release_index_sha256, release_edition_binding, plan_hash, apply_result_hash,
					applied_at, verified_at, checked_at, workloads, source_job_id, source_operation, observed_at)
				VALUES ($1, $2, $3, NULLIF($4, ''), 1, 'verified', NULL, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''), NULLIF($15, '')::jsonb, NULLIF($8, ''), $9,
					$10, $11, NULL, $12::jsonb, $13, $14, $11)
				ON CONFLICT (tenant_id, stack_id, node_ref) DO UPDATE SET
					server_id = EXCLUDED.server_id, generation = stack_applied_states.generation + 1, status = 'verified', reason_code = NULL,
					release_version = EXCLUDED.release_version, release_archive_sha256 = EXCLUDED.release_archive_sha256,
					release_index_sha256 = EXCLUDED.release_index_sha256, plan_hash = EXCLUDED.plan_hash,
					release_edition_binding = COALESCE(EXCLUDED.release_edition_binding, CASE WHEN
						(stack_applied_states.release_version, stack_applied_states.release_archive_sha256, stack_applied_states.release_index_sha256)
						= (EXCLUDED.release_version, EXCLUDED.release_archive_sha256, EXCLUDED.release_index_sha256)
						THEN stack_applied_states.release_edition_binding END),
					apply_result_hash = EXCLUDED.apply_result_hash, applied_at = EXCLUDED.applied_at,
					verified_at = EXCLUDED.verified_at, checked_at = NULL, workloads = EXCLUDED.workloads,
					source_job_id = EXCLUDED.source_job_id, source_operation = EXCLUDED.source_operation,
					observed_at = EXCLUDED.observed_at, updated_at = now()
				WHERE `+appliedStateNewer, args...); err != nil {
				return err
			}
		}
		if v.OnlyNode && !v.FromVerify {
			covered, err := json.Marshal(refs)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM stack_applied_states
				WHERE tenant_id = $1 AND stack_id = $2 AND observed_at <= $4
					AND node_ref NOT IN (SELECT jsonb_array_elements_text($3::jsonb))`,
				tenantID, stackID, string(covered), now); err != nil {
				return err
			}
		}
		if err := captureInspectionPlacement(ctx, tx, tenantID, stackID, jobID, v.SourceCommandID, v.ApplyResultHash, now); err != nil {
			return err
		}
		if scope != "" {
			return nil
		}
		covered, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		return invalidateAppliedStates(ctx, tx, tenantID, stackID, string(covered), "not_in_verified_rollout", jobID, v.SourceOperation, now)
	}))
}

func (s *PostgresStore) RecordAppliedStateInvalidation(ctx context.Context, v AppliedStateInvalidation) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, stackID, jobID := strings.TrimSpace(v.TenantID), strings.TrimSpace(v.StackID), strings.TrimSpace(v.SourceJobID)
	if tenantID == "" || stackID == "" || jobID == "" || strings.TrimSpace(v.ReasonCode) == "" || v.ObservedAt.IsZero() {
		return fmt.Errorf("controlplane: applied-state invalidation requires tenant, deployment, job, reason and time")
	}
	now := v.ObservedAt.UTC()
	return appliedStateError(s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		nodeRef := strings.TrimSpace(v.NodeRef)
		if nodeRef == "" {
			return invalidateAppliedStates(ctx, tx, tenantID, stackID, "[]", v.ReasonCode, jobID, v.SourceOperation, now)
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO stack_applied_states (tenant_id, stack_id, node_ref, generation, status, reason_code,
				release_version, release_archive_sha256, release_index_sha256, workloads, source_job_id, source_operation, observed_at)
			VALUES ($1, $2, $3, 1, 'unverified', $4, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''), '[]'::jsonb, $8, $9, $10)
			ON CONFLICT (tenant_id, stack_id, node_ref) DO UPDATE SET
				generation = stack_applied_states.generation + 1, status = 'unverified', reason_code = EXCLUDED.reason_code,
				release_version = EXCLUDED.release_version, release_archive_sha256 = EXCLUDED.release_archive_sha256,
				release_index_sha256 = EXCLUDED.release_index_sha256, plan_hash = NULL,
				release_edition_binding = CASE WHEN
					(stack_applied_states.release_version, stack_applied_states.release_archive_sha256, stack_applied_states.release_index_sha256)
					= (EXCLUDED.release_version, EXCLUDED.release_archive_sha256, EXCLUDED.release_index_sha256)
					THEN stack_applied_states.release_edition_binding END,
				apply_result_hash = NULL, applied_at = NULL, verified_at = NULL, checked_at = NULL, workloads = '[]'::jsonb,
				source_job_id = EXCLUDED.source_job_id, source_operation = EXCLUDED.source_operation,
				observed_at = EXCLUDED.observed_at, updated_at = now()
			WHERE `+appliedStateNewer,
			tenantID, stackID, nodeRef, v.ReasonCode, v.Release.Version, v.Release.ArchiveSHA256, v.Release.IndexSHA256, jobID, v.SourceOperation, now)
		return err
	}))
}

// invalidateAppliedStates marks every row of the deployment unverified except
// the nodes named in covered (a JSON array of node refs). Their release is
// no longer known.
func invalidateAppliedStates(ctx context.Context, tx *sql.Tx, tenantID, stackID, covered, reason, jobID, operation string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE stack_applied_states SET
			generation = generation + 1, status = 'unverified', reason_code = $4,
			release_version = NULL, release_archive_sha256 = NULL, release_index_sha256 = NULL, release_edition_binding = NULL, plan_hash = NULL,
			apply_result_hash = NULL, applied_at = NULL, verified_at = NULL, checked_at = NULL, workloads = '[]'::jsonb,
			source_job_id = $5, source_operation = $6, observed_at = $7, updated_at = now()
		WHERE tenant_id = $1 AND stack_id = $2
			AND node_ref NOT IN (SELECT jsonb_array_elements_text($3::jsonb))
			AND source_job_id IS DISTINCT FROM $5 AND observed_at <= $7`,
		tenantID, stackID, covered, reason, jobID, operation, now)
	return err
}

func (s *PostgresStore) RecordAppliedStateConfirmation(ctx context.Context, v AppliedStateConfirmation) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, stackID := strings.TrimSpace(v.TenantID), strings.TrimSpace(v.StackID)
	if tenantID == "" || stackID == "" || v.CheckedAt.IsZero() {
		return fmt.Errorf("controlplane: applied-state confirmation requires tenant, deployment and check time")
	}
	return appliedStateError(s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE stack_applied_states SET checked_at = $3, updated_at = now()
			WHERE tenant_id = $1 AND stack_id = $2 AND ($4 = '' OR node_ref = $4) AND status = 'verified'
				AND verified_at <= $3 AND (checked_at IS NULL OR checked_at < $3)`,
			tenantID, stackID, v.CheckedAt.UTC(), strings.TrimSpace(v.NodeRef))
		return err
	}))
}

// workerAppliedStateReadKey holds the last read of an unverified applied state
// that Homelab started for a node without a click (ClaimAppliedStateRead).
const workerAppliedStateReadKey = "applied_state_read"

// UnreadAppliedState is a node whose applied state an update or a way back left
// open. Mark names exactly this change of it.
type UnreadAppliedState struct{ NodeRef, Mark string }

// AppliedStateReads starts the read of what a home runs after an update.
type AppliedStateReads interface {
	// UnreadAppliedStates lists the nodes of the deployment an update or a way
	// back left without a release.
	UnreadAppliedStates(ctx context.Context, tenantID, stackID string) ([]UnreadAppliedState, error)
	// ClaimAppliedStateRead reserves the read of one of them for the caller. It
	// answers true at most once per retry for the same mark, whatever other
	// process asks, and never while a job of the deployment is open.
	ClaimAppliedStateRead(ctx context.Context, tenantID, workerID, stackID string, unread UnreadAppliedState, retry time.Duration) (bool, error)
	// AppliedStateReadAlone reports whether no job of the deployment but jobID
	// is open.
	AppliedStateReadAlone(ctx context.Context, tenantID, stackID, jobID string) (bool, error)
}

// unreadAppliedState is the condition both queries share. The mark changes with
// each job that leaves the state open.
const (
	unreadAppliedState = `status = 'unverified' AND release_version IS NULL AND source_operation IN ('upgrade', 'rollback')`
	unreadAppliedMark  = `stack_id || '/' || node_ref || '#' || generation || '#' || source_job_id`
)

func (s *PostgresStore) UnreadAppliedStates(ctx context.Context, tenantID, stackID string) ([]UnreadAppliedState, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	unread, err := queryTenantRows(ctx, s, tenantID, `
		SELECT node_ref, `+unreadAppliedMark+` FROM stack_applied_states
		WHERE tenant_id = $1 AND stack_id = $2 AND `+unreadAppliedState+` ORDER BY node_ref`,
		func(row rowScanner) (*UnreadAppliedState, error) {
			var found UnreadAppliedState
			return &found, row.Scan(&found.NodeRef, &found.Mark)
		}, stackID)
	return unread, appliedStateError(err)
}

func (s *PostgresStore) ClaimAppliedStateRead(ctx context.Context, tenantID, workerID, stackID string, unread UnreadAppliedState, retry time.Duration) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("controlplane: database not configured")
	}
	claimed := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		// The row of the worker is the lock: a second process waits for it and
		// then finds the claim of the first.
		result, err := tx.ExecContext(ctx, `
			UPDATE workers SET resources_json = COALESCE(resources_json, '{}'::jsonb) ||
				jsonb_build_object('`+workerAppliedStateReadKey+`', jsonb_build_object('mark', $5::text, 'at', extract(epoch FROM now())))
			WHERE tenant_id = $1 AND id = $2
				AND ((resources_json->'`+workerAppliedStateReadKey+`'->>'mark') IS DISTINCT FROM $5
					OR (resources_json->'`+workerAppliedStateReadKey+`'->>'at')::numeric <= extract(epoch FROM now()) - $6)
				AND EXISTS (SELECT 1 FROM stack_applied_states WHERE tenant_id = $1 AND stack_id = $3 AND node_ref = $4
					AND `+unreadAppliedState+` AND `+unreadAppliedMark+` = $5)
				AND NOT EXISTS (SELECT 1 FROM jobs WHERE tenant_id = $1 AND stack_id = $3
					AND state IN ('pending', 'waiting', 'running'))`,
			tenantID, workerID, stackID, unread.NodeRef, unread.Mark, retry.Seconds())
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		claimed = err == nil && rows == 1
		return err
	})
	return claimed, appliedStateError(err)
}

func (s *PostgresStore) AppliedStateReadAlone(ctx context.Context, tenantID, stackID, jobID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("controlplane: database not configured")
	}
	alone := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM jobs WHERE tenant_id = $1 AND stack_id = $2 AND id <> $3
			AND state IN ('pending', 'waiting', 'running'))`, tenantID, stackID, jobID).Scan(&alone)
	})
	return alone, appliedStateError(err)
}

func (s *PostgresStore) ListStackAppliedStates(ctx context.Context, tenantID, stackID string) ([]StackAppliedState, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" {
		return nil, fmt.Errorf("controlplane: tenant and deployment required")
	}
	var out []StackAppliedState
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+appliedStateColumns+`
			FROM stack_applied_states WHERE tenant_id = $1 AND stack_id = $2 ORDER BY node_ref`, tenantID, stackID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row StackAppliedState
			var appliedAt, verifiedAt, checkedAt sql.NullTime
			var workloads string
			if err := rows.Scan(&row.TenantID, &row.StackID, &row.NodeRef, &row.ServerID, &row.Generation, &row.Status, &row.ReasonCode,
				&row.Release.Version, &row.Release.ArchiveSHA256, &row.Release.IndexSHA256, &row.Release.Edition, &row.PlanHash, &row.ApplyResultHash,
				&appliedAt, &verifiedAt, &checkedAt, &workloads, &row.SourceJobID, &row.SourceOperation, &row.ObservedAt); err != nil {
				return err
			}
			row.AppliedAt, row.VerifiedAt, row.CheckedAt = nullTimePointer(appliedAt), nullTimePointer(verifiedAt), nullTimePointer(checkedAt)
			if err := json.Unmarshal([]byte(workloads), &row.Workloads); err != nil {
				return fmt.Errorf("decode applied workloads: %w", err)
			}
			out = append(out, row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, appliedStateError(err)
	}
	return out, nil
}

func (s *PostgresStore) StackChangeSince(ctx context.Context, tenantID, stackID, nodeRef string, since time.Time, unchanged []string) (string, string, error) {
	if s == nil || s.db == nil {
		return "", "", fmt.Errorf("controlplane: database not configured")
	}
	excluded, err := json.Marshal(unchanged)
	if err != nil {
		return "", "", err
	}
	var jobID, state string
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		scanErr := tx.QueryRowContext(ctx, `
			WITH own AS (
				SELECT worker_id FROM servers
				WHERE tenant_id = $1 AND stack_id = $2 AND decommissioned_at IS NULL AND btrim(metadata_json->>'spec_node_id') = $5),
			recorded AS (SELECT source_job_id FROM stack_applied_states WHERE tenant_id = $1 AND stack_id = $2 AND source_job_id IS NOT NULL)
			SELECT id, state FROM jobs
			WHERE tenant_id = $1 AND (
				(stack_id = $2 AND type = 'destroy' AND state IN ('pending', 'running'))
				OR (stack_id = $2 AND started_at IS NOT NULL AND (started_at > $3 OR state = 'running' OR (completed_at > $3 AND id NOT IN (SELECT source_job_id FROM recorded))) AND (
					type IN ('deploy', 'destroy', 'drift_resolve', 'workload_relocation', 'workload_relocation_unwind', 'support_ionos_memory_replacement')
					OR (type = 'stackkit_lifecycle'
						AND COALESCE(payload_json->>'operation', '') NOT IN (SELECT jsonb_array_elements_text($4::jsonb))
						AND COALESCE(payload_json->>'dry_run', 'false') <> 'true'
						AND NOT (state = 'failed' AND COALESCE(result_json->>'reason_code', '') IN (SELECT jsonb_array_elements_text($4::jsonb)))
						AND NOT (state NOT IN ('pending', 'running') AND payload_json->>'operation' = 'home_reach_change'
							AND COALESCE(result_json->'home_reach'->>'state', '') = 'not_changed')
						AND ($5 = '' OR COALESCE(payload_json->>'node_ref', '') IN ('', $5) OR payload_json->>'agent_id' IN (SELECT worker_id FROM own)))
					OR (type = 'drift_check' AND (result_json->>'status' = 'drifted' OR result_json->'drift_report'->>'has_drift' = 'true'))
					OR (type = 'stackkit_lifecycle' AND payload_json->>'operation' = 'drift_detect'
						AND ($5 = '' OR COALESCE(payload_json->>'node_ref', '') IN ('', $5) OR payload_json->>'agent_id' IN (SELECT worker_id FROM own))
						AND (result_json->'drift_report'->>'has_drift' = 'true' OR result_json->'drift_report'->>'status' = 'drifted'))))
				OR (COALESCE(stack_id, '') <> $2 AND started_at IS NOT NULL AND (started_at > $3 OR state = 'running' OR (completed_at > $3 AND id NOT IN (SELECT source_job_id FROM recorded)))
					AND jsonb_typeof(payload_json->'execution_targets') = 'array'
					AND EXISTS (SELECT 1 FROM jsonb_array_elements(payload_json->'execution_targets') target WHERE target->>'stack_id' = $2)))
			ORDER BY COALESCE(started_at, created_at) DESC LIMIT 1`,
			tenantID, stackID, since.UTC(), string(excluded), strings.TrimSpace(nodeRef)).Scan(&jobID, &state)
		if scanErr == sql.ErrNoRows {
			return nil
		}
		return scanErr
	})
	return jobID, state, err
}

func nullTimePointer(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	at := value.Time.UTC()
	return &at
}
