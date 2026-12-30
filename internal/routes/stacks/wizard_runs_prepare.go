package stacks

import (
	"context"
	// #nosec G501 -- md5 derives the deterministic homelab id matching
	// migration 044's backfill scheme ('hl-' || md5(md5(tenant)||md5(owner)));
	// it is an identity projection, not cryptography.
	"crypto/md5" //nolint:gosec
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// A conflict can surface before reservation or under the final store lock.
// Once reserved the same attempt must retain its original request and key.
func setupChangeDetails(err error, reserved bool) map[string]any {
	var goal string
	switch {
	case errors.Is(err, errMailSetupChanged):
		goal = "mail"
	case errors.Is(err, errFilesSetupChanged):
		goal = "files"
	default:
		return nil
	}
	body := "Review the saved application and its settings before continuing."
	if reserved {
		body = "Restore the matching saved settings before resuming the original request with the same Idempotency-Key."
	}
	details := wizardRunDetails("wizard_setup_choices_changed", false, "Review your application choices", body)
	details["goal"], details["reserved"] = goal, reserved
	return details
}

// wizardRunState threads the per-run facts through the flow helpers.
type wizardRunState struct {
	// remoteTargetFromStorage marks a remote connection copied from the stack
	// by a retry, not entered in this request: it is never recorded as the
	// target the person entered (platform-x21l30).
	remoteTargetFromStorage bool
	capacityFailures        []map[string]any
	blockedCapabilities     []wizardBlockedCapability
	ionosMemoryEnabled      bool
	// addressEnrollment is the homelab's own kombify Me enrollment, set by
	// assignWizardInstallZone for a run with a kombify.me address.
	addressEnrollment *meenrollment.Enrollment
	// addressHeld is set while this request holds its homelab in addressRuns.
	addressHeld bool
	// pendingHomeAddress marks a Proxmox VE guest founding run whose guest asks
	// for its own kombify.me address right after boot before rollout.
	pendingHomeAddress bool
	runID              string
	tenantID           string
	ownerID            string
	request            wizardRunRequest
	// Only these normalized incoming decisions may be written back. Inherited
	// values are for admission/projection, never a stale replacement delta.
	explicitIntent    specv2.WizardIntent
	requestedIntent   specv2.WizardIntent
	intentAdjustments []specv2.IntentAdjustment
	requestHash       string
	key               string
	// homelabID is deterministic and computed up front; the homelab ROW is
	// created lazily (ensureWizardHomelab) only once the run passes
	// validation, so a rejected run leaves no state behind.
	homelabID string
	homelab   *controlplane.Homelab
	// homeAddressEmail is the address the home's own kombify.me address was
	// confirmed with, read from its server.
	homeAddressEmail string
	// priorUnmappedGoals is the durable backlog from the owner's homelab.
	// activatedGoals is the subset the pinned release projected successfully
	// during this run, used for one idempotent owner notification per goal.
	priorUnmappedGoals []string
	activatedGoals     []string
	// resumeStack is the deterministic keyed stack when this request is a
	// same-key retry of a run that already persisted its stack row; resume
	// runs skip coercion and free-name resolution so they converge on the
	// original outcome instead of founding divergent state.
	resumeStack *controlplane.Stack
	// priorFailed is the ledger entry of an earlier failed attempt with this
	// key; the join lane uses its NodeID to avoid appending a second node.
	priorFailed  *controlplane.WizardRun
	pairingJobID string
	// evaluatedGoals is the original projection's scope. Nil is unknown legacy
	// scope; an empty slice records that no backlog goal was evaluated.
	evaluatedGoals []string
	// existingServerIDs is the canonical pre-join runtime baseline. Keeping it
	// in the durable result lets another tab or device distinguish the newly
	// paired server from an already healthy server on the same deployment.
	existingServerIDs []string
	// effectiveKind is the run kind after coercion; requested kind stays in
	// request.Intent.RunKind.
	effectiveKind string
	// layoutRecommendationID is the accepted layout recommendation this run
	// carries out, set only after revalidation accepted it.
	layoutRecommendationID string
	// joinBaseSpec is the deployment's StackSpec before an enrolled server
	// joined it. Every unfinished ledger entry keeps it, so a same-key retry
	// after the join committed still prepares the change set from it.
	joinBaseSpec map[string]any
	// joinRequests are the change sets prepared for that join. They are kept
	// like joinBaseSpec, so a retry dispatches the accepted ones, never a
	// re-planned set.
	joinRequests []jobs.StackKitLifecycleRequest
	// recordIntentRollback asks persistWizardHomelabIntent to snapshot the
	// pre-extension wizard intent so a failed, unapplied extend can roll back
	// without clobbering any newer change.
	recordIntentRollback bool
}

func (run *wizardRunState) coerced() bool {
	return run.effectiveKind != run.request.Intent.RunKind
}

// prepareWizardRun computes the deterministic homelab id, detects a same-key
// resume, and decides the effective run kind: a first-run against a homelab
// that already operates kit deployments is coerced to an expansion (never a
// second homelab, never a parallel first-run). A resume is exempt from
// coercion â€” the first delivery already fixed the run's shape, and re-coercing
// would strip the owner section and diverge the retry from the original.
func (h wizardRunHandlers) prepareWizardRun(e *httpx.Event, run *wizardRunState) bool {
	ctx := e.Request.Context()
	run.homelabID = deterministicHomelabID(run.tenantID, run.ownerID)

	if run.key != "" && run.request.Intent.KitAssignment.Mode != wizardRunKindJoin && run.request.Intent.KitAssignment.Mode != wizardRunKindExtend {
		keyed, err := h.crud.stackStore.GetStack(ctx, run.tenantID, deterministicStackID(run.tenantID, run.ownerID, run.key))
		if err == nil && keyed.OwnerSubjectID == run.ownerID {
			run.resumeStack = keyed
		} else if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
				"Wizard run resume lookup unavailable", wizardRunDetails(
					"wizard_ledger_unavailable", true,
					"Try again",
					"The keyed stack lookup failed; retry with the same Idempotency-Key.",
				))
			return true
		}
	}

	run.effectiveKind = run.request.Intent.RunKind
	if run.request.Intent.KitAssignment.Mode == wizardRunKindJoin || run.request.Intent.KitAssignment.Mode == wizardRunKindExtend {
		// Joining or extending an existing deployment is by definition an expansion.
		run.effectiveKind = specv2.RunKindExpansion
	}
	if run.effectiveKind == specv2.RunKindFirstRun && run.resumeStack == nil {
		count, countErr := h.activeOwnedStackCount(ctx, run.tenantID, run.ownerID)
		if countErr != nil {
			_ = httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
				"Failed to inspect existing kit deployments", nil)
			return true
		}
		if count > 0 {
			run.effectiveKind = specv2.RunKindExpansion
		}
	}
	if run.effectiveKind == specv2.RunKindExpansion {
		// The owner already exists; expansion runs never re-bootstrap it.
		run.request.Owner = nil
	}
	// A saved blocked first run may have no deployment yet. Reconcile it too;
	// admission must always see inherited decisions, not only inherited names.
	if err := h.loadStoredWizardGoals(ctx, run); err != nil {
		if details := setupChangeDetails(err, run.priorFailed != nil || run.resumeStack != nil); details != nil {
			_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The saved application choices conflict", details)
			return true
		}
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stored Wizard goals could not be reconciled", wizardRunDetails(
				"wizard_goal_reconciliation_unavailable", true,
				"Try again",
				"The owner's stored Wizard goals could not be read; no projection was attempted.",
			))
		return true
	}
	if h.settleHomeAssistantChoice(e, run) {
		return true
	}
	// A saved wish is realized through the verified add-use-case lifecycle.
	// Adding a server remains independent and never silently consumes it.
	if run.effectiveKind == specv2.RunKindExpansion && run.homelab != nil {
		wizard, _ := run.homelab.Intent["wizard"].(map[string]any)
		stored, err := wizardIntentFromDocument(wizard)
		if err != nil {
			_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Saved expansion wishes could not be read", nil)
			return true
		}
		for _, profile := range stored.ProfileExpansions {
			for _, goal := range run.explicitIntent.Goals {
				if !slices.Contains(profile.DeferredGoals, goal) {
					continue
				}
				if run.request.Intent.KitAssignment.Mode != wizardRunKindExtend {
					_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Add this use case after the server is ready", wizardRunDetails(
						"profile_expansion_requires_use_case", false, "Review the use case", "The server can be added separately; use Add use cases to review and place this saved wish."))
					return true
				}
				if run.request.Intent.LayoutRecommendation == nil {
					_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Review the server distribution first", wizardRunDetails(
						"layout_recommendation_unverifiable", true, "Review the distribution", "No use case was added; confirm a verified distribution first."))
					return true
				}
			}
		}
	}
	if err := validateUseCaseSettingsAgainstCatalog(run.request.Intent); err != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Wizard use-case settings rejected", wizardRunDetails(
				"wizard_use_case_setting_rejected", false, "Change the setting", err.Error()))
		return true
	}
	if err := validateUseCaseFirstStepsAgainstCatalog(run.request.Intent); err != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Wizard first steps rejected", wizardRunDetails(
				"wizard_use_case_first_step_rejected", false, "Change the first steps", err.Error()))
		return true
	}
	effectiveIntent, blocked, admissionErr := admitWizardDesiredCapabilities(run.request.Intent)
	if admissionErr != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Wizard use-case capabilities rejected", wizardRunDetails(
				"wizard_use_case_capability_rejected", false, "Change the capability", admissionErr.Error()))
		return true
	}
	run.request.Intent = effectiveIntent
	run.blockedCapabilities = blocked
	return !admitWizardGuestAccelerator(e, &run.request)
}

// ensureWizardHomelab founds (or loads) the owner's homelab row. Called only
// after the run passed projection + CLI validation so a rejected run creates
// nothing; the id is deterministic, so validation already used the same value
// as fleetRef.
func (h wizardRunHandlers) ensureWizardHomelab(e *httpx.Event, run *wizardRunState, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		name = defaultCreateStackName
	}
	homelab, err := h.crud.homelabStore.GetOrCreateHomelabForOwner(e.Request.Context(), controlplane.CreateHomelabRequest{
		ID:             run.homelabID,
		TenantID:       run.tenantID,
		OwnerSubjectID: run.ownerID,
		Name:           name,
	})
	if err != nil {
		_ = httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"Failed to resolve homelab", nil)
		return true
	}
	run.homelab = homelab
	return false
}

func (h wizardRunHandlers) activeOwnedStackCount(ctx context.Context, tenantID, ownerID string) (int, error) {
	stacks, err := h.crud.stackStore.ListStacksByTenant(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, stack := range stacks {
		if stack.OwnerSubjectID == ownerID {
			count++
		}
	}
	return count, nil
}

// deterministicHomelabID mirrors migration 044's backfill scheme so a wizard
// first-run racing the backfill (or a crash-retry) converges on one id:
// 'hl-' || md5(md5(tenant) || md5(owner)).
func deterministicHomelabID(tenantID, ownerID string) string {
	inner := md5Hex(tenantID) + md5Hex(ownerID)
	return "hl-" + md5Hex(inner)
}

func md5Hex(value string) string {
	sum := md5.Sum([]byte(value)) // #nosec G401 -- identity derivation, see package comment on the import.
	return hex.EncodeToString(sum[:])
}

// admitModernFounding gates founding Modern Homelab. While the owner's
// modern_homelab_founding flag is off no Modern deployment is founded on any
// transport. With it on, a founding names exactly two of the owner's enrolled
// servers: the Home server (existing_server_id) and the Cloud server
// (cloud_server_id); a new, managed or single server is refused.
func (h wizardRunHandlers) admitModernFounding(e *httpx.Event, ownerID string, request wizardRunRequest) bool {
	intent := request.Intent
	if intent.KitAssignment.Mode != wizardRunKindFound || intent.KitAssignment.KitSlug != specv2.KitSlugModern {
		return false
	}
	enabled := false
	if h.crud.runtimeFeatures != nil {
		if on, err := h.crud.runtimeFeatures.IsEnabled(e.Request.Context(), features.ModernHomelabFounding, ownerID); err == nil {
			enabled = on
		}
	}
	if !enabled {
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Modern Homelab cannot be founded yet", wizardRunDetails(
				"wizard_modern_homelab_unavailable", false,
				"Modern Homelab is not available yet",
				"Choose Basement Kit or Cloud Kit for this homelab.",
			))
		return true
	}
	home, cloud := strings.TrimSpace(intent.Server.ExistingServerID), strings.TrimSpace(intent.Server.CloudServerID)
	if home == "" || cloud == "" || home == cloud || request.Managed != nil || request.Remote != nil || request.Substrate != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Modern Homelab needs one connected server at home and one connected Cloud server", wizardRunDetails(
				"wizard_modern_two_servers_required", false,
				"Choose a server at home and a Cloud server",
				"Modern Homelab joins one of your servers at home with one of your Cloud servers. Choose both before you continue.",
			))
		return true
	}
	return false
}

// refuseModernLocalOnly decides on the intent the run really uses, after the
// stored goals and access are loaded: Cloud applications sign in through the
// home server, so a Modern founding with access only at home is refused,
// whether that mode was sent or inherited.
func refuseModernLocalOnly(e *httpx.Event, request wizardRunRequest) bool {
	intent := request.Intent
	if intent.KitAssignment.Mode != wizardRunKindFound || intent.KitAssignment.KitSlug != specv2.KitSlugModern || !intent.Access.IsLocalOnly() {
		return false
	}
	_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
		"Modern Homelab needs your home server reachable from outside", wizardRunDetails(
			"modern_local_only_unavailable", false,
			"Modern Homelab needs your home server reachable from outside",
			"Choose access from outside for this homelab.",
		))
	return true
}
