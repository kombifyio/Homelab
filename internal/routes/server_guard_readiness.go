package routes

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardfacts"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// applyGuardReadiness evaluates the canonical 7-fact Guard readiness verdict
// from the persisted backend read model already assembled on item.
func (h serverRuntimeHandlers) applyGuardReadiness(item *serverRuntimeResponse, server controlplane.ServerRuntime, stackOf func(string) (*controlplane.Stack, error)) {
	if item == nil {
		return
	}
	in := guardfacts.Input{
		Connection: &guardfacts.ConnectionInput{
			State:           item.Connection.State,
			ReasonCode:      item.Connection.ReasonCode,
			LastHeartbeatAt: item.Connection.LastHeartbeatAt,
		},
		SettingsRefused: stackSettingsRefused(server, item, stackOf),
	}
	if caps := item.Capabilities; caps != nil {
		if caps.IdentityBinding != "" && caps.IdentityBinding != serverIdentityUnknown {
			in.IdentityBinding = caps.IdentityBinding
		}
		if rt := caps.CommandRoundTrip; rt != nil {
			in.RoundTrip = &guardfacts.RoundTripInput{
				State:          rt.State,
				ReasonCode:     rt.ReasonCode,
				AcknowledgedAt: rt.AcknowledgedAt,
			}
		}
		if ops := caps.GuardOperations; ops != nil {
			in.Operations = &guardfacts.OperationsInput{
				Journal:                  ops.State,
				Durable:                  ops.Durable,
				UnresolvedOutcomeUnknown: ops.UnresolvedOutcomeUnknown,
				UnackedResults:           ops.UnackedResults,
				Reason:                   ops.Reason,
			}
		}
		if p := caps.GuardPosture; p != nil {
			in.Posture = &guardfacts.PostureInput{
				Mode:          p.Mode,
				Reported:      p.Reported,
				DenyMutations: p.DenyMutations,
				UpdateState:   p.UpdateState,
				UpdateVersion: p.UpdateVersion,
				UpdateReason:  p.UpdateReason,
			}
		}
		if item.Reach == nil && caps.HomeNames != nil &&
			(strings.TrimSpace(caps.HomeNames.Address) != "" || guardreach.IsLocalOnlyDomain(caps.HomeNames.Domain)) {
			in.HomeWithoutAddress = true
		}
	}
	if sec := item.Security; sec != nil {
		findings := make([]guardfacts.SecurityFindingInput, 0, len(sec.Findings))
		for _, f := range sec.Findings {
			findings = append(findings, guardfacts.SecurityFindingInput{
				State:        f.State,
				HasException: f.Exception != nil,
			})
		}
		in.Security = &guardfacts.SecurityInput{
			State:           sec.State,
			ReasonCode:      sec.ReasonCode,
			BaselineVersion: sec.BaselineVersion,
			ObservedAt:      sec.ObservedAt,
			ExpiresAt:       sec.ExpiresAt,
			Findings:        findings,
		}
	}
	if upd := item.Updates; upd != nil {
		in.Updates = &guardfacts.UpdatesInput{
			Guard: &guardfacts.GuardUpdateInput{
				Version: upd.Guard.Version,
				Signed:  upd.Guard.Signed,
				State:   upd.Guard.State,
			},
			OS: &guardfacts.OSUpdateInput{
				PendingSecurityUpdates: upd.OS.PendingSecurityUpdates,
				RebootRequired:         upd.OS.RebootRequired,
				LastUnattendedRun:      upd.OS.LastUnattendedRun,
			},
		}
	}
	if rec := item.Recovery; rec != nil {
		in.Recovery = &guardfacts.RecoveryInput{
			Backup: &guardfacts.BackupInput{
				State:          rec.Backup.State,
				ReasonCode:     rec.Backup.ReasonCode,
				LastSnapshotAt: rec.Backup.LastSnapshotAt,
				PolicyMaxAge:   rec.Backup.PolicyMaxAge,
			},
			RestoreDrill: &guardfacts.RestoreDrillInput{
				State:        rec.RestoreDrill.State,
				VerifiedAt:   rec.RestoreDrill.VerifiedAt,
				PolicyMaxAge: rec.RestoreDrill.PolicyMaxAge,
			},
		}
	}
	if reach := item.Reach; reach != nil {
		updatedAt := reach.UpdatedAt
		rIn := &guardfacts.ReachInput{
			State:     reach.State,
			UpdatedAt: &updatedAt,
			KombifyMe: &guardfacts.ReachTargetInput{
				State:         string(reach.KombifyMe.State),
				Applicability: reach.KombifyMe.Applicability,
				Address:       reach.KombifyMe.Address,
				ReasonCode:    reach.KombifyMe.ReasonCode,
			},
			Connect: &guardfacts.ReachTargetInput{
				State:         string(reach.Connect.State),
				Applicability: reach.Connect.Applicability,
				ReasonCode:    reach.Connect.ReasonCode,
			},
		}
		if reach.Relay != nil {
			rIn.Relay = &guardfacts.RelayInput{
				State:      reach.Relay.State,
				ReasonCode: reach.Relay.ReasonCode,
			}
		}
		in.Reach = rIn
	}
	assessment := guardfacts.Evaluate(in, h.now().UTC())
	item.GuardReadiness = &assessment
}

func stackSettingsRefused(server controlplane.ServerRuntime, item *serverRuntimeResponse, stackOf func(string) (*controlplane.Stack, error)) bool {
	if item.Recovery != nil && guardfacts.SettingsRefusedReason(item.Recovery.Backup.ReasonCode) {
		return true
	}
	stackID := strings.TrimSpace(server.StackID)
	if stackID == "" || stackOf == nil {
		return false
	}
	stack, err := stackOf(stackID)
	if err != nil || stack == nil || stack.Config == nil {
		return false
	}
	raw, ok := stack.Config["stack_spec_v2"].(map[string]any)
	if !ok || raw == nil {
		return false
	}
	return specv2.PreparePrivilegedRouteDecision(raw) != nil
}
