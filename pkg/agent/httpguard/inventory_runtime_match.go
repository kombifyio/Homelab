package httpguard

import (
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// Only a one-to-one match can speak for a declared daemon. Count claims
// before consuming any rows so neither manifest nor Docker order decides.
func composeDaemonMeasurements(facts []accessManifestRuntimeService, outcome discoveryOutcome) map[string]int {
	if !outcome.DockerComplete {
		return nil
	}
	// Compose operates on project and service. Two replicas under that
	// selector remain ambiguous even if only one reports the expected file.
	type selector struct{ project, service string }
	candidates := make(map[selector][]int)
	for i, service := range outcome.Services {
		if service.PlatformType != discoveryPlatformDocker || service.composeOneOff {
			continue
		}
		scope := selector{service.RuntimeIdentity["project"], service.RuntimeIdentity["service"]}
		candidates[scope] = append(candidates[scope], i)
	}
	declared := make(map[string]int)
	matches := make(map[string]int)
	claims := make([]int, len(outcome.Services))
	for _, fact := range facts {
		key := strings.ToLower(strings.TrimSpace(fact.ServiceKey))
		declared[key]++
		identity := fact.RuntimeIdentity
		if !strings.EqualFold(strings.TrimSpace(identity.Kind), "docker_compose_service") {
			continue
		}
		scope := selector{strings.TrimSpace(identity.Project), strings.TrimSpace(identity.Service)}
		rows := candidates[scope]
		if scope.project == "" || scope.service == "" || len(rows) != 1 {
			continue
		}
		i := rows[0]
		claims[i]++
		service := outcome.Services[i]
		// StackKits declares one file. A comma-separated Compose override
		// list could otherwise pass a suffix match on just the last file.
		file := service.RuntimeIdentity["file"]
		if service.ContainerID != "" && strings.TrimSpace(identity.File) != "" &&
			file != "" && !strings.Contains(file, ",") && runtimeFactMatches(fact, service) {
			matches[key] = i
		}
	}
	for key, i := range matches {
		if declared[key] != 1 || claims[i] != 1 {
			delete(matches, key)
		}
	}
	return matches
}

func runtimeFactService(fact accessManifestRuntimeService, stackKitVersion string) Service {
	identity := map[string]string{
		"kind": fact.RuntimeIdentity.Kind, "adapter": fact.RuntimeIdentity.Adapter,
		"runtime_ref": fact.RuntimeIdentity.RuntimeRef, "project": fact.RuntimeIdentity.Project,
		"file": fact.RuntimeIdentity.File, "deployment": fact.RuntimeIdentity.Deployment,
		"service": fact.RuntimeIdentity.Service, "unit": fact.RuntimeIdentity.Unit,
	}
	for key, value := range identity {
		if strings.TrimSpace(value) == "" {
			delete(identity, key)
		}
	}
	key := strings.ToLower(strings.TrimSpace(fact.ServiceKey))
	return Service{
		ID: key, ServiceID: key, Key: key, Name: firstNonEmpty(fact.DisplayName, key),
		Status: string(serviceregistry.ObservedUnknown), Source: serviceregistry.SourceStackKitsInventory,
		Instance: "default", StackKitVersion: stackKitVersion,
		ApplicationKey:         strings.ToLower(strings.TrimSpace(fact.ApplicationKey)),
		ApplicationDisplayName: firstNonEmpty(fact.ApplicationDisplayName, fact.DisplayName, fact.ApplicationKey),
		Role:                   strings.TrimSpace(fact.Role), Lifecycle: strings.TrimSpace(fact.Lifecycle),
		OperationalImpact: strings.TrimSpace(fact.OperationalImpact),
		InternalAddress:   strings.TrimSpace(fact.InternalAddress), RuntimeIdentity: identity,
		Health: map[string]any{"source": "stackkit-runtime-identity", "status": "unknown"},
	}
}

func mergeRuntimeMeasurement(declared, measured Service) Service {
	declared.Status, declared.ContainerID = measured.Status, measured.ContainerID
	if declared.RuntimeIdentity == nil {
		declared.RuntimeIdentity = map[string]string{}
	}
	declared.RuntimeIdentity["container_name"] = measured.RuntimeIdentity["container_name"]
	declared.PlatformID, declared.PlatformType, declared.Image = measured.PlatformID, measured.PlatformType, measured.Image
	declared.ImageVersion = measured.ImageVersion
	declared.Health = measured.Health
	declared.justStarted = measured.justStarted
	// What the unit says about itself travels with the component, so the
	// control plane recognizes a StackKit container the same way it recognizes
	// an unmanaged one.
	declared.Labels, declared.Fingerprint = measured.Labels, measured.Fingerprint
	declared.Favicon = measured.Favicon
	declared.ObservedRelations = measured.ObservedRelations
	return declared
}

func mergeDeclaredService(access, runtime Service) Service {
	if runtime.Status == string(serviceregistry.ObservedUnknown) && !runtime.isComposeDaemon() {
		runtime.Status, runtime.Health = access.Status, access.Health
	}
	runtime.URL, runtime.Endpoints = access.URL, access.Endpoints
	runtime.Actions, runtime.DesiredState, runtime.EvidenceRef = access.Actions, access.DesiredState, access.EvidenceRef
	if runtime.ApplicationDisplayName == "" {
		runtime.ApplicationDisplayName = firstNonEmpty(access.Name, runtime.ApplicationKey)
	}
	return runtime
}

func runtimeFactMatches(fact accessManifestRuntimeService, measured Service) bool {
	kind := strings.ToLower(strings.TrimSpace(fact.RuntimeIdentity.Kind))
	switch kind {
	case "docker_compose_service":
		return measured.PlatformType == discoveryPlatformDocker &&
			strings.EqualFold(measured.RuntimeIdentity["kind"], kind) &&
			strings.EqualFold(measured.RuntimeIdentity["project"], strings.TrimSpace(fact.RuntimeIdentity.Project)) &&
			strings.EqualFold(measured.RuntimeIdentity["service"], strings.TrimSpace(fact.RuntimeIdentity.Service)) &&
			runtimeIdentityPathMatches(measured.RuntimeIdentity["file"], fact.RuntimeIdentity.File)
	case "systemd_unit":
		return measured.PlatformType == discoveryPlatformSystemd &&
			strings.EqualFold(measured.PlatformID, strings.TrimSpace(fact.RuntimeIdentity.Unit))
	default:
		return false
	}
}

func runtimeIdentityPathMatches(observed, declared string) bool {
	observed = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(strings.TrimSpace(observed))), "./")
	declared = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(strings.TrimSpace(declared))), "./")
	if declared == "" {
		return true
	}
	return observed == declared || strings.HasSuffix(observed, "/"+declared)
}
