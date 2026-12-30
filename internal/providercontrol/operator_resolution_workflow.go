package providercontrol

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/kombifyio/homelab/internal/providerevidence"
)

// ProvisionResolutionProvider contains only the provider-specific read and
// evidence-verification seams needed by Operator Reconcile. Workflow ordering,
// replay keys, revisions, and custody mutations stay in providercontrol.
type ProvisionResolutionProvider interface {
	ProvisionResolutionVerifier
	BuildProvisionDiscoveryRequest(
		context.Context, OperationRecord, uint64, string, string,
	) (RecordProvisionDiscoveryRequest, error)
}

type provisionResolutionOperationLoader interface {
	LoadOperation(context.Context, string, string) (OperationRecord, error)
}

// ProvisionResolutionApplication is the single provider-neutral application
// boundary for resolving one guarded at-most-once provision. Implementations
// may observe provider state but can never retry provider creation.
type ProvisionResolutionApplication interface {
	ResolveProvisionOperation(context.Context, ProvisionResolutionWorkflowRequest) (ProvisionResolutionWorkflowResult, error)
}

// ProvisionResolutionWorkflowRequest is the operator identity and exact
// confirmation for one already-parked provision operation. Provider handles,
// candidate counts, revisions, and replay keys are never caller supplied.
type ProvisionResolutionWorkflowRequest struct {
	TenantID          string
	OperationID       string
	OperatorSubjectID string
	Confirmation      string
	// ProviderStatement is required to confirm that an unanswered create made
	// nothing where the provider's API cannot show it.
	ProviderStatement *providerevidence.ProviderStatement `json:",omitempty"`
}

// ProvisionDiscoveryWorkflowRequest identifies the first, read-only operator
// step. Provider handles, candidate counts, outcomes, and revisions are never
// accepted from the caller.
type ProvisionDiscoveryWorkflowRequest struct {
	TenantID          string
	OperationID       string
	OperatorSubjectID string
}

// ProvisionDiscoveryWorkflowResult reports the immutable provider-derived
// observation and whether this call appended it.
type ProvisionDiscoveryWorkflowResult struct {
	Observation ProvisionDiscoveryObservation
	Operation   OperationRecord
	Created     bool
	// CorrelationName is the create's name at the provider, for the support case.
	CorrelationName string
}

// ProvisionResolutionWorkflowResult reports the immutable decision and the
// resulting provider-control operation head.
type ProvisionResolutionWorkflowResult struct {
	Observation      ProvisionDiscoveryObservation
	Decision         ProvisionResolutionDecision
	Operation        OperationRecord
	DiscoveryCreated bool
	DecisionCreated  bool
}

// ProvisionResolutionWorkflow is the single provider-neutral orchestration
// path for zero/one/many candidate resolution. It cannot dispatch, retry, or
// delete a provider resource.
type ProvisionResolutionWorkflow struct {
	operations provisionResolutionOperationLoader
	store      ProvisionResolutionStore
	provider   ProvisionResolutionProvider
}

func NewProvisionResolutionWorkflow(
	operations provisionResolutionOperationLoader,
	store ProvisionResolutionStore,
	provider ProvisionResolutionProvider,
) (*ProvisionResolutionWorkflow, error) {
	if operations == nil || store == nil || provider == nil {
		return nil, fmt.Errorf("%w: operation loader, resolution store, and provider are required", ErrInvalidRequest)
	}
	return &ProvisionResolutionWorkflow{operations: operations, store: store, provider: provider}, nil
}

// Resolve discovers and decides in one step, without an operator in between.
// It therefore adopts what it finds, but concludes that nothing was created
// only from provider evidence (requireProvenAbsence).
func (w *ProvisionResolutionWorkflow) Resolve(
	ctx context.Context,
	request ProvisionResolutionWorkflowRequest,
) (ProvisionResolutionWorkflowResult, error) {
	if w == nil || w.operations == nil || w.store == nil || w.provider == nil {
		return ProvisionResolutionWorkflowResult{}, fmt.Errorf("%w: provision resolution workflow is not configured", ErrInvalidRequest)
	}
	tenantID := strings.TrimSpace(request.TenantID)
	operationID := strings.TrimSpace(request.OperationID)
	operatorSubjectID := strings.TrimSpace(request.OperatorSubjectID)
	confirmation := strings.TrimSpace(request.Confirmation)
	if tenantID == "" || operationID == "" || operatorSubjectID == "" || confirmation == "" {
		return ProvisionResolutionWorkflowResult{}, fmt.Errorf("%w: tenant, operation, operator, and confirmation are required", ErrInvalidRequest)
	}

	discovery, err := w.discover(ctx, ProvisionDiscoveryWorkflowRequest{
		TenantID: tenantID, OperationID: operationID, OperatorSubjectID: operatorSubjectID,
	}, requireProvenAbsence, true)
	if err != nil {
		return ProvisionResolutionWorkflowResult{}, err
	}
	return w.commit(ctx, discovery.Operation, discovery.Observation, operatorSubjectID, confirmation, nil, discovery.Created)
}

// Discover performs only the certified provider read and appends what it found.
// An empty read is returned but not recorded: observations are immutable, and
// the server may still appear before the operator confirms.
func (w *ProvisionResolutionWorkflow) Discover(
	ctx context.Context,
	request ProvisionDiscoveryWorkflowRequest,
) (ProvisionDiscoveryWorkflowResult, error) {
	return w.discover(ctx, request, nil, false)
}

// discover resumes a recorded observation or records a fresh one. admit may
// refuse the fresh read before anything is recorded. A recorded empty
// observation never hides a server that appeared later: the later read is
// recorded beside it, under its own key, and is used from then on.
func (w *ProvisionResolutionWorkflow) discover(
	ctx context.Context,
	request ProvisionDiscoveryWorkflowRequest,
	admit func(OperationRecord, RecordProvisionDiscoveryRequest) error,
	recordEmpty bool,
) (ProvisionDiscoveryWorkflowResult, error) {
	record, revision, err := w.loadDiscoveryTarget(ctx, request)
	if err != nil {
		return ProvisionDiscoveryWorkflowResult{}, err
	}
	discoveryKey := fmt.Sprintf("provision-discovery:%s:%d", strings.TrimSpace(request.OperationID), revision)
	stored, found, err := w.loadDiscovery(ctx, request, discoveryKey)
	if err != nil {
		return ProvisionDiscoveryWorkflowResult{}, err
	}
	if !found || len(stored.Candidates) == 0 {
		fresh, buildErr := w.buildAdmittedDiscovery(
			ctx, record, revision, strings.TrimSpace(request.OperatorSubjectID), discoveryKey, admit,
		)
		if buildErr != nil {
			return ProvisionDiscoveryWorkflowResult{}, buildErr
		}
		if len(fresh.Candidates) == 0 && !recordEmpty {
			return ProvisionDiscoveryWorkflowResult{Operation: record, Observation: ProvisionDiscoveryObservation{
				TenantID: fresh.TenantID, OperationID: fresh.OperationID, LeaseID: record.Command.LeaseID,
				CollectedAt: fresh.CollectedAt,
			}, CorrelationName: fresh.CorrelationName}, nil
		}
		if !found || len(fresh.Candidates) != 0 {
			if found {
				fresh.IdempotencyKey = discoveryKey + lateDiscoverySuffix
			}
			recorded, created, recordErr := w.store.RecordProvisionDiscovery(ctx, fresh)
			return ProvisionDiscoveryWorkflowResult{
				Observation: recorded, Operation: record, Created: created, CorrelationName: fresh.CorrelationName,
			}, recordErr
		}
	}
	// Resume never replaces immutable discovery. Reverification proves the
	// same provider graph is still current before the decision CAS.
	if err := w.provider.VerifyProvisionDiscovery(ctx, record, stored); err != nil {
		return ProvisionDiscoveryWorkflowResult{}, provisionResolutionVerificationError(ctx, err)
	}
	return ProvisionDiscoveryWorkflowResult{Observation: stored, Operation: record}, nil
}

// lateDiscoverySuffix keys the observation of a server that appeared after an
// empty one was recorded for the same revision.
const lateDiscoverySuffix = ":late"

func (w *ProvisionResolutionWorkflow) loadDiscovery(
	ctx context.Context, request ProvisionDiscoveryWorkflowRequest, key string,
) (ProvisionDiscoveryObservation, bool, error) {
	tenantID, operationID := strings.TrimSpace(request.TenantID), strings.TrimSpace(request.OperationID)
	stored, found, err := w.store.LoadProvisionDiscovery(ctx, tenantID, operationID, key)
	if err != nil || !found || len(stored.Candidates) != 0 {
		return stored, found, err
	}
	late, foundLate, err := w.store.LoadProvisionDiscovery(ctx, tenantID, operationID, key+lateDiscoverySuffix)
	if err != nil || foundLate {
		return late, foundLate, err
	}
	return stored, true, nil
}

func (w *ProvisionResolutionWorkflow) loadDiscoveryTarget(
	ctx context.Context, request ProvisionDiscoveryWorkflowRequest,
) (OperationRecord, uint64, error) {
	if w == nil || w.operations == nil || w.store == nil || w.provider == nil {
		return OperationRecord{}, 0, fmt.Errorf("%w: provision resolution workflow is not configured", ErrInvalidRequest)
	}
	tenantID, operationID := strings.TrimSpace(request.TenantID), strings.TrimSpace(request.OperationID)
	if tenantID == "" || operationID == "" || strings.TrimSpace(request.OperatorSubjectID) == "" {
		return OperationRecord{}, 0, fmt.Errorf("%w: tenant, operation, and operator are required", ErrInvalidRequest)
	}
	record, err := w.operations.LoadOperation(ctx, tenantID, operationID)
	if err != nil {
		return OperationRecord{}, 0, err
	}
	revision, err := w.store.LoadProvisionResolutionRevision(ctx, tenantID, operationID)
	return record, revision, err
}

func (w *ProvisionResolutionWorkflow) buildAdmittedDiscovery(
	ctx context.Context,
	record OperationRecord,
	revision uint64,
	operatorSubjectID, discoveryKey string,
	admit func(OperationRecord, RecordProvisionDiscoveryRequest) error,
) (RecordProvisionDiscoveryRequest, error) {
	request, err := w.provider.BuildProvisionDiscoveryRequest(ctx, record, revision, operatorSubjectID, discoveryKey)
	if err != nil {
		return RecordProvisionDiscoveryRequest{}, err
	}
	if admit != nil {
		if err := admit(record, request); err != nil {
			return RecordProvisionDiscoveryRequest{}, err
		}
	}
	return request, nil
}

// Commit is the separately confirmed operator step. It reads the provider again
// and decides on what it shows now: a server that appeared is adopted. An empty
// read of an unanswered create counts only with the provider's own statement
// about this create. The operator's word alone, like elapsed time, is no proof.
func (w *ProvisionResolutionWorkflow) Commit(
	ctx context.Context,
	request ProvisionResolutionWorkflowRequest,
) (ProvisionResolutionWorkflowResult, error) {
	required := "adopt-provision:" + strings.TrimSpace(request.OperationID)
	if strings.TrimSpace(request.Confirmation) != required {
		return ProvisionResolutionWorkflowResult{}, fmt.Errorf("%w: exact confirmation %q is required", ErrInvalidRequest, required)
	}
	var statement *providerevidence.SealedStatement
	discovery, err := w.discover(ctx, ProvisionDiscoveryWorkflowRequest{
		TenantID: request.TenantID, OperationID: request.OperationID, OperatorSubjectID: request.OperatorSubjectID,
	}, func(record OperationRecord, fresh RecordProvisionDiscoveryRequest) error {
		if requireProvenAbsence(record, fresh) == nil {
			return nil
		}
		var sealErr error
		statement, sealErr = request.ProviderStatement.Seal(
			fresh.CorrelationName, record.Head.PhaseEnteredAt.Add(fresh.VisibilityWindow), fresh.CollectedAt)
		return sealErr
	}, true)
	if err != nil {
		return ProvisionResolutionWorkflowResult{}, err
	}
	return w.commit(ctx, discovery.Operation, discovery.Observation,
		strings.TrimSpace(request.OperatorSubjectID), required, statement, discovery.Created)
}

func (w *ProvisionResolutionWorkflow) commit(
	ctx context.Context,
	record OperationRecord,
	observation ProvisionDiscoveryObservation,
	operatorSubjectID, confirmation string,
	statement *providerevidence.SealedStatement,
	discoveryCreated bool,
) (ProvisionResolutionWorkflowResult, error) {
	revisionKey := fmt.Sprintf("%d", observation.ObservedResolutionRevision)
	operationID := observation.OperationID

	resolutionRequest, err := BuildProvisionResolutionRequest(
		record,
		observation,
		operatorSubjectID,
		"provision-resolution:"+operationID+":"+revisionKey,
		confirmation,
		statement,
	)
	if err != nil {
		return ProvisionResolutionWorkflowResult{}, err
	}
	decision, current, decisionCreated, err := w.store.CommitProvisionResolution(ctx, resolutionRequest)
	if err != nil {
		return ProvisionResolutionWorkflowResult{}, err
	}
	return ProvisionResolutionWorkflowResult{
		Observation: observation, Decision: decision, Operation: current,
		DiscoveryCreated: discoveryCreated, DecisionCreated: decisionCreated,
	}, nil
}

// BuildProvisionResolutionRequest creates the provider-neutral operator CAS.
// The exact confirmation value is deliberately not persisted; its digest is
// bound to the immutable observation selected by the operator.
func BuildProvisionResolutionRequest(
	record OperationRecord,
	observation ProvisionDiscoveryObservation,
	operatorSubjectID, idempotencyKey, confirmation string,
	statement *providerevidence.SealedStatement,
) (ProvisionResolutionRequest, error) {
	required := "adopt-provision:" + strings.TrimSpace(observation.OperationID)
	if strings.TrimSpace(confirmation) != required {
		return ProvisionResolutionRequest{}, fmt.Errorf("%w: exact confirmation %q is required", ErrInvalidRequest, required)
	}
	operatorSubjectID = strings.TrimSpace(operatorSubjectID)
	return ProvisionResolutionRequest{
		TenantID: observation.TenantID, OperationID: observation.OperationID,
		ObservationID: observation.ObservationID, ObservationSnapshotDigest: observation.SnapshotDigest,
		ExpectedHeadSequence: record.Head.Sequence, ExpectedHeadReceiptDigest: record.Head.ReceiptDigest,
		ExpectedResolutionRevision: observation.ObservedResolutionRevision,
		IdempotencyKey:             idempotencyKey, OperatorSubjectID: operatorSubjectID,
		ProviderStatement:      statement,
		OperatorAttestationRef: operatorAttestationRef(observation.OperationID, statement),
		OperatorAttestationDigest: prefixedSHA256(
			"providercontrol/operator-resolution/v1",
			[]byte(operatorSubjectID+"\x00"+required+"\x00"+observation.SnapshotDigest+statementPath(statement)),
		),
	}, nil
}

func operatorAttestationRef(operationID string, statement *providerevidence.SealedStatement) string {
	return "provider-attestation://homelab/operator-resolution/" + operationID + statementPath(statement)
}

// statementPath keeps the statement readable in the immutable decision row.
func statementPath(statement *providerevidence.SealedStatement) string {
	if statement == nil {
		return ""
	}
	return fmt.Sprintf("/provider-statement/%s/%s/%s", statement.Digest,
		statement.StatedAt.UTC().Format("20060102T150405Z"), url.PathEscape(statement.Ref))
}

func verifyProvisionResolutionOperatorAttestation(
	observation ProvisionDiscoveryObservation,
	request ProvisionResolutionRequest,
) error {
	required := "adopt-provision:" + observation.OperationID
	expectedRef := operatorAttestationRef(observation.OperationID, request.ProviderStatement)
	expectedDigest := prefixedSHA256(
		"providercontrol/operator-resolution/v1",
		[]byte(request.OperatorSubjectID+"\x00"+required+"\x00"+observation.SnapshotDigest+statementPath(request.ProviderStatement)),
	)
	if request.OperatorAttestationRef != expectedRef || request.OperatorAttestationDigest != expectedDigest {
		return ErrProvisionResolutionEvidence
	}
	return nil
}
