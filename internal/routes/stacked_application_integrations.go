package routes

// The two integrations an owner can choose when they "Stack it" an
// application (D-2026-12-16-14, D-2026-12-16-15) or in the document of one they
// create, both off unless chosen:
//
//   - security observability: the Guard reads the operating-system package
//     inventory of the stacked application's container (it admits only that
//     container, on the node, against StackKits' signed custody) and the
//     control plane assesses it against OSV off the inventory request, with
//     its coverage, and notifies a known high vulnerability (CVSS >= 7.0);
//   - monitoring integration: a typed monitoring.reconcile runs on the node
//     whenever the set of opted-in applications or the presence of the
//     node's Uptime Kuma changes, and once a day while any is opted in.
//
// For every other application nothing is read, queried, notified or
// registered.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/appcve"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	packageAssessmentFreshFor   = 12 * time.Hour
	packageAssessmentRetryAfter = time.Hour
	packageAssessmentBudget     = 5 * time.Minute
	packageAssessmentQueueSize  = 64
	monitoringReconcileEvery    = 24 * time.Hour
	workerMonitoringKey         = "monitoring_reconcile"
	workerStackedSeenKey        = "stacked_applications_seen"
)

// ContainerPackageReader reads a stacked application's package inventory
// through the Guard (jobs.HostOperationsDispatcher).
type ContainerPackageReader interface {
	ReadContainerPackages(context.Context, jobs.HostOperationTarget, string) (stackkitcommand.HostOperationData, error)
}

// MonitoringReconciler queues the typed monitoring.reconcile lifecycle job.
type MonitoringReconciler interface {
	EnqueueStackKitLifecycle(context.Context, jobs.StackKitLifecycleRequest) (string, error)
}

// stackedApplicationsOf resolves the stacked own applications of one server
// through the single resolver (jobs.ResolveStackedApplications): exact Compose
// project, adoption state, the node's status before the Stack it record. ok
// is false when the stack or its rows cannot be read; callers then change
// nothing.
func stackedApplicationsOf(ctx context.Context, stacks controlplane.StackStore, services controlplane.ServiceRuntimeStore, tenantID, stackID, serverID string) (map[string]jobs.StackedApplication, []controlplane.ServiceRuntime, string, bool) {
	if stacks == nil || services == nil {
		return nil, nil, "", false
	}
	stack, err := stacks.GetStack(ctx, tenantID, stackID)
	if err != nil {
		return nil, nil, "", false
	}
	rows, err := services.ListServiceRuntimes(ctx, tenantID, stackID, "")
	if err != nil {
		return nil, nil, "", false
	}
	nodeRef, ok := jobs.OwnApplicationNodeRef(stack)
	if !ok {
		// A kit without a single home node runs no own application.
		return map[string]jobs.StackedApplication{}, rows, "", true
	}
	return jobs.ResolveStackedApplications(rows, serverID, nodeRef), rows, nodeRef, true
}

// observeStackedApplications runs after an inventory committed. It never
// fails the inventory and never waits for the Guard or OSV. It writes the
// worker's resources at most once per report.
func (h workerRouteHandlers) observeStackedApplications(ctx context.Context, worker *controlplane.Worker, nodeID string, services []workerInventoryService) {
	if worker == nil || strings.TrimSpace(worker.StackID) == "" || strings.TrimSpace(worker.OwnerSubjectID) == "" || nodeID == "" {
		return
	}
	priorMonitoring := workerMonitoringState(worker)
	reports := reportsOwnApplication(services)
	seen, _ := worker.Resources[workerStackedSeenKey].(bool)
	// A server that never ran an own application is skipped; once one ran,
	// every report is observed until nothing is left to clear.
	if !reports && !seen && priorMonitoring.Fingerprint == "" {
		return
	}
	store := h.serviceStore
	if store == nil {
		store, _ = h.serverStore.(controlplane.ServiceRuntimeStore)
	}
	apps, rows, nodeRef, ok := stackedApplicationsOf(ctx, h.stackStore, store, strings.TrimSpace(worker.TenantID), strings.TrimSpace(worker.StackID), nodeID)
	if !ok {
		return
	}
	reported := reportedByContainer(services)
	if h.applicationCreations.carry(ctx, worker, nodeID, nodeRef, rows, apps, reported) {
		if apps, rows, nodeRef, ok = stackedApplicationsOf(ctx, h.stackStore, store, strings.TrimSpace(worker.TenantID), strings.TrimSpace(worker.StackID), nodeID); !ok {
			return
		}
	}
	monitored := monitoredNames(apps)
	kuma, stored := h.observeServerRows(ctx, worker, nodeID, rows, apps, reported)
	patch := map[string]any{}
	if record, changed := h.reconcileMonitoringIfChanged(ctx, worker, nodeID, nodeRef, monitored, kuma, priorMonitoring); changed {
		patch[workerMonitoringKey] = record
	}
	// Observe while an own application runs or a stored result may need
	// clearing; stop once neither holds.
	if keep := reports || stored || len(monitored) > 0; keep != seen {
		patch[workerStackedSeenKey] = keep
	}
	h.writeWorkerResources(ctx, worker, patch)
}

func reportedByContainer(services []workerInventoryService) map[string]workerInventoryService {
	reported := map[string]workerInventoryService{}
	for _, svc := range services {
		if svc.ContainerID != "" {
			reported[svc.ContainerID] = svc
		}
	}
	return reported
}

func monitoredNames(apps map[string]jobs.StackedApplication) []string {
	monitored := []string{}
	for _, app := range apps {
		if app.Monitoring {
			monitored = append(monitored, app.Name)
		}
	}
	return monitored
}

// observeServerRows schedules or clears the package assessment of each
// own-application row of the server. It reports whether Uptime Kuma runs
// there and whether any own-application row still carries a stored result.
func (h workerRouteHandlers) observeServerRows(ctx context.Context, worker *controlplane.Worker, nodeID string, rows []controlplane.ServiceRuntime, apps map[string]jobs.StackedApplication, reported map[string]workerInventoryService) (bool, bool) {
	kuma, stored := false, false
	for i := range rows {
		if rows[i].ServerID != nodeID {
			continue
		}
		kuma = kuma || isUptimeKumaRow(rows[i])
		if project := jobs.OwnApplicationProject(rows[i]); project != "" {
			app, stacked := apps[project]
			optedIn := stacked && app.Security
			stored = stored || optedIn || rows[i].Metadata[controlplane.ServiceMonitoringRegistrationKey] != nil
			h.observePackageAssessment(ctx, worker, nodeID, rows[i], app, optedIn, reported)
		}
	}
	return kuma, stored
}

// writeWorkerResources applies one patch to the worker's resources, once.
func (h workerRouteHandlers) writeWorkerResources(ctx context.Context, worker *controlplane.Worker, patch map[string]any) {
	if len(patch) == 0 || h.wst == nil {
		return
	}
	updated := *worker
	updated.Resources = mergeAnyMaps(worker.Resources, patch)
	if _, err := h.wst.UpsertWorkerHeartbeat(ctx, updated); err != nil {
		slog.Warn("stacked_applications_record_failed", "tenant_id", worker.TenantID, "worker_id", worker.ID, "error", err.Error())
		return
	}
	worker.Resources = updated.Resources
}

func reportsOwnApplication(services []workerInventoryService) bool {
	for _, svc := range services {
		if ownApplicationProjectSuffixFromIdentity(svc.RuntimeIdentity) != "" {
			return true
		}
	}
	return false
}

// observePackageAssessment schedules the assessment of an opted-in, running
// stacked application and drops the stored result of every other
// own-application row (opted out, restored, removed or never stacked).
func (h workerRouteHandlers) observePackageAssessment(ctx context.Context, worker *controlplane.Worker, nodeID string, row controlplane.ServiceRuntime, app jobs.StackedApplication, optedIn bool, reported map[string]workerInventoryService) {
	if !optedIn {
		if row.Metadata[controlplane.ServicePackageAssessmentKey] != nil {
			h.packageAssessments().clear(ctx, worker.TenantID, row.ID)
		}
		return
	}
	containerID := controlplane.ServiceContainerIdentity(row)
	svc, running := reported[containerID]
	if !running {
		return
	}
	h.packageAssessments().schedule(ctx, packageAssessmentTask{
		tenantID: worker.TenantID, ownerID: worker.OwnerSubjectID, agentID: worker.ID, serverID: nodeID,
		row: row, containerID: containerID, svc: svc, image: applicationImage(app, svc),
	})
}

func applicationImage(app jobs.StackedApplication, svc workerInventoryService) string {
	if source := strings.TrimSpace(app.SourceImages[svc.RuntimeIdentity["service"]]); source != "" {
		return source
	}
	if app.SourceImage != "" {
		return app.SourceImage
	}
	return svc.Image
}

func isUptimeKumaRow(row controlplane.ServiceRuntime) bool {
	image := appcatalog.ParseImage(stringFromAnyMap(row.Metadata, "image")).Repo
	return (image == "louislam/uptime-kuma" || strings.HasSuffix(image, "/louislam/uptime-kuma")) && strings.EqualFold(row.ObservedState, "running")
}

// --- monitoring -------------------------------------------------------------

type workerMonitoring struct {
	Fingerprint string    `json:"fingerprint"`
	JobID       string    `json:"job_id,omitempty"`
	At          time.Time `json:"at"`
}

func workerMonitoringState(worker *controlplane.Worker) workerMonitoring {
	var state workerMonitoring
	raw, _ := json.Marshal(worker.Resources[workerMonitoringKey])
	_ = json.Unmarshal(raw, &state)
	return state
}

// monitoringFingerprint is "" while no application chose monitoring, so a
// server without any choice never runs a reconcile.
func monitoringFingerprint(names []string, kuma bool) string {
	if len(names) == 0 {
		return ""
	}
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|kuma=%t", strings.Join(sorted, ","), kuma)))
	return hex.EncodeToString(sum[:16])
}

// reconcileMonitoringIfChanged queues monitoring.reconcile when the chosen set
// or Kuma's presence changed, or daily while any application chose it, and
// returns the record to store on the worker.
func (h workerRouteHandlers) reconcileMonitoringIfChanged(ctx context.Context, worker *controlplane.Worker, nodeID, nodeRef string, names []string, kuma bool, prior workerMonitoring) (map[string]any, bool) {
	fingerprint := monitoringFingerprint(names, kuma)
	due := fingerprint != prior.Fingerprint || (fingerprint != "" && time.Since(prior.At) > monitoringReconcileEvery)
	if !due || h.monitoringReconciler == nil || nodeRef == "" {
		return nil, false
	}
	jobID, err := h.monitoringReconciler.EnqueueStackKitLifecycle(ctx, jobs.StackKitLifecycleRequest{
		StackID: worker.StackID, TenantID: worker.TenantID, OwnerID: worker.OwnerSubjectID, AgentID: worker.ID,
		Operation: jobs.StackKitLifecycleMonitoringReconcile, MonitoringServerID: nodeID, MonitoringNodeRef: nodeRef,
	})
	if err != nil {
		slog.Warn("monitoring_reconcile_enqueue_failed", "tenant_id", worker.TenantID, "worker_id", worker.ID, "error", err.Error())
		return nil, false
	}
	encoded, _ := json.Marshal(workerMonitoring{Fingerprint: fingerprint, JobID: jobID, At: time.Now().UTC()})
	var record map[string]any
	_ = json.Unmarshal(encoded, &record)
	return record, true
}

// --- package assessment -----------------------------------------------------

type packageAssessmentTask struct {
	// ctx keeps the request's values (tenant and system database context)
	// without its cancellation: the task outlives the request.
	ctx                                  context.Context
	tenantID, ownerID, agentID, serverID string
	row                                  controlplane.ServiceRuntime
	containerID, image                   string
	svc                                  workerInventoryService
}

type serviceProjectionStore interface {
	controlplane.ServiceEventWriter
	controlplane.ServiceEventReader
}

// packageAssessmentQueue runs the assessments one at a time in the
// background, each bounded, so the inventory request never waits on the Guard
// or OSV and one stuck node cannot hold another's turn for long.
type packageAssessmentQueue struct {
	reader   ContainerPackageReader
	assessor *appcve.Assessor
	store    serviceProjectionStore
	notices  notifications.ProductEventEnqueuer

	start   sync.Once
	tasks   chan packageAssessmentTask
	mu      sync.Mutex
	pending map[string]bool
	tried   map[string]time.Time
}

func newPackageAssessmentQueue(reader ContainerPackageReader, store serviceProjectionStore, notices notifications.ProductEventEnqueuer) *packageAssessmentQueue {
	return &packageAssessmentQueue{
		reader: reader, store: store, notices: notices, assessor: appcve.NewAssessor(nil, ""),
		tasks: make(chan packageAssessmentTask, packageAssessmentQueueSize), pending: map[string]bool{}, tried: map[string]time.Time{},
	}
}

func (h workerRouteHandlers) packageAssessments() *packageAssessmentQueue { return h.packageQueue }

func (q *packageAssessmentQueue) clear(ctx context.Context, tenantID, serviceID string) {
	if q == nil || q.store == nil {
		return
	}
	if err := writeServiceProjectionRoute(context.WithoutCancel(ctx), q.store, tenantID, serviceID, controlplane.ServicePackageAssessmentKey, nil); err != nil {
		slog.Warn("package_assessment_clear_failed", "service_id", serviceID, "error", err.Error())
	}
}

func (q *packageAssessmentQueue) schedule(ctx context.Context, task packageAssessmentTask) {
	if q == nil || q.reader == nil || q.store == nil {
		return
	}
	if stored, ok := readPackageAssessment(task.row); ok && stored.ContainerID == task.containerID {
		age := time.Since(stored.AssessedAt)
		if (stored.Status == appcve.StatusAssessed && age < packageAssessmentFreshFor) || (stored.Status != appcve.StatusAssessed && age < packageAssessmentRetryAfter) {
			return
		}
	}
	key := task.row.ID + "/" + task.containerID
	q.mu.Lock()
	if q.pending[task.row.ID] || time.Since(q.tried[key]) < packageAssessmentRetryAfter {
		q.mu.Unlock()
		return
	}
	q.pending[task.row.ID] = true
	q.tried[key] = time.Now()
	for k, at := range q.tried {
		if time.Since(at) > packageAssessmentFreshFor {
			delete(q.tried, k)
		}
	}
	q.mu.Unlock()
	q.start.Do(func() { go q.run() })
	task.ctx = context.WithoutCancel(ctx)
	select {
	case q.tasks <- task:
	default:
		q.mu.Lock()
		delete(q.pending, task.row.ID)
		delete(q.tried, key)
		q.mu.Unlock()
	}
}

func (q *packageAssessmentQueue) run() {
	for task := range q.tasks {
		runCtx, cancel := context.WithTimeout(task.ctx, packageAssessmentBudget)
		q.assess(runCtx, task)
		cancel()
		q.mu.Lock()
		delete(q.pending, task.row.ID)
		q.mu.Unlock()
	}
}

func (q *packageAssessmentQueue) assess(ctx context.Context, task packageAssessmentTask) {
	data, err := q.reader.ReadContainerPackages(ctx, jobs.HostOperationTarget{TenantID: task.tenantID, AgentID: task.agentID}, task.containerID)
	var assessment appcve.Assessment
	var refusal *jobs.HostOperationRefusal
	switch {
	case errors.As(err, &refusal):
		switch refusal.Code {
		case "container_not_stacked", "security_observability_not_chosen", "container_not_found", "container_not_running":
			// The node did not admit this container: nothing was read, and
			// nothing is kept for it.
			if task.row.Metadata[controlplane.ServicePackageAssessmentKey] != nil {
				q.clear(ctx, task.tenantID, task.row.ID)
			}
			return
		}
		assessment = notAssessable(task.containerID, refusal.Code)
	case missingPackageCapability(err):
		// An older Guard: shown as "the Guard on this server needs an update".
		assessment = notAssessable(task.containerID, ReasonAgentCapabilityMissing)
	case err != nil:
		assessment = notAssessable(task.containerID, "guard_read_failed")
		assessment.Status = appcve.StatusUnavailable
	case data.Packages == nil:
		assessment = notAssessable(task.containerID, "guard_read_failed")
	default:
		assessment = q.assessor.Assess(ctx, task.containerID, *data.Packages)
	}
	encoded, _ := json.Marshal(assessment)
	var stored map[string]any
	_ = json.Unmarshal(encoded, &stored)
	if err := writeServiceProjectionRoute(ctx, q.store, task.tenantID, task.row.ID, controlplane.ServicePackageAssessmentKey, stored); err != nil {
		slog.Warn("package_assessment_store_failed", "service_id", task.row.ID, "error", err.Error())
	}
	if assessment.Status == appcve.StatusAssessed {
		q.notify(ctx, task, assessment)
	}
}

// ReasonAgentCapabilityMissing: the server's Guard predates the package read.
const ReasonAgentCapabilityMissing = "agent_capability_missing"

// missingPackageCapability recognizes the refusal of both command channels
// (the in-memory hub's typed error, the durable hub's recorded message) for a
// Guard without stackkit.host-container-packages.v1.
func missingPackageCapability(err error) bool {
	var missing *agentcontrol.MissingCapabilityError
	if errors.As(err, &missing) {
		return missing.Capability == stackkitcommand.HostContainerPackagesCapability
	}
	return err != nil && strings.Contains(err.Error(), "does not advertise "+stackkitcommand.HostContainerPackagesCapability)
}

func notAssessable(containerID, reason string) appcve.Assessment {
	return appcve.Assessment{Schema: appcve.AssessmentSchema, Status: appcve.StatusNotAssessable, ReasonCode: reason, ContainerID: containerID,
		Coverage: appcve.Coverage{Assessed: []appcve.CoveredSet{}}, Findings: []appcve.Finding{}, AssessedAt: time.Now().UTC()}
}

func readPackageAssessment(row controlplane.ServiceRuntime) (appcve.Assessment, bool) {
	var out appcve.Assessment
	if row.Metadata[controlplane.ServicePackageAssessmentKey] == nil {
		return out, false
	}
	raw, _ := json.Marshal(row.Metadata[controlplane.ServicePackageAssessmentKey])
	return out, json.Unmarshal(raw, &out) == nil && out.Schema == appcve.AssessmentSchema
}

// notify sends one notice per high vulnerability. Its idempotency key is the
// one the application advisory feed uses (tenant, server, workload, advisory),
// keyed by the CVE, and a vulnerability the feed already reports for this
// application is left to the feed: one vulnerability, one notice.
func (q *packageAssessmentQueue) notify(ctx context.Context, task packageAssessmentTask, assessment appcve.Assessment) {
	if q.notices == nil {
		return
	}
	feed := feedAdvisoryIDs(task)
	sent := 0
	for _, finding := range assessment.Findings {
		if !finding.High || feed[finding.ID] || feed[finding.AdvisoryID] {
			continue
		}
		if sent >= maxApplicationVulnerabilityNotices {
			return
		}
		sent++
		if err := q.enqueueFinding(ctx, task, finding); err != nil {
			slog.Warn("package_vulnerability_notice_failed", inventoryServerIDField, task.serverID, "advisory_id", finding.ID, "error", err)
			return
		}
	}
}

// feedAdvisoryIDs are the advisories the verified application feed already
// reports for this application's image (the path #5475 notifies).
func feedAdvisoryIDs(task packageAssessmentTask) map[string]bool {
	feed := map[string]bool{}
	status := applicationReleases()
	if !status.Verified || task.image == "" {
		return feed
	}
	evaluation := status.Evaluate(task.image, task.svc.ImageVersion)
	if !evaluation.Matched || evaluation.EvidenceStatus != appreleases.EvidenceVerified {
		return feed
	}
	for _, advisory := range evaluation.Advisories {
		// Exactly the advisories the feed path notifies.
		if advisory.High && advisory.Affects == appreleases.AffectsInstalled {
			feed[advisory.ID] = true
		}
	}
	return feed
}

func (q *packageAssessmentQueue) enqueueFinding(ctx context.Context, task packageAssessmentTask, finding appcve.Finding) error {
	workload := firstNonEmpty(strings.TrimSpace(task.svc.Key), strings.TrimSpace(task.svc.Name))
	name := firstNonEmpty(strings.TrimSpace(task.svc.ApplicationDisplayName), strings.TrimSpace(task.svc.Name), workload)
	severity := "warning"
	if finding.Severity == appcve.SeverityCritical {
		severity = appcve.SeverityCritical
	}
	payload := map[string]any{
		"subject": name, "message_id": "services.applicationVulnerability", "severity": severity,
		"application": name, "installed": finding.Package + " " + finding.Installed, "advisory_id": finding.ID,
		"advisory_severity": finding.Severity, "advisory_url": finding.URL, "fixed_version": finding.FixedVersion,
		inventoryServerIDField: task.serverID, "workload": workload, "source_app": applicationNoticeSourceApp, "link_url": "/services",
	}
	if finding.CVSS != nil {
		payload["cvss"] = *finding.CVSS
	}
	base := notifications.ProductEvent{
		Topic: applicationVulnerabilityTopic, Auth0UserID: task.ownerID, TenantID: task.tenantID,
		SourceApp: applicationNoticeSourceApp, EventKey: "application.vulnerability.detected", SubjectRef: "server:" + task.serverID,
		DeepLink: "/services", GroupKey: "homelab:application-vulnerability:" + task.serverID + ":" + workload, Priority: "high", Payload: payload,
	}
	for _, channel := range []string{"in_app", "push"} {
		event := base
		event.Channel = channel
		event.IdempotencyKey = fmt.Sprintf("homelab:application-vulnerability:%s:%s:%s:%s:%s", task.tenantID, task.serverID, workload, finding.ID, channel)
		if err := q.notices.Enqueue(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

func writeServiceProjectionRoute(ctx context.Context, store serviceProjectionStore, tenantID, serviceID, key string, value any) error {
	head, err := store.ReadServiceEventHead(ctx, tenantID, serviceID)
	if err != nil {
		return err
	}
	metadata := cloneAnyMap(head.Service.Metadata)
	if value == nil {
		if _, present := metadata[key]; !present {
			return nil
		}
		delete(metadata, key)
	} else {
		metadata[key] = value
	}
	_, err = store.ApplyServiceEvent(ctx, controlplane.ServiceEvent{
		TenantID: tenantID, ServiceID: serviceID, ExpectedRevision: &head.Revision, Authority: controlplane.ServiceEventAuthorityControlPlane,
		Source: "homelab-package-assessment", ReasonCode: "package_assessment", EnforceIdentityBinding: true,
		Runtime: controlplane.ServiceRuntime{ManagementState: head.Service.ManagementState, Metadata: metadata},
	})
	return err
}

func cloneAnyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// --- the two optional results on the service page --------------------------

// ownApplicationSecurity is the last package assessment of a stacked
// application's container, or pending before the first one.
type ownApplicationSecurity struct {
	Status     string           `json:"status"`
	ReasonCode string           `json:"reason_code,omitempty"`
	Coverage   *appcve.Coverage `json:"coverage,omitempty"`
	Counts     *appcve.Counts   `json:"counts,omitempty"`
	Findings   []appcve.Finding `json:"findings,omitempty"`
	AssessedAt *time.Time       `json:"assessed_at,omitempty"`
}

const ownApplicationResultPending = "pending"

// maxProjectedFindings bounds the findings a service read carries.
const maxProjectedFindings = 5

func ownApplicationSecurityFor(service controlplane.ServiceRuntime) *ownApplicationSecurity {
	stored, ok := readPackageAssessment(service)
	if !ok || stored.ContainerID != controlplane.ServiceContainerIdentity(service) {
		return &ownApplicationSecurity{Status: ownApplicationResultPending}
	}
	at := stored.AssessedAt
	out := &ownApplicationSecurity{Status: stored.Status, ReasonCode: stored.ReasonCode, Coverage: &stored.Coverage, AssessedAt: &at}
	if stored.Status == appcve.StatusAssessed {
		out.Counts = &stored.Counts
		out.Findings = stored.Findings[:min(maxProjectedFindings, len(stored.Findings))]
	}
	return out
}

func ownApplicationMonitoringFor(service controlplane.ServiceRuntime) *jobs.MonitoringRegistration {
	if registration, ok := jobs.ReadMonitoringRegistration(&service); ok {
		return &registration
	}
	return &jobs.MonitoringRegistration{ReasonCode: ownApplicationResultPending}
}

// optionalIntegrationResults are the two lines the service page shows for the
// optional integrations, from the single resolver's result only.
func (h *serviceRuntimeHandlers) optionalIntegrationResults(ctx context.Context, service controlplane.ServiceRuntime) (*ownApplicationSecurity, *jobs.MonitoringRegistration) {
	app, ok := h.resolverFor(ctx).of(ctx, service)
	if !ok {
		return nil, nil
	}
	var security *ownApplicationSecurity
	var monitoring *jobs.MonitoringRegistration
	if app.Security {
		security = ownApplicationSecurityFor(service)
	}
	if app.Monitoring {
		monitoring = ownApplicationMonitoringFor(service)
	}
	return security, monitoring
}

// stackedResolver answers, for one request, which stacked application a row
// runs and what its owner chose for the optional integrations, through the
// single resolver jobs.ResolveStackedApplications. It reads each stack once,
// or takes the rows a caller already listed for whole stacks.
type stackedResolver struct {
	stack func(ctx context.Context, tenantID, stackID string) (*controlplane.Stack, error)
	rows  func(ctx context.Context, tenantID, stackID string) ([]controlplane.ServiceRuntime, error)

	mu     sync.Mutex
	seeded map[string][]controlplane.ServiceRuntime
	cache  map[string]stackedStack
}

// listed returns every service row of a stack, or none when they cannot be
// read. Rows it reads itself are kept for the rest of the request.
func (r *stackedResolver) listed(ctx context.Context, tenantID, stackID string) []controlplane.ServiceRuntime {
	key := tenantID + "\x00" + stackID
	r.mu.Lock()
	rows, found := r.seeded[key]
	r.mu.Unlock()
	if found {
		return rows
	}
	rows, err := r.stackRows(ctx, tenantID, stackID)
	if err != nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seeded == nil {
		r.seeded = map[string][]controlplane.ServiceRuntime{}
	}
	r.seeded[key] = rows
	return rows
}

type stackedStack struct {
	rows    []controlplane.ServiceRuntime
	nodeRef string
	ok      bool
}

type stackedResolverKey struct{}

func withStackedResolver(ctx context.Context, resolver *stackedResolver) context.Context {
	return context.WithValue(ctx, stackedResolverKey{}, resolver)
}

// withStackedRows seeds the request's resolver with rows the caller listed for
// whole stacks, so the page does not read them again.
func (h *serviceRuntimeHandlers) withStackedRows(ctx context.Context, rows []controlplane.ServiceRuntime) context.Context {
	resolver := h.newStackedResolver()
	resolver.seeded = map[string][]controlplane.ServiceRuntime{}
	for i := range rows {
		key := rows[i].TenantID + "\x00" + rows[i].StackID
		resolver.seeded[key] = append(resolver.seeded[key], rows[i])
	}
	return withStackedResolver(ctx, resolver)
}

func (h *serviceRuntimeHandlers) resolverFor(ctx context.Context) *stackedResolver {
	if resolver, ok := ctx.Value(stackedResolverKey{}).(*stackedResolver); ok && resolver != nil {
		return resolver
	}
	return h.newStackedResolver()
}

func (h *serviceRuntimeHandlers) newStackedResolver() *stackedResolver {
	resolver := &stackedResolver{}
	if h.stacks != nil {
		resolver.stack = h.stacks.GetStack
	}
	if h.store != nil {
		// The whole stack: the Stack it record lives on the original
		// container's row, which a filtered page may not carry.
		resolver.rows = func(ctx context.Context, tenantID, stackID string) ([]controlplane.ServiceRuntime, error) {
			return h.store.ListServiceRuntimes(ctx, tenantID, stackID, "")
		}
	}
	return resolver
}

func (r *stackedResolver) load(ctx context.Context, tenantID, stackID string) stackedStack {
	key := tenantID + "\x00" + stackID
	r.mu.Lock()
	entry, cached := r.cache[key]
	seeded, hasSeed := r.seeded[key]
	r.mu.Unlock()
	if cached {
		return entry
	}
	if stack, err := r.stackRecord(ctx, tenantID, stackID); err == nil {
		rows := seeded
		if !hasSeed {
			rows, err = r.stackRows(ctx, tenantID, stackID)
		}
		if err == nil {
			entry.rows = rows
			entry.nodeRef, entry.ok = jobs.OwnApplicationNodeRef(stack)
		}
	}
	r.mu.Lock()
	if r.cache == nil {
		r.cache = map[string]stackedStack{}
	}
	r.cache[key] = entry
	r.mu.Unlock()
	return entry
}

func (r *stackedResolver) stackRecord(ctx context.Context, tenantID, stackID string) (*controlplane.Stack, error) {
	if r.stack == nil {
		return nil, errors.New("stack read unavailable")
	}
	return r.stack(ctx, tenantID, stackID)
}

func (r *stackedResolver) stackRows(ctx context.Context, tenantID, stackID string) ([]controlplane.ServiceRuntime, error) {
	if r.rows == nil {
		return nil, errors.New("service read unavailable")
	}
	return r.rows(ctx, tenantID, stackID)
}

// of resolves the row by its own ID among the stack's rows, so a server ID
// rewritten for display never changes the answer.
func (r *stackedResolver) of(ctx context.Context, service controlplane.ServiceRuntime) (jobs.StackedApplication, bool) {
	if r == nil || jobs.OwnApplicationProject(service) == "" {
		return jobs.StackedApplication{}, false
	}
	entry := r.load(ctx, service.TenantID, service.StackID)
	if !entry.ok {
		return jobs.StackedApplication{}, false
	}
	row := service
	for i := range entry.rows {
		if entry.rows[i].ID == service.ID {
			row = entry.rows[i]
			break
		}
	}
	app, ok := jobs.ResolveStackedApplications(entry.rows, row.ServerID, entry.nodeRef)[jobs.OwnApplicationProject(row)]
	return app, ok
}
