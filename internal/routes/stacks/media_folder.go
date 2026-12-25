package stacks

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The media applications of a homelab read from storage.mediaRoot of its
// StackSpec. Choosing a drive changes that one value and applies it through the
// same Advanced change as any other change of a running setup. No file is moved
// or deleted.

type mediaFolderView struct {
	// Folder is the current media folder, empty for the applications' own.
	Folder string   `json:"folder"`
	Apps   []string `json:"apps"`
	// Change is applying, failed or empty.
	Change string `json:"change,omitempty"`
}

type mediaFolderRequest struct {
	// Folder is a media drive's folder, or empty to stop using the drive.
	Folder string `json:"folder"`
	// ReplaceFolder confirms that the apps leave another media folder.
	ReplaceFolder bool `json:"replace_folder,omitempty"`
	OwnerApproved bool `json:"owner_approved"`
}

func mediaApps(spec map[string]any) []string {
	workloads, _ := spec["workloads"].(map[string]any)
	apps := []string{}
	for _, media := range stackkitcommand.MediaWorkloads {
		value, selected := workloads[media.Workload]
		if !selected {
			continue
		}
		application := media.Application
		if entry, ok := value.(map[string]any); ok {
			if entry["enabled"] == false {
				continue
			}
			if alternative, _ := entry["alternative"].(string); alternative != "" {
				application = alternative
			}
		}
		apps = append(apps, application)
	}
	return apps
}

// withMediaFolder copies a StackSpec with the given media folder.
func withMediaFolder(spec map[string]any, folder string) (map[string]any, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var next map[string]any
	if err := json.Unmarshal(raw, &next); err != nil {
		return nil, err
	}
	storage, _ := next["storage"].(map[string]any)
	if storage == nil {
		storage = map[string]any{}
		next["storage"] = storage
	}
	if folder == "" {
		delete(storage, "mediaRoot")
	} else {
		storage["mediaRoot"] = folder
	}
	return next, nil
}

func (h wizardRunHandlers) mediaFolderState(e *httpx.Event, stack *controlplane.Stack) (mediaFolderView, error) {
	spec, _ := stack.Config[stackConfigKeySpecV2].(map[string]any)
	view := mediaFolderView{Folder: jobs.StackMediaFolder(stack.Config), Apps: mediaApps(spec)}
	if h.crud.jobStore == nil {
		return view, errors.New("jobs are unavailable")
	}
	change, err := jobs.MediaFolderChangeState(e.Request.Context(), h.crud.jobStore, stack.TenantID, stack.Config)
	view.Change = change
	return view, err
}

func mediaFolderError(e *httpx.Event, status int, reason, message string) error {
	code := ksapi.ErrCodeUnavailable
	if status == http.StatusConflict {
		code = ksapi.ErrCodeConflict
	}
	return httpx.Error(e, status, code, message, map[string]any{"reason_code": reason})
}

func (h wizardRunHandlers) getMediaFolder(e *httpx.Event) error {
	stack, err := h.crud.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	view, err := h.mediaFolderState(e, stack)
	if err != nil {
		return mediaFolderError(e, http.StatusServiceUnavailable, "media_folder_unavailable", "The media folder cannot be read")
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, view)
}

func (h wizardRunHandlers) changeMediaFolder(e *httpx.Event) error {
	stack, err := h.crud.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	var request mediaFolderRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return httpx.BadRequest(e, "Invalid media folder change")
	}
	if !request.OwnerApproved || (request.Folder != "" && !stackkitcommand.ValidDriveMediaFolder(request.Folder)) {
		return httpx.BadRequest(e, "A media folder change needs the owner's approval and a media drive's folder")
	}
	spec, ok := stack.Config[stackConfigKeySpecV2].(map[string]any)
	if !ok || specv2.RequireCanonicalV2(spec) != nil {
		return mediaFolderError(e, http.StatusConflict, "media_folder_unavailable", "This homelab has no setup that can name a media folder")
	}
	if refusal := tenantguard.ExecutionRefusal(controlplane.RequireNoPendingSettlement(stack.Config)); refusal != nil {
		return refusal
	}
	// A Modern Homelab has a Cloud server besides Home, and its changes run
	// only as one Modern rollout; a media folder change is not one of them.
	if h.crud.orch != nil {
		modern, err := h.crud.orch.IsModernStack(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID, stack.ID)
		if err != nil {
			return mediaFolderError(e, http.StatusServiceUnavailable, "media_folder_unavailable", "The media folder cannot be changed")
		}
		if modern {
			return mediaFolderError(e, http.StatusConflict, "media_folder_several_servers", "This homelab has several servers")
		}
	}
	view, err := h.mediaFolderState(e, stack)
	if err != nil {
		return mediaFolderError(e, http.StatusServiceUnavailable, "media_folder_unavailable", "The media folder cannot be read")
	}
	if view.Change == jobs.MediaFolderApplying {
		return mediaFolderError(e, http.StatusConflict, "media_folder_busy", "The media folder is being changed")
	}
	current := view.Folder
	onDrive := stackkitcommand.ValidDriveMediaFolder(current)
	previous, _ := stack.Config[jobs.MediaFolderPreviousConfigKey].(string)
	target := request.Folder
	switch {
	case target == "" && onDrive:
		target = previous
	case target == "":
		// Nothing to stop; only a failed switch back is applied again.
		target = current
	case current != "" && current != target && !request.ReplaceFolder:
		return mediaFolderError(e, http.StatusConflict, "media_folder_other", "The media apps read from another folder")
	}
	if target == current && view.Change != jobs.MediaFolderFailed {
		return httpx.Success(e, http.StatusOK, view)
	}
	// A drive is plugged into one server; the setup names one folder.
	if nodes, _ := spec["nodes"].([]any); len(nodes) > 1 && stackkitcommand.ValidDriveMediaFolder(target) {
		return mediaFolderError(e, http.StatusConflict, "media_folder_several_servers", "This homelab has several servers")
	}
	// Reading the servers' plans can take longer than an ordinary response.
	_ = httpx.ExtendWriteDeadline(e.Response, wizardRunProjectionWriteBudget)
	candidate, err := withMediaFolder(spec, target)
	if err != nil {
		return mediaFolderError(e, http.StatusServiceUnavailable, "media_folder_unavailable", "The media folder cannot be changed")
	}
	config := cloneConfigurationResult(stack.Config)
	config[stackConfigKeySpecV2] = candidate
	delete(config, jobs.MediaFolderChangeConfigKey)
	switch {
	case !stackkitcommand.ValidDriveMediaFolder(target):
		delete(config, jobs.MediaFolderPreviousConfigKey)
	case !onDrive:
		config[jobs.MediaFolderPreviousConfigKey] = current
	}

	// Without a media app the choice is only remembered; an app installed
	// later reads it from the StackSpec.
	var requests []jobs.StackKitLifecycleRequest
	if len(view.Apps) > 0 {
		// Finishing a change that failed half-way, or taking it back, is part of
		// no plan; pointing the apps at another folder is a new change.
		settlesFailed := view.Change == jobs.MediaFolderFailed && (target == current || request.Folder == "")
		ctx := wikiInstallContext(e, stack.OwnerSubjectID, stack.TenantID)
		if settlesFailed {
			ctx = middleware.WithStepWithoutPlan(ctx)
		} else if refusal := tenantguard.RequireChangePlan(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID); refusal != nil {
			return refusal
		}
		// The failed change itself left the homelab in error.
		ready := stack.Status == stackStatusRunning || (settlesFailed && stack.Status == "error")
		if !ready || h.crud.orch == nil {
			return mediaFolderError(e, http.StatusConflict, "media_folder_busy", "The homelab is not ready for a change")
		}
		if locked, err := h.crud.lockedStackServices(e, stack.TenantID, stack.ID, jobs.StackKitLifecycleAdvancedChangeSet); err != nil {
			return err
		} else if len(locked) > 0 {
			return mediaFolderError(e, http.StatusConflict, "service_locked", "The homelab contains locked services")
		}
		if err := h.crud.refuseDuringServerMaintenance(e, stack.TenantID, stack.ID, ""); err != nil {
			return err
		}
		before := spec
		if target == current {
			// Applying the same folder again still has to reach the server.
			if before, err = withMediaFolder(spec, target+"/retry"); err != nil {
				return mediaFolderError(e, http.StatusServiceUnavailable, "media_folder_unavailable", "The media folder cannot be changed")
			}
		}
		requests, err = h.crud.orch.PrepareWizardExtend(ctx, stack.TenantID, stack.OwnerSubjectID, stack.ID, uuid.NewString(), wizardExtendSpecDigest(candidate), before, candidate)
		if errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
			return managedWikiInstallRefusal(e)
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return refusal
		}
		if err != nil || len(requests) == 0 {
			return mediaFolderError(e, http.StatusServiceUnavailable, "media_folder_dispatch_unavailable", "The change could not be prepared")
		}
		jobIDs := make([]string, 0, len(requests))
		for _, request := range requests {
			jobIDs = append(jobIDs, request.DurableJobID)
		}
		config[jobs.MediaFolderChangeConfigKey] = map[string]any{"job_ids": slices.Clone(jobIDs)}
	}

	proof := controlplane.ManagedWikiCommitProof{}
	if len(requests) > 0 {
		proof.Admission = requests[0].WikiInstallAdmission
	}
	_, err = h.crud.stackStore.CompareAndSwapStackConfig(e.Request.Context(), controlplane.StackConfigCAS{
		TenantID: stack.TenantID, StackID: stack.ID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config, ManagedWikiCommit: proof,
	})
	if errors.Is(err, controlplane.ErrManagedWikiInstallNotAdmitted) {
		return managedWikiInstallRefusal(e)
	}
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	if errors.Is(err, controlplane.ErrConflict) {
		return mediaFolderError(e, http.StatusConflict, "media_folder_busy", "The homelab changed while this was saved")
	}
	if err != nil {
		return mediaFolderError(e, http.StatusServiceUnavailable, "media_folder_unavailable", "The media folder could not be saved")
	}
	for _, request := range requests {
		if _, err := h.crud.orch.EnqueueStackKitLifecycle(e.Request.Context(), request); err != nil {
			if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
				return refusal
			}
			return mediaFolderError(e, http.StatusServiceUnavailable, "media_folder_dispatch_unavailable", "The change was saved but not started")
		}
	}
	response := mediaFolderView{Folder: target, Apps: view.Apps}
	if len(requests) > 0 {
		response.Change = jobs.MediaFolderApplying
	}
	return httpx.Success(e, http.StatusAccepted, response)
}
