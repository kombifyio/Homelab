package jobs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/containerruntime"
)

// Installing, starting or enabling Docker on a person's own server is a
// decision of its own: containers with a restart rule come up, the network and
// firewall change and other guests may notice. Its approval covers only that
// preparation. Afterwards the server is read again, and whatever was not
// visible before stops the setup.

const (
	// containerRuntimeUsedKey marks that the approval was spent and a command
	// may have left; containerRuntimePreparedKey that the server confirmed the
	// result. Neither lets the setup itself start.
	containerRuntimeUsedKey     = "container_runtime_approval_used_at"
	containerRuntimePreparedKey = "container_runtime_prepared_at"
	// containerRuntimeContentsKey keeps what was visible before the change.
	containerRuntimeContentsKey = "container_runtime_contents_before"
)

// Reasons of a FirstSetupRefusal about Docker.
const (
	FirstSetupRuntimeUnknown  = "first_setup_container_runtime_unknown"
	FirstSetupRuntimeApproval = "first_setup_container_runtime_approval_required"
	FirstSetupRuntimeFailed   = "first_setup_container_runtime_failed"
	FirstSetupContentsChanged = "first_setup_server_contents_changed"
	FirstSetupContentsUnread  = "first_setup_server_contents_unread"
	FirstSetupToolsPending    = "first_setup_server_tools_pending"
	// The next ones changed nothing on the server they name.
	FirstSetupRuntimeUnsupported  = "first_setup_container_runtime_unsupported"
	FirstSetupRuntimeMasked       = "first_setup_container_runtime_masked"
	FirstSetupRuntimeBusy         = "first_setup_container_runtime_busy"
	FirstSetupRuntimeNotStarted   = "first_setup_container_runtime_not_started"
	FirstSetupPackagesInterrupted = "first_setup_package_manager_interrupted"
	FirstSetupRuntimeReconnect    = "first_setup_server_reconnect_required"
)

// What a refused first setup already did to the server.
const (
	firstSetupChangedYes     = "yes"
	firstSetupChangedUnknown = "unknown"
)

// FirstSetupRuntime is the measured state behind one approved preparation.
type FirstSetupRuntime struct {
	ServerID       string                          `json:"server_id"`
	ServerName     string                          `json:"server_name,omitempty"`
	State          string                          `json:"state"`
	OtherWorkloads containerruntime.OtherWorkloads `json:"other_workloads"`
	// Unfinished is the outcome of an earlier preparation that did not end
	// ready: parts of it can be on the server.
	Unfinished string `json:"unfinished,omitempty"`
}

// FirstSetupView is what the control plane knows about all servers of a setup.
type FirstSetupView struct {
	Installations []FirstSetupInstallation
	// Searched and Reported hold for every server that is asked about.
	Searched, Reported bool
	// Unknown is the reason of a container runtime nobody can judge.
	Unknown      string
	Runtime      []containerruntime.Approved
	RuntimeState []FirstSetupRuntime
	Contents     []string
	// Reconnect: a server whose Docker has to change cannot do that yet.
	Reconnect bool
	// MeasuredAfter holds, per server, the commands its look came after.
	MeasuredAfter map[string][]string
}

// ViewFirstSetup reads every server of the setup once.
func ViewFirstSetup(ctx context.Context, authority FirstSetupAuthority, target FirstSetupTarget) (FirstSetupView, error) {
	view := FirstSetupView{Searched: true, Reported: true, MeasuredAfter: map[string][]string{}}
	var asked []string
	for _, serverID := range target.ServerIDs {
		if serverID = strings.TrimSpace(serverID); serverID == "" || slices.Contains(asked, serverID) {
			continue
		}
		asked = append(asked, serverID)
		state, err := authority.FirstSetupState(ctx, target.TenantID, target.OwnerID, target.StackID, serverID)
		if err != nil {
			return FirstSetupView{}, err
		}
		if state.Unaffected {
			continue
		}
		view.add(serverID, state)
	}
	// The callers name the servers in different orders; the document must not
	// depend on that.
	slices.Sort(view.Contents)
	slices.SortFunc(view.Runtime, func(a, b containerruntime.Approved) int { return strings.Compare(a.ServerID, b.ServerID) })
	slices.SortFunc(view.RuntimeState, func(a, b FirstSetupRuntime) int { return strings.Compare(a.ServerID, b.ServerID) })
	return view, nil
}

func (v *FirstSetupView) add(serverID string, state FirstSetupState) {
	v.Searched, v.Reported = v.Searched && state.Searched, v.Reported && state.Reported
	v.Installations = append(v.Installations, state.Installations...)
	for _, ref := range state.Contents {
		v.Contents = append(v.Contents, serverID+"/"+ref)
	}
	v.MeasuredAfter[serverID] = state.MeasuredAfter
	changes := state.Runtime.Changes()
	switch {
	case state.Runtime.State == containerruntime.StateUnknown || state.Runtime.State == "" || (len(changes) > 0 && state.Runtime.Digest == ""):
		// A server that waiting cannot help outweighs one that is only silent.
		if v.Unknown == "" || v.Unknown == containerruntime.ReasonNotReported {
			v.Unknown = containerruntime.ReasonNotReported
			if state.Runtime.Reason != "" {
				v.Unknown = state.Runtime.Reason
			}
		}
	case len(changes) > 0:
		v.Reconnect = v.Reconnect || !state.Prepares
		v.Runtime = append(v.Runtime, containerruntime.Approved{ServerID: serverID, ObservedDigest: state.Runtime.Digest, Changes: changes})
		measured := FirstSetupRuntime{ServerID: serverID, ServerName: state.ServerName, State: state.Runtime.State, OtherWorkloads: state.Runtime.OtherWorkloads}
		if last := state.Runtime.LastPreparation; last != nil && last.Outcome != containerruntime.OutcomeReady {
			measured.Unfinished = last.Outcome
		}
		v.RuntimeState = append(v.RuntimeState, measured)
	}
}

// RuntimeReported tells a runtime that cannot be judged from one the Guard has
// not reported yet.
func (v FirstSetupView) RuntimeReported() bool {
	return v.Reported && v.Unknown != containerruntime.ReasonNotReported
}

// NeedsPreparation: Docker has to change and the state of every server is
// known. One document covers them all, never a part of them.
func (v FirstSetupView) NeedsPreparation() bool {
	return v.Reported && v.Unknown == "" && len(v.Runtime) > 0
}

// RuntimeRefusal is the refusal for a runtime nobody can judge or that its
// server cannot prepare, nil otherwise.
func (v FirstSetupView) RuntimeRefusal() *FirstSetupRefusal {
	if v.Unknown == "" {
		if v.Reconnect {
			return &FirstSetupRefusal{Reason: FirstSetupRuntimeReconnect, Retryable: true}
		}
		return nil
	}
	reason := FirstSetupRuntimeUnknown
	switch v.Unknown {
	case containerruntime.ReasonEngineUnsupported:
		reason = FirstSetupRuntimeUnsupported
	case containerruntime.ReasonEngineMasked:
		reason = FirstSetupRuntimeMasked
	case containerruntime.ReasonPreparationUnfinished:
		reason = FirstSetupRuntimeBusy
	case containerruntime.ReasonPackagesUnfinished:
		reason = FirstSetupPackagesInterrupted
	}
	return &FirstSetupRefusal{Reason: reason, Retryable: true, Cause: errors.New("container runtime: " + v.Unknown)}
}

// containerRuntimeChanges says what each change takes to undo. Packages stay;
// Docker can be stopped and kept from starting again.
func containerRuntimeChanges(runtime []containerruntime.Approved) []ApplicationHostChange {
	var changes []ApplicationHostChange
	for _, id := range []string{containerruntime.ChangeInstallEngine, containerruntime.ChangeInstallCompose, containerruntime.ChangeEnableEngine, containerruntime.ChangeStartEngine} {
		if !slices.ContainsFunc(runtime, func(a containerruntime.Approved) bool { return slices.Contains(a.Changes, id) }) {
			continue
		}
		back := "stays"
		if id == containerruntime.ChangeEnableEngine || id == containerruntime.ChangeStartEngine {
			back = "docker_off"
		}
		changes = append(changes, ApplicationHostChange{ID: id, Return: back})
	}
	return changes
}

// NewContainerRuntimeApproval is the document for preparing Docker, nil when
// nothing has to change. It never admits the setup itself.
func NewContainerRuntimeApproval(target FirstSetupTarget, view FirstSetupView, approveBy time.Time) *FirstSetupApproval {
	if len(view.Runtime) == 0 {
		return nil
	}
	servers := make([]string, 0, len(view.Runtime))
	for _, runtime := range view.Runtime {
		servers = append(servers, runtime.ServerID)
	}
	approval := newFirstSetupDocument(target, servers, view.Installations, approveBy)
	approval.ContainerRuntime, approval.ContainerRuntimeState = view.Runtime, view.RuntimeState
	approval.HostChanges, approval.Unchanged = containerRuntimeChanges(view.Runtime), []string{"accounts", "ssh_keys"}
	approval.Digest = approval.digest()
	return approval
}

// CheckContainerRuntimeApproval is CheckFirstSetupApproval for the preparation.
func CheckContainerRuntimeApproval(target FirstSetupTarget, view FirstSetupView, approved *FirstSetupApproval, now time.Time) *FirstSetupRefusal {
	if approved != nil && len(approved.ContainerRuntime) == 0 {
		approved = nil
	}
	return checkFirstSetupDocument(func(by time.Time) *FirstSetupApproval {
		return NewContainerRuntimeApproval(target, view, by)
	}, approved, FirstSetupRuntimeApproval, now)
}

// ContainerRuntimeApprovalUsed: a command may have reached the server.
func ContainerRuntimeApprovalUsed(result map[string]any) bool {
	return result[containerRuntimeUsedKey] != nil
}

// admitContainerRuntime runs before every other look at the host, because
// those need a readable Docker. It returns nil only when Docker is ready and,
// if this job prepared it, nothing new came into view.
func (r *deployRollout) admitContainerRuntime(ctx context.Context) error {
	if used, withdrawn := ApplicationConsentJobMarks(r.job.Snapshot().Result); withdrawn {
		return r.refuseFirstSetup(ctx, &FirstSetupRefusal{Reason: FirstSetupApprovalWithdrawn})
	} else if used || r.cfg.FirstSetup == nil {
		// The setup already began, or admitFirstSetup refuses without its sources.
		return nil
	}
	return r.refuseFirstSetup(ctx, r.checkContainerRuntime(ctx))
}

func (r *deployRollout) checkContainerRuntime(ctx context.Context) *FirstSetupRefusal {
	target, ok := r.firstSetupTarget()
	if !ok {
		return nil // admitFirstSetup refuses it.
	}
	marks := r.job.Snapshot().Result
	if marks[containerRuntimePreparedKey] != nil {
		return r.checkPreparedContents(ctx, target)
	}
	payload := r.job.Snapshot().Payload
	approved, err := readFirstSetupApproval(payload)
	if err != nil {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalChanged, Retryable: true, Cause: err}
	}
	resumed := ContainerRuntimeApprovalUsed(marks)
	if !resumed {
		view, refusal := r.awaitContainerRuntime(ctx, target)
		if refusal != nil {
			return refusal
		}
		if len(view.Runtime) == 0 {
			if approved != nil && len(approved.ContainerRuntime) > 0 {
				// Somebody else changed Docker since. What came up with it was
				// not part of the decision.
				return &FirstSetupRefusal{Reason: FirstSetupApprovalChanged, Retryable: true}
			}
			return nil
		}
		if refusal = r.approveContainerRuntime(ctx, &target, view, approved); refusal != nil {
			return refusal
		}
	} else if approved == nil || len(approved.ContainerRuntime) == 0 {
		return &FirstSetupRefusal{Reason: FirstSetupRuntimeFailed, Changed: firstSetupChangedUnknown, Cause: errors.New("the spent approval is no longer readable")}
	}
	// A restarted job asks for the same command again. The server runs it once
	// and answers with its receipt.
	if err := r.prepareContainerRuntime(ctx, approved.Digest, approved.ContainerRuntime); err != nil {
		return containerRuntimeRefusal(err, r.job.Snapshot().Result, resumed)
	}
	r.job.consentMu.Lock()
	err = r.job.persistConsentMark(ctx, r.q.executionSnapshotSyncer(), r.job.Snapshot(), containerRuntimePreparedKey, time.Now(), nil)
	r.job.consentMu.Unlock()
	if err != nil {
		return &FirstSetupRefusal{Reason: FirstSetupRuntimeFailed, Retryable: true, Changed: firstSetupChangedYes, Cause: err}
	}
	return r.checkPreparedContents(ctx, target)
}

// approveContainerRuntime admits the document, the owner's own login and once
// more the state, then spends the approval.
func (r *deployRollout) approveContainerRuntime(ctx context.Context, target *FirstSetupTarget, view FirstSetupView, approved *FirstSetupApproval) *FirstSetupRefusal {
	if refusal := r.bindFirstSetupTarget(ctx, target); refusal != nil {
		return refusal
	}
	if refusal := CheckContainerRuntimeApproval(*target, view, approved, time.Now().UTC()); refusal != nil {
		return refusal
	}
	if refusal := r.awaitIndependentAccess(ctx, r.cfg.FirstSetup, *target, approved); refusal != nil {
		return refusal
	}
	view, err := ViewFirstSetup(ctx, r.cfg.FirstSetup, *target)
	if err != nil {
		return &FirstSetupRefusal{Reason: FirstSetupInventoryUnverified, Retryable: true, Cause: err}
	}
	// A server that fell silent during the wait still shows its last state, and
	// with it the approved digest.
	if !view.Reported {
		return &FirstSetupRefusal{Reason: FirstSetupInventoryUnverified, Retryable: true, Cause: errFirstSetupNotSearched}
	}
	if refusal := view.RuntimeRefusal(); refusal != nil {
		return refusal
	}
	if len(view.Runtime) == 0 {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalChanged, Retryable: true}
	}
	if refusal := CheckContainerRuntimeApproval(*target, view, approved, time.Now().UTC()); refusal != nil {
		return refusal
	}
	return r.spendFirstSetupApproval(ctx, approved, containerRuntimeUsedKey, map[string]any{containerRuntimeContentsKey: view.Contents})
}

// awaitContainerRuntime waits a bounded time for the Guard's first report.
func (r *deployRollout) awaitContainerRuntime(ctx context.Context, target FirstSetupTarget) (FirstSetupView, *FirstSetupRefusal) {
	view, err := r.awaitFirstSetupView(ctx, target, FirstSetupView.RuntimeReported)
	switch {
	case err != nil:
		return view, &FirstSetupRefusal{Reason: FirstSetupInventoryUnverified, Retryable: true, Cause: err}
	case !view.Reported:
		return view, &FirstSetupRefusal{Reason: FirstSetupInventoryUnverified, Retryable: true, Cause: errFirstSetupNotSearched}
	}
	return view, view.RuntimeRefusal()
}

// checkPreparedContents reads the server again after Docker was prepared. The
// approval did not cover anything that only now came into view.
func (r *deployRollout) checkPreparedContents(ctx context.Context, target FirstSetupTarget) *FirstSetupRefusal {
	result := r.job.Snapshot().Result
	approved, err := readFirstSetupApproval(r.job.Snapshot().Payload)
	unread := func(cause error) *FirstSetupRefusal {
		return &FirstSetupRefusal{Reason: FirstSetupContentsUnread, Retryable: true, Changed: firstSetupChangedYes, Cause: cause}
	}
	if err != nil || approved == nil || len(approved.ContainerRuntime) == 0 {
		return unread(errors.Join(errors.New("the spent approval is no longer readable"), err))
	}
	// Each prepared server has to have looked after it finished exactly this
	// preparation.
	ready := func(view FirstSetupView) bool {
		return view.Searched && view.Reported && view.Unknown == "" && len(view.Runtime) == 0 &&
			!slices.ContainsFunc(approved.ContainerRuntime, func(server containerruntime.Approved) bool {
				return !slices.Contains(view.MeasuredAfter[server.ServerID], containerRuntimeCommandID(r.job.ID, approved.Digest, server))
			})
	}
	view, err := r.awaitFirstSetupView(ctx, target, ready)
	if err != nil || !ready(view) {
		return unread(errors.Join(errFirstSetupNotSearched, err))
	}
	known := stringListFromInterface(result[containerRuntimeContentsKey])
	if slices.ContainsFunc(view.Contents, func(ref string) bool { return !slices.Contains(known, ref) }) {
		return &FirstSetupRefusal{Reason: FirstSetupContentsChanged, Retryable: true, Changed: firstSetupChangedYes}
	}
	return nil
}

// awaitFirstSetupView asks each Guard once for a fresh look and waits until the
// view is enough or the time is up; the last view is returned either way.
func (r *deployRollout) awaitFirstSetupView(ctx context.Context, target FirstSetupTarget, enough func(FirstSetupView) bool) (FirstSetupView, error) {
	deadline := time.Now().Add(firstSetupInventoryWaitBudget)
	for requested := false; ; {
		view, err := ViewFirstSetup(ctx, r.cfg.FirstSetup, target)
		if (err == nil && enough(view)) || !time.Now().Before(deadline) {
			return view, err
		}
		if !requested && r.cfg.RequestHostInventory != nil {
			requested = true
			for _, serverID := range target.ServerIDs {
				// A failed request leaves the wait to the routine inventory.
				_ = r.cfg.RequestHostInventory(ctx, target.TenantID, serverID, target.StackID, deadline)
			}
		}
		if !waitFirstSetup(ctx) {
			return view, ctx.Err()
		}
	}
}

// containerRuntimeRefusal keeps apart what surely changed nothing, what did and
// what nobody can say. With several servers an earlier one may already be
// prepared when the next refuses, so its receipt counts as well. A resumed job
// may have sent the command before: without a receipt its first run is open,
// whatever the server says now.
func containerRuntimeRefusal(err error, result map[string]any, resumed bool) *FirstSetupRefusal {
	refusal := &FirstSetupRefusal{Reason: FirstSetupRuntimeFailed, Retryable: true, Changed: firstSetupChangedUnknown, Cause: err}
	var failed *ContainerRuntimeError
	if !errors.As(err, &failed) {
		return refusal
	}
	var missing *agentcontrol.MissingCapabilityError
	reconnect := errors.As(err, &missing) // Refused before it left for the server.
	switch {
	case failed.Changed == ContainerRuntimeChangedYes:
		refusal.Changed = firstSetupChangedYes
	case failed.Changed == ContainerRuntimeChangedNo || reconnect:
		refusal.Changed = ""
		if receipts, _ := result[ContainerRuntimeReceiptsField].(map[string]any); len(receipts) > 0 {
			refusal.Changed = firstSetupChangedYes
		} else if resumed {
			refusal.Changed = firstSetupChangedUnknown
		}
		switch failed.Reason {
		case "runtime_preparation_running":
			refusal.Reason = FirstSetupRuntimeBusy
		case "package_manager_interrupted":
			refusal.Reason = FirstSetupPackagesInterrupted
		default:
			switch {
			case reconnect:
				refusal.Reason = FirstSetupRuntimeReconnect
			case refusal.Changed == firstSetupChangedUnknown:
				// Failed: look at the server first.
			case failed.Reason == "runtime_changed" || failed.Reason == "runtime_not_approved":
				refusal.Reason = FirstSetupApprovalChanged
			case failed.Reason == "runtime_unknown":
				refusal.Reason = FirstSetupRuntimeUnknown
			default:
				refusal.Reason = FirstSetupRuntimeNotStarted
			}
		}
	}
	return refusal
}
