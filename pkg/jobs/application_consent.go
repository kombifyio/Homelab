package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

const (
	ApplicationConsentSchema = "homelab.adoption-consent/v1"
	// ApplicationPowerControlChange is the host change behind the power rights.
	ApplicationPowerControlChange = "power_control"

	// Job result marks of one adoption: the moment its consent was spent on the
	// first command, or withdrawn before that. Never both.
	applicationConsentUsedKey      = controlplane.ApplicationConsentUsedResultKey
	applicationConsentWithdrawnKey = controlplane.ApplicationConsentWithdrawnResultKey

	// ApplicationConsentWithdrawnReason is recorded on an adoption job whose
	// consent was withdrawn before any command left for the server.
	ApplicationConsentWithdrawnReason = "the consent to this adoption was withdrawn; nothing was sent to the server"
)

var (
	// ErrApplicationConsentUsed: the server may already have the command. The
	// way back is the release of the adoption.
	ErrApplicationConsentUsed = errors.New("the adoption already started on the server")
	// ErrApplicationConsentNotHeld: this process does not run the job.
	ErrApplicationConsentNotHeld = errors.New("the adoption job is not held by this process")

	errApplicationConsentWithdrawn = errors.New(ApplicationConsentWithdrawnReason)
)

// ApplicationHostChange is one thing an adoption changes on the server and what
// takes it back.
type ApplicationHostChange struct {
	ID     string `json:"id"`
	Return string `json:"return"`
	// Where names the file or service on the server that the way back is about.
	Where string `json:"where,omitempty"`
}

// ApplicationConsent is what one person of one household agrees to: these rights
// on this installation, established by this plan. The server writes it; the
// person's answer only names its digest.
//
// ApproveBy bounds the approval and the start of its one adoption. The rights
// themselves do not end with it: they last until the adoption is released.
type ApplicationConsent struct {
	Schema      string `json:"schema"`
	HouseholdID string `json:"household_id"`
	DecidedBy   string `json:"decided_by"`
	ServiceID   string `json:"service_id"`
	ServerID    string `json:"server_id"`
	ContainerID string `json:"container_id"`
	// InstallationIdentity is empty when the installation did not report one.
	InstallationIdentity string `json:"installation_identity,omitempty"`
	// PlanJobID is empty on the renewal for an application adopted earlier.
	PlanJobID        string                  `json:"plan_id,omitempty"`
	PlanDigest       string                  `json:"plan_digest"`
	SourceRevision   string                  `json:"source_revision"`
	DraftDigest      string                  `json:"draft_digest,omitempty"`
	StackKitsRelease string                  `json:"stackkits_release,omitempty"`
	Rights           []string                `json:"rights"`
	RightsEnd        string                  `json:"rights_end"`
	HostChanges      []ApplicationHostChange `json:"host_changes"`
	Unchanged        []string                `json:"unchanged"`
	ApproveBy        time.Time               `json:"approve_by"`
	// Supersedes is the document this one replaced. It makes every document of
	// one installation different, so a right that comes back never revives an
	// action prepared before it was taken back.
	Supersedes string `json:"supersedes,omitempty"`
	// NarrowedAt is when the household last took rights back.
	NarrowedAt *time.Time `json:"narrowed_at,omitempty"`
	Digest     string     `json:"digest"`
	// DecidedAt is set by the approval and no part of the digest.
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// Seal returns the document with the digest of everything the person is shown.
func (c ApplicationConsent) Seal() ApplicationConsent {
	c.Schema, c.RightsEnd = ApplicationConsentSchema, releaseField
	c.ApproveBy = c.ApproveBy.UTC().Truncate(time.Second)
	c.Digest = c.digest()
	return c
}

// applicationPowerRights are the rights a household can take back one by one.
// Reading the state and giving the application back always remain.
var applicationPowerRights = []string{"start", "stop", "restart"}

// IsApplicationPowerRight reports a right that can be taken back on its own.
func IsApplicationPowerRight(right string) bool {
	return slices.Contains(applicationPowerRights, right)
}

// Narrow returns the document with no power right beyond keep. It never adds
// one and reports false when nothing was taken back.
func (c ApplicationConsent) Narrow(keep []string, now time.Time) (ApplicationConsent, bool) {
	taken := func(right string) bool { return IsApplicationPowerRight(right) && !slices.Contains(keep, right) }
	if !slices.ContainsFunc(c.Rights, taken) {
		return c, false
	}
	now = now.UTC().Truncate(time.Second)
	c.Supersedes, c.NarrowedAt = c.Digest, &now
	c.Rights = slices.DeleteFunc(slices.Clone(c.Rights), taken)
	if !slices.ContainsFunc(c.Rights, IsApplicationPowerRight) {
		c.HostChanges = slices.DeleteFunc(slices.Clone(c.HostChanges), func(change ApplicationHostChange) bool { return change.ID == ApplicationPowerControlChange })
	}
	return c.Seal(), true
}

func (c ApplicationConsent) digest() string {
	c.Digest, c.DecidedAt = "", nil
	raw, _ := json.Marshal(c)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (c *ApplicationConsent) given() bool {
	return c != nil && c.Schema == ApplicationConsentSchema && c.Digest == c.digest() &&
		c.RightsEnd == releaseField && c.PlanDigest != "" && c.SourceRevision != "" && len(c.HostChanges) > 0 &&
		c.HouseholdID != "" && c.DecidedBy != "" && c.DecidedAt != nil && !c.DecidedAt.After(c.ApproveBy)
}

// covers reports an approved document for exactly this service on this server.
func (c *ApplicationConsent) covers(tenantID, ownerID string, service *controlplane.ServiceRuntime) bool {
	return c.given() && service != nil && c.HouseholdID == tenantID && c.DecidedBy == ownerID &&
		c.ServiceID == service.ID && c.ServerID == service.ServerID && c.ContainerID == ApplicationContainerIdentity(service)
}

// validateAdoptConsent binds the document to the request that is carried out.
func validateAdoptConsent(req *StackKitLifecycleRequest) error {
	consent, binding := req.Application.Consent, req.Application
	plan := binding.ReviewedPlan
	if !consent.given() || consent.HouseholdID != req.TenantID || consent.DecidedBy != req.OwnerID ||
		consent.ServiceID != req.ServiceID || consent.ServerID != binding.ServerID || consent.ContainerID != binding.ContainerID ||
		consent.PlanJobID != binding.PlanJobID || consent.PlanDigest != plan.PlanDigest || consent.SourceRevision != plan.Source.Revision ||
		binding.DraftDigest == "" || consent.DraftDigest != binding.DraftDigest || consent.StackKitsRelease != binding.ReleasePin.GetVersion() || !slices.Equal(consent.Rights, plan.AdmittedOperations) {
		return fmt.Errorf("application adopt requires the household owner's consent to exactly this plan")
	}
	return nil
}

// ServiceApplicationConsent reads the consent an adopted service retains.
func ServiceApplicationConsent(service *controlplane.ServiceRuntime) *ApplicationConsent {
	if service == nil || service.Metadata[controlplane.ServiceApplicationConsentKey] == nil {
		return nil
	}
	raw, err := json.Marshal(service.Metadata[controlplane.ServiceApplicationConsentKey])
	if err != nil {
		return nil
	}
	var consent ApplicationConsent
	if json.Unmarshal(raw, &consent) != nil {
		return nil
	}
	return &consent
}

// ApplicationConsentAllows reports whether the household owner gave kombify this
// right on exactly this adopted installation. A missing document allows nothing.
func ApplicationConsentAllows(service *controlplane.ServiceRuntime, tenantID, ownerID, right string) bool {
	consent := ServiceApplicationConsent(service)
	return consent.covers(tenantID, ownerID, service) && slices.Contains(consent.Rights, right)
}

// ApplicationConsentMap is the retained form of an approved document.
func ApplicationConsentMap(consent *ApplicationConsent) map[string]any {
	raw, _ := json.Marshal(consent)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// ApplicationConsentJobMarks reads the two marks from a job result.
func ApplicationConsentJobMarks(result map[string]any) (used, withdrawn bool) {
	_, withdrawn = result[applicationConsentWithdrawnKey]
	return result[applicationConsentUsedKey] != nil, withdrawn
}

// WithdrawnApplicationConsentResult is the result of an adoption withdrawn
// before it was ever queued.
func WithdrawnApplicationConsentResult(now time.Time) map[string]any {
	return map[string]any{applicationConsentWithdrawnKey: now.UTC().Format(time.RFC3339Nano)}
}

// keepApplicationConsentMarks carries the marks into the result that replaces
// the one they were written to: what was spent stays spent.
func keepApplicationConsentMarks(job *Job, result map[string]any) map[string]any {
	previous := job.Snapshot().Result
	for _, key := range []string{applicationConsentUsedKey, applicationConsentWithdrawnKey} {
		if mark, exists := previous[key]; exists {
			result[key] = mark
		}
	}
	return result
}

// persistConsentMark publishes the mark to the local job only after the
// durable write. A progress snapshot must never capture a tentative decision.
// The caller holds consentMu, never the job data lock during I/O.
func (job *Job) persistConsentMark(ctx context.Context, syncer ExecutionSnapshotSyncFunc, candidate JobSnapshot, key string, now time.Time, with map[string]any) error {
	if syncer == nil {
		return errors.New("durable application consent persistence is unavailable")
	}
	if candidate.State != JobStateRunning || candidate.PersistenceSuppressed || candidate.ExecutionClaimPending {
		return ErrExecutionSnapshotFenced
	}
	if candidate.Result == nil {
		candidate.Result = make(map[string]any)
	}
	if candidate.Result[key] == nil {
		candidate.Result[key] = now.UTC().Format(time.RFC3339Nano)
	}
	maps.Copy(candidate.Result, with)
	candidate.ConsentDecision = true
	if err := syncer(ctx, candidate); err != nil {
		return err
	}
	job.mutateResult(func(result map[string]any) {
		result[key] = candidate.Result[key]
		maps.Copy(result, with)
	})
	return nil
}

// useApplicationConsent spends the consent right before the first command. The
// mark is durable before anything leaves, so a withdrawal that is confirmed
// means that the server got nothing, also across a restart.
func useApplicationConsent(ctx context.Context, job *Job, q *Queue, consent *ApplicationConsent, now time.Time) error {
	if q == nil || q.executionSnapshotSyncer() == nil {
		return NewConfigError(errors.New("durable application consent persistence is unavailable"))
	}
	job.consentMu.Lock()
	defer job.consentMu.Unlock()
	candidate := job.Snapshot()
	if _, withdrawn := ApplicationConsentJobMarks(candidate.Result); withdrawn {
		return NewPermanentError(errApplicationConsentWithdrawn)
	}
	if consent == nil || now.After(consent.ApproveBy) {
		return NewPermanentError(fmt.Errorf("the consent to this adoption ran out before it started; nothing new was sent to the server, review the current plan again"))
	}
	if err := job.persistConsentMark(ctx, q.executionSnapshotSyncer(), candidate, applicationConsentUsedKey, now, nil); err != nil {
		if errors.Is(err, ErrExecutionSnapshotFenced) {
			return NewPermanentError(err)
		}
		return NewResourceError(err)
	}
	return nil
}

// WithdrawApplicationConsent ends an adoption, or an approved first setup, that
// has sent nothing yet. The cancelled state and any release of provisioning
// are durable in the same write before we stop the local worker or its timer.
func (q *Queue) WithdrawApplicationConsent(ctx context.Context, jobID string) error {
	if q == nil {
		return ErrApplicationConsentNotHeld
	}
	job, ok := q.Get(jobID)
	if !ok {
		return ErrApplicationConsentNotHeld
	}
	job.consentMu.Lock()
	defer job.consentMu.Unlock()

	job.mu.RLock()
	handingOver := job.handOver != nil
	job.mu.RUnlock()
	if handingOver {
		return ErrRestarting
	}
	candidate := job.Snapshot()
	adoption := candidate.Type == JobTypeStackKitLifecycle && stringFromInterface(candidate.Payload[operationField]) == StackKitLifecycleApplicationAdopt
	firstSetup := candidate.Type == JobTypeDeploy && candidate.Payload[FirstSetupApprovalField] != nil
	_, withdrawn := ApplicationConsentJobMarks(candidate.Result)
	switch {
	case candidate.PersistenceSuppressed || candidate.ExecutionClaimPending || (!adoption && !firstSetup):
		return ErrApplicationConsentNotHeld
	case controlplane.ConsentExecutionRecorded(candidate.Result) || candidate.State == JobStateCompleted:
		return ErrApplicationConsentUsed
	case withdrawn && candidate.State == JobStateCancelled:
		return nil
	case isTerminalJobState(candidate.State):
		return ErrApplicationConsentNotHeld
	}
	syncer := q.executionSnapshotSyncer()
	if syncer == nil {
		return errors.New("durable application consent persistence is unavailable")
	}

	now := time.Now().UTC()
	reason := ApplicationConsentWithdrawnReason
	if firstSetup {
		reason = FirstSetupApprovalWithdrawnReason
	}
	if candidate.Result == nil {
		candidate.Result = make(map[string]any)
	}
	candidate.Result[applicationConsentWithdrawnKey] = now.Format(time.RFC3339Nano)
	delete(candidate.Result, "job_wait")
	candidate.State, candidate.CompletedAt = JobStateCancelled, &now
	candidate.WaitReason, candidate.NextResumeAt = "", nil
	candidate.Error, candidate.ErrorDetails = reason, ""
	candidate.ConsentDecision = true
	if err := syncer(ctx, candidate); err != nil {
		return err
	}

	job.mu.Lock()
	stop := job.cancelFunc
	job.cancellationRequested, job.cancellationReason = true, reason
	job.State, job.CompletedAt, job.cancelFunc = JobStateCancelled, &now, nil
	job.WaitReason, job.NextResumeAt = "", nil
	job.Error, job.ErrorDetails = reason, ""
	if job.Result == nil {
		job.Result = make(map[string]any)
	}
	job.Result[applicationConsentWithdrawnKey] = candidate.Result[applicationConsentWithdrawnKey]
	delete(job.Result, "job_wait")
	job.mu.Unlock()
	q.cancelResume(jobID)
	if stop != nil {
		stop()
	}
	return nil
}
