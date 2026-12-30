package homeassistant

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"

	"github.com/kombifyio/stackkits/contracts/runtimeexecutor"
)

const (
	instanceOriginNew      = "new"
	managementScopeManaged = "managed"
	installationMethodHAOS = "haos"
)

// applianceInstance and applianceArtifact are aliases of unnamed types, so a
// decoding error names only the JSON field and no internal type.
type applianceInstance = struct {
	Platform            string `json:"platform"`
	InstallationMethod  string `json:"installationMethod"`
	InstanceOrigin      string `json:"instanceOrigin"`
	ManagementScope     string `json:"managementScope"`
	ConfigurationPolicy string `json:"configurationPolicy"`
	DataCustody         string `json:"dataCustody"`
	BaselinePolicy      string `json:"baselinePolicy"`
	BaselineVersion     string `json:"baselineVersion,omitempty"`
}

type applianceArtifact = struct {
	APIVersion string            `json:"apiVersion"`
	ModuleRef  string            `json:"moduleRef"`
	SiteRef    string            `json:"siteRef"`
	NodeRef    string            `json:"nodeRef"`
	Instance   applianceInstance `json:"instance"`
}

// admittedInstance returns the instance the request's only artifact describes,
// once the target, the artifact and the health targets all name the same one.
func admittedInstance(r runtimeexecutor.ExecutionRequest, t runtimeexecutor.RuntimeTarget) (applianceInstance, error) {
	if !applianceTargetShape(r, t) {
		return applianceInstance{}, ErrUnauthorized
	}
	a := r.Artifacts[0]
	if !artifactOwnedByTarget(a, t) || !artifactContractsMatch(a, t) {
		return applianceInstance{}, ErrUnauthorized
	}
	artifact, err := decodeApplianceArtifact(a.Content)
	if err != nil {
		return applianceInstance{}, err
	}
	if !artifactDescribesTarget(artifact, t) || !baselinePolicyAllowed(artifact.Instance) {
		return applianceInstance{}, ErrUnauthorized
	}
	for _, health := range r.HealthTargets {
		if !instanceHealthTarget(health, t) {
			return applianceInstance{}, ErrUnauthorized
		}
	}
	return artifact.Instance, nil
}

func applianceTargetShape(r runtimeexecutor.ExecutionRequest, t runtimeexecutor.RuntimeTarget) bool {
	return len(r.Artifacts) == 1 && len(t.ArtifactRefs) == 1 && len(r.AccessBindings) == 0 && len(r.BackupTargetBindings) == 0 &&
		t.RuntimeKind == "external" && t.RuntimeDelivery == "external-control-plane" && t.RuntimeEngine == "api" &&
		t.OwnerKind == "module" && t.OwnerRef == t.ModuleRef && t.UnitRef == "instance" && t.WorkloadRef == "smart-home" &&
		len(t.SiteRefs) == 1 && len(t.NodeRefs) == 1
}

func artifactOwnedByTarget(a runtimeexecutor.Artifact, t runtimeexecutor.RuntimeTarget) bool {
	return a.ID == t.ArtifactRefs[0] && a.OwnerKind == "render-instance" && a.OwnerRef == t.InstanceRef && a.InstanceRef == t.InstanceRef &&
		a.ModuleRef == t.ModuleRef && a.ProviderRef == t.ProviderRef && a.UnitRef == t.UnitRef &&
		reflect.DeepEqual(a.SiteRefs, t.SiteRefs) && reflect.DeepEqual(a.NodeRefs, t.NodeRefs)
}

func artifactContractsMatch(a runtimeexecutor.Artifact, t runtimeexecutor.RuntimeTarget) bool {
	return a.OwnerContractHash == t.UnitContractHash && a.UnitContractHash == t.UnitContractHash &&
		a.ModuleContractHash == t.ModuleContractHash && a.ProviderContractHash == t.ProviderContractHash &&
		a.Format == "json" && a.Kind == "native-config"
}

// decodeApplianceArtifact reads one artifact. CUE and the pinned CLI own
// semantic validation. This consumer only decodes their closed transport and
// checks local binding substitution.
func decodeApplianceArtifact(content []byte) (applianceArtifact, error) {
	var artifact applianceArtifact
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&artifact); err != nil {
		return applianceArtifact{}, err
	}
	var trailing any
	if !errors.Is(decoder.Decode(&trailing), io.EOF) {
		return applianceArtifact{}, ErrUnauthorized
	}
	return artifact, nil
}

func artifactDescribesTarget(artifact applianceArtifact, t runtimeexecutor.RuntimeTarget) bool {
	i := artifact.Instance
	return artifact.APIVersion == "stackkit.home-assistant-instance/v1" && artifact.ModuleRef == t.ModuleRef &&
		artifact.SiteRef == t.SiteRefs[0] && artifact.NodeRef == t.NodeRefs[0] &&
		i.Platform == "home-assistant" && i.ConfigurationPolicy == "preserve-user-changes" && i.DataCustody == "external-instance-owner"
}

// baselinePolicyAllowed lets only a new managed HAOS instance receive the
// fresh baseline; every other instance keeps what it has.
func baselinePolicyAllowed(i applianceInstance) bool {
	if i.InstanceOrigin == instanceOriginNew {
		return i.ManagementScope == managementScopeManaged && i.BaselinePolicy == "fresh-only" && i.BaselineVersion == "1" && i.InstallationMethod == installationMethodHAOS
	}
	return i.BaselinePolicy == "preserve" && i.BaselineVersion == ""
}

// instanceHealthTarget accepts only the native application read of the target.
func instanceHealthTarget(health runtimeexecutor.HealthTarget, t runtimeexecutor.RuntimeTarget) bool {
	return health.RuntimeRequirementID == t.RequirementID && health.TargetRef == t.InstanceRef && health.RouteRef == "" && health.Probe == nil
}

// observedOutcome reports the target and its health from one observation.
func observedOutcome(r runtimeexecutor.ExecutionRequest, t runtimeexecutor.RuntimeTarget, observation []byte) (runtimeexecutor.ExecutionOutcome, error) {
	sum := sha256.Sum256(observation)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	ref := "home-assistant-observation:" + r.RequestDigest
	out := runtimeexecutor.ExecutionOutcome{Runtime: []runtimeexecutor.RuntimeOutcome{{RequirementID: t.RequirementID, InstanceRef: t.InstanceRef, Status: runtimeexecutor.RuntimeStatusApplied, ObservationRef: ref, ObservationDigest: digest}}}
	for _, health := range r.HealthTargets {
		// Only the native application read was actually probed. A routed HTTP
		// health requirement needs its own executor and cannot inherit this PASS.
		if !instanceHealthTarget(health, t) {
			return runtimeexecutor.ExecutionOutcome{}, ErrUnauthorized
		}
		out.Health = append(out.Health, runtimeexecutor.HealthOutcome{RequirementID: health.RequirementID, TargetRef: health.TargetRef, Status: runtimeexecutor.HealthStatusHealthy, ObservationRef: ref, ObservationDigest: digest})
	}
	return out, nil
}
