package httpguard

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Reasons of a start, stop or restart the Guard settled by looking at the one
// service, container or unit it names. The control plane reads them back.
const (
	ServiceObservedRunning      = "service_observed_running"
	ServiceObservedStopped      = "service_observed_stopped"
	ServiceObservedStartedAgain = "service_observed_started_again"
	ServiceObservedNotRestarted = "service_observed_not_restarted"
)

const (
	// serviceRunSettles is added to a command's own timeout before a state that
	// is not the wanted one counts: until then the command may still reach it.
	serviceRunSettles = 30 * time.Second
	// serviceRunRetry paces the looks at a service that could not be read, for
	// example while Docker still starts after a power cut.
	serviceRunRetry = time.Minute
)

// RunTarget is the one service, container or unit a start, stop or restart
// changes. The journal keeps it before the command starts.
type RunTarget struct {
	Action         string `json:"action"`
	ServiceKey     string `json:"service_key,omitempty"`
	Container      string `json:"container,omitempty"`
	Unit           string `json:"unit,omitempty"`
	TimeoutSeconds int32  `json:"timeout_seconds,omitempty"`
	// StartedBefore is, per container, when it had last started right before a
	// restart. It is only compared for being the same start, so no clock of
	// this server decides whether the restart happened.
	StartedBefore map[string]string `json:"started_before,omitempty"`
}

// ServiceRun is what the runtime of this node says about a RunTarget now.
// Running and Stopped speak for all containers of the target; both are false
// when they differ or are on their way.
type ServiceRun struct {
	Running bool
	Stopped bool
	// Starts is, per container, how it came to run; nil when unknown.
	Starts map[string]ContainerStart
}

// ContainerStart is Docker's own account of the last start of a container.
type ContainerStart struct {
	At string
	// ByPolicy: its restart policy started it again since somebody last asked.
	ByPolicy bool
}

// runTargetOf names what a start, stop or restart changes; nil for every other
// command.
func runTargetOf(command *agentpb.StackKitCommand) *RunTarget {
	target := RunTarget{TimeoutSeconds: command.GetTimeoutSeconds()}
	switch command.GetOperation() {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START:
		target.Action, target.ServiceKey = stackkitcommand.HostActionStart, command.GetServiceKey()
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP:
		target.Action, target.ServiceKey = stackkitcommand.HostActionStop, command.GetServiceKey()
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		target.Action, target.ServiceKey = stackkitcommand.HostActionRestart, command.GetServiceKey()
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL:
		target.Action, target.Container = command.GetApplicationAction(), command.GetApplicationContainerId()
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION:
		target.Action, target.Container = command.GetHostAction(), command.GetHostTarget()
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION:
		target.Action, target.Unit = command.GetHostAction(), command.GetHostTarget()
	default:
		return nil
	}
	target.ServiceKey, target.Container, target.Unit = strings.TrimSpace(target.ServiceKey), strings.TrimSpace(target.Container), strings.TrimSpace(target.Unit)
	return &target
}

var errServiceRunNotObservable = errors.New("the runtime does not name every container or unit of this target exactly once")

// ObserveServiceRun looks at the one service, container or unit now. It reads
// only. Anything but exactly one match per part is not observable: a replica or
// a look-alike never answers for the target.
func (c *SystemCollector) ObserveServiceRun(ctx context.Context, target RunTarget) (ServiceRun, error) {
	outcome := c.discovery.discover(ctx)
	parts, err := c.runTargetParts(ctx, target, outcome)
	if err != nil {
		return ServiceRun{}, err
	}
	run := ServiceRun{Running: true, Stopped: true}
	var containers []string
	for _, part := range parts {
		if part.PlatformType == discoveryPlatformDocker && !outcome.DockerComplete {
			return ServiceRun{}, errServiceRunNotObservable
		}
		run.Running = run.Running && part.Status == string(serviceregistry.ObservedRunning)
		// A paused container still holds its processes, and a unit that did its
		// work and ended reads as stopped too: neither proves a stop.
		run.Stopped = run.Stopped && part.exited
		if part.ContainerID != "" {
			containers = append(containers, part.ContainerID)
		}
	}
	if len(containers) != len(parts) {
		return run, nil
	}
	// Read after the listing, so a start in between only makes it newer.
	for id, start := range startsOf(containers, c.discovery.containerStarts(ctx)) {
		if run.Starts == nil {
			run.Starts = make(map[string]ContainerStart, len(containers))
		}
		run.Starts[id] = ContainerStart{At: start.at, ByPolicy: start.restarts > 0}
	}
	if len(run.Starts) != len(containers) {
		run.Starts = nil
	}
	return run, nil
}

// runTargetParts finds the measured rows of the target: one container or unit,
// or every long-running container of a service StackKits declares.
func (c *SystemCollector) runTargetParts(ctx context.Context, target RunTarget, outcome discoveryOutcome) ([]Service, error) {
	if target.ServiceKey != "" {
		manifest, err := c.accessManifest(ctx)
		if err != nil {
			return nil, err
		}
		return declaredServiceParts(manifest.RuntimeServices, outcome, target.ServiceKey)
	}
	var parts []Service
	for _, service := range outcome.Services {
		if runTargetMatches(target, service) {
			parts = append(parts, service)
		}
	}
	if len(parts) != 1 {
		return nil, errServiceRunNotObservable
	}
	return parts, nil
}

func runTargetMatches(target RunTarget, service Service) bool {
	switch {
	case target.Container != "":
		return service.PlatformType == discoveryPlatformDocker && service.ContainerID != "" &&
			(service.ContainerID == target.Container || service.RuntimeIdentity["container_name"] == strings.TrimPrefix(target.Container, "/") ||
				(len(target.Container) >= 12 && strings.HasPrefix(service.ContainerID, target.Container)))
	case target.Unit != "":
		return service.PlatformType == discoveryPlatformSystemd && service.PlatformID == target.Unit
	default:
		return false
	}
}

// declaredServiceParts finds the containers a service command addresses. The
// command names the application; its containers are listed under it by their own
// keys. One that is missing or not told apart makes the service unobservable.
func declaredServiceParts(facts []accessManifestRuntimeService, outcome discoveryOutcome, serviceKey string) ([]Service, error) {
	measured := composeDaemonMeasurements(facts, outcome)
	var parts []Service
	for _, fact := range facts {
		if !strings.EqualFold(firstNonEmpty(strings.TrimSpace(fact.ApplicationKey), strings.TrimSpace(fact.ServiceKey)), serviceKey) ||
			strings.EqualFold(strings.TrimSpace(fact.Lifecycle), "one_shot") {
			continue
		}
		row, found := measured[strings.ToLower(strings.TrimSpace(fact.ServiceKey))]
		if !found {
			return nil, errServiceRunNotObservable
		}
		parts = append(parts, outcome.Services[row])
	}
	if len(parts) == 0 {
		return nil, errServiceRunNotObservable
	}
	return parts, nil
}

// ReconcileServiceRun settles an interrupted start, stop or restart by what the
// service does now. It never runs the action again. The wanted state settles it
// at once; another state only after the command can no longer reach it. What
// cannot be read, or proves neither, stays open for the next look and for the
// owner.
func ReconcileServiceRun(ctx context.Context, request ReconcileRequest, observe func(context.Context, RunTarget) (ServiceRun, error)) ReconcileOutcome {
	open := ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "service_state_not_observable", RetryAfter: serviceRunRetry}
	target := request.Hint.Run
	if target == nil || observe == nil || target.TimeoutSeconds <= 0 {
		return ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "no_reconciliation_oracle_for_action"}
	}
	run, err := observe(ctx, *target)
	if err != nil {
		return open
	}
	started := sinceBefore(*target, run)
	switch {
	case target.Action == stackkitcommand.HostActionStart && run.Running:
		return ReconcileOutcome{Resolution: guardbinding.ResolutionObservedConverged, Reason: ServiceObservedRunning}
	case target.Action == stackkitcommand.HostActionStop && run.Stopped:
		return ReconcileOutcome{Resolution: guardbinding.ResolutionObservedConverged, Reason: ServiceObservedStopped}
	case target.Action == stackkitcommand.HostActionRestart && run.Running && started == startedAgain:
		return ReconcileOutcome{Resolution: guardbinding.ResolutionObservedConverged, Reason: ServiceObservedStartedAgain}
	}
	reason := ""
	switch {
	case run.Stopped:
		reason = ServiceObservedStopped
	case run.Running && target.Action == stackkitcommand.HostActionStop:
		reason = ServiceObservedRunning
	case run.Running && target.Action == stackkitcommand.HostActionRestart && started == startedSame:
		reason = ServiceObservedNotRestarted
	default:
		return open
	}
	if left := time.Duration(target.TimeoutSeconds)*time.Second + serviceRunSettles - request.OpenFor; left > 0 {
		open.Reason, open.RetryAfter = "service_state_settling", min(left, serviceRunRetry)
		return open
	}
	return ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: reason}
}

type startComparison int

const (
	// startedUnclear: the containers differ, were replaced, or the restart
	// policy started one of them.
	startedUnclear startComparison = iota
	// startedSame: every container still runs from its start before the command.
	startedSame
	// startedAgain: somebody started every container again.
	startedAgain
)

func sinceBefore(target RunTarget, run ServiceRun) startComparison {
	if len(run.Starts) == 0 || len(run.Starts) != len(target.StartedBefore) {
		return startedUnclear
	}
	same, again := true, true
	for id, start := range run.Starts {
		before, known := target.StartedBefore[id]
		if !known || before == "" || start.At == "" {
			return startedUnclear
		}
		same = same && start.At == before
		again = again && start.At != before && !start.ByPolicy
	}
	switch {
	case same:
		return startedSame
	case again:
		return startedAgain
	default:
		return startedUnclear
	}
}
