package providercontrol

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// unclearCreate is one parked create, its provider and its append-only store.
// The provider only reads; it has no create or delete to call.
type unclearCreate struct {
	head       providerexecutor.Receipt
	candidates []ProvisionCandidateGraph
	conclusive bool
	readErr    error

	observation *ProvisionDiscoveryObservation
	stored      map[string]ProvisionDiscoveryObservation
	decision    *ProvisionResolutionDecision
}

func (c *unclearCreate) LoadOperation(context.Context, string, string) (OperationRecord, error) {
	return OperationRecord{Head: c.head}, nil
}

func (c *unclearCreate) BuildProvisionDiscoveryRequest(
	_ context.Context, _ OperationRecord, _ uint64, subject, key string,
) (RecordProvisionDiscoveryRequest, error) {
	// Long after every visibility window: only the evidence may decide.
	return RecordProvisionDiscoveryRequest{
		OperationID: "op", RequestedBySubjectID: subject, IdempotencyKey: key,
		CollectedAt: time.Now().Add(24 * time.Hour), VisibilityWindow: 45 * time.Minute,
		Candidates: c.candidates, EmptyReadProvesAbsence: c.conclusive, CorrelationName: "kombify-order-1",
	}, c.readErr
}

func (c *unclearCreate) VerifyProvisionDiscovery(_ context.Context, _ OperationRecord, observation ProvisionDiscoveryObservation) error {
	if c.readErr != nil {
		return c.readErr
	}
	if len(observation.Candidates) != len(c.candidates) {
		return ErrProvisionResolutionEvidence
	}
	return nil
}

func (c *unclearCreate) VerifyProvisionDecision(context.Context, OperationRecord, ProvisionDiscoveryObservation, ProvisionResolutionRequest) error {
	return nil
}

func (c *unclearCreate) LoadProvisionResolutionRevision(context.Context, string, string) (uint64, error) {
	return 0, nil
}

func (c *unclearCreate) LoadProvisionDiscovery(_ context.Context, _, _, key string) (ProvisionDiscoveryObservation, bool, error) {
	observation, found := c.stored[key]
	return observation, found, nil
}

func (c *unclearCreate) RecordProvisionDiscovery(_ context.Context, req RecordProvisionDiscoveryRequest) (ProvisionDiscoveryObservation, bool, error) {
	if err := provisionOutcomeSettled(OperationRecord{Head: c.head}, provisionDiscoveryBinding{GuardedAt: time.Now()}, req); err != nil {
		return ProvisionDiscoveryObservation{}, false, err
	}
	if _, exists := c.stored[req.IdempotencyKey]; exists {
		return ProvisionDiscoveryObservation{}, false, ErrProvisionResolutionConflict
	}
	c.observation = &ProvisionDiscoveryObservation{OperationID: req.OperationID, Candidates: req.Candidates}
	if c.stored == nil {
		c.stored = map[string]ProvisionDiscoveryObservation{}
	}
	c.stored[req.IdempotencyKey] = *c.observation
	return *c.observation, true, nil
}

func (c *unclearCreate) CommitProvisionResolution(_ context.Context, request ProvisionResolutionRequest) (ProvisionResolutionDecision, OperationRecord, bool, error) {
	if err := verifyProvisionResolutionOperatorAttestation(*c.observation, request); err != nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false, err
	}
	c.decision = &ProvisionResolutionDecision{
		Outcome: ProvisionResolutionNoCandidateObserved, OperatorAttestationRef: request.OperatorAttestationRef,
	}
	if len(c.observation.Candidates) == 1 {
		c.decision.Outcome = ProvisionResolutionAdoptedExactCandidate
	}
	return *c.decision, OperationRecord{Head: c.head}, true, nil
}

func (c *unclearCreate) workflow(t *testing.T) *ProvisionResolutionWorkflow {
	t.Helper()
	workflow, err := NewProvisionResolutionWorkflow(c, c, c)
	if err != nil {
		t.Fatal(err)
	}
	return workflow
}

func (c *unclearCreate) requireHeld(t *testing.T, err error) {
	t.Helper()
	var unsettled *ProvisionOutcomeUnsettledError
	if !errors.As(err, &unsettled) || !unsettled.Until.IsZero() {
		t.Fatalf("error = %v, want held until an operator confirms it", err)
	}
	if c.decision != nil {
		t.Fatalf("decision %s would release the slot", c.decision.Outcome)
	}
}

func createHead(code string) providerexecutor.Receipt {
	if code == "" {
		return providerexecutor.Receipt{Status: providerexecutor.StatusPending, Phase: providerexecutor.PhaseAccepted, PhaseEnteredAt: time.Now().Add(-24 * time.Hour)}
	}
	return providerexecutor.Receipt{
		Status: providerexecutor.StatusFailed, Phase: providerexecutor.PhaseFailed,
		Reason: &providerexecutor.Reason{Code: code},
	}
}

var (
	resolveUnclear = ProvisionResolutionWorkflowRequest{TenantID: "t", OperationID: "op", OperatorSubjectID: "system:worker", Confirmation: "adopt-provision:op"}
)

// Elapsed time and an empty list release nothing while the provider never
// answered. A refusal, or a read that covers running operations, does.
func TestUnansweredCreateIsNotReleasedByTime(t *testing.T) {
	for name, tc := range map[string]struct {
		code       string
		conclusive bool
		held       bool
	}{
		"parked":                             {"", false, true},
		"partial create":                     {providerexecutor.ReasonCodeProviderPartialCreate, false, true},
		"timeout":                            {providerexecutor.ReasonCodeProviderTimeout, false, true},
		"cleanup required":                   {providerexecutor.ReasonCodeProviderCleanupRequired, false, true},
		"parked, operations read too":        {"", true, false},
		"refused for quota":                  {providerexecutor.ReasonCodeProviderQuota, false, false},
		"refused as conflict":                {providerexecutor.ReasonCodeProviderConflict, false, false},
		"failed before the request was sent": {providerexecutor.ReasonCodeProviderTransient, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			create := &unclearCreate{head: createHead(tc.code), conclusive: tc.conclusive}
			_, err := create.workflow(t).Resolve(t.Context(), resolveUnclear)
			if tc.held {
				create.requireHeld(t, err)
				if create.observation != nil {
					t.Fatal("an immutable empty observation was recorded")
				}
				return
			}
			if err != nil || create.decision == nil || create.decision.Outcome != ProvisionResolutionNoCandidateObserved {
				t.Fatalf("decision = %+v, error = %v, want no_candidate_observed", create.decision, err)
			}
		})
	}
}
