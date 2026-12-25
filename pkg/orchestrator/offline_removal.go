package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// Reason codes of a refused offline removal. They are the contract callers
// branch on; the destroy route returns them as `reason_code`.
const (
	// ReasonServerAbsenceConfirmationRequired: a server holding the stack's
	// port claims is offline and the request did not say it is gone.
	ReasonServerAbsenceConfirmationRequired = "server_absence_confirmation_required"
	// ReasonOfflineRemovalInvalid: the confirmation is empty, repeats or names
	// a server this stack does not hold port claims on.
	ReasonOfflineRemovalInvalid = "offline_removal_confirmation_invalid"
	// ReasonOfflineRemovalUnconfirmed: an offline server was left out.
	ReasonOfflineRemovalUnconfirmed = "offline_removal_unconfirmed_server"
	// ReasonOfflineRemovalServerOnline: a confirmed server reported recently,
	// so it is not provably gone; the normal removal runs on its node.
	ReasonOfflineRemovalServerOnline = "offline_removal_server_online"
	// ReasonOfflineRemovalProviderOperated: a confirmed server is leased or
	// operated by kombify or a provider; provider read-back proves its absence.
	ReasonOfflineRemovalProviderOperated = "offline_removal_provider_operated"
	// ReasonOfflineRemovalNoCustody: no approved agent of this stack holds the
	// server, and it was not detached or another agent is still connected.
	ReasonOfflineRemovalNoCustody = "offline_removal_server_not_bound"
	// ReasonOfflineRemovalUnavailable: the server authority is not configured.
	ReasonOfflineRemovalUnavailable = "offline_removal_unavailable"
)

// OfflineRemovalRequest is the owner's statement, made with a destroy request,
// that the named servers no longer exist. It is evidence, not authority: the
// control plane still proves each server offline and owner-operated.
type OfflineRemovalRequest struct {
	ConfirmServerIDs []string
	// ReleaseAddress gives up the address a home on a detached server would
	// keep: the owner says that this server no longer exists either.
	ReleaseAddress bool
}

// OfflineServerAuthority reads the canonical server projection and ends the
// custody of a server the owner confirmed gone. *controlplane.PostgresStore
// satisfies it; without it no removal can be classified offline.
type OfflineServerAuthority interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
	controlplane.AbsentOwnerServerRetirer
}

// OfflineServerSummary names one offline server in a refusal.
type OfflineServerSummary struct {
	ID                  string     `json:"id"`
	Name                string     `json:"name"`
	LastHeartbeatAt     *time.Time `json:"last_heartbeat_at,omitempty"`
	HeartbeatAgeSeconds int64      `json:"heartbeat_age_seconds"`
	// Disconnected: the owner detached this server; what runs on it goes on.
	Disconnected bool `json:"disconnected,omitempty"`
}

// OfflineRemovalError is a destroy admission refusal about servers that are,
// or may not be, gone. Servers lists those the code is about.
type OfflineRemovalError struct {
	Code    string
	Servers []OfflineServerSummary
	Message string
	// KeepsAddress: the home's own server was detached before, so removing the
	// entry leaves the home there its own kombify.me address, which still counts
	// for the person. CanReleaseAddress: this installation can give it up.
	KeepsAddress, CanReleaseAddress bool
}

func (e *OfflineRemovalError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// offlineRemovalServerIDs returns the distinct servers holding the stack's port
// claims, sorted.
func offlineRemovalServerIDs(snapshot portinventory.TeardownSnapshot) []string {
	seen := make(map[string]struct{}, len(snapshot.Generations))
	ids := make([]string, 0, len(snapshot.Generations))
	for _, generation := range snapshot.Generations {
		if _, exists := seen[generation.ServerID]; exists {
			continue
		}
		seen[generation.ServerID] = struct{}{}
		ids = append(ids, generation.ServerID)
	}
	sort.Strings(ids)
	return ids
}

// offlineRemovalEvidence decides, for one destroy of a local stack, which of the
// servers holding its port claims are provably gone, and records the owner's
// confirmation for them.
//
// A server is a candidate only when the control plane itself can say nobody
// else vouches for it: no lease, not kombify- or provider-operated, and its
// Guard silent beyond the stale-heartbeat window, recomputed here from the last
// heartbeat. A connected node therefore always keeps the normal removal on its
// node, and a leased or provider-operated server never takes the owner's word:
// its absence is proven by provider-control read-back on the managed path. An
// offline candidate without the owner's exact confirmation refuses the destroy
// with the servers to confirm; a confirmation naming any other server refuses
// it too. The returned evidence is nil when no server is offline.
//
// modern is a Modern Homelab's teardown, nil for every other kit: its bound
// nodes are classified too when they hold no port claims, and a node whose
// custody already ended needs no confirmation.
//
// carried is the evidence an earlier admission of the same deletion recorded
// (nil at the request): a server it confirmed whose custody has ended since,
// because that deletion retired it, has no approved agent left and stays
// confirmed with the agent the evidence names.
func (o *Orchestrator) offlineRemovalEvidence(ctx context.Context, stack *orchestratorStack, snapshot portinventory.TeardownSnapshot, request *OfflineRemovalRequest, carried *jobs.OfflineRemovalEvidence, modern *modernTeardown) (*jobs.OfflineRemovalEvidence, error) {
	serverIDs := offlineRemovalServerIDs(snapshot)
	for _, serverID := range modern.serverIDs() {
		if !slices.Contains(serverIDs, serverID) {
			serverIDs = append(serverIDs, serverID)
		}
	}
	sort.Strings(serverIDs)
	if o.offlineServers == nil {
		if request != nil {
			return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalUnavailable,
				Message: "server absence cannot be verified right now; retry shortly"}
		}
		return nil, nil
	}
	now := o.now().UTC()
	approved, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return nil, fmt.Errorf("read the approved agents of the stack: %w", err)
	}

	type classified struct {
		summary  OfflineServerSummary
		evidence jobs.OfflineRemovalServerEvidence
	}
	offline := map[string]classified{}
	retired := map[string]classified{}
	providerOperated := map[string]struct{}{}
	online := map[string]struct{}{}
	for _, serverID := range serverIDs {
		server, readErr := o.offlineServers.GetServerRuntime(ctx, stack.tenantID, serverID)
		if readErr != nil {
			return nil, fmt.Errorf("read server %s before destroy: %w", serverID, readErr)
		}
		if strings.TrimSpace(server.OwnerSubjectID) != stack.ownerID {
			return nil, fmt.Errorf("server %s does not belong to the owner of stack %s", serverID, stack.id)
		}
		switch checkErr := controlplane.CheckOwnerServerAbsentEligible(*server, now); {
		case checkErr == nil:
			agentID := strings.TrimSpace(server.WorkerID)
			if evidence, ok := carriedRetiredServer(carried, *server); ok {
				retired[serverID] = classified{summary: summarizeOfflineServer(*server, now), evidence: evidence}
				continue
			}
			owned := stackOwnsServerAgent(approved, serverID, agentID)
			if modern != nil && !owned && serverCustodyEnded(*server) && agentID != "" {
				// A Modern Homelab's other node may still be connected; any
				// other agent of the stack may be this machine, enrolled again.
				if hasAgentOutside(approved, serverIDs) {
					return nil, errAnotherServerConnected()
				}
				// Its custody already ended (the owner detached it, or an
				// earlier deletion retired it): nothing can reach it any
				// more, so it needs no confirmation and its retirement only
				// replays.
				item := classified{summary: summarizeOfflineServer(*server, now)}
				item.evidence = offlineServerEvidence(*server, item.summary)
				retired[serverID] = item
				continue
			}
			// A detach revokes the agent, so a detached server has no approved
			// agent and no custody left to end; its port claims still name it. It
			// counts as gone only while no agent of the stack is left: a connected
			// one may be the same machine, enrolled again and still running the
			// workloads.
			detached := agentID != "" && controlplane.OwnerServerCustodyEnded(*server)
			if detached && len(approved) > 0 {
				return nil, errAnotherServerConnected()
			}
			if !detached && !owned {
				return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalNoCustody,
					Servers: []OfflineServerSummary{summarizeOfflineServer(*server, now)},
					Message: "no approved agent of this stack holds the server, so its custody cannot end"}
			}
			item := classified{summary: summarizeOfflineServer(*server, now)}
			item.evidence = offlineServerEvidence(*server, item.summary)
			offline[serverID] = item
		case errors.Is(checkErr, controlplane.ErrServerAbsenceUnsupported):
			providerOperated[serverID] = struct{}{}
		default:
			online[serverID] = struct{}{}
		}
	}

	silent := make([]jobs.OfflineRemovalServerEvidence, 0, len(offline)+len(retired))
	for _, group := range []map[string]classified{offline, retired} {
		for _, item := range group {
			silent = append(silent, item.evidence)
		}
	}
	keepsAddress := (jobs.OfflineRemovalEvidence{Servers: silent}).HomeDisconnected(snapshot) && jobs.HoldsOwnHomeAddress(stack.config)
	_, enrolled := meenrollment.FromStackConfig(stack.config)
	canReleaseAddress := keepsAddress && enrolled && o.addressEnrollment != nil
	if request != nil && request.ReleaseAddress && keepsAddress && !canReleaseAddress {
		return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalInvalid,
			Message: "this installation cannot give up the kombify.me address of this home; its server or a mail from kombify.me can"}
	}

	if request == nil {
		if len(offline) == 0 {
			return retiredOnlyEvidence(stack, now, serverIDs, func(serverID string) (jobs.OfflineRemovalServerEvidence, bool) {
				item, ok := retired[serverID]
				return item.evidence, ok
			})
		}
		summaries := make([]OfflineServerSummary, 0, len(offline))
		for _, serverID := range serverIDs {
			if item, exists := offline[serverID]; exists {
				summaries = append(summaries, item.summary)
			}
		}
		return nil, &OfflineRemovalError{Code: ReasonServerAbsenceConfirmationRequired, Servers: summaries,
			KeepsAddress: keepsAddress, CanReleaseAddress: canReleaseAddress,
			Message: "a server of this stack is offline; if it no longer exists, confirm it by its id to remove the stack without it"}
	}

	confirmed := make(map[string]struct{}, len(request.ConfirmServerIDs))
	for _, raw := range request.ConfirmServerIDs {
		serverID := strings.TrimSpace(raw)
		if serverID == "" {
			return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalInvalid, Message: "confirm_server_ids contains an empty server id"}
		}
		if _, repeated := confirmed[serverID]; repeated {
			return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalInvalid, Message: "confirm_server_ids repeats a server id"}
		}
		confirmed[serverID] = struct{}{}
	}
	if len(confirmed) == 0 {
		return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalInvalid, Message: "confirm_server_ids must name every offline server"}
	}
	known := make(map[string]struct{}, len(serverIDs))
	for _, serverID := range serverIDs {
		known[serverID] = struct{}{}
	}
	for serverID := range confirmed {
		if _, held := known[serverID]; !held {
			return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalInvalid, Message: "a confirmed server holds no port claims of this stack"}
		}
		if _, provider := providerOperated[serverID]; provider {
			return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalProviderOperated,
				Message: "a confirmed server is leased or provider-operated; its provider proves its absence"}
		}
		if _, reachable := online[serverID]; reachable {
			return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalServerOnline,
				Message: "a confirmed server reported within the last few minutes or has not reported yet, so it is not provably offline; the stack is removed through its node"}
		}
	}
	missing := make([]OfflineServerSummary, 0)
	servers := make([]jobs.OfflineRemovalServerEvidence, 0, len(offline))
	for _, serverID := range serverIDs {
		if item, exists := retired[serverID]; exists {
			servers = append(servers, item.evidence)
			continue
		}
		item, exists := offline[serverID]
		if !exists {
			continue
		}
		if _, ok := confirmed[serverID]; !ok {
			missing = append(missing, item.summary)
			continue
		}
		servers = append(servers, item.evidence)
	}
	if len(missing) > 0 {
		return nil, &OfflineRemovalError{Code: ReasonOfflineRemovalUnconfirmed, Servers: missing,
			KeepsAddress: keepsAddress, CanReleaseAddress: canReleaseAddress,
			Message: "every offline server of the stack must be confirmed"}
	}
	evidence, evidenceErr := jobs.NewOfflineRemovalEvidence(stack.id, stack.tenantID, stack.ownerID, now, servers)
	if evidenceErr != nil {
		return nil, evidenceErr
	}
	return &evidence, nil
}

// precheckOfflineRemoval answers, without side effects, the refusals that
// depend only on the state of the stack's servers and on the owner's
// confirmation. It runs before the destroy cancels the stack's pending work, so
// a refused request leaves every job as it was; the same classification runs
// again on the authoritative snapshot once the stack is quiet. A confirmation
// that has no server to apply to is refused too, never silently ignored.
func (o *Orchestrator) precheckOfflineRemoval(ctx context.Context, stack *orchestratorStack, managed bool, request *OfflineRemovalRequest, busy bool) error {
	nothingToConfirm := func(message string) error {
		return &OfflineRemovalError{Code: ReasonOfflineRemovalInvalid, Message: message}
	}
	if managed || o.cfg.PortInventory == nil {
		if request != nil {
			return nothingToConfirm("this stack has no owner server to confirm; its infrastructure is removed through its provider")
		}
		return nil
	}
	snapshot, err := o.cfg.PortInventory.SnapshotForTeardown(ctx, portinventory.TeardownSnapshotRequest{
		TenantID: stack.tenantID, OwnerSubjectID: stack.ownerID, KitDeploymentID: stack.id,
	})
	if err == nil {
		err = portinventory.ValidateTeardownSnapshot(snapshot)
	}
	if err != nil {
		// The authoritative snapshot below reports it.
		return nil
	}
	modern, modernErr := o.modernTeardownAdmission(ctx, stack, snapshot)
	var modernRefusal *ModernTeardownRefusal
	if errors.As(modernErr, &modernRefusal) && !busy {
		return modernErr
	}
	if modernErr != nil {
		// The authoritative admission reports it: below, or, while another
		// operation of the stack runs, the job's own when it holds the stack.
		modern = nil
	}
	if len(snapshot.Generations) == 0 && modern == nil {
		if request != nil {
			return nothingToConfirm("no server of this stack holds port claims, so there is nothing to confirm")
		}
		return nil
	}
	offline, classifyErr := o.offlineRemovalEvidence(ctx, stack, snapshot, request, nil, modern)
	var refusal *OfflineRemovalError
	if errors.As(classifyErr, &refusal) {
		return classifyErr
	}
	if classifyErr == nil && !busy {
		if guardErr := o.refuseOutdatedGuards(ctx, stack, modern, offlineGone(offline)); errors.As(guardErr, &modernRefusal) {
			return guardErr
		}
		if applyErr := refuseUnremovableCloudApps(modern, offlineGone(offline)); applyErr != nil {
			return applyErr
		}
	}
	return nil
}

// errAnotherServerConnected refuses a deletion that would count a detached
// server as gone while another agent of the stack is still connected.
func errAnotherServerConnected() error {
	return &OfflineRemovalError{Code: ReasonOfflineRemovalNoCustody,
		Message: "Another server still belongs to this home. Detach it first, then delete the home."}
}

// hasAgentOutside reports an approved agent on a server not in serverIDs.
func hasAgentOutside(approved []stackKitLifecycleAgentBinding, serverIDs []string) bool {
	return slices.ContainsFunc(approved, func(binding stackKitLifecycleAgentBinding) bool {
		return !slices.Contains(serverIDs, binding.ServerID)
	})
}

// retiredOnlyEvidence is the evidence of a deletion none of whose servers
// needs the owner's confirmation: only servers whose custody already ended.
func retiredOnlyEvidence(stack *orchestratorStack, now time.Time, serverIDs []string, retired func(string) (jobs.OfflineRemovalServerEvidence, bool)) (*jobs.OfflineRemovalEvidence, error) {
	servers := make([]jobs.OfflineRemovalServerEvidence, 0)
	for _, serverID := range serverIDs {
		if evidence, ok := retired(serverID); ok {
			servers = append(servers, evidence)
		}
	}
	if len(servers) == 0 {
		return nil, nil
	}
	evidence, err := jobs.NewOfflineRemovalEvidence(stack.id, stack.tenantID, stack.ownerID, now, servers)
	if err != nil {
		return nil, err
	}
	return &evidence, nil
}

// carriedRetiredServer is the carried evidence of a server whose custody
// ended after the earlier admission confirmed it gone.
func carriedRetiredServer(carried *jobs.OfflineRemovalEvidence, server controlplane.ServerRuntime) (jobs.OfflineRemovalServerEvidence, bool) {
	if carried == nil || !serverCustodyEnded(server) {
		return jobs.OfflineRemovalServerEvidence{}, false
	}
	for _, item := range carried.Servers {
		if item.ServerID == server.ID {
			return item, true
		}
	}
	return jobs.OfflineRemovalServerEvidence{}, false
}

// serverCustodyEnded reports a server whose Guard custody is over: retired
// after a confirmed absence, detached by its owner or being decommissioned.
// Nothing can be sent to it any more.
func serverCustodyEnded(server controlplane.ServerRuntime) bool {
	return serverregistry.HasDecommissionIntent(serverregistry.LifecycleState(strings.TrimSpace(server.LifecycleState))) ||
		serverregistry.ConnectionState(strings.TrimSpace(server.ConnectionState)) == serverregistry.ConnectionRevoked
}

// offlineGone is the set of servers the evidence confirms gone.
func offlineGone(evidence *jobs.OfflineRemovalEvidence) map[string]struct{} {
	gone := map[string]struct{}{}
	if evidence != nil {
		for _, server := range evidence.Servers {
			gone[server.ServerID] = struct{}{}
		}
	}
	return gone
}

// disconnectAgentBestEffort never lets the hub's removal of an agent take the
// destroy job (and the process it runs in) down: the server's credentials are
// already revoked, so a failure or panic here leaves nothing that can act. It
// returns the recovered panic value, or nil.
func disconnectAgentBestEffort(disconnect func(string) error, agentID string) (recovered any) {
	defer func() { recovered = recover() }()
	_ = disconnect(agentID)
	return nil
}

func stackOwnsServerAgent(approved []stackKitLifecycleAgentBinding, serverID, workerID string) bool {
	if workerID == "" {
		return false
	}
	for _, binding := range approved {
		if binding.ServerID == serverID && binding.WorkerID == workerID {
			return true
		}
	}
	return false
}

func summarizeOfflineServer(server controlplane.ServerRuntime, now time.Time) OfflineServerSummary {
	summary := OfflineServerSummary{
		ID:   server.ID,
		Name: firstNonEmptyString(server.DisplayName, server.Name, server.ID),

		Disconnected: controlplane.OwnerDisconnectedServer(server),
	}
	if server.LastHeartbeatAt != nil && !server.LastHeartbeatAt.IsZero() {
		at := server.LastHeartbeatAt.UTC()
		summary.LastHeartbeatAt = &at
		if age := now.Sub(at); age > 0 {
			summary.HeartbeatAgeSeconds = int64(age / time.Second)
		}
	}
	return summary
}

// offlineServerEvidence is what a removal records about a server it does not
// ask any more.
func offlineServerEvidence(server controlplane.ServerRuntime, summary OfflineServerSummary) jobs.OfflineRemovalServerEvidence {
	return jobs.OfflineRemovalServerEvidence{
		ServerID: server.ID, AgentID: strings.TrimSpace(server.WorkerID), ConnectionState: strings.TrimSpace(server.ConnectionState),
		LastHeartbeatAt: server.LastHeartbeatAt, HeartbeatAgeSeconds: summary.HeartbeatAgeSeconds,
		ServerRevision: server.Revision, OwnerDisconnected: summary.Disconnected,
	}
}

// offlineServerWalletTimeout bounds the Wallet call that follows the tombstone.
const offlineServerWalletTimeout = 10 * time.Second

// ConfigureOfflineServerDisconnect late-binds the gRPC hub's agent removal,
// which an owner's detach also runs once custody has ended. Without it a retired
// server's agent is only refused at its next call.
func (o *Orchestrator) ConfigureOfflineServerDisconnect(disconnect func(agentID string) error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.offlineDisconnect = disconnect
}

// retireOfflineServer ends the custody of one server the destroy job's evidence
// names, as an owner's detach does. The store re-checks, in its own transaction
// and on database time, that the server is still offline; a server that came
// back stops the removal. After the tombstone the agent is disconnected and the
// owner's Wallet withdraws the node, marking the items it held for rotation: a
// Wallet that cannot answer is an error, so the destroy fails with its claims
// retained and a retry repeats the withdrawal.
func (o *Orchestrator) retireOfflineServer(ctx context.Context, request jobs.OfflineServerRetireRequest) (jobs.OfflineServerRetireResult, error) {
	if o == nil || o.offlineServers == nil {
		return jobs.OfflineServerRetireResult{}, errors.New("offline server authority is not configured")
	}
	receipt, err := o.offlineServers.RetireAbsentOwnerServer(ctx, controlplane.AbsentOwnerServerRetireRequest{
		TenantID: request.TenantID, OwnerSubjectID: request.OwnerID,
		ServerID: request.ServerID, AgentID: request.AgentID, EvidenceRef: request.JobID,
	})
	if err != nil {
		return jobs.OfflineServerRetireResult{}, err
	}
	o.mu.RLock()
	disconnect := o.offlineDisconnect
	o.mu.RUnlock()
	if disconnect != nil && receipt != nil {
		// Custody has ended, so a failed disconnect leaves nothing that can act.
		if recovered := disconnectAgentBestEffort(disconnect, receipt.AgentID); recovered != nil {
			o.log.Error("offline_removal_agent_disconnect_panic", "agent_id", receipt.AgentID, "panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
		}
	}
	if !o.kombifyWallet.Enabled() {
		return jobs.OfflineServerRetireResult{WalletState: "not_configured"}, nil
	}
	walletCtx, cancel := context.WithTimeout(ctx, offlineServerWalletTimeout)
	defer cancel()
	withdrawn, err := o.kombifyWallet.HostWithdraw(walletCtx, request.OwnerID, request.AgentID)
	if err != nil {
		return jobs.OfflineServerRetireResult{}, fmt.Errorf("withdraw the server from the owner's Wallet: %w", err)
	}
	return jobs.OfflineServerRetireResult{
		WalletState: "recorded", TargetsRemoved: withdrawn.TargetsRemoved, ItemsNeedRotation: withdrawn.NeedsRotation,
	}, nil
}
