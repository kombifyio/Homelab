package routes

import (
	"errors"
	"net/http"

	"github.com/kombifyio/homelab/internal/homeassistant"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// Check the personal sign-in for the resolved tenant before looking up any
// binding. A different tenant must not even learn which bindings exist.
func (c HomeAssistantOperationRoutes) personalCopyTarget(e *httpx.Event) (*homeassistant.OwnerBinding, *homeassistant.HostedCopyBinding, error) {
	tenant, owner, err := recoveryScope(e)
	if err != nil {
		return nil, nil, err
	}
	if err := requireHouseholdOwnerFor(e, tenant, owner); err != nil {
		return nil, nil, err
	}
	stack, err := namedStack(e)
	if err != nil {
		return nil, nil, err
	}
	ref := e.Request.PathValue("binding")
	selected, err := c.fileBinding(tenant, owner, ref, stack)
	if err != nil {
		return nil, nil, err
	}
	if selected != nil {
		if selected.Instance.Recovery == nil {
			return nil, nil, httpx.NewAPIError(http.StatusNotFound, ksapi.ErrCodeNotFound, "No separate backup grant exists for this binding", nil)
		}
		return selected, nil, nil
	}
	if c.HostedCopies == nil || ref == "" {
		return nil, nil, httpx.NewAPIError(http.StatusNotFound, ksapi.ErrCodeNotFound, "No separate backup grant exists for this binding", nil)
	}
	hosted, err := c.HostedCopies.Resolve(e.Request.Context(), tenant, owner, ref, stack)
	switch {
	case err == nil:
		return nil, hosted, nil
	case errors.Is(err, homeassistant.ErrCopyBindingNotFound):
		return nil, nil, httpx.NewAPIError(http.StatusNotFound, ksapi.ErrCodeNotFound, "No separate backup grant exists for this binding", nil)
	case errors.Is(err, homeassistant.ErrAmbiguousCopyBinding):
		return nil, nil, httpx.NewAPIError(http.StatusConflict, "ambiguous_binding", "Instance binding is ambiguous", nil)
	case errors.Is(err, homeassistant.ErrUnauthorized):
		return nil, nil, refusedOwner(e, err)
	default:
		httpx.RecordDependencyFailure(e, "home_assistant_hosted_copies", err)
		return nil, nil, httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The copies could not be read", nil)
	}
}

// ownCopies lists what downloadCopy can be asked for, under the same conditions.
func (c HomeAssistantOperationRoutes) ownCopies(e *httpx.Event) error {
	selected, hosted, err := c.personalCopyTarget(e)
	if err != nil {
		return err
	}
	var owner homeassistant.CopyOwner
	if selected != nil {
		if owner, err = c.Enrollments.CopyOwner(e.Request.Context(), selected); err != nil {
			return refusedOwner(e, err)
		}
	}
	query := e.Request.URL.Query()
	if values, present := query["cursor"]; present && (len(values) != 1 || values[0] == "" || len(values[0]) > 165) {
		return httpx.BadRequest(e, "Supply one copy cursor or omit it", nil)
	}
	var copies homeassistant.OwnCopies
	if selected != nil {
		copies, err = selected.Instance.OwnCopies(e.Request.Context(), owner, c.CopyReads, query.Get("cursor"))
	} else {
		copies, err = hosted.OwnCopies(e.Request.Context(), c.CopyReads, query.Get("cursor"))
	}
	if errors.Is(err, homeassistant.ErrCopyPageChanged) {
		return httpx.NewAPIError(http.StatusConflict, "copy_page_changed", "Read the current list of copies again", nil)
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "home_assistant_own_copies", err)
		return httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The copies could not be read", nil)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, copies)
}

// downloadCopy gives the owner a link to one encrypted copy in the store kombify
// keeps for the stack. The bytes go straight from the store to the person. It
// stays available after a withdrawal, a disconnection or the end of the source:
// those end what kombify may do, not the person's access to their own copy. After
// the end of the homelab its last owner gets it while the store is still kept.
func (c HomeAssistantOperationRoutes) downloadCopy(e *httpx.Event) error {
	selected, hosted, err := c.personalCopyTarget(e)
	if err != nil {
		return err
	}
	var owner homeassistant.CopyOwner
	if selected != nil {
		owner, err = c.Enrollments.CopyOwner(e.Request.Context(), selected)
		if err != nil {
			return refusedOwner(e, err)
		}
	}
	var req struct {
		BackupOperationID string `json:"backup_operation_id"`
	}
	if !decodeOneDocument(e, &req) || req.BackupOperationID == "" || len(req.BackupOperationID) > 128 {
		return httpx.BadRequest(e, "The operation ID of the completed backup is required", nil)
	}
	// Allow the provider its full read budget, including cleanup on failure.
	// This only extends the HTTP response, never the download grant.
	_ = httpx.ExtendWriteDeadline(e.Response, backupstore.RetainedReadResponseBudget)
	var link homeassistant.CopyDownload
	if selected != nil {
		link, err = selected.Instance.CopyDownload(e.Request.Context(), req.BackupOperationID, owner, c.CopyReads)
	} else {
		link, err = hosted.CopyDownload(e.Request.Context(), req.BackupOperationID, c.CopyReads)
	}
	conflict := func(code ksapi.ErrorCode, message string) error {
		return httpx.NewAPIError(http.StatusConflict, code, message, nil)
	}
	switch {
	case err == nil:
		e.Response.Header().Set("Cache-Control", "private, no-store")
		return httpx.Success(e, http.StatusOK, link)
	case errors.Is(err, homeassistant.ErrCopyNotComplete):
		return conflict("backup_not_complete", "No completed copy exists under this operation ID")
	case errors.Is(err, homeassistant.ErrCopyInOwnStore):
		return conflict("backup_store_assigned", "This copy is in the store you assigned; fetch it there with your own access")
	case errors.Is(err, homeassistant.ErrArchiveStoreChanged):
		return conflict("backup_store_changed", "This copy is in another backup store than the current one")
	case errors.Is(err, homeassistant.ErrNoArchiveStore):
		return conflict("backup_store_missing", "The store kombify kept for this homelab is not available")
	case errors.Is(err, homeassistant.ErrCopyAccessBusy):
		return conflict("backup_access_open", "Another access to these copies is open or was just made; try again in a few minutes")
	case errors.Is(err, homeassistant.ErrCopyMissing):
		return conflict("backup_copy_missing", "The store does not hold this copy as it was recorded")
	}
	httpx.RecordDependencyFailure(e, "home_assistant_copy_download", err)
	return httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The copy could not be looked up; nothing changed", nil)
}
