package routes

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/auth/testidentity"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Single-application update (owner decision D-2026-11-12-06, workspace
// GUARD-RELIABILITY-SECURITY-TARGET §4.5). The `update` action of a
// StackKits-managed application whose fact is `application_update` carries
// {version, digest, acknowledge_untested?, advisory_id?}. The server re-reads
// a fresh fact and re-checks the update setting, the acknowledgement and the
// evidence before it enqueues one owner-approved StackKits
// `use-cases upgrade --apply` on the node; only this service is held while it
// runs. Policy:
//
//   - a checked (tested) version is one click;
//   - an unchecked in-track version needs acknowledge_untested (the owner's
//     own responsibility);
//   - a security fix (advisory_id of a high advisory affecting the installed
//     version, fixed in-track) is admitted in every setting;
//   - with_stackkits_releases admits nothing else per application;
//   - a major version never moves per application.
//
// The update runs as an owner-approved lifecycle job, not as a governed RIL
// card: the StackKits CLI's `use-cases upgrade` declares no executor-bound
// primitive contract (follow-up). It is advertised and admitted only while the
// stack's pinned release catalog dispatches application-release.update; the
// job issues that capability for exactly the admitted release.
//
// The same action with a version of a database component moves that database
// with its data (database_move.go).
const (
	reasonApplicationUpdateUnverified      = "application_update_evidence_unverified"
	reasonApplicationVersionNotOffered     = "application_version_not_offered"
	reasonApplicationDigestMismatch        = "application_digest_mismatch"
	reasonApplicationMajorUpdate           = "application_major_update"
	reasonApplicationUpdateWithStackKits   = "application_update_with_stackkits_releases"
	reasonApplicationUntestedAcknowledge   = "untested_acknowledgement_required"
	reasonApplicationAdvisoryNotFixed      = "advisory_not_fixed_by_version"
	reasonApplicationStackKitUpdatePending = "stackkit_update_pending"
	reasonApplicationUseCaseUnresolved     = "application_use_case_unresolved"
	reasonApplicationUpdateReleaseTooOld   = "stackkits_release_too_old"
	reasonApplicationTestFaultNotPermitted = "test_fault_not_permitted"

	// The pinned release catalog's operation the update dispatches.
	applicationUpdateCatalogOperation = stackkitcommand.ApplicationUpdateOperation
)

// applicationUpdateTarget is the admitted application update of one request.
type applicationUpdateTarget struct {
	useCase string
	// componentRef names the database or cache of a guided move; empty for an
	// application update.
	componentRef string
	offer        appreleases.Offer
}

// applicationUpdateAllowed advertises the per-application update: a verified
// managed application with a newer in-track version the setting offers, a
// resolvable catalog use case and a pinned StackKits release whose catalog
// dispatches the update. Enforcement repeats every condition on a fresh fact
// (admitApplicationUpdate).
func applicationUpdateAllowed(service controlplane.ServiceRuntime, version *serviceVersion, server *controlplane.ServerRuntime, dispatchable func() bool) bool {
	if version == nil || server == nil || version.EvidenceStatus != appreleases.EvidenceVerified ||
		version.UpdateMode != updateModeApplicationUpdate && version.SecurityFix == nil {
		return false
	}
	if serviceregistry.CanonicalManagementState(service.ManagementState) != serviceregistry.ManagementManaged || adoptedApplication(&service) || ownApplicationNameOf(service) != "" ||
		service.MutationLock.Locked() || len(serviceGroupLockSources(service)) != 0 {
		return false
	}
	if version.UpdateSetting == controlplane.StackKitsUpdateWithStackKitsReleases && version.SecurityFix == nil {
		return false
	}
	if applicationUpdateUseCase(stringFromAnyMap(service.Metadata, "image")) == "" {
		return false
	}
	return dispatchable()
}

// admitApplicationUpdate is the server-side policy over a fresh fact. It
// returns the admitted target or the refusal reason code.
func admitApplicationUpdate(version *serviceVersion, request serviceActionRequest, image string, dispatchable bool) (applicationUpdateTarget, string) {
	// The application's own version: while a StackKits upgrade is pending,
	// Current is the StackKits release, whose major says nothing about the
	// application's.
	installed, _ := version.installedApplication()
	if version == nil || version.EvidenceStatus != appreleases.EvidenceVerified || installed == "" {
		return applicationUpdateTarget{}, reasonApplicationUpdateUnverified
	}
	if !dispatchable {
		return applicationUpdateTarget{}, reasonApplicationUpdateReleaseTooOld
	}
	var offer *appreleases.Offer
	for i := range version.NewerVersions {
		if version.NewerVersions[i].Version == request.Version {
			offer = &version.NewerVersions[i]
			break
		}
	}
	if offer == nil {
		return applicationUpdateTarget{}, reasonApplicationVersionNotOffered
	}
	if offer.Digest == "" || offer.Digest != request.Digest {
		return applicationUpdateTarget{}, reasonApplicationDigestMismatch
	}
	if !appreleases.SameMajor(installed, offer.Version) {
		return applicationUpdateTarget{}, reasonApplicationMajorUpdate
	}
	if request.AdvisoryID != "" {
		fix := version.SecurityFix
		if fix == nil || fix.Version != offer.Version || !containsString(fix.Advisories, request.AdvisoryID) {
			return applicationUpdateTarget{}, reasonApplicationAdvisoryNotFixed
		}
	} else {
		if version.UpdateMode == updateModeStackKitUpgrade {
			return applicationUpdateTarget{}, reasonApplicationStackKitUpdatePending
		}
		if version.UpdateSetting == controlplane.StackKitsUpdateWithStackKitsReleases {
			return applicationUpdateTarget{}, reasonApplicationUpdateWithStackKits
		}
	}
	if !offer.Tested && !request.AcknowledgeUntested {
		return applicationUpdateTarget{}, reasonApplicationUntestedAcknowledge
	}
	useCase := applicationUpdateUseCase(image)
	if useCase == "" || !stackkitcommand.ValidApplicationUpdateTarget(useCase, offer.Version, offer.Digest) {
		return applicationUpdateTarget{}, reasonApplicationUseCaseUnresolved
	}
	return applicationUpdateTarget{useCase: useCase, offer: *offer}, ""
}

var applicationUseCases = struct {
	sync.Mutex
	loaded  bool
	slugs   map[string][]string
	catalog stackkitrelease.UseCaseCatalog
}{}

// applicationUpdateUseCase resolves the image's feed application to the one
// catalog use case whose alternatives build its module: the slug the CLI
// takes. A module in no or in several use cases resolves to "".
func applicationUpdateUseCase(image string) string {
	slugs, _ := applicationCatalogNames(image)
	if len(slugs) != 1 {
		return ""
	}
	return slugs[0]
}

// applicationUpdateName is the name StackKits updates the image's application
// by, from stackkitcommand.MinApplicationNameRelease on: an added application
// (a music server next to media) by its own, the main one by its use case.
func applicationUpdateName(image string) string {
	slugs, addOn := applicationCatalogNames(image)
	if len(slugs) != 1 {
		return ""
	}
	return firstNonEmptyString(addOn, slugs[0])
}

// applicationNaming is how the server names an application of a use case. An
// older StackKits there knows only the use case.
func applicationNaming(ctx context.Context, tenantID, workerID string) func(image string) string {
	node, _ := jobs.ReadNodeStackKitRelease(ctx, tenantID, strings.TrimSpace(workerID))
	if node.NamesApplications() {
		return applicationUpdateName
	}
	return applicationUpdateUseCase
}

// applicationCatalogNames are the use cases that build the image's feed
// application, and its add-on when it is one.
func applicationCatalogNames(image string) (slugs []string, addOn string) {
	return applicationCatalogNamesIn(applicationReleasesStatus(), image)
}

func applicationCatalogNamesIn(snapshot appreleases.Status, image string) (slugs []string, addOn string) {
	application, ok := snapshot.Application(image)
	if !ok || application.CatalogModule == "" {
		return nil, ""
	}
	module := application.CatalogModule
	applicationUseCases.Lock()
	defer applicationUseCases.Unlock()
	if !applicationUseCases.loaded {
		// The catalog is the pinned release's (fixed for the process); a
		// failed read is not cached, so the next request tries again.
		catalog, err := stackkitrelease.ResolveUseCaseCatalog()
		if err != nil {
			return nil, ""
		}
		applicationUseCases.catalog, applicationUseCases.slugs, applicationUseCases.loaded = catalog, map[string][]string{}, true
	}
	slugs, found := applicationUseCases.slugs[module]
	if !found {
		slugs = applicationUseCases.catalog.UseCasesForModule(module)
		applicationUseCases.slugs[module] = slugs
	}
	return slugs, applicationUseCases.catalog.AddOnForModule(module)
}

// applicationReleasesStatus is the current verified feed status.
func applicationReleasesStatus() appreleases.Status { return applicationReleases() }

// catalogDispatches reports whether the stack's pinned StackKits release
// catalog lists every operation as dispatchable. An unreadable release or
// catalog dispatches nothing.
func (h *serviceRuntimeHandlers) catalogDispatches(ctx context.Context, tenantID, stackID string, operations ...string) bool {
	catalog, err := h.pinnedCatalog(ctx, tenantID, stackID)
	if err != nil {
		return false
	}
	for _, operation := range operations {
		if catalog.Dispatchable(operation) != nil {
			return false
		}
	}
	return true
}

// pinnedCatalog reads the operations of the stack's pinned StackKits release.
func (h *serviceRuntimeHandlers) pinnedCatalog(ctx context.Context, tenantID, stackID string) (stackkitrelease.AdvancedOperationsCatalog, error) {
	resolve := h.releaseCatalog
	if resolve == nil {
		resolve = func(ctx context.Context, tenantID, stackID string) (stackkitrelease.AdvancedOperationsCatalog, error) {
			release, err := jobs.CachedTargetStackKitReleaseForStack(ctx, tenantID, stackID)
			if err != nil || release == nil {
				return stackkitrelease.AdvancedOperationsCatalog{}, fmt.Errorf("pinned StackKits release is unavailable: %v", err)
			}
			return release.AdvancedOperations()
		}
	}
	return resolve(ctx, tenantID, stackID)
}

// refuseApplicationTestFault keeps a forced failure a fixture-only lever:
// only a test identity the deployment named, acting in its test tenant, may
// ask for one; everyone else is refused before a service is read, replayed or
// enqueued.
func refuseApplicationTestFault(e *httpx.Event, request serviceActionRequest, ownerID, tenantID string) error {
	if request.TestFault == "" || testidentity.IsFixtureCaller(ownerID, tenantID) {
		return nil
	}
	return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "A forced update failure is only available to a test identity in a test tenant", map[string]any{"reason_code": reasonApplicationTestFaultNotPermitted})
}

func applicationUpdateRefusal(e *httpx.Event, reason string) error {
	message := "Application update is not allowed"
	if reason == reasonApplicationUpdateReleaseTooOld {
		message = "This update needs a newer version of your home's software. Update the home first. Nothing was changed."
	}
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, message, map[string]any{"reason_code": reason})
}

// applicationUpdate enqueues one admitted application update. It follows the
// managed job path of the service actions: replay from the durable receipt,
// the owner guardrails, a fresh target, maintenance, then the policy on a
// freshly read fact, and one active action per service.
func (h *serviceRuntimeHandlers) applicationUpdate(e *httpx.Event, tenantID, ownerID, idempotencyKey string, service *controlplane.ServiceRuntime, stack *controlplane.Stack, request serviceActionRequest) error {
	if serviceregistry.CanonicalManagementState(service.ManagementState) != serviceregistry.ManagementManaged || adoptedApplication(service) {
		return applicationUpdateRefusal(e, "service_update_unavailable")
	}
	acknowledged := "0"
	if request.AcknowledgeUntested {
		acknowledged = "1"
	}
	parts := []string{
		tenantID, service.ID, request.Action, strconv.FormatInt(request.ExpectedInventoryRevision, 10),
		request.Version, request.Digest, acknowledged, request.AdvisoryID,
	}
	if request.TestFault != "" {
		// Appended only when set, so every other update keeps its digest; a
		// replay that adds, drops or changes the fault is a different body.
		parts = append(parts, "test_fault="+request.TestFault)
	}
	digest := serviceActionDigest(request.expectedServerID, parts)
	lifecycleRequest := jobs.StackKitLifecycleRequest{
		StackID: stack.ID, StackKitInstanceID: stack.StackKitInstanceID, TenantID: tenantID, OwnerID: ownerID,
		Operation: jobs.StackKitLifecycleApplicationUpdate, OwnerApproved: true, ServiceKey: serviceActionControlKey(service), ServiceID: service.ID,
		DurableJobID: jobs.StackKitServiceActionJobID(tenantID, ownerID, idempotencyKey), ServiceActionDigest: digest,
		ApplicationTestFault: request.TestFault,
	}
	if err := h.refuseKeyHeldByServiceActionCard(e, tenantID, ownerID, idempotencyKey); err != nil {
		return err
	}
	if replayed, replayErr := h.replayServiceAction(e, tenantID, service, request.Action, lifecycleRequest); replayed || replayErr != nil {
		return replayErr
	}
	if service.MutationLock.Locked() {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service is locked", map[string]any{
			"reason": "service_locked", "mutation_lock": serviceMutationLockResponse(service.MutationLock), "unlock_required_action": serviceActionUnfreeze,
		})
	}
	if sources := serviceGroupLockSources(*service); len(sources) != 0 {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application control is locked", map[string]any{
			"reason_code": "application_control_locked", "unlock_required_action": serviceActionUnfreeze, "unlock_service_ids": sources,
		})
	}
	target, targetErr := h.validateServiceActionTarget(e, tenantID, service, stack, request)
	if targetErr != nil {
		return targetErr
	}
	if maintenanceErr := refuseDuringServerMaintenance(e, h.servers, tenantID, controlplane.ServerMaintenanceScope{
		ServerID: target.server.ID, AgentID: target.server.WorkerID,
	}); maintenanceErr != nil {
		return maintenanceErr
	}
	// A fresh node read and the current feed: the request names exactly a
	// version this fact offers, with its digest.
	version := h.serviceVersionFor(e.Request.Context(), *service, target.server, true)
	if version != nil && version.UpdateSetting != "" {
		// Fail closed: an unreadable setting admits only a security fix, as
		// with_stackkits_releases would.
		version.UpdateSetting = controlplane.StackKitsUpdateWithStackKitsReleases
		if setting, ok := jobs.ReadNodeUpdateSetting(e.Request.Context(), tenantID, strings.TrimSpace(target.server.WorkerID)); ok {
			version.UpdateSetting = setting
		}
	}
	// The node regenerates and applies its plan for the update, so an owner
	// guardrail on any service of the stack refuses it, like a stack update.
	if lockedErr := h.refuseLockedStackServices(e, tenantID, stack.ID); lockedErr != nil {
		return lockedErr
	}
	var admitted applicationUpdateTarget
	var reason string
	naming := applicationNaming(e.Request.Context(), tenantID, target.server.WorkerID)
	if version.guidedDatabase() {
		admitted, reason = admitDatabaseMove(version, request, h.closingUseCase(e.Request.Context(), *service, naming), databaseComponentRef(*service),
			h.databaseMoveDispatches(e.Request.Context(), tenantID, stack.ID, target.server.WorkerID, true))
	} else {
		admitted, reason = admitApplicationUpdate(version, request, stringFromAnyMap(service.Metadata, "image"),
			homeRunsApplicationUpdates(e.Request.Context(), tenantID, target.server.WorkerID, true) &&
				h.catalogDispatches(e.Request.Context(), tenantID, stack.ID, applicationUpdateCatalogOperation))
		admitted.useCase = naming(stringFromAnyMap(service.Metadata, "image"))
	}
	if reason != "" {
		return applicationUpdateRefusal(e, reason)
	}
	if !version.fixesVulnerability(admitted.offer.Version) {
		if refusal := tenantguard.RequireChangePlan(e.Request.Context(), tenantID, ownerID); refusal != nil {
			return refusal
		}
	}
	lifecycleRequest.AgentID = target.server.WorkerID
	lifecycleRequest.StackKit = target.stackKit
	lifecycleRequest.UseCase, lifecycleRequest.ApplicationVersion, lifecycleRequest.ApplicationDigest = admitted.useCase, admitted.offer.Version, admitted.offer.Digest
	lifecycleRequest.ApplicationComponentRef = admitted.componentRef
	// kombify checks no single database version, so the owner's approval of a
	// move is an approval of an unchecked one.
	lifecycleRequest.AcceptUntested = !admitted.offer.Tested || admitted.componentRef != ""
	return h.enqueueServiceAction(e, tenantID, stack.ID, service, request.Action, lifecycleRequest)
}
