package stacks

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

const reasonCopiesWarningPersonOnly = "copies_warning_owner_person_only"

// destroyStackBodyLimit bounds the optional destroy request body; the id limits
// are the ones the API contract states.
const (
	destroyStackBodyLimit      = 8 << 10
	destroyConfirmMaxServers   = 64
	destroyConfirmMaxServerIDs = 128
)

// destroyStackRequest is the optional body of POST /api/v1/stacks/{id}/destroy.
// Without a body the destroy removes the stack through its nodes.
type destroyStackRequest struct {
	OfflineRemoval *struct {
		ConfirmServerIDs []string `json:"confirm_server_ids"`
		ReleaseAddress   bool     `json:"release_address"`
	} `json:"offline_removal"`
	// ServerDisposition is what the person was told happens to the servers:
	// "kept" or "deleted". Absent, nothing is checked.
	ServerDisposition *string `json:"server_disposition"`
	// CopiesWarningVersion names the versioned Home Assistant copies retention
	// warning the signed-in owner personally acknowledged in Homelab before
	// requesting deletion (D-2026-12-29-03, ADR-041). Absent for callers
	// without personal acknowledgement proof.
	CopiesWarningVersion jsontext.Value `json:"copies_warning_version"`
}

// destroyStackInput is the parsed optional destroy body.
type destroyStackInput struct {
	offlineRemoval       *orchestrator.OfflineRemovalRequest
	serverDisposition    string
	copiesWarningVersion string
}

// readDestroyStackRequest reads the optional destroy body. An absent or empty
// body is a plain destroy; any other body must be exactly one known JSON object.
func readDestroyStackRequest(request *http.Request) (destroyStackInput, error) {
	var input destroyStackInput
	if request == nil || request.Body == nil {
		return input, nil
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, destroyStackBodyLimit+1))
	if err != nil {
		return input, errors.New("destroy request body could not be read")
	}
	if len(raw) > destroyStackBodyLimit {
		return input, errors.New("destroy request body is too large")
	}
	if strings.TrimSpace(string(raw)) == "" {
		return input, nil
	}
	var body destroyStackRequest
	// A repeated or differently cased member must never change which
	// warning the owner acknowledged. The body itself cannot be null.
	if jsontext.Value(raw).Kind() != '{' || jsonv2.Unmarshal(raw, &body, jsonv2.RejectUnknownMembers(true)) != nil {
		return input, errors.New("destroy request must be one JSON object with optional offline_removal, server_disposition, and copies_warning_version")
	}
	if body.ServerDisposition != nil {
		switch *body.ServerDisposition {
		case orchestrator.ServerDispositionKept, orchestrator.ServerDispositionDeleted:
			input.serverDisposition = *body.ServerDisposition
		default:
			return input, errors.New(`server_disposition must be "kept" or "deleted"`)
		}
	}
	if body.CopiesWarningVersion != nil {
		if jsonv2.Unmarshal(body.CopiesWarningVersion, &input.copiesWarningVersion) != nil ||
			!jobs.ValidCopiesWarningVersion(input.copiesWarningVersion) {
			return input, errors.New(`copies_warning_version must be "home-assistant-copies-v1"`)
		}
	}
	if body.OfflineRemoval == nil {
		return input, nil
	}
	if len(body.OfflineRemoval.ConfirmServerIDs) > destroyConfirmMaxServers {
		return input, errors.New("offline_removal.confirm_server_ids names too many servers")
	}
	for _, id := range body.OfflineRemoval.ConfirmServerIDs {
		if len(id) > destroyConfirmMaxServerIDs {
			return input, errors.New("offline_removal.confirm_server_ids holds an id that is too long")
		}
	}
	input.offlineRemoval = &orchestrator.OfflineRemovalRequest{
		ConfirmServerIDs: body.OfflineRemoval.ConfirmServerIDs, ReleaseAddress: body.OfflineRemoval.ReleaseAddress,
	}
	return input, nil
}

// offlineRemovalRefusal answers a destroy that admission refused because of the
// state of the stack's servers. It reports false for any other error.
func offlineRemovalRefusal(e *httpx.Event, err error) (bool, error) {
	var disposition *orchestrator.ServerDispositionRefusal
	if errors.As(err, &disposition) {
		// The person was told the opposite of what the destroy does to the
		// servers: nothing was changed; the page shows the right text and
		// asks again.
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"what this deletion does to the servers differs from what was shown; confirm again",
			map[string]any{"reason_code": orchestrator.ReasonServerDispositionChanged, "retryable": false, "server_disposition": disposition.Actual})
	}
	var modern *orchestrator.ModernTeardownRefusal
	if errors.As(err, &modern) {
		// A Modern Homelab whose Guard is too old for the link steps, whose
		// home server has no approved agent, or whose cloud Apply has no
		// recorded result: nothing was changed.
		details := map[string]any{"reason_code": modern.Code, "retryable": false}
		if len(modern.Servers) > 0 {
			details["servers"] = modern.Servers
		}
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, modern.Message, details)
	}
	var refusal *orchestrator.OfflineRemovalError
	if !errors.As(err, &refusal) {
		return false, nil
	}
	details := map[string]any{"reason_code": refusal.Code, "retryable": false}
	if len(refusal.Servers) > 0 {
		details["servers"] = refusal.Servers
	}
	if refusal.KeepsAddress {
		details["keeps_address"], details["can_release_address"] = true, refusal.CanReleaseAddress
	}
	status, code := http.StatusConflict, ksapi.ErrCodeConflict
	switch refusal.Code {
	case orchestrator.ReasonOfflineRemovalInvalid:
		status, code = http.StatusUnprocessableEntity, ksapi.ErrCodeValidation
	case orchestrator.ReasonOfflineRemovalUnavailable:
		status, code = http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable
		details["retryable"] = true
	}
	return true, httpx.Error(e, status, code, refusal.Message, details)
}

// A personal notice requires the same person and home as the removal.
// Shared demo sessions may remove their own attempts but prove no notice.
func (h crudRouteHandlers) admitDestroyCopiesWarning(e *httpx.Event, stack *controlplane.Stack, version string) (*orchestrator.CopiesWarningAcknowledgement, error) {
	if version == "" {
		return nil, nil
	}
	if !copiesWarningOwnerInPerson(e, h.deploymentMode, stack) {
		return nil, httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"Only the signed-in owner in person can acknowledge the Home Assistant copies warning", map[string]any{
				detailsKeyReasonCode: reasonCopiesWarningPersonOnly,
				detailsKeyRetryable:  false,
				agentGuidanceField:   "Omit copies_warning_version for automated removal, or let the owner confirm the warning in Homelab with their own sign-in.",
			})
	}
	if demoguard.IsDemoSubject(stack.TenantID, stack.OwnerSubjectID) || demoRestrictedStackRequest(e) {
		return nil, nil
	}
	return &orchestrator.CopiesWarningAcknowledgement{
		Version:  version,
		WarnedAt: time.Now().UTC(),
		TenantID: stack.TenantID,
		OwnerID:  stack.OwnerSubjectID,
		StackID:  stack.ID,
	}, nil
}

// copiesWarningOwnerInPerson admits an advance Home Assistant copies warning
// acknowledgement only from the stack owner's own first-party sign-in.
func copiesWarningOwnerInPerson(e *httpx.Event, mode config.DeploymentMode, stack *controlplane.Stack) bool {
	if e == nil || e.Request == nil || stack == nil {
		return false
	}
	stackOwner := strings.TrimSpace(stack.OwnerSubjectID)
	stackTenant := strings.TrimSpace(stack.TenantID)
	if strings.TrimSpace(stack.ID) == "" || stackOwner == "" || stackTenant == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(e.Request.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return false
	}
	ctx := e.Request.Context()
	if operatortenant.IsReserved(stackTenant) {
		return false
	}
	id := identity.FromContext(ctx)
	if id == nil || !id.IsAuthenticated() || strings.TrimSpace(id.UserID) != stackOwner {
		return false
	}
	if idOrg := strings.TrimSpace(id.OrgID); idOrg != "" && idOrg != stackTenant {
		return false
	}
	if e.Auth != nil {
		if strings.TrimSpace(e.Auth.Id) != stackOwner {
			return false
		}
		if authOrg := strings.TrimSpace(e.Auth.GetString("org_id")); authOrg != "" && authOrg != stackTenant {
			return false
		}
	}

	hosted := mode.IsSaaS() || tenantguard.Active() || middleware.IsEdgeAuthenticated(ctx)
	if hosted {
		// In local mode the canonical installation owner uses this prefix.
		if strings.HasPrefix(stackOwner, "breakglass:") || !OwnerInPerson(e, config.ModeSaaS) {
			return false
		}
		envelope := middleware.VerifiedEdgeEnvelopeFromContext(ctx)
		if envelope == nil || strings.TrimSpace(envelope.Header.Get(commonedgeauth.HeaderUserID)) != stackOwner {
			return false
		}
		if envOrg := strings.TrimSpace(envelope.Header.Get(commonedgeauth.HeaderOrgID)); envOrg != "" && envOrg != stackTenant {
			return false
		}
		return strings.TrimSpace(id.OrgID) == stackTenant
	}

	if !mode.IsSelfHosted() || !sessionpolicy.FromSignIn(ctx) || !OwnerInPerson(e, config.ModeSelfHosted) {
		return false
	}
	claims, err := authsession.ClaimsFrom(ctx)
	if err != nil || claims == nil || strings.TrimSpace(claims.Subject) != stackOwner {
		return false
	}
	if claimTenant := strings.TrimSpace(claims.TenantID); claimTenant != "" && claimTenant != stackTenant {
		return false
	}
	return true
}
