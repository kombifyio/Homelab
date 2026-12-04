package guardbootstrap

import (
	"errors"
	"strings"

	"github.com/kombifyio/homelab/pkg/guardcompat"
)

const ubuntuHostPackages = "ca-certificates curl docker.io docker-compose-v2 nftables fail2ban unattended-upgrades openssh-server ufw"

// SMTPEgressBlockRule is the one outbound rule the managed host baseline adds
// to its allow-outgoing default (D-2026-12-03-04 section 6.1, "Egress abuse"):
// outbound SMTP on port 25 is denied by default on every Managed VPS. Mail
// submission (465 and 587), HTTPS, DNS, NTP and the management channel keep the
// default allow.
//
// The UFW rule alone only filters the host's OUTPUT path: container traffic
// leaves through FORWARD/DOCKER-USER and bypasses it. The enforcing control is
// therefore the dedicated nftables table SMTPEgressBlockTable, which drops
// TCP/25 for IPv4 and IPv6 on both the output and the forward hook at priority
// -10 (before UFW and Docker), persisted in smtpEgressBlockFile and reloaded at
// boot by smtpEgressBlockUnit. The UFW rule stays as the visible baseline
// posture. The table is separate from the operator egress quarantine
// (kombify_egress_quarantine), so releasing a quarantine never lifts it.
const SMTPEgressBlockRule = "25/tcp"

const (
	SMTPEgressBlockTable = "kombify_smtp_block"
	smtpEgressBlockFile  = "/etc/kombify/smtp-block.nft"
	smtpEgressBlockUnit  = "kombify-smtp-block.service"
	// smtpEgressBlockCheck is the canonical readiness failure name.
	smtpEgressBlockCheck = "smtp_egress_block"
)

// smtpEgressBlockFunction defines kombify_smtp_egress_block, a POSIX shell
// function that converges the SMTP block idempotently: it writes and
// validates the rule file, installs the boot unit (0644) only when it
// changed, enables it, loads the table atomically and verifies both hooks.
// Traffic to loopback and the local container bridges keeps port 25, so only
// mail leaving the host is dropped. Every step returns non-zero on failure
// even when the caller runs it in an || list, where set -e does not apply.
func smtpEgressBlockFunction() string {
	return `kombify_smtp_egress_block() {
  command -v nft >/dev/null 2>&1 || return 1
  install -d -m 0755 /etc/kombify || return 1
  cat >` + smtpEgressBlockFile + `.tmp <<'KOMBIFY_SMTP_BLOCK' || return 1
table inet ` + SMTPEgressBlockTable + `
delete table inet ` + SMTPEgressBlockTable + `
table inet ` + SMTPEgressBlockTable + ` {
  chain output {
    type filter hook output priority -10; policy accept;
    oifname "lo" accept
    oifname "docker0" accept
    oifname "br-*" accept
    tcp dport 25 counter drop
  }
  chain forward {
    type filter hook forward priority -10; policy accept;
    oifname "docker0" accept
    oifname "br-*" accept
    tcp dport 25 counter drop
  }
}
KOMBIFY_SMTP_BLOCK
  chmod 0644 ` + smtpEgressBlockFile + `.tmp || return 1
  nft -c -f ` + smtpEgressBlockFile + `.tmp || return 1
  mv -f ` + smtpEgressBlockFile + `.tmp ` + smtpEgressBlockFile + ` || return 1
  cat >/etc/systemd/system/` + smtpEgressBlockUnit + `.tmp <<'KOMBIFY_SMTP_UNIT' || return 1
[Unit]
Description=kombify outbound SMTP block (TCP/25)
DefaultDependencies=no
ConditionPathExists=` + smtpEgressBlockFile + `
Wants=network-pre.target
Before=network-pre.target docker.service shutdown.target
After=local-fs.target
Conflicts=shutdown.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f ` + smtpEgressBlockFile + `

[Install]
WantedBy=multi-user.target
KOMBIFY_SMTP_UNIT
  chmod 0644 /etc/systemd/system/` + smtpEgressBlockUnit + `.tmp || return 1
  if cmp -s /etc/systemd/system/` + smtpEgressBlockUnit + `.tmp /etc/systemd/system/` + smtpEgressBlockUnit + `; then
    rm -f /etc/systemd/system/` + smtpEgressBlockUnit + `.tmp
  else
    mv -f /etc/systemd/system/` + smtpEgressBlockUnit + `.tmp /etc/systemd/system/` + smtpEgressBlockUnit + ` || return 1
    systemctl daemon-reload || return 1
  fi
  systemctl is-enabled --quiet ` + smtpEgressBlockUnit + ` 2>/dev/null || systemctl enable ` + smtpEgressBlockUnit + ` >/dev/null 2>&1 || return 1
  nft -f ` + smtpEgressBlockFile + ` || return 1
  ` + smtpEgressBlockVerify() + `
}
`
}

// smtpEgressBlockVerify confirms the drop on both hooks. The table is inet,
// so each rule covers IPv4 and IPv6. Output is drained into grep (no -q) so a
// pipefail caller never fails on SIGPIPE.
func smtpEgressBlockVerify() string {
	return "nft list chain inet " + SMTPEgressBlockTable + " output 2>/dev/null | grep -E 'tcp dport 25 .*drop' >/dev/null &&\n" +
		"  nft list chain inet " + SMTPEgressBlockTable + " forward 2>/dev/null | grep -E 'tcp dport 25 .*drop' >/dev/null"
}

func smtpEgressBlockCommand() []string {
	return []string{"/usr/sbin/ufw", "deny", "out", SMTPEgressBlockRule}
}

func ubuntuSSHFirewallCommands() [][]string {
	return [][]string{
		{"/usr/sbin/ufw", "default", "deny", "incoming"},
		{"/usr/sbin/ufw", "default", "allow", "outgoing"},
		{"/usr/sbin/ufw", "allow", "22/tcp"},
		smtpEgressBlockCommand(),
		{"/usr/sbin/ufw", "--force", "enable"},
	}
}

func ubuntuSSHFirewallSetup() string {
	var script strings.Builder
	// Stop nftables before applying UFW: nftables.service's stop can flush rules.
	script.WriteString("systemctl disable --now nftables >/dev/null 2>&1 || true\n")
	for _, command := range ubuntuSSHFirewallCommands() {
		script.WriteString(strings.Join(command, " ") + "\n")
	}
	return script.String()
}

// UbuntuHostBaselinePackages is the package authority for installation and
// version evidence; callers must not maintain a separate Golden Image list.
func UbuntuHostBaselinePackages() []string {
	return strings.Fields(ubuntuHostPackages)
}

// RenderNeutralUbuntuHostBaseline reuses the provider host preparation without
// creating an execution-channel account, copying keys, or enrolling a Guard.
// The caller supplies the immutable OS choice and executes the script as root.
func RenderNeutralUbuntuHostBaseline(version, operation string) (string, error) {
	if UbuntuHostPrepProfile(version) == "" {
		return "", errors.New("host baseline requires Ubuntu " + guardcompat.ProfileReleaseVersion + " or " + guardcompat.ProfileCompatibilityReleaseVersion)
	}
	if operation != "prepare" && operation != "verify" && operation != "check-os" {
		return "", errors.New("host baseline operation must be prepare, verify or check-os")
	}
	script := "#!/bin/bash\nset -Eeuo pipefail\n" +
		"trap 'printf \"KOMBIFY_HOST_BASELINE_FAILURE_LINE:%s\\n\" \"$LINENO\" >&2' ERR\n" +
		". /etc/os-release\n" +
		"test \"$ID\" = ubuntu\n" +
		"test \"$VERSION_ID\" = " + shellQuote(version) + "\n"
	if operation == "check-os" {
		return script, nil
	}
	script += "export LC_ALL=C\nstackkit_ready() {\n" + ubuntuHostReadyTest() + ` &&
    ufw status | grep -q '^Status: active' &&
    ufw status verbose | grep -Eq '^Default: deny \(incoming\), allow \(outgoing\), (deny|disabled) \(routed\)$' &&
    ufw status | awk '
      {
        line=$0
        gsub(/[[:space:]]+/, " ", line)
        sub(/^ /, "", line); sub(/ $/, "", line)
        if (line=="Status: active" || line=="To Action From" || line ~ /^[ -]*$/) next
        if (line ~ /(^| )FWD( |$)/) { unsafe=1; next }
        if (line ~ /^22\/tcp ALLOW( IN)? Anywhere$/ ||
            line ~ /^22\/tcp \(v6\) ALLOW( IN)? Anywhere \(v6\)$/) { ssh=1; next }
        if (line ~ /(^| )(ALLOW|LIMIT)( |$)/) { unsafe=1; next }
        if (line ~ /(^| )(DENY|REJECT)( |$)/) next
        unsafe=1
      }
      END { exit unsafe || !ssh }
    ' || { printf 'KOMBIFY_HOST_BASELINE_FAILURE_CHECK:neutral_firewall\n' >&2; return 1; }
}
`
	if operation == "prepare" {
		script += ubuntuHostPreparation("", ubuntuSSHFirewallSetup())
	}
	script += "stackkit_ready\n"
	return script, nil
}

// These two fragments are the single host-security/package baseline shared by
// neutral image baking and provider first boot. Enrollment/channel state is
// supplied only by the provider wrapper.
func ubuntuHostReadyChecks() []struct{ name, command string } {
	return []struct{ name, command string }{
		{"docker", "docker info >/dev/null 2>&1"},
		{"nft", "command -v nft >/dev/null 2>&1"},
		{"fail2ban_enabled", "systemctl is-enabled --quiet fail2ban"},
		{"fail2ban_active", "systemctl is-active --quiet fail2ban"},
		{"updates_enabled", "systemctl is-enabled --quiet unattended-upgrades"},
		{"updates_active", "systemctl is-active --quiet unattended-upgrades"},
		{"sshd_syntax", "sshd -t >/dev/null 2>&1"},
		// Drain sshd output: grep -q can close the pipe early and make a valid
		// configuration fail under pipefail when sshd receives SIGPIPE.
		{"sshd_password", "sshd -T | grep -x 'passwordauthentication no' >/dev/null"},
		{"sshd_keyboard", "sshd -T | grep -x 'kbdinteractiveauthentication no' >/dev/null"},
		{"firewall_owner", "! command -v ufw >/dev/null 2>&1 || ! ufw status 2>/dev/null | grep -q '^Status: active' || { ! systemctl is-active --quiet nftables && ! systemctl is-enabled --quiet nftables; }"},
	}
}

func ubuntuHostReadyTest() string {
	var script strings.Builder
	for _, check := range ubuntuHostReadyChecks() {
		script.WriteString("  { " + check.command + "; } || { printf 'KOMBIFY_HOST_BASELINE_FAILURE_CHECK:" + check.name + "\\n' >&2; return 1; }\n")
	}
	return script.String() + "  true"
}

// RuntimeHostReadinessScript observes the same baseline first boot prepares.
// It installs no package and accepts no caller-supplied commands or
// configuration. Its one change is the idempotent convergence of the fixed
// outbound SMTP block, so hosts prepared before the block existed self-heal on
// their next rollout instead of failing it; only a host that cannot hold the
// block reports the smtp_egress_block check.
func RuntimeHostReadinessScript() string {
	return "set -euo pipefail\n" +
		"export LC_ALL=C\n" +
		"status_file=/var/lib/kombify/host-prep/v2.status\n" +
		"if test -r \"$status_file\" && grep -qx 'status=failed' \"$status_file\"; then exit 78; fi\n" +
		"if ! test -r \"$status_file\" || ! grep -qx 'status=ready' \"$status_file\"; then exit 75; fi\n" +
		smtpEgressBlockFunction() +
		"kombify_smtp_egress_block || { printf 'KOMBIFY_HOST_BASELINE_FAILURE_CHECK:" + smtpEgressBlockCheck + "\\n' >&2; exit 1; }\n" +
		"stackkit_ready() {\n" + ubuntuHostReadyTest() + " &&\n{ " +
		RenderExecutionChannelUserReadyTest("") + "; } || { printf 'KOMBIFY_HOST_BASELINE_FAILURE_CHECK:execution_channel\\n' >&2; return 1; }\n}\nstackkit_ready\n"
}

// RuntimeHostReadinessFailureCheck returns only a canonical check name. Raw
// command output and other host-controlled names must stay inside custody.
func RuntimeHostReadinessFailureCheck(output string) string {
	for _, line := range strings.Split(output, "\n") {
		name := strings.TrimPrefix(line, "KOMBIFY_HOST_BASELINE_FAILURE_CHECK:")
		if name == line {
			continue
		}
		if name == "execution_channel" || name == smtpEgressBlockCheck {
			return name
		}
		for _, check := range ubuntuHostReadyChecks() {
			if name == check.name {
				return name
			}
		}
	}
	return ""
}

func ubuntuHostPreparation(channelProvisioning, firewallSetup string) string {
	return `export DEBIAN_FRONTEND=noninteractive
for _ in $(seq 1 15); do
  if ! pgrep -x apt >/dev/null && ! pgrep -x apt-get >/dev/null && ! pgrep -x dpkg >/dev/null && ! pgrep -f unattended-upgrade >/dev/null; then break; fi
  sleep 2
done
timeout 40 apt-get -o DPkg::Lock::Timeout=20 -o Acquire::Retries=1 -o Acquire::http::Timeout=10 -o Acquire::https::Timeout=10 update
timeout 90 apt-get install -y -o DPkg::Lock::Timeout=20 -o Acquire::Retries=1 -o Acquire::http::Timeout=10 -o Acquire::https::Timeout=10 ` + ubuntuHostPackages + `
systemctl enable --now docker
` + firewallSetup + `
# Install nftables for the nft binary. Do not start that service: Ubuntu
# cloud-init already owns incoming with ufw (allow 22). Starting the
# service flushes that ruleset and can make 22/443/ICMP silent.
if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q '^Status: active'; then
  ufw allow 22/tcp || true
  # Fail closed: a host that cannot hold the outbound SMTP block is not ready.
  ufw deny out ` + SMTPEgressBlockRule + `
  # apt install nftables enables the unit even though we never start it.
  # That flushes the ufw SSH-only baseline and breaks Docker Compose Apply.
  systemctl disable --now nftables >/dev/null 2>&1 || true
fi
# Outbound SMTP block for host and container egress. Loaded after
# nftables.service is stopped, whose stop flushes the whole ruleset.
` + smtpEgressBlockFunction() + `kombify_smtp_egress_block
systemctl enable --now fail2ban
systemctl enable --now unattended-upgrades
mkdir -p /etc/ssh/sshd_config.d /run/sshd
chmod 0755 /run/sshd
# sshd needs its privilege-separation directory before the syntax check.
# The provider wrapper also establishes its execution channel here.
` + channelProvisioning + `
printf 'PasswordAuthentication no\nKbdInteractiveAuthentication no\n' >/etc/ssh/sshd_config.d/zz-kombify-host-prep.conf
sshd -t
systemctl reload ssh || systemctl reload sshd || true
`
}

func stackKitReadyUbuntuHostPrepV2() string {
	return `#!/bin/bash
set -euo pipefail
state_dir=/var/lib/kombify/host-prep
status_file=$state_dir/v2.status
mkdir -p "$state_dir"
exec 9>"$state_dir/v2.lock"
flock -n 9 || exit 0
stackkit_ready() {
` + ubuntuHostReadyTest() + ` &&
    ` + RenderExecutionChannelUserReadyTest("") + `
}
if grep -qx 'status=ready' "$status_file" 2>/dev/null && stackkit_ready; then exit 0; fi
printf 'status=pending\n' >"$status_file.tmp"
mv -f "$status_file.tmp" "$status_file"
failed() { printf 'status=failed\n' >"$status_file.tmp"; mv -f "$status_file.tmp" "$status_file"; }
trap failed ERR
` + ubuntuHostPreparation(RenderExecutionChannelUserProvisioning(""), "") + `stackkit_ready
printf 'status=ready\n' >"$status_file.tmp"
mv -f "$status_file.tmp" "$status_file"
trap - ERR`
}
