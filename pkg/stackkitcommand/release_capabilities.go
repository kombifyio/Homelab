package stackkitcommand

import (
	"slices"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// ReleaseCapability is one thing a Guard can do because the StackKits release
// installed on its server allows it.
type ReleaseCapability struct {
	// Name is what Homelab reads and what a command requires.
	Name string
	// ExecutorName is the name on the socket between the two processes of a
	// Guard, empty when it is Name. Set it when the unprivileged process has to
	// take part itself: a Guard before v0.63.4 claims every other name its
	// privileged half reports, also one it does not know.
	ExecutorName string
	// allowed is the measurement. Only the process that holds the release runs it.
	allowed func(installedRelease) bool
}

type installedRelease struct {
	release stackkitrelease.Release
	// catalog is empty when the release carries none, which allows nothing.
	catalog stackkitrelease.AdvancedOperationsCatalog
	// admitted reports that the signed tree was measured under the runtime lock.
	admitted func() bool
}

// SocketName is the name of the capability between the two processes.
func (c ReleaseCapability) SocketName() string {
	if c.ExecutorName != "" {
		return c.ExecutorName
	}
	return c.Name
}

// ReleaseCapabilities is the one list of these capabilities. A capability can
// only be measured by standing here, and the same entry makes the unprivileged
// process pass it on, the heartbeat carry it and Homelab store it.
var ReleaseCapabilities = []ReleaseCapability{
	// The link, member join and member removal steps are mapped by the executor's own code, not
	// by the pinned catalog; the release gate refuses them on an older pin.
	{Name: FederationLinkCapability, ExecutorName: "guardexec.federation-link.v4",
		allowed: func(installedRelease) bool { return true }},
	{Name: IdentityMemberJoinCapability, ExecutorName: "guardexec.identity-member-join.v2",
		allowed: func(installedRelease) bool { return true }},
	{Name: MemberWorkloadRemovalCapability, ExecutorName: "guardexec.member-workload-removal.v2",
		allowed: func(installedRelease) bool { return true }},
	{Name: MemberRestoreDrillCapability, ExecutorName: "guardexec.member-restore-drill.v1",
		allowed: func(i installedRelease) bool { return i.dispatchable(MemberRestoreDrillOperations()...) }},
	{Name: BackupRestoreAbandonCapability, ExecutorName: "guardexec.backup-restore-abandon.v1",
		allowed: func(installedRelease) bool { return true }},
	{Name: InstalledReleaseRestartCapability,
		allowed: func(i installedRelease) bool { return i.release.ManagedRestartSupported() }},
	{Name: ConfirmAccessCapability,
		allowed: func(i installedRelease) bool { return i.release.ConfirmAccessSupported() }},
	{Name: ApplicationAdoptionCapability, allowed: func(i installedRelease) bool {
		return i.dispatchable("application.inspect", "application.adopt", "application.verify", "application.release", "application.control") &&
			RequireApplicationAdoptionRelease(i.catalog) == nil
	}},
	{Name: ApplicationStackCapability, allowed: applicationStackAllowed},
	{Name: OwnApplicationCapability, allowed: func(i installedRelease) bool {
		return applicationStackAllowed(i) && i.dispatchable(OwnApplicationOperations()...)
	}},
	{Name: OwnApplicationCreateCapability, allowed: func(i installedRelease) bool {
		return i.dispatchable(OwnApplicationCreateOperations()...)
	}},
	// The unprivileged process settles an interrupted trial itself.
	{Name: OwnApplicationTrialCapability, ExecutorName: "guardexec.own-application-trial.v1",
		allowed: func(i installedRelease) bool { return i.dispatchable(OwnApplicationTrialOperation) }},
	{Name: ReleaseObservationCapability, ExecutorName: "guardexec.application-release.observe.v1",
		allowed: func(i installedRelease) bool { return RequireReleaseObservation(i.catalog) == nil }},
	{Name: AutomaticApplicationUpdateCapability, ExecutorName: "guardexec.application-update.automatic.v3",
		allowed: func(i installedRelease) bool {
			return RequireAutomaticApplicationUpdate(i.catalog) == nil && i.admitted()
		}},
	// The database move is the release catalog's own entry, checked when the
	// command is rendered; the name says that this Guard knows its component.
	{Name: ApplicationDatabaseMoveCapability, ExecutorName: "guardexec.application-release.database-move.v1",
		allowed: func(installedRelease) bool { return true }},
	// The time limit is the Guard's own; the name says that this one admits it.
	{Name: LongAdvancedChangeCapability, ExecutorName: "guardexec.advanced-change.long.v1",
		allowed: func(installedRelease) bool { return true }},
	{Name: HomeGraphInstallationCapability, ExecutorName: "guardexec.home-graph-installation.v1",
		allowed: func(i installedRelease) bool {
			return i.catalog.DeclaresInput(HomeGraphSyncOperationName, "homeGraphFile", HomeGraphSyncRequestSchema) &&
				i.catalog.DeclaresInput(HomeGraphAdoptionOperationName, "homeGraphAdoptionFile", HomeGraphAdoptionRequestSchema)
		}},
	{Name: HomeGraphAreaRemovalCapability, ExecutorName: "guardexec.home-graph-area-removal.v1",
		allowed: func(i installedRelease) bool {
			return SupportsHomeGraphAreaRemoval(i.catalog)
		}},
	{Name: UpdateInspectionCapability, ExecutorName: "guardexec.application-release.inspect.v1",
		allowed: func(i installedRelease) bool { return RequireUpdateInspection(i.catalog) == nil && i.admitted() }},
	{Name: ApplicationTailoringCapability, ExecutorName: "guardexec.application-tailoring.v1",
		allowed: func(i installedRelease) bool {
			return i.dispatchable(ApplicationTailorPreviewOperation, ApplicationTailorOperation)
		}},
	{Name: ApplicationRelocationCapability, ExecutorName: "guardexec.application-relocation.v1",
		allowed: func(i installedRelease) bool { return i.dispatchable(ApplicationRelocationOperations...) }},
	{Name: ApplicationConnectorCapability, allowed: applicationConnectorAllowed},
	{Name: ReviewedConnectorCapability,
		allowed: func(i installedRelease) bool { return applicationConnectorAllowed(i) && i.catalog.ReviewedConnector() }},
}

// SupportsHomeGraphAreaRemoval checks the exact release at both ends of
// dispatch. A previously advertised capability can outlive a rollback.
func SupportsHomeGraphAreaRemoval(catalog stackkitrelease.AdvancedOperationsCatalog) bool {
	return catalog.DeclaresInput(HomeGraphSyncOperationName, "homeGraphFile", HomeGraphSyncRequestSchema, "area-removal-refs")
}

func applicationStackAllowed(i installedRelease) bool {
	return ReleaseAtLeast(i.release.Receipt().Version, MinApplicationStackRelease) && i.dispatchable(ApplicationStackOperations...)
}

func applicationConnectorAllowed(i installedRelease) bool {
	return i.dispatchable("application.connector", "application.connector.verify")
}

func (i installedRelease) dispatchable(operations ...string) bool {
	return !slices.ContainsFunc(operations, func(operation string) bool { return i.catalog.Dispatchable(operation) != nil })
}

// MeasureReleaseCapabilities returns what the installed release allows. admit
// checks the signed tree; without it nothing that needs that check is allowed.
func MeasureReleaseCapabilities(release stackkitrelease.Release, admit func() error) []ReleaseCapability {
	installed := installedRelease{release: release, admitted: func() bool { return admit != nil && admit() == nil }}
	if catalog, err := release.AdvancedOperations(); err == nil {
		installed.catalog = catalog
	}
	var allowed []ReleaseCapability
	for _, capability := range ReleaseCapabilities {
		if capability.allowed(installed) {
			allowed = append(allowed, capability)
		}
	}
	return allowed
}

func releaseCapabilityNames() []string {
	names := make([]string, len(ReleaseCapabilities))
	for i, capability := range ReleaseCapabilities {
		names[i] = capability.Name
	}
	return names
}
