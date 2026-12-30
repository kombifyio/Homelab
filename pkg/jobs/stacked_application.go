package jobs

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// The one answer to "which stacked application does this row run, and what
// did its owner choose" for the two Stack it integrations (D-2026-12-16-14/15).
// Matching is by whole Compose project only: StackKits runs an own
// application as project stackkit-own-<name>-<nodeRef>, so a row belongs to
// application N exactly when its project equals that string for the server's
// node. No name is ever matched by prefix.

const (
	ownApplicationProjectPrefix = "stackkit-own-"
	adoptionStateStacked        = "stacked"
	adoptionStateReleased       = "released"
	ownApplicationStateRemoved  = "removed"
	homeSiteRef                 = "home"
	stackKitCatalogRefKey       = "stackkit_catalog_ref"
	stackKitRecordKey           = "stackkit"
)

// StackedApplication is one own application of a server, adopted with Stack it
// or created, and the integrations its owner currently chose.
type StackedApplication struct {
	Name    string
	Project string
	// Created marks an application without a Stack it record: it was made from
	// a document and never was another container.
	Created      bool
	Security     bool
	Monitoring   bool
	SourceImage  string
	SourceImages map[string]string
}

// OwnApplicationProject is the Compose project of a row StackKits runs as an
// own application, or "".
func OwnApplicationProject(service controlplane.ServiceRuntime) string {
	identity, _ := service.Metadata["runtime_identity"].(map[string]any)
	project, _ := identity["project"].(string)
	kind, _ := identity["kind"].(string)
	if kind != "docker_compose_service" || !strings.HasPrefix(project, ownApplicationProjectPrefix) || len(project) <= len(ownApplicationProjectPrefix) {
		return ""
	}
	return project
}

// OwnApplicationNodeRef is the node an own application of the stack runs on.
// An own application needs a Direct Compose Home core, and each kit places it
// on its single home-site node (basement-kit main, modern-homelab home-main).
// The kit is read the way the rest of Homelab reads it: the recorded rollout
// binding, else stackkit_foundation, stackkit_catalog_ref, stackkit or kit
// in the runtime summary or the config, also under their metadata and options
// maps, with any @version suffix removed. A kit without exactly one home node,
// or none found, gives no node: the optional integrations then resolve
// nothing (fail closed).
func OwnApplicationNodeRef(stack *controlplane.Stack) (string, bool) {
	nodes, err := localExecutionNodes(NormalizeStackKitRef(stackKitOfStack(stack)))
	if err != nil {
		return "", false
	}
	nodeRef, found := "", 0
	for _, node := range nodes {
		if node.SiteRef == homeSiteRef {
			nodeRef, found = node.NodeRef, found+1
		}
	}
	return nodeRef, found == 1
}

// RunsOwnApplications reports whether the server that owns specNodeRef is the
// node of its stack that runs own applications, and names that node. The one
// server of a one-node kit is it whatever it is called; a server of a
// multi-node kit must be bound to it.
func RunsOwnApplications(stack *controlplane.Stack, specNodeRef string) (string, bool) {
	nodeRef, ok := OwnApplicationNodeRef(stack)
	if !ok {
		return "", false
	}
	owned, err := StackKitNodeRefForAgent(NormalizeStackKitRef(stackKitOfStack(stack)), specNodeRef)
	return nodeRef, err == nil && owned == nodeRef
}

func stackKitOfStack(stack *controlplane.Stack) string {
	if stack == nil {
		return ""
	}
	for _, values := range []map[string]any{stack.Config, stack.RuntimeSummary} {
		if binding, ok := DecodeStackKitRolloutBinding(values[StackKitRolloutBindingResultField]); ok && binding.StackKit != "" {
			return stripKitVersion(binding.StackKit)
		}
	}
	for _, key := range []string{"stackkit_foundation", stackKitCatalogRefKey, stackKitRecordKey, "kit"} {
		for _, values := range []map[string]any{stack.RuntimeSummary, stack.Config} {
			for _, scope := range []map[string]any{values, nestedMap(values, "metadata"), nestedMap(values, "options")} {
				if kit := strings.TrimSpace(stringFromInterface(scope[key])); kit != "" {
					return stripKitVersion(kit)
				}
			}
		}
	}
	return ""
}

func nestedMap(values map[string]any, key string) map[string]any {
	nested, _ := values[key].(map[string]any)
	return nested
}

func stripKitVersion(kit string) string {
	kit, _, _ = strings.Cut(strings.TrimSpace(kit), "@")
	return kit
}

// ResolveStackedApplications returns, keyed by Compose project, the own
// applications of one server: the newest Stack it record of each name on
// that server whose adoption stands (stacked or released), and every
// application without such a record that the node's signed status names as
// created and not removed. The node's newest signed status for exactly that
// project takes precedence: removed means not stacked, and its integration
// options and source image replace the record's. Several rows can carry one
// project (the services of a project, a retained row before a recreate) and
// several original rows one name; the choice never depends on row order (see
// newerStatus and newerAdoption).
func ResolveStackedApplications(rows []controlplane.ServiceRuntime, serverID, nodeRef string) map[string]StackedApplication {
	out := map[string]StackedApplication{}
	if serverID == "" || nodeRef == "" {
		return out
	}
	statuses := ownApplicationStatuses(rows, serverID, nodeRef)
	adoptions := newestAdoptions(rows, serverID, nodeRef)
	for project, status := range statuses {
		if app, created := createdApplication(project, status, adoptions); created {
			out[project] = app
		}
	}
	for project, record := range adoptions {
		if record.State != adoptionStateStacked && record.State != adoptionStateReleased {
			continue
		}
		app := StackedApplication{Name: record.Name, Project: project, SourceImage: record.SourceImage, SourceImages: record.SourceImages}
		options := record.IntegrationOptions
		// A status from before this application was (re)stacked belongs to
		// an earlier generation and is ignored. A record written before
		// stacked_at existed has none and keeps every status.
		if status, ok := statuses[project]; ok && (record.StackedAt == nil || !status.At.Before(*record.StackedAt)) {
			if status.State == ownApplicationStateRemoved {
				continue
			}
			if status.IntegrationOptions != nil {
				options = status.IntegrationOptions
			}
			if status.SourceImage != "" {
				app.SourceImage = status.SourceImage
			}
			if len(status.SourceImages) != 0 {
				app.SourceImages = status.SourceImages
			}
		}
		if options != nil {
			app.Security, app.Monitoring = options.SecurityObservability, options.MonitoringIntegration
		}
		out[project] = app
	}
	return out
}

// createdApplication is the application a signed status speaks for when no
// Stack it record does: there is none, or the one of that name was given back
// before the status was signed. A status that states no choices or names a
// removed application gives none.
func createdApplication(project string, status OwnApplicationStatus, adoptions map[string]OwnApplicationAdoption) (StackedApplication, bool) {
	record, adopted := adoptions[project]
	if status.State == "" || status.State == ownApplicationStateRemoved || status.IntegrationOptions == nil ||
		(adopted && (adoptionStands(record) || !status.At.After(record.ProjectedAt))) {
		return StackedApplication{}, false
	}
	app := StackedApplication{
		Name: status.Name, Project: project, Created: true, SourceImage: status.SourceImage, SourceImages: status.SourceImages,
		Security: status.IntegrationOptions.SecurityObservability, Monitoring: status.IntegrationOptions.MonitoringIntegration,
	}
	if app.SourceImage == "" {
		app.SourceImage = status.Image
	}
	return app, true
}

type candidate[T any] struct {
	value T
	rowID string
}

// newestAdoptions keeps, per project of the server, the newest Stack it record
// of any state, so a later restore outranks an earlier stack.
func newestAdoptions(rows []controlplane.ServiceRuntime, serverID, nodeRef string) map[string]OwnApplicationAdoption {
	best := map[string]candidate[OwnApplicationAdoption]{}
	for i := range rows {
		if rows[i].ServerID != serverID {
			continue
		}
		record, ok := ReadOwnApplicationAdoption(&rows[i])
		if !ok {
			continue
		}
		project := ownApplicationProjectPrefix + record.Name + "-" + nodeRef
		prior, seen := best[project]
		if seen && record.ProjectedAt.Equal(prior.value.ProjectedAt) && adoptionStands(record) && adoptionStands(prior.value) {
			// A tie between two standing records enables only what both chose.
			record.IntegrationOptions = commonIntegrations(record.IntegrationOptions, prior.value.IntegrationOptions)
			prior.value.IntegrationOptions = record.IntegrationOptions
			best[project] = prior
		}
		if !seen || newerAdoption(record, rows[i].ID, prior.value, prior.rowID) {
			best[project] = candidate[OwnApplicationAdoption]{value: record, rowID: rows[i].ID}
		}
	}
	out := make(map[string]OwnApplicationAdoption, len(best))
	for project, c := range best {
		out[project] = c.value
	}
	return out
}

// newerAdoption orders two records of one name: the later ProjectedAt wins; a
// record without a time is older than any with one; on a tie the record whose
// adoption no longer stands wins (fail closed), then the smaller row ID.
func newerAdoption(a OwnApplicationAdoption, aRow string, b OwnApplicationAdoption, bRow string) bool {
	if !a.ProjectedAt.Equal(b.ProjectedAt) {
		return a.ProjectedAt.After(b.ProjectedAt)
	}
	aStands, bStands := adoptionStands(a), adoptionStands(b)
	if aStands != bStands {
		return !aStands
	}
	return aRow < bRow
}

// ownApplicationStatuses are the node's newest signed statuses of the server's
// own-application rows, keyed by project, kept only where the status names
// exactly the application of that project.
func ownApplicationStatuses(rows []controlplane.ServiceRuntime, serverID, nodeRef string) map[string]OwnApplicationStatus {
	best := map[string]candidate[OwnApplicationStatus]{}
	for i := range rows {
		if rows[i].ServerID != serverID {
			continue
		}
		project := OwnApplicationProject(rows[i])
		if project == "" {
			continue
		}
		status, ok := ReadOwnApplicationStatus(&rows[i])
		if !ok || project != ownApplicationProjectPrefix+status.Name+"-"+nodeRef {
			continue
		}
		prior, seen := best[project]
		if seen && status.At.Equal(prior.value.At) && status.State != ownApplicationStateRemoved && prior.value.State != ownApplicationStateRemoved {
			// A tie between two live statuses enables only what both chose.
			status.IntegrationOptions = commonIntegrations(status.IntegrationOptions, prior.value.IntegrationOptions)
			prior.value.IntegrationOptions = status.IntegrationOptions
			best[project] = prior
		}
		if !seen || newerStatus(status, rows[i].ID, prior.value, prior.rowID) {
			best[project] = candidate[OwnApplicationStatus]{value: status, rowID: rows[i].ID}
		}
	}
	out := make(map[string]OwnApplicationStatus, len(best))
	for project, c := range best {
		out[project] = c.value
	}
	return out
}

// newerStatus orders two statuses of one project: the later At wins; a status
// without a time is older than any with one; on a tie removed wins, then the
// one that chose fewer integrations (fail closed), then the smaller row ID.
func newerStatus(a OwnApplicationStatus, aRow string, b OwnApplicationStatus, bRow string) bool {
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	aRemoved, bRemoved := a.State == ownApplicationStateRemoved, b.State == ownApplicationStateRemoved
	if aRemoved != bRemoved {
		return aRemoved
	}
	if ac, bc := chosenIntegrations(a.IntegrationOptions), chosenIntegrations(b.IntegrationOptions); ac != bc {
		return ac < bc
	}
	return aRow < bRow
}

func adoptionStands(record OwnApplicationAdoption) bool {
	return record.State == adoptionStateStacked || record.State == adoptionStateReleased
}

// commonIntegrations keeps only the integrations both chose; an unstated
// choice is off.
func commonIntegrations(a, b *StackItIntegrationOptions) *StackItIntegrationOptions {
	out := &StackItIntegrationOptions{}
	if a != nil && b != nil {
		out.SecurityObservability = a.SecurityObservability && b.SecurityObservability
		out.MonitoringIntegration = a.MonitoringIntegration && b.MonitoringIntegration
	}
	return out
}

func chosenIntegrations(options *StackItIntegrationOptions) int {
	if options == nil {
		return 0
	}
	n := 0
	if options.SecurityObservability {
		n++
	}
	if options.MonitoringIntegration {
		n++
	}
	return n
}
