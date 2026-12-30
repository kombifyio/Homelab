package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/unifier"
	"gopkg.in/yaml.v3"
)

// HomeAddressResultField holds what became of the home's own kombify.me address
// in a setup's or a removal's result: state, reason_code and address.
const HomeAddressResultField = "home_address"

// HomeAddressEmailConfigKey holds the e-mail address a home's own kombify.me
// address was confirmed with, in the configuration of the homelab it founded.
const HomeAddressEmailConfigKey = "home_address_email"

// PendingHomeAddressConfigKey marks a Proxmox VE guest founding stack whose
// new guest enrolls its own kombify.me address right after boot, before Apply.
const PendingHomeAddressConfigKey = "pending_home_address"

// PendingHomeAddressHomeOnlyConfigKey marks a pending Proxmox VE founding stack
// that the owner explicitly switched to home-only (lab.home), so an idempotent
// retry of the original remote wizard run preserves lab.home instead of
// failing with an identity-origin conflict.
const PendingHomeAddressHomeOnlyConfigKey = "pending_home_address_home_only"

// PendingHomeAddressEmailConfigKey records an owner-approved e-mail address
// explicitly requested on the server while awaiting pending home-address
// confirmation, overriding the initial wizard owner email if the owner changed it.
const PendingHomeAddressEmailConfigKey = "pending_home_address_email"

// RuntimePhaseAwaitingHomeAddress is the runtime_phase reported while a newly
// created Proxmox VE guest waits for the owner to confirm its kombify.me
// address (or choose home-only) before rollout starts.
const RuntimePhaseAwaitingHomeAddress = "awaiting_home_address"

// HomeAddressConfirmationTimeoutReason names a provision that stopped because
// the owner did not confirm the kombify.me address before the confirmation link
// window expired.
const HomeAddressConfirmationTimeoutReason = "home_address_confirmation_timeout"

// ErrPendingHomeAddressTimeout ends the bounded confirmation wait cleanly once
// the confirmation link lifetime has elapsed.
var ErrPendingHomeAddressTimeout = errors.New("pending home address confirmation timed out")

const (
	homeAddressRequestedResultKey      = "home_address_requested"
	homeAddressWaitStartedAtResultKey  = "home_address_wait_started_at"
	homeAddressWaitDeadlineAtResultKey = "home_address_wait_deadline_at"
	homeAddressWaitPollsResultKey      = "home_address_wait_polls"

	// pendingHomeAddressResolutionReplayDelay triggers an immediate replay of
	// ProvisionHandler right after committing a resolved address or home-only
	// switch so kombination.yaml, stack-spec.yaml, projected v2 spec, and
	// requirements-spec.yaml are rewritten on disk before DeployHandler runs.
	pendingHomeAddressResolutionReplayDelay = 100 * time.Millisecond
)

// pendingHomeAddressWaitDeadline matches the 24-hour confirmation link window.
// Tests may override these package variables within the package.
var (
	pendingHomeAddressWaitDeadline = 24 * time.Hour
	pendingHomeAddressNow          = func() time.Time { return time.Now().UTC() }
)

// PendingHomeAddressState describes the stored state of a stack that may be
// awaiting its new Proxmox VE guest's kombify.me confirmation.
type PendingHomeAddressState struct {
	Pending    bool
	SpecV2     map[string]any
	Domain     string
	Email      string
	OwnerEmail string
	StackName  string
	AgentID    string
}

// PendingHomeAddressStore reads and commits the post-boot kombify.me address
// of a Proxmox VE guest created by the wizard (platform-7rni.10.122).
type PendingHomeAddressStore interface {
	InspectPendingHomeAddress(ctx context.Context, tenantID, ownerID, stackID, serverID string) (PendingHomeAddressState, error)
	CommitPendingHomeAddress(ctx context.Context, tenantID, ownerID, stackID, domain, email string) (map[string]any, error)
}

func isInstallZonePreviewHost(value string) bool {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
	return host == specv2.InstallZonePreview || strings.HasSuffix(host, "."+specv2.InstallZonePreview)
}

func payloadDomainIsInstallZonePreview(payload map[string]interface{}) bool {
	if isInstallZonePreviewHost(StackDomainBase(payload)) {
		return true
	}
	spec := mapFromInterface(payload["spec"])
	return isInstallZonePreviewHost(StackDomainBase(spec))
}

func specMapHasInstallZonePreview(doc map[string]interface{}) bool {
	if len(doc) == 0 {
		return false
	}
	if isInstallZonePreviewHost(StackDomainBase(doc)) ||
		isInstallZonePreviewHost(stringFromMap(doc, "domain")) ||
		isInstallZonePreviewHost(stringFromMap(doc, "domain_base")) {
		return true
	}
	if netMap := mapFromInterface(doc["network"]); len(netMap) > 0 {
		if isInstallZonePreviewHost(stringFromMap(netMap, "domain")) ||
			isInstallZonePreviewHost(stringFromMap(mapFromInterface(netMap["domain"]), "base")) {
			return true
		}
	}
	if routes := mapFromInterface(doc["routes"]); len(routes) > 0 {
		for _, raw := range routes {
			route := mapFromInterface(raw)
			if isInstallZonePreviewHost(stringFromMap(route, "host")) {
				return true
			}
		}
	}
	return false
}

func kombSpecDomainIsInstallZonePreview(spec *core.KombinationSpec) bool {
	if spec == nil {
		return false
	}
	if isInstallZonePreviewHost(spec.Network.Domain) {
		return true
	}
	for _, value := range spec.Metadata {
		if isInstallZonePreviewHost(value) {
			return true
		}
	}
	return false
}

// deploySpecHasUnresolvedInstallZonePreview fails closed if ANY deploy input —
// raw payload, parsed kombination.yaml intent, rebuilt projected v2 StackSpec,
// or persisted stack-spec.yaml — still carries the sh.kombify.me placeholder.
func deploySpecHasUnresolvedInstallZonePreview(persister *unifier.SpecPersister, kombSpec *core.KombinationSpec, payload map[string]interface{}) bool {
	if payloadDomainIsInstallZonePreview(payload) || kombSpecDomainIsInstallZonePreview(kombSpec) {
		return true
	}
	if persister == nil {
		return false
	}
	projectedPath := filepath.Join(filepath.Dir(persister.GetStackSpecPath()), projectedStackSpecFilename)
	if raw, err := os.ReadFile(projectedPath); err == nil && len(raw) > 0 {
		var doc map[string]interface{}
		if json.Unmarshal(raw, &doc) == nil && specMapHasInstallZonePreview(doc) {
			return true
		}
	}
	if persister.StackSpecExists() {
		if raw, err := os.ReadFile(persister.GetStackSpecPath()); err == nil && len(raw) > 0 {
			var doc map[string]interface{}
			if yaml.Unmarshal(raw, &doc) == nil && specMapHasInstallZonePreview(doc) {
				return true
			}
		}
	}
	return false
}

func rewriteIntentRawForResolvedDomain(raw, domain string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || domain == "" {
		return "", false
	}
	loader := unifier.NewLoader()
	parsed, err := loader.LoadBytes([]byte(trimmed))
	if err != nil || parsed == nil {
		return "", false
	}
	if parsed.Network.Domain == "" || isInstallZonePreviewHost(parsed.Network.Domain) {
		parsed.Network.Domain = domain
	}
	for key, value := range parsed.Metadata {
		if isInstallZonePreviewHost(value) {
			if strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(value), "."), specv2.InstallZonePreview) {
				parsed.Metadata[key] = domain
			} else {
				parsed.Metadata[key] = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(value), "."), specv2.InstallZonePreview) + domain
			}
		}
	}
	yamlBytes, err := loader.ToYAML(parsed)
	if err != nil {
		return "", false
	}
	return string(yamlBytes), true
}

func applyResolvedHomeAddressToJob(job *Job, updatedSpec map[string]any, domain, email string) {
	if job == nil || updatedSpec == nil {
		return
	}
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	email = strings.TrimSpace(email)
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.Payload == nil {
		job.Payload = map[string]interface{}{}
	}
	job.Payload[payloadKeyStackSpecV2] = updatedSpec
	if specMap := mapFromInterface(job.Payload["spec"]); len(specMap) > 0 {
		specMap[payloadKeyStackSpecV2] = updatedSpec
		if domain != "" {
			specMap["domain"] = domain
			specMap["domain_base"] = domain
			if netMap := mapFromInterface(specMap["network"]); len(netMap) > 0 {
				if domMap := mapFromInterface(netMap["domain"]); len(domMap) > 0 {
					domMap["base"] = domain
					netMap["domain"] = domMap
				} else {
					netMap["domain"] = domain
				}
				specMap["network"] = netMap
			}
		}
		if email != "" {
			specMap[HomeAddressEmailConfigKey] = email
		} else {
			delete(specMap, HomeAddressEmailConfigKey)
		}
		delete(specMap, PendingHomeAddressConfigKey)
		delete(specMap, PendingHomeAddressEmailConfigKey)
		job.Payload["spec"] = specMap
	}
	if raw, ok := job.Payload["intent_raw"].(string); ok && strings.TrimSpace(raw) != "" {
		if updated, ok := rewriteIntentRawForResolvedDomain(raw, domain); ok {
			job.Payload["intent_raw"] = updated
		} else {
			// Drop stale unparseable intent_raw so provisionPersistArtifacts
			// regenerates kombination.yaml from the resolved spec.
			delete(job.Payload, "intent_raw")
		}
	}
	if stackkitcommand.ValidOwnerEmail(email) {
		current := strings.TrimSpace(stringFromMap(job.Payload, StackOwnerEmailPayloadKey))
		if current == "" || strings.HasSuffix(strings.ToLower(current), ".invalid") {
			job.Payload[StackOwnerEmailPayloadKey] = email
		}
	}
}

// syncResolvedPendingHomeAddress refreshes a resumed provision job's payload
// when the stack's pending home address was already resolved (either confirmed
// or switched to home-only) before this replay started.
func syncResolvedPendingHomeAddress(ctx context.Context, cfg *ProvisionConfig, job *Job, customerGuest *CustomerGuestBinding) {
	if cfg == nil || cfg.PendingHomeAddress == nil || job == nil || customerGuest == nil {
		return
	}
	snapshot := job.Snapshot()
	if !payloadDomainIsInstallZonePreview(snapshot.Payload) {
		return
	}
	tenantID := firstNonEmpty(stringFromMap(snapshot.Payload, tenantIDField), stringFromMap(snapshot.Result, tenantIDField))
	ownerID := firstNonEmpty(stringFromMap(snapshot.Payload, "owner_id"), stringFromMap(snapshot.Result, "owner_id"))
	state, err := cfg.PendingHomeAddress.InspectPendingHomeAddress(ctx, tenantID, ownerID, strings.TrimSpace(snapshot.TargetID), customerGuest.ServerID)
	if err != nil || state.Pending || state.SpecV2 == nil {
		return
	}
	applyResolvedHomeAddressToJob(job, state.SpecV2, state.Domain, state.Email)
}

func pendingHomeAddressBackoff(polls int) time.Duration {
	switch {
	case polls <= 1:
		return 5 * time.Second
	case polls == 2:
		return 10 * time.Second
	case polls == 3:
		return 20 * time.Second
	case polls == 4:
		return 30 * time.Second
	default:
		return 60 * time.Second
	}
}

func pendingHomeAddressWaitWindow(job *Job, now time.Time) (startedAt, deadline time.Time, polls int) {
	snapshot := job.Snapshot()
	if raw := strings.TrimSpace(stringFromMap(snapshot.Result, homeAddressWaitStartedAtResultKey)); raw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil && !parsed.IsZero() && !parsed.After(now) {
			startedAt = parsed.UTC()
		}
	}
	if startedAt.IsZero() {
		startedAt = now.UTC()
	}
	deadline = startedAt.Add(pendingHomeAddressWaitDeadline)
	switch v := snapshot.Result[homeAddressWaitPollsResultKey].(type) {
	case int:
		polls = v
	case int64:
		polls = int(v)
	case float64:
		polls = int(v)
	}
	return startedAt, deadline, polls
}

func pendingHomeAddressTimeoutError(job *Job, startedAt, deadline time.Time) error {
	clearManagedProvisionWaitCheckpoint(job)
	job.mutateResult(func(result map[string]interface{}) {
		result["home_address_timeout"] = true
		result["home_address_reason"] = HomeAddressConfirmationTimeoutReason
		result[homeAddressWaitStartedAtResultKey] = startedAt.UTC().Format(time.RFC3339Nano)
		result[homeAddressWaitDeadlineAtResultKey] = deadline.UTC().Format(time.RFC3339Nano)
		delete(result, "home_address_state")
	})
	return wrapProvisionCause(
		StepPrepareRollout,
		fmt.Errorf("%w: confirmation window (%s) expired", ErrPendingHomeAddressTimeout, pendingHomeAddressWaitDeadline),
		"The kombify.me address was not confirmed in time. Confirm the address or choose access at home only, then retry the setup.",
	)
}

func pendingHomeAddressResolvedReplayWait(job *Job, q *Queue, message string) error {
	clearPendingHomeAddressWaitResult(job)
	recordManagedProvisionWaitCheckpoint(job, WaitReasonHomeAddressConfirmation)
	q.UpdateProgress(job.ID, 88, message)
	return &JobWaitError{
		Reason:      WaitReasonHomeAddressConfirmation,
		Message:     message,
		ResumeAfter: pendingHomeAddressResolutionReplayDelay,
	}
}

// ensurePendingHomeAddressResolved runs right after a Proxmox VE guest's Guard
// is admitted and before DeployHandler runs. When the stack is awaiting its
// kombify.me address, it triggers the confirmation mail once from the new guest
// (if an owner email is known) and yields with WaitReasonHomeAddressConfirmation
// using bounded backoff and a 24h deadline until the owner clicks the link in
// the e-mail or switches to home-only. Once resolved, it updates the job payload
// and intent_raw and yields a short replay so ProvisionHandler rewrites disk
// artifacts (kombination.yaml, stack-spec.yaml, projected v2 spec, requirements)
// before DeployHandler runs.
func ensurePendingHomeAddressResolved(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, request AutoDeployAdmissionRequest) error {
	snapshot := job.Snapshot()
	pendingPayload := payloadDomainIsInstallZonePreview(snapshot.Payload)
	if cfg == nil || cfg.PendingHomeAddress == nil {
		if pendingPayload {
			return wrapProvisionCause(StepPrepareRollout, errors.New("pending home address store is unavailable"),
				"The new server's kombify.me address could not be confirmed before setup.")
		}
		return nil
	}
	serverID := firstNonEmpty(stringFromMap(snapshot.Result, "runtime_server_id"), request.ExistingServerID)
	if guest, _ := customerGuestCheckpoint(job); guest != nil && serverID == "" {
		serverID = guest.ServerID
	}
	if !pendingPayload && serverID == "" {
		return nil
	}
	state, err := cfg.PendingHomeAddress.InspectPendingHomeAddress(ctx, request.TenantID, request.OwnerID, request.StackID, serverID)
	if err != nil {
		if !pendingPayload {
			return nil
		}
		return pendingHomeAddressWait(job, q, serverID, "", "waiting_server", err)
	}
	if !state.Pending {
		if pendingPayload {
			if state.SpecV2 == nil || isInstallZonePreviewHost(StackDomainBase(map[string]any{payloadKeyStackSpecV2: state.SpecV2})) {
				return wrapProvisionCause(StepPrepareRollout, errors.New("pending home address resolved without a valid domain"),
					"The home's address could not be resolved before setup.")
			}
			applyResolvedHomeAddressToJob(job, state.SpecV2, state.Domain, state.Email)
			return pendingHomeAddressResolvedReplayWait(job, q, "Applying resolved home address before setup...")
		}
		clearPendingHomeAddressWaitResult(job)
		return nil
	}
	now := pendingHomeAddressNow()
	startedAt, deadline, _ := pendingHomeAddressWaitWindow(job, now)
	if !now.Before(deadline) {
		return pendingHomeAddressTimeoutError(job, startedAt, deadline)
	}
	if cfg.StackKitCommander == nil || strings.TrimSpace(state.AgentID) == "" {
		return pendingHomeAddressWait(job, q, serverID, state.OwnerEmail, "waiting_server", nil)
	}
	release, err := TargetStackKitReleaseForStack(ctx, request.TenantID, request.StackID)
	if err != nil || release == nil {
		return pendingHomeAddressWait(job, q, serverID, state.OwnerEmail, "waiting_server", err)
	}
	dispatcher := homeAddressDispatcherFor(cfg.StackKitCommander, *release, job.ID)
	target := HostOperationTarget{TenantID: request.TenantID, AgentID: strings.TrimSpace(state.AgentID)}
	stepCtx, cancel := context.WithTimeout(ctx, HomeAddressCommandTimeout)
	answer, statusErr := dispatcher.Status(stepCtx, target)
	cancel()
	if statusErr != nil {
		return pendingHomeAddressWait(job, q, serverID, state.OwnerEmail, "waiting_server", statusErr)
	}
	if answer.State == stackkitcommand.HomeAddressNone &&
		snapshot.Result[homeAddressRequestedResultKey] != true &&
		stackkitcommand.ValidOwnerEmail(strings.TrimSpace(state.OwnerEmail)) {
		reqCtx, reqCancel := context.WithTimeout(ctx, HomeAddressCommandTimeout)
		requested, reqErr := dispatcher.Request(reqCtx, target, strings.TrimSpace(state.OwnerEmail), HomeAddressName(state.StackName), "")
		reqCancel()
		if reqErr == nil {
			answer = requested
			job.mutateResult(func(result map[string]interface{}) {
				result[homeAddressRequestedResultKey] = true
			})
		} else {
			logger.Default().Warn("pending_home_address_request_failed", "job_id", job.ID, "server_id", serverID, "error", reqErr)
		}
	}
	expectedEmail := strings.TrimSpace(state.OwnerEmail)
	answerEmail := strings.TrimSpace(answer.Email)
	if (answer.State == stackkitcommand.HomeAddressConfirmed || answer.State == stackkitcommand.HomeAddressOpen) &&
		specv2.IsInstallZone(answer.Domain) &&
		answer.Domain != specv2.InstallZonePreview &&
		stackkitcommand.ValidOwnerEmail(answerEmail) {
		if expectedEmail != "" && !strings.EqualFold(answerEmail, expectedEmail) {
			logger.Default().Warn("pending_home_address_email_mismatch", "job_id", job.ID, "server_id", serverID)
			return pendingHomeAddressWait(job, q, serverID, expectedEmail, "email_mismatch", nil)
		}
		updatedSpec, commitErr := cfg.PendingHomeAddress.CommitPendingHomeAddress(ctx, request.TenantID, request.OwnerID, request.StackID, answer.Domain, answerEmail)
		if commitErr != nil {
			return wrapProvisionCause(StepPrepareRollout, commitErr, "The confirmed kombify.me address could not be saved before setup.")
		}
		applyResolvedHomeAddressToJob(job, updatedSpec, answer.Domain, answerEmail)
		return pendingHomeAddressResolvedReplayWait(job, q, "Applying confirmed kombify.me address before setup...")
	}
	return pendingHomeAddressWait(job, q, serverID, firstNonEmpty(expectedEmail, answerEmail), answer.State, nil)
}

func pendingHomeAddressWait(job *Job, q *Queue, serverID, email, state string, cause error) error {
	now := pendingHomeAddressNow()
	startedAt, deadline, prevPolls := pendingHomeAddressWaitWindow(job, now)
	if !now.Before(deadline) {
		return pendingHomeAddressTimeoutError(job, startedAt, deadline)
	}
	polls := prevPolls + 1
	delay := pendingHomeAddressBackoff(polls)
	if remaining := deadline.Sub(now); remaining < delay {
		delay = remaining
		if delay < time.Second {
			delay = time.Second
		}
	}
	job.mutateResult(func(result map[string]interface{}) {
		result["runtime_phase"] = RuntimePhaseAwaitingHomeAddress
		result[homeAddressWaitStartedAtResultKey] = startedAt.UTC().Format(time.RFC3339Nano)
		result[homeAddressWaitDeadlineAtResultKey] = deadline.UTC().Format(time.RFC3339Nano)
		result[homeAddressWaitPollsResultKey] = polls
		if serverID != "" {
			result["runtime_server_id"] = serverID
		}
		if state != "" {
			result["home_address_state"] = state
		}
		if email != "" {
			result["home_address_email"] = email
		}
	})
	recordManagedProvisionWaitCheckpoint(job, WaitReasonHomeAddressConfirmation)
	q.UpdateProgress(job.ID, 86, "Waiting for kombify.me address confirmation...")
	return &JobWaitError{
		Reason:      WaitReasonHomeAddressConfirmation,
		Message:     "Waiting for the owner to confirm the home's kombify.me address.",
		ResumeAfter: delay,
		Cause:       cause,
	}
}

func clearPendingHomeAddressWaitResult(job *Job) {
	if job == nil {
		return
	}
	job.mutateResult(func(result map[string]interface{}) {
		if stringFromMap(result, "runtime_phase") == RuntimePhaseAwaitingHomeAddress {
			result["runtime_phase"] = string(RuntimePhaseLeaseReady)
		}
		delete(result, "home_address_state")
		delete(result, homeAddressWaitStartedAtResultKey)
		delete(result, homeAddressWaitDeadlineAtResultKey)
		delete(result, homeAddressWaitPollsResultKey)
	})
}

// OwnHomeAddressResultField names, in a removal, the kombify.me address the
// home was founded with and registered itself.
const OwnHomeAddressResultField = "own_home_address"

// OwnHomeAddress is the kombify.me address a homelab's configuration was
// founded with, or "" when it has none of its own: no address, an own domain,
// or one the Homelab holds with its platform identity. The home enrolled its
// own by mail or under the person's kombify account.
func OwnHomeAddress(config map[string]any) string {
	domain := StackDomainBase(config)
	confirmed := stringFromMap(config, HomeAddressEmailConfigKey)
	_, enrolled := meenrollment.FromStackConfig(config)
	if !stackkitcommand.ValidHomeAddressDomain(domain) || !enrolled && !stackkitcommand.ValidOwnerEmail(strings.TrimSpace(confirmed)) {
		return ""
	}
	return domain
}

// HoldsOwnHomeAddress reports a home with a registration of its own at kombify
// Me. Unlike OwnHomeAddress it also counts a home that went home-only and keeps
// its address reserved, and one that was taken over with its address: that
// registration is only on its server.
func HoldsOwnHomeAddress(config map[string]any) bool {
	_, enrolled := meenrollment.FromStackConfig(config)
	_, takenOver := nodehome.StackTakeover(config)
	return enrolled || stackkitcommand.ValidOwnerEmail(strings.TrimSpace(stringFromMap(config, HomeAddressEmailConfigKey))) ||
		takenOver && stackkitcommand.ValidHomeAddressDomain(StackDomainBase(config))
}

// TakenOverHomeResultField says, in a removal, that the home was taken over
// from its server. Homelab holds no enrollment of such a home, not even one it
// made for the same home before the owner detached the server and connected it
// again, so the server gives back the address it is registered with itself.
const TakenOverHomeResultField = "taken_over_home"

// ownHomeAddressOfRemoval is that address for the home a job removes.
func ownHomeAddressOfRemoval(job *Job) string {
	address, _ := job.Snapshot().Result[OwnHomeAddressResultField].(string)
	return address
}

func homeAddressResult(answer stackkitcommand.HomeAddress, err error) map[string]interface{} {
	if err != nil {
		return map[string]interface{}{"state": "unknown", "reason_code": "home_address_unavailable"}
	}
	return map[string]interface{}{"state": answer.State, "reason_code": answer.Reason, "address": answer.Domain}
}

// homeAddressDispatcherFor sends the steps under the release this job works with.
func homeAddressDispatcherFor(sender StackKitCommandSender, release stackkitrelease.Release, jobID string) *HomeAddressDispatcher {
	return &HomeAddressDispatcher{sender: sender, jobID: jobID, releaseResolver: func() (*stackkitrelease.Release, error) { return &release, nil }}
}

// openHomeAddress makes a home that was set up with its own kombify.me address
// reachable there, once everything in it is applied and verified. The server
// refuses it until the sign-in in front of every app is proven, and closes a
// home that was open before when that proof fails now. A server whose Guard is
// too old for that proof is not asked and stays as it is until its Guard has
// updated itself. It never fails the setup: the home is
// ready at home either way, the result says what is missing, and the owner can
// try again from the page.
func (r *deployRollout) openHomeAddress(ctx context.Context) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.cfg.OwnHomeAddress == nil || r.managedRuntime || r.actionReq.HomelabEnrollment == nil {
		return
	}
	address, err := r.cfg.OwnHomeAddress(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		logger.Default().Warn("home_address_not_open", "job_id", r.job.ID, "error", err)
	}
	if address == "" {
		return
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil || release == nil {
		return
	}
	r.q.UpdateProgress(r.job.ID, 94, "Opening the home's address...")
	target := HostOperationTarget{TenantID: r.actionReq.TenantID, AgentID: strings.TrimSpace(r.actionReq.HomelabEnrollment.RuntimeAgentID)}
	answer, err := homeAddressDispatcherFor(r.cfg.StackKitCommander, *release, r.job.ID).Open(ctx, target)
	if r.runtimeProof == nil {
		r.runtimeProof = map[string]interface{}{}
	}
	r.runtimeProof[HomeAddressResultField] = homeAddressResult(answer, err)
	if err != nil || answer.State != stackkitcommand.HomeAddressOpen || answer.Reason != "" {
		logger.Default().Warn("home_address_not_open", "job_id", r.job.ID, "reason_code", answer.Reason, "error", err)
	}
}

// withdrawHomeAddresses closes the way in to a home that is removed and gives
// its own kombify.me address back, before anything in the home goes. A server
// that may still be open to the internet stops the removal: the person would be
// told that the home is gone while strangers reach what is left of it. The job
// can be started again. An address that is closed but could not be given back is
// recorded and does not keep the home.
//
// A home that was founded with its own address is always asked. For any other
// one, a server that cannot answer such a question never opened one.
func withdrawHomeAddresses(ctx context.Context, cfg *ProvisionConfig, job *Job, servers []LocalStackKitTeardownServerAuthority, tenantID string, release stackkitrelease.Release) error {
	own := ownHomeAddressOfRemoval(job) != ""
	if !own && kombifyme.InstallZoneRegistrationAvailable() && job.Snapshot().Result[TakenOverHomeResultField] != true {
		return nil
	}
	dispatcher := homeAddressDispatcherFor(cfg.StackKitCommander, release, job.ID)
	for _, server := range servers {
		stepCtx, cancel := context.WithTimeout(ctx, HomeAddressCommandTimeout+time.Minute)
		answer, err := dispatcher.WithdrawForRemoval(stepCtx, HostOperationTarget{TenantID: tenantID, AgentID: server.AgentID})
		cancel()
		var missing *agentcontrol.MissingCapabilityError
		if !own && errors.As(err, &missing) || err == nil && answer.State == stackkitcommand.HomeAddressNone && answer.Reason == "" {
			continue
		}
		job.mutateResult(func(result map[string]interface{}) { result[HomeAddressResultField] = homeAddressResult(answer, err) })
		logger.Default().Warn("home_address_not_withdrawn", "job_id", job.ID, "server_id", server.ServerID, "reason_code", answer.Reason, "error", err)
		if err != nil {
			return fmt.Errorf("the home's public address on server %s could not be closed: %w", server.ServerID, err)
		}
		if answer.State == stackkitcommand.HomeAddressOpen || answer.Reason == stackkitcommand.HomeAddressReasonNotClosed {
			return fmt.Errorf("the home's public address on server %s is still open (%s)", server.ServerID, answer.Reason)
		}
	}
	return nil
}

// recordHomeAddressOfGoneServers says that the public address of a home was not
// closed on a server the owner confirmed gone: nothing can be asked of it, and
// it is reachable there again if somebody switches it on.
func recordHomeAddressOfGoneServers(job *Job) {
	address := ownHomeAddressOfRemoval(job)
	if address == "" || kombifyme.InstallZoneRegistrationAvailable() {
		// In kombify Cloud kombify Me already ended the address and its tunnel
		// (AddressRelease).
		return
	}
	job.mutateResult(func(result map[string]interface{}) {
		result[HomeAddressResultField] = map[string]interface{}{"state": "unknown", "reason_code": "server_gone", "address": address}
	})
	logger.Default().Warn("home_address_not_withdrawn", "job_id", job.ID, "reason_code", "server_gone")
}
