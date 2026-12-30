package stacks

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/specv2"
)

const smartHomeGoal = "smart-home"

// settleHomeAssistantChoice stops a run that asks for Smart Home before the
// person said in this request whether Home Assistant is already there. It holds
// for every mode and server, whatever was found, and comes before the key is
// reserved or anything is projected or saved. A Smart Home the deployment
// already has is not asked again. A wish saved earlier that this request does
// not ask for stays saved and has no effect on it, whatever hub it names and
// whatever the deployment has. It reports whether the response is already
// written.
func (h wizardRunHandlers) settleHomeAssistantChoice(e *httpx.Event, run *wizardRunState) bool {
	intent := run.request.Intent
	if !specv2.WantsHomeAssistant(run.explicitIntent.Goals, nil) {
		if specv2.WantsHomeAssistant(intent.Goals, nil) {
			run.request.Intent = specv2.WithoutSmartHome(intent)
			run.priorUnmappedGoals = slices.DeleteFunc(slices.Clone(run.priorUnmappedGoals), func(goal string) bool { return goal == smartHomeGoal })
		}
		return false
	}
	if !specv2.WantsHomeAssistant(intent.Goals, intent.UseCaseSettings[smartHomeGoal]) ||
		specv2.HomeAssistantOriginChosen(run.explicitIntent.UseCaseSettings[smartHomeGoal]) {
		return false
	}
	committed, found := h.committedWizardSpec(e, run)
	if !found || specv2.CarriesSmartHome(committed) {
		return false
	}
	h.refuseUndecidedHomeAssistant(e, run)
	return true
}

// committedWizardSpec returns the spec of the deployment this run changes, nil
// for a new one. found is false for a deployment the person does not have: its
// own lane refuses that. One that cannot be read right now carries nothing.
func (h wizardRunHandlers) committedWizardSpec(e *httpx.Event, run *wizardRunState) (spec map[string]any, found bool) {
	stack := run.resumeStack
	if stackID := run.request.Intent.KitAssignment.KitDeploymentID; stack == nil && stackID != "" {
		stored, err := h.crud.stackStore.GetStack(e.Request.Context(), run.tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (stored == nil || stored.OwnerSubjectID != run.ownerID)) {
			return nil, false
		}
		if err == nil {
			stack = stored
		}
	}
	if stack == nil {
		return nil, true
	}
	spec, _ = stack.Config[stackConfigKeySpecV2].(map[string]any)
	return spec, true
}

func (h wizardRunHandlers) refuseUndecidedHomeAssistant(e *httpx.Event, run *wizardRunState) {
	details := wizardRunDetails("existing_home_assistant_undecided", false, "Choose your Home Assistant",
		"Choose whether to use a Home Assistant you already have or to set up a new one. Nothing was created.")
	details["choices_retained"] = true
	// What is known about a named server helps to choose; it never decides.
	if serverID := strings.TrimSpace(run.request.Intent.Server.ExistingServerID); serverID != "" && h.cfg.ExistingHomeAssistant != nil {
		details["home_assistant_present"], details["existing_app_search"] = h.cfg.ExistingHomeAssistant(e.Request.Context(), run.tenantID, run.ownerID, serverID)
	}
	addWizardRejectedIntent(details, run.requestedIntent, []string{}, h.cfg.ReleaseVersion)
	_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Choose between the existing Home Assistant and a new one", details)
}
