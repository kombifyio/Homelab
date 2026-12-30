package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/denial"

	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/internal/managedstackkit"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/stackkits/contracts/runtimeexecutor"
)

const (
	stackKitOperationsRequestSchema  = "stackkit.standard-execution-request/v1"
	stackKitOperationsResponseSchema = "stackkit.standard-execution-result/v1"
	stackKitOperationsChannelRef     = "host-channel-cloud-main"
	maxStackKitOperationsPayload     = 16 << 20
)

type WorkerStackKitOperations interface {
	Execute(context.Context, managedstackkit.OperationsRequest) (runtimeexecutor.ExecutionOutcome, error)
}

type workerStackKitOperationsRequest struct {
	SchemaVersion string                           `json:"schemaVersion"`
	ChannelRef    string                           `json:"channelRef"`
	Request       runtimeexecutor.ExecutionRequest `json:"request"`
}

type workerStackKitOperationsResponse struct {
	SchemaVersion string                           `json:"schemaVersion"`
	ChannelRef    string                           `json:"channelRef"`
	Outcome       runtimeexecutor.ExecutionOutcome `json:"outcome"`
}

func (h workerRouteHandlers) executeStackKitOperations(e *httpx.Event) error {
	if h.stackKitOperations == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, "UNAVAILABLE", "Managed StackKits operations are unavailable", nil)
	}
	id := strings.TrimSpace(e.Request.PathValue("id"))
	if id == "" {
		return httpx.BadRequest(e, "runtime agent id is required", nil)
	}
	decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, maxStackKitOperationsPayload))
	decoder.DisallowUnknownFields()
	var envelope workerStackKitOperationsRequest
	if err := decoder.Decode(&envelope); err != nil {
		return httpx.BadRequest(e, "Invalid StackKits operations request", nil)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return httpx.BadRequest(e, "Invalid StackKits operations request", nil)
	}
	if envelope.SchemaVersion != stackKitOperationsRequestSchema || !validStackKitOperationChannel(envelope.ChannelRef, envelope.Request) {
		return httpx.BadRequest(e, "StackKits operations request is not bound to the managed Cloud channel", nil)
	}
	authCtx, authenticated := h.authenticateRuntimeAgent(e, id, workerInventoryRequest{
		RuntimeAgentID: id,
		TenantID:       requestExplicitTenantID(e),
	})
	if !authenticated || !requireKeyBoundWorker(e, authCtx) {
		return nil
	}
	outcome, err := h.stackKitOperations.Execute(e.Request.Context(), managedstackkit.OperationsRequest{
		TenantID: authCtx.TenantID, StackID: authCtx.StackID, RuntimeAgentID: authCtx.RuntimeAgentID, Request: envelope.Request,
	})
	if err != nil {
		return writeStackKitOperationRejection(e, err)
	}
	return e.JSON(http.StatusOK, workerStackKitOperationsResponse{
		SchemaVersion: stackKitOperationsResponseSchema,
		ChannelRef:    envelope.ChannelRef,
		Outcome:       outcome,
	})
}

func writeStackKitOperationRejection(e *httpx.Event, err error) error {
	details := managedstackkit.RejectionDetails(err)
	if errors.Is(err, homeassistant.ErrVersionUnsupported) || details.ReasonCode == homeAssistantVersionUnsupported {
		guidance := denial.UserGuidance{
			Title:     "Home Assistant version is unsupported",
			Body:      homeAssistantVersionUnsupportedMessage,
			NextSteps: []string{"Update Home Assistant Core to a supported release (" + homeassistant.SupportedCoreVersionRange + ") and retry."},
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, guidance.Body, stackKitOperationRejectionDetails(homeAssistantVersionUnsupported, false, guidance))
	}
	if errors.Is(err, homeassistant.ErrObservedAttachmentDisallowed) {
		title := "Connect the local read in Home Assistant"
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, title,
			stackKitOperationRejectionDetails(observedReadDenied, false, stackKitOperationGuidance(title, observedReadMessage)))
	}
	if errors.Is(err, homeassistant.ErrDetached) {
		title := "This Home Assistant connection was disconnected"
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, title,
			stackKitOperationRejectionDetails("home_assistant_connection_detached", false, stackKitOperationGuidance(title, "Ask the household owner to reconnect Home Assistant before trying again.")))
	}
	if errors.Is(err, homeassistant.ErrInstallationChanged) {
		title := "Another Home Assistant answered at this address"
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, title,
			stackKitOperationRejectionDetails(homeAssistantInstanceChanged, false, stackKitOperationGuidance(title, "Refresh the active inventory and verify the enrolled Home Assistant before trying again.")))
	}
	if errors.Is(err, homeassistant.ErrInstallationUnproven) {
		title := "The Home Assistant installation could not be proven"
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, title,
			stackKitOperationRejectionDetails(homeAssistantIdentityUnproven, false, stackKitOperationGuidance(title, "Ensure the active inventory identifies this Home Assistant and the StackKits integration answers its installation ID before trying again.")))
	}
	if managedstackkit.RejectionStatus(err) == http.StatusConflict {
		title := "Managed StackKits operation conflicted with the target state"
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, title, stackKitOperationRejectionDetails(details.ReasonCode, details.Retryable, stackKitOperationGuidance(title, details.UserGuidance)))
	}
	title := "Managed StackKits operation was rejected"
	return httpx.Error(e, http.StatusUnprocessableEntity, "STACKKIT_OPERATION_REJECTED", title, stackKitOperationRejectionDetails(details.ReasonCode, details.Retryable, stackKitOperationGuidance(title, details.UserGuidance)))
}

func stackKitOperationGuidance(title, body string) denial.UserGuidance {
	step := strings.TrimSpace(body)
	if step == "" {
		step = "Review the enrolled runtime and retry with a freshly generated StackKits Inventory."
	}
	return denial.UserGuidance{
		Title:     title,
		Body:      step,
		NextSteps: []string{step},
	}
}

func stackKitOperationRejectionDetails(reasonCode string, retryable bool, guidance denial.UserGuidance) map[string]any {
	reason := strings.TrimSpace(reasonCode)
	if reason == "" {
		reason = "managed_stackkit_operation_rejected"
	}
	return map[string]any{
		"reason_code":   reason,
		"retryable":     retryable,
		"user_guidance": guidance,
	}
}

func validStackKitOperationChannel(channel string, request runtimeexecutor.ExecutionRequest) bool {
	if channel == stackKitOperationsChannelRef {
		return true
	}
	if channel == "" || len(request.RuntimeTargets) != 1 {
		return false
	}
	target := request.RuntimeTargets[0]
	// This recognizes the closed protocol only. The operations dispatcher must
	// still match the authenticated agent and exact locally enrolled target.
	return target.ExecutionChannelRef == channel && target.ProviderRef == "stackkits-home-assistant-appliance" && target.RuntimeKind == "external" && target.RuntimeDelivery == "external-control-plane" && target.RuntimeEngine == "api"
}
