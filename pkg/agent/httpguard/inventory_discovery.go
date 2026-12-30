package httpguard

import (
	"context"
	"strings"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// appendDiscoveredServices adds the services running on the host that no
// StackKit declared. A discovered service never displaces a manifest service:
// the manifest carries a declared contract, discovery only carries evidence.

// discoveredApplicationBucket derives the application grouping for a
// discovered unit the manifest did not claim, with the same rule the control
// plane applies to rows persisted earlier (pkg/appcatalog.Group): a compose
// project is the operator's own application boundary, a recognized application
// becomes its catalog application, any other docker container is its own
// application, and everything else stays in the honest System bucket.
func discoveredApplicationBucket(service Service) (key string, display string) {
	subject := serviceSubject(service)
	if service.RuntimeIdentity["kind"] == "docker_compose_service" {
		subject.ComposeProject = service.RuntimeIdentity["project"]
	}
	grouping := appcatalog.Group(subject)
	return grouping.Key, grouping.DisplayName
}

// serviceSubject is what one discovered unit reports about itself, in the form
// the shared recognition layers read: its name and image, its allow-listed
// labels (layer 1) and the application the HTTP probe proved (layer 3).
func serviceSubject(service Service) appcatalog.Subject {
	return appcatalog.Subject{
		Name: service.Name, Image: service.Image, Platform: service.PlatformType,
		ComposeService: service.RuntimeIdentity["service"],
		Labels:         service.Labels, Fingerprint: service.Fingerprint,
	}
}

// finalizeDiscoveredService groups a discovered unit and gives it the one
// reachable address its published ports prove. An application key a caller
// already set is kept; an address the HTTP probe proved is kept too, and only
// a unit the probe proved nothing for falls back to publishedAddress.
func finalizeDiscoveredService(service Service, host Host) Service {
	if service.ApplicationKey == "" {
		service.ApplicationKey, service.ApplicationDisplayName = discoveredApplicationBucket(service)
	}
	if service.InternalAddress == "" {
		service.InternalAddress = publishedAddress(service, host)
	}
	return service
}

func (c *SystemCollector) appendDiscoveredServices(ctx context.Context, snapshot Snapshot) Snapshot {
	outcome := c.discovery.discover(ctx)
	// Ask the discovered applications' own published ports what they are before
	// grouping and the address are decided: the proof feeds both.
	c.discovery.recognize(ctx, outcome.Services, snapshot.Host)
	snapshot.DiscoveryObserved = outcome.Probed
	snapshot.DiscoveryComplete = outcome.Complete
	snapshot.DockerDiscoveryComplete = outcome.DockerComplete
	snapshot.Host.DockerVersion = outcome.DockerVersion
	snapshot.Host.ContainerRuntime = c.discovery.containerRuntime(ctx)
	// Without a container listing (no Docker on the host, or the engine is
	// down) the executor is not asked and the inventory carries no
	// terminal_eligibility: no evidence, which nothing reads as eligible.
	if outcome.DockerListed {
		snapshot.TerminalEligibility = c.discovery.terminalEligibility(ctx)
	}
	if len(snapshot.runtimeServices) > 0 {
		return wholeDiscoveryRelations(reconcileManifestRuntimeServices(snapshot, outcome))
	}
	declared := make(map[string]struct{}, len(snapshot.Services))
	for _, service := range snapshot.Services {
		declared[strings.ToLower(strings.TrimSpace(service.Key))] = struct{}{}
	}
	for _, service := range outcome.Services {
		if _, alreadyDeclared := declared[strings.ToLower(strings.TrimSpace(service.Key))]; alreadyDeclared {
			continue
		}
		snapshot.Services = append(snapshot.Services, finalizeDiscoveredService(service, snapshot.Host))
		snapshot.DiscoveredServiceCount++
	}
	return wholeDiscoveryRelations(snapshot)
}

// wholeDiscoveryRelations withdraws every relation's completeness when the
// discovery itself was not whole: a dropped container may be another replica
// or another service of the same name, so no single row speaks for its set.
func wholeDiscoveryRelations(snapshot Snapshot) Snapshot {
	if snapshot.DiscoveryComplete && snapshot.DockerDiscoveryComplete {
		return snapshot
	}
	for index := range snapshot.Services {
		snapshot.Services[index].ObservedRelations = partialRelations(snapshot.Services[index].ObservedRelations)
	}
	return snapshot
}

// reconcileManifestRuntimeServices joins StackKits' declared runtime identity
// to measured Docker/systemd rows. Matched discovery rows become components of
// the declared application and therefore do not reappear as duplicate
// technical services. Unmatched discovery remains honest System Services.
func reconcileManifestRuntimeServices(snapshot Snapshot, outcome discoveryOutcome) Snapshot {
	discovered := outcome.Services
	measurements := composeDaemonMeasurements(snapshot.runtimeServices, outcome)
	existing := make(map[string]int, len(snapshot.Services))
	for index := range snapshot.Services {
		existing[strings.ToLower(strings.TrimSpace(snapshot.Services[index].Key))] = index
	}
	usedDiscovery := make(map[int]bool, len(discovered))
	declared := make(map[string]bool, len(snapshot.runtimeServices))
	for _, fact := range snapshot.runtimeServices {
		serviceKey := strings.ToLower(strings.TrimSpace(fact.ServiceKey))
		applicationKey := strings.ToLower(strings.TrimSpace(fact.ApplicationKey))
		if serviceKey == "" || applicationKey == "" || declared[serviceKey] {
			continue
		}
		declared[serviceKey] = true
		component := runtimeFactService(fact, snapshot.StackKitVersion)
		if component.isComposeDaemon() {
			if index, ok := measurements[serviceKey]; ok {
				usedDiscovery[index] = true
				component = mergeRuntimeMeasurement(component, discovered[index])
				component.RuntimeIdentity["measurement"] = serviceregistry.ComposeDaemonMeasurementV1
			}
		} else {
			matches := 0
			for index := range discovered {
				if runtimeFactMatches(fact, discovered[index]) {
					matches++
				}
			}
			for index := range discovered {
				if usedDiscovery[index] || !runtimeFactMatches(fact, discovered[index]) {
					continue
				}
				usedDiscovery[index] = true
				component = mergeRuntimeMeasurement(component, discovered[index])
				break
			}
			if matches > 1 {
				// Several containers match, used or not: one container's
				// relations are not the declared service's whole set.
				component.ObservedRelations = partialRelations(component.ObservedRelations)
			}
		}
		if index, ok := existing[serviceKey]; ok {
			snapshot.Services[index] = mergeDeclaredService(snapshot.Services[index], component)
			continue
		}
		existing[serviceKey] = len(snapshot.Services)
		snapshot.Services = append(snapshot.Services, component)
	}
	for index, service := range discovered {
		if usedDiscovery[index] {
			continue
		}
		service = finalizeDiscoveredService(service, snapshot.Host)
		service.Role = firstNonEmpty(service.Role, "component")
		service.Lifecycle = firstNonEmpty(service.Lifecycle, "daemon")
		service.OperationalImpact = undeclaredImpact
		snapshot.Services = append(snapshot.Services, service)
		snapshot.DiscoveredServiceCount++
	}
	unique := boundedUniqueServices(snapshot.Services, len(snapshot.Services)+1)
	if len(unique) > discoveryDefaultMax {
		snapshot.DiscoveryComplete = false
	}
	snapshot.Services = boundedUniqueServices(unique, discoveryDefaultMax)
	return snapshot
}

func (s Service) isComposeDaemon() bool {
	return strings.EqualFold(s.Lifecycle, "daemon") && strings.EqualFold(strings.TrimSpace(s.RuntimeIdentity["kind"]), "docker_compose_service")
}

// undeclaredImpact marks a container the access manifest does not declare.
const undeclaredImpact = "unknown"
