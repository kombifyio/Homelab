package jobs

import (
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// The owner's notice of a move (homelab/docs/APPLICATION-MOVE-UNWIND.md,
// section 11). Both producers, the terminal observer and the reclaimer, read
// a terminal move or unwind job through ApplicationMoveNoticeFor and send
// what it decides through the same emitter.

// Notice events of a move.
const (
	// ApplicationMoveNoticeInterrupted: a move ended failed or cancelled and
	// the owner can start it on its original server again.
	ApplicationMoveNoticeInterrupted = "interrupted"
	// ApplicationMoveNoticeSupportRequired: a move or an unwind attempt ended
	// in a support row of section 10 (rows 4 and 7).
	ApplicationMoveNoticeSupportRequired = "support_required"
)

// ApplicationMoveNoticeFacts names the notice one terminal job sends.
type ApplicationMoveNoticeFacts struct {
	TenantID, OwnerID, MoveID, SourceStackID, Event string
	// Epoch is the unwind epoch the job ended at: the move's own (0 unless
	// an earlier attempt advanced it) or the unwind job's.
	Epoch     int
	UseCase   string
	Workloads []string
}

// relocationSupportOutcomeStates are the outcome states shown and not final
// (section 10, row 7, with row 4's destination_activated_unconfirmed);
// transferring, destination_verification_required and source_resume_required
// reach row 7 only when the move cannot be unwound.
var relocationSupportOutcomeStates = map[string]bool{
	"exporting": true, "source_verification_required": true, "transferring": true,
	"destination_verification_required": true, "transfer_receipt_incomplete": true,
	"source_resume_required": true, "destination_activated_unconfirmed": true,
}

// ApplicationMoveNoticeFor decides the notice of a terminal native move or
// unwind job: application.move.interrupted for a failed or cancelled move
// the owner can unwind (display rows 5 and 6 of section 10);
// application.move.support_required for a move or an unwind attempt that
// ends in display row 4 or 7; nothing for a finished or moved state (row 3).
// An unwind that ends retryable, done or superseded, or whose attempt was
// interrupted, sends nothing: the owner started it and the board shows it.
func ApplicationMoveNoticeFor(job JobSnapshot, now time.Time) (ApplicationMoveNoticeFacts, bool) {
	switch job.State {
	case JobStateCompleted, JobStateFailed, JobStateCancelled:
	default:
		return ApplicationMoveNoticeFacts{}, false
	}
	facts := ApplicationMoveNoticeFacts{SourceStackID: strings.TrimSpace(job.TargetID)}
	facts.TenantID, _ = job.Payload["tenant_id"].(string)
	facts.OwnerID, _ = job.Payload["owner_id"].(string)
	var event string
	switch job.Type {
	case JobTypeWorkloadRelocation:
		event = moveNoticeEvent(job, now, &facts)
	case JobTypeWorkloadRelocationUnwind:
		event = unwindNoticeEvent(job, &facts)
	}
	if event == "" || strings.TrimSpace(facts.TenantID) == "" || strings.TrimSpace(facts.OwnerID) == "" ||
		strings.TrimSpace(facts.MoveID) == "" || facts.SourceStackID == "" {
		return ApplicationMoveNoticeFacts{}, false
	}
	facts.Event = event
	return facts, true
}

func moveNoticeEvent(job JobSnapshot, now time.Time, facts *ApplicationMoveNoticeFacts) string {
	request, _ := job.Payload[workloadRelocationPayloadField].(map[string]any)
	if engine, _ := request["engine"].(string); engine != RelocationEngineNative {
		return ""
	}
	facts.MoveID = strings.TrimSpace(job.ID)
	facts.UseCase, _ = request["use_case"].(string)
	facts.Workloads = noticeStrings(request["workloads"])
	outcome, _ := job.Result[WorkloadRelocationResultField].(map[string]any)
	unwind, _ := outcome["unwind"].(map[string]any)
	facts.Epoch = unwindEpoch(unwind["epoch"])
	state, _ := outcome["state"].(string)
	move := controlplane.Job{ID: job.ID, Type: string(JobTypeWorkloadRelocation), State: string(job.State), Result: job.Result}
	switch {
	case state == "destination_activated_unconfirmed":
		return ApplicationMoveNoticeSupportRequired
	case controlplane.RelocationUnwindEligible(move, nil, now) == nil:
		// Section 11: a failed or cancelled move in FENCE_STATES the owner
		// can unwind, display row 5 (release too old) included.
		return ApplicationMoveNoticeInterrupted
	case unwind["reason_code"] == unwindReasonReleaseTooOld:
		return ""
	case relocationSupportOutcomeStates[state]:
		return ApplicationMoveNoticeSupportRequired
	}
	return ""
}

func unwindNoticeEvent(job JobSnapshot, facts *ApplicationMoveNoticeFacts) string {
	facts.MoveID, _ = job.Result[unwindResultRelocationJobID].(string)
	facts.Epoch = unwindEpoch(job.Result[unwindResultEpoch])
	outcomeState, _ := job.Result[unwindResultOutcomeState].(string)
	unwindState, _ := job.Result[WorkloadRelocationUnwindStateField].(string)
	reason, _ := job.Result[unwindResultReasonCode].(string)
	switch {
	case unwindState == unwindStateSuperseded:
		return ""
	case outcomeState == "destination_activated_unconfirmed":
		return ApplicationMoveNoticeSupportRequired
	case reason == unwindReasonReleaseTooOld:
		return ""
	case unwindState == unwindStateRefused || unwindState == unwindStateUnconfirmed:
		return ApplicationMoveNoticeSupportRequired
	}
	return ""
}

func noticeStrings(value any) []string {
	var out []string
	switch items := value.(type) {
	case []string:
		for _, item := range items {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
	case []any:
		for _, raw := range items {
			if item, ok := raw.(string); ok && strings.TrimSpace(item) != "" {
				out = append(out, strings.TrimSpace(item))
			}
		}
	}
	return out
}
