package actions

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
)

var (
	ErrCardNotFound         = errors.New("RIL action card not found")
	ErrCardConflict         = errors.New("RIL action card state conflict")
	ErrCardRevisionMismatch = fmt.Errorf("%w: revision mismatch", ErrCardConflict)
	// ErrReservationConflict reports that a shared service-action reservation
	// identity is already held by another durable record.
	ErrReservationConflict        = fmt.Errorf("%w: reservation identity already held", ErrCardConflict)
	ErrApprovalRequired           = errors.New("RIL action card approval required")
	ErrGrantRequired              = errors.New("RIL action card delegated grant required")
	ErrConnectorBindingRequired   = errors.New("RIL action card exact connector binding required")
	ErrConnectorGrantInsufficient = errors.New("RIL action card connector grant insufficient")
	ErrExecutionAdmission         = errors.New("RIL action execution admission rejected")
	// ErrInventoryRevisionStale: the server's locked inventory revision no
	// longer matches the expected inventory revision confirmed by the caller.
	ErrInventoryRevisionStale = fmt.Errorf("%w: inventory revision stale", ErrExecutionAdmission)
	// ErrRetryInterlocked: Gateway K40 holds an explicit active escalation retry
	// interlock for this adopted application target until acknowledged/released.
	ErrRetryInterlocked = fmt.Errorf("%w: escalation retry interlock active", ErrExecutionAdmission)
	// ErrRestartNotEligible: Gateway managed-restart-eligibility answered
	// eligible=false (disabled self-healing policy or active escalation interlock).
	ErrRestartNotEligible  = fmt.Errorf("%w: managed restart not eligible", ErrExecutionAdmission)
	ErrExecutionInProgress = errors.New("RIL action card execution in progress")
	// ErrOutcomeUnresolved: an earlier change of the same server has ended without
	// a known outcome, and nothing else changes that server before it is settled.
	ErrOutcomeUnresolved = errors.New("RIL action outcome of an earlier change is not known yet")
	// ErrAdmissionUnavailable is a failed lookup. It refuses nothing: the same
	// request can be admitted when the lookup works again.
	ErrAdmissionUnavailable = errors.New("RIL action execution admission unavailable")
	// ErrConsentMissing: the household owner has not approved this action for
	// the adopted application it reaches.
	ErrConsentMissing = errors.New("the household owner has not approved this for the application")
	// ErrConsentSuperseded: the card was prepared under another approval than
	// the one in force now, so nobody approved it under this one.
	ErrConsentSuperseded = errors.New("the action was prepared under another approval")
	// ErrCommandChannelUnsupported: the way this installation sends commands to
	// its servers carries no governed action, so none is prepared or begun.
	ErrCommandChannelUnsupported = errors.New("the command channel of this installation carries no governed action")
)

// InventoryRevisionStaleError reports that the locked server's inventory
// revision drifted away from the caller's expected inventory revision before
// execution was admitted.
type InventoryRevisionStaleError struct {
	Expected int64
	Current  int64
}

func (e *InventoryRevisionStaleError) Error() string {
	return fmt.Sprintf("inventory revision is stale (expected %d, current %d)", e.Expected, e.Current)
}

func (e *InventoryRevisionStaleError) Unwrap() error {
	return ErrInventoryRevisionStale
}

// RefuseAdmission turns the answer of a target check into a refusal. A failed
// database or network lookup is not an answer and stays unavailable.
func RefuseAdmission(err error) error {
	var database *pgconn.PgError
	var network net.Error
	switch {
	case errors.Is(err, ErrAdmissionUnavailable), errors.Is(err, ErrExecutionAdmission),
		errors.Is(err, ErrOutcomeUnresolved), errors.Is(err, ErrExecutionInProgress):
		return err
	case errors.As(err, &database), errors.As(err, &network), errors.Is(err, driver.ErrBadConn),
		errors.Is(err, sql.ErrConnDone), errors.Is(err, sql.ErrTxDone), errors.Is(err, context.Canceled),
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return fmt.Errorf("%w: %w", ErrAdmissionUnavailable, err)
	default:
		return fmt.Errorf("%w: %w", ErrExecutionAdmission, err)
	}
}

type ActionTemplate struct {
	StackID          string                       `json:"stack_id"`
	Primitive        rilaction.PrimitiveBinding   `json:"primitive"`
	ResolvedPlanHash string                       `json:"resolved_plan_hash"`
	Grant            *rilaction.GrantBinding      `json:"grant,omitempty"`
	ConnectorBinding *ConnectorBindingExpectation `json:"connector_binding,omitempty"`
	Target           rilaction.TargetBinding      `json:"target"`
	Inputs           []rilaction.Input            `json:"inputs,omitempty"`
	EvidenceSinkRef  string                       `json:"evidence_sink_ref"`
	// UndoOf is the card whose host action this card undoes. Homelab sets it;
	// a caller that creates a card cannot. It is a record, not an authority.
	UndoOf string `json:"undo_of,omitempty"`
	// ConsentDigest names the household owner's approval this card was prepared
	// under, when it reaches an adopted application. Homelab sets it; a caller
	// cannot. Only while exactly that approval is in force can the card run.
	ConsentDigest string `json:"consent_digest,omitempty"`
}

type GovernedCard struct {
	ID                 string              `json:"id"`
	TenantID           string              `json:"-"`
	OwnerSubjectID     string              `json:"-"`
	ServerID           string              `json:"server_id"`
	Title              string              `json:"title"`
	Severity           string              `json:"severity"`
	Status             string              `json:"status"`
	Template           ActionTemplate      `json:"action"`
	Approval           *ApprovalRecord     `json:"approval,omitempty"`
	ExecutionID        string              `json:"execution_id,omitempty"`
	TraceID            string              `json:"trace_id,omitempty"`
	IdempotencyKey     string              `json:"-"`
	Evidence           *rilaction.Evidence `json:"evidence,omitempty"`
	ExecutionAdmission *ExecutionAdmission `json:"-"`
	ErrorCode          string              `json:"error_code,omitempty"`
	// Read from the stored template. Neither the generic create body nor an
	// execute or resume request can set or replace the confirmed revision.
	ExpectedInventoryRevision int64 `json:"-"`
	// OpenDefaultAllowed and RequiresHumanApproval are the authoritative
	// self-heal verdict of this card. They are stamped on every read and every
	// creation from the governed template itself
	// (EvaluateOpenDefaultSelfHealPolicy) and are never accepted from a
	// request payload, so a caller cannot claim an open default.
	OpenDefaultAllowed    bool  `json:"open_default_allowed"`
	RequiresHumanApproval bool  `json:"requires_human_approval"`
	CardRevision          int64 `json:"card_revision"`
	// FunctionalCheckStatus and PostRestartFunctionalCheckStatus project the
	// closed post-restart functional-check status for adopted-application
	// restart cards ("not_run", "pending", "running", "passed", "failed",
	// "unknown"), derived strictly from closed evidence summary codes and card
	// state. Always empty for native StackKits cards.
	FunctionalCheckStatus            string     `json:"functional_check_status,omitempty"`
	PostRestartFunctionalCheckStatus string     `json:"post_restart_functional_check_status,omitempty"`
	CreatedAt                        time.Time  `json:"created_at"`
	UpdatedAt                        time.Time  `json:"updated_at"`
	ApprovedAt                       *time.Time `json:"approved_at,omitempty"`
	DeniedAt                         *time.Time `json:"denied_at,omitempty"`
	ExecutionStartedAt               *time.Time `json:"execution_started_at,omitempty"`
	CompletedAt                      *time.Time `json:"completed_at,omitempty"`
}

type ApprovalRecord struct {
	ReceiptRef       string                  `json:"receipt_ref"`
	ReceiptHash      string                  `json:"receipt_hash"`
	ActorSubjectID   string                  `json:"actor_subject_id"`
	Class            rilaction.ApprovalClass `json:"class"`
	AuditCorrelation string                  `json:"audit_correlation_id"`
	ApprovedAt       time.Time               `json:"approved_at"`
	ValidUntil       time.Time               `json:"valid_until"`
}

func (a *ApprovalRecord) binding() rilaction.ApprovalBinding {
	return rilaction.ApprovalBinding{
		ReceiptRef: a.ReceiptRef, ReceiptHash: a.ReceiptHash, Decision: string(StatusApproved), Class: a.Class,
		ApprovedAt: a.ApprovedAt.Format(time.RFC3339Nano), ValidUntil: a.ValidUntil.Format(time.RFC3339Nano),
	}
}

type CreateGovernedCard struct {
	ID             string
	TenantID       string
	OwnerSubjectID string
	ServerID       string
	Title          string
	Severity       string
	Template       ActionTemplate
	// ExpectedInventoryRevision, when > 0, binds card creation to the locked
	// server inventory revision the caller confirmed. Zero keeps existing
	// callers unchanged.
	ExpectedInventoryRevision int64
}

type BeginExecution struct {
	TenantID            string
	OwnerSubjectID      string
	CardID              string
	ExecutionID         string
	TraceID             string
	IdempotencyKey      string
	Now                 time.Time
	ConnectorProjection *ConnectorBindingProjection
	// OwnerApproved says the signed-in Owner pressed this action in their own
	// browser session. It counts only on a self-hosted Homelab
	// (ConfigureOwnerDecision) and never leaves the request that carried it:
	// the background run of an admitted card does not need it.
	OwnerApproved bool `json:"-"`
}

type BeginDisposition string

const (
	BeginAcquired BeginDisposition = "acquired"
	BeginReplay   BeginDisposition = "replay"
)

type BeginResult struct {
	Disposition BeginDisposition
	Card        *GovernedCard
	Request     rilaction.Request
	Admission   ExecutionAdmission
}

type Authority interface {
	Create(context.Context, CreateGovernedCard) (*GovernedCard, error)
	Get(context.Context, string, string, string) (*GovernedCard, error)
	List(context.Context, string, string) ([]GovernedCard, error)
	Approve(context.Context, string, string, string, string, time.Time) (*GovernedCard, error)
	Deny(context.Context, string, string, string, string, time.Time) (*GovernedCard, error)
	Begin(context.Context, BeginExecution) (BeginResult, error)
	Complete(context.Context, string, string, rilaction.Evidence, string, time.Time) (*GovernedCard, error)
	Fail(context.Context, string, string, string, string, time.Time) (*GovernedCard, error)
	// DismissUnstarted closes an approved card whose approval or grant is over
	// before any execution began.
	DismissUnstarted(ctx context.Context, tenantID, ownerID, cardID string, now time.Time) (*GovernedCard, error)
}

type PostgresAuthority struct {
	db                 *sql.DB
	channelUnsupported bool
	executorBound      ExecutorBoundAdmission
	decisionGateway    RILDecisionGateway
	ownerDecides       bool
	terminalObserver   func(tenantID, ownerID string)
}

func (s *PostgresAuthority) ConfigureTerminalObserver(observer func(tenantID, ownerID string)) {
	s.terminalObserver = observer
}

func (s *PostgresAuthority) ConfigureRILDecisionGateway(gateway RILDecisionGateway) {
	s.decisionGateway = gateway
}

func NewPostgresAuthority(db *sql.DB) *PostgresAuthority { return &PostgresAuthority{db: db} }

var _ Authority = (*PostgresAuthority)(nil)
