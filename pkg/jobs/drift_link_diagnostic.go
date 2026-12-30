//go:build !kombify_full_local

package jobs

import (
	"context"
	"net/netip"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Describe the exact failed observation, never its raw values. In particular
// a missing observation and an IPv6-only host require different remedies.
func cloudAddressObservation(peer *controlplane.ServerRuntime, now time.Time) sentry.Context {
	fields := sentry.Context{"lease": "absent", "address": "no_host_report"}
	for name, value := range linkAddressEvidence(peer.Metadata, now) {
		fields[name] = value
	}
	if strings.TrimSpace(peer.LeaseID) != "" {
		fields["lease"] = "present"
	}
	if host, ok := peer.Metadata["host"].(map[string]any); ok && host != nil {
		fields["address"] = "blank"
	}
	var invalid, ipv6 bool
	for _, candidate := range serverAddressCandidates(peer.Metadata) {
		raw := strings.TrimSpace(candidate)
		if raw == "" {
			continue
		}
		ip, err := netip.ParseAddr(raw)
		switch {
		case err != nil || ip.Zone() != "":
			invalid = true
		case ip.Unmap().Is6():
			ipv6 = true
		default:
			fields["address"] = "unroutable_ipv4"
			if IsDirectlyRoutablePublicIP(ip.Unmap().String()) {
				fields["address"] = "public_ipv4"
				return fields
			}
		}
	}
	if fields["address"] != "unroutable_ipv4" {
		if invalid {
			fields["address"] = "invalid"
		} else if ipv6 {
			fields["address"] = "ipv6_only"
		}
	}
	return fields
}

// ObserveMissingCloudAddress enriches the existing job report without a new
// query or event. Called after resolving the tenant, owner and server.
func ObserveMissingCloudAddress(ctx context.Context, peer *controlplane.ServerRuntime) {
	hub := sentry.GetHubFromContext(ctx)
	if hub == nil || hub.Client() == nil || peer == nil {
		return
	}
	hub.ConfigureScope(func(scope *sentry.Scope) {
		scope.SetContext("link_address", cloudAddressObservation(peer, time.Now().UTC()))
	})
}

func driftLeaseExpired(details string) bool {
	if !strings.HasPrefix(details, "StackKits drift detect failed:") {
		return false
	}
	_, reasons, found := strings.Cut(details, "verify failed: ")
	return found && (strings.HasPrefix(reasons, "link_lease_expired:") || strings.Contains(reasons, "; link_lease_expired:"))
}

// Verify runs on Home. Its refusal alone cannot tell whether Cloud is online
// or why the last renewal stopped. Add that observation to this attempt's
// existing report without dispatching a command or changing the job result.
func observeDriftLinkFailure(ctx context.Context, cfg *DriftCheckConfig, job *Job, details string) {
	if !driftLeaseExpired(details) {
		return
	}
	hub := sentry.GetHubFromContext(ctx)
	if hub == nil || hub.Client() == nil || ctx.Err() != nil {
		return
	}
	snapshot := job.Snapshot()
	tenant := payloadString(snapshot.Payload, tenantIDField)
	owner := payloadString(snapshot.Payload, "owner_id")
	agent := payloadString(snapshot.Payload, "agent_id")
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	fields := driftLinkObservation(ctx, cfg, tenant, owner, snapshot.TargetID, agent, time.Now().UTC())
	hub.ConfigureScope(func(scope *sentry.Scope) {
		scope.SetContext("link_renewal", fields)
	})
}

// Only fixed categories leave this function. Never include a record, a node
// identifier, an address, a timestamp or free-form diagnostic text.
func driftLinkObservation(ctx context.Context, cfg *DriftCheckConfig, tenant, owner, stack, agent string, now time.Time) sentry.Context {
	fields := sentry.Context{"last_outcome": "unknown", "cloud_guard": "unknown", "recorded_lease": "unknown"}
	if cfg == nil || cfg.federationLinks == nil || tenant == "" || owner == "" || stack == "" || agent == "" {
		return fields
	}
	link, err := cfg.federationLinks.GetFederationLink(ctx, tenant, stack)
	if err != nil || link == nil || link.TenantID != tenant || link.StackID != stack ||
		link.State != controlplane.FederationLinkActive || link.HomeAgentID != agent {
		return fields
	}
	addLinkOutcome(fields, link, now)
	addLinkPeerObservation(ctx, fields, cfg, link, owner, now)
	return fields
}

func addLinkOutcome(fields sentry.Context, link *controlplane.FederationLink, now time.Time) {
	switch link.Outcome {
	case controlplane.FederationLinkRenewed, controlplane.FederationLinkWaiting,
		controlplane.FederationLinkFailed, controlplane.FederationLinkNeedsPerson:
		fields["last_outcome"] = link.Outcome
	}
	switch link.ReasonCode {
	case "":
	case ModernLinkReasonAddressChanged, ModernLinkReasonServerOffline, ModernLinkReasonApplyRequired, ModernLinkReasonRecordUnavailable:
		fields["last_reason"] = link.ReasonCode
	default:
		fields["last_reason"] = "other"
		if stackkitcommand.KnownLinkReason(link.ReasonCode) {
			fields["last_reason"] = link.ReasonCode
		}
	}
	if !link.LeaseNotAfter.IsZero() {
		fields["recorded_lease"] = "expired"
		if now.Before(link.LeaseNotAfter) {
			fields["recorded_lease"] = "in_window"
		}
	}
}

func addLinkPeerObservation(ctx context.Context, fields sentry.Context, cfg *DriftCheckConfig, link *controlplane.FederationLink, owner string, now time.Time) {
	if cfg.servers == nil || link.CloudServerID == "" || ctx.Err() != nil {
		return
	}
	peer, err := cfg.servers.GetServerRuntime(ctx, link.TenantID, link.CloudServerID)
	if err != nil || peer == nil || peer.TenantID != link.TenantID || peer.OwnerSubjectID != owner ||
		peer.ID != link.CloudServerID {
		return
	}
	if peer.StackID != link.StackID {
		fields["cloud_observation"] = "stack_mismatch"
		return
	}
	for name, value := range cloudAddressObservation(peer, now) {
		fields["cloud_"+name] = value
	}
	fields["cloud_guard"] = "offline"
	if ModernLinkServerOnline(peer.ID, []controlplane.ServerRuntime{*peer}, now) {
		fields["cloud_guard"] = "online"
	}
}
