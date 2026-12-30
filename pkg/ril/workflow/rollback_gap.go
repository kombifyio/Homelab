package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Context keys and closed vocabulary for governed rollback command-record gaps.
const (
	CompensationResultContextKey     = "compensation_result"
	RollbackGapField                 = "rollback_gap"
	RollbackGapMissingCommandKey     = "missing_command_id"
	RollbackGapRevisionField         = "gap_revision"
	RollbackGapDetectedAtField       = "gap_detected_at"
	RollbackGapAgentIDField          = "agent_id"
	RollbackGapResolutionField       = "gap_resolution"
	RollbackGapPriorResolutionsField = "prior_gap_resolutions"

	RollbackGapEarlierRecordMissing = "earlier_command_record_missing"
	RollbackGapBeyondRetention      = "command_record_beyond_retention"

	RollbackGapDispositionVerifiedApplied    = "verified_applied"
	RollbackGapDispositionVerifiedNotApplied = "verified_not_applied"

	MaxRollbackGapNoteBytes    = 400
	maxBlockedRollbackGapItems = 100
)

var (
	// ErrRollbackGapNotAllowed reports an invalid disposition, missing/oversized
	// note, or non-positive expected revision when resolving a rollback gap.
	ErrRollbackGapNotAllowed = errors.New("workflow: rollback gap resolution not allowed")
	// ErrRollbackGapNotOpen reports a rollback gap that is already settled or
	// belongs to a run that is no longer blocked in compensation.
	ErrRollbackGapNotOpen = errors.New("workflow: rollback gap is not open")
	// ErrRollbackGapRevisionStale reports a decision based on an outdated gap
	// revision.
	ErrRollbackGapRevisionStale = errors.New("workflow: rollback gap revision is stale")
)

// IsRollbackGap reports whether gap names one of the closed rollback
// command-record gap reasons.
func IsRollbackGap(gap string) bool {
	return gap == RollbackGapEarlierRecordMissing || gap == RollbackGapBeyondRetention
}

// VerifiedRollbackGapDisposition reports whether disposition represents an
// independently verified outcome (never accept_unknown).
func VerifiedRollbackGapDisposition(disposition string) bool {
	return disposition == RollbackGapDispositionVerifiedApplied || disposition == RollbackGapDispositionVerifiedNotApplied
}

// BlockedRollbackGap describes one compensating governed workflow run blocked
// on a missing rollback command record.
type BlockedRollbackGap struct {
	RunID              string
	TenantID           string
	OwnerID            string
	ServerID           string
	CardID             string
	CompensationCardID string
	ExecutionID        string
	JobID              string
	AgentID            string
	MissingCommandID   string
	Gap                string
	Revision           int64
	DetectedAt         time.Time
}

// RollbackGapResolution is the current owner's independently verified outcome
// for one exact blocked governed rollback whose command record was removed.
type RollbackGapResolution struct {
	RunID              string    `json:"run_id"`
	TenantID           string    `json:"tenant_id"`
	OwnerID            string    `json:"owner_id"`
	ServerID           string    `json:"server_id"`
	CardID             string    `json:"card_id"`
	CompensationCardID string    `json:"compensation_card_id"`
	ExecutionID        string    `json:"execution_id"`
	JobID              string    `json:"job_id"`
	AgentID            string    `json:"agent_id"`
	MissingCommandID   string    `json:"missing_command_id"`
	Gap                string    `json:"rollback_gap"`
	PriorRevision      int64     `json:"prior_revision"`
	Revision           int64     `json:"revision"`
	Disposition        string    `json:"disposition"`
	Note               string    `json:"note"`
	ActorID            string    `json:"actor_id"`
	ResolvedAt         time.Time `json:"resolved_at"`
}

// RollbackGapAudit is the sanitized audit projection of a rollback command
// record gap (open or resolved) for GET /v1/ril/workflow-runs/{runId}.
type RollbackGapAudit struct {
	Gap              string     `json:"gap"`
	MissingCommandID string     `json:"missing_command_id"`
	AgentID          string     `json:"agent_id,omitempty"`
	Revision         int64      `json:"revision"`
	DetectedAt       *time.Time `json:"detected_at,omitempty"`
	Disposition      string     `json:"disposition,omitempty"`
	ResolvedAt       *time.Time `json:"resolved_at,omitempty"`
}

// ResolveRollbackGapRequest records an authenticated current owner's in-person
// independently verified outcome for one exact blocked rollback gap.
type ResolveRollbackGapRequest struct {
	TenantID         string
	OwnerID          string
	AgentID          string
	CommandID        string
	Disposition      string
	ExpectedRevision int64
	Note             string
	Now              time.Time
	RunID            string
}

// RollbackGapStore is the optional tenant-bound store surface for listing and
// atomically resolving blocked governed rollback command-record gaps.
type RollbackGapStore interface {
	ListBlockedRollbackGaps(ownerID, agentID string, limit int) ([]BlockedRollbackGap, error)
	ResolveBlockedRollbackGap(req ResolveRollbackGapRequest) (RollbackGapResolution, error)
}

// ListBlockedRollbackGaps returns open blocked rollback command-record gaps
// owned by ownerID on agentID inside tenantID.
func (e *Engine) ListBlockedRollbackGaps(ctx context.Context, tenantID, ownerID, agentID string) ([]BlockedRollbackGap, error) {
	tenantID, ownerID, agentID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID), strings.TrimSpace(agentID)
	if tenantID == "" || ownerID == "" || agentID == "" {
		return nil, nil
	}
	scoped := WithTenant(ctx, tenantID)
	store, err := e.tenantStore(scoped)
	if err != nil {
		return nil, err
	}
	gapStore, ok := store.(RollbackGapStore)
	if !ok {
		return nil, nil
	}
	return gapStore.ListBlockedRollbackGaps(ownerID, agentID, maxBlockedRollbackGapItems)
}

// ResolveBlockedRollbackGap durably commits an owner's independently verified
// outcome for one exact blocked rollback gap and advances the run so the
// governed compensation reducer closes both cards and ends the run as failed.
func (e *Engine) ResolveBlockedRollbackGap(ctx context.Context, req ResolveRollbackGapRequest) (RollbackGapResolution, error) {
	req.TenantID = strings.TrimSpace(req.TenantID)
	if req.TenantID == "" {
		return RollbackGapResolution{}, fmt.Errorf("workflow: tenant conflict")
	}
	if req.Now.IsZero() {
		req.Now = e.now()
	}
	scoped := WithTenant(ctx, req.TenantID)
	store, err := e.tenantStore(scoped)
	if err != nil {
		return RollbackGapResolution{}, err
	}
	gapStore, ok := store.(RollbackGapStore)
	if !ok {
		return RollbackGapResolution{}, ErrNotFound
	}
	res, err := gapStore.ResolveBlockedRollbackGap(req)
	if err != nil {
		return RollbackGapResolution{}, err
	}
	if advErr := e.Advance(scoped, res.RunID); advErr != nil {
		// The owner resolution is already durably committed; the background
		// worker (or restart recovery) finishes closing the run.
		e.log.Warn("ril_workflow_rollback_gap_advance_deferred", "run_id", res.RunID, "error", advErr.Error())
	}
	return res, nil
}

// ExtractBlockedRollbackGap reads an open (unresolved) blocked rollback gap
// from a compensating workflow run.
func ExtractBlockedRollbackGap(run *Run) (BlockedRollbackGap, bool) {
	if run == nil || run.Status != RunCompensating {
		return BlockedRollbackGap{}, false
	}
	comp := compensationMap(run.Context)
	if comp == nil {
		return BlockedRollbackGap{}, false
	}
	if _, resolved := ExtractRollbackGapResolution(comp); resolved {
		return BlockedRollbackGap{}, false
	}
	gap := stringField(comp, RollbackGapField)
	missingID := stringField(comp, RollbackGapMissingCommandKey)
	agentID := stringField(comp, RollbackGapAgentIDField)
	jobID := stringField(comp, "job_id")
	compCardID := stringField(comp, "card_id")
	executionID := stringField(comp, "execution_id")
	revision, okRev := int64Field(comp, RollbackGapRevisionField)
	if !IsRollbackGap(gap) || missingID == "" || agentID == "" || jobID == "" || compCardID == "" || executionID == "" || !okRev || revision < 1 {
		return BlockedRollbackGap{}, false
	}
	if expectedComp, ok := strings.CutPrefix(stringField(run.Input, "compensation_ref"), "action:"); !ok || expectedComp != compCardID {
		return BlockedRollbackGap{}, false
	}
	detectedAt := run.Updated.UTC()
	if rawDetected := stringField(comp, RollbackGapDetectedAtField); rawDetected != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawDetected); err == nil {
			detectedAt = parsed.UTC()
		}
	}
	return BlockedRollbackGap{
		RunID:              run.RunID,
		TenantID:           run.TenantID,
		OwnerID:            run.OwnerID,
		ServerID:           run.ServerID,
		CardID:             run.CardID,
		CompensationCardID: compCardID,
		ExecutionID:        executionID,
		JobID:              jobID,
		AgentID:            agentID,
		MissingCommandID:   missingID,
		Gap:                gap,
		Revision:           revision,
		DetectedAt:         detectedAt,
	}, true
}

// ExtractRollbackGapResolution decodes a committed rollback gap resolution from
// run.Context["compensation_result"].
func ExtractRollbackGapResolution(comp map[string]any) (RollbackGapResolution, bool) {
	if comp == nil {
		return RollbackGapResolution{}, false
	}
	raw, ok := comp[RollbackGapResolutionField]
	if !ok || raw == nil {
		return RollbackGapResolution{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return RollbackGapResolution{}, false
	}
	var res RollbackGapResolution
	if err := json.Unmarshal(encoded, &res); err != nil {
		return RollbackGapResolution{}, false
	}
	if !validRollbackGapResolutionShape(res) {
		return RollbackGapResolution{}, false
	}
	return res, true
}

// ExtractRollbackGapAudit builds the sanitized audit view of a rollback gap
// (open or resolved) without exposing notes, raw errors, inputs, or secrets.
func ExtractRollbackGapAudit(run *Run) *RollbackGapAudit {
	if run == nil {
		return nil
	}
	comp := compensationMap(run.Context)
	if comp == nil {
		return nil
	}
	gap := stringField(comp, RollbackGapField)
	missingID := stringField(comp, RollbackGapMissingCommandKey)
	revision, okRev := int64Field(comp, RollbackGapRevisionField)
	if !IsRollbackGap(gap) || missingID == "" || !okRev || revision < 1 {
		return nil
	}
	audit := &RollbackGapAudit{
		Gap:              gap,
		MissingCommandID: missingID,
		AgentID:          stringField(comp, RollbackGapAgentIDField),
		Revision:         revision,
	}
	if rawDetected := stringField(comp, RollbackGapDetectedAtField); rawDetected != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawDetected); err == nil {
			t := parsed.UTC()
			audit.DetectedAt = &t
		}
	}
	if res, ok := ExtractRollbackGapResolution(comp); ok {
		audit.Disposition = res.Disposition
		audit.Revision = res.Revision
		if !res.ResolvedAt.IsZero() {
			t := res.ResolvedAt.UTC()
			audit.ResolvedAt = &t
		}
	}
	return audit
}

func (s *PgStore) ListBlockedRollbackGaps(ownerID, agentID string, limit int) ([]BlockedRollbackGap, error) {
	ownerID, agentID = strings.TrimSpace(ownerID), strings.TrimSpace(agentID)
	if s == nil || s.db == nil || s.tenantID == "" || ownerID == "" || agentID == "" {
		return nil, nil
	}
	ctx := s.ctx
	tx, err := s.beginTenant()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	const q = `SELECT ` + runColumns + `
		FROM ril_workflow_runs
		WHERE tenant_id = $1
		  AND owner_id = $2
		  AND status = 'compensating'
		  AND COALESCE(context->'compensation_result'->>'agent_id', '') = $3
		  AND COALESCE(context->'compensation_result'->>'rollback_gap', '') IN ('earlier_command_record_missing', 'command_record_beyond_retention')
		  AND ((context->'compensation_result'->'gap_resolution') IS NULL OR context->'compensation_result'->'gap_resolution' = 'null'::jsonb)
		ORDER BY created ASC
		LIMIT $4`
	rows, err := tx.QueryContext(ctx, q, s.tenantID, ownerID, agentID, limitArg(limit))
	if err != nil {
		return nil, fmt.Errorf("list blocked rollback gaps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs, err := scanRuns(rows)
	if err != nil {
		return nil, err
	}
	out := make([]BlockedRollbackGap, 0, len(runs))
	for _, run := range runs {
		if gap, ok := ExtractBlockedRollbackGap(run); ok && gap.AgentID == agentID && gap.OwnerID == ownerID && gap.TenantID == s.tenantID {
			out = append(out, gap)
		}
	}
	return out, nil
}

func (s *PgStore) ResolveBlockedRollbackGap(req ResolveRollbackGapRequest) (RollbackGapResolution, error) {
	if s == nil || s.db == nil || s.tenantID == "" {
		return RollbackGapResolution{}, errors.New("workflow: postgres store not configured")
	}
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OwnerID = strings.TrimSpace(req.OwnerID)
	req.AgentID = strings.TrimSpace(req.AgentID)
	req.CommandID = strings.TrimSpace(req.CommandID)
	req.Disposition = strings.ToLower(strings.TrimSpace(req.Disposition))
	req.Note = strings.TrimSpace(req.Note)
	if req.TenantID != s.tenantID || req.OwnerID == "" || req.AgentID == "" || req.CommandID == "" {
		return RollbackGapResolution{}, ErrNotFound
	}
	ctx := s.ctx
	req.RunID = strings.TrimSpace(req.RunID)
	if req.RunID == "" {
		return RollbackGapResolution{}, ErrRollbackGapNotAllowed
	}
	if !VerifiedRollbackGapDisposition(req.Disposition) || req.Note == "" || len(req.Note) > MaxRollbackGapNoteBytes || req.ExpectedRevision < 1 {
		return RollbackGapResolution{}, ErrRollbackGapNotAllowed
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	tx, err := s.beginTenant()
	if err != nil {
		return RollbackGapResolution{}, fmt.Errorf("resolve rollback gap transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	run, err := scanRun(tx.QueryRowContext(ctx, `
		SELECT `+runColumns+`
		FROM ril_workflow_runs
		WHERE tenant_id = $1
		  AND owner_id = $2
		  AND COALESCE(context->'compensation_result'->>'agent_id', '') = $3
		  AND COALESCE(context->'compensation_result'->>'missing_command_id', '') = $4
		  AND run_id = $5
		FOR UPDATE
	`, s.tenantID, req.OwnerID, req.AgentID, req.CommandID, req.RunID))
	if errors.Is(err, sql.ErrNoRows) {
		return RollbackGapResolution{}, ErrNotFound
	}
	if err != nil {
		return RollbackGapResolution{}, fmt.Errorf("resolve rollback gap load: %w", err)
	}
	// Check the binding after taking the run lock. A transfer or a re-pair
	// must either finish before this check or wait for our commit.
	if err := verifyRollbackServerBindingTx(ctx, tx, s.tenantID, run.ServerID, req.AgentID, req.OwnerID); err != nil {
		return RollbackGapResolution{}, err
	}
	gap, ok := ExtractBlockedRollbackGap(run)
	if !ok || gap.MissingCommandID != req.CommandID || gap.AgentID != req.AgentID || gap.OwnerID != req.OwnerID || gap.TenantID != s.tenantID {
		return RollbackGapResolution{}, ErrRollbackGapNotOpen
	}
	if gap.Revision != req.ExpectedRevision {
		return RollbackGapResolution{}, ErrRollbackGapRevisionStale
	}
	resolution := RollbackGapResolution{
		RunID:              run.RunID,
		TenantID:           run.TenantID,
		OwnerID:            run.OwnerID,
		ServerID:           run.ServerID,
		CardID:             run.CardID,
		CompensationCardID: gap.CompensationCardID,
		ExecutionID:        gap.ExecutionID,
		JobID:              gap.JobID,
		AgentID:            gap.AgentID,
		MissingCommandID:   gap.MissingCommandID,
		Gap:                gap.Gap,
		PriorRevision:      gap.Revision,
		Revision:           gap.Revision + 1,
		Disposition:        req.Disposition,
		Note:               req.Note,
		ActorID:            req.OwnerID,
		ResolvedAt:         now,
	}
	run.Context = ApplyRollbackGapResolution(run.Context, resolution)
	if _, err := tx.ExecContext(ctx,
		`UPDATE ril_workflow_runs SET context = $1, updated = now() WHERE run_id = $2`,
		marshalJSONMap(run.Context), run.RunID,
	); err != nil {
		return RollbackGapResolution{}, fmt.Errorf("resolve rollback gap update: %w", err)
	}
	if err := appendWorkflowAudit(ctx, tx, run.RunID, "ril.workflow.compensation.gap_resolved", map[string]any{
		"rollback_gap":       gap.Gap,
		"missing_command_id": gap.MissingCommandID,
		"disposition":        resolution.Disposition,
		"revision":           resolution.Revision,
		"actor_kind":         "operator",
	}); err != nil {
		return RollbackGapResolution{}, err
	}
	if err := tx.Commit(); err != nil {
		return RollbackGapResolution{}, fmt.Errorf("resolve rollback gap commit: %w", err)
	}
	return resolution, nil
}

// FinalizeCompensatingRollbackRequest fences terminal failure of a compensating
// governed rollback run against its persisted identity, gap revision, open or
// resolved gap state, and (when settling via an owner gap verification) live
// server/worker ownership inside the caller's tenant-bound PostgreSQL transaction.
type FinalizeCompensatingRollbackRequest struct {
	TenantID                 string
	OwnerID                  string
	RunID                    string
	ServerID                 string
	CardID                   string
	CompensationCardID       string
	CompensationExecutionID  string
	JobID                    string
	AgentID                  string
	ExpectedGapRevision      int64
	ObservedGap              string
	ObservedMissingCommandID string
	GapResolution            *RollbackGapResolution
	CompensationResult       map[string]any
	StepError                string
	Now                      time.Time
}

// FinalizeCompensatingRollbackTx locks the compensating run row, verifies its
// identity, persisted gap revision, open-gap state, committed resolution (when
// settling a gap) and live server/worker binding, merges CompensationResult,
// records StepError on the compensating dispatch step, and marks the run failed
// with its audit events in one transaction.
func FinalizeCompensatingRollbackTx(ctx context.Context, tx *sql.Tx, req FinalizeCompensatingRollbackRequest) error {
	if tx == nil {
		return errors.New("workflow: postgres transaction required")
	}
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OwnerID = strings.TrimSpace(req.OwnerID)
	req.RunID = strings.TrimSpace(req.RunID)
	req.ServerID = strings.TrimSpace(req.ServerID)
	req.CardID = strings.TrimSpace(req.CardID)
	req.CompensationCardID = strings.TrimSpace(req.CompensationCardID)
	req.CompensationExecutionID = strings.TrimSpace(req.CompensationExecutionID)
	req.JobID = strings.TrimSpace(req.JobID)
	req.AgentID = strings.TrimSpace(req.AgentID)
	compensationFailed, _ := req.CompensationResult["compensation_failed"].(bool)
	compensated, _ := req.CompensationResult["compensated"].(bool)
	if req.TenantID == "" || req.OwnerID == "" || req.RunID == "" || req.ServerID == "" ||
		req.CardID == "" || req.CompensationCardID == "" || req.CompensationExecutionID == "" ||
		req.JobID == "" || req.AgentID == "" || req.ExpectedGapRevision < 0 ||
		stringField(req.CompensationResult, "settled_by") == "" ||
		!compensationFailed || compensated {
		return ErrRollbackGapNotAllowed
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	run, err := scanRun(tx.QueryRowContext(ctx, `
		SELECT `+runColumns+`
		FROM ril_workflow_runs
		WHERE tenant_id = $1 AND run_id = $2
		FOR UPDATE
	`, req.TenantID, req.RunID))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("finalize compensating rollback load: %w", err)
	}
	if run.TenantID != req.TenantID || run.OwnerID != req.OwnerID || run.ServerID != req.ServerID ||
		run.CardID != req.CardID ||
		stringField(run.Input, "operation_ref") != "action:"+req.CardID ||
		stringField(run.Input, "authorization_ref") != "approval:"+req.CardID ||
		stringField(run.Input, "compensation_ref") != "action:"+req.CompensationCardID {
		return ErrNotFound
	}
	if run.Status != RunCompensating {
		return ErrRollbackGapNotOpen
	}

	persistedComp := compensationMap(run.Context)
	if v := stringField(persistedComp, "job_id"); v != "" && v != req.JobID {
		return ErrRollbackGapRevisionStale
	}
	if v := stringField(persistedComp, "card_id"); v != "" && v != req.CompensationCardID {
		return ErrRollbackGapRevisionStale
	}
	if v := stringField(persistedComp, "execution_id"); v != "" && v != req.CompensationExecutionID {
		return ErrRollbackGapRevisionStale
	}
	if v := stringField(persistedComp, RollbackGapAgentIDField); v != "" && v != req.AgentID {
		return ErrRollbackGapRevisionStale
	}

	currentRevision := rollbackGapRevision(run.Context)
	if currentRevision != req.ExpectedGapRevision {
		return ErrRollbackGapRevisionStale
	}
	if req.GapResolution != nil {
		if openRollbackGap(run.Context) {
			return ErrRollbackGapRevisionStale
		}
		persistedRes, ok := ExtractRollbackGapResolution(persistedComp)
		if !ok || !matchesPersistedRollbackGapResolution(persistedRes, req, currentRevision) {
			return ErrRollbackGapRevisionStale
		}
		if stringField(req.CompensationResult, "settled_by") != "operator" ||
			stringField(req.CompensationResult, "disposition") != persistedRes.Disposition {
			return ErrRollbackGapRevisionStale
		}
		if resRev, okRev := int64Field(req.CompensationResult, "revision"); !okRev || resRev != persistedRes.Revision {
			return ErrRollbackGapRevisionStale
		}
		if err := verifyRollbackServerBindingTx(ctx, tx, req.TenantID, req.ServerID, req.AgentID, req.OwnerID); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrRollbackGapNotOpen
			}
			return err
		}
	}

	nextContext := cloneAnyMap(run.Context)
	nextContext[CompensationResultContextKey] = cloneAnyMap(req.CompensationResult)
	if rollbackGapRevision(nextContext) > currentRevision+1 {
		return ErrRollbackGapRevisionStale
	}
	mergedContext, gapReopened := mergeRollbackGapContext(run.Context, nextContext)
	if openRollbackGap(mergedContext) {
		return ErrRollbackGapRevisionStale
	}
	if req.GapResolution == nil {
		mergedComp := compensationMap(mergedContext)
		if stringField(mergedComp, RollbackGapField) != "" || mergedComp[RollbackGapResolutionField] != nil {
			return ErrRollbackGapRevisionStale
		}
	}

	var stepStatus string
	err = tx.QueryRowContext(ctx,
		`SELECT status FROM ril_workflow_steps WHERE tenant_id = $1 AND run_id = $2 AND name = 'dispatch' FOR UPDATE`,
		req.TenantID, run.RunID,
	).Scan(&stepStatus)
	if err == nil {
		if StepStatus(stepStatus) != StepCompleted {
			return ErrRollbackGapRevisionStale
		}
		if req.StepError != "" {
			if _, err := tx.ExecContext(ctx,
				`UPDATE ril_workflow_steps SET error = $1, updated = now() WHERE tenant_id = $2 AND run_id = $3 AND name = 'dispatch'`,
				req.StepError, req.TenantID, run.RunID,
			); err != nil {
				return fmt.Errorf("finalize compensating rollback step update: %w", err)
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("finalize compensating rollback step load: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE ril_workflow_runs SET status = $1, context = $2, finished_at = COALESCE(finished_at, $3), updated = now() WHERE tenant_id = $4 AND run_id = $5`,
		string(RunFailed), marshalJSONMap(mergedContext), now, req.TenantID, run.RunID,
	); err != nil {
		return fmt.Errorf("finalize compensating rollback update: %w", err)
	}
	if gapReopened != nil {
		if err := appendWorkflowAudit(ctx, tx, run.RunID, "ril.workflow.compensation.gap_reopened", gapReopened.auditDetails()); err != nil {
			return err
		}
	}
	if err := appendWorkflowAudit(ctx, tx, run.RunID, "ril.workflow.run.checkpoint", map[string]any{
		"from_status": string(RunCompensating), "to_status": string(RunFailed),
		"from_step": run.CurrentStep, "to_step": run.CurrentStep,
		"awaiting_signal": run.AwaitingSignal != "", "has_error": run.Error != "",
	}); err != nil {
		return err
	}
	return nil
}

func verifyRollbackServerBindingTx(ctx context.Context, tx *sql.Tx, tenantID, serverID, agentID, ownerID string) error {
	var bound bool
	err := tx.QueryRowContext(ctx, `SELECT true
		FROM servers AS srv
		JOIN workers AS w ON w.tenant_id = srv.tenant_id AND w.id = srv.worker_id
		WHERE srv.tenant_id = $1 AND srv.id = $2 AND srv.worker_id = $3
		  AND srv.owner_subject_id = $4 AND w.owner_subject_id = $4
		FOR SHARE OF srv, w`, tenantID, serverID, agentID, ownerID).Scan(&bound)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("verify rollback server binding: %w", err)
	}
	return nil
}

func matchesPersistedRollbackGapResolution(persisted RollbackGapResolution, req FinalizeCompensatingRollbackRequest, currentRevision int64) bool {
	if req.GapResolution == nil {
		return false
	}
	note := strings.TrimSpace(persisted.Note)
	return persisted.RunID == req.RunID &&
		persisted.TenantID == req.TenantID &&
		persisted.OwnerID == req.OwnerID &&
		persisted.ActorID == req.OwnerID &&
		persisted.ServerID == req.ServerID &&
		persisted.CardID == req.CardID &&
		persisted.CompensationCardID == req.CompensationCardID &&
		persisted.ExecutionID == req.CompensationExecutionID &&
		persisted.JobID == req.JobID &&
		persisted.AgentID == req.AgentID &&
		persisted.Revision == currentRevision &&
		persisted.Revision == req.GapResolution.Revision &&
		persisted.Disposition == req.GapResolution.Disposition &&
		persisted.Gap == req.GapResolution.Gap &&
		persisted.MissingCommandID == req.GapResolution.MissingCommandID &&
		note != "" && len(note) <= MaxRollbackGapNoteBytes &&
		RollbackGapResolutionMatchesEvidence(persisted, req.ObservedGap, req.ObservedMissingCommandID)
}

// ApplyRollbackGapResolution returns a copy of runContext with resolution
// stored immutably under compensation_result.gap_resolution and gap_revision
// updated to resolution.Revision.
func ApplyRollbackGapResolution(runContext map[string]any, resolution RollbackGapResolution) map[string]any {
	next := cloneAnyMap(runContext)
	comp := cloneAnyMap(compensationMap(next))
	comp[RollbackGapResolutionField] = resolutionToMap(resolution)
	comp[RollbackGapRevisionField] = resolution.Revision
	next[CompensationResultContextKey] = comp
	return next
}

// RollbackGapResolutionMatchesEvidence reports whether a committed owner
// resolution still covers the current durable missing-record evidence. A
// resolution for one missing command never auto-resolves a different command.
func RollbackGapResolutionMatchesEvidence(res RollbackGapResolution, gap, missingCommandID string) bool {
	if !IsRollbackGap(gap) || strings.TrimSpace(missingCommandID) == "" || res.MissingCommandID != missingCommandID {
		return false
	}
	return res.Gap == gap ||
		(res.Gap == RollbackGapEarlierRecordMissing && gap == RollbackGapBeyondRetention)
}

// ExtractPriorRollbackGapResolutions decodes any superseded owner rollback gap
// resolutions retained in compensation_result for audit continuity.
func ExtractPriorRollbackGapResolutions(comp map[string]any) []RollbackGapResolution {
	if comp == nil {
		return nil
	}
	raw, ok := comp[RollbackGapPriorResolutionsField]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var items []RollbackGapResolution
	if err := json.Unmarshal(encoded, &items); err != nil {
		return nil
	}
	out := make([]RollbackGapResolution, 0, len(items))
	for _, res := range items {
		if validRollbackGapResolutionShape(res) {
			out = append(out, res)
		}
	}
	return out
}

// AppendPriorRollbackGapResolution returns a copy of prior with res appended if
// not already recorded for the same revision and missing command.
func AppendPriorRollbackGapResolution(prior []RollbackGapResolution, res RollbackGapResolution) []RollbackGapResolution {
	out := append([]RollbackGapResolution(nil), prior...)
	if !validRollbackGapResolutionShape(res) {
		return out
	}
	for _, old := range prior {
		if old.Revision == res.Revision && old.MissingCommandID == res.MissingCommandID {
			return out
		}
	}
	return append(out, res)
}

// MergeCompensationResultContext updates runContext["compensation_result"] with
// nextCompensation while enforcing monotonic gap revisions and preserving open
// or committed rollback gap checkpoints across transient errors and stale writes.
func MergeCompensationResultContext(currentContext, nextCompensation map[string]any) map[string]any {
	nextContext := cloneAnyMap(currentContext)
	nextContext[CompensationResultContextKey] = cloneAnyMap(nextCompensation)
	merged, _ := mergeRollbackGapContext(currentContext, nextContext)
	return merged
}

type rollbackGapReopenAudit struct {
	Gap                   string
	MissingCommandID      string
	Revision              int64
	PriorGap              string
	PriorMissingCommandID string
	PriorDisposition      string
	PriorRevision         int64
}

func (a *rollbackGapReopenAudit) auditDetails() map[string]any {
	details := map[string]any{
		"revision":                 a.Revision,
		"prior_rollback_gap":       a.PriorGap,
		"prior_missing_command_id": a.PriorMissingCommandID,
		"prior_disposition":        a.PriorDisposition,
		"prior_revision":           a.PriorRevision,
	}
	if a.Gap != "" {
		details["rollback_gap"] = a.Gap
	}
	if a.MissingCommandID != "" {
		details["missing_command_id"] = a.MissingCommandID
	}
	return details
}

func rollbackGapRevision(ctx map[string]any) int64 {
	rev, _ := int64Field(compensationMap(ctx), RollbackGapRevisionField)
	return rev
}

func openRollbackGap(ctx map[string]any) bool {
	comp := compensationMap(ctx)
	if !IsRollbackGap(stringField(comp, RollbackGapField)) {
		return false
	}
	res, ok := ExtractRollbackGapResolution(comp)
	return !ok || res.Revision != rollbackGapRevision(ctx) ||
		!RollbackGapResolutionMatchesEvidence(res, stringField(comp, RollbackGapField), stringField(comp, RollbackGapMissingCommandKey))
}

// Only ResolveBlockedRollbackGap writes an owner's answer. The adapter can
// repeat an observation or replace it with different evidence one revision
// later. Timeouts and incomplete checkpoints keep the durable observation.
func mergeRollbackGapContext(currentContext, nextContext map[string]any) (map[string]any, *rollbackGapReopenAudit) {
	cur, next := compensationMap(currentContext), compensationMap(nextContext)
	rev, newRev := rollbackGapRevision(currentContext), rollbackGapRevision(nextContext)
	if rev == 0 && newRev == 0 && next[RollbackGapResolutionField] == nil && next[RollbackGapPriorResolutionsField] == nil {
		return nextContext, nil
	}

	merged := cloneAnyMap(nextContext)
	out := cloneAnyMap(next)
	merged[CompensationResultContextKey] = out
	for _, key := range []string{"job_id", "card_id", "execution_id", RollbackGapAgentIDField} {
		if value := stringField(cur, key); value != "" {
			out[key] = value
		}
	}
	// The adapter does not own the history or the current decision. A new
	// observation can supersede them but can never manufacture either one.
	for _, key := range []string{RollbackGapResolutionField, RollbackGapPriorResolutionsField,
		RollbackGapField, RollbackGapMissingCommandKey, RollbackGapRevisionField, RollbackGapDetectedAtField} {
		if value, ok := cur[key]; ok {
			out[key] = value
		} else {
			delete(out, key)
		}
	}
	if newRev != rev+1 || next[RollbackGapResolutionField] != nil {
		return merged, nil
	}
	gap, missing := stringField(next, RollbackGapField), stringField(next, RollbackGapMissingCommandKey)
	previous, previousID := stringField(cur, RollbackGapField), stringField(cur, RollbackGapMissingCommandKey)
	cleared := gap == "" && missing == "" && IsRollbackGap(previous)
	if !cleared && (!IsRollbackGap(gap) || missing == "" || (previous == gap && previousID == missing)) {
		return merged, nil
	}
	answer, resolved := ExtractRollbackGapResolution(cur)
	if resolved && RollbackGapResolutionMatchesEvidence(answer, gap, missing) {
		return merged, nil
	}
	out[RollbackGapRevisionField] = newRev
	delete(out, RollbackGapResolutionField)
	if cleared {
		delete(out, RollbackGapField)
		delete(out, RollbackGapMissingCommandKey)
		delete(out, RollbackGapDetectedAtField)
	} else {
		out[RollbackGapField], out[RollbackGapMissingCommandKey] = gap, missing
		if previousID != missing || stringField(cur, RollbackGapDetectedAtField) == "" {
			out[RollbackGapDetectedAtField] = next[RollbackGapDetectedAtField]
		}
	}
	if !resolved {
		return merged, nil
	}
	out[RollbackGapPriorResolutionsField] = AppendPriorRollbackGapResolution(ExtractPriorRollbackGapResolutions(cur), answer)
	return merged, &rollbackGapReopenAudit{
		Gap: gap, MissingCommandID: missing, Revision: newRev,
		PriorGap: answer.Gap, PriorMissingCommandID: answer.MissingCommandID,
		PriorDisposition: answer.Disposition, PriorRevision: answer.Revision,
	}
}

func validRollbackGapResolutionShape(res RollbackGapResolution) bool {
	return res.RunID != "" && res.TenantID != "" && res.OwnerID != "" && res.ActorID != "" &&
		res.CardID != "" && res.CompensationCardID != "" && res.ExecutionID != "" && res.JobID != "" &&
		res.AgentID != "" && res.MissingCommandID != "" && IsRollbackGap(res.Gap) &&
		VerifiedRollbackGapDisposition(res.Disposition) && res.PriorRevision >= 1 && res.Revision == res.PriorRevision+1
}

func resolutionToMap(res RollbackGapResolution) map[string]any {
	encoded, err := json.Marshal(res)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil
	}
	return out
}

func compensationMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	comp, _ := m[CompensationResultContextKey].(map[string]any)
	return comp
}

func cloneAnyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func int64Field(m map[string]any, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	raw, ok := m[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case float64:
		i := int64(v)
		return i, float64(i) == v
	case json.Number:
		i, err := v.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}
