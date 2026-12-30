package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
)

type HomeAssistantOperationRoutes struct {
	Enrollments     *homeassistant.EnrollmentStore
	HostedCopies    *homeassistant.HostedCopyReader
	Bindings        []homeassistant.OwnerBinding
	Recovery        map[string]*homeassistant.MigrationBinding
	RecoveryTenants map[string]string
	// CopyReads makes read-only access to a store that is only kept; nil without a
	// provider, and then only the store in use can be read.
	CopyReads backupstore.ReadAccessProvider
}

func RegisterHomeAssistantOperationRoutes(r *httpx.Router, c HomeAssistantOperationRoutes) {
	r.POST("/api/v1/home-assistant/instances/{binding}/backup", c.execute("backup"))
	r.GET("/api/v1/home-assistant/instances/{binding}/backup/copies", c.ownCopies)
	r.POST("/api/v1/home-assistant/instances/{binding}/backup/download", c.downloadCopy)
	r.POST("/api/v1/home-assistant/instances/{binding}/restore", c.execute("restore"))
	r.POST("/api/v1/home-assistant/instances/{binding}/update", c.execute("update"))
	r.GET("/api/v1/home-assistant/instances/{binding}/backup-approval", c.readBackupApproval)
	r.POST("/api/v1/home-assistant/instances/{binding}/backup-approval", c.approveBackup)
	r.POST("/api/v1/home-assistant/instances/{binding}/backup-approval/withdraw", c.withdrawBackup)
}

// fileBinding selects the person's one entry of the operator file, nil without.
// An owner can keep copies under the same name in different homelabs.
// Managed names must stay unique across the tenant. New records include the
// homelab, but earlier operations and baseline settings shared the name.
func (c HomeAssistantOperationRoutes) fileBinding(tenant, owner, ref, stack string) (*homeassistant.OwnerBinding, error) {
	var selected *homeassistant.OwnerBinding
	named, managed := 0, 0
	for i := range c.Bindings {
		b := &c.Bindings[i]
		if b.TenantID != tenant || b.Instance == nil || b.Instance.BindingRef != ref {
			continue
		}
		if b.Instance.ManagementScope == "managed" {
			managed++
		}
		if b.OwnerID != owner {
			continue
		}
		if stack == "" || b.StackID == stack {
			named++
			selected = b
		}
	}
	if named > 1 || selected != nil && selected.Instance.ManagementScope == "managed" && managed > 1 {
		return nil, httpx.NewAPIError(409, "ambiguous_binding", "Instance binding is ambiguous", nil)
	}
	return selected, nil
}

// A broken selector must never turn into a request for the default entry.
func namedStack(e *httpx.Event) (string, error) {
	query, err := url.ParseQuery(e.Request.URL.RawQuery)
	ids, given := query["stack_id"]
	if err != nil || given && (len(ids) != 1 || strings.TrimSpace(ids[0]) == "") {
		return "", httpx.NewAPIError(http.StatusBadRequest, "invalid_stack_id", "Supply one homelab ID or omit it", nil)
	}
	return query.Get("stack_id"), nil
}

func refusedConnection(err error) error {
	if errors.Is(err, homeassistant.ErrDetached) {
		return httpx.NewAPIError(409, "connection_detached", "This Home Assistant is disconnected here; its owner can reconnect it", nil)
	}
	if errors.Is(err, homeassistant.ErrUnauthorized) {
		return httpx.NewAPIError(http.StatusForbidden, "forbidden", "This Home Assistant connection is not authorized", nil)
	}
	if errors.Is(err, homeassistant.ErrInstallationChanged) {
		return httpx.NewAPIError(http.StatusConflict, "instance_changed", "Another Home Assistant answers at this address than the one in the current active inventory; nothing was started", map[string]any{"reason_code": homeAssistantInstanceChanged})
	}
	if errors.Is(err, homeassistant.ErrInstallationUnproven) {
		return httpx.NewAPIError(http.StatusConflict, "identity_unproven", "The active Home Assistant installation could not be proven at this address; nothing was started", map[string]any{"reason_code": homeAssistantIdentityUnproven})
	}
	return httpx.NewAPIError(503, "unavailable", "The connection state could not be read", nil)
}

func (c HomeAssistantOperationRoutes) execute(action string) httpx.HandlerFunc {
	return func(e *httpx.Event) error {
		owner, err := requireAuth(e)
		if err != nil {
			return err
		}
		tenant, err := requireRegistryRouteTenant(e, owner, "homelab.home_assistant."+action)
		if err != nil {
			return err
		}
		stack, err := namedStack(e)
		if err != nil {
			return err
		}
		selected, err := c.fileBinding(tenant, owner, e.Request.PathValue("binding"), stack)
		if err != nil {
			return err
		}
		if selected != nil {
			if err = c.Enrollments.ConfirmOwner(e.Request.Context(), selected); err != nil {
				return refusedOwner(e, err)
			}
			if err = c.Enrollments.Admit(e.Request.Context(), selected); err != nil {
				return refusedConnection(err)
			}
		} else if c.Enrollments != nil {
			selected, err = c.Enrollments.Owned(e.Request.Context(), tenant, owner, e.Request.PathValue("binding"), stack)
			if err != nil {
				if errors.Is(err, homeassistant.ErrInstallationChanged) || errors.Is(err, homeassistant.ErrInstallationUnproven) {
					return refusedConnection(err)
				}
				return httpx.NewAPIError(404, "not_found", "Instance binding unavailable", nil)
			}
			defer selected.Instance.Core.Close()
			if selected.Instance.Supervisor != nil {
				defer selected.Instance.Supervisor.Close()
			}
		}
		if selected == nil {
			return httpx.NewAPIError(404, "not_found", "Instance binding unavailable", nil)
		}
		var req struct {
			OperationID       string                              `json:"operation_id"`
			BackupOperationID string                              `json:"backup_operation_id"`
			Version           string                              `json:"version"`
			Target            string                              `json:"target,omitempty"`
			TargetBindingRef  string                              `json:"target_binding_ref,omitempty"`
			ExpectedEffect    *homeassistant.ExpectedEffectConfig `json:"expected_effect,omitempty"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 8192))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			return httpx.BadRequest(e, "Invalid lifecycle request", nil)
		}
		var trailing any
		if !errors.Is(decoder.Decode(&trailing), io.EOF) || req.OperationID == "" || len(req.OperationID) > 128 || len(req.BackupOperationID) > 128 || len(req.TargetBindingRef) > 128 {
			return httpx.BadRequest(e, "Bounded stable operation identity required", nil)
		}
		if req.ExpectedEffect != nil && action != "update" {
			return httpx.BadRequest(e, "Invalid lifecycle request", nil)
		}
		var result map[string]any
		switch action {
		case "backup":
			result, err = selected.Instance.Backup(e.Request.Context(), req.OperationID)
		case "update":
			if refusal := tenantguard.RequireChangePlan(e.Request.Context(), tenant, owner); refusal != nil {
				return refusal
			}
			if err = c.refuseLocked(e.Request.Context(), tenant, selected, "", ""); err != nil {
				return err
			}
			var effectBinding homeassistant.ExpectedEffectBinding
			if req.ExpectedEffect != nil {
				if err = requireHouseholdOwnerFor(e, tenant, owner); err != nil {
					return err
				}
				want, wantErr := req.ExpectedEffect.ExpectedEffect()
				if wantErr != nil {
					return httpx.BadRequest(e, "Invalid expected effect", nil)
				}
				effectBinding = homeassistant.ExpectedEffectBinding{
					Effect: want,
					Source: homeassistant.ExpectedEffectSourceOwnerRequest,
				}
			} else if selected.Instance.ExpectedEffect != nil {
				effectBinding = homeassistant.ExpectedEffectBinding{
					Effect: selected.Instance.ExpectedEffect,
					Source: homeassistant.ExpectedEffectSourceBinding,
				}
			} else if want := c.serviceExpectedEffect(e.Request.Context(), tenant, owner, selected); want != nil {
				expected := want
				effectBinding = homeassistant.ExpectedEffectBinding{
					Effect: expected,
					Source: homeassistant.ExpectedEffectSourceService,
					Reverify: func(checkCtx context.Context) bool {
						return sameExpectedEffect(expected, c.serviceExpectedEffect(checkCtx, tenant, owner, selected))
					},
				}
			}
			result, err = selected.Instance.UpdateTargetWithBinding(e.Request.Context(), req.OperationID, req.Target, req.Version, req.BackupOperationID, effectBinding)
		case "restore":
			// An existing Container has its own target grant, never a move binding.
			if selected.Instance.Recovery != nil {
				var container string
				if target := selected.Instance.Recovery.Target; target != nil {
					container = target.ContainerID
				}
				if err = c.refuseLocked(e.Request.Context(), tenant, selected, "", container); err != nil {
					return err
				}
				result, err = selected.Instance.RestoreContainer(e.Request.Context(), req.OperationID, req.BackupOperationID, req.TargetBindingRef)
				break
			}
			recovery := c.Recovery[selected.RecoveryBindingRef]
			if recovery == nil || recovery.OwnerID != owner || c.RecoveryTenants[selected.RecoveryBindingRef] != tenant {
				return httpx.NewAPIError(403, "recovery_not_authorized", "An owned isolated recovery binding is required", nil)
			}
			var endpoint string
			if recovery.TargetCore != nil {
				endpoint = recovery.TargetCore.Endpoint()
			}
			if err = c.refuseLocked(e.Request.Context(), tenant, selected, endpoint, ""); err != nil {
				return err
			}
			result, err = selected.Instance.Restore(e.Request.Context(), req.OperationID, req.BackupOperationID, recovery)
		}
		if errors.Is(err, homeassistant.ErrUnauthorized) {
			return httpx.Forbidden(e, "Lifecycle operation is not granted for this instance")
		}
		if refusal := refusedBackup(err); refusal != nil {
			return refusal
		}
		if errors.Is(err, homeassistant.ErrArchiveStoreChanged) {
			return httpx.NewAPIError(409, "backup_store_changed", "This operation began with another backup store; nothing new was started", nil)
		}
		if errors.Is(err, homeassistant.ErrOperationIDUsed) {
			return httpx.NewAPIError(409, "operation_id_used", "This operation ID was used before operations were recorded per homelab; nothing was started. Use a new operation ID and a new backup", nil)
		}
		if errors.Is(err, homeassistant.ErrOutcomeUncertain) {
			return httpx.NewAPIError(409, "outcome_uncertain", "Another update or restore has this instance and may still be running; nothing was started. Repeat that operation to see its state", nil)
		}
		if errors.Is(err, homeassistant.ErrInstallationChanged) || errors.Is(err, homeassistant.ErrInstallationUnproven) {
			return refusedConnection(err)
		}
		if errors.Is(err, homeassistant.ErrExpectedEffectUnknown) {
			return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Home Assistant no longer shows this automation or device; read it again", map[string]any{inventoryReasonCodeField: reasonExpectedEffectUnknown})
		}
		var verificationErr *homeassistant.PostUpdateVerificationError
		if errors.As(err, &verificationErr) {
			details := map[string]any{
				"target":                   verificationErr.Target,
				"version":                  verificationErr.Version,
				"observed_version":         verificationErr.ObservedVersion,
				"recovery_status":          verificationErr.RecoveryStatus,
				"device_effect_verified":   verificationErr.DeviceEffectVerified,
				"recovery_verified":        verificationErr.RecoveryVerified,
				"reason_code":              verificationErr.Check.ReasonCode,
				"post_update_verification": verificationErr.Check,
			}
			if verificationErr.FromVersion != "" {
				details["from_version"] = verificationErr.FromVersion
			}
			return httpx.NewAPIError(http.StatusConflict, "post_update_verification_failed", verificationErr.Error(), details)
		}
		var refusal *homeassistant.RestoreRefusal
		if errors.As(err, &refusal) {
			return httpx.NewAPIError(409, "restore_refused", "The restore did not start or is not proven", map[string]any{"reasons": refusal.Reasons})
		}
		if err != nil {
			return httpx.NewAPIError(409, "operation_not_advanced", "Native operation did not advance; retain the operation ID for reconciliation", nil)
		}
		status := http.StatusOK
		if result["pending"] == true {
			status = http.StatusAccepted
		}
		return httpx.Success(e, status, result)
	}
}

// serviceExpectedEffect resolves the owner-confirmed expected effect stored on
// the exact Home Assistant service row matching selected. Every established
// anchor on selected (canonical service ID, worker, container ID, endpoint,
// and live installation identity) must match unambiguously with zero
// contradictions; any missing, ambiguous, or conflicting evidence falls back
// to nil (no proof).
func (c HomeAssistantOperationRoutes) serviceExpectedEffect(ctx context.Context, tenant, owner string, selected *homeassistant.OwnerBinding) *homeassistant.ExpectedEffect {
	if c.Enrollments == nil || c.Enrollments.DB == nil || selected == nil || selected.Instance == nil {
		return nil
	}
	bindingContainer, bindingServiceID, ok := bindingIdentityAnchors(selected)
	if !ok {
		return nil
	}
	bindingEndpoint := ""
	if selected.Instance.Core != nil {
		bindingEndpoint = strings.TrimSpace(selected.Instance.Core.Endpoint())
	}
	if bindingContainer == "" && bindingServiceID == "" && bindingEndpoint == "" {
		return nil
	}
	store := controlplane.NewPostgresStore(c.Enrollments.DB)
	rows, err := store.ListServiceRuntimes(ctx, tenant, selected.StackID, "")
	if err != nil {
		return nil
	}
	servers, err := store.ListServerRuntimesByTenant(ctx, tenant, selected.StackID)
	if err != nil {
		return nil
	}
	activeServers := map[string]controlplane.ServerRuntime{}
	for i := range servers {
		if controlplane.ServerHiddenFromCurrentInventory(servers[i]) {
			continue
		}
		if strings.TrimSpace(servers[i].OwnerSubjectID) != strings.TrimSpace(owner) {
			continue
		}
		activeServers[servers[i].ID] = servers[i]
		if servers[i].NodeID != "" {
			activeServers[servers[i].NodeID] = servers[i]
		}
	}
	bindingWorker := strings.TrimSpace(selected.RuntimeAgentID)
	var matched *controlplane.ServiceRuntime
	for i := range rows {
		row := &rows[i]
		if !isActiveHomeAssistantService(*row) {
			continue
		}
		if !serviceMatchesBindingWorker(*row, activeServers, bindingWorker) {
			continue
		}
		if !serviceMatchesBindingIdentity(*row, bindingContainer, bindingServiceID, bindingEndpoint) {
			continue
		}
		if matched != nil {
			return nil
		}
		matched = row
	}
	if matched == nil {
		return nil
	}
	effect := jobs.ServiceExpectedEffect(matched, tenant, owner)
	if effect == nil {
		return nil
	}
	rowContainer := strings.TrimSpace(jobs.ApplicationContainerIdentity(matched))
	effectContainer := strings.TrimSpace(effect.ContainerID)
	if bindingContainer != "" && (effectContainer == "" || effectContainer != bindingContainer) {
		return nil
	}
	if rowContainer != "" && effectContainer != "" && rowContainer != effectContainer {
		return nil
	}
	consent := jobs.ServiceApplicationConsent(matched)
	if consent == nil {
		return nil
	}
	wantInst := strings.TrimSpace(consent.InstallationIdentity)
	if wantInst == "" {
		return nil
	}
	if linkedInst := strings.TrimSpace(stringFromAnyMap(matched.Metadata, "home_assistant_installation")); linkedInst != "" && linkedInst != wantInst {
		return nil
	}
	if selected.Instance.Core == nil {
		return nil
	}
	liveInst, idErr := selected.Instance.Core.InstallationID(ctx)
	if idErr != nil || liveInst == "" || liveInst != wantInst {
		return nil
	}
	want := &homeassistant.ExpectedEffect{
		TriggerEntityID:    effect.Target.Trigger.EntityID,
		AutomationEntityID: effect.Target.Automation.EntityID,
		DeviceEntityID:     effect.Target.Device.EntityID,
		State:              effect.Target.State,
	}
	if effect.Target.Value != nil {
		want.Attributes = map[string]any{effect.Target.Value.Kind: effect.Target.Value.Amount}
	}
	return want
}

func isActiveHomeAssistantService(row controlplane.ServiceRuntime) bool {
	observed := strings.ToLower(strings.TrimSpace(row.ObservedState))
	if observed == "absent" || observed == "removed" || stringFromAnyMap(row.Access, "reason_code") == "discovery_service_absent" {
		return false
	}
	if invObserved, ok := row.Metadata["inventory_observed"].(bool); ok && !invObserved {
		return false
	}
	return isHomeAssistantRow(row)
}

func serviceMatchesBindingWorker(row controlplane.ServiceRuntime, activeServers map[string]controlplane.ServerRuntime, bindingWorker string) bool {
	serverID := strings.TrimSpace(row.ServerID)
	rowAgent := strings.TrimSpace(stringFromAnyMap(row.Metadata, "runtime_agent_id"))
	if bindingWorker != "" {
		if serverID == "" {
			return false
		}
		srv, active := activeServers[serverID]
		if !active {
			return false
		}
		srvWorker := strings.TrimSpace(srv.WorkerID)
		if srvWorker == "" || srvWorker != bindingWorker {
			return false
		}
		if rowAgent != "" && rowAgent != bindingWorker {
			return false
		}
		return true
	}
	if serverID == "" {
		return true
	}
	_, active := activeServers[serverID]
	return active
}

func bindingIdentityAnchors(selected *homeassistant.OwnerBinding) (containerID, serviceID string, ok bool) {
	var recContainer string
	if selected.Instance != nil && selected.Instance.Recovery != nil {
		if cid := strings.TrimSpace(selected.Instance.Recovery.ContainerID); cid != "" {
			if !isCanonicalContainerHex(cid) {
				return "", "", false
			}
			recContainer = cid
		}
	}
	ref := strings.TrimSpace(selected.Target.InstanceRef)
	var refContainer string
	switch {
	case isCanonicalContainerHex(ref):
		refContainer = ref
	case isCanonicalServiceID(ref):
		serviceID = ref
	}
	if recContainer != "" && refContainer != "" && recContainer != refContainer {
		return "", "", false
	}
	if recContainer != "" {
		containerID = recContainer
	} else {
		containerID = refContainer
	}
	return containerID, serviceID, true
}

func serviceMatchesBindingIdentity(row controlplane.ServiceRuntime, bindingContainer, bindingServiceID, bindingEndpoint string) bool {
	rowID := strings.TrimSpace(row.ID)
	rowContainer := strings.TrimSpace(jobs.ApplicationContainerIdentity(&row))
	rowAddress := strings.TrimSpace(stringFromAnyMap(row.Access, "url"))
	if bindingServiceID != "" && rowID != bindingServiceID {
		return false
	}
	if bindingContainer != "" && (rowContainer == "" || rowContainer != bindingContainer) {
		return false
	}
	if bindingEndpoint != "" && rowAddress != "" && !homeassistant.SameEndpoint(rowAddress, bindingEndpoint) {
		return false
	}
	if bindingContainer != "" || bindingServiceID != "" {
		return true
	}
	return bindingEndpoint != "" && rowAddress != "" && homeassistant.SameEndpoint(rowAddress, bindingEndpoint)
}

func isCanonicalServiceID(raw string) bool {
	return len(raw) == len("service_")+24 && strings.HasPrefix(raw, "service_") && isLowerHex(raw[len("service_"):])
}

func isCanonicalContainerHex(raw string) bool {
	return len(raw) == 64 && isLowerHex(raw)
}

func isLowerHex(raw string) bool {
	if len(raw) == 0 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func sameExpectedEffect(a, b *homeassistant.ExpectedEffect) bool {
	if a == nil || b == nil {
		return false
	}
	if a.TriggerEntityID != b.TriggerEntityID || a.AutomationEntityID != b.AutomationEntityID ||
		a.DeviceEntityID != b.DeviceEntityID || a.State != b.State || len(a.Attributes) != len(b.Attributes) {
		return false
	}
	for k, v := range a.Attributes {
		if bv, ok := b.Attributes[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
