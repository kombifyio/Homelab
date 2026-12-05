package routes

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/wikipush"
	"github.com/kombifyio/homelab/internal/wikisource"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// Wiki source routes (platform-m09kf.5.11). The Homelab Runtime reports its
// own state and its completed change receipts as the sources a Space Wiki
// refresh reads: servers, apps and their versions, addresses, storage,
// backups and who changed what. The document is neutral state; the AI
// Platform maps it to claims, and only the person's own Wiki receives the
// tenant's failure occurrences (D-2026-10-26-07).
//
// GET /api/v1/wiki/sources answers the owner-scoped document. POST
// /api/v1/wiki/report builds the same document and delivers it to the
// owner's Server Office Spaces with a short-lived Ed25519 service-call token.
const (
	wikiSourcesPath = "/api/v1/wiki/sources"
	wikiReportPath  = "/api/v1/wiki/report"
	wikiTokenTTL    = 2 * time.Minute
)

// WikiSourceConfig configures the report delivery. An empty origin keeps the
// report route fail-closed (503) and leaves the read route available, so a
// deployment that reports nowhere still exposes its state. The agent host, not
// the runtime, picks the Spaces: each server's Server Office Space.
type WikiSourceConfig struct {
	// Origin is the agent host's own origin (not the Gateway).
	Origin string
}

func (c WikiSourceConfig) enabled() bool {
	return strings.TrimSpace(c.Origin) != ""
}

type WikiReporter struct {
	app     *inventoryApplication
	posture wikiPostureReader
	cards   WikiCardReader
	client  *wikipush.Client
	state   string
}

type wikiPostureReader interface {
	Posture(context.Context, string, string) (*guardposture.Posture, error)
	View(*guardposture.Posture) guardposture.View
}

func newWikiReporter(cfg WikiSourceConfig, app *inventoryApplication, posture ServerPosture, cards WikiCardReader) WikiReporter {
	postureReader, _ := posture.(wikiPostureReader)
	reporter := WikiReporter{app: app, posture: postureReader, cards: cards, state: "wiki_report_unconfigured"}
	if cfg.enabled() {
		client, err := wikipush.New(cfg.Origin, "", wikiTokenTTL)
		if err != nil {
			reporter.state = "wiki_report_unavailable"
		} else {
			reporter.client, reporter.state = client, "ready"
		}
	}
	return reporter
}

func (w WikiReporter) State() string { return w.state }

func (w WikiReporter) Report(ctx context.Context, scope controlplane.InventoryReadScope) (wikipush.Delivery, wikisource.Document, error) {
	if w.client == nil {
		return wikipush.Delivery{}, wikisource.Document{}, &inventoryError{status: http.StatusServiceUnavailable,
			reasonCode: w.state, message: "Wiki reporting is unavailable"}
	}
	document, err := w.document(ctx, scope)
	if err != nil {
		return wikipush.Delivery{}, document, err
	}
	delivery, err := w.client.Report(ctx, scope.OwnerSubjectID(), scope.TenantID(), document)
	return delivery, document, err
}

func (w WikiReporter) ownerScope(ctx context.Context, scope inventoryScope) (controlplane.InventoryReadScope, error) {
	if scope.householdOwnerID != "" {
		return controlplane.InventoryReadScope{}, &inventoryError{status: http.StatusForbidden,
			reasonCode: "wiki_owner_required", message: "A Wiki report is only available for the owner's inventory"}
	}
	decision, err := w.app.authorize(ctx, scope, InventoryActionRead, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		return controlplane.InventoryReadScope{}, err
	}
	if decision.IsOwnerScoped() {
		return decision, nil
	}
	return controlplane.NewOwnerInventoryReadScope(scope.tenantID, scope.ownerID)
}

func (h inventoryHandlers) httpWikiSources(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, nil); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	ctx := e.Request.Context()
	owner, err := h.wiki.ownerScope(ctx, scope)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	document, err := h.wiki.document(ctx, owner)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, document)
}

func (h inventoryHandlers) httpWikiReport(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, nil); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	ctx := e.Request.Context()
	owner, err := h.wiki.ownerScope(ctx, scope)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	delivery, document, err := h.wiki.Report(ctx, owner)
	if err != nil {
		if _, ok := err.(*inventoryError); ok {
			return writeInventoryHTTPError(e, err)
		}
		httpx.RecordDependencyFailure(e, "wiki.report", err)
		return httpx.Error(e, http.StatusBadGateway, "wiki_report_refused", "The Wiki refused this source document",
			map[string]any{"reason_code": "wiki_report_refused", "delivery": delivery})
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusAccepted, map[string]any{
		"accepted": true, "spaces": delivery.Spaces, "unrouted": delivery.Unrouted, "sources": len(document.Sources), "skipped": document.Skipped,
	})
}

// wikiDocument reads the owner's servers, their apps, backups and completed
// change receipts, all under the policy-issued owner scope, and projects them
// into one neutral document.
func (w WikiReporter) document(ctx context.Context, scope controlplane.InventoryReadScope) (wikisource.Document, error) {
	if !scope.IsOwnerScoped() || !scope.AuthorizesTarget(controlplane.InventoryReadTargetServerCollection, "") {
		return wikisource.Document{}, inventoryStoreError(controlplane.ErrInvalidInventoryReadScope)
	}
	a := w.app
	now := a.now().UTC()
	servers, inventory, err := a.wikiServers(ctx, scope)
	if err != nil {
		return wikisource.Document{}, err
	}
	services, err := a.wikiServices(ctx, scope, servers)
	if err != nil {
		return wikisource.Document{}, err
	}
	views, err := w.postureViews(ctx, scope, inventory)
	if err != nil {
		return wikisource.Document{}, inventoryStoreError(err)
	}
	backups, failures, err := a.wikiBackups(ctx, scope, views, now)
	if err != nil {
		return wikisource.Document{}, err
	}
	receipts, err := w.receipts(ctx, scope, inventory, services)
	if err != nil {
		return wikisource.Document{}, inventoryStoreError(err)
	}
	baselines, baselineErr := composeWikiBaselines(inventory, services)
	document := wikisource.Build(wikisource.Input{
		OwnerSubjectID: scope.OwnerSubjectID(),
		GeneratedAt:    now,
		Servers:        servers,
		Services:       services,
		Backups:        backups,
		Security:       wikiSecurity(inventory, views),
		Receipts:       receipts,
		Failures:       failures,
		Baselines:      baselines,
	})
	if baselineErr != nil {
		document.Skipped = append(document.Skipped, "baseline")
	}
	return document, nil
}

func (w WikiReporter) postureViews(ctx context.Context, scope controlplane.InventoryReadScope, inventory []controlplane.ServerRuntime) (map[string]guardposture.View, error) {
	views := make(map[string]guardposture.View, len(inventory))
	if w.posture == nil {
		return views, nil
	}
	for _, server := range inventory {
		if server.WorkerID == "" {
			continue
		}
		posture, err := w.posture.Posture(ctx, scope.TenantID(), server.WorkerID)
		if err != nil {
			return nil, err
		}
		if posture != nil && posture.OwnerSubjectID == scope.OwnerSubjectID() && posture.ServerID == server.ID {
			views[server.ID] = w.posture.View(posture)
		}
	}
	return views, nil
}

func (a *inventoryApplication) wikiServers(ctx context.Context, readScope controlplane.InventoryReadScope) ([]wikisource.Server, []controlplane.ServerRuntime, error) {
	document := make([]wikisource.Server, 0, 16)
	inventory := make([]controlplane.ServerRuntime, 0, 16)
	page := controlplane.InventoryPageRequest{Limit: controlplane.MaxInventoryPageSize}
	for len(document) < wikisource.MaxServers {
		result, err := a.read.ListInventoryServers(ctx, readScope, page)
		if err != nil {
			return nil, nil, inventoryStoreError(err)
		}
		for _, server := range result.Servers {
			if len(document) >= wikisource.MaxServers {
				break
			}
			inventory = append(inventory, server)
			projected := wikisource.Server{
				ID:              safeLabel(server.ID, 256),
				Name:            safeLabel(firstNonEmptyString(server.DisplayName, server.Name, server.ID), 256),
				OperatingSystem: safeLabel(stringFromAnyMap(safeAnyMap(server.Metadata["host"]), "os"), 64),
				OSVersion:       safeLabel(stringFromAnyMap(safeAnyMap(server.Metadata["host"]), "os_version"), 64),
				Lifecycle:       safeState(server.LifecycleState, monitoringStatusUnknown),
			}
			if addresses := wikiServerAddresses(server); len(addresses) > 0 {
				projected.Addresses = addresses
			}
			if disk, ok := wikiServerDiskPercent(server); ok {
				projected.DiskPercent = &disk
			}
			document = append(document, projected)
		}
		if result.Next == nil || result.Next.IsZero() {
			break
		}
		page.After = *result.Next
		page.Watermark = result.Watermark
	}
	return document, inventory, nil
}

func (a *inventoryApplication) wikiServices(ctx context.Context, readScope controlplane.InventoryReadScope, servers []wikisource.Server) ([]wikisource.Service, error) {
	if len(servers) == 0 {
		return make([]wikisource.Service, 0), nil
	}
	serverSet := make(map[string]struct{}, len(servers))
	for _, server := range servers {
		if _, err := readScope.RestrictToServer(server.ID); err != nil {
			continue
		}
		serverSet[server.ID] = struct{}{}
	}
	if len(serverSet) == 0 {
		return make([]wikisource.Service, 0), nil
	}
	byServer := make(map[string][]wikiServiceTopology, len(serverSet))
	page := controlplane.InventoryPageRequest{Limit: controlplane.MaxInventoryPageSize}
	// document() requires an owner read scope, which permits a single tenant-wide
	// ListInventoryServices scan (serverID="") instead of N per-server queries.
	for {
		result, err := a.read.ListInventoryServices(ctx, readScope, "", page)
		if err != nil {
			return nil, inventoryStoreError(err)
		}
		for _, pendingID := range result.ProjectionPendingServerIDs {
			if _, wanted := serverSet[strings.TrimSpace(pendingID)]; wanted {
				return nil, inventoryStoreError(controlplane.ErrInventoryProjectionPending)
			}
		}
		for _, service := range result.Services {
			sid := strings.TrimSpace(service.ServerID)
			if _, wanted := serverSet[sid]; !wanted {
				continue
			}
			if projected := projectWikiService(service, sid); projected.service.Name != "" {
				byServer[sid] = append(byServer[sid], projected)
			}
		}
		if result.Next == nil || result.Next.IsZero() {
			break
		}
		page.After, page.Watermark = *result.Next, result.Watermark
	}
	document := make([]wikisource.Service, 0, len(servers)*2)
	for _, server := range servers {
		if _, wanted := serverSet[server.ID]; !wanted {
			continue
		}
		document = appendWikiServiceTopology(document, byServer[server.ID])
	}
	return document, nil
}

type wikiServiceTopology struct {
	service      wikisource.Service
	group        string
	component    bool
	dockerBacked bool
	dockerUnit   string
}

func projectWikiService(service controlplane.ServiceRuntime, serverID string) wikiServiceTopology {
	projected := wikisource.Service{
		ID:              safeLabel(service.ID, 256),
		Key:             safeLabel(service.ServiceKey, 128),
		Name:            safeLabel(firstNonEmptyString(service.Name, service.ServiceKey, service.ID), 256),
		ServerID:        serverID,
		Version:         safeLabel(wikiServiceVersion(service), 96),
		Observed:        safeState(service.ObservedState, monitoringStatusUnknown),
		ManagementState: service.ManagementState,
	}
	if service.ObservedAt != nil {
		projected.ObservedAt = service.ObservedAt.UTC().Format(time.RFC3339)
	}
	accessURL := wikiServiceURL(service)
	if hostname, port := wikisource.LinkShape(accessURL); hostname != "" {
		projected.Hostnames = []string{hostname}
		if port > 0 {
			projected.Ports = []int{port}
		}
	}
	projectWikiBaselineService(&projected, service, accessURL)
	subject := serviceSubject(service)
	entry := appcatalog.Match(subject)
	platform := strings.ToLower(strings.TrimSpace(subject.Platform))
	key := strings.ToLower(projected.Key)
	runtimeName := strings.ToLower(firstNonEmptyString(subject.ComposeService, subject.Name, projected.Name))
	if strings.HasPrefix(key, "systemd/") {
		runtimeName = strings.TrimPrefix(key, "systemd/")
	}
	wikisource.ClassifyService(&projected, wikisource.ServiceEvidence{
		RuntimeName: runtimeName, SystemdUnit: platform == "systemd" || strings.HasPrefix(key, "systemd/"),
		HTTPAccess: len(projected.Hostnames) > 0, KnownApplication: entry != nil && !entry.Infra && entry.Category != "database",
	})

	topology := wikiServiceTopology{service: projected}
	topology.dockerBacked = platform == "docker" || strings.HasPrefix(key, "docker/") || subject.ComposeProject != "" ||
		stringFromAnyMap(service.Metadata, "container_id") != ""
	if !topology.dockerBacked && (runtimeName == "docker.service" || runtimeName == "docker") {
		topology.dockerUnit = runtimeName
	}
	if project := strings.ToLower(strings.TrimSpace(subject.ComposeProject)); project != "" && !appcatalog.IsPlatformProject(project) {
		topology.group = "compose:" + project
	} else if app := strings.ToLower(strings.TrimSpace(stringFromAnyMap(service.Metadata, "application_key"))); app != "" && app != appcatalog.SystemKey && !appcatalog.IsPlatformProject(app) {
		topology.group = "application:" + app
	}
	switch stringFromAnyMap(service.Metadata, "role") {
	case "database", "database-init", "cache", "machine-learning", "worker", "bootstrap":
		topology.component = true
	}
	return topology
}

func appendWikiServiceTopology(document []wikisource.Service, topology []wikiServiceTopology) []wikisource.Service {
	parents := make(map[string]string)
	var docker wikiServiceTopology
	for _, item := range topology {
		if item.group != "" && !item.component && item.service.WorkloadClass == wikisource.WorkloadApp {
			if _, exists := parents[item.group]; exists {
				parents[item.group] = ""
			} else {
				parents[item.group] = item.service.Name
			}
		}
		if item.dockerUnit != "" && (docker.dockerUnit == "" || item.dockerUnit > docker.dockerUnit ||
			(item.dockerUnit == docker.dockerUnit && item.service.ID < docker.service.ID)) {
			docker = item
		}
	}
	for _, item := range topology {
		service := item.service
		if item.component || service.WorkloadClass != wikisource.WorkloadApp {
			if parent := parents[item.group]; parent != "" && parent != service.Name {
				service.ParentServiceName = parent
				if item.component || service.ServiceRole == wikisource.RoleSystemService {
					service.ServiceRole = wikisource.RoleAppComponent
				}
			}
		}
		if item.dockerBacked && docker.service.Name != "" {
			service.DependsOn = []string{docker.service.Name}
		}
		document = append(document, service)
	}
	return document
}

func (a *inventoryApplication) wikiBackups(ctx context.Context, readScope controlplane.InventoryReadScope, views map[string]guardposture.View, now time.Time) ([]wikisource.BackupState, []wikisource.Failure, error) {
	reader, ok := a.read.(controlplane.InventoryMonitoringReader)
	if !ok {
		return nil, nil, nil
	}
	facts, err := reader.ListInventoryBackupFacts(ctx, readScope, "", now)
	if err != nil {
		return nil, nil, inventoryStoreError(err)
	}
	backups := make([]wikisource.BackupState, 0, len(facts))
	failures := make([]wikisource.Failure, 0, 4)
	for _, fact := range facts {
		projected := wikisource.Backup{State: guardposture.RecoveryUnknown, RestoreDrill: guardposture.RecoveryUnknown}
		if view, ok := views[fact.ServerID]; ok {
			projected.State, projected.RestoreDrill = view.Recovery.Backup.State, view.Recovery.RestoreDrill.State
		}
		if fact.OffsiteConfigured {
			projected.Target = "the managed off-site store"
		}
		if fact.Schedule != nil && fact.Schedule.LastRunAt != nil {
			projected.LastRunAt = fact.Schedule.LastRunAt.UTC().Format(time.RFC3339)
		}
		latest, failure := lastBackupRuns(fact.Runs)
		if latest != nil {
			projected.LastRunAt, projected.LastResult = latest.FinishedAt.Format(time.RFC3339), latest.State
		}
		if failure != nil {
			failures = append(failures, wikisource.Failure{ServerID: strings.TrimSpace(fact.ServerID),
				Reason: "backup_run_failed", Count: 1, LastAt: failure.FinishedAt.Format(time.RFC3339)})
		}
		backups = append(backups, wikisource.BackupState{ServerID: strings.TrimSpace(fact.ServerID), Backup: projected})
	}
	return backups, failures, nil
}

func wikiSecurity(inventory []controlplane.ServerRuntime, views map[string]guardposture.View) map[string]wikisource.Security {
	security := make(map[string]wikisource.Security, len(inventory))
	for _, server := range inventory {
		projected := wikisource.Security{State: guardposture.SecurityUnknown, Findings: []wikisource.SecurityFinding{}}
		if view, ok := views[server.ID]; ok {
			projected.State = view.Security.State
			if view.Security.ObservedAt != nil {
				projected.ObservedAt = view.Security.ObservedAt.UTC().Format(time.RFC3339)
				for _, finding := range view.Security.Findings {
					projected.Findings = append(projected.Findings, wikisource.SecurityFinding{Control: finding.Control,
						State: finding.State, Severity: finding.Severity, ObservedAt: projected.ObservedAt})
				}
				sort.Slice(projected.Findings, func(left, right int) bool {
					return projected.Findings[left].Control < projected.Findings[right].Control
				})
			}
		}
		security[server.ID] = projected
	}
	return security
}

func wikiServiceVersion(service controlplane.ServiceRuntime) string {
	if connector := safeAnyMap(service.Metadata["application_connector"]); len(connector) > 0 {
		if version := stringFromAnyMap(connector, "application_version"); version != "" {
			return version
		}
	}
	return service.StackKitVersion
}

func wikiServiceURL(service controlplane.ServiceRuntime) string {
	raw := stringFromAnyMap(safeAnyMap(service.Access), serviceAccessURLKey)
	if raw == "" {
		return ""
	}
	sanitized, ok := sanitizedInventoryServiceURL(raw)
	if !ok {
		return ""
	}
	return sanitized
}

func wikiServerAddresses(server controlplane.ServerRuntime) []string {
	host := safeAnyMap(server.Metadata["host"])
	addresses := inventoryAddressesFromMetadata(server.Metadata, host)
	out := make([]string, 0, 4)
	for _, candidate := range append(append(append([]string{}, addresses.PublicIPs...), addresses.PrivateIPs...), addresses.LocalIPs...) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		out = append(out, safeLabel(candidate, 64))
		if len(out) >= 4 {
			break
		}
	}
	return out
}

func wikiServerDiskPercent(server controlplane.ServerRuntime) (float64, bool) {
	value, ok := safeAnyMap(server.Metadata["metrics"])["disk_percent"].(float64)
	if !ok || value < 0 || value > 100 {
		return 0, false
	}
	return value, true
}
