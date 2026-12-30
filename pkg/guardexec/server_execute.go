package guardexec

import (
	"context"
	"encoding/json"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// commandTraits are the facts of an admitted command that decide which
// authority it needs.
type commandTraits struct {
	mutating         bool
	ril              bool
	observation      bool
	inspection       bool
	connector        bool
	agentLinkInstall bool
	runtimePrepare   bool
	localRepair      bool
}

func traitsOf(command *agentpb.StackKitCommand, binding guardbinding.Binding) commandTraits {
	return commandTraits{
		mutating:         stackkitcommand.IsMutatingCommand(command),
		ril:              command.RilExecutionProof != nil,
		observation:      command.GetReleaseObservation() != nil,
		inspection:       command.GetUpdateInspection() != nil,
		connector:        stackkitcommand.IsApplicationConnectorOperation(command.Operation),
		agentLinkInstall: command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL,
		runtimePrepare:   command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE,
		localRepair:      binding.ContractVersion == guardbinding.LocalRepairContractVersion,
	}
}

// needsPinnedKey says an unsigned binding must not admit this command.
func (t commandTraits) needsPinnedKey() bool {
	return t.mutating || t.ril || t.observation || t.inspection || t.connector || t.agentLinkInstall
}

// claimsReplay says the command identity may run only once on this host.
func (t commandTraits) claimsReplay() bool {
	return t.mutating || t.ril || t.connector
}

// execute is the side-effect boundary of a typed command. It re-validates
// everything the daemon claims: the payload is the one admitted, the command is
// well-formed, the authority has not expired and, for a mutation, this command
// identity has not run here before. It never runs an argv supplied by the caller.
func (s *Server) execute(ctx context.Context, raw json.RawMessage, out *frameWriter) *Denial {
	params, command, denial := decodeExecuteCommand(raw)
	if denial != nil {
		return denial
	}
	binding := params.Binding
	traits := traitsOf(command, binding)
	ctx, signed, denial := s.admitCommand(ctx, params, command, traits)
	if denial != nil {
		return denial
	}
	if traits.ril {
		release, denial := holdHostedProfile(ctx, command.Operation, binding.AuthorityExpiresAt)
		if denial != nil {
			return denial
		}
		defer release()
	}
	if denial := s.claimCommand(binding.CommandID, traits); denial != nil {
		return denial
	}
	if signed && !traits.ril {
		ctx = context.WithValue(ctx, controlPlaneCommand{}, true)
	}
	return s.runCommand(ctx, command, out)
}

// decodeExecuteCommand accepts only the exact typed command the binding names.
func decodeExecuteCommand(raw json.RawMessage) (ExecuteParams, *agentpb.StackKitCommand, *Denial) {
	var params ExecuteParams
	if err := decodeStrict(raw, &params); err != nil {
		return params, nil, deny(CodeInvalidRequest, "%v", err)
	}
	digest, err := guardbinding.CanonicalDigest(params.Command)
	if err != nil || digest != params.Binding.PayloadDigest {
		return params, nil, deny(CodeBindingMismatch, "the command does not match the digest it was admitted under")
	}
	command := &agentpb.StackKitCommand{}
	if err := (protojson.UnmarshalOptions{}).Unmarshal(params.Command, command); err != nil {
		return params, nil, deny(CodeInvalidRequest, "the command is not a typed StackKits command")
	}
	if params.RequireSignedRuntime != (command.AutomaticPolicyAuthorized || command.GetUpdateInspection() != nil) {
		return params, nil, deny(CodeBindingMismatch, "the runtime proof requirement differs from the admitted update policy")
	}
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return params, nil, deny(CodeInvalidRequest, "%v", err)
	}
	binding := params.Binding
	if binding.CommandID == "" || command.GetCommandId() != binding.CommandID || command.Operation.String() != binding.Operation {
		return params, nil, deny(CodeBindingMismatch, "the command differs from its binding")
	}
	return params, command, nil
}

// admitCommand checks the authority of a decoded command. It returns the
// context the command runs under and whether a pinned control-plane key signed
// its server-bound binding.
func (s *Server) admitCommand(ctx context.Context, params ExecuteParams, command *agentpb.StackKitCommand, traits commandTraits) (context.Context, bool, *Denial) {
	binding := params.Binding
	if denial := s.checkServerBoundReads(binding, command, traits); denial != nil {
		return ctx, false, denial
	}
	if denial := s.checkBindingContract(ctx, params, command, traits); denial != nil {
		return ctx, false, denial
	}
	signed, denial := s.verifyPinnedBinding(binding, traits)
	if denial != nil {
		return ctx, false, denial
	}
	if denial = s.checkOperationBinding(binding, command, traits); denial != nil {
		return ctx, false, denial
	}
	if traits.ril {
		if ctx, denial = s.bindRILIdentity(ctx, binding); denial != nil {
			return ctx, false, denial
		}
	}
	if binding.WorkerGeneration > binding.CurrentGeneration {
		return ctx, false, deny(CodeBindingMismatch, "the binding generation is newer than the credential generation")
	}
	if binding.AuthorityExpiresAt.IsZero() || !s.now().Before(binding.AuthorityExpiresAt) {
		return ctx, false, deny(CodeAuthorityExpired, "the authority to run this command expired")
	}
	return ctx, signed, nil
}

// namesBoundServer says a control-plane binding names tenant, server and worker.
func namesBoundServer(binding guardbinding.Binding) bool {
	return binding.ContractVersion == guardbinding.ContractVersion && binding.TenantID != "" && binding.ServerID != "" && binding.WorkerID != ""
}

// checkServerBoundReads holds the release observation and update inspection
// reads to a server-bound binding.
func (s *Server) checkServerBoundReads(binding guardbinding.Binding, command *agentpb.StackKitCommand, traits commandTraits) *Denial {
	if traits.observation && (s.Pins == nil || !namesBoundServer(binding)) {
		return deny(CodeBindingMismatch, "release observation requires a signed server binding")
	}
	if traits.inspection {
		return s.checkInspectionBinding(binding, command)
	}
	return nil
}

func (s *Server) checkInspectionBinding(binding guardbinding.Binding, command *agentpb.StackKitCommand) *Denial {
	read := command.GetUpdateInspection()
	now := s.now().Unix()
	if s.Pins == nil || !namesBoundServer(binding) || binding.Signature == "" || !inspectionWindowCurrent(read.IssuedAtUnix, read.ExpiresAtUnix, now, binding.AuthorityExpiresAt) {
		return deny(CodeBindingMismatch, "inspection requires a current signed server binding and short-lived authority")
	}
	if s.RILIdentity == nil {
		return deny(CodeUnavailable, "inspection enrolled identity unavailable")
	}
	identity, err := s.RILIdentity()
	if err != nil || identity.TenantID != binding.TenantID || identity.ServerID != binding.ServerID {
		return deny(CodeBindingMismatch, "inspection differs from enrolled host identity")
	}
	return nil
}

// inspectionWindowCurrent admits a read that is current, lives at most 90
// seconds and does not outlast the binding's authority.
func inspectionWindowCurrent(issuedAt, expiresAt, now int64, authorityExpiresAt time.Time) bool {
	return issuedAt > 0 && issuedAt <= now && expiresAt > now && expiresAt > issuedAt && expiresAt-issuedAt <= 90 &&
		!time.Unix(expiresAt, 0).After(authorityExpiresAt)
}

// checkBindingContract admits what each binding contract may carry.
func (s *Server) checkBindingContract(ctx context.Context, params ExecuteParams, command *agentpb.StackKitCommand, traits commandTraits) *Denial {
	binding := params.Binding
	if params.LocalGrant != nil && !traits.localRepair {
		return deny(CodeBindingMismatch, "only a local repair carries a local repair grant")
	}
	switch binding.ContractVersion {
	case guardbinding.ContractVersion:
		return nil
	case guardbinding.LocalRepairContractVersion:
		// A repair Guard admitted on its own under the owner's local policy:
		// the signed grant, not a command binding, is its authority.
		return s.admitLocalRepair(params, command)
	case guardbinding.LegacyContractVersion:
		return checkLegacyCommand(ctx, command, traits.mutating)
	default:
		return deny(CodeBindingMismatch, "binding contract %q is not supported", binding.ContractVersion)
	}
}

// checkLegacyCommand: a legacy binding is one the daemon made up itself; it
// admits observations only.
func checkLegacyCommand(ctx context.Context, command *agentpb.StackKitCommand, mutating bool) *Denial {
	if mutating {
		return deny(CodeBindingMismatch, "a mutating command needs a control-plane binding")
	}
	if !agentpkg.ObservationFolder(ctx, command.GetWorkingDirectory()) {
		return deny(CodeBindingMismatch, "a folder other than this server's home needs a control-plane binding")
	}
	return nil
}

// verifyPinnedBinding checks the binding signature against this host's pins. A
// local repair carries its own signed grant instead.
func (s *Server) verifyPinnedBinding(binding guardbinding.Binding, traits commandTraits) (bool, *Denial) {
	if s.Pins == nil || traits.localRepair {
		return false, nil
	}
	pins, err := s.Pins()
	if err != nil {
		return false, deny(CodeUnavailable, "the executor cannot read its pinned binding keys: %v", err)
	}
	// Without a pinned key an unsigned binding verifies, so a process
	// that can reach the socket could forge one. Observations stay
	// admissible; a mutation needs a pinned control-plane key.
	if traits.needsPinnedKey() && len(pins) == 0 {
		return false, deny(CodeBindingMismatch, "this host pinned no binding signing key; re-pair kombify Guard before running mutating commands")
	}
	if denial := binding.VerifySignature(pins); denial != nil {
		return false, deny(CodeBindingMismatch, "%s", denial.Message)
	}
	return len(pins) > 0 && binding.ContractVersion == guardbinding.ContractVersion, nil
}

// checkOperationBinding applies the extra binding rules of connector and agent
// link operations.
func (s *Server) checkOperationBinding(binding guardbinding.Binding, command *agentpb.StackKitCommand, traits commandTraits) *Denial {
	if traits.connector {
		if denial := s.checkConnectorBinding(binding, command); denial != nil {
			return denial
		}
	}
	if traits.runtimePrepare {
		return s.checkRuntimePrepareBinding(binding)
	}
	if traits.agentLinkInstall {
		return s.checkAgentLinkInstallBinding(binding, command)
	}
	return nil
}

// bindRILIdentity holds RIL execution to the enrolled host identity and puts
// that identity on the context.
func (s *Server) bindRILIdentity(ctx context.Context, binding guardbinding.Binding) (context.Context, *Denial) {
	if s.Pins == nil || binding.ContractVersion != guardbinding.ContractVersion || binding.TenantID == "" || binding.ServerID == "" || binding.Signature == "" {
		return ctx, deny(CodeBindingMismatch, "RIL execution needs a signed server-bound Guard command")
	}
	if s.RILIdentity == nil {
		return ctx, deny(CodeUnavailable, "RIL enrolled identity unavailable")
	}
	identity, err := s.RILIdentity()
	if err != nil || identity.TenantID != binding.TenantID || identity.ServerID != binding.ServerID {
		return ctx, deny(CodeBindingMismatch, "RIL command differs from enrolled host identity")
	}
	return nodeproof.WithIdentity(ctx, identity), nil
}

// runsBesideHostedProfile lists the governed operations that never apply a
// StackKit, so they can hold the shared applied-profile lock while they run.
func runsBesideHostedProfile(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART,
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		return true
	default:
		return false
	}
}

// holdHostedProfile takes the shared applied-profile lock for one RIL command.
//
// Holding the shared applied-profile lock through this bounded subprocess
// prevents cached proofs surviving a Full Local activation; Apply takes the
// exclusive side of this lock. An operation that applies would therefore wait
// for itself and is not admitted here. The proof itself is verified by the
// executor right before the command starts. The short claim bounds only the
// wait for the lock. A started command runs under its own timeout: a restart
// outlives a 30 second claim.
func holdHostedProfile(ctx context.Context, operation agentpb.StackKitOperation, authorityExpiresAt time.Time) (func(), *Denial) {
	if !runsBesideHostedProfile(operation) {
		return nil, deny(CodeNotAllowed, "RIL authority does not admit this operation on the privileged executor")
	}
	lockCtx, cancel := context.WithDeadline(ctx, authorityExpiresAt)
	release, err := nodeproof.AcquireHostedProfile(lockCtx)
	cancel()
	if err != nil {
		return nil, deny(CodeUnavailable, "RIL applied profile unavailable")
	}
	return release, nil
}

// claimCommand refuses a mutation in recovery and lets one command identity run
// at most once.
func (s *Server) claimCommand(commandID string, traits commandTraits) *Denial {
	if !traits.claimsReplay() {
		return nil
	}
	if traits.mutating && s.Backend.DenyMutations() {
		return deny(CodeRecoveryNeeded, "a failed update left no admissible fallback; recover kombify Guard on this host")
	}
	if s.Replay == nil {
		return deny(CodeUnavailable, "the executor has no replay record")
	}
	fresh, err := s.Replay.Claim(commandID)
	if err != nil {
		return deny(CodeUnavailable, "the executor cannot record the command: %v", err)
	}
	if !fresh {
		return deny(CodeReplayed, "command %s was already admitted on this host", commandID)
	}
	return nil
}

// runCommand hands the admitted command to the Backend and frames what it
// reports.
func (s *Server) runCommand(ctx context.Context, command *agentpb.StackKitCommand, out *frameWriter) *Denial {
	result := s.Backend.Execute(ctx, command,
		func(ref ProcessRef) { _ = out.frame(Frame{Type: FrameProcess, Process: &ref}) },
		func(entry *agentpb.LogEntry) {
			if payload, err := protojson.Marshal(entry); err == nil {
				_ = out.frame(Frame{Type: FrameLog, Payload: payload})
			}
		})
	if result == nil {
		return deny(CodeFailed, "the executor returned no result")
	}
	payload, err := protojson.Marshal(result)
	if err != nil {
		return deny(CodeFailed, "the result cannot be encoded")
	}
	return out.frame(Frame{Type: FrameResult, Payload: payload})
}

// checkRuntimePrepareBinding holds the preparation of the container runtime to a
// signed command for exactly this enrolled server, worker and household.
func (s *Server) checkRuntimePrepareBinding(binding guardbinding.Binding) *Denial {
	if !namesBoundServer(binding) || binding.Signature == "" || s.Pins == nil || s.GuardIdentity == nil {
		return deny(CodeBindingMismatch, "the container runtime preparation needs a signed server-bound Guard command")
	}
	id, err := s.GuardIdentity()
	if err != nil || !id.Valid() {
		return deny(CodeUnavailable, "this host needs server and worker identity from a root-approved Guard pairing")
	}
	// The household was pinned by root together with the signing keys.
	if id.TenantID == "" {
		return deny(CodeUnavailable, "this host pinned no household; pair kombify Guard again before its container runtime is prepared")
	}
	if binding.TenantID != id.TenantID || binding.WorkerID != id.WorkerID || binding.ServerID != id.ServerID || binding.WorkerGeneration != binding.CurrentGeneration {
		return deny(CodeBindingMismatch, "the container runtime preparation differs from this Guard pairing")
	}
	return nil
}
