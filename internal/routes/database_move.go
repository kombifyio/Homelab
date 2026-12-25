package routes

import (
	"context"
	"regexp"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Guided move of an application's database or cache to another version
// (platform-9fsvmg.1). A database changes how it stores data between release
// lines, so its version moves with its data: the node exports the running
// version, imports into a new volume, compares every table and returns to the
// untouched old version when anything fails (StackKits
// application-release.database-move). It is the `update` action of the
// database component with a {version, digest} its fact names, always approved
// by the owner and never started by the automatic update policy; accept_update
// and rollback_update close it like an application update.
const (
	// updateModeDatabaseUpgrade marks a managed database or cache with a newer
	// version its data can move to.
	updateModeDatabaseUpgrade = "database_upgrade"

	databaseMoveCatalogOperation = stackkitcommand.ApplicationDatabaseMoveOperation

	reasonDatabaseComponentUnresolved = "database_component_unresolved"
)

// databaseIndexDigests answers the digest of a database version while the
// release feed names none. It is created on first use so the edition (Full
// Local asks no public registry) is already resolved.
var databaseIndexDigests = sync.OnceValue(appcatalog.NewIndexDigests)

// databaseFactFor evaluates a database container. Only a managed one asks the
// registry for digests the feed lacks; an action that is about to dispatch
// (fresh) waits for the answer, a read projection never does.
func databaseFactFor(ctx context.Context, image, label string, managed, fresh bool) *appreleases.DatabaseFact {
	var digestOf func(string) string
	if managed {
		digestOf = func(tag string) string { return databaseIndexDigests().Digest(ctx, image, tag, fresh) }
	}
	return applicationReleases().Database(image, label, digestOf)
}

// applyDatabaseFact adds the database fact of a managed service. With a newer
// version its data can move to, that move is the update, unless a StackKits
// upgrade is pending, which goes first. A home that cannot run the move
// (homeRunsUpdates) is offered none of the versions.
func applyDatabaseFact(version *serviceVersion, fact *appreleases.DatabaseFact, homeRunsUpdates bool) {
	version.Database = fact
	best := fact.Best()
	if best == nil || !fact.GuidedMove {
		return
	}
	if !homeRunsUpdates {
		withheld := *fact
		withheld.NewerVersions = nil
		version.Database = &withheld
		if version.UpdateMode != updateModeStackKitUpgrade {
			version.ReasonCode = reasonApplicationUpdateReleaseTooOld
		}
		return
	}
	if version.UpdateMode == updateModeStackKitUpgrade {
		return
	}
	if version.Current == "" {
		version.Current = fact.Current
	}
	tested := best.Tested
	version.Latest, version.UpdateAvailable, version.UpdateMode, version.ReasonCode = best.Version, true, updateModeDatabaseUpgrade, ""
	version.LatestDigest, version.Tested, version.ReleaseNotesURL = best.Digest, &tested, best.ReleaseNotesURL
	version.Recommendation, version.NewerVersions = best.Recommendation, fact.NewerVersions
}

var databaseComponentPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// databaseComponentRef is the StackKits component ID of a managed database:
// the Compose service of its application's workload. A component any other
// runtime started has none.
func databaseComponentRef(service controlplane.ServiceRuntime) string {
	identity := stringMapFromAny(service.Metadata["runtime_identity"])
	if identity["kind"] != "docker_compose_service" || !databaseComponentPattern.MatchString(identity["service"]) {
		return ""
	}
	return identity["service"]
}

// applicationComponents returns the managed components of the service's
// application on its server, the service itself left out. Rows are compared in
// one listing, because a caller may have rewritten the service's server ID.
func applicationComponents(service controlplane.ServiceRuntime, rows []controlplane.ServiceRuntime) []controlplane.ServiceRuntime {
	own := service
	for i := range rows {
		if rows[i].ID == service.ID {
			own = rows[i]
			break
		}
	}
	key := applicationKeyForService(own)
	if key == "" || key == appcatalog.SystemKey {
		return nil
	}
	var components []controlplane.ServiceRuntime
	for i := range rows {
		if rows[i].ID == own.ID || rows[i].ServerID != own.ServerID || rows[i].StackID != own.StackID ||
			serviceregistry.CanonicalManagementState(rows[i].ManagementState) != serviceregistry.ManagementManaged ||
			applicationKeyForService(rows[i]) != key {
			continue
		}
		components = append(components, rows[i])
	}
	return components
}

// databaseUseCase resolves the name (use case, or added application) of the application a database belongs
// to from the application's other components. Components that name several use
// cases, or none, resolve to "": nothing is guessed.
func databaseUseCase(components []controlplane.ServiceRuntime, naming func(string) string) string {
	useCase := ""
	for i := range components {
		slug := naming(stringFromAnyMap(components[i].Metadata, "image"))
		if slug == "" || slug == useCase {
			continue
		}
		if useCase != "" {
			return ""
		}
		useCase = slug
	}
	return useCase
}

// closingUseCase is the use case whose release operation a service closes: its
// own, or for a database or cache StackKits can move the one of its
// application. A database without a guided move has no operation to close.
func (h *serviceRuntimeHandlers) closingUseCase(ctx context.Context, service controlplane.ServiceRuntime, naming func(string) string) string {
	image := stringFromAnyMap(service.Metadata, "image")
	if useCase := naming(image); useCase != "" {
		return useCase
	}
	fact := applicationReleases().Database(image, stringFromAnyMap(service.Metadata, "image_version"), nil)
	if databaseComponentRef(service) == "" || fact == nil || !fact.GuidedMove {
		return ""
	}
	return databaseUseCase(applicationComponents(service, h.resolverFor(ctx).listed(ctx, service.TenantID, service.StackID)), naming)
}

// databaseMoveAllowed advertises the guided move: a managed database whose
// fact offers a version with its digest, an application and component the node
// can name, no owner lock on the application, and a server whose StackKits
// release moves databases. admitDatabaseMove repeats it on a fresh fact.
func (h *serviceRuntimeHandlers) databaseMoveAllowed(ctx context.Context, service controlplane.ServiceRuntime, version *serviceVersion, server *controlplane.ServerRuntime) bool {
	if version == nil || server == nil || version.UpdateMode != updateModeDatabaseUpgrade ||
		adoptedApplication(&service) || ownApplicationNameOf(service) != "" ||
		service.MutationLock.Locked() || len(serviceGroupLockSources(service)) != 0 || databaseComponentRef(service) == "" {
		return false
	}
	movable := false
	for i := range version.NewerVersions {
		movable = movable || version.NewerVersions[i].Digest != ""
	}
	if !movable {
		return false
	}
	components := applicationComponents(service, h.resolverFor(ctx).listed(ctx, service.TenantID, service.StackID))
	for i := range components {
		if components[i].MutationLock.Locked() {
			return false
		}
	}
	return databaseUseCase(components, applicationUpdateUseCase) != "" && h.databaseMoveDispatches(ctx, service.TenantID, service.StackID, server.WorkerID, false)
}

// databaseMoveDispatches reports whether the server can run a guided move:
// both its installed StackKits release and the pinned one have to support it.
func (h *serviceRuntimeHandlers) databaseMoveDispatches(ctx context.Context, tenantID, stackID, workerID string, fresh bool) bool {
	return homeRunsApplicationUpdates(ctx, tenantID, workerID, fresh) &&
		h.catalogDispatches(ctx, tenantID, stackID, databaseMoveCatalogOperation)
}

// homeRunsApplicationUpdates reports whether the server can carry out an
// application update or database move. Both run on the StackKits release
// installed there, which stays behind the pinned one until the owner approves
// its update. A server without a reported or recorded release runs none. fresh re-reads the
// server for an action that is about to dispatch.
func homeRunsApplicationUpdates(ctx context.Context, tenantID, workerID string, fresh bool) bool {
	read := cachedNodeStackKitsUpdate
	if fresh {
		read = jobs.ReadNodeStackKitRelease
	}
	node, _ := read(ctx, tenantID, strings.TrimSpace(workerID))
	return node.RunsApplicationUpdates()
}

// admitDatabaseMove is the server-side policy of a guided move over a fresh
// fact. It returns the admitted target or the refusal reason code. The update
// setting does not apply: a database never moves without the owner, and no
// StackKits release moves its data.
func admitDatabaseMove(version *serviceVersion, request serviceActionRequest, useCase, componentRef string, dispatchable bool) (applicationUpdateTarget, string) {
	switch {
	case version.UpdateMode == updateModeStackKitUpgrade:
		return applicationUpdateTarget{}, reasonApplicationStackKitUpdatePending
	case !dispatchable:
		return applicationUpdateTarget{}, reasonApplicationUpdateReleaseTooOld
	case request.AdvisoryID != "":
		return applicationUpdateTarget{}, reasonApplicationAdvisoryNotFixed
	}
	for _, offer := range version.Database.NewerVersions {
		if offer.Version != request.Version {
			continue
		}
		switch {
		case offer.Digest == "" || offer.Digest != request.Digest:
			return applicationUpdateTarget{}, reasonApplicationDigestMismatch
		case componentRef == "":
			return applicationUpdateTarget{}, reasonDatabaseComponentUnresolved
		case useCase == "" || !stackkitcommand.ValidApplicationUpdateTarget(useCase, offer.Version, offer.Digest):
			return applicationUpdateTarget{}, reasonApplicationUseCaseUnresolved
		}
		return applicationUpdateTarget{useCase: useCase, componentRef: componentRef, offer: offer}, ""
	}
	return applicationUpdateTarget{}, reasonApplicationVersionNotOffered
}

// guidedDatabase reports a database whose `update` is the guided move.
func (v *serviceVersion) guidedDatabase() bool {
	return v != nil && v.Database != nil && v.Database.GuidedMove
}
