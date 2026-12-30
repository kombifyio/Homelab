package stacks

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercontrol"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
)

const (
	memoryUpgradePersonOnly = "memory_upgrade_owner_person_only"
	memoryUpgradeNotFound   = "memory_upgrade_not_found"
	memoryUpgradeNotOpen    = "memory_upgrade_not_open"

	memoryUpgradeOffered = "offered"
)

// MemoryUpgrades reads and answers the offers of a free move to more memory.
type MemoryUpgrades interface {
	GetSupportReplacementByStack(ctx context.Context, tenantID, ownerSubjectID, stackID string) (*providercontrol.SupportReplacementRecord, error)
	AcceptSupportReplacement(ctx context.Context, req providercontrol.AcceptSupportReplacementRequest) (providercontrol.SupportReplacementRecord, error)
	CloseSupportReplacement(ctx context.Context, tenantID, replacementID, ownerSubjectID, closedReason string) (providercontrol.SupportReplacementRecord, error)
}

// MemoryUpgradeRouteConfig wires the owner's view of an offer. A nil Upgrades
// has no offers. Flags opens accepting; reading and declining do not need it.
type MemoryUpgradeRouteConfig struct {
	DeploymentMode config.DeploymentMode
	Upgrades       MemoryUpgrades
	Flags          HomeRestoreFlags
}

type memoryUpgradeHandlers struct {
	crud     crudRouteHandlers
	upgrades MemoryUpgrades
	flags    HomeRestoreFlags
}

// RegisterMemoryUpgradeRoutes registers the owner's read and answer.
func RegisterMemoryUpgradeRoutes(r *httpx.Router, cfg MemoryUpgradeRouteConfig) {
	h := memoryUpgradeHandlers{crud: crudRouteHandlers{deploymentMode: cfg.DeploymentMode, stackStore: currentControlPlaneStores().Stacks}, upgrades: cfg.Upgrades, flags: cfg.Flags}
	r.GET("/api/v1/stacks/{id}/memory-upgrade", h.read)
	r.POST("/api/v1/stacks/{id}/memory-upgrade/accept", h.accept)
	r.POST("/api/v1/stacks/{id}/memory-upgrade/decline", h.decline)
}

type memoryUpgradeView struct {
	ReplacementID  string     `json:"replacement_id"`
	State          string     `json:"state"`
	ReasonCode     string     `json:"reason_code"`
	Reason         string     `json:"reason"`
	FromMemoryGB   int        `json:"from_memory_gb"`
	ToMemoryGB     int        `json:"to_memory_gb"`
	FreeOfCharge   bool       `json:"free_of_charge"`
	ConsentVersion string     `json:"consent_version,omitempty"`
	ConsentText    string     `json:"consent_text,omitempty"`
	OfferedAt      time.Time  `json:"offered_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	AcceptedAt     *time.Time `json:"accepted_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	CanAccept      bool       `json:"can_accept"`
	CanDecline     bool       `json:"can_decline"`
}

func memoryUpgradeState(rec providercontrol.SupportReplacementRecord) string {
	switch rec.Phase {
	case providercontrol.SupportReplacementPhaseAuthorized:
		return memoryUpgradeOffered
	case providercontrol.SupportReplacementPhaseAccepted,
		providercontrol.SupportReplacementPhaseCompleted:
		return rec.Phase
	case providercontrol.SupportReplacementPhaseRolledBack:
		return "rolled_back"
	case providercontrol.SupportReplacementPhaseCancelled:
		if rec.ClosedReason == "" {
			return providercontrol.SupportReplacementClosedWithdrawn
		}
		return rec.ClosedReason
	case providercontrol.SupportReplacementPhaseFencedConflict:
		return "needs_support"
	default:
		return "in_progress"
	}
}

func memoryUpgradeReason(category string) string {
	switch category {
	case providercontrol.SupportReplacementReasonOutOfMemory:
		return "Your server ran out of memory."
	case providercontrol.SupportReplacementReasonMemoryPressure:
		return "Your server is slow because its memory is nearly full."
	case providercontrol.SupportReplacementReasonTooSmallForApps:
		return "Your server is too small for what runs on it."
	default:
		return "Support found that your server needs more memory."
	}
}

func (h memoryUpgradeHandlers) view(ctx context.Context, rec providercontrol.SupportReplacementRecord) memoryUpgradeView {
	v := memoryUpgradeView{
		ReplacementID: rec.ReplacementID, State: memoryUpgradeState(rec),
		ReasonCode: rec.ReasonCategory, Reason: memoryUpgradeReason(rec.ReasonCategory),
		FromMemoryGB: providercontrol.SupportReplacementFromMemoryGB, ToMemoryGB: providercontrol.SupportReplacementToMemoryGB,
		FreeOfCharge: true, ConsentVersion: rec.ConsentVersion,
		OfferedAt: rec.AuthorizedAt, ExpiresAt: rec.AuthorizedAt.Add(providercontrol.SupportReplacementOfferValidity),
		AcceptedAt: rec.CustomerAcceptedAt,
	}
	if rec.Phase == providercontrol.SupportReplacementPhaseCompleted {
		v.FinishedAt = rec.SettledAt
	}
	if v.State == memoryUpgradeOffered {
		v.ConsentVersion, v.ConsentText = providercontrol.SupportReplacementConsentVersion, providercontrol.SupportReplacementConsentText
		v.CanAccept = h.open(ctx, rec.OwnerSubjectID)
	}
	v.CanDecline = v.State == memoryUpgradeOffered || v.State == providercontrol.SupportReplacementPhaseAccepted
	return v
}

func (h memoryUpgradeHandlers) open(ctx context.Context, ownerID string) bool {
	if h.flags == nil {
		return false
	}
	enabled, err := h.flags.IsEnabled(ctx, features.MemoryUpgrade, ownerID)
	return err == nil && enabled
}

// offer is the latest offer of the caller's own homelab.
func (h memoryUpgradeHandlers) offer(e *httpx.Event) (providercontrol.SupportReplacementRecord, error) {
	e.Response.Header().Set("Cache-Control", "no-store")
	stack, err := h.crud.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return providercontrol.SupportReplacementRecord{}, err
	}
	var rec *providercontrol.SupportReplacementRecord
	if h.upgrades != nil {
		rec, err = h.upgrades.GetSupportReplacementByStack(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID, stack.ID)
		if err != nil {
			return providercontrol.SupportReplacementRecord{}, memoryUpgradeFailure(e, stack.ID, err)
		}
	}
	if rec == nil {
		return providercontrol.SupportReplacementRecord{}, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "There is no memory upgrade for this homelab",
			map[string]any{detailsKeyReasonCode: memoryUpgradeNotFound, "retryable": false})
	}
	return *rec, nil
}

func (h memoryUpgradeHandlers) read(e *httpx.Event) error {
	rec, err := h.offer(e)
	if err != nil {
		return err
	}
	return httpx.Success(e, http.StatusOK, h.view(e.Request.Context(), rec))
}

type memoryUpgradeAnswer struct {
	ReplacementID  string `json:"replacement_id"`
	ConsentVersion string `json:"consent_version,omitempty"`
	Confirmed      bool   `json:"confirmed"`
}

// answer admits only the owner in person, for the offer they were shown.
func (h memoryUpgradeHandlers) answer(e *httpx.Event) (providercontrol.SupportReplacementRecord, memoryUpgradeAnswer, error) {
	var request memoryUpgradeAnswer
	rec, err := h.offer(e)
	if err != nil {
		return rec, request, err
	}
	if !OwnerInPerson(e, h.crud.deploymentMode) {
		return rec, request, httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner can answer this, signed in personally",
			map[string]any{detailsKeyReasonCode: memoryUpgradePersonOnly, "retryable": false})
	}
	if decodeErr := decodeStrictJSONBody(e.Request.Body, &request); decodeErr != nil || !request.Confirmed || strings.TrimSpace(request.ReplacementID) != rec.ReplacementID {
		return rec, request, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Confirm the offer you were shown",
			map[string]any{detailsKeyReasonCode: "memory_upgrade_confirmation_required", "retryable": false})
	}
	return rec, request, nil
}

func (h memoryUpgradeHandlers) accept(e *httpx.Event) error {
	rec, request, err := h.answer(e)
	if err != nil {
		return err
	}
	if !h.open(e.Request.Context(), rec.OwnerSubjectID) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Memory upgrades are not open yet",
			map[string]any{detailsKeyReasonCode: memoryUpgradeNotOpen, "retryable": false})
	}
	accepted, err := h.upgrades.AcceptSupportReplacement(e.Request.Context(), providercontrol.AcceptSupportReplacementRequest{
		TenantID: rec.TenantID, ReplacementID: rec.ReplacementID,
		OwnerSubjectID: rec.OwnerSubjectID, AcceptedBy: rec.OwnerSubjectID,
		ConsentVersion: request.ConsentVersion,
	})
	if err != nil {
		return memoryUpgradeFailure(e, rec.StackID, err)
	}
	return httpx.Success(e, http.StatusOK, h.view(e.Request.Context(), accepted))
}

func (h memoryUpgradeHandlers) decline(e *httpx.Event) error {
	rec, _, err := h.answer(e)
	if err != nil {
		return err
	}
	closed, err := h.upgrades.CloseSupportReplacement(e.Request.Context(), rec.TenantID, rec.ReplacementID,
		rec.OwnerSubjectID, providercontrol.SupportReplacementClosedDeclined)
	if err != nil {
		return memoryUpgradeFailure(e, rec.StackID, err)
	}
	return httpx.Success(e, http.StatusOK, h.view(e.Request.Context(), closed))
}

func memoryUpgradeFailure(e *httpx.Event, stackID string, err error) error {
	var refusal *providercontrol.SupportReplacementRefusal
	code := providercontrol.SupportReplacementRefusalNotOffered
	switch {
	case errors.As(err, &refusal):
		code = refusal.Code
	case errors.Is(err, providercontrol.ErrNativeAdmissionConflict):
	default:
		logger.Get().Warn("memory_upgrade_unavailable", "stack_id", stackID, "error", err)
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The memory upgrade cannot be read right now",
			map[string]any{detailsKeyReasonCode: "memory_upgrade_unavailable", "retryable": true})
	}
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "This memory upgrade cannot be answered that way now",
		map[string]any{detailsKeyReasonCode: code, "retryable": false})
}
