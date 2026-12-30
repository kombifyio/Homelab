// Package guardcompat is the frozen command/enrollment compatibility contract
// between the Homelab control plane and kombify Guard (Guard G01,
// kombify-Techstack-b57.12.1).
//
// It names the contract versions both sides speak and every policy limit the
// first-delivery plan asks G01 to settle: bootstrap and redemption lifetimes,
// key-rotation overlap, command admission lifetime (which is also the upper
// bound on unobserved offline revocation), result clock margin, journal
// entry/payload/disk limits, the deduplication horizon, control-plane
// retention and the connection freshness targets. The owning packages take
// their values from here, so a change to one limit is a reviewed change to the
// contract rather than a drifting local default.
//
// The same package pins the first-delivery managed profile: operating system,
// default and compatibility Ubuntu release, architecture, init system and
// transport. The substrate default guest profile and Ubuntu host-prep
// selection read that pin. No filesystem is named, because neither the Ubuntu
// cloud image pin nor the host baseline states one.
//
// The package imports only the standard library so the control plane, the
// Guard daemon, its journal and its privileged executor can all depend on it.
// Mixed-version admission (what a peer that does not speak these versions may
// still do) is enforced in guardbinding.AdmitMutatingDispatch.
package guardcompat

import "time"

// First-delivery managed profile. A change here changes the substrate default
// guest profile and the Ubuntu host-prep profile selected for that release.
// gRPC with mTLS is not this transport.
const (
	// ProfileOS is the operating system of the initial admitted profile.
	ProfileOS = "linux"
	// ProfileReleaseVersion is the Ubuntu version of the default release.
	ProfileReleaseVersion = "26.04"
	// ProfileReleaseID is the substrate guest profile id of the default release.
	ProfileReleaseID = "ubuntu-" + ProfileReleaseVersion
	// ProfileReleaseTitle is the title of the default guest profile.
	ProfileReleaseTitle = "Ubuntu " + ProfileReleaseVersion + " LTS"
	// ProfileCompatibilityReleaseVersion is the retained Ubuntu compatibility version.
	ProfileCompatibilityReleaseVersion = "24.04"
	// ProfileCompatibilityReleaseID is the substrate guest profile id of that release.
	ProfileCompatibilityReleaseID = "ubuntu-" + ProfileCompatibilityReleaseVersion
	// ProfileCompatibilityReleaseTitle is the title of the compatibility guest profile.
	ProfileCompatibilityReleaseTitle = "Ubuntu " + ProfileCompatibilityReleaseVersion + " LTS"
	// ProfileArchitecture is the machine architecture of the initial profile.
	ProfileArchitecture = "amd64"
	// ProfileInit is the init system the initial profile admits.
	ProfileInit = "systemd"
	// ProfileTransport is the first transport: outbound HTTPS polling.
	ProfileTransport = "https-poll"
)

// Contract versions. A change to any of them is a wire change: add a new
// version next to the old one, never edit one in place.
const (
	// BindingContractVersion names the command binding and outcome-report
	// contract carried in every bound offer.
	BindingContractVersion = "guard.command-binding/v1"
	// BindingCapability is advertised by a Guard that validates bindings,
	// journals intent and result and reports revisions. Only such a Guard is
	// sent mutating work.
	BindingCapability = "guard.command-binding.v1"
	// LegacyContractVersion is stored for a read-only command dispatched to a
	// Guard that does not advertise BindingCapability.
	LegacyContractVersion = "legacy"
	// EnrollCapabilityVersion is printed by `homelab agent enroll --check`;
	// the installer uses it to tell a Guard that can redeem a host-key
	// enrollment from one that cannot.
	EnrollCapabilityVersion = "kombify-guard-enroll/1"
	// JournalSchemaVersion is the highest on-disk journal schema this contract
	// admits. A Guard denies new effects on a newer (or unreadable) schema
	// instead of rewriting it.
	JournalSchemaVersion = 1
)

// Enrollment and credential lifetimes.
const (
	// BootstrapCapabilityTTL bounds how long a provider-issued first-boot
	// capability may wait to be redeemed (image pulls and provider queues can
	// delay a first boot; an abandoned provisioning attempt must not enroll a
	// host days later).
	BootstrapCapabilityTTL = 72 * time.Hour
	// BootstrapRedemptionWindow bounds how long after its first issue the same
	// capability and attempt may replace an unconfirmed credential. The
	// capability's own expiry may close it sooner.
	BootstrapRedemptionWindow = 30 * time.Minute
	// KeyRotationOverlap bounds how long the predecessor host key stays valid
	// after a proven rotation; it only covers requests already in flight. An
	// emergency rotation uses no overlap.
	KeyRotationOverlap = 2 * time.Minute
	// LegacyKeyUpgradeWindow is how long a pending key bind of a bearer-only
	// worker waits for owner approval before it becomes replaceable.
	LegacyKeyUpgradeWindow = 24 * time.Hour
)

// Command admission and deduplication.
const (
	// CommandAuthorityLifetime is how long a typed command stays admissible
	// from its enqueue. The Guard checks it before the effect starts, so it is
	// also the longest a command can be started without the Guard having
	// observed a revocation that happened after dispatch.
	CommandAuthorityLifetime = 15 * time.Minute
	// LegacyAuthorityLifetime is the execution window a Guard grants an
	// offer from a control plane that predates the binding contract.
	LegacyAuthorityLifetime = 10 * time.Minute
	// ResultClockMargin is the skew tolerated between the effect start a Guard
	// reports and the control-plane authority expiry.
	ResultClockMargin = 5 * time.Minute
	// JournalClockMargin extends the Guard's deduplication horizon beyond the
	// authority expiry of a command.
	JournalClockMargin = 15 * time.Minute
	// DeduplicationHorizon is the shortest time a Guard keeps a command ID
	// (entry or tombstone) after dispatch: an expired re-offer is always
	// denied, so the ID must outlive every admissible offer of it.
	DeduplicationHorizon = CommandAuthorityLifetime + JournalClockMargin
	// MinTombstoneAfterAck is the shortest time a deduplication tombstone
	// outlives the acknowledgement of its command.
	MinTombstoneAfterAck = time.Hour
	// SettledCommandRetention is how long the control plane keeps a settled
	// (completed or failed) command row after its authority expired, or after its
	// settlement when that came later, so a late identical report is
	// acknowledged instead of mistaken for a new one.
	SettledCommandRetention = 24 * time.Hour
	// ReofferAfter throttles re-offering a dispatched command that the Guard
	// did not list as held in its journal.
	ReofferAfter = 10 * time.Second
	// MaxKnownCommands bounds the in-flight command IDs a Guard lists in one
	// poll.
	MaxKnownCommands = 64
	// MaxReasonBytes bounds every free-text reason carried on the wire.
	MaxReasonBytes = 512
	// MaxResultRevision bounds the revision number of one command's outcome.
	MaxResultRevision = 1_000
)

// Journal storage limits (Guard side). Unacknowledged and uncertain work is
// never pruned to stay inside them; a journal that cannot reserve space denies
// new effects instead.
const (
	// JournalBudgetBytes is the disk budget of one Guard's journal log.
	JournalBudgetBytes int64 = 256 << 20
	// MaxResultBytes bounds one persisted result; a slot of this size is
	// reserved before a command is admitted (oversized output is truncated
	// into a bounded receipt).
	MaxResultBytes int64 = 24 << 20
	// MaxIntentBytes bounds one persisted intent record (the command payload
	// and its binding).
	MaxIntentBytes int64 = 64 << 10
	// CompactAfterBytes triggers journal compaction.
	CompactAfterBytes int64 = 8 << 20
)

// Connection freshness (engineering targets from the Guard target §7, not
// availability SLAs).
const (
	HeartbeatInterval = 30 * time.Second
	StaleAfter        = 90 * time.Second
	OfflineAfter      = 5 * time.Minute
	ReconnectTarget   = 60 * time.Second
	// CommandRoundTripFreshness bounds how old the last authenticated
	// command/result round trip under the current credential generation may be
	// for the server to read as Connected. A heartbeat alone never does.
	CommandRoundTripFreshness = 24 * time.Hour
	// CommandRoundTripProbeAfter is how old the last round trip of a connected
	// Guard may grow before the control plane sends it a read-only probe
	// command (the typed host update plan). Real commands refresh the evidence
	// too, so a busy Guard is never probed.
	CommandRoundTripProbeAfter = 6 * time.Hour
	// CommandRoundTripProbeInterval is how often the control plane looks for
	// Guards whose round trip is due a probe.
	CommandRoundTripProbeInterval = 15 * time.Minute
)

// Compile-time invariants of the contract: each expression underflows an
// unsigned constant, and so fails the build, when its relation breaks.
const (
	// A redemption retry fits inside the capability lifetime.
	_ = uint64(BootstrapCapabilityTTL - BootstrapRedemptionWindow)
	// A legacy offer never outlives a bound one.
	_ = uint64(CommandAuthorityLifetime - LegacyAuthorityLifetime)
	// The Guard's dedup margin covers the result clock skew.
	_ = uint64(JournalClockMargin - ResultClockMargin)
	// A dispatched command's ID outlives every admissible offer of it.
	_ = uint64(DeduplicationHorizon - CommandAuthorityLifetime - ResultClockMargin)
	// The control plane remembers a settled command at least as long as a
	// Guard may still present it.
	_ = uint64(SettledCommandRetention - DeduplicationHorizon)
	// A rotation overlap ends well before a command admitted under the old key
	// could have expired, so the predecessor key never extends authority.
	_ = uint64(CommandAuthorityLifetime - KeyRotationOverlap)
	// One admitted command (intent plus its reserved result slot) fits the
	// journal budget with room to compact.
	_ = uint64(JournalBudgetBytes - MaxResultBytes - MaxIntentBytes - CompactAfterBytes)
	// At least two heartbeats are missed before a worker reads stale, and
	// stale precedes offline.
	_ = uint64(StaleAfter - 2*HeartbeatInterval)
	_ = uint64(OfflineAfter - StaleAfter)
	// A round trip is never fresher than the heartbeat that must accompany it.
	_ = uint64(CommandRoundTripFreshness - OfflineAfter)
	// A healthy idle Guard gets at least three probe attempts before its round
	// trip goes stale, and a probe is looked for several times per window.
	_ = uint64(CommandRoundTripFreshness - 3*CommandRoundTripProbeAfter - CommandRoundTripProbeInterval)
	_ = uint64(CommandRoundTripProbeAfter - 4*CommandRoundTripProbeInterval)
)
