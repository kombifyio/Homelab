package routes

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/kombifyio/homelab/internal/homeassistant"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// ManagedHomeAssistants lists every Home Assistant of a tenant that is no longer
// only observed. A row counts by its adoption or by what the catalog recognizes,
// so a doubtful one asks for an approval instead of passing.
func ManagedHomeAssistants(store interface {
	ListServiceRuntimes(ctx context.Context, tenantID, stackID, serverID string) ([]controlplane.ServiceRuntime, error)
}) func(context.Context, string) ([]homeassistant.ManagedInstallation, error) {
	return func(ctx context.Context, tenant string) ([]homeassistant.ManagedInstallation, error) {
		rows, err := store.ListServiceRuntimes(ctx, tenant, "", "")
		if err != nil {
			return nil, err
		}
		var out []homeassistant.ManagedInstallation
		for i := range rows {
			row := &rows[i]
			if row.ManagementState == "observed" {
				continue
			}
			var evidence stackkitcommand.ApplicationEvidence
			adopted := decodeRetained(row.Metadata["application_adoption"], &evidence) == nil && evidence.ProfileRef == stackkitcommand.HomeAssistantAdoptionProfile
			if entry := serviceCatalogEntry(*row); !adopted && (entry == nil || entry.ID != homeAssistantAppID) {
				continue
			}
			adoption, _ := row.Metadata["application_adoption_job_id"].(string)
			if adoption == "" {
				adoption = evidence.PlanDigest
			}
			out = append(out, homeassistant.ManagedInstallation{StackID: row.StackID, ServiceID: row.ID, ContainerID: jobs.ApplicationContainerIdentity(row), AdoptionID: adoption})
		}
		return out, nil
	}
}

// approvalBinding selects the caller's own operator file entry. Only such an
// entry can carry a separate backup grant.
func (c HomeAssistantOperationRoutes) approvalBinding(e *httpx.Event) (*homeassistant.OwnerBinding, error) {
	tenant, owner, err := recoveryScope(e)
	if err != nil {
		return nil, err
	}
	selected, err := c.recoveryBinding(e, tenant, owner)
	if err != nil {
		return nil, err
	}
	if err = c.Enrollments.ConfirmOwner(e.Request.Context(), selected); err != nil {
		return nil, refusedOwner(e, err)
	}
	return selected, nil
}

func recoveryScope(e *httpx.Event) (tenant, owner string, err error) {
	owner, err = requireAuth(e)
	if err != nil {
		return "", "", err
	}
	tenant, err = requireRegistryRouteTenant(e, owner, "homelab.home_assistant.backup")
	return tenant, owner, err
}

// recoveryBinding finds the entry that names the person. The file may be out of
// date, so the caller still asks who owns the homelab.
func (c HomeAssistantOperationRoutes) recoveryBinding(e *httpx.Event, tenant, owner string) (*homeassistant.OwnerBinding, error) {
	stack, err := namedStack(e)
	if err != nil {
		return nil, err
	}
	selected, err := c.fileBinding(tenant, owner, e.Request.PathValue("binding"), stack)
	if err != nil {
		return nil, err
	}
	if selected == nil || selected.Instance.Recovery == nil {
		return nil, httpx.NewAPIError(http.StatusNotFound, ksapi.ErrCodeNotFound, "No separate backup grant exists for this binding", nil)
	}
	return selected, nil
}

func (c HomeAssistantOperationRoutes) readBackupApproval(e *httpx.Event) error {
	selected, err := c.approvalBinding(e)
	if err != nil {
		return err
	}
	state, err := c.Enrollments.BackupApproval(e.Request.Context(), selected, time.Now())
	return answerBackupApproval(e, state, err)
}

func (c HomeAssistantOperationRoutes) approveBackup(e *httpx.Event) error {
	selected, err := c.approvalBinding(e)
	if err != nil {
		return err
	}
	if err = requireHouseholdOwner(e); err != nil {
		return err
	}
	if err = c.Enrollments.Admit(e.Request.Context(), selected); err != nil {
		return refusedConnection(err)
	}
	var req struct {
		Digest    string    `json:"digest"`
		ApproveBy time.Time `json:"approve_by"`
	}
	if !decodeOneDocument(e, &req) || req.Digest == "" || req.ApproveBy.IsZero() {
		return httpx.BadRequest(e, "The digest and the approve_by of the offered approval are required", nil)
	}
	state, err := c.Enrollments.ApproveBackup(e.Request.Context(), selected, req.Digest, req.ApproveBy, time.Now())
	return answerBackupApproval(e, state, err)
}

// withdrawBackup is the person's own decision like the approval. It works
// without the store, the server or the connection.
func (c HomeAssistantOperationRoutes) withdrawBackup(e *httpx.Event) error {
	selected, err := c.approvalBinding(e)
	if err != nil {
		return err
	}
	if err = requireHouseholdOwner(e); err != nil {
		return err
	}
	if err = c.Enrollments.WithdrawBackup(e.Request.Context(), selected); err != nil {
		return answerBackupApproval(e, homeassistant.BackupApprovalState{}, err)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"binding_ref": selected.Instance.BindingRef, "status": "withdrawn"})
}

func answerBackupApproval(e *httpx.Event, state homeassistant.BackupApprovalState, err error) error {
	switch {
	case err == nil:
		return httpx.Success(e, http.StatusOK, state)
	case errors.Is(err, homeassistant.ErrBackupOfferChanged):
		return httpx.NewAPIError(http.StatusConflict, "backup_approval_changed", "What would be approved changed; read it again", nil)
	case errors.Is(err, homeassistant.ErrBackupOfferExpired):
		return httpx.NewAPIError(http.StatusConflict, "backup_approval_expired", "The time to approve this has run out; read it again", nil)
	}
	if refusal := refusedBackup(err); refusal != nil {
		return refusal
	}
	if errors.Is(err, homeassistant.ErrUnauthorized) {
		return httpx.Forbidden(e, "Only the current owner of this homelab decides about its backup")
	}
	return backupApprovalUnavailable(e, err)
}

// refusedOwner answers a former owner like anyone else without this right.
func refusedOwner(e *httpx.Event, err error) error {
	if errors.Is(err, homeassistant.ErrUnauthorized) {
		return httpx.RejectForbidden(e, "Only the current owner of this homelab may use this connection")
	}
	return refusedConnection(err)
}

func backupApprovalUnavailable(e *httpx.Event, err error) error {
	httpx.RecordDependencyFailure(e, "home_assistant_backup_approval", err)
	return httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The backup approval could not be read or stored", nil)
}

// refusedBackup names the refusals of the separate backup grant, nil for any
// other error.
func refusedBackup(err error) error {
	var missing *homeassistant.BackupNotApproved
	switch {
	case errors.As(err, &missing) && missing.Reason == homeassistant.BackupSourceUnclear:
		return httpx.NewAPIError(http.StatusConflict, "backup_approval_required", "It is not certain which Home Assistant this is, or Docker does not confirm its container; nothing new was started", map[string]any{"reason_code": missing.Reason})
	case errors.As(err, &missing):
		return httpx.NewAPIError(http.StatusConflict, "backup_approval_required", "The owner has not approved this backup; nothing new was started", map[string]any{"reason_code": missing.Reason})
	case errors.Is(err, homeassistant.ErrDetached), errors.Is(err, homeassistant.ErrInstallationChanged), errors.Is(err, homeassistant.ErrInstallationUnproven):
		return refusedConnection(err)
	case errors.Is(err, homeassistant.ErrBackupApprovalChanged):
		return httpx.NewAPIError(http.StatusConflict, "backup_approval_changed", "This operation began under another approval; start a new one", nil)
	case errors.Is(err, homeassistant.ErrNoArchiveStore):
		return httpx.NewAPIError(http.StatusConflict, "backup_store_missing", "No backup store is available for this Home Assistant; nothing new was started", nil)
	case errors.Is(err, homeassistant.ErrSourceUnavailable):
		return httpx.NewAPIError(http.StatusConflict, "source_unavailable", "Home Assistant does not answer, so this operation did not advance; repeat it with the same operation ID once it answers", nil)
	}
	return nil
}
