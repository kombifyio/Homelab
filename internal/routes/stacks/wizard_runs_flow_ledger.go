package stacks

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
	"strings"
)

// A completed response requires its durable outcome; a failed write is a
// retryable failure on the existing identity, never a misleading accepted202.
func (h wizardRunHandlers) recordWizardRun(ctx context.Context, run *wizardRunState, outcome controlplane.WizardRun, result map[string]any) error {
	return h.writeWizardRunLedger(ctx, run, outcome, "completed", "", result)
}

// recordWizardRunFailure writes a failed ledger entry after a side-effectful
// partial failure so a same-key retry converges on the partial outcome (the
// join lane reuses the recorded node id) instead of duplicating it.
func (h wizardRunHandlers) recordWizardRunFailure(ctx context.Context, run *wizardRunState, outcome controlplane.WizardRun, reason string) {
	h.writeWizardRunLedger(ctx, run, outcome, "failed", reason, map[string]any{})
}

func (h wizardRunHandlers) writeWizardRunLedger(ctx context.Context, run *wizardRunState, outcome controlplane.WizardRun, status, reason string, result map[string]any) error {
	outcome.Status, outcome.ErrorReason = status, reason
	entry := h.wizardRunLedgerEntry(run, outcome, result)
	stored, err := h.wizardRuns.UpsertWizardRun(ctx, entry)
	if err != nil {
		logger.Default().Warn("wizard_run_ledger_write_failed", "error", err, "run_id", run.runID)
		return err
	}
	run.runID = stored.ID
	run.pairingJobID = stored.PairingJobID
	return nil
}

func (h wizardRunHandlers) wizardRunLedgerEntry(run *wizardRunState, outcome controlplane.WizardRun, result map[string]any) controlplane.WizardRun {
	addWizardResumeContext(result, run.request, run.effectiveKind)
	if _, ok := result["unmapped_goals"]; !ok && run.priorFailed != nil {
		if raw, present := run.priorFailed.Result["unmapped_goals"]; present {
			result["unmapped_goals"] = raw
		}
	}
	if run.evaluatedGoals != nil {
		result["evaluated_goals"] = append([]string{}, run.evaluatedGoals...)
	}
	if run.joinBaseSpec != nil && outcome.Status != "completed" {
		result[wizardJoinBaseSpecKey] = run.joinBaseSpec
		if run.joinRequests != nil {
			result[wizardJoinRequestsKey] = run.joinRequests
		}
	}
	if len(run.intentAdjustments) > 0 {
		result["intent_adjustments"] = append([]specv2.IntentAdjustment(nil), run.intentAdjustments...)
		result["effective_intent"] = run.request.Intent
	}
	if outcome.PairingJobID == "" {
		outcome.PairingJobID = run.pairingJobID
	}
	ledgerRequest := wizardRunRequestWithIntent(run.request, run.requestedIntent)
	entry := controlplane.WizardRun{
		ID:               run.runID,
		TenantID:         run.tenantID,
		OwnerSubjectID:   run.ownerID,
		IdempotencyKey:   run.key,
		RequestSHA256:    run.requestHash,
		RunKind:          run.effectiveKind,
		RequestedRunKind: run.request.Intent.RunKind,
		HomelabID:        run.homelabIDForLedger(),
		StackID:          outcome.StackID,
		NodeID:           outcome.NodeID,
		JobID:            outcome.JobID,
		PairingJobID:     outcome.PairingJobID,
		Status:           outcome.Status,
		ErrorReason:      outcome.ErrorReason,
		Intent:           wizardRunIntentDocument(ledgerRequest),
		Result:           result,
	}
	return entry
}

// addWizardResumeContext keeps the owner-scoped run ledger authoritative for
// browser resume without persisting credentials or the raw owner options. The
// creating page needs only display and routing facts; pairing tokens remain in
// their short-lived job result.
func addWizardResumeContext(result map[string]any, request wizardRunRequest, runKind string) {
	resume := map[string]any{}
	if transport := strings.TrimSpace(request.Intent.Server.Transport); transport != "" {
		resume["server_provisioning_mode"] = transport
	}
	if request.Remote != nil {
		if host := strings.TrimSpace(request.Remote.Host); host != "" {
			resume["remote_server_host"] = host
			resume["expected_device_name"] = host
		}
		if user := strings.TrimSpace(request.Remote.User); user != "" {
			resume["remote_server_user"] = user
		}
		if request.Remote.Port != nil {
			resume["remote_server_port"] = *request.Remote.Port
		}
		if method := strings.TrimSpace(request.Remote.AuthMethod); method != "" {
			resume["remote_server_auth_method"] = method
		}
		if ref := strings.TrimSpace(request.Remote.SSHKeyLabel); ref != "" {
			resume["remote_server_credential_ref"] = ref
		}
		if itemID := strings.TrimSpace(request.Remote.SSHWalletItemID); itemID != "" {
			resume["remote_server_credential_item_id"] = itemID
		}
	}
	if _, ok := resume["expected_device_name"]; !ok {
		for _, role := range request.Intent.Server.Roles {
			if role = strings.TrimSpace(role); role != "" {
				resume["expected_device_name"] = strings.TrimSpace(request.Intent.Name) + "-" + role
				break
			}
		}
	}

	bootstrapMode := strings.TrimSpace(stringFromAny(request.Owner["owner_bootstrap_mode"]))
	ownerSource := strings.TrimSpace(stringFromAny(request.Owner["owner_source"]))
	if runKind == specv2.RunKindFirstRun && bootstrapMode != "" && bootstrapMode != ownerBootstrapModeNone &&
		(ownerSource == ownerSourceLocal || ownerSource == ownerSourceCloudLinked) {
		resume["owner_seed_expected"] = true
		summary := map[string]any{"source": ownerSource}
		for option, field := range map[string]string{
			"owner_email":        "email",
			"owner_username":     "username",
			"owner_display_name": "display_name",
		} {
			if value := strings.TrimSpace(stringFromAny(request.Owner[option])); value != "" {
				summary[field] = value
			}
		}
		resume["owner_seed_summary"] = summary
	}
	if len(resume) > 0 {
		result["resume_context"] = resume
	}
}

// homelabIDForLedger returns the homelab id only once the row exists — the
// ledger's composite FK requires a real row, and failure entries may be
// written before ensureWizardHomelab ran.
func (run *wizardRunState) homelabIDForLedger() string {
	if run.homelab != nil {
		return run.homelab.ID
	}
	return ""
}

// wizardRunIntentDocument stores the run request in the ledger for audit and
// resume. The owner section may carry bootstrap references, so it is reduced
// to its key names; raw values never enter the ledger.
func wizardRunIntentDocument(request wizardRunRequest) map[string]any {
	doc := map[string]any{}
	if raw, err := json.Marshal(request.Intent); err == nil {
		var intent map[string]any
		if err := json.Unmarshal(raw, &intent); err == nil {
			doc["intent"] = intent
		}
	}
	if len(request.Services) > 0 {
		doc["services"] = request.Services
	}
	if len(request.Owner) > 0 {
		keys := make([]string, 0, len(request.Owner))
		for key := range request.Owner {
			keys = append(keys, key)
		}
		doc["owner_option_keys"] = keys
	}
	return doc
}

// addWizardProjectionFields attaches the projection's intent leftovers and the
// pinned release version to a run response/result map.
func addWizardProjectionFields(data map[string]any, projection *specv2.Projection, releaseVersion string) {
	if len(projection.UnmappedGoals) > 0 {
		data["unmapped_goals"] = projection.UnmappedGoals
	}
	if projection.UnmappedPurpose != "" {
		data["unmapped_purpose"] = projection.UnmappedPurpose
	}
	if releaseVersion != "" {
		data["release_version"] = releaseVersion
	}
}

// mergeWizardSetupAnswers projects desired decisions into the existing intent
// document. Empty arrays are explicit "none/off", never absence or defaults.
func mergeWizardSetupAnswers(wizard map[string]any, answers map[string]map[string][]string) {
	if len(answers) == 0 {
		return
	}
	stored, _ := wizard["use_case_setup_answers"].(map[string]any)
	if stored == nil {
		stored = map[string]any{}
	}
	for slug, values := range answers {
		merged, _ := stored[slug].(map[string]any)
		if merged == nil {
			merged = map[string]any{}
		}
		for id, choices := range values {
			kept := make([]string, len(choices))
			copy(kept, choices)
			merged[id] = kept
		}
		stored[slug] = merged
	}
	wizard["use_case_setup_answers"] = stored
}

// applyStackBootstrapLevel settles install.bootstrapLevel before validation.
// An existing stack keeps its persisted level: a person's later profile edit
// affects only that person's guidance and future new stacks. A new stack
// receives the creating person's setup_autonomy proposal, or the tailored
// system default when the person never answered.
func (h wizardRunHandlers) applyStackBootstrapLevel(ctx context.Context, tenantID, ownerID string, spec, committed map[string]any) error {
	if committed != nil {
		install, _ := committed["install"].(map[string]any)
		level, _ := install["bootstrapLevel"].(string)
		if strings.TrimSpace(level) == "" {
			return nil
		}
		source, _ := install["bootstrapLevelSource"].(string)
		projected, ok := spec["install"].(map[string]any)
		if !ok {
			return nil
		}
		projected["bootstrapLevel"] = level
		if strings.TrimSpace(source) == "" {
			delete(projected, "bootstrapLevelSource")
		} else {
			projected["bootstrapLevelSource"] = source
		}
		return nil
	}
	var disclosure *core.OperatorSelfDisclosure
	if h.selfDisclosures != nil && tenantID != "" && ownerID != "" {
		stored, err := h.selfDisclosures.GetOperatorSelfDisclosure(ctx, tenantID, ownerID)
		switch {
		case errors.Is(err, controlplane.ErrNotFound):
		case err != nil:
			return err
		default:
			disclosure = &stored.Disclosure
		}
	}
	level, source := unifier.BootstrapLevelFromSelfDisclosure(disclosure)
	_, err := specv2.MaterializeBootstrapLevel(spec, level, source)
	return err
}

// applyStackBrandProjection compiles the derived StackSpec.brandProjection
// from the owner's Stack Identity (the homelab row) into the projected spec,
// so the pinned CLI validates it with the rest. The projection is a
// non-authoritative render input: without a chosen name, a readable identity
// or a pinned release that admits the field, the spec carries none.
func (h wizardRunHandlers) applyStackBrandProjection(ctx context.Context, tenantID, ownerID string, spec map[string]any) {
	var projection map[string]any
	if h.crud.homelabStore != nil && tenantID != "" {
		if homelab, err := h.crud.homelabStore.GetHomelabByOwner(ctx, tenantID, ownerID); err == nil {
			// The row only holds identities that passed the strict ingest; a
			// compile error leaves the derived field out instead of blocking.
			projection, _ = specv2.CompileHomelabBrandProjection(homelab)
		}
	}
	specv2.ApplyBrandProjection(spec, projection, h.cfg.ReleaseVersion)
}
