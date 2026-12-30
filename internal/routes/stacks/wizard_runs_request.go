package stacks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// wizardRunRequest is the closed wire contract of one wizard run. Everything
// outside the WizardIntent stays in dedicated sections: owner-bootstrap
// options (first-run only), managed provider selection, and connect-remote
// SSH hints.
type wizardRunRequest struct {
	Intent specv2.WizardIntent `json:"intent"`
	// Owner passes owner-bootstrap options through to the create core
	// (owner_source, owner_email, recovery material refs). Ignored on
	// expansion runs â€” the owner already exists.
	Owner     map[string]any          `json:"owner,omitempty"`
	Managed   *wizardRunManagedParams `json:"managed,omitempty"`
	Remote    *wizardRunRemoteParams  `json:"remote,omitempty"`
	Substrate *WizardSubstrateParams  `json:"substrate,omitempty"`
	Services  []string                `json:"services,omitempty"`
	// HomeAddressEmail is the e-mail address the person confirmed the home's
	// own kombify.me address with (GET /api/v1/servers/{id}/home-address).
	HomeAddressEmail string `json:"home_address_email,omitempty"`
	// AddressEnrollment repeats a run after the person confirmed its
	// kombify.me address (assignWizardInstallZone).
	AddressEnrollment *wizardRunAddressEnrollment `json:"address_enrollment,omitempty"`
}

type wizardRunManagedParams struct {
	RunLifetime       *vmlease.RunLifetime `json:"run_lifetime,omitempty"`
	ProviderID        string               `json:"provider_id"`
	RuntimeOfferingID string               `json:"runtime_offering_id,omitempty"`
	ProviderRegion    string               `json:"provider_region,omitempty"`
	IONOSDatacenter   string               `json:"ionos_datacenter,omitempty"`
}

type wizardRunRemoteParams struct {
	Host        string `json:"host,omitempty"`
	Port        *int   `json:"port,omitempty"`
	User        string `json:"user,omitempty"`
	AuthMethod  string `json:"auth_method,omitempty"`
	SSHKeyLabel string `json:"ssh_key_label,omitempty"`
	UseSudo     bool   `json:"use_sudo,omitempty"`
	// SSHWalletItemID names the kombify Wallet node access item that holds the
	// SSH key or password. A deployment that reads the kombify Wallet requires
	// it for both authentication methods and refuses SSHKeyLabel and Password;
	// a legacy deployment refuses it. The item id is not a secret and is kept
	// in the stack configuration as server_remote_credential_item_id.
	SSHWalletItemID string `json:"ssh_wallet_item_id,omitempty"`
	// Password is accepted for the enrollment request window and is persisted
	// in the wallet under server_remote_credential_ref; it never enters the
	// wizard ledger or stack configuration as plaintext. Legacy deployments only.
	Password string `json:"password,omitempty"`
}

// AdmitWizardCatalogChoices checks a new selection against a single release.
func AdmitWizardCatalogChoices(e *httpx.Event, intent *specv2.WizardIntent) bool {
	return admitWizardCatalogChoices(e, intent, false)
}

func admitWizardCatalogChoices(e *httpx.Event, intent *specv2.WizardIntent, wishesAdmitted bool) bool {
	checkWishes := !wishesAdmitted && len(intent.ProfileExpansions) != 0
	if len(intent.PlatformServices) == 0 && !checkWishes {
		return true
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The StackKits catalog is unavailable", wizardRunDetails(
				"wizard_catalog_unavailable", true,
				"Try again",
				"Reload the catalog and retry with the same attempt key.",
			))
		return false
	}
	if checkWishes && intent.AdmitProfileExpansions(catalog) != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"The profile choices have changed", wizardRunDetails(
				"wizard_profile_choices_changed", false,
				"Review your profile choices",
				"Reload the catalog and review what to leave for later. Nothing has been installed.",
			))
		return false
	}
	if err := intent.BindPlatformWorkloads(catalog); err != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, err.Error(), nil)
		return false
	}
	return true
}

// decodeWizardRun reads and validates the closed request contract. It returns
// ok == false after writing the error response.
func (h wizardRunHandlers) decodeWizardRun(e *httpx.Event) (wizardRunRequest, specv2.WizardIntent, []specv2.IntentAdjustment, bool) {
	var request wizardRunRequest
	body, readErr := io.ReadAll(io.LimitReader(e.Request.Body, maxWizardRunBodyBytes+1))
	if readErr != nil || len(body) == 0 || len(body) > maxWizardRunBodyBytes {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Wizard run request body is missing, unreadable, or too large", wizardRunDetails(
				"wizard_request_invalid", false,
				"Request not understood",
				"Send the wizard run as a JSON body of at most 2 MiB.",
			))
		return request, specv2.WizardIntent{}, nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decodeErr := decoder.Decode(&request); decodeErr != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Invalid wizard run request: "+decodeErr.Error(), wizardRunDetails(
				"wizard_request_invalid", false,
				"Request not understood",
				"The wizard run payload does not match the closed request contract.",
			))
		return request, specv2.WizardIntent{}, nil, false
	}
	requestedIntent := request.Intent
	normalizedIntent, intentAdjustments := specv2.NormalizeCreationIntent(request.Intent)
	request.Intent = normalizedIntent
	if validateErr := request.Intent.Validate(); validateErr != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Invalid wizard intent: "+validateErr.Error(), wizardRunDetails(
				"wizard_intent_invalid", false,
				"Intent rejected",
				"The wizard intent failed the closed contract validation.",
			))
		return request, requestedIntent, intentAdjustments, false
	}
	if !h.validateWizardGuestRequest(e, request) {
		return request, requestedIntent, intentAdjustments, false
	}
	for key := range request.Owner {
		if !isAllowedWizardOwnerOptionKey(key) {
			_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
				fmt.Sprintf("Unknown wizard owner option %q", key), wizardRunDetails(
					"wizard_owner_option_invalid", false,
					"Owner option rejected",
					"The wizard owner payload contains an unsupported field.",
				))
			return request, requestedIntent, intentAdjustments, false
		}
	}
	if denial := h.remoteCredentialSourceDenial(request); denial != nil {
		_ = denial.Write(e)
		return request, requestedIntent, intentAdjustments, false
	}
	return request, requestedIntent, intentAdjustments, true
}

func wizardRunRequestWithIntent(request wizardRunRequest, intent specv2.WizardIntent) wizardRunRequest {
	request.Intent = intent
	return request
}

// validateUseCaseSettingsAgainstCatalog closes the settings contract: every
// use case must be one the resolved catalog knows, every setting one its
// configuration projection declares, and every value one the declaration
// accepts. The resolver is shared with the catalog API, so a client can submit
// exactly the choices that API advertised from either the image catalog or the
// embedded pin.
func validateUseCaseSettingsAgainstCatalog(intent specv2.WizardIntent) error {
	if len(intent.UseCaseSettings) == 0 {
		return nil
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return fmt.Errorf("the StackKits use-case catalog could not be read: %w", err)
	}
	return catalog.ValidateUseCaseSettings(intent.UseCaseSettings)
}

// validateUseCaseFirstStepsAgainstCatalog closes the first-steps contract the
// same way: every named step must be one the resolved catalog declares for
// that use case. Whether a step applies to the backend that is finally
// installed is decided when the use case is ready, not here.
func validateUseCaseFirstStepsAgainstCatalog(intent specv2.WizardIntent) error {
	if len(intent.UseCaseFirstSteps) == 0 {
		return nil
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return fmt.Errorf("the StackKits use-case catalog could not be read: %w", err)
	}
	for slug, steps := range intent.UseCaseFirstSteps {
		useCase, ok := catalog.FindUseCase(slug)
		if !ok {
			return fmt.Errorf("use case %q is not in the catalog", slug)
		}
		for _, id := range steps {
			if _, ok := useCase.FindFirstStep(id); !ok {
				return fmt.Errorf("use case %q declares no first step %q", slug, id)
			}
		}
	}
	return nil
}
