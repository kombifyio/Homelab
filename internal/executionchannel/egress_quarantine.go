package executionchannel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// Operator egress quarantine (D-2026-12-03-04 section 6.1, "Panic stop" and
// "Port scanning and attack traffic"): the node denies every new outbound
// connection and keeps its management channel. The channel only transports
// the rule set; the hold that forbids a restart lives on the canonical server
// (RecordEgressQuarantine) and is written by the monthly runtime service first.
//
// The quarantine is its own nftables table, deliberately independent of UFW
// and Docker's iptables chains: it hooks both output (host processes) and
// forward (containers leaving through the external interface) and is
// reinstalled at boot by a systemd unit until an operator releases it, so a
// stopped and restarted server comes back quarantined.

const (
	egressQuarantineSource = "egress-quarantine"
	maxManagementHosts     = 4
)

// managementHostPattern admits a plain DNS name or an IPv4 literal. Anything
// else is dropped before it can reach a shell.
var managementHostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// ApplyEgressQuarantine installs or removes the node's outbound quarantine
// over the execution channel. A stopped or unreachable node returns
// monthlyruntime.ErrNodeChannelUnavailable and nothing changes. A reachable
// node whose script exits non-zero returns
// monthlyruntime.ErrEgressQuarantineNodeFailed: the node answered, so the
// failure is never reported as "unreachable".
func (c *Channel) ApplyEgressQuarantine(ctx context.Context, req monthlyruntime.EgressQuarantineNodeRequest) (monthlyruntime.EgressQuarantineNodeResult, error) {
	server, err := c.leaseServer(ctx, req.TenantID, req.LeaseID)
	if err != nil {
		return monthlyruntime.EgressQuarantineNodeResult{}, err
	}
	if !serverOwnedBy(*server, req.OwnerID) {
		return monthlyruntime.EgressQuarantineNodeResult{}, fmt.Errorf("%w: server is not owned by the lease subject", monthlyruntime.ErrNodeChannelUnavailable)
	}
	// An operator must be able to quarantine a server that is active but whose
	// Guard link is flaky, so the connection state is not required; the pinned
	// SSH target below is.
	if server.LifecycleState != string(serverregistry.LifecycleActive) {
		return monthlyruntime.EgressQuarantineNodeResult{}, fmt.Errorf("%w: server is not active", monthlyruntime.ErrNodeChannelUnavailable)
	}
	target, fingerprint, err := c.ResolveTarget(ctx, *server, server.OwnerSubjectID)
	if err != nil {
		return monthlyruntime.EgressQuarantineNodeResult{}, err
	}
	if !req.Enforce {
		output, runErr := c.runCommand(ctx, target, fingerprint, "sudo -n /bin/sh -s", releaseEgressQuarantineScript)
		if runErr != nil {
			return monthlyruntime.EgressQuarantineNodeResult{}, classifyQuarantineRunError("removal", runErr)
		}
		counts := parseCounts(output)
		if _, reported := counts["quarantined"]; !reported {
			return monthlyruntime.EgressQuarantineNodeResult{}, fmt.Errorf("%w: node did not report the quarantine state", monthlyruntime.ErrEgressQuarantineNodeFailed)
		}
		if counts["quarantined"] != 0 {
			// The node answered but its table is still loaded: removal failed.
			return monthlyruntime.EgressQuarantineNodeResult{NodeRulesActive: true}, fmt.Errorf("%w: node still holds the egress quarantine table", monthlyruntime.ErrEgressQuarantineNodeFailed)
		}
		slog.Info("managed_egress_quarantine_released", "tenant_id", req.TenantID, "lease_id", req.LeaseID)
		return monthlyruntime.EgressQuarantineNodeResult{NodeRulesActive: false}, nil
	}
	hosts := c.managementHostLines()
	output, err := c.runCommand(ctx, target, fingerprint, "sudo -n /bin/sh -s", enforceEgressQuarantineScript(hosts))
	if err != nil {
		return monthlyruntime.EgressQuarantineNodeResult{}, classifyQuarantineRunError("enforcement", err)
	}
	counts := parseCounts(output)
	if counts["quarantined"] != 1 {
		return monthlyruntime.EgressQuarantineNodeResult{}, fmt.Errorf("%w: node did not confirm the egress quarantine", monthlyruntime.ErrEgressQuarantineNodeFailed)
	}
	slog.Info("managed_egress_quarantine_applied", "tenant_id", req.TenantID, "lease_id", req.LeaseID, "management_egress", counts["mgmt"])
	return monthlyruntime.EgressQuarantineNodeResult{
		NodeRulesActive: true, ManagementEgress: counts["mgmt"], Evidence: evidenceSummary(output),
	}, nil
}

// classifyQuarantineRunError separates a script that ran and failed on a
// reachable node (non-zero exit status) from a channel that could not carry it
// (dial, handshake, transport or timeout). Only the latter is
// ErrNodeChannelUnavailable; the remote text never enters the error.
func classifyQuarantineRunError(step string, err error) error {
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("%w: egress quarantine %s exited with status %d", monthlyruntime.ErrEgressQuarantineNodeFailed, step, exitErr.ExitStatus())
	}
	return fmt.Errorf("%w: egress quarantine %s could not reach the node", monthlyruntime.ErrNodeChannelUnavailable, step)
}

// RecordEgressQuarantine writes the durable hold on the canonical server.
func (c *Channel) RecordEgressQuarantine(ctx context.Context, tenantID, leaseID string, record monthlyruntime.EgressQuarantineRecord) error {
	server, err := c.leaseServer(ctx, tenantID, leaseID)
	if err != nil {
		return err
	}
	return c.recordMetadata(ctx, *server, monthlyruntime.EgressQuarantineMetadataKey, egressQuarantineSource, record)
}

// ReadEgressQuarantine returns the hold on the canonical server. A server with
// no record, or no canonical server at all, holds nothing.
func (c *Channel) ReadEgressQuarantine(ctx context.Context, tenantID, leaseID string) (monthlyruntime.EgressQuarantineRecord, error) {
	if c == nil || c.Servers == nil {
		return monthlyruntime.EgressQuarantineRecord{}, monthlyruntime.ErrNodeChannelUnavailable
	}
	server, err := c.leaseServerRecord(ctx, tenantID, leaseID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return monthlyruntime.EgressQuarantineRecord{}, nil
		}
		return monthlyruntime.EgressQuarantineRecord{}, err
	}
	return egressQuarantineFromMetadata(server.Metadata), nil
}

// leaseServerRecord reads the canonical server of a lease, leaving a missing
// server distinguishable (controlplane.ErrNotFound).
func (c *Channel) leaseServerRecord(ctx context.Context, tenantID, leaseID string) (*controlplane.ServerRuntime, error) {
	server, err := c.Servers.GetServerRuntime(ctx, strings.TrimSpace(tenantID), runtimeidentity.LeaseServerID(strings.TrimSpace(leaseID)))
	if err != nil {
		return nil, err
	}
	if server == nil {
		return nil, controlplane.ErrNotFound
	}
	return server, nil
}

func (c *Channel) managementHostLines() string {
	var out strings.Builder
	seen := map[string]bool{}
	for _, host := range c.ManagementHosts {
		host = strings.ToLower(strings.TrimSpace(host))
		if !managementHostPattern.MatchString(host) || seen[host] || len(seen) >= maxManagementHosts {
			continue
		}
		seen[host] = true
		out.WriteString(host + "\n")
	}
	return out.String()
}

func egressQuarantineFromMetadata(metadata map[string]any) monthlyruntime.EgressQuarantineRecord {
	raw, ok := metadata[monthlyruntime.EgressQuarantineMetadataKey]
	if !ok || raw == nil {
		return monthlyruntime.EgressQuarantineRecord{}
	}
	fields, ok := jsonMap(raw)
	if !ok {
		// A store may hold the typed record itself rather than its JSON.
		if encoded, err := json.Marshal(raw); err == nil {
			fields, ok = jsonMap(encoded)
		}
	}
	if !ok {
		// An unparseable hold is treated as held: it was written by this code
		// path, so a corrupt value must not silently release a server.
		return monthlyruntime.EgressQuarantineRecord{State: monthlyruntime.EgressQuarantineStateQuarantined}
	}
	text := func(key string) string {
		value, _ := fields[key].(string)
		return value
	}
	active, _ := fields["node_rules_active"].(bool)
	return monthlyruntime.EgressQuarantineRecord{
		State: text("state"), Scope: text("scope"), ResourceGenerationID: text("resource_generation_id"),
		ChangedAt: text("changed_at"), ChangedBy: text("changed_by"), Reason: text("reason"),
		NodeRulesActive: active, EvidenceSummary: text("evidence_summary"), EvidenceRetainUntil: text("evidence_retain_until"),
	}
}

// evidenceSummary keeps only the evidence line of the script output, reduced
// to the characters the script itself emits.
func evidenceSummary(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "evidence "); ok {
			return rest
		}
	}
	return ""
}

const (
	egressQuarantineTable = "kombify_egress_quarantine"
	egressQuarantineFile  = "/etc/kombify/egress-quarantine.nft"
	egressQuarantineUnit  = "kombify-egress-quarantine.service"
)

// enforceEgressQuarantineScript takes the management host names on stdin (one
// per line) and is idempotent: it takes the evidence snapshot, writes the
// rule file, validates it, installs the boot unit and loads the table
// atomically. It refuses to continue without nft, and loads the table before
// reporting quarantined=1, so a failure never reports a quarantine that is not
// in force.
//
// While quarantined the node keeps only: loopback, established and related
// flows, IPv6 neighbor discovery, DHCP lease renewal, DNS to the resolvers the
// host is configured with (never an arbitrary port-53 destination), and
// TCP/443 to the control-plane addresses (IPv4 and IPv6) resolved before the
// rules load, so Guard stays connected. Every other new or invalid outbound
// packet is dropped on the output hook (host processes) and on the forward
// hook towards the external interface (containers), so crafted ACK, FIN or
// Xmas probes cannot slip through as untracked "invalid" traffic.
//
// Every address that reaches the rule file passes a strict character and
// shape filter and is deduplicated per family, so neither a hostile resolver
// answer nor a duplicate address can break or inject into the nft input.
func enforceEgressQuarantineScript(hosts string) string {
	return `set -euf
umask 077
command -v nft >/dev/null 2>&1 || exit 70
v4_only() { grep -E '^[0-9]{1,3}(\.[0-9]{1,3}){3}$' | sort -u; }
v6_only() { grep -E '^[0-9A-Fa-f:]*:[0-9A-Fa-f:]*$' | grep -v '^:*$' | sort -u; }
join_elements() { awk 'NF { printf "%s%s", sep, $1; sep=", " }'; }
mgmt4=""
mgmt6=""
while IFS= read -r host || [ -n "$host" ]; do
  case "$host" in ''|*[!A-Za-z0-9.-]*) continue ;; esac
  mgmt4="$mgmt4
$(getent ahostsv4 "$host" 2>/dev/null | awk '{print $1}' || true)"
  mgmt6="$mgmt6
$(getent ahostsv6 "$host" 2>/dev/null | awk '{print $1}' || true)"
done <<'KOMBIFY_HOSTS'
` + hosts + `KOMBIFY_HOSTS
mgmt4="$(printf '%s\n' "$mgmt4" | v4_only || true)"
mgmt6="$(printf '%s\n' "$mgmt6" | v6_only || true)"
mgmt4_elements="$(printf '%s\n' "$mgmt4" | join_elements)"
mgmt6_elements="$(printf '%s\n' "$mgmt6" | join_elements)"
mgmt_count="$(printf '%s\n%s\n' "$mgmt4" "$mgmt6" | awk 'NF { n++ } END { print n+0 }')"
resolvers="$(cat /run/systemd/resolve/resolv.conf /etc/resolv.conf 2>/dev/null | awk '$1 == "nameserver" { print $2 }' || true)"
dns4_elements="$(printf '%s\n' "$resolvers" | grep -v '^127\.' | v4_only | join_elements || true)"
dns6_elements="$(printf '%s\n' "$resolvers" | grep -v -e '^::1$' -e '%' | v6_only | join_elements || true)"
ext="$( { ip -4 route show default 2>/dev/null; ip -6 route show default 2>/dev/null; } | awk '{for(i=1;i<NF;i++) if($i=="dev"){print $(i+1); break}}' | grep -E '^[A-Za-z0-9._-]{1,15}$' | sort -u || true)"
conns="$(ss -H -tn state established 2>/dev/null | wc -l | tr -d ' ')"
ports="$(ss -H -tn state established 2>/dev/null | awk '{n=split($4,a,":"); print a[n]}' | sort -u | wc -l | tr -d ' ')"
peers="$(ss -H -tn state established 2>/dev/null | awk '{n=split($4,a,":"); sub(":" a[n] "$","",$4); print $4}' | sort -u | wc -l | tr -d ' ')"
top="$(ps -eo pcpu=,comm= --sort=-pcpu 2>/dev/null | head -5 | awk '{cpu=$1; $1=""; name=$0; gsub(/[^0-9.]/,"",cpu); gsub(/[^A-Za-z0-9._-]/,"",name); printf "%s%s:%s", sep, name, cpu; sep=","}' || true)"
set_line() {
  if [ -n "$3" ]; then
    echo "  set $1 { type $2; elements = { $3 }; }"
  else
    echo "  set $1 { type $2; }"
  fi
}
install -d -m 0755 /etc/kombify
{
  echo "table inet ` + egressQuarantineTable + `"
  echo "delete table inet ` + egressQuarantineTable + `"
  echo "table inet ` + egressQuarantineTable + ` {"
  set_line mgmt4 ipv4_addr "$mgmt4_elements"
  set_line mgmt6 ipv6_addr "$mgmt6_elements"
  set_line dns4 ipv4_addr "$dns4_elements"
  set_line dns6 ipv6_addr "$dns6_elements"
  echo "  chain output {"
  echo "    type filter hook output priority -10; policy accept;"
  echo "    oifname \"lo\" accept"
  echo "    ct state established,related accept"
  echo "    icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept"
  echo "    udp sport 68 udp dport 67 accept"
  echo "    udp sport 546 udp dport 547 accept"
  echo "    ip daddr @dns4 udp dport 53 accept"
  echo "    ip daddr @dns4 tcp dport 53 accept"
  echo "    ip6 daddr @dns6 udp dport 53 accept"
  echo "    ip6 daddr @dns6 tcp dport 53 accept"
  echo "    ip daddr @mgmt4 tcp dport 443 accept"
  echo "    ip6 daddr @mgmt6 tcp dport 443 accept"
  echo "    ct state new,invalid counter drop"
  echo "  }"
  echo "  chain forward {"
  echo "    type filter hook forward priority -10; policy accept;"
  if [ -n "$ext" ]; then
    for dev in $ext; do
      echo "    oifname \"$dev\" ct state new,invalid counter drop"
    done
  else
    echo "    ct state new,invalid counter drop"
  fi
  echo "  }"
  echo "}"
} >` + egressQuarantineFile + `.tmp
nft -c -f ` + egressQuarantineFile + `.tmp
mv -f ` + egressQuarantineFile + `.tmp ` + egressQuarantineFile + `
cat >/etc/systemd/system/` + egressQuarantineUnit + ` <<'KOMBIFY_UNIT'
[Unit]
Description=kombify operator egress quarantine
ConditionPathExists=` + egressQuarantineFile + `
Before=network-online.target docker.service
After=network-pre.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f ` + egressQuarantineFile + `
ExecStop=-/usr/sbin/nft delete table inet ` + egressQuarantineTable + `

[Install]
WantedBy=multi-user.target
KOMBIFY_UNIT
chmod 0644 /etc/systemd/system/` + egressQuarantineUnit + `
systemctl daemon-reload
systemctl enable ` + egressQuarantineUnit + ` >/dev/null 2>&1
nft -f ` + egressQuarantineFile + `
nft list table inet ` + egressQuarantineTable + ` >/dev/null
echo "evidence connections=${conns:-0} distinct_ports=${ports:-0} distinct_peers=${peers:-0} top_cpu=${top:-none}"
echo "quarantined=1 mgmt=$mgmt_count"`
}

// releaseEgressQuarantineScript removes the table, the rule file and the boot
// unit's enablement. It touches only the quarantine table, never the
// baseline SMTP block (guardbootstrap SMTPEgressBlockTable). It is idempotent
// and reports quarantined=0 only after the table is confirmed absent.
const releaseEgressQuarantineScript = `set -eu
command -v nft >/dev/null 2>&1 || exit 70
systemctl disable ` + egressQuarantineUnit + ` >/dev/null 2>&1 || true
nft delete table inet ` + egressQuarantineTable + ` >/dev/null 2>&1 || true
rm -f ` + egressQuarantineFile + `
if nft list table inet ` + egressQuarantineTable + ` >/dev/null 2>&1; then
  echo "quarantined=1"
else
  echo "quarantined=0"
fi`
