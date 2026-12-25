package routes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/stacks"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A person can install a home with the public StackKits installer and connect
// its server later. The Guard on that server reports the home it finds. The
// report shows the home on the server's page and does nothing else; the
// signed-in owner of the server confirms once that the home joins their
// account, and that confirmation records the home and starts its takeover.

// HomeTakeover starts the job that brings a confirmed home under management.
type HomeTakeover interface {
	StartHomeTakeover(ctx context.Context, tenantID, ownerID, stackID, agentID string) (string, error)
	// HomeTakeoverActive reports whether that job still works on the home.
	HomeTakeoverActive(job *controlplane.Job) bool
}

// ServerHomeRouteConfig serves the home a server reports and the owner's
// confirmation of it.
type ServerHomeRouteConfig struct {
	Stacks   controlplane.StackStore
	Homelabs controlplane.HomelabStore
	Workers  controlplane.WorkerStore
	Jobs     controlplane.JobStore
	Takeover HomeTakeover
	// Version is the StackKits version commands to the server run with. Nil
	// asks the pinned release.
	Version func(ctx context.Context, tenantID, agentID, stackID string) (string, error)
}

// States of a server's home.
const (
	// serverHomeFound: a home the owner has not confirmed.
	serverHomeFound = "found"
	// serverHomeJoining: confirmed, and kombify is bringing it under management.
	serverHomeJoining = "joining"
	// serverHomeFailed: confirmed, but kombify did not finish. The owner can
	// confirm again.
	serverHomeFailed = "failed"
	// serverHomeJoined: managed by kombify, in the owner's own folder.
	serverHomeJoined = "joined"
	// serverHomeBlocked: kombify cannot manage it as it is; reason says why.
	serverHomeBlocked = "blocked"
)

// Reasons beside those of the Guard's report (nodehome) and of the version
// check (jobs.HomeVersionTooOld and its siblings).
const (
	serverHomeReasonKit      = "kit_unsupported"
	serverHomeReasonNotReady = "server_not_ready"
	serverHomeReasonMissing  = "home_missing"
	serverHomeReasonChanged  = "home_changed"
	serverHomeReasonInUse    = "server_in_use"
)

// serverActionJoinHome is POST /api/v1/servers/{id}/home. It is advertised only
// while the confirmation would be accepted, and only to the person who can give
// it.
const serverActionJoinHome = "join_home"

// serverHome is the home of one server: what its Guard found there and how far
// kombify manages it. It is absent for a server without a home and for a home
// kombify installed itself.
type serverHome struct {
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	Folder     string `json:"folder,omitempty"`
	Name       string `json:"name,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	StackKit   string `json:"stackkit,omitempty"`
	// Version is installed on the server, TargetVersion the one kombify works
	// with there. They differ only before the home joined.
	Version       string `json:"version,omitempty"`
	TargetVersion string `json:"target_version,omitempty"`
	JobID         string `json:"job_id,omitempty"`
}

// applyHome adds the server's home to the read model. A home that is not under
// management offers no action of its deployment, and only one that can join
// offers the confirmation.
func (h serverRuntimeHandlers) applyHome(ctx context.Context, item *serverRuntimeResponse, server controlplane.ServerRuntime, stackOf func(string) (*controlplane.Stack, error)) {
	home, joinable := h.homeOf(ctx, server, item.Capabilities, stackOf)
	if home == nil {
		return
	}
	item.Home = home
	if home.State != serverHomeJoined {
		item.StackActions = []string{}
	}
	scope := inventoryScope{tenantID: server.TenantID, ownerID: server.OwnerSubjectID}
	if joinable && personConfirmsHome(ctx, server) && !slices.Contains(item.AllowedActions, serverActionJoinHome) &&
		authorizeOwnerServerWithoutPlan(ctx, h.policy, h.store, scope, server.ID) == nil {
		item.AllowedActions = append(slices.Clone(item.AllowedActions), serverActionJoinHome)
		sort.Strings(item.AllowedActions)
	}
}

// homeOf judges the home of one server. joinable is true only when the owner's
// confirmation of exactly this home would be accepted now.
func (h serverRuntimeHandlers) homeOf(ctx context.Context, server controlplane.ServerRuntime, capabilities *serverRuntimeCapabilities, stackOf func(string) (*controlplane.Stack, error)) (home *serverHome, joinable bool) {
	if h.home == nil || capabilities == nil || capabilities.home == nil || stringFromAnyMap(server.Metadata, "server_node_role") == "substrate" {
		return nil, false
	}
	report := capabilities.home
	var stack *controlplane.Stack
	if stackID := strings.TrimSpace(server.StackID); stackID != "" {
		read, err := stackOf(stackID)
		if err != nil {
			// Without the deployment nobody can tell whose home this is.
			return &serverHome{State: serverHomeBlocked, Reason: serverHomeReasonNotReady}, false
		}
		stack = read
	}
	if stack != nil {
		if record, confirmed := nodehome.StackTakeover(stack.Config); confirmed {
			if record.State == nodehome.TakeoverJoined {
				return joinedServerHome(record, stack, *report), false
			}
			if report.Same(record.Workspace, record.InstanceID) || report.State != nodehome.StateFound {
				return h.joiningServerHome(ctx, server, capabilities, record, stack)
			}
			// The owner confirmed one home and the server now holds another,
			// for instance because they moved the folder. That one is new.
		} else if kombifyInstalledHome(stack, report.Observation) {
			return nil, false
		}
	}
	switch report.State {
	case nodehome.StateFound:
		if report.SpecPath != "" {
			// An earlier rollout by Homelab installed this home. A takeover reads
			// the installer's StackSpec, which this home does not run from.
			return &serverHome{State: serverHomeBlocked, Reason: nodehome.ReasonFolderUnreadable, Folder: report.Workspace, Version: report.Version}, false
		}
		home, joinable := h.foundServerHome(ctx, server, capabilities, report.Observation)
		if joinable && h.deploymentKeepsServer(ctx, server, stack) != nil {
			home.State, home.Reason = serverHomeBlocked, serverHomeReasonInUse
			return home, false
		}
		return home, joinable
	case nodehome.StateBlocked:
		return &serverHome{State: serverHomeBlocked, Reason: report.Reason, Folder: report.Workspace, Version: report.Version}, false
	default:
		return nil, false
	}
}

// kombifyInstalledHome reports that the home on the server belongs to the
// rollout of its deployment: that rollout applied it, or is still installing it
// in kombify's own folder.
func kombifyInstalledHome(stack *controlplane.Stack, report nodehome.Observation) bool {
	for _, values := range []map[string]any{stack.Config, stack.RuntimeSummary} {
		if _, applied := jobs.DecodeStackKitRolloutBinding(values[jobs.StackKitRolloutBindingResultField]); applied {
			return true
		}
	}
	return report.Workspace == nodehome.DefaultWorkspace && (report.State != nodehome.StateFound || report.InstanceID == stack.StackKitInstanceID)
}

// joinedServerHome is a managed home as the server has it now. A home that
// left its folder or was replaced there is named and offers no action, because
// every command would be refused.
func joinedServerHome(record nodehome.Takeover, stack *controlplane.Stack, report nodehome.Report) *serverHome {
	binding, _ := jobs.DecodeStackKitRolloutBinding(stack.Config[jobs.StackKitRolloutBindingResultField])
	home := &serverHome{
		State: serverHomeJoined, Folder: record.Workspace, Name: record.InstanceID, InstanceID: record.InstanceID,
		StackKit: binding.StackKit, Version: report.VersionOf(record.Workspace, record.InstanceID), JobID: record.JobID,
	}
	switch {
	case report.Same(record.Workspace, record.InstanceID):
	case report.State == nodehome.StateBlocked && report.Reason == nodehome.ReasonNotInstalled && report.Workspace == record.Workspace:
		// An update of this home is under way or was interrupted.
	case report.State == nodehome.StateNone:
		home.State, home.Reason = serverHomeBlocked, serverHomeReasonMissing
	case report.State == nodehome.StateBlocked:
		home.State, home.Reason = serverHomeBlocked, report.Reason
	default:
		home.State, home.Reason = serverHomeBlocked, serverHomeReasonChanged
	}
	return home
}

// joiningServerHome is a confirmed home whose takeover has not ended well yet.
func (h serverRuntimeHandlers) joiningServerHome(ctx context.Context, server controlplane.ServerRuntime, capabilities *serverRuntimeCapabilities, record nodehome.Takeover, stack *controlplane.Stack) (*serverHome, bool) {
	report := capabilities.home
	if record.JobID != "" && h.home.Jobs != nil {
		job, err := h.home.Jobs.GetJob(ctx, server.TenantID, record.JobID)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) || err == nil && h.home.Takeover.HomeTakeoverActive(job) {
			binding, _ := jobs.DecodeStackKitRolloutBinding(stack.Config[jobs.StackKitRolloutBindingResultField])
			return &serverHome{
				State: serverHomeJoining, Folder: record.Workspace, Name: record.InstanceID, InstanceID: record.InstanceID,
				StackKit: binding.StackKit, Version: record.Version, JobID: record.JobID,
			}, false
		}
	}
	if report.State != nodehome.StateFound {
		// The interrupted takeover left the home unfinished, or it is gone.
		// Confirming again repairs the first; the record tells which home.
		binding, _ := jobs.DecodeStackKitRolloutBinding(stack.Config[jobs.StackKitRolloutBindingResultField])
		home := &serverHome{
			State: serverHomeFailed, Reason: report.Reason, Folder: record.Workspace, Name: record.InstanceID, InstanceID: record.InstanceID,
			StackKit: binding.StackKit, Version: cmp.Or(report.VersionOf(record.Workspace, record.InstanceID), record.Version), JobID: record.JobID,
		}
		if report.State == nodehome.StateNone {
			home.State, home.Reason = serverHomeBlocked, serverHomeReasonMissing
			return home, false
		}
		if report.Reason != nodehome.ReasonNotInstalled || report.Workspace != record.Workspace {
			home.State = serverHomeBlocked
			return home, false
		}
		return h.judgeServerHome(ctx, server, capabilities, home)
	}
	home, joinable := h.foundServerHome(ctx, server, capabilities, report.Observation)
	if home.State == serverHomeFound {
		home.State = serverHomeFailed
	}
	home.JobID = record.JobID
	return home, joinable
}

func (h serverRuntimeHandlers) foundServerHome(ctx context.Context, server controlplane.ServerRuntime, capabilities *serverRuntimeCapabilities, report nodehome.Observation) (*serverHome, bool) {
	return h.judgeServerHome(ctx, server, capabilities, &serverHome{
		State: serverHomeFound, Folder: report.Workspace, Name: report.InstanceID, InstanceID: report.InstanceID,
		StackKit: report.StackKit, Version: report.Version,
	})
}

// judgeServerHome says whether kombify can take this home over: for good, by
// its kit and its version, and right now, by the state of its server.
func (h serverRuntimeHandlers) judgeServerHome(ctx context.Context, server controlplane.ServerRuntime, capabilities *serverRuntimeCapabilities, home *serverHome) (*serverHome, bool) {
	block := func(reason string) (*serverHome, bool) {
		home.State, home.Reason = serverHomeBlocked, reason
		return home, false
	}
	switch jobs.NormalizeStackKitRef(home.StackKit) {
	case "basement-kit", "cloud-kit":
	default:
		return block(serverHomeReasonKit)
	}
	if strings.TrimSpace(server.LeaseID) != "" {
		return block(serverHomeReasonInUse)
	}
	version := h.home.Version
	if version == nil {
		version = jobs.NodeStackKitsVersion
	}
	target, err := version(ctx, server.TenantID, server.WorkerID, server.StackID)
	if err != nil || target == "" {
		home.Reason = serverHomeReasonNotReady
		return home, false
	}
	home.TargetVersion = target
	if blocker := jobs.HomeTakeoverVersionBlocker(home.StackKit, home.Version, target); blocker != "" {
		return block(blocker)
	}
	home.Reason = ""
	if !h.serverReadyForHome(server, capabilities) {
		home.Reason = serverHomeReasonNotReady
		return home, false
	}
	return home, true
}

// serverReadyForHome reports that this server can run the takeover now: it is
// connected, bound to its host key, its Guard and StackKits runtime are in
// place, and the report is one of its current heartbeat.
func (h serverRuntimeHandlers) serverReadyForHome(server controlplane.ServerRuntime, capabilities *serverRuntimeCapabilities) bool {
	now := h.now().UTC()
	if !orchestrator.GuardRuntimeDeployEligible(server, now) || capabilities.IdentityBinding != serverIdentityKeyBound || capabilities.BindingRepair != nil {
		return false
	}
	if age := now.Sub(capabilities.home.ObservedAt); age < -runtimehealth.FreshHeartbeatWindow || age > runtimehealth.FreshHeartbeatWindow {
		return false
	}
	reported := capabilities.stackKitCapabilities
	if h.currentMTLSCapabilities != nil {
		if current, present := h.currentMTLSCapabilities(server); present {
			reported = current
		}
	}
	for _, required := range []string{"stackkit", stackkitcommand.WorkspaceInstanceCapability, stackkitcommand.AdvancedOperationsCapability} {
		if !slices.Contains(reported, required) {
			return false
		}
	}
	return capabilities.runtimeConvergence != nil && capabilities.runtimeConvergence.State == runtimeconvergence.StateReady
}

// stackReader reads one deployment of the tenant for the home projection.
func (h serverRuntimeHandlers) stackReader(ctx context.Context, tenantID string) func(string) (*controlplane.Stack, error) {
	return func(stackID string) (*controlplane.Stack, error) {
		stack, err := h.home.Stacks.GetStack(ctx, tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) {
			return nil, nil
		}
		return stack, err
	}
}

// listedStacks serves the same reads for a whole inventory from one query,
// made only when a server needs it.
func (h serverRuntimeHandlers) listedStacks(ctx context.Context, tenantID string) func(string) (*controlplane.Stack, error) {
	var byID map[string]*controlplane.Stack
	var failed error
	return func(stackID string) (*controlplane.Stack, error) {
		if byID == nil && failed == nil {
			rows, err := h.home.Stacks.ListStacksByTenant(ctx, tenantID)
			if failed = err; err != nil {
				return nil, err
			}
			byID = make(map[string]*controlplane.Stack, len(rows))
			for i := range rows {
				byID[rows[i].ID] = &rows[i]
			}
		}
		return byID[stackID], failed
	}
}

// holdsOwnHome reports a home outside kombify's own folder, or several of them.
// Homelab installs nothing beside it: that server gets its use cases once its
// home joined.
func (c *serverRuntimeCapabilities) holdsOwnHome() bool {
	return c != nil && c.home != nil && c.home.State != nodehome.StateNone && c.home.Workspace != nodehome.DefaultWorkspace
}

type serverHomeConfirmation struct {
	Folder     string `json:"folder"`
	InstanceID string `json:"instance_id"`
}

type serverHomeConfirmed struct {
	ServerID        string      `json:"server_id"`
	KitDeploymentID string      `json:"kit_deployment_id"`
	JobID           string      `json:"job_id"`
	Home            *serverHome `json:"home"`
}

// personConfirmsHome reports that the request comes from the owner in person.
// An agent, a service or a delegated token that carries the owner's subject may
// read the home and cannot bind it, and the shared demo account binds nothing.
func personConfirmsHome(ctx context.Context, server controlplane.ServerRuntime) bool {
	claims, _ := middleware.VerifiedStepUpFromContext(ctx)
	return !preenrollment.AgentCall(ctx) && strings.TrimSpace(claims.AgentID) == "" &&
		!demoguard.IsDemoSubject(server.TenantID, server.OwnerSubjectID)
}

// confirmHome records that the home on this server joins the owner's account
// and starts its takeover. The body repeats the folder and the identity the
// owner saw; a server that reports another home by now is refused. Repeating
// the confirmation returns the running takeover or starts a failed one again.
func (h serverRuntimeHandlers) confirmHome(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.home.confirm")
	if err != nil || server == nil {
		return err
	}
	ctx := e.Request.Context()
	if !personConfirmsHome(ctx, *server) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner's own sign-in can let this home join", map[string]any{"reason_code": "owner_confirmation_required"})
	}
	scope := inventoryScope{tenantID: server.TenantID, ownerID: server.OwnerSubjectID}
	if err = authorizeOwnerServerWithoutPlan(ctx, h.policy, h.store, scope, server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	var body serverHomeConfirmation
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || body.Folder == "" || body.InstanceID == "" {
		return httpx.BadRequest(e, "The folder and the identity of the home are required", nil)
	}
	refuse := func(message, reason string) error {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, message, map[string]any{"reason_code": reason})
	}
	home, joinable := h.homeOf(ctx, *server, h.capabilitiesForWorker(ctx, server.TenantID, server.WorkerID), h.stackReader(ctx, server.TenantID))
	if home == nil || home.Folder != body.Folder || home.InstanceID != body.InstanceID {
		return refuse("This server reports another home than the confirmed one", serverHomeReasonChanged)
	}
	if home.State == serverHomeJoining || home.State == serverHomeJoined {
		return httpx.Success(e, http.StatusOK, serverHomeConfirmed{ServerID: server.ID, KitDeploymentID: server.StackID, JobID: home.JobID, Home: home})
	}
	if !joinable {
		return refuse("This home cannot join kombify now", firstNonEmpty(home.Reason, serverHomeReasonNotReady))
	}
	stackID, err := h.bindHome(ctx, *server, *home)
	if errors.Is(err, controlplane.ErrConflict) {
		return refuse("This server already runs a home kombify manages", serverHomeReasonInUse)
	}
	if err == nil {
		home.JobID, err = h.home.Takeover.StartHomeTakeover(ctx, server.TenantID, server.OwnerSubjectID, stackID, server.WorkerID)
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "servers.home.confirm", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The home could not join kombify", map[string]any{"reason_code": "home_takeover_unavailable", "retryable": true})
	}
	home.State, home.Reason = serverHomeJoining, ""
	return httpx.Success(e, http.StatusAccepted, serverHomeConfirmed{ServerID: server.ID, KitDeploymentID: stackID, JobID: home.JobID, Home: home})
}

// bindHome creates the record of the confirmed home in the owner's account and
// binds the server to it. ErrConflict means the server serves something else.
func (h serverRuntimeHandlers) bindHome(ctx context.Context, server controlplane.ServerRuntime, home serverHome) (string, error) {
	if err := h.freeServerForHome(ctx, server, home); err != nil {
		return "", err
	}
	worker, err := h.home.Workers.GetWorker(ctx, server.TenantID, server.WorkerID)
	if err != nil {
		return "", err
	}
	if worker == nil || worker.Type == "substrate" {
		return "", controlplane.ErrConflict
	}
	if !worker.Approved && !strings.EqualFold(worker.Status, "rejected") {
		// A server paired without a deployment waits for its owner. Confirming
		// its home in person, on a server bound to its host key, is that answer.
		if worker, err = h.home.Workers.ApproveWorker(ctx, server.TenantID, server.WorkerID, server.OwnerSubjectID, h.now().UTC()); err != nil {
			return "", err
		}
	}
	stack, created, err := stacks.CreateTakenOverHome(ctx, h.home.Stacks, h.home.Homelabs, stacks.TakenOverHomeRequest{
		TenantID: server.TenantID, OwnerID: server.OwnerSubjectID, StackKit: jobs.NormalizeStackKitRef(home.StackKit),
		Takeover: nodehome.Takeover{
			State: nodehome.TakeoverJoining, Workspace: home.Folder, InstanceID: home.InstanceID, Version: home.Version,
			WorkerID: server.WorkerID, ConfirmedAt: h.now().UTC().Format(time.RFC3339),
		},
	})
	if err != nil {
		return "", err
	}
	if server.StackID == stack.ID && worker.StackID == stack.ID {
		return stack.ID, nil
	}
	operations := stackOperationsRouteHandlers{stackStore: h.home.Stacks, serverStore: h.store, workerStore: h.home.Workers}
	if _, err := operations.assignCanonicalWorker(ctx, server.TenantID, server.OwnerSubjectID, stack.ID, "", *worker); err != nil {
		if created {
			_ = h.home.Stacks.SoftDeleteStack(ctx, server.TenantID, stack.ID)
		}
		return "", err
	}
	return stack.ID, nil
}

// freeServerForHome releases the server from a deployment that never ran on
// it: one the owner only planned there, or the record of a home that has left
// this server before kombify managed it. Anything else keeps the server.
func (h serverRuntimeHandlers) freeServerForHome(ctx context.Context, server controlplane.ServerRuntime, home serverHome) error {
	stackID := strings.TrimSpace(server.StackID)
	if stackID == "" {
		return nil
	}
	stack, err := h.home.Stacks.GetStack(ctx, server.TenantID, stackID)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return err
	}
	confirmed := false
	if stack != nil {
		if stack.OwnerSubjectID != server.OwnerSubjectID {
			return controlplane.ErrConflict
		}
		var record nodehome.Takeover
		if record, confirmed = nodehome.StackTakeover(stack.Config); confirmed && record.Workspace == home.Folder && record.InstanceID == home.InstanceID {
			return nil
		}
	}
	if err := h.deploymentKeepsServer(ctx, server, stack); err != nil {
		return err
	}
	releaser, ok := h.store.(controlplane.ServerBindingReleaser)
	if !ok {
		return controlplane.ErrConflict
	}
	if err := releaser.ReleaseStackServerBinding(ctx, server.TenantID, server.OwnerSubjectID, stackID, server.ID); err != nil {
		return err
	}
	if confirmed {
		return h.home.Stacks.SoftDeleteStack(ctx, server.TenantID, stackID)
	}
	return nil
}

// deploymentKeepsServer refuses to give up a server whose deployment ever ran
// on it, or may have: only its job history can prove that it did not.
func (h serverRuntimeHandlers) deploymentKeepsServer(ctx context.Context, server controlplane.ServerRuntime, stack *controlplane.Stack) error {
	if stack == nil {
		return nil
	}
	history, err := h.home.Jobs.ListJobsByStack(ctx, server.TenantID, stack.ID, jobs.NoApplyJobScanLimit)
	if err != nil {
		return err
	}
	if err := jobs.ProveNoApplyBeforeRollout(history, ""); err != nil {
		return controlplane.ErrConflict
	}
	return nil
}
