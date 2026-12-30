// Package guardlayout installs and migrates the privilege-split layout of a
// kombify Guard host: a dedicated unprivileged system user for the daemon, a
// socket-activated privileged executor, and the protected state directories
// between them. The unit files are embedded here so the installer, the
// migration and the documentation share one source.
package guardlayout

import (
	"fmt"
	"strings"
)

// Unit and file names.
const (
	AgentUnit          = "homelab-agent.service"
	ExecutorSocketUnit = "homelab-guard-executor.socket"
	ExecutorUnit       = "homelab-guard-executor@.service"
	RILKeysUnit        = "homelab-ril-keys.service"
	RILKeysTimer       = "homelab-ril-keys.timer"
	LegacyUnitSuffix   = ".legacy"
	configRoot         = "/etc/homelab"
	stateRoot          = "/var/lib/homelab"
	ExecutorEnvFile    = configRoot + "/executor.env"
	// Separate root-owned opt-in survives layout reapply; absent keeps moves off.
	PaperworkMoveEnvFile = configRoot + "/paperwork-move.env"
	ExecutorStateDir     = stateRoot + "-guard-executor"
	GuardStateDir        = stateRoot + "/guard"
	HandoffDir           = stateRoot + "/guard-handoff"
	RuntimeDir           = "/run/homelab-guard"
	// EnrollmentFile is where the Guard keeps the enrollment response with its
	// worker credential; the daemon owns it, the executor cannot see it.
	EnrollmentFile = configRoot + "/agent-enrollment.json"
)

// ExecutorInstancePrefix starts the name of every instance systemd spawns
// from ExecutorUnit: the socket accepts each connection into its own unit
// (homelab-guard-executor@<n>-<pid>-<uid>.service), one per Guard command.
const ExecutorInstancePrefix = "homelab-guard-executor@"

// IsExecutorInstance reports whether a systemd unit name is one per-connection
// instance of the privileged executor or of the terminal executor. Such an
// instance is Guard plumbing that lives for one command or one terminal
// session, never a service of the host.
func IsExecutorInstance(unit string) bool {
	unit = strings.ToLower(strings.TrimSpace(unit))
	for _, prefix := range []string{ExecutorInstancePrefix, TerminalInstancePrefix} {
		if strings.HasPrefix(unit, prefix) && strings.HasSuffix(unit, ".service") && len(unit) > len(prefix)+len(".service") {
			return true
		}
	}
	return false
}

// UnitParams parameterize the embedded units.
type UnitParams struct {
	BinaryPath     string
	OperationsPath string
	GuardUser      string
	// SocketPath is the privileged executor's socket.
	SocketPath string
	// TypeLines are the Type/notify/watchdog lines of the daemon; an older
	// binary that cannot signal readiness keeps Type=simple.
	NotifyReady bool
	// PowerEnabled admits the UPS-aware ordered shutdown on the privileged
	// executor. The owner turns it on explicitly; off keeps every power
	// request refused.
	PowerEnabled bool
	// PowerServices and PowerStorageUnits are the root-owned admission lists
	// the executor accepts from the daemon.
	PowerServices     []string
	PowerStorageUnits []string
}

// AgentUnitText renders the unprivileged daemon's unit. It holds the network,
// the host identity, the access token and the journal, and nothing else: it
// cannot gain privileges, cannot write outside its own state, and has no
// capabilities. Every host effect goes through the executor socket.
func AgentUnitText(p UnitParams) string {
	typeLines := "Type=simple"
	if p.NotifyReady {
		typeLines = "Type=notify\nNotifyAccess=main\nWatchdogSec=120"
	}
	return strings.TrimLeft(fmt.Sprintf(`
[Unit]
Description=kombify Guard (unprivileged node daemon)
Documentation=https://docs.kombify.io
After=network-online.target homelab-guard-executor.socket
Wants=network-online.target homelab-guard-executor.socket

[Service]
%[1]s
User=%[2]s
Group=%[2]s
EnvironmentFile=-/etc/homelab/agent.env
EnvironmentFile=-/etc/homelab/paperwork-move.env
ExecStart=%[3]s agent --transport=https --enrollment-file=%[6]s --wait-for-enrollment
Restart=always
RestartSec=15
TimeoutStopSec=20
# Stopping the Guard stops everything it started, and (through PartOf on the
# executor) the privileged executions it requested.
KillMode=control-group
Environment=HOMELAB_ACCESS_MANIFEST=/opt/stackkit/.stackkit/access.json,/root/my-homelab/.stackkit/access.json
Environment=HOMELAB_AGENT_EXECUTABLE_PATH=%[3]s
Environment=HOMELAB_OPERATIONS_EXECUTABLE_PATH=%[4]s
Environment=HOMELAB_GUARD_EXECUTOR_SOCKET=%[5]s

# Its own protected state: identity key, journal, enrollment copy (0700) and the
# handoff directory shared with the executor.
StateDirectory=homelab/guard homelab/guard-handoff
StateDirectoryMode=0700
# The enrollment file is the one path outside its state the daemon may write: a
# revoked Guard has to empty it (the file lives in the root-owned /etc/homelab,
# so it is bound read-write as a file; the directory stays read-only and the file
# can be emptied but not replaced or unlinked). "-" ignores a host that has none.
ReadWritePaths=-%[6]s
RuntimeDirectory=homelab-guard
RuntimeDirectoryMode=0750
UMask=0077

# Hardening. The daemon holds credentials and talks to the network, so it gets
# no privileges at all.
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
RestrictSUIDSGID=yes
RestrictRealtime=yes
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK

[Install]
WantedBy=multi-user.target
`, typeLines, p.GuardUser, p.BinaryPath, p.OperationsPath, p.SocketPath, EnrollmentFile), "\n")
}

// ExecutorSocketText renders the socket only the daemon's group can reach.
func ExecutorSocketText(p UnitParams) string {
	return strings.TrimLeft(fmt.Sprintf(`
[Unit]
Description=kombify Guard privileged executor socket
Documentation=https://docs.kombify.io

[Socket]
ListenStream=%[1]s
SocketMode=0660
SocketUser=root
SocketGroup=%[2]s
Accept=yes
MaxConnections=16
DirectoryMode=0755

[Install]
WantedBy=sockets.target
`, p.SocketPath, p.GuardUser), "\n")
}

// ExecutorUnitText renders the privileged executor, one instance per
// connection. It runs as root because StackKits effects need it (packages under
// /usr, configuration under /etc, containers, reboot); what it gives up is
// everything the daemon's credentials and the kernel do not need to reach.
func ExecutorUnitText(p UnitParams) string {
	return strings.TrimLeft(fmt.Sprintf(`
[Unit]
Description=kombify Guard privileged executor (%%i)
Documentation=https://docs.kombify.io
# Restarting or stopping the Guard ends every execution it requested.
PartOf=homelab-agent.service

[Service]
User=root
StandardInput=socket
StandardOutput=socket
StandardError=journal
EnvironmentFile=-%[2]s
EnvironmentFile=-/etc/homelab/paperwork-move.env
ExecStart=%[1]s guard-executor serve
KillMode=control-group
# An application update that is stopped halfway first brings the application and
# its data back (applicationUpdateRollbackGrace). Every other command ends at once.
TimeoutStopSec=31min

# Privilege set: root, because StackKits installs packages and converges host
# configuration. NoNewPrivileges stays off for apt's and dpkg's helpers and
# ProtectSystem stays off because the same path cannot be both read-only and
# writable for /usr. The identity key, the journal and the enrollment are hidden
# from everything the executor starts.
NoNewPrivileges=no
PrivateTmp=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectClock=yes
ProtectControlGroups=yes
LockPersonality=yes
RestrictRealtime=yes
SystemCallArchitectures=native
# Neutral images have no enrollment file. Ignore only that missing path;
# each socket-activated instance hides it once enrollment has created it.
InaccessiblePaths=/var/lib/homelab/guard -%[3]s
`, p.BinaryPath, ExecutorEnvFile, EnrollmentFile), "\n")
}

// ExecutorEnvText is the executor's own environment: settings only root may
// change, never taken from a request.
func ExecutorEnvText(p UnitParams) string {
	power := ""
	if p.PowerEnabled {
		power = "HOMELAB_GUARD_EXECUTOR_POWER=1\n"
		power += "HOMELAB_GUARD_EXECUTOR_POWER_SERVICES=" + strings.Join(p.PowerServices, ",") + "\n"
		power += "HOMELAB_GUARD_EXECUTOR_POWER_STORAGE_UNITS=" + strings.Join(p.PowerStorageUnits, ",") + "\n"
	}
	return strings.TrimLeft(fmt.Sprintf(`
# kombify Guard privileged executor environment. Root-owned; requests cannot change it.
HOMELAB_ACCESS_MANIFEST=/opt/stackkit/.stackkit/access.json,/root/my-homelab/.stackkit/access.json
HOMELAB_STACKKIT_RELEASE_PIN=/app/.stackkit/stackkits-release-pin.json
HOMELAB_STACKKIT_RELEASE_CACHE=/var/lib/homelab/.stackkit/releases
HOMELAB_AGENT_EXECUTABLE_PATH=%[1]s
HOMELAB_OPERATIONS_EXECUTABLE_PATH=%[2]s
HOMELAB_GUARD_USER=%[3]s
%[4]s# Unsigned local builds are refused unless an operator sets this explicitly:
# HOMELAB_GUARD_ALLOW_UNSIGNED_UPDATES=1
`, p.BinaryPath, p.OperationsPath, p.GuardUser, power), "\n")
}

// The root-only refresh can bootstrap a previously paired host; it checks the
// current applied profile at the network dial and fails closed if unknown. The
// evidence of that profile can lie in a person's own home folder.
func RILKeysUnitText(p UnitParams) string {
	return strings.TrimLeft(fmt.Sprintf(`
[Unit]
Description=kombify RIL public verification key refresh
After=network-online.target
[Service]
Type=oneshot
User=root
ExecStart=%s guard-executor ril-keys-refresh
NoNewPrivileges=yes
PrivateTmp=yes
ProtectHome=read-only
ProtectSystem=strict
StateDirectory=homelab-guard-executor
StateDirectoryMode=0700
ReadWritePaths=/etc/homelab /run
`, p.BinaryPath), "\n")
}
func RILKeysTimerText() string {
	return strings.TrimLeft(`
[Unit]
Description=Refresh kombify RIL verification keys
[Timer]
OnBootSec=15s
OnUnitActiveSec=20s
Unit=homelab-ril-keys.service
[Install]
WantedBy=timers.target
`, "\n")
}
