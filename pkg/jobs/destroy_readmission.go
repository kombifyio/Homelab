package jobs

import (
	"context"
	"errors"
	"fmt"
)

// A destroy job admits its deletion again at the start of every attempt, once
// it holds the stack's execution fence: what is torn down is what exists while
// no deploy, retry or other operation of the stack can change it, never the
// picture taken when the person asked. A deploy that was running at the
// request keeps the fence until it ends (a live one within its sequence
// timeout; a dead process's claim lapses with its 90 s execution lease), and
// the waiting job says so (wait reason waiting_stack_execution).

// OfflineRemovalConfirmPayloadField holds the servers the person confirmed gone
// at the request, so every attempt's admission applies the same confirmation.
const OfflineRemovalConfirmPayloadField = "offline_removal_confirm_server_ids"

// DestroyReadmission admits a destroy job again. It returns the admission's
// result fields, or applies=false when the stack keeps its recorded admission
// (a managed stack, no port inventory, or a stack whose projection is already
// retired). A refusal is a *DestroyAdmissionRefusal.
type DestroyReadmission func(ctx context.Context, job JobSnapshot) (fields map[string]interface{}, applies bool, err error)

// DestroyAdmissionRefusal ends a destroy job whose readmission refused it:
// nothing was changed by this attempt. Code is the admission's reason code;
// Servers names the servers it is about (an outdated Guard), if any.
type DestroyAdmissionRefusal struct {
	Code    string
	Message string
	Servers []string
}

// DestroyAdmissionRefusalResultField records a readmission's refusal on the
// job: its reason code and the servers it names, for the deletion dialog.
const DestroyAdmissionRefusalResultField = "destroy_admission_refusal"

func (e *DestroyAdmissionRefusal) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// destroyAdmissionResultFields are the result fields an admission writes; a
// readmission replaces all of them.
var destroyAdmissionResultFields = []string{
	PortTeardownSnapshotResultField, OfflineRemovalEvidenceResultField, ModernTeardownAuthorityResultField,
	LocalStackKitTeardownAuthorityResultField, NoApplyRemovalEvidenceResultField,
}

// readmitDestroy replaces the job's admission with the current one and stores
// it before anything changes. An attempt after an earlier one released the
// port claims keeps the recorded admission, as every attempt did before
// readmission: the claims and everything removed before them are gone, and
// the recorded evidence (a server confirmed gone, a stack never applied) is
// what keeps the attempt off those servers and their workspace.
func readmitDestroy(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue) error {
	if cfg == nil || cfg.DestroyReadmission == nil {
		return nil
	}
	snapshot := job.Snapshot()
	if _, released := snapshot.Result[PortTeardownReleasedResultField]; released {
		return nil
	}
	fields, applies, err := cfg.DestroyReadmission(ctx, snapshot)
	if refusal, refused := destroyAdmissionRefusalOf(err); refused {
		servers := make([]interface{}, 0, len(refusal.Servers))
		for _, server := range refusal.Servers {
			servers = append(servers, server)
		}
		job.mutateResult(func(result map[string]interface{}) {
			result[DestroyAdmissionRefusalResultField] = map[string]interface{}{"reason_code": refusal.Code, "servers": servers}
		})
	}
	if err != nil || !applies {
		return err
	}
	job.mutateResult(func(result map[string]interface{}) {
		for _, key := range destroyAdmissionResultFields {
			delete(result, key)
		}
		delete(result, DestroyAdmissionRefusalResultField)
		for key, value := range fields {
			result[key] = value
		}
	})
	if q == nil {
		return nil
	}
	if syncer := q.executionSnapshotSyncer(); syncer != nil {
		if err := syncer(ctx, job.Snapshot()); err != nil {
			return fmt.Errorf("store the deletion's admission: %w", err)
		}
	}
	return nil
}

// destroyAdmissionRefusalOf is the refusal inside err, if any.
func destroyAdmissionRefusalOf(err error) (*DestroyAdmissionRefusal, bool) {
	var refusal *DestroyAdmissionRefusal
	if errors.As(err, &refusal) && refusal != nil {
		return refusal, true
	}
	return nil, false
}
