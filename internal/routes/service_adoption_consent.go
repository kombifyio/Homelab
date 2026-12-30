package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// adoptionApprovalWindow bounds how long an assessment may be approved and its
// adoption started. The rights it establishes last until the release.
const adoptionApprovalWindow = 30 * time.Minute

const (
	consentField                 = "consent"
	consentGuidanceField         = "guidance"
	reasonHouseholdDecision      = "household_decision_required"
	reasonConsentMissing         = "adoption_consent_missing"
	reasonConsentSuperseded      = "adoption_consent_superseded"
	reasonConsentChanged         = "adoption_consent_changed"
	reasonConsentExpired         = "adoption_consent_expired"
	reasonConsentWithdrawn       = "adoption_consent_withdrawn"
	reasonPlanSpent              = "adoption_plan_spent"
	reasonConsentUsed            = "adoption_consent_used"
	reasonWithdrawalUnconfirmed  = "adoption_withdrawal_unconfirmed"
	adoptionWithdrawalWithdrawn  = "withdrawn"
	adoptionWithdrawalNotStarted = "not_started"
)

// adoptionConsentWithdrawer ends an adoption job that has sent nothing yet.
type adoptionConsentWithdrawer interface {
	WithdrawApplicationAdoption(ctx context.Context, jobID string) error
}

// adoptionConsentDocument is the document for one assessed installation. The
// in-place profile installs no package, creates no account and opens no port:
// StackKits records a signed binding, and the owned field is the power state
// (ParseApplicationEvidence admits nothing else).
func adoptionConsentDocument(t adoptionTarget, evidence stackkitcommand.ApplicationEvidence, approveBy time.Time) jobs.ApplicationConsent {
	identity := ""
	if evidence.Source.Instance != nil {
		identity = evidence.Source.Instance.Identity
	}
	return jobs.ApplicationConsent{
		HouseholdID: t.tenant, DecidedBy: t.owner,
		ServiceID: t.service.ID, ServerID: t.service.ServerID, ContainerID: evidence.Source.ContainerID, InstallationIdentity: identity,
		PlanDigest: evidence.PlanDigest, SourceRevision: evidence.Source.Revision,
		Rights: slices.Clone(evidence.AdmittedOperations),
		HostChanges: []jobs.ApplicationHostChange{
			{ID: "lifecycle_record", Return: "release"},
			{ID: jobs.ApplicationPowerControlChange, Return: "release"},
		},
		Unchanged: []string{"accounts", "configuration", "container", "network", "packages", "persistent_data"},
		ApproveBy: approveBy,
	}
}

// adoptionConsentFor is the document of one completed assessment, nil while
// there is nothing the person could approve.
func adoptionConsentFor(t adoptionTarget, plan *controlplane.Job, draft *adoptionDraft) (*jobs.ApplicationConsent, error) {
	if t.service == nil || t.service.ManagementState != "observed" ||
		draft == nil || !draft.Adoptable || draft.State != detectedStateCurrent || plan.CompletedAt == nil {
		return nil, nil
	}
	var evidence stackkitcommand.ApplicationEvidence
	var binding jobs.ApplicationLifecycleBinding
	if err := decodeRetained(plan.Result["application_evidence"], &evidence); err != nil {
		return nil, err
	}
	if err := decodeRetained(plan.Result["application_binding"], &binding); err != nil {
		return nil, err
	}
	document := adoptionConsentDocument(t, evidence, plan.CompletedAt.Add(adoptionApprovalWindow))
	document.PlanJobID, document.DraftDigest = plan.ID, draft.Digest
	if binding.ReleasePin != nil {
		document.StackKitsRelease = binding.ReleasePin.Version
	}
	document = document.Seal()
	return &document, nil
}

// offeredAdoptionConsent returns the consent document of one assessment only
// while this single-use plan has neither been withdrawn nor executed.
func (h *serviceRuntimeHandlers) offeredAdoptionConsent(ctx context.Context, t adoptionTarget, plan *controlplane.Job, draft *adoptionDraft) (*jobs.ApplicationConsent, error) {
	consent, err := adoptionConsentFor(t, plan, draft)
	if err != nil || consent == nil {
		return consent, err
	}
	if h.jobs == nil {
		return nil, errors.New("job store is unavailable")
	}
	_, err = h.jobs.GetJob(ctx, t.tenant, adoptionExecutionJobID(t, plan.ID))
	if errors.Is(err, controlplane.ErrNotFound) {
		return consent, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, nil
}

// requireHouseholdOwner admits only the owner's own sign-in: an agent, a tool
// key or a delegated token that carries their subject prepares, never approves.
func requireHouseholdOwner(e *httpx.Event) error {
	if inventoryOwnerInPerson(e) {
		return nil
	}
	return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The household owner approves this themselves", map[string]any{
		inventoryReasonCodeField: reasonHouseholdDecision,
		consentGuidanceField:     "Open the application in kombify, read what changes and approve it with your own sign-in.",
	})
}

// requireHouseholdOwnerFor binds the personal sign-in check to the exact
// household tenant and owner of the target resource.
func requireHouseholdOwnerFor(e *httpx.Event, tenant, owner string) error {
	if inventoryOwnerInPersonFor(e, tenant, owner) {
		return nil
	}
	return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The household owner approves this themselves", map[string]any{
		inventoryReasonCodeField: reasonHouseholdDecision,
		consentGuidanceField:     "Open the application in kombify, read what changes and approve it with your own sign-in.",
	})
}

// approveConsent records the owner's answer to exactly the offered document.
func (h *serviceRuntimeHandlers) approveConsent(e *httpx.Event, offered *jobs.ApplicationConsent, digest string) (*jobs.ApplicationConsent, error) {
	reject := func(message, reason string) error {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, message, map[string]any{inventoryReasonCodeField: reason})
	}
	now := h.now().UTC()
	if offered == nil || digest == "" || digest != offered.Digest {
		return nil, reject("What would change is no longer what was approved; read it again", reasonConsentChanged)
	}
	if now.After(offered.ApproveBy) {
		return nil, reject("The time to approve this has run out; read it again", reasonConsentExpired)
	}
	approved := *offered
	approved.DecidedAt = &now
	return &approved, nil
}

// adoptionExecutionKey makes a plan single-use: every execution of one plan is
// the same durable job, whatever key a request carries.
func adoptionExecutionKey(planID string) string { return "adoption-execute:" + planID }

func adoptionExecutionJobID(t adoptionTarget, planID string) string {
	return jobs.StackKitServiceActionJobID(t.tenant, t.owner, adoptionExecutionKey(planID))
}

// refuseSpentAdoption keeps a plan single-use: once it was withdrawn, failed
// or its adoption was released, a new decision needs a new assessment.
func (h *serviceRuntimeHandlers) refuseSpentAdoption(e *httpx.Event, t adoptionTarget, planID string) error {
	job, err := h.jobs.GetJob(e.Request.Context(), t.tenant, adoptionExecutionJobID(t, planID))
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	if _, withdrawn := jobs.ApplicationConsentJobMarks(job.Result); withdrawn {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "This approval was withdrawn; read the installation again to decide anew", map[string]any{inventoryReasonCodeField: reasonConsentWithdrawn})
	}
	if !activeAdoptionJob(job) && (!strings.EqualFold(job.State, "completed") || !adoptedApplication(t.service)) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "This plan was already carried out once; read the installation again to decide anew", map[string]any{
			inventoryReasonCodeField: reasonPlanSpent, managedRuntimeDetailsJobIDKey: job.ID,
		})
	}
	return nil
}

func activeAdoptionJob(job *controlplane.Job) bool {
	if job == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(job.State)) {
	case "pending", "running", "waiting":
		return true
	default:
		return false
	}
}

func classifyAdoptionWithdrawalJob(
	job *controlplane.Job,
	answer func(status string) error,
	used func() error,
) (bool, error) {
	_, withdrawn := jobs.ApplicationConsentJobMarks(job.Result)
	switch {
	case controlplane.ConsentExecutionRecorded(job.Result) || strings.EqualFold(strings.TrimSpace(job.State), "completed"):
		return true, used()
	case withdrawn:
		return true, answer(adoptionWithdrawalWithdrawn)
	case !activeAdoptionJob(job):
		// It ended before its consent was spent, and a plan runs only once.
		return true, answer(adoptionWithdrawalNotStarted)
	}
	return false, nil
}

// withdrawAdoption takes an approval back before anything reached the server.
// Later the release is the way back; this never claims to stop a sent command.
func (h *serviceRuntimeHandlers) withdrawAdoption(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, false)
	if err != nil {
		return err
	}
	plan, err := h.loadAdoptionPlan(e, t)
	if err != nil {
		return err
	}
	if receipt, _ := plan.Result["service_action_receipt"].(map[string]any); receipt["action"] != jobs.StackKitLifecycleApplicationInspect {
		return httpx.BadRequest(e, "Only the approval of an in-place adoption can be withdrawn", nil)
	}
	answer := func(status string) error {
		return httpx.Success(e, http.StatusOK, map[string]any{"plan_id": plan.ID, serviceInventoryIDKey: t.service.ID, "status": status})
	}
	unconfirmed := func() error {
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The withdrawal is not confirmed yet", map[string]any{
			inventoryReasonCodeField: reasonWithdrawalUnconfirmed, managedRuntimeDetailsRetryableKey: true, consentGuidanceField: "Repeat the withdrawal. If the adoption completes, release it.",
		})
	}
	used := func() error {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The adoption already started on the server", map[string]any{
			inventoryReasonCodeField: reasonConsentUsed, consentGuidanceField: "Wait for it to finish, then release the application. Home Assistant keeps running.",
		})
	}
	jobID := adoptionExecutionJobID(t, plan.ID)
	ctx := e.Request.Context()
	job, err := h.jobs.GetJob(ctx, t.tenant, jobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		// The withdrawn job takes the plan's one execution, so an approval that
		// is on its way or repeated later cannot be queued any more.
		now := h.now().UTC()
		if job, err = h.jobs.CreateJob(ctx, controlplane.UpsertJobRequest{
			ID: jobID, TenantID: t.tenant, StackID: t.stack.ID, Type: string(jobs.JobTypeStackKitLifecycle), State: "cancelled",
			Step: "Withdrawn before it started", Message: "Withdrawn before it started", Result: jobs.WithdrawnApplicationConsentResult(now), ScheduledFor: now,
		}); errors.Is(err, controlplane.ErrConflict) {
			job, err = h.jobs.GetJob(ctx, t.tenant, jobID)
		}
	}
	if err != nil || job == nil || job.StackID != t.stack.ID {
		return unconfirmed()
	}
	if settled, settledErr := classifyAdoptionWithdrawalJob(job, answer, used); settled {
		return settledErr
	}
	withdrawer, ok := h.orch.(adoptionConsentWithdrawer)
	if !ok {
		return unconfirmed()
	}
	switch err = withdrawer.WithdrawApplicationAdoption(ctx, jobID); {
	case err == nil:
		return answer(adoptionWithdrawalWithdrawn)
	case errors.Is(err, jobs.ErrApplicationConsentUsed):
		return used()
	case errors.Is(err, jobs.ErrApplicationConsentNotHeld):
		if pendingStore, ok := h.jobs.(controlplane.PendingConsentJobWithdrawer); ok {
			if _, casErr := pendingStore.WithdrawPendingConsentJob(ctx, controlplane.WithdrawPendingConsentJobRequest{
				Kind:        controlplane.PendingConsentWithdrawalApplicationAdoption,
				TenantID:    t.tenant,
				OwnerID:     t.owner,
				StackID:     t.stack.ID,
				JobID:       jobID,
				ServiceID:   t.service.ID,
				PlanID:      plan.ID,
				Reason:      jobs.ApplicationConsentWithdrawnReason,
				WithdrawnAt: h.now().UTC(),
			}); casErr == nil {
				return answer(adoptionWithdrawalWithdrawn)
			}
		}
	}
	// Another writer may have stored the same withdrawal first, or started it.
	if job, err = h.jobs.GetJob(ctx, t.tenant, jobID); err == nil && job != nil && job.StackID == t.stack.ID {
		if settled, settledErr := classifyAdoptionWithdrawalJob(job, answer, used); settled {
			return settledErr
		}
	}
	return unconfirmed()
}

// adoptedConsentOffer is the document for an application that is already
// adopted, from the receipt the control plane retains. It asks the server for
// nothing.
func adoptedConsentOffer(t adoptionTarget, approveBy time.Time) (*jobs.ApplicationConsent, error) {
	var evidence stackkitcommand.ApplicationEvidence
	if err := decodeRetained(t.service.Metadata["application_adoption"], &evidence); err != nil {
		return nil, err
	}
	if evidence.Source.ContainerID != jobs.ApplicationContainerIdentity(t.service) {
		return nil, errors.New("the receipt names another container")
	}
	document := adoptionConsentDocument(t, evidence, approveBy)
	if replaced := jobs.ServiceApplicationConsent(t.service); replaced != nil {
		document.Supersedes = replaced.Digest
	}
	document = document.Seal()
	return &document, nil
}

// withheldRights are the power rights an adopted application admits and its
// household has not given, or has taken back.
func withheldRights(service *controlplane.ServiceRuntime, given bool) []string {
	var evidence stackkitcommand.ApplicationEvidence
	if decodeRetained(service.Metadata["application_adoption"], &evidence) != nil {
		return nil
	}
	consent := jobs.ServiceApplicationConsent(service)
	var withheld []string
	for _, right := range evidence.AdmittedOperations {
		if jobs.IsApplicationPowerRight(right) && (!given || consent == nil || !slices.Contains(consent.Rights, right)) {
			withheld = append(withheld, right)
		}
	}
	return withheld
}

// adoptedConsentGiven answers with the approval in force and, while rights are
// taken back, with the document that would give them again.
func (h *serviceRuntimeHandlers) adoptedConsentGiven(e *httpx.Event, t adoptionTarget) error {
	answer := map[string]any{serviceInventoryIDKey: t.service.ID, "status": "given", consentField: jobs.ServiceApplicationConsent(t.service)}
	if len(withheldRights(t.service, true)) > 0 {
		offer, err := adoptedConsentOffer(t, h.now().Add(adoptionApprovalWindow))
		if err != nil {
			return adoptionUnavailable(e, err)
		}
		answer["offer"] = offer
	}
	return httpx.Success(e, http.StatusOK, answer)
}

func (h *serviceRuntimeHandlers) adoptedConsentTarget(e *httpx.Event) (adoptionTarget, error) {
	t, err := h.adoptionTarget(e, false)
	if err != nil {
		return t, err
	}
	t.service = t.head.Service
	if !adoptedApplication(t.service) {
		return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service has no supported adoption binding", map[string]any{inventoryReasonCodeField: "application_not_adopted"})
	}
	return t, nil
}

// readAdoptedConsent shows what the owner approved for an adopted application,
// or offers the document when nobody approved it yet.
func (h *serviceRuntimeHandlers) readAdoptedConsent(e *httpx.Event) error {
	t, err := h.adoptedConsentTarget(e)
	if err != nil {
		return err
	}
	if consentGiven(t.service, t.owner) {
		return h.adoptedConsentGiven(e, t)
	}
	offer, err := adoptedConsentOffer(t, h.now().Add(adoptionApprovalWindow))
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{serviceInventoryIDKey: t.service.ID, "status": "required", consentField: offer})
}

type adoptedConsentRequest struct {
	ConsentDigest string    `json:"consent_digest"`
	ApproveBy     time.Time `json:"approve_by"`
}

func readAdoptedConsentRequest(body io.Reader) (r adoptedConsentRequest, valid bool) {
	decoder := json.NewDecoder(io.LimitReader(body, 1025))
	decoder.DisallowUnknownFields()
	return r, decoder.Decode(&r) == nil && r.ConsentDigest != "" && !r.ApproveBy.IsZero()
}

// approveAdoptedConsent records the missing approval of an adopted application.
// It writes one control-plane record: no command, login or volume is involved.
func (h *serviceRuntimeHandlers) approveAdoptedConsent(e *httpx.Event) error {
	t, err := h.adoptedConsentTarget(e)
	if err != nil {
		return err
	}
	if err = requireHouseholdOwnerFor(e, t.tenant, t.owner); err != nil {
		return err
	}
	if err = authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	r, valid := readAdoptedConsentRequest(e.Request.Body)
	if !valid {
		return httpx.BadRequest(e, "The digest and the approve_by of the offered consent are required", nil)
	}
	if consentGiven(t.service, t.owner) && len(withheldRights(t.service, true)) == 0 {
		return h.adoptedConsentGiven(e, t)
	}
	if r.ApproveBy.After(h.now().Add(adoptionApprovalWindow)) {
		return httpx.BadRequest(e, "approve_by is not the one that was offered", nil)
	}
	offer, err := adoptedConsentOffer(t, r.ApproveBy)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	approved, err := h.approveConsent(e, offer, r.ConsentDigest)
	if err != nil {
		return err
	}
	if active, activeErr := h.activeServiceActionJob(e.Request.Context(), t.tenant, t.stack.ID, t.service.ID, ""); activeErr != nil {
		return adoptionUnavailable(e, activeErr)
	} else if active != "" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive, managedRuntimeDetailsJobIDKey: active})
	}
	_, err = h.recordAdoptedConsent(e.Request.Context(), t, approved, "application_consent_given")
	if errors.Is(err, controlplane.ErrConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The application changed meanwhile; read it again", map[string]any{inventoryReasonCodeField: reasonConsentChanged})
	}
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{serviceInventoryIDKey: t.service.ID, "status": "given", consentField: approved})
}

// recordAdoptedConsent writes the document in force on the exact revision that
// was read. It is a record of the control plane alone.
func (h *serviceRuntimeHandlers) recordAdoptedConsent(ctx context.Context, t adoptionTarget, consent *jobs.ApplicationConsent, reason string) (*controlplane.ServiceEventResult, error) {
	events, ok := h.store.(controlplane.ServiceEventWriter)
	if !ok {
		return nil, errors.New("service event writer is unavailable")
	}
	metadata := maps.Clone(t.service.Metadata)
	metadata[controlplane.ServiceApplicationConsentKey] = jobs.ApplicationConsentMap(consent)
	revision := t.head.Revision
	return events.ApplyServiceEvent(ctx, controlplane.ServiceEvent{
		TenantID: t.tenant, ServiceID: t.service.ID, ExpectedRevision: &revision, KeepsIntent: true,
		Authority: controlplane.ServiceEventAuthorityControlPlane, Source: "application-consent", ReasonCode: reason, EnforceIdentityBinding: true,
		Runtime:  controlplane.ServiceRuntime{ManagementState: t.service.ManagementState, Metadata: metadata},
		Evidence: map[string]any{"consent_digest": consent.Digest, "plan_digest": consent.PlanDigest, "rights": consent.Rights},
	})
}

// revokeAdoptedPowerRightsForRelease removes all power rights from an adopted
// service before queueing its release, bound to the exact adoption grant read
// at request entry. Any waiting control card fails consent admission before
// hand-out, an interrupted release leaves no stale power rights behind, and a
// concurrent re-adoption aborts instead of revoking a new adoption's rights.
func (h *serviceRuntimeHandlers) revokeAdoptedPowerRightsForRelease(e *httpx.Event, t adoptionTarget, expectedAdoptionID string) (adoptionTarget, error) {
	containerID := jobs.ApplicationContainerIdentity(t.service)
	grant := jobs.ApplicationAdoptionGrant(t.service)
	planDigest := jobs.ApplicationPlanDigest(t.service)
	consentDigest := jobs.ApplicationConsentDigest(t.service)
	if grant == "" || planDigest == "" {
		return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service has no verified adoption grant identity", map[string]any{"reason_code": "application_adoption_id_missing"})
	}
	if grant != expectedAdoptionID {
		return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application adoption changed; review the current installation before releasing", map[string]any{"reason_code": "application_adoption_changed"})
	}
	for attempt := 1; ; attempt++ {
		if !consentGiven(t.service, t.owner) {
			return t, nil
		}
		consent := jobs.ServiceApplicationConsent(t.service)
		if consent == nil {
			return t, nil
		}
		narrowed, changed := consent.Narrow(nil, h.now())
		if !changed {
			return t, nil
		}
		updated, err := h.recordAdoptedConsent(e.Request.Context(), t, &narrowed, "application_consent_narrowed")
		if err == nil {
			if updated != nil && updated.Service != nil {
				t.head = updated
				t.service = updated.Service
			} else {
				t.service.Metadata = maps.Clone(t.service.Metadata)
				t.service.Metadata[controlplane.ServiceApplicationConsentKey] = jobs.ApplicationConsentMap(&narrowed)
			}
			return t, nil
		}
		if !errors.Is(err, controlplane.ErrConflict) || attempt == narrowConsentAttempts {
			return t, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The rights are not taken back yet", map[string]any{
				inventoryReasonCodeField: reasonWithdrawalUnconfirmed, managedRuntimeDetailsRetryableKey: true, consentGuidanceField: "Take the rights back again.",
			})
		}
		head, headErr := h.applicationHead(e.Request.Context(), t.tenant, t.service.ID)
		if headErr != nil || head == nil || head.Service == nil ||
			head.Service.ID != t.service.ID || head.Service.StackID != t.stack.ID ||
			head.Service.ServerID != t.server.ID ||
			jobs.ApplicationContainerIdentity(head.Service) != containerID ||
			jobs.ApplicationAdoptionGrant(head.Service) != expectedAdoptionID ||
			jobs.ApplicationPlanDigest(head.Service) != planDigest {
			return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application source changed", map[string]any{"reason_code": "application_adoption_changed"})
		}
		t.head = head
		t.service = head.Service
		if t.service.MutationLock.Locked() {
			return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service is locked", map[string]any{"reason_code": "service_locked"})
		}
		if !adoptedApplication(t.service) {
			return t, nil
		}
		if jobs.ApplicationConsentDigest(t.service) != consentDigest {
			return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application source changed", map[string]any{"reason_code": "application_adoption_changed"})
		}
	}
}

// narrowConsentAttempts bounds the repeats when the server reports in between.
const narrowConsentAttempts = 5

// narrowAdoptedConsent takes power rights of an adopted application back. It
// only ever removes rights, so it needs neither a plan, a reachable server, an
// unlocked application nor the end of a running action. A command that already
// left for the server is not called back.
func (h *serviceRuntimeHandlers) narrowAdoptedConsent(e *httpx.Event) error {
	var r struct {
		Rights *[]string `json:"rights"`
	}
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 1025))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil || r.Rights == nil || slices.ContainsFunc(*r.Rights, func(right string) bool { return !jobs.IsApplicationPowerRight(right) }) {
		return httpx.BadRequest(e, "rights names what kombify may still do: start, stop, restart or nothing", nil)
	}
	for attempt := 1; ; attempt++ {
		t, err := h.adoptedConsentTarget(e)
		if err != nil {
			return err
		}
		if !consentGiven(t.service, t.owner) {
			return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Nothing is approved for this application", map[string]any{inventoryReasonCodeField: reasonConsentMissing})
		}
		narrowed, changed := jobs.ServiceApplicationConsent(t.service).Narrow(*r.Rights, h.now())
		if !changed {
			return h.adoptedConsentGiven(e, t)
		}
		_, err = h.recordAdoptedConsent(e.Request.Context(), t, &narrowed, "application_consent_narrowed")
		if err == nil {
			t.service.Metadata = maps.Clone(t.service.Metadata)
			t.service.Metadata[controlplane.ServiceApplicationConsentKey] = jobs.ApplicationConsentMap(&narrowed)
			return h.adoptedConsentGiven(e, t)
		}
		if !errors.Is(err, controlplane.ErrConflict) || attempt == narrowConsentAttempts {
			return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The rights are not taken back yet", map[string]any{
				inventoryReasonCodeField: reasonWithdrawalUnconfirmed, managedRuntimeDetailsRetryableKey: true, consentGuidanceField: "Take the rights back again.",
			})
		}
	}
}

// consentGiven reports a retained approval by this owner for this installation.
// "release" is in every document, so it stands for the document itself.
func consentGiven(service *controlplane.ServiceRuntime, ownerID string) bool {
	return jobs.ApplicationConsentAllows(service, service.TenantID, ownerID, "release")
}

// adoptedWithoutConsent reports an adopted application whose current owner has
// not approved its rights. An unreadable owner approved nothing.
func (h *serviceRuntimeHandlers) adoptedWithoutConsent(ctx context.Context, service *controlplane.ServiceRuntime) bool {
	if !adoptedApplication(service) {
		return false
	}
	consent := jobs.ServiceApplicationConsent(service)
	if consent == nil {
		return true
	}
	owner := consent.DecidedBy
	// A read model without a stack reader advertises from the document; the
	// action itself always asks for the current owner.
	if resolver := h.resolverFor(ctx); resolver.stack != nil {
		stack, err := resolver.stackRecord(ctx, service.TenantID, service.StackID)
		if err != nil || stack == nil {
			return true
		}
		owner = stack.OwnerSubjectID
	}
	return !consentGiven(service, owner)
}

// refuseWithoutConsent keeps start, stop and restart of an adopted application
// to what its household owner approved. Its release needs no approval on record.
func refuseWithoutConsent(e *httpx.Event, service *controlplane.ServiceRuntime, tenantID, ownerID, action string) error {
	if jobs.ApplicationConsentAllows(service, tenantID, ownerID, action) {
		return nil
	}
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The household owner has not approved this for the application", map[string]any{
		inventoryReasonCodeField: reasonConsentMissing,
		consentGuidanceField:     "Open the application settings and approve what kombify may do. The application keeps running unchanged.",
	})
}

// adoptionConsentReason is the refusal of an action the household owner has not
// approved for an adopted application, "" for any other error.
func adoptionConsentReason(err error) string {
	switch {
	case errors.Is(err, actions.ErrConsentMissing):
		return reasonConsentMissing
	case errors.Is(err, actions.ErrConsentSuperseded):
		return reasonConsentSuperseded
	}
	return ""
}

// executorBoundConsent is the digest of the household owner's approval in force
// for the adopted application a card reaches, by the application's own action
// or by a host action on its container (actions.ExecutorBoundAdmission.Consent).
// It is "" for a card that reaches none.
func (h *serviceRuntimeHandlers) executorBoundConsent(ctx context.Context, card actions.ExecutorBoundTarget) (string, error) {
	application := primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef)
	ref, right := application, card.Profile.ApplicationAction
	if ref == "" {
		ref, right = primitives.InputValue(card.Template.Inputs, primitives.InputHostContainerRef), card.Profile.HostAction
	}
	if ref == "" {
		return "", nil
	}
	rows, err := h.store.ListServiceRuntimes(ctx, card.TenantID, "", card.ServerID)
	if err != nil {
		return "", fmt.Errorf("%w: read services: %w", actions.ErrAdmissionUnavailable, err)
	}
	digests := []string{}
	for i := range rows {
		service := &rows[i]
		if service.ServerID != card.ServerID || !adoptedApplication(service) || !namesServiceContainer(service, ref) {
			continue
		}
		if !jobs.ApplicationConsentAllows(service, card.TenantID, card.OwnerSubjectID, right) {
			return "", actions.ErrConsentMissing
		}
		digests = append(digests, jobs.ServiceApplicationConsent(service).Digest)
	}
	if application != "" && len(digests) != 1 {
		return "", actions.ErrConsentMissing
	}
	slices.Sort(digests)
	return strings.Join(digests, ","), nil
}

// namesServiceContainer reports whether Docker can resolve ref to this
// service's container: by name, id or the start of the id. A name that is also
// the start of the id counts, so the doubt never skips the approval.
func namesServiceContainer(service *controlplane.ServiceRuntime, ref string) bool {
	ref = strings.TrimPrefix(ref, "/")
	for _, name := range []string{stackItContainerName(service), stringFromAnyMap(service.Metadata, "container_name")} {
		if name != "" && strings.TrimPrefix(name, "/") == ref {
			return true
		}
	}
	return ref != "" && strings.HasPrefix(jobs.ApplicationContainerIdentity(service), ref)
}
