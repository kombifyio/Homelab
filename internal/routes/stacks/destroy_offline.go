package stacks

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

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
}

// destroyStackInput is the parsed optional destroy body.
type destroyStackInput struct {
	offlineRemoval    *orchestrator.OfflineRemovalRequest
	serverDisposition string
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
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		return input, errors.New("destroy request body must be a JSON object with an optional offline_removal and server_disposition")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return input, errors.New("destroy request must contain one JSON object")
	}
	if body.ServerDisposition != nil {
		switch *body.ServerDisposition {
		case orchestrator.ServerDispositionKept, orchestrator.ServerDispositionDeleted:
			input.serverDisposition = *body.ServerDisposition
		default:
			return input, errors.New(`server_disposition must be "kept" or "deleted"`)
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
