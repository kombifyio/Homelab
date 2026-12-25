package stacks

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// wizardInstallZoneBudget bounds the kombify Me calls inside the run's
	// projection budget.
	wizardInstallZoneBudget = 90 * time.Second

	// wizardAddressConfirmationRequired answers a run whose address the
	// signed-in person still has to confirm at kombify Me.
	wizardAddressConfirmationRequired = "wizard_address_confirmation_required"
)

// WizardAddressEnrollment is the homelab's own kombify Me enrollment. Nil
// means this installation gives no kombify.me address to a person's own server.
type WizardAddressEnrollment interface {
	Request(ctx context.Context, homelab meenrollment.Homelab, email, usedRef string) (meenrollment.Proof, string, error)
	Enroll(ctx context.Context, homelab meenrollment.Homelab, enrollment meenrollment.Enrollment) (string, []byte, error)
	Release(ctx context.Context, homelab meenrollment.Homelab, enrollment meenrollment.Enrollment) error
}

// wizardRunAddressEnrollment names the enrollment the person's client
// confirmed at kombify Me with the proof this run answered before. Without an
// ID it names a Ref kombify Me refused as given up, and the run answers a proof
// with the next one. It is not part of the run's request fingerprint.
type wizardRunAddressEnrollment struct {
	ID  string `json:"id"`
	Ref string `json:"ref"`
}

// addressRuns holds the homelabs whose address a request is working on. Two
// requests of one attempt share its enrollment, so one that fails must not give
// up the address the other is creating the homelab with.
var addressRuns sync.Map

// releasedAddressRefs remembers per homelab the last Ref a failed try gave up,
// so the next try starts after it. It only saves the client a round: without it
// kombify Me refuses the old key and the client asks for the next Ref.
var releasedAddressRefs sync.Map

// assignWizardInstallZone gives a found run that needs one
// (specv2.RequiresInstallZone: a remote Basement on the person's own server
// without an own domain) its kombify.me address before projection, so the spec
// reaches `stackkit init` with <base>.kombify.me as its identity origin.
//
// The address is the homelab's own: it enrolls at kombify Me under the
// person's account, exactly like a homelab set up without Homelab, and its
// tunnel runs on the server. Only the person can confirm that, so the first
// request answers 409 with a proof; the client hands the proof to kombify Me
// with the person's session and sends the run again with the enrollment.
//
// A persisted stack keeps the address it was created with. When kombify Me
// cannot be reached the run is held and reported retryable; it never falls
// back to lab.home. Nothing but the keyed run reservation is persisted before
// the address is assigned. It reports whether it wrote the response.
func (h wizardRunHandlers) assignWizardInstallZone(e *httpx.Event, run *wizardRunState) bool {
	if !specv2.RequiresInstallZone(run.request.Intent) {
		return false
	}
	if run.resumeStack != nil {
		// The origin is immutable: passkeys and sign-in bind to it. A
		// persisted stack keeps it even when addresses were switched off since.
		committed := committedStackDomainBase(run.resumeStack.Config)
		if !specv2.IsInstallZone(committed) || committed == specv2.InstallZonePreview {
			_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The stack already has a different address", installZoneDetails(
				"wizard_identity_origin_conflict", false,
				"The stack of this attempt was created with another address, which stays its identity origin."))
			return true
		}
		run.request.Intent.InstallZone = committed
		if enrollment, ok := meenrollment.FromStackConfig(run.resumeStack.Config); ok {
			run.addressEnrollment = &enrollment
		}
		run.request.Intent.PlatformHeldZone = run.addressEnrollment == nil && run.resumeStack.Config[jobs.HomeAddressEmailConfigKey] == nil
		return false
	}
	if h.cfg.AddressEnrollment == nil {
		return h.assignConfirmedHomeAddress(e, run)
	}
	if run.key == "" {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "A kombify.me address requires an Idempotency-Key", installZoneDetails(
			"wizard_install_zone_requires_idempotency_key", false,
			"Send a stable Idempotency-Key so a retry keeps the same kombify.me address."))
		return true
	}
	principal := identity.FromContext(e.Request.Context())
	if principal == nil || strings.TrimSpace(principal.UserID) != run.ownerID || !strings.Contains(principal.Email, "@") {
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The kombify account has no confirmed email address", installZoneDetails(
			"wizard_address_email_missing", false,
			"A kombify.me address belongs to a person with a confirmed email address. Confirm the email of this kombify account, or use a domain of your own."))
		return true
	}
	// The registration reaches the server through the person's Wallet.
	if err := h.crud.requireWalletCreateRight(e, run.ownerID); err != nil {
		return true
	}
	homelab := run.addressHomelab()
	if _, busy := addressRuns.LoadOrStore(homelab.StackID, true); busy {
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This setup is already running", installZoneDetails(
			"wizard_address_in_progress", true, "Another request of the same setup is still running. Wait a moment and try again."))
		return true
	}
	run.addressHeld = true
	ctx, cancel := context.WithTimeout(e.Request.Context(), wizardInstallZoneBudget)
	defer cancel()
	confirmed := run.request.AddressEnrollment
	if confirmed == nil || strings.TrimSpace(confirmed.ID) == "" {
		released, _ := releasedAddressRefs.Load(homelab.StackID)
		usedRef, _ := released.(string)
		if confirmed != nil {
			if usedRef = strings.TrimSpace(confirmed.Ref); !meenrollment.ValidRef(usedRef) {
				return h.refuseIncompleteEnrollment(e)
			}
			// Remembered, so a further try does not walk the given-up keys again.
			releasedAddressRefs.Store(homelab.StackID, usedRef)
		}
		proof, ref, err := h.cfg.AddressEnrollment.Request(ctx, homelab, principal.Email, usedRef)
		if err != nil {
			return h.holdForAddress(e, run, err)
		}
		details := installZoneDetails(wizardAddressConfirmationRequired, true,
			"The person confirms the homelab's kombify.me address with their kombify account. The Homelab app does that on its own; an agent asks the person to finish the setup there.")
		details["address_confirmation"] = map[string]any{"ref": ref, "proof": proof}
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The kombify.me address still needs the person's confirmation", details)
		return true
	}
	enrollment := meenrollment.Enrollment{
		ID: strings.ToLower(strings.TrimSpace(confirmed.ID)), Ref: strings.TrimSpace(confirmed.Ref),
		Email: strings.ToLower(strings.TrimSpace(principal.Email)), Name: run.request.Intent.Name,
	}
	if !enrollment.Valid() {
		return h.refuseIncompleteEnrollment(e)
	}
	base, registration, err := h.cfg.AddressEnrollment.Enroll(ctx, homelab, enrollment)
	clear(registration)
	if err != nil {
		run.addressEnrollment = &enrollment // given up again when this request ends
		return h.holdForAddress(e, run, err)
	}
	zone := base + ".kombify.me"
	logger.Default().Info("wizard_install_zone_registered", "run_id", run.runID, "stack_id", homelab.StackID, "zone", zone)
	run.request.Intent.InstallZone = zone
	run.addressEnrollment = &enrollment
	return false
}

func (h wizardRunHandlers) refuseIncompleteEnrollment(e *httpx.Event) bool {
	_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "The confirmed kombify.me enrollment is incomplete", installZoneDetails(
		"wizard_address_enrollment_invalid", false,
		"Send the run again without address_enrollment to get a new proof."))
	return true
}

// WizardHomeAddress reads the kombify.me address of the home on one connected
// server from that server itself, with the e-mail address it was confirmed
// with: "" while the owner has not confirmed it.
type WizardHomeAddress interface {
	Confirmed(ctx context.Context, tenantID, ownerID, serverID string) (address, email string, err error)
}

// assignConfirmedHomeAddress gives a found run on a Homelab without kombify
// Cloud the address its own server registered with StackKits. The owner
// confirmed it with a click in a mail before this run; the address comes from
// the server's answer, never from the request. Passkeys bind to the sign-in of
// that address, so the home is not founded before it is known. The run names the
// e-mail address the person confirmed it with; a registration left on the server
// by somebody else is not taken over. Without a
// connected server the run is refused for its missing domain, as before.
func (h wizardRunHandlers) assignConfirmedHomeAddress(e *httpx.Event, run *wizardRunState) bool {
	serverID := strings.TrimSpace(run.request.Intent.Server.ExistingServerID)
	if h.cfg.HomeAddress == nil || serverID == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(e.Request.Context(), wizardInstallZoneBudget)
	defer cancel()
	zone, email, err := h.cfg.HomeAddress.Confirmed(ctx, run.tenantID, run.ownerID, serverID)
	if err != nil {
		logger.Default().Warn("wizard_home_address_held", "run_id", run.runID, "server_id", serverID, "error", err)
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The home's address could not be read", installZoneDetails(
			"wizard_home_address_unavailable", true, "The server did not answer. Nothing was created; try again."))
		return true
	}
	if !specv2.IsInstallZone(zone) {
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The home's address is not confirmed", installZoneDetails(
			"wizard_home_address_unconfirmed", true, "Confirm the address with the link in the mail first, or choose access at home only."))
		return true
	}
	if email == "" || !strings.EqualFold(strings.TrimSpace(run.request.HomeAddressEmail), email) {
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The home's address is not confirmed", installZoneDetails(
			"wizard_home_address_unconfirmed", true, "This server holds an address that was confirmed with another e-mail address. Confirm it with your own first."))
		return true
	}
	run.request.Intent.InstallZone, run.homeAddressEmail = zone, email
	return false
}

func (run *wizardRunState) addressHomelab() meenrollment.Homelab {
	return meenrollment.Homelab{TenantID: run.tenantID, OwnerID: run.ownerID, StackID: deterministicStackID(run.tenantID, run.ownerID, run.key)}
}

// holdForAddress answers a run kombify Me did not give an address. A refusal
// carries kombify Me's own text, which names what the person can do.
func (h wizardRunHandlers) holdForAddress(e *httpx.Event, run *wizardRunState, err error) bool {
	logger.Default().Warn("wizard_install_zone_held", "run_id", run.runID, "stack_id", run.addressHomelab().StackID, "error", err)
	var refusal *meenrollment.CommandError
	if errors.As(err, &refusal) {
		details := installZoneDetails("wizard_install_zone_refused", true, refusal.Message)
		details["home_address_reason"] = stackkitcommand.HomeAddressReason(refusal.Message)
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The kombify.me address could not be registered", details)
		return true
	}
	_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The kombify.me address could not be registered",
		installZoneDetails("wizard_install_zone_unavailable", true,
			"kombify.me is unavailable. Nothing was created; try again."))
	return true
}

// releaseUnusedWizardAddress gives the run's address up again when no stack
// was created with it, so it does not use up the account's homelabs.
func (h wizardRunHandlers) releaseUnusedWizardAddress(e *httpx.Event, run *wizardRunState) {
	if run.addressHeld {
		defer addressRuns.Delete(run.addressHomelab().StackID)
	}
	if run.addressEnrollment == nil || run.resumeStack != nil || h.cfg.AddressEnrollment == nil {
		return
	}
	ctx := context.WithoutCancel(e.Request.Context())
	if _, err := h.crud.stackStore.GetStack(ctx, run.tenantID, run.addressHomelab().StackID); !errors.Is(err, controlplane.ErrNotFound) {
		return
	}
	h.releaseWizardAddress(ctx, run, *run.addressEnrollment)
}

func (h wizardRunHandlers) releaseWizardAddress(ctx context.Context, run *wizardRunState, enrollment meenrollment.Enrollment) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := h.cfg.AddressEnrollment.Release(ctx, run.addressHomelab(), enrollment); err != nil {
		logger.Default().Warn("wizard_install_zone_not_released", "run_id", run.runID, "enrollment_id", enrollment.ID, "error", err)
		return
	}
	releasedAddressRefs.Store(run.addressHomelab().StackID, enrollment.Ref)
}

func installZoneDetails(reasonCode string, retryable bool, body string) map[string]any {
	details := wizardRunDetails(reasonCode, retryable, "kombify.me address", body)
	details["step"] = "install_zone"
	details["choices_retained"] = true
	details["creation_started"] = false
	return details
}

// committedStackDomainBase reads network.domain.base of a persisted stack's
// Architecture v2 spec.
func committedStackDomainBase(config map[string]any) string {
	spec, _ := config[stackConfigKeySpecV2].(map[string]any)
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	base, _ := domain["base"].(string)
	return strings.TrimSpace(base)
}
