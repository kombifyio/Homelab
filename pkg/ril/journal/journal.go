// Package journal keeps one fresh paid person's Journey D correlation and the
// Homelab step receipt it produced, so the product can read and sign its own
// execution and verification after Cloud cancels and deletes that customer
// (platform-7rni.6.17.1.3).
//
// The journal never stores a credential, an e-mail address, a tenant
// identifier or any tenant-scoped row. A binding row carries only the opaque
// references Cloud signed for the fresh person (h-<24 hex>), the candidate and
// the original Cloud run; an action row carries the product's own typed step
// receipt (homelab.ril-action-step-receipt/v1) and the sanitized RIL workflow
// audit of the same terminal card. The tenant transaction used while writing is
// the person's own, so tenant isolation and every card read stay exactly what
// they were.
package journal

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/secrets"
)

const (
	// BindingKind is the row the fresh person's own request declares.
	BindingKind = "binding"
	// ActionKind is the row one terminal governed action card produces.
	ActionKind = "action"

	// ActionObservationKind identifies the stored action payload.
	ActionObservationKind = "homelab.ril-action-observation/v1"

	// DefaultRetention matches Gateway's correlated audit window.
	DefaultRetention = 14 * 24 * time.Hour
)

// The correlation, candidate and opaque reference shapes of the registered
// Journey D reader protocol. A value outside them is never a selector.
const (
	CandidatePattern   = `^beta-[0-9]{4}-[0-9]{2}-[0-9]{2}\.[1-9][0-9]{0,5}$`
	CorrelationPattern = `^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`
	CloudRunPattern    = `^[1-9][0-9]{0,19}$`
	RefPattern         = `^h-[a-f0-9]{24}$`
)

var (
	candidateShape   = regexp.MustCompile(CandidatePattern)
	correlationShape = regexp.MustCompile(CorrelationPattern)
	cloudRunShape    = regexp.MustCompile(CloudRunPattern)
	refShape         = regexp.MustCompile(RefPattern)
)

// ErrNotFound reports a correlation with no live binding.
var ErrNotFound = errors.New("journey journal: correlation not found")

// ErrBindingMismatch reports selectors that do not describe the stored binding.
var ErrBindingMismatch = errors.New("journey journal: selectors do not match the binding")

// Binding is what the fresh person's own authenticated request declared.
type Binding struct {
	CorrelationID string `json:"correlation_id"`
	CandidateID   string `json:"candidate_id"`
	CloudRunID    string `json:"cloud_run_id"`
	PersonRef     string `json:"person_ref"`
	TenantRef     string `json:"tenant_ref"`
}

// Valid reports whether every selector has its registered shape.
func (b Binding) Valid() bool {
	return correlationShape.MatchString(b.CorrelationID) && candidateShape.MatchString(b.CandidateID) &&
		(b.CloudRunID == "" || cloudRunShape.MatchString(b.CloudRunID)) &&
		refShape.MatchString(b.PersonRef) && refShape.MatchString(b.TenantRef)
}

// Observation is one correlation's live binding and its action, if any.
type Observation struct {
	Binding    Binding         `json:"binding"`
	Action     json.RawMessage `json:"action,omitempty"`
	ObservedAt time.Time       `json:"observed_at"`
	ExpiresAt  time.Time       `json:"expires_at"`
}

// Opaque is the redaction Cloud signs for a person and tenant reference:
// h- followed by 24 hex characters of the SHA-256 of the identifier. It is the
// only way a stored identifier leaves this process.
func Opaque(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "h-" + hex.EncodeToString(sum[:])[:24]
}

// sameCloudRun admits the stored Cloud run, or any Cloud run when the binding
// declared none: Cloud's continuation sets the candidate and correlation
// headers, and the Cloud run header only where it has one to declare.
func sameCloudRun(stored, selected string) bool {
	return stored == "" || stored == selected
}

// Options configure a Store.
type Options struct {
	// Revision is the serving release the observations of this process bind.
	Revision string
	// Retention bounds a row's life; zero uses DefaultRetention.
	Retention time.Duration
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
}

// Store persists and reads Journey D observations.
type Store struct {
	db        *sql.DB
	receipts  actions.StepReceiptReader
	revision  string
	retention time.Duration
	now       func() time.Time
}

// New builds a Store over the application pool. receipts is the product's own
// typed step receipt reader; without it no action observation is written.
func New(db *sql.DB, receipts actions.StepReceiptReader, options Options) *Store {
	retention := options.Retention
	if retention <= 0 {
		retention = DefaultRetention
	}
	now := options.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &Store{db: db, receipts: receipts, revision: strings.TrimSpace(options.Revision), retention: retention, now: now}
}

// Bind records the binding the fresh person's own request declared. A repeat of
// the same correlation keeps the first binding: the references Cloud signed do
// not change between the person's calls, and a second producer of another
// identity never replaces it.
func (s *Store) Bind(ctx context.Context, binding Binding) error {
	if s == nil || s.db == nil {
		return errors.New("journey journal: database not configured")
	}
	if !binding.Valid() {
		return errors.New("journey journal: binding selectors are malformed")
	}
	now := s.now()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO journey_d_observations
			(correlation_id, kind, candidate_id, cloud_run_id, person_ref, tenant_ref, observed_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (correlation_id, kind) DO NOTHING`,
		binding.CorrelationID, BindingKind, binding.CandidateID, binding.CloudRunID,
		binding.PersonRef, binding.TenantRef, now, now.Add(s.retention)); err != nil {
		return err
	}
	// Retention is enforced on write over the whole table: a person Cloud deletes
	// never returns to prune their own rows, so nothing else can.
	_, err := s.db.ExecContext(ctx, `DELETE FROM journey_d_observations WHERE expires_at <= $1`, now)
	return err
}

// Observe records the step receipt and workflow audit of one terminal card, for
// the live correlation of the card's own person and tenant. A card whose person
// holds no binding records nothing: the journal never invents a correlation.
func (s *Store) Observe(ctx context.Context, tenantID, ownerID, cardID string) error {
	if s == nil || s.db == nil || s.receipts == nil {
		return nil
	}
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(ownerID) == "" || strings.TrimSpace(cardID) == "" {
		return nil
	}
	binding, err := s.bindingFor(ctx, Opaque(strings.TrimSpace(ownerID)), Opaque(strings.TrimSpace(tenantID)))
	if err != nil || binding == nil {
		return err
	}
	audit, auditErr := s.workflowAudit(ctx, tenantID, ownerID, cardID)
	// The admission is recorded before the card's own receipt and does not
	// depend on it: the Guard this tenant executed through is evidence of its
	// own, and a card that never reached a terminal receipt must not drop it. It
	// is addressed by the run's own server, so an unreadable audit records none.
	var guardErr error
	if auditErr == nil {
		guardErr = s.observeGuard(ctx, binding, tenantID, ownerID, auditServerID(audit))
	}
	// The receipt keeps its earlier precedence over the audit: a card without a
	// terminal receipt is no conflict of this journal's.
	receipt, err := s.receipts.StepReceipt(ctx, tenantID, ownerID, cardID)
	if errors.Is(err, actions.ErrCardNotFound) || errors.Is(err, actions.ErrCardConflict) {
		return guardErr
	}
	if err != nil {
		return err
	}
	if auditErr != nil {
		return auditErr
	}
	if audit != nil && audit.CardID != receipt.ActionCardID {
		// The run does not belong to this card; nothing correlates it.
		return guardErr
	}
	payload, err := json.Marshal(actionObservation{
		SchemaVersion: 1,
		Kind:          ActionObservationKind,
		Revision:      s.revision,
		ActionCardID:  receipt.ActionCardID,
		ExecutionID:   receipt.ExecutionID,
		TraceID:       receipt.TraceID,
		Receipt:       projectReceipt(*receipt),
		Audit:         audit,
	})
	if err != nil {
		return err
	}
	// The payload is secret-scanned before it is stored: a caller-supplied
	// identifier that is secret-shaped refuses the observation outright rather
	// than reaching the table, the response or an artifact.
	if scanned := secrets.Redact(string(payload)); scanned != string(payload) {
		return errors.New("journey journal: the observation is secret-shaped")
	}
	now := s.now()
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO journey_d_observations
			(correlation_id, kind, candidate_id, cloud_run_id, person_ref, tenant_ref, observed_at, expires_at, payload_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (correlation_id, kind) DO UPDATE SET
			observed_at = EXCLUDED.observed_at, expires_at = EXCLUDED.expires_at, payload_json = EXCLUDED.payload_json`,
		binding.CorrelationID, ActionKind, binding.CandidateID, binding.CloudRunID,
		binding.PersonRef, binding.TenantRef, now, now.Add(s.retention), payload)
	if err != nil {
		return err
	}
	return guardErr
}

// auditServerID is the runtime server one terminal run executed on: the exact
// admission the Guard reader can prove, never "the tenant's newest target".
func auditServerID(audit *workflowAudit) string {
	if audit == nil {
		return ""
	}
	return audit.ServerID
}

// Read returns the live observation of one correlation. Selectors other than
// the correlation are verified against the stored binding, so a reader cannot
// address another person's evidence with a guessed correlation.
func (s *Store) Read(ctx context.Context, selector Binding) (*Observation, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("journey journal: database not configured")
	}
	stored, err := s.bindingByCorrelation(ctx, selector.CorrelationID)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, nil
	}
	if stored.CandidateID != selector.CandidateID || stored.PersonRef != selector.PersonRef ||
		stored.TenantRef != selector.TenantRef || !sameCloudRun(stored.CloudRunID, selector.CloudRunID) {
		return nil, ErrBindingMismatch
	}
	observation := &Observation{Binding: *stored}
	now := s.now()
	var expiresAt time.Time
	var payload []byte
	// The action is addressed by the binding's own identity selectors as well as
	// the correlation, so a later holder of the correlation can never read an
	// earlier person's payload.
	err = s.db.QueryRowContext(ctx,
		`SELECT observed_at, expires_at, payload_json FROM journey_d_observations
		 WHERE correlation_id = $1 AND kind = $2 AND expires_at > $3
		   AND person_ref = $4 AND tenant_ref = $5 AND candidate_id = $6`,
		selector.CorrelationID, ActionKind, now,
		stored.PersonRef, stored.TenantRef, stored.CandidateID).Scan(&observation.ObservedAt, &expiresAt, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return observation, nil
	}
	if err != nil {
		return nil, err
	}
	observation.ExpiresAt = expiresAt
	observation.Action = json.RawMessage(payload)
	return observation, nil
}

func (s *Store) bindingByCorrelation(ctx context.Context, correlationID string) (*Binding, error) {
	if !correlationShape.MatchString(correlationID) {
		return nil, ErrNotFound
	}
	return s.scanBinding(ctx,
		`SELECT correlation_id, candidate_id, cloud_run_id, person_ref, tenant_ref FROM journey_d_observations
		 WHERE correlation_id = $1 AND kind = $2 AND expires_at > $3`,
		correlationID, BindingKind, s.now())
}

func (s *Store) bindingFor(ctx context.Context, personRef, tenantRef string) (*Binding, error) {
	return s.scanBinding(ctx,
		`SELECT correlation_id, candidate_id, cloud_run_id, person_ref, tenant_ref FROM journey_d_observations
		 WHERE person_ref = $1 AND tenant_ref = $2 AND kind = $3 AND expires_at > $4
		 ORDER BY observed_at DESC LIMIT 1`,
		personRef, tenantRef, BindingKind, s.now())
}

func (s *Store) scanBinding(ctx context.Context, query string, args ...any) (*Binding, error) {
	var binding Binding
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&binding.CorrelationID, &binding.CandidateID,
		&binding.CloudRunID, &binding.PersonRef, &binding.TenantRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &binding, nil
}

// workflowAudit projects only the sanitized run and step history of the card's
// own run: no input, output, context, idempotency key, raw error or connector
// material crosses into the observation.
func (s *Store) workflowAudit(ctx context.Context, tenantID, ownerID, cardID string) (*workflowAudit, error) {
	tx, err := tenantcontext.Begin(ctx, s.db, nil, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var run workflowAudit
	err = tx.QueryRowContext(ctx, `
		SELECT run_id, type, status, current_step, COALESCE(server_id,''), COALESCE(card_id,''), started_at, finished_at
		FROM ril_workflow_runs
		WHERE tenant_id = $1 AND card_id = $2 AND owner_id = $3
		ORDER BY created DESC LIMIT 1`, tenantID, cardID, ownerID).
		Scan(&run.RunID, &run.Type, &run.Status, &run.CurrentStep, &run.ServerID, &run.CardID, &run.StartedAt, &run.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT step_index, name, status, attempt, started_at, finished_at
		FROM ril_workflow_steps WHERE run_id = $1 ORDER BY step_index, attempt`, run.RunID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var step workflowAuditStep
		if err := rows.Scan(&step.StepIndex, &step.Name, &step.Status, &step.Attempt, &step.StartedAt, &step.FinishedAt); err != nil {
			return nil, err
		}
		run.Steps = append(run.Steps, step)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &run, nil
}

// actionObservation is the stored action payload: the product's typed step
// receipt plus the audit of the run that produced it.
type actionObservation struct {
	SchemaVersion int            `json:"schema_version"`
	Kind          string         `json:"kind"`
	Revision      string         `json:"revision"`
	ActionCardID  string         `json:"action_card_id"`
	ExecutionID   string         `json:"execution_id"`
	TraceID       string         `json:"trace_id"`
	Receipt       actionReceipt  `json:"receipt"`
	Audit         *workflowAudit `json:"audit,omitempty"`
}

// actionReceipt is the explicit projection of the typed step receipt. It names
// every exported field, so no column or contract field can escape into an
// artifact: the evidence record's own tenant identifier is deliberately absent.
type actionReceipt struct {
	APIVersion   string                    `json:"api_version"`
	ActionCardID string                    `json:"action_card_id"`
	ExecutionID  string                    `json:"execution_id"`
	TraceID      string                    `json:"trace_id"`
	Approval     actionReceiptApproval     `json:"approval"`
	Execution    actionReceiptExecution    `json:"execution"`
	Verification actionReceiptVerification `json:"verification"`
	Evidence     actionEvidence            `json:"evidence"`
}

// actionReceiptApproval is the approval cross-link of the receipt.
type actionReceiptApproval struct {
	ReceiptRef  string `json:"receipt_ref"`
	ReceiptHash string `json:"receipt_hash"`
	DecisionID  string `json:"decision_id"`
	Class       string `json:"class"`
	ApprovedAt  string `json:"approved_at"`
}

// actionReceiptExecution is the persisted execution the card recorded.
type actionReceiptExecution struct {
	Step          string `json:"step"`
	Status        string `json:"status"`
	Executions    int64  `json:"executions"`
	Completions   int64  `json:"completions"`
	ExactlyOnce   bool   `json:"exactly_once"`
	RequestDigest string `json:"request_digest"`
	EvidenceID    string `json:"evidence_id"`
	ExecutorRef   string `json:"executor_ref"`
	TargetRef     string `json:"target_ref"`
	StartedAt     string `json:"started_at,omitempty"`
	CompletedAt   string `json:"completed_at,omitempty"`
}

// actionReceiptVerification is the verification readback of that execution.
type actionReceiptVerification struct {
	Step                 string                    `json:"step"`
	Kind                 string                    `json:"kind"`
	Status               string                    `json:"status"`
	RuntimeStateObserved bool                      `json:"runtime_state_observed"`
	Checks               []actionVerificationCheck `json:"checks"`
	EvaluatedAt          string                    `json:"evaluated_at"`
}

// actionVerificationCheck is one closed, public-safe check result.
type actionVerificationCheck struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// actionEvidence is the deployed stackkit.ril-action-evidence/v1 record without
// the tenant identifier its own wire carries.
type actionEvidence struct {
	APIVersion            string                     `json:"api_version"`
	EvidenceID            string                     `json:"evidence_id"`
	ActionCardID          string                     `json:"action_card_id"`
	ExecutionID           string                     `json:"execution_id"`
	TraceID               string                     `json:"trace_id"`
	StackID               string                     `json:"stack_id"`
	PrimitiveID           string                     `json:"primitive_id"`
	PrimitiveContractHash string                     `json:"primitive_contract_hash"`
	ResolvedPlanHash      string                     `json:"resolved_plan_hash"`
	RequestDigest         string                     `json:"request_digest"`
	ExecutorRef           string                     `json:"executor_ref"`
	TargetRef             string                     `json:"target_ref"`
	Status                string                     `json:"status"`
	Verification          actionEvidenceVerification `json:"verification"`
	Recovery              actionEvidenceRecovery     `json:"recovery"`
	SummaryCodes          []string                   `json:"summary_codes"`
	EvaluatedAt           string                     `json:"evaluated_at"`
}

// actionEvidenceVerification is the closed verification of the deployed record.
type actionEvidenceVerification struct {
	Kind                 string                    `json:"kind"`
	Status               string                    `json:"status"`
	RuntimeStateObserved bool                      `json:"runtime_state_observed"`
	Checks               []actionVerificationCheck `json:"checks"`
}

// actionEvidenceRecovery is the governed recovery disposition.
type actionEvidenceRecovery struct {
	Kind         string `json:"kind"`
	Status       string `json:"status"`
	PrimitiveRef string `json:"primitive_ref,omitempty"`
}

// projectReceipt maps the typed receipt one field at a time.
func projectReceipt(receipt rilaction.StepReceipt) actionReceipt {
	checks := make([]actionVerificationCheck, 0, len(receipt.Verification.Checks))
	for _, check := range receipt.Verification.Checks {
		checks = append(checks, actionVerificationCheck{ID: check.ID, Status: check.Status})
	}
	evidenceChecks := make([]actionVerificationCheck, 0, len(receipt.Evidence.Verification.Checks))
	for _, check := range receipt.Evidence.Verification.Checks {
		evidenceChecks = append(evidenceChecks, actionVerificationCheck{ID: check.ID, Status: check.Status})
	}
	return actionReceipt{
		APIVersion:   receipt.APIVersion,
		ActionCardID: receipt.ActionCardID,
		ExecutionID:  receipt.ExecutionID,
		TraceID:      receipt.TraceID,
		Approval: actionReceiptApproval{
			ReceiptRef: receipt.Approval.ReceiptRef, ReceiptHash: receipt.Approval.ReceiptHash,
			DecisionID: receipt.Approval.DecisionID, Class: string(receipt.Approval.Class),
			ApprovedAt: receipt.Approval.ApprovedAt,
		},
		Execution: actionReceiptExecution{
			Step: receipt.Execution.Step, Status: receipt.Execution.Status,
			Executions: receipt.Execution.Executions, Completions: receipt.Execution.Completions,
			ExactlyOnce: receipt.Execution.ExactlyOnce, RequestDigest: receipt.Execution.RequestDigest,
			EvidenceID: receipt.Execution.EvidenceID, ExecutorRef: receipt.Execution.ExecutorRef,
			TargetRef: receipt.Execution.TargetRef, StartedAt: receipt.Execution.StartedAt,
			CompletedAt: receipt.Execution.CompletedAt,
		},
		Verification: actionReceiptVerification{
			Step: receipt.Verification.Step, Kind: receipt.Verification.Kind,
			Status: receipt.Verification.Status, RuntimeStateObserved: receipt.Verification.RuntimeStateObserved,
			Checks: checks, EvaluatedAt: receipt.Verification.EvaluatedAt,
		},
		Evidence: actionEvidence{
			APIVersion: receipt.Evidence.APIVersion, EvidenceID: receipt.Evidence.EvidenceID,
			ActionCardID: receipt.Evidence.ActionCardID, ExecutionID: receipt.Evidence.ExecutionID,
			TraceID: receipt.Evidence.TraceID, StackID: receipt.Evidence.StackID,
			PrimitiveID: receipt.Evidence.PrimitiveID, PrimitiveContractHash: receipt.Evidence.PrimitiveContractHash,
			ResolvedPlanHash: receipt.Evidence.ResolvedPlanHash, RequestDigest: receipt.Evidence.RequestDigest,
			ExecutorRef: receipt.Evidence.ExecutorRef, TargetRef: receipt.Evidence.TargetRef,
			Status: receipt.Evidence.Status,
			Verification: actionEvidenceVerification{
				Kind: receipt.Evidence.Verification.Kind, Status: receipt.Evidence.Verification.Status,
				RuntimeStateObserved: receipt.Evidence.Verification.RuntimeStateObserved, Checks: evidenceChecks,
			},
			Recovery: actionEvidenceRecovery{
				Kind: receipt.Evidence.Recovery.Kind, Status: receipt.Evidence.Recovery.Status,
				PrimitiveRef: receipt.Evidence.Recovery.PrimitiveRef,
			},
			SummaryCodes: append([]string(nil), receipt.Evidence.SummaryCodes...),
			EvaluatedAt:  receipt.Evidence.EvaluatedAt,
		},
	}
}

// workflowAudit is the sanitized native workflow audit of one RIL run.
type workflowAudit struct {
	RunID       string              `json:"run_id"`
	Type        string              `json:"type"`
	Status      string              `json:"status"`
	CurrentStep int                 `json:"current_step"`
	ServerID    string              `json:"server_id,omitempty"`
	CardID      string              `json:"card_id"`
	StartedAt   *time.Time          `json:"started_at,omitempty"`
	FinishedAt  *time.Time          `json:"finished_at,omitempty"`
	Steps       []workflowAuditStep `json:"steps"`
}

// workflowAuditStep is one sanitized step checkpoint of that run.
type workflowAuditStep struct {
	StepIndex  int        `json:"step_index"`
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	Attempt    int        `json:"attempt"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}
