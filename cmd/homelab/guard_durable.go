package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// enableGuardDurableOperations switches the typed command path to the
// journaled, bound and acknowledged protocol.
// It shares the state directory that holds the Guard's host identity.
func enableGuardDurableOperations(root *os.Root, client *httpguard.Client, reconciler stackKitReconciler, log *slog.Logger) {
	client.EnableDurableOperations(httpguard.DurableOptions{
		CustodyRoot: root,
		Journal:     journal.Options{},
		Reconciler:  reconciler,
		ObserveRun:  reconciler.observeRun,
		ObserveProcess: func(ctx context.Context, record func(httpguard.ProcessRecord)) context.Context {
			return agentpkg.WithProcessObserver(ctx, func(p agentpkg.ProcessRef) {
				record(httpguard.ProcessRecord{PID: p.PID, PGID: p.PGID, StartTicks: p.StartTicks})
			})
		},
	})
	log.Info("guard_durable_operations_enabled", "state_dir", root.Name())
}

// householdObserver reads the household identities of the node workspace
// through the pinned StackKits CLI (`stackkit user list`), read-only.
type householdObserver interface {
	HouseholdList(ctx context.Context) (guardexec.Observation, error)
}

// identityResumer unpauses the identity runtime an interrupted recovery command
// left paused (`stackkit break-glass resume`).
type identityResumer interface {
	ResumeIdentityRuntime(ctx context.Context) (guardexec.Observation, error)
}

// recoveryResumeRetry is short because nobody can sign in meanwhile.
const recoveryResumeRetry = 15 * time.Second

// stackKitReconciler is the observation oracle of the typed StackKits actions.
// It only reads, except that it cleans up after an interrupted recovery command
// (reconcileOwnerRecovery) and lets an interrupted backup start its applications
// again (interruptedBackups): an UPGRADE is settled by the home's record of its last change, the update of an
// application by the Guard's own attempt to take it back, APPLY is checked with the pinned CLI's verify, the steps of a
// setup are sent again by the next setup (reconcileSetup), an application
// connector with its verify, a home graph sync by idempotent re-issue, and the household identity mutations with the
// household list, and a start, stop or restart by what the service it names does
// now. Every other mutating action has no safe oracle and is escalated to an
// operator.
type stackKitReconciler struct {
	executor  currentStackKitCommandExecutor
	household householdObserver
	backups   *interruptedBackups
	// observeRun looks at the one service, container or unit a start, stop or
	// restart names.
	observeRun func(context.Context, httpguard.RunTarget) (httpguard.ServiceRun, error)
}

func (r stackKitReconciler) Reconcile(ctx context.Context, request httpguard.ReconcileRequest) httpguard.ReconcileOutcome {
	switch request.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_REMOVE.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_UPDATE_APPS.String():
		return r.reconcileHousehold(ctx, request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_HOME_GRAPH_SYNC.String():
		// A lost acknowledgement can reissue the original document. The
		// node checks the installation and revision before writes. A later
		// binding cannot consume this result or its waiting actions.
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "home_graph_sync_reissue_idempotent"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_REMOVE.String():
		// Re-issuing is the command's own effect: an unchanged link request
		// changes nothing, a removal of an absent link removes nothing, and the
		// Guard reach reconciler delivers the current request again.
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "agent_link_reissue_idempotent"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW.String():
		// Each step reads what the home holds before it acts, so a repeated one
		// goes on where the lost one ended.
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "home_address_starts_again"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE.String():
		// StackKits keeps an open change on record: the same step goes on with it,
		// and one that is done answers so.
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "home_reach_change_goes_on"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE.String():
		// The receipt in the inventory says what an interrupted preparation did.
		// Nothing is sent again: the next one needs an approval of the state
		// measured then.
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "container_runtime_measured_again"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE.String():
		// A restore begins again from the start on the same server, and refuses a
		// server whose home is already back. A repeated command opens nothing:
		// its one-time key is gone.
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "home_restore_starts_again"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_WRITE.String():
		return r.reconcileOwnerRecovery(ctx, request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON.String():
		// Closing an operation that is closed changes nothing, so it may be asked
		// for again.
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "restore_abandonment_repeats"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR.String():
		// StackKits reads the application before it writes: what an interrupted
		// setup has set is current for the next one, which the owner asks for.
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "application_tailoring_repeats"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWN_APPLICATION.String():
		// A read changed nothing, and StackKits removes what is left of an
		// interrupted trial before the next one or the next change of an own
		// application. Every other step stays open like any change without an oracle.
		if stackkitcommand.OwnApplicationStepKeepsNothing(strings.TrimPrefix(request.Hint.OwnApplicationOperation, "own-application.")) {
			return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "own_application_trial_or_read_repeats"}
		}
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "no_reconciliation_oracle_for_action"}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN.String():
		return r.backups.reconcile(ctx, request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE.String():
		return r.backups.reconcileUpgrade(ctx, request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE.String():
		return r.backups.reconcileChange(ctx, request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE.String():
		return r.backups.reconcileApplicationUpdate(request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_INIT.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADDRESS_BIND.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_GENERATE.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_MONITORING_RECONCILE.String():
		return r.backups.reconcileSetup(ctx, request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION.String(),
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION.String():
		return httpguard.ReconcileServiceRun(ctx, request, r.observeRun)
	}

	// Only a fresh signed observation can settle a connector operation.
	// The daemon cannot issue that authority to its own executor.
	if request.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR.String() ||
		request.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY.String() {
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "awaiting_signed_connector_observation"}
	}
	if request.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY.String() ||
		request.Hint.Release == nil || strings.TrimSpace(request.Hint.WorkingDirectory) == "" {
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "no_reconciliation_oracle_for_action"}
	}
	verify := &agentpb.StackKitCommand{
		CommandId:        request.CommandID + "-reconcile",
		Operation:        agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY,
		WorkingDirectory: request.Hint.WorkingDirectory,
		SpecPath:         request.Hint.SpecPath,
		// Names the home the interrupted command was sent to.
		StackkitInstanceId: request.Hint.InstanceID,
		Release:            request.Hint.Release,
		Offline:            request.Hint.Offline,
		TimeoutSeconds:     300,
	}
	result := r.executor.Execute(ctx, verify)
	if result != nil && result.Success {
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionObservedConverged, Reason: "verify_observed_desired_state"}
	}
	return r.backups.reconcileSetup(ctx, request)
}

// reconcileOwnerRecovery first unpauses what the interrupted command may have
// left paused. Until that succeeded the outcome stays open under its own name
// and is tried again; then nothing is sent again, because the Owner may start
// all three commands anew. A setup without a confirmation only leaves a
// recovery that counts as not ready, the node refuses the same setup attempt
// twice and any setup after a confirmed one, and a confirmation opens only its
// own setup.
func (r stackKitReconciler) reconcileOwnerRecovery(ctx context.Context, request httpguard.ReconcileRequest) httpguard.ReconcileOutcome {
	paused := httpguard.ReconcileOutcome{
		Resolution: guardbinding.ResolutionEscalated, Reason: stackkitcommand.OwnerRecoveryRuntimePaused, RetryAfter: recoveryResumeRetry,
	}
	resumer, ok := r.household.(identityResumer)
	if !ok {
		return paused
	}
	observation, err := resumer.ResumeIdentityRuntime(ctx)
	if err != nil || !observation.Supported || observation.ExitCode != 0 || !stackkitcommand.OwnerRecoveryResumed(observation.Stdout) ||
		filepath.Clean(strings.TrimSpace(request.Hint.WorkingDirectory)) != observation.Workspace {
		return paused
	}
	return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "owner_recovery_repeatable"}
}

// reconcileHousehold settles an interrupted household identity mutation after
// a fresh read of the node's household list. A list that cannot be read, or a
// command that did not run in the observed workspace, stays escalated.
//
//   - HOUSEHOLD_PROJECT resolves not_applied. A projection never repeats an
//     uncertain provider effect when it runs again: it is bound to its
//     owner/person key and a monotonic revision, persists that revision before
//     any provider call, keeps signed custody of the member's provider subject
//     and recovers an uncertain creation or deletion only by that subject's
//     readback. Re-issuing any revision is therefore safe, and the household
//     worker re-sends the current one. The list cannot prove a projection
//     applied (it shows no subject, key or revision), so nothing is claimed
//     converged from it.
//   - HOUSEHOLD_UPDATE_APPS and HOUSEHOLD_REMOVE act on a username. Without the
//     recorded username the outcome stays escalated. An app update sets the
//     whole grant: an observed grant equal to the desired one is converged,
//     anything else is not applied and safe to re-issue. A removal is converged
//     when the member is absent; a present member is not removed yet, and
//     removing it again is the command's own effect.
func (r stackKitReconciler) reconcileHousehold(ctx context.Context, request httpguard.ReconcileRequest) httpguard.ReconcileOutcome {
	escalate := func(reason string) httpguard.ReconcileOutcome {
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: reason}
	}
	if r.household == nil {
		return escalate("household_observation_unavailable")
	}
	observation, err := r.household.HouseholdList(ctx)
	if err != nil || !observation.Supported || observation.ExitCode != 0 || observation.Workspace == "" {
		return escalate("household_list_unavailable")
	}
	if filepath.Clean(strings.TrimSpace(request.Hint.WorkingDirectory)) != observation.Workspace {
		return escalate("household_command_workspace_not_observed")
	}
	members, ok := parseHouseholdList(observation.Stdout)
	if !ok {
		return escalate("household_list_unreadable")
	}
	if request.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT.String() {
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "household_projection_custody_makes_reissue_safe"}
	}
	username := strings.TrimSpace(request.Hint.HouseholdUsername)
	if username == "" {
		return escalate("household_command_member_not_recorded")
	}
	member, present := members[username]
	converged := !present
	if request.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_UPDATE_APPS.String() {
		converged = present && householdAppsMatch(member.Apps, request.Hint.HouseholdAppsSet, request.Hint.HouseholdApps)
	}
	if converged {
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionObservedConverged, Reason: "household_list_observed_desired_member_state"}
	}
	return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "household_desired_state_not_observed_reissue_converges"}
}

// householdMember is one row of `stackkit user list --json`. Apps is "all" or
// the list of granted apps.
type householdMember struct {
	Username string          `json:"username"`
	Apps     json.RawMessage `json:"apps"`
}

// parseHouseholdList reads the household list result. Anything but a
// successful result with a user list of distinct usernames is unreadable.
func parseHouseholdList(stdout []byte) (map[string]householdMember, bool) {
	var result struct {
		Status string `json:"status"`
		Data   *struct {
			Users []householdMember `json:"users"`
		} `json:"data"`
	}
	if json.Unmarshal(stdout, &result) != nil || result.Status != "success" || result.Data == nil || result.Data.Users == nil {
		return nil, false
	}
	members := make(map[string]householdMember, len(result.Data.Users))
	for _, member := range result.Data.Users {
		if _, duplicate := members[member.Username]; duplicate || strings.TrimSpace(member.Username) == "" {
			return nil, false
		}
		members[member.Username] = member
	}
	return members, true
}

func householdAppsMatch(observed json.RawMessage, set bool, desired []string) bool {
	var all string
	if json.Unmarshal(observed, &all) == nil {
		return all == "all" && !set
	}
	var apps []string
	if !set || json.Unmarshal(observed, &apps) != nil || apps == nil {
		return false
	}
	return slices.Equal(sortedCopy(apps), sortedCopy(desired))
}

func sortedCopy(values []string) []string {
	out := slices.Clone(values)
	if out == nil {
		out = []string{}
	}
	slices.Sort(out)
	return out
}
