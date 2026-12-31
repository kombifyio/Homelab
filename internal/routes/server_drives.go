package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/kombifyio/homelab/internal/readcoalesce"
	"github.com/kombifyio/homelab/internal/storagerisk"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Connected drives of one server. A second backup copy on a drive the owner
// plugged in is part of every homelab's baseline, so these routes ask the owner
// in person only for server ownership: no plan, tier or entitlement is
// consulted (authorizeOwnerServerWithoutPlan).

// Whether the drives of a server can be used at all.
const (
	driveSupportAvailable      = "available"
	driveSupportUpdateRequired = "update_required"
	driveSupportOffline        = "offline"
	// A rented server has no drive its owner could plug in.
	driveSupportNotApplicable = "not_applicable"
)

const (
	driveActionUse     = "use"
	driveActionCopyNow = "copy_now"
	driveActionStop    = "stop"

	// driveStateUnplugged is a drive kept for media that is not connected.
	driveStateUnplugged = "unplugged"
	// driveStateClosed is a drive kept for media that is plugged in again but
	// not opened yet.
	driveStateClosed = "closed"
	// driveMediaInUse refuses to release a drive the media apps still read.
	driveMediaInUse = "media_apps_still_using"
)

// DriveOperationsDispatcher runs one Guard drive command on a node's agent
// (jobs.DriveOperationsDispatcher).
type DriveOperationsDispatcher interface {
	Run(ctx context.Context, target jobs.HostOperationTarget, command *agentpb.StackKitCommand) (json.RawMessage, error)
}

var _ DriveOperationsDispatcher = (*jobs.DriveOperationsDispatcher)(nil)

// ServerDriveRouteConfig wires GET and POST /api/v1/servers/{serverId}/drives.
// While it is nil the routes are absent.
type ServerDriveRouteConfig struct {
	Dispatcher DriveOperationsDispatcher
	// Workers reads the capabilities the server's agent advertised.
	Workers controlplane.WorkerStore
	// Stacks and Jobs tell whether the homelab's media apps still read from a
	// drive that is about to be released.
	Stacks DriveStackReader
	Jobs   jobs.MediaFolderJobs
}

// DriveStackReader reads the homelab a server belongs to.
type DriveStackReader interface {
	GetStack(ctx context.Context, tenantID, stackID string) (*controlplane.Stack, error)
}

type serverDriveView struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	Reason    string `json:"reason_code,omitempty"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	// Use is backup, media or empty.
	Use                   string `json:"use,omitempty"`
	MediaFolder           string `json:"media_folder,omitempty"`
	ParentDisk            string `json:"parent_disk,omitempty"`
	Kind                  string `json:"kind,omitempty"`
	FreeBytes             *int64 `json:"free_bytes,omitempty"`
	ObservedAt            string `json:"observed_at,omitempty"`
	PhysicallyIndependent *bool  `json:"physically_independent,omitempty"`
	ReadOnly              *bool  `json:"read_only,omitempty"`
}

type serverDriveCopyView struct {
	State         string `json:"state"`
	Connected     bool   `json:"connected"`
	DriveName     string `json:"drive_name,omitempty"`
	LastCopyAt    string `json:"last_copy_at,omitempty"`
	LastAttemptAt string `json:"last_attempt_at,omitempty"`
	FreeBytes     int64  `json:"free_bytes,omitempty"`
	// Recoverable is false when the copy cannot be read after a loss of the
	// server because no recovery key exists yet.
	Recoverable *bool  `json:"recoverable,omitempty"`
	FailureCode string `json:"failure_code,omitempty"`
	Running     bool   `json:"running,omitempty"`
}

type serverDrivePhotoView struct {
	App string `json:"app"`
	// State is safe, older, waiting, needs_drive or failed.
	State string `json:"state"`
	// Place is drive or server.
	Place       string `json:"place,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
}

type serverDrivesResponse struct {
	ServerID string               `json:"server_id"`
	Support  string               `json:"support"`
	Drives   []serverDriveView    `json:"drives"`
	Copy     *serverDriveCopyView `json:"copy,omitempty"`
	// Photos is empty on releases that do not report them.
	Photos []serverDrivePhotoView `json:"photos,omitempty"`
	// StorageRisks is what is at risk on these drives, the most urgent first,
	// in the same form as in the backup read (storagerisk.Fact). It is absent
	// when the drives could not be read.
	StorageRisks []storagerisk.Fact `json:"storage_risks,omitzero"`
	// ObservedAt is when the server reported this state; Refreshing tells that
	// it is being asked again, so another read brings a newer one.
	ObservedAt string `json:"observed_at,omitempty"`
	Refreshing bool   `json:"refreshing,omitempty"`
}

// The server runs two commands to report its drives, which took 29 s at the
// median. A page gets the last known state with its age at once while the
// server is asked again; only a server that never reported is waited for. The
// state is held in memory and is never the authority for a change: every
// change asks the server itself first.
const (
	// serverDrivesFreshFor is long enough for the read that collects a refresh.
	serverDrivesFreshFor      = 10 * time.Second
	serverDrivesServeStaleFor = 24 * time.Hour
	serverDrivesReadBudget    = 2 * jobs.DriveReadCommandTimeout
)

type serverDriveState struct {
	list   stackkitcommand.DriveList
	status stackkitcommand.DriveStatus
}

func newServerDriveReads() *readcoalesce.Group[serverDriveState] {
	return readcoalesce.New[serverDriveState](readcoalesce.Options{
		FreshFor: serverDrivesFreshFor, FailedFor: serverDrivesFreshFor,
		ServeStaleFor: serverDrivesServeStaleFor, Budget: serverDrivesReadBudget,
		Retention: serverDrivesFreshFor + serverDrivesServeStaleFor,
	})
}

func serverDriveReadKey(server controlplane.ServerRuntime, ownerID string) string {
	return strings.Join([]string{server.TenantID, ownerID, server.ID, strings.TrimSpace(server.WorkerID)}, "\x00")
}

type serverDriveActionRequest struct {
	Action        string `json:"action"`
	OwnerApproved bool   `json:"owner_approved"`
	DriveID       string `json:"drive_id,omitempty"`
	Purpose       string `json:"purpose,omitempty"`
	// Erase formats an empty drive first. It needs ConfirmName and
	// ConfirmSizeBytes to match the drive the server reports right now.
	Erase            bool   `json:"erase,omitempty"`
	ConfirmName      string `json:"confirm_name,omitempty"`
	ConfirmSizeBytes int64  `json:"confirm_size_bytes,omitempty"`
}

type serverDriveActionResponse struct {
	ServerID    string `json:"server_id"`
	Action      string `json:"action"`
	MediaFolder string `json:"media_folder,omitempty"`
}

func (h serverRuntimeHandlers) driveSupport(ctx context.Context, server controlplane.ServerRuntime) (string, error) {
	return h.agentCommandSupport(ctx, server, h.drives.Workers, stackkitcommand.DrivesCapability)
}

// agentCommandSupport reports whether a typed command of this capability can
// reach the server now.
func (h serverRuntimeHandlers) agentCommandSupport(ctx context.Context, server controlplane.ServerRuntime, workers controlplane.WorkerStore, capability string) (string, error) {
	lease := strings.TrimSpace(server.LeaseID)
	if stringFromAnyMap(server.Metadata, "server_node_role") == "substrate" || demoguard.IsProtectedLease(lease) ||
		(lease != "" && managedPowerProvider(server.ProviderRef)) {
		return driveSupportNotApplicable, nil
	}
	if serverregistry.LifecycleState(strings.TrimSpace(server.LifecycleState)) != serverregistry.LifecycleActive ||
		strings.TrimSpace(server.WorkerID) == "" || !serverregistry.MutationsAllowed(server.ConnectionState) ||
		server.LastHeartbeatAt == nil || h.now().UTC().Sub(server.LastHeartbeatAt.UTC()) > runtimehealth.FreshHeartbeatWindow {
		return driveSupportOffline, nil
	}
	worker, err := workers.GetWorker(ctx, server.TenantID, strings.TrimSpace(server.WorkerID))
	if errors.Is(err, controlplane.ErrNotFound) {
		return driveSupportOffline, nil
	}
	if err != nil {
		return "", err
	}
	capabilities := serverCapabilitiesFromWorker(*worker)
	// Drives and address belong to the home on the server. One the owner has
	// not let join is not kombify's to change.
	if home, _ := h.homeOf(ctx, server, capabilities, h.stackReader(ctx, server.TenantID)); home != nil && home.State != serverHomeJoined {
		return driveSupportNotApplicable, nil
	}
	if !containsString(capabilities.stackKitCapabilities, capability) {
		return driveSupportUpdateRequired, nil
	}
	return driveSupportAvailable, nil
}

func (h serverRuntimeHandlers) serverDrives(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.read")
	if err != nil || server == nil {
		return err
	}
	ctx := e.Request.Context()
	support, err := h.driveSupport(ctx, *server)
	if err != nil {
		return writeDriveUnavailable(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	response := serverDrivesResponse{ServerID: server.ID, Support: support, Drives: []serverDriveView{}}
	if support != driveSupportAvailable {
		return httpx.Success(e, http.StatusOK, response)
	}
	_ = httpx.ExtendWriteDeadline(e.Response, serverDrivesReadBudget+jobs.DriveReadCommandTimeout)
	ownerID, _, _ := authenticatedUser(e)
	current, err := h.driveReads.DoTimed(ctx, serverDriveReadKey(*server, ownerID), func(ctx context.Context) (serverDriveState, error) {
		return h.readDriveState(ctx, *server)
	})
	if err != nil {
		return writeDriveError(e, err)
	}
	response.Drives = serverDriveViews(current.Value.list)
	response.Copy = serverDriveCopy(current.Value.status)
	response.Photos = serverDrivePhotos(current.Value.status.Photos)
	response.StorageRisks = listedStorageRisks(*server, response, current.At.UTC())
	response.ObservedAt = current.At.UTC().Format(time.RFC3339)
	response.Refreshing = current.Refreshing
	return httpx.Success(e, http.StatusOK, response)
}

// readDriveState asks the server for its drives and the state of the copy. Both
// commands are handed over together, so the second does not wait for the answer
// of the first to travel back.
func (h serverRuntimeHandlers) readDriveState(ctx context.Context, server controlplane.ServerRuntime) (serverDriveState, error) {
	var state serverDriveState
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		return h.readDrives(ctx, server, agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST, &state.list)
	})
	group.Go(func() error {
		return h.readDrives(ctx, server, agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS, &state.status)
	})
	err := group.Wait()
	return state, err
}

func (h serverRuntimeHandlers) readDrives(ctx context.Context, server controlplane.ServerRuntime, operation agentpb.StackKitOperation, into any) error {
	data, err := h.drives.Dispatcher.Run(ctx, driveTarget(server), &agentpb.StackKitCommand{Operation: operation})
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}

func driveTarget(server controlplane.ServerRuntime) jobs.HostOperationTarget {
	return jobs.HostOperationTarget{TenantID: server.TenantID, AgentID: strings.TrimSpace(server.WorkerID)}
}

// serverDriveAction changes what a connected drive is used for.
func (h serverRuntimeHandlers) serverDriveAction(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.drives.operate")
	if err != nil || server == nil {
		return err
	}
	ownerID, _, _ := authenticatedUser(e)
	ctx := e.Request.Context()
	if err = authorizeOwnerServerWithoutPlan(ctx, h.policy, h.store, inventoryScope{tenantID: server.TenantID, ownerID: ownerID}, server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	var request serverDriveActionRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return httpx.BadRequest(e, "Invalid drive action", nil)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return httpx.BadRequest(e, "Drive action must contain one JSON object", nil)
	}
	command, problem := driveActionCommand(request)
	if problem != "" {
		return httpx.BadRequest(e, problem, nil)
	}
	support, err := h.driveSupport(ctx, *server)
	if err != nil {
		return writeDriveUnavailable(e, err)
	}
	if support != driveSupportAvailable {
		return writeDriveConflict(e, support)
	}
	_ = httpx.ExtendWriteDeadline(e.Response, jobs.DriveChangeCommandTimeout+2*jobs.DriveReadCommandTimeout)
	if request.Action == driveActionUse {
		// What gets used, and above all erased, is checked against what the
		// server reports now, not against what a browser showed earlier.
		var list stackkitcommand.DriveList
		if err := h.readDrives(ctx, *server, agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST, &list); err != nil {
			return writeDriveError(e, err)
		}
		if reason := driveUseRefusal(request, list); reason != "" {
			return writeDriveConflict(e, reason)
		}
	}
	if request.Action == driveActionStop && request.Purpose == stackkitcommand.DrivePurposeMedia {
		inUse, err := h.driveMediaStillRead(ctx, *server, request.DriveID)
		if err != nil {
			return writeDriveError(e, err)
		}
		if inUse {
			return writeDriveConflict(e, driveMediaInUse)
		}
	}
	data, err := h.drives.Dispatcher.Run(ctx, driveTarget(*server), command)
	// A command that failed or ran out of time may still have changed the drive.
	h.driveReads.Forget(serverDriveReadKey(*server, ownerID))
	if err != nil {
		return writeDriveError(e, err)
	}
	slog.InfoContext(ctx, "server_drive_changed", "server_id", server.ID, "action", request.Action, "purpose", request.Purpose, "erased", request.Erase)
	response := serverDriveActionResponse{ServerID: server.ID, Action: request.Action}
	if request.Action == driveActionUse && request.Purpose == stackkitcommand.DrivePurposeMedia {
		var media struct {
			MediaRoot string `json:"mediaRoot"`
		}
		if err := json.Unmarshal(data, &media); err == nil {
			response.MediaFolder = media.MediaRoot
		}
	}
	return httpx.Success(e, http.StatusOK, response)
}

// driveMediaStillRead reports whether the homelab's setup still names this
// drive as its media folder, or the last change of that folder is still running
// or failed. After a failed change the setup already names the new folder while
// the apps may still read the old one, so it has to succeed first.
func (h serverRuntimeHandlers) driveMediaStillRead(ctx context.Context, server controlplane.ServerRuntime, driveID string) (bool, error) {
	if strings.TrimSpace(server.StackID) == "" {
		return false, nil
	}
	if h.drives.Stacks == nil || h.drives.Jobs == nil {
		return false, errors.New("the media folder of the homelab cannot be read")
	}
	stack, err := h.drives.Stacks.GetStack(ctx, server.TenantID, server.StackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	change, err := jobs.MediaFolderChangeState(ctx, h.drives.Jobs, server.TenantID, stack.Config)
	if err != nil || change != "" {
		return change != "", err
	}
	folder := jobs.StackMediaFolder(stack.Config)
	if !stackkitcommand.ValidDriveMediaFolder(folder) {
		return false, nil
	}
	var list stackkitcommand.DriveList
	if err := h.readDrives(ctx, server, agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST, &list); err != nil {
		return false, err
	}
	for _, view := range serverDriveViews(list) {
		if view.ID == driveID || strings.EqualFold(view.ID, driveID) {
			return view.MediaFolder == folder, nil
		}
	}
	return false, nil
}

// driveActionCommand maps the closed request vocabulary to one typed command.
func driveActionCommand(request serverDriveActionRequest) (*agentpb.StackKitCommand, string) {
	if !request.OwnerApproved {
		return nil, "Drive changes require the owner's approval"
	}
	if request.DriveID != "" && !stackkitcommand.ValidDriveID(request.DriveID) {
		return nil, "Invalid drive"
	}
	command := &agentpb.StackKitCommand{OwnerApproved: true}
	switch request.Action {
	case driveActionCopyNow:
		if request.DriveID != "" || request.Purpose != "" || request.Erase {
			return nil, "Copying takes no drive"
		}
		command.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_SYNC
		return command, ""
	case driveActionUse:
		if request.DriveID == "" || (request.Purpose != stackkitcommand.DrivePurposeBackup && request.Purpose != stackkitcommand.DrivePurposeMedia) {
			return nil, "Choose a drive and what it is used for"
		}
		command.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_USE
		command.DriveId, command.DrivePurpose, command.DriveErase = request.DriveID, request.Purpose, request.Erase
		return command, ""
	case driveActionStop:
		backup := request.Purpose == stackkitcommand.DrivePurposeBackup && request.DriveID == ""
		media := request.Purpose == stackkitcommand.DrivePurposeMedia && request.DriveID != ""
		if request.Erase || (!backup && !media) {
			return nil, "Name the use to stop, and the drive for media"
		}
		command.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STOP
		command.DriveId, command.DrivePurpose = request.DriveID, request.Purpose
		return command, ""
	default:
		return nil, "Unknown drive action"
	}
}

// driveUseRefusal is why this drive cannot be used as asked, or "".
func driveUseRefusal(request serverDriveActionRequest, list stackkitcommand.DriveList) string {
	for _, drive := range list.Drives {
		if drive.ID != request.DriveID {
			continue
		}
		switch {
		case drive.State == "unusable":
			return "drive_unusable"
		case drive.State == "blank" && !request.Erase:
			return "erase_confirmation_required"
		case drive.State != "blank" && request.Erase:
			return jobs.DriveFailureNotEmpty
		case request.Erase && (request.ConfirmName != drive.Name || request.ConfirmSizeBytes != drive.SizeBytes):
			return "erase_confirmation_required"
		default:
			return ""
		}
	}
	return jobs.DriveFailureMissing
}

func serverDriveViews(list stackkitcommand.DriveList) []serverDriveView {
	views := make([]serverDriveView, 0, len(list.Drives))
	media := make(map[string]stackkitcommand.MediaDrive, len(list.MediaDrives))
	for _, drive := range list.MediaDrives {
		media[strings.ToLower(drive.DriveID)] = drive
	}
	for _, drive := range list.Drives {
		view := serverDriveView{
			ID: drive.ID, State: drive.State, Name: drive.Name, SizeBytes: drive.SizeBytes, Reason: driveReasonCode(drive.Reason),
			ParentDisk: drive.ParentDisk, Kind: drive.Kind, FreeBytes: drive.FreeBytes, ObservedAt: drive.ObservedAt,
			PhysicallyIndependent: drive.PhysicallyIndependent, ReadOnly: drive.ReadOnly,
		}
		key := strings.ToLower(drive.UUID)
		kept, forMedia := media[key]
		switch {
		case drive.UUID != "" && drive.UUID == list.BackupDriveID:
			view.Use = stackkitcommand.DrivePurposeBackup
		case drive.UUID != "" && forMedia:
			view.Use, view.MediaFolder = stackkitcommand.DrivePurposeMedia, kept.MediaRoot
			if !kept.Connected && drive.State == "ready" {
				view.State = driveStateClosed
			}
			delete(media, key)
		// Releases without mediaDrives only show it in the mount path.
		case strings.HasPrefix(drive.MountPoint, stackkitcommand.DriveMediaRoot+"/"):
			view.Use, view.MediaFolder = stackkitcommand.DrivePurposeMedia, drive.MountPoint
		}
		views = append(views, view)
	}
	// Media drives that are not among the attached ones are unplugged.
	for _, drive := range list.MediaDrives {
		if _, missing := media[strings.ToLower(drive.DriveID)]; !missing {
			continue
		}
		views = append(views, serverDriveView{ID: drive.DriveID, State: driveStateUnplugged, Use: stackkitcommand.DrivePurposeMedia, MediaFolder: drive.MediaRoot})
	}
	return views
}

// listedStorageRisks judges what the server listed just now.
func listedStorageRisks(server controlplane.ServerRuntime, listed serverDrivesResponse, at time.Time) []storagerisk.Fact {
	risk := storagerisk.Server{ID: server.ID, Name: server.Name, Listed: true, ObservedAt: &at}
	for _, drive := range listed.Drives {
		risk.Drives = append(risk.Drives, storagerisk.Drive{ID: drive.ID, State: drive.State, Name: drive.Name, Use: drive.Use})
	}
	for _, photo := range listed.Photos {
		risk.Photos = append(risk.Photos, storagerisk.Photo{App: photo.App, State: photo.State, Place: photo.Place})
	}
	if c := listed.Copy; c != nil {
		risk.Copy = &storagerisk.Copy{State: c.State, Connected: c.Connected, Running: c.Running, DriveName: c.DriveName, FailureCode: c.FailureCode}
		if last, err := time.Parse(time.RFC3339, c.LastCopyAt); err == nil {
			last = last.UTC()
			risk.Copy.LastCopyAt = &last
			free := c.FreeBytes
			risk.Copy.FreeBytes = &free
		}
	}
	return storagerisk.Judge([]storagerisk.Server{risk})
}

func serverDrivePhotos(photos []stackkitcommand.PhotoCopy) []serverDrivePhotoView {
	views := make([]serverDrivePhotoView, 0, len(photos))
	for _, photo := range photos {
		view := serverDrivePhotoView{App: photo.App, Place: photo.Place, CompletedAt: photo.CompletedAt}
		if view.App == "" {
			view.App = photo.Component
		}
		switch {
		case strings.Contains(photo.LastError, "has no room for a copy"):
			view.State = "needs_drive"
		case photo.State == "current", photo.State == "in-snapshot":
			view.State = "safe"
		case photo.State == "outdated":
			view.State = "older"
		case photo.State == "failed":
			view.State = "failed"
		default:
			view.State = "waiting"
		}
		views = append(views, view)
	}
	return views
}

// driveReasonCode turns the CLI's English reason for an unusable drive into a
// code the UI can say in the owner's language.
func driveReasonCode(reason string) string {
	switch {
	case reason == "":
		return ""
	case reason == "write-protected":
		return "write_protected"
	case strings.HasPrefix(reason, "too small"):
		return "too_small"
	case reason == "encrypted and locked":
		return "encrypted"
	case strings.HasPrefix(reason, "filesystem ") && strings.HasSuffix(reason, "is not supported"):
		return "unsupported_format"
	case strings.HasPrefix(reason, "has partitions"), reason == "filesystem has no identifier",
		strings.HasPrefix(reason, "holds data"), strings.HasPrefix(reason, "holds no part"), strings.HasPrefix(reason, "is split into no parts"):
		return "unreadable"
	case strings.HasPrefix(reason, "carries the same identifier"):
		return "duplicate"
	case strings.HasPrefix(reason, "uses ") && strings.Contains(reason, "cannot read"):
		return "missing_driver"
	case strings.Contains(reason, "was not closed properly"):
		return "not_closed"
	default:
		return "other"
	}
}

func serverDriveCopy(status stackkitcommand.DriveStatus) *serverDriveCopyView {
	view := &serverDriveCopyView{State: status.State, Connected: status.Connected, Running: status.Running}
	if drive := status.Drive; drive != nil {
		view.DriveName, view.LastAttemptAt = drive.Name, drive.LastAttemptAt
		if last := drive.LastCopy; last != nil {
			view.LastCopyAt, view.FreeBytes = last.CompletedAt, last.FreeBytes
			recoverable := last.Recoverable
			view.Recoverable = &recoverable
		}
		if drive.LastError != "" {
			view.FailureCode = jobs.DriveFailureCode(drive.LastError)
		}
	}
	return view
}

func writeDriveUnavailable(e *httpx.Event, err error) error {
	httpx.RecordDependencyFailure(e, "servers.drives", err)
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Connected drives are unavailable", map[string]any{"reason_code": "drives_unavailable"})
}

func writeDriveConflict(e *httpx.Event, reason string) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The drive cannot be changed like this now", map[string]any{"reason_code": reason})
}

func writeDriveError(e *httpx.Event, err error) error {
	var failure *jobs.DriveFailure
	var missing *agentcontrol.MissingCapabilityError
	switch {
	case errors.As(err, &failure):
		slog.WarnContext(e.Request.Context(), "server_drive_command_failed", "reason_code", failure.Code, "detail", failure.Message)
		return writeDriveConflict(e, failure.Code)
	case errors.As(err, &missing):
		return writeDriveConflict(e, driveSupportUpdateRequired)
	case errors.Is(err, context.DeadlineExceeded):
		return httpx.Error(e, http.StatusGatewayTimeout, ksapi.ErrCodeUnavailable, "The server did not answer in time", map[string]any{"reason_code": "server_timeout"})
	default:
		return writeDriveUnavailable(e, err)
	}
}
