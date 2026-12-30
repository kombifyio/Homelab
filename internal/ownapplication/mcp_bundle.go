package ownapplication

// Tier 4 (A9, platform-m09kf.13.10) isolated Homelab MCP container bundle:
// the node half of the Gateway admission in
// kombify-Gateway cloudflare-edge/src/homelab-mcp-container-bundle-activation.ts.
//
// The Gateway admits a reviewed `HomelabMcpContainerPlanWire` and pins it by
// `kombify.homelab-mcp-container-plan.digest.v1` (canonicalAuthorityDigestV2:
// SHA-256 of "<domain>\n<RFC 8785 canonical JSON>\n"). Homelab re-admits the
// same plan here, recomputes the digest over the exact wire bytes, converts it
// into one isolated homelab.own-application/v2 document for the pinned
// StackKits CLI, and drives the deterministic four-step teardown. Nothing here
// grants a Vault credential, FGA permission, lease or host authority: the
// container runs only what the closed own-application contract admits.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"
)

const (
	McpContainerBundleActivationSchema = "kombify.homelab-mcp-container-bundle-activation.v1"
	McpContainerBundleTeardownSchema   = "kombify.homelab-mcp-container-bundle-teardown.v1"
	McpContainerPlanDigestDomain       = "kombify.homelab-mcp-container-plan.digest.v1"
	McpLocalBuildImagePrefix           = "local-build/"

	maxMcpEgressTargets = 16
	maxMcpSecretRefs    = 64
	maxMcpEnvVars       = 64
	maxMcpUIModules     = 16
	maxSafeInteger      = 1<<53 - 1
)

// McpImageSource classifies whether a Tier 4 MCP container image is a pinned
// public registry image or a rootless locally built node image (D-2026-12-25-10).
type McpImageSource string

const (
	McpImageSourceRegistry   McpImageSource = "registry"
	McpImageSourceLocalBuild McpImageSource = "local_build"
)

// McpBundleTeardownStep is one ordered step of a Tier 4 bundle teardown.
type McpBundleTeardownStep string

const (
	TeardownUnmountDashboardModule        McpBundleTeardownStep = "unmount_dashboard_module"
	TeardownRevokeCompanionLease          McpBundleTeardownStep = "revoke_companion_lease"
	TeardownRevokeLanMcpRelay             McpBundleTeardownStep = "revoke_lan_mcp_relay"
	TeardownRemoveOwnApplicationContainer McpBundleTeardownStep = "remove_own_application_container"
)

// McpBundleTeardownSteps is the only admitted teardown order: no dangling UI
// module, lease, relay grant or container can remain behind a later step.
var McpBundleTeardownSteps = []McpBundleTeardownStep{
	TeardownUnmountDashboardModule,
	TeardownRevokeCompanionLease,
	TeardownRevokeLanMcpRelay,
	TeardownRemoveOwnApplicationContainer,
}

var (
	mcpBundleIDPattern       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)
	mcpRelayInstancePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	mcpAttachedConnector     = regexp.MustCompile(`^attached:[0-9a-f]{16}$`)
	mcpSHA256Digest          = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	mcpEnvVarName            = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	mcpPathPattern           = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{0,127}$`)
	mcpApplicationNameFormat = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	mcpDNSLabelFormat        = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

// ValidMcpOutboundApprovalRef reports whether ref is a bounded, canonical
// owner approval reference elevating a local build to outbound Internet.
func ValidMcpOutboundApprovalRef(ref string) bool {
	return contract.ValidOutboundApprovalRef(ref)
}

// McpEgressTarget is one per-app ownappfirewall IPv4 egress target.
type McpEgressTarget struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

// McpContainerResources are the bounded container caps (integers only, as
// canonicalAuthorityDigestV2 admits safe integers only).
type McpContainerResources struct {
	MemoryMiB *int `json:"memoryMiB,omitempty"`
	CPUMilli  *int `json:"cpuMilli,omitempty"`
}

// McpRelayTarget is the paired kombify-connect LAN relay of the container.
type McpRelayTarget struct {
	InstanceID  string `json:"instanceId"`
	EndpointURL string `json:"endpointUrl"`
}

// McpContainerBundlePlanV1 is the typed `HomelabMcpContainerPlanWire`.
// UIModules stay opaque: the Gateway admits `user-attached` `primitive.*`
// bindings, and the node only carries them inside the pinned digest.
type McpContainerBundlePlanV1 struct {
	OwnApplicationAPIVersion string                 `json:"ownApplicationApiVersion"`
	ApplicationName          string                 `json:"applicationName"`
	Image                    string                 `json:"image"`
	LocalBuildSourceDigest   string                 `json:"localBuildSourceDigest,omitempty"`
	OutboundApprovalRef      string                 `json:"outboundApprovalRef,omitempty"`
	HTTPPort                 int                    `json:"httpPort"`
	McpPath                  string                 `json:"mcpPath"`
	OutboundInternet         *bool                  `json:"outboundInternet,omitempty"`
	EgressAllowlist          []McpEgressTarget      `json:"egressAllowlist,omitempty"`
	Environment              map[string]string      `json:"environment,omitempty"`
	SecretRefs               map[string]string      `json:"secretRefs,omitempty"`
	Resources                *McpContainerResources `json:"resources,omitempty"`
	Relay                    McpRelayTarget         `json:"relay"`
	UIModules                []json.RawMessage      `json:"uiModules,omitempty"`
}

// UnmarshalJSON enforces the closed plan wire contract and rejects explicit
// empty, whitespace-only, or null optional string fields (outboundApprovalRef,
// localBuildSourceDigest) fail-closed so canonical plan digests never diverge
// between omitted keys and explicit empty strings.
func (p *McpContainerBundlePlanV1) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errors.New("plan must be a JSON object")
	}
	type wire McpContainerBundlePlanV1
	var value wire
	if err := contract.Decode(raw, &value); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if rawRef, present := fields["outboundApprovalRef"]; present {
		if bytes.Equal(bytes.TrimSpace(rawRef), []byte("null")) || strings.TrimSpace(value.OutboundApprovalRef) == "" {
			return errors.New("plan.outboundApprovalRef must be a non-empty approval reference or omitted")
		}
	}
	if rawDigest, present := fields["localBuildSourceDigest"]; present {
		if bytes.Equal(bytes.TrimSpace(rawDigest), []byte("null")) || strings.TrimSpace(value.LocalBuildSourceDigest) == "" {
			return errors.New("plan.localBuildSourceDigest must be a non-empty sha256 digest or omitted")
		}
	}
	*p = McpContainerBundlePlanV1(value)
	return nil
}

// McpLocalBuildSource aliases contracts/ownapplication.LocalBuildSource on the
// homelab.own-application/v2 wire contract.
type McpLocalBuildSource = contract.LocalBuildSource

// McpOwnApplicationDocument is one isolated homelab.own-application/v2 document
// backed directly by a validated contract.Application (including LocalBuild
// from github.com/kombifyio/stackkits/contracts/ownapplication).
type McpOwnApplicationDocument struct {
	contract.Application
}

// LocalBuildSource returns a copy of the document's local-build metadata, or nil
// for registry-sourced own applications.
func (d McpOwnApplicationDocument) LocalBuildSource() *McpLocalBuildSource {
	if d.LocalBuild == nil {
		return nil
	}
	cp := *d.LocalBuild
	return &cp
}

// UnmarshalJSON decodes a homelab.own-application/v2 wire document and rejects
// an explicit null localBuild field fail-closed.
func (d *McpOwnApplicationDocument) UnmarshalJSON(raw []byte) error {
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if lbRaw, ok := wire["localBuild"]; ok && bytes.Equal(bytes.TrimSpace(lbRaw), []byte("null")) {
		return errors.New("localBuild must be an object when present")
	}
	var app contract.Application
	if err := json.Unmarshal(raw, &app); err != nil {
		return err
	}
	d.Application = app
	return nil
}

// McpContainerBundleActivationRequestV1 pins the reviewed plan, image, relay
// and private skill preview of one activation.
type McpContainerBundleActivationRequestV1 struct {
	SchemaVersion       string `json:"schemaVersion"`
	BundleID            string `json:"bundleId"`
	ApplicationName     string `json:"applicationName"`
	ContainerPlanDigest string `json:"containerPlanDigest"`
	ImageDigest         string `json:"imageDigest"`
	RelayInstanceID     string `json:"relayInstanceId"`
	PrivateEquipmentID  string `json:"privateEquipmentId"`
	PreviewDigest       string `json:"previewDigest"`
}

// McpContainerBundleTeardownRequestV1 is one atomic bundle teardown.
type McpContainerBundleTeardownRequestV1 struct {
	SchemaVersion       string                  `json:"schemaVersion"`
	BundleID            string                  `json:"bundleId"`
	ApplicationName     string                  `json:"applicationName"`
	RelayInstanceID     string                  `json:"relayInstanceId"`
	AttachedConnectorID string                  `json:"attachedConnectorId"`
	PrivateEquipmentID  string                  `json:"privateEquipmentId"`
	DeleteData          *bool                   `json:"deleteData"`
	TeardownSteps       []McpBundleTeardownStep `json:"teardownSteps"`
}

// AdmittedMcpContainerBundle is one verified activation: the plan, its
// recomputed digest, image source class and the extracted image digest.
type AdmittedMcpContainerBundle struct {
	Request     McpContainerBundleActivationRequestV1
	Plan        McpContainerBundlePlanV1
	PlanDigest  string
	ImageDigest string
	ImageSource McpImageSource
}

// ParseMcpContainerBundlePlanV1 decodes one closed plan (unique keys, no
// unknown fields, 64 KiB), validates it and returns its canonical digest over
// the exact wire bytes, matching the Gateway's homelabMcpContainerPlanDigest.
func ParseMcpContainerBundlePlanV1(raw []byte) (McpContainerBundlePlanV1, string, error) {
	var plan McpContainerBundlePlanV1
	if err := contract.Decode(raw, &plan); err != nil {
		return plan, "", err
	}
	if err := plan.Validate(); err != nil {
		return plan, "", err
	}
	digest, err := McpContainerPlanDigest(raw)
	if err != nil {
		return plan, "", err
	}
	return plan, digest, nil
}

// Validate mirrors admitHomelabMcpContainerPlan. Every refusal is a fixed
// message; no plan value is echoed.
func (p McpContainerBundlePlanV1) Validate() error {
	if p.OwnApplicationAPIVersion != contract.APIVersionV2 {
		return errors.New("plan.ownApplicationApiVersion must be homelab.own-application/v2")
	}
	if !validMcpApplicationName(p.ApplicationName) {
		return errors.New("plan.applicationName must be 1..40 lowercase DNS chars without kombify/stackkit prefix")
	}
	imgInfo, err := parseMcpImage(p.Image)
	if err != nil {
		return err
	}
	isLocalBuild := imgInfo.source == McpImageSourceLocalBuild
	if isLocalBuild {
		if imgInfo.localName != p.ApplicationName {
			return errors.New("plan.image local-build name must match plan.applicationName")
		}
		if !mcpSHA256Digest.MatchString(p.LocalBuildSourceDigest) {
			return errors.New("plan.localBuildSourceDigest is required and must be sha256:<64 lowercase hex> for local-build images")
		}
		if p.OutboundInternet != nil && *p.OutboundInternet {
			if !ValidMcpOutboundApprovalRef(p.OutboundApprovalRef) {
				return errors.New("plan.outboundInternet true for local-build images requires a valid plan.outboundApprovalRef")
			}
		} else if p.OutboundApprovalRef != "" {
			return errors.New("plan.outboundApprovalRef elevates outboundInternet; set outboundInternet true or omit it")
		}
		if len(p.EgressAllowlist) == 0 {
			return errors.New("plan.egressAllowlist must be non-empty with RFC1918 IPv4 targets for local-build images")
		}
	} else {
		if p.LocalBuildSourceDigest != "" {
			return errors.New("plan.localBuildSourceDigest is only permitted for local-build images")
		}
		if p.OutboundApprovalRef != "" {
			return errors.New("plan.outboundApprovalRef is only permitted for local-build images")
		}
	}
	if p.HTTPPort < 1 || p.HTTPPort > 65535 {
		return errors.New("plan.httpPort must be 1..65535")
	}
	if !mcpPathPattern.MatchString(p.McpPath) || strings.Contains(p.McpPath, "..") {
		return errors.New("plan.mcpPath must be a normalized path starting with /")
	}
	if len(p.EgressAllowlist) > maxMcpEgressTargets {
		return fmt.Errorf("plan.egressAllowlist permits at most %d targets", maxMcpEgressTargets)
	}
	seen := map[McpEgressTarget]bool{}
	for _, target := range p.EgressAllowlist {
		if err := contract.ValidateEgressTarget(contract.EgressTarget(target)); err != nil {
			return fmt.Errorf("plan.egressAllowlist: %w", err)
		}
		if isLocalBuild {
			ip, parseErr := netip.ParseAddr(target.Host)
			if parseErr != nil || !ip.Is4() || !ip.IsPrivate() {
				return errors.New("plan.egressAllowlist targets for local-build images must be RFC1918 IPv4 addresses")
			}
		}
		if seen[target] {
			return errors.New("plan.egressAllowlist targets must be unique")
		}
		seen[target] = true
	}
	if len(p.Environment) > maxMcpEnvVars {
		return fmt.Errorf("plan.environment permits at most %d entries", maxMcpEnvVars)
	}
	for key, value := range p.Environment {
		if !mcpEnvVarName.MatchString(key) || len(value) > 4096 || strings.ContainsAny(value, "\x00\r\n") {
			return errors.New("plan.environment has an invalid variable name or value")
		}
	}
	if len(p.SecretRefs) > maxMcpSecretRefs {
		return fmt.Errorf("plan.secretRefs permits at most %d entries", maxMcpSecretRefs)
	}
	for key, ref := range p.SecretRefs {
		if !mcpEnvVarName.MatchString(key) || ref != "secret://own-"+p.ApplicationName+"/"+key {
			return errors.New("plan.secretRefs must map each variable strictly to its own-application custody reference")
		}
		if _, collides := p.Environment[key]; collides {
			return errors.New("plan.secretRefs collides with an environment variable")
		}
	}
	memory, cpu := p.limits()
	if memory < 64 || memory > 8192 {
		return errors.New("plan.resources.memoryMiB must be an integer 64..8192")
	}
	if cpu < 100 || cpu > 4000 {
		return errors.New("plan.resources.cpuMilli must be an integer 100..4000")
	}
	if !mcpRelayInstancePattern.MatchString(p.Relay.InstanceID) {
		return errors.New("plan.relay.instanceId is not a kombify-connect instance id")
	}
	if !validMcpEndpoint(p.Relay.EndpointURL, p.HTTPPort, p.McpPath) {
		return errors.New("plan.relay.endpointUrl must be an http/https endpoint matching httpPort and mcpPath without credentials, query or hash")
	}
	if len(p.UIModules) > maxMcpUIModules {
		return fmt.Errorf("plan.uiModules permits at most %d bindings", maxMcpUIModules)
	}
	for _, module := range p.UIModules {
		trimmed := bytes.TrimSpace(module)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return errors.New("plan.uiModules entries must be module binding objects")
		}
	}
	return nil
}

func (p McpContainerBundlePlanV1) limits() (memoryMiB, cpuMilli int) {
	memoryMiB, cpuMilli = 512, 1000
	if p.Resources != nil {
		if p.Resources.MemoryMiB != nil {
			memoryMiB = *p.Resources.MemoryMiB
		}
		if p.Resources.CPUMilli != nil {
			cpuMilli = *p.Resources.CPUMilli
		}
	}
	return memoryMiB, cpuMilli
}

// ImageDigest is the digest extracted from the validated pinned image.
func (p McpContainerBundlePlanV1) ImageDigest() string {
	digest, _ := mcpImageDigest(p.Image)
	return digest
}

// ImageSource reports whether the plan runs a pinned registry image or a
// rootless locally built node image.
func (p McpContainerBundlePlanV1) ImageSource() McpImageSource {
	info, err := parseMcpImage(p.Image)
	if err != nil {
		return ""
	}
	return info.source
}

// OwnApplication converts the admitted plan into one isolated
// homelab.own-application/v2 document on the installation domain. The image
// is digest-pinned (either public registry or local-build/<name>@sha256:...),
// outbound Internet is explicit (false for local builds, false unless the
// reviewed registry plan says otherwise), egress is the per-app firewall
// allowlist only, secrets stay own-application custody references and
// resources stay capped. The closed contract carries no command, capability,
// device or host mount.
func (p McpContainerBundlePlanV1) OwnApplication(installationDomain string) (McpOwnApplicationDocument, error) {
	if err := p.Validate(); err != nil {
		return McpOwnApplicationDocument{}, err
	}
	imgInfo, err := parseMcpImage(p.Image)
	if err != nil {
		return McpOwnApplicationDocument{}, err
	}
	hostname := "own-" + p.ApplicationName + "." + installationDomain
	if !validOwnApplicationHostname(hostname, "own-"+p.ApplicationName) {
		return McpOwnApplicationDocument{}, errors.New("own application conversion refused: hostname must use lowercase DNS labels")
	}
	outbound := p.OutboundInternet != nil && *p.OutboundInternet
	memory, cpu := p.limits()
	app := contract.Application{
		APIVersion:       contract.APIVersionV2,
		Name:             p.ApplicationName,
		Image:            p.Image,
		HTTPPort:         p.HTTPPort,
		Hostname:         hostname,
		OutboundInternet: &outbound,
		Resources:        contract.Resources{MemoryMiB: memory, CPUs: float64(cpu) / 1000},
	}
	if len(p.Environment) != 0 {
		app.Environment = make(map[string]string, len(p.Environment))
		for key, value := range p.Environment {
			app.Environment[key] = value
		}
	}
	if len(p.SecretRefs) != 0 {
		app.SecretRefs = make(map[string]string, len(p.SecretRefs))
		for key, ref := range p.SecretRefs {
			app.SecretRefs[key] = ref
		}
	}
	for _, target := range p.EgressAllowlist {
		app.EgressAllowlist = append(app.EgressAllowlist, contract.EgressTarget(target))
	}
	if imgInfo.source == McpImageSourceLocalBuild {
		app.LocalBuild = &contract.LocalBuildSource{
			ImageDigest:         imgInfo.digest,
			SourceDigest:        p.LocalBuildSourceDigest,
			OutboundApprovalRef: p.OutboundApprovalRef,
		}
	}
	if err := app.Validate(); err != nil {
		return McpOwnApplicationDocument{}, fmt.Errorf("own application conversion refused: %w", err)
	}
	return McpOwnApplicationDocument{Application: app}, nil
}

// VerifyMcpContainerBundleActivation re-admits one activation against the
// plan wire bytes and the previewed private equipment, like the Gateway's
// admitHomelabMcpContainerBundleActivation.
func VerifyMcpContainerBundleActivation(requestRaw, planRaw []byte, privateEquipmentID, previewDigest string) (AdmittedMcpContainerBundle, error) {
	var admitted AdmittedMcpContainerBundle
	var request McpContainerBundleActivationRequestV1
	if err := contract.Decode(requestRaw, &request); err != nil {
		return admitted, err
	}
	if request.SchemaVersion != McpContainerBundleActivationSchema ||
		!mcpBundleIDPattern.MatchString(request.BundleID) ||
		!validMcpApplicationName(request.ApplicationName) ||
		!mcpSHA256Digest.MatchString(request.ContainerPlanDigest) ||
		!mcpSHA256Digest.MatchString(request.ImageDigest) ||
		!mcpRelayInstancePattern.MatchString(request.RelayInstanceID) ||
		!mcpBundleIDPattern.MatchString(request.PrivateEquipmentID) ||
		!mcpSHA256Digest.MatchString(request.PreviewDigest) {
		return admitted, errors.New("homelab_mcp_bundle_invalid_request")
	}
	plan, digest, err := ParseMcpContainerBundlePlanV1(planRaw)
	if err != nil {
		return admitted, fmt.Errorf("homelab_mcp_bundle_plan_invalid: %w", err)
	}
	switch {
	case request.ApplicationName != plan.ApplicationName:
		return admitted, errors.New("homelab_mcp_bundle_application_mismatch")
	case request.ImageDigest != plan.ImageDigest():
		return admitted, errors.New("homelab_mcp_bundle_image_digest_mismatch")
	case request.ContainerPlanDigest != digest:
		return admitted, errors.New("homelab_mcp_bundle_plan_digest_mismatch")
	case request.RelayInstanceID != plan.Relay.InstanceID:
		return admitted, errors.New("homelab_mcp_bundle_relay_mismatch")
	case request.PrivateEquipmentID != privateEquipmentID:
		return admitted, errors.New("homelab_mcp_bundle_private_equipment_mismatch")
	case request.PreviewDigest != previewDigest:
		return admitted, errors.New("homelab_mcp_bundle_preview_digest_mismatch")
	}
	return AdmittedMcpContainerBundle{
		Request:     request,
		Plan:        plan,
		PlanDigest:  digest,
		ImageDigest: plan.ImageDigest(),
		ImageSource: plan.ImageSource(),
	}, nil
}

// McpBundleTeardown is the deterministic teardown state machine of one bundle.
// Steps complete strictly in McpBundleTeardownSteps order; completing the step
// that already completed last is an idempotent retry, anything else is refused.
type McpBundleTeardown struct {
	Request   McpContainerBundleTeardownRequestV1 `json:"request"`
	Completed []McpBundleTeardownStep             `json:"completed"`
}

// StartMcpBundleTeardown admits one teardown request with the exact ordered
// steps (the Gateway's admitHomelabMcpContainerBundleTeardown).
func StartMcpBundleTeardown(raw []byte) (McpBundleTeardown, error) {
	var request McpContainerBundleTeardownRequestV1
	if err := contract.Decode(raw, &request); err != nil {
		return McpBundleTeardown{}, err
	}
	if request.SchemaVersion != McpContainerBundleTeardownSchema ||
		!mcpBundleIDPattern.MatchString(request.BundleID) ||
		!validMcpApplicationName(request.ApplicationName) ||
		!mcpRelayInstancePattern.MatchString(request.RelayInstanceID) ||
		!mcpAttachedConnector.MatchString(request.AttachedConnectorID) ||
		!mcpBundleIDPattern.MatchString(request.PrivateEquipmentID) ||
		request.DeleteData == nil {
		return McpBundleTeardown{}, errors.New("homelab_mcp_bundle_invalid_teardown")
	}
	if len(request.TeardownSteps) != len(McpBundleTeardownSteps) {
		return McpBundleTeardown{}, errors.New("homelab_mcp_bundle_invalid_teardown: teardownSteps must equal the four ordered steps")
	}
	for i, step := range McpBundleTeardownSteps {
		if request.TeardownSteps[i] != step {
			return McpBundleTeardown{}, errors.New("homelab_mcp_bundle_invalid_teardown: teardownSteps must equal the four ordered steps")
		}
	}
	return McpBundleTeardown{Request: request, Completed: []McpBundleTeardownStep{}}, nil
}

// Next returns the next step to run, or false once every step completed.
func (t McpBundleTeardown) Next() (McpBundleTeardownStep, bool) {
	if len(t.Completed) >= len(McpBundleTeardownSteps) {
		return "", false
	}
	return McpBundleTeardownSteps[len(t.Completed)], true
}

// Complete records one finished step.
func (t *McpBundleTeardown) Complete(step McpBundleTeardownStep) error {
	if n := len(t.Completed); n > 0 && t.Completed[n-1] == step {
		return nil
	}
	next, ok := t.Next()
	if !ok {
		return errors.New("bundle teardown already completed")
	}
	if step != next {
		return fmt.Errorf("bundle teardown step %s is out of order; next is %s", step, next)
	}
	t.Completed = append(t.Completed, step)
	return nil
}

// Done reports whether every teardown step completed.
func (t McpBundleTeardown) Done() bool { return len(t.Completed) == len(McpBundleTeardownSteps) }

// RemoveApplication names the own application the final step removes and
// whether its data goes with it. It is available only when that step is next.
func (t McpBundleTeardown) RemoveApplication() (name string, deleteData bool, err error) {
	if next, ok := t.Next(); !ok || next != TeardownRemoveOwnApplicationContainer {
		return "", false, errors.New("the own application container is removed only after the module, lease and relay are revoked")
	}
	return t.Request.ApplicationName, *t.Request.DeleteData, nil
}

func validMcpApplicationName(name string) bool {
	return len(name) >= 1 && len(name) <= 40 && mcpApplicationNameFormat.MatchString(name) &&
		!strings.HasPrefix(name, "kombify") && !strings.HasPrefix(name, "stackkit")
}

type parsedMcpImage struct {
	source    McpImageSource
	localName string
	digest    string
}

// parseMcpImage admits either a digest-pinned public registry image
// (`registry/repo@sha256:<64hex>`) or a rootless locally built node image
// (`local-build/<name>@sha256:<64hex>`, D-2026-12-25-10). Tags, IP-literal
// registries and private remote registry suffixes are refused.
func parseMcpImage(image string) (parsedMcpImage, error) {
	if image != strings.TrimSpace(image) || len(image) > 512 {
		return parsedMcpImage{}, errors.New("plan.image must be a digest-pinned registry image (registry/repo@sha256:...) or local-build/<name>@sha256:...")
	}
	if rest, ok := strings.CutPrefix(image, McpLocalBuildImagePrefix); ok {
		localName, digest, splitOK := strings.Cut(rest, "@")
		if !splitOK || strings.Contains(digest, "@") || !validMcpApplicationName(localName) || !mcpSHA256Digest.MatchString(digest) {
			return parsedMcpImage{}, errors.New("plan.image local-build reference must be local-build/<name>@sha256:<64 lowercase hex>")
		}
		return parsedMcpImage{source: McpImageSourceLocalBuild, localName: localName, digest: digest}, nil
	}
	_, digest, err := contract.SplitImage(image)
	if err != nil || digest == "" {
		return parsedMcpImage{}, errors.New("plan.image must be a digest-pinned registry image (registry/repo@sha256:...) or local-build/<name>@sha256:...")
	}
	return parsedMcpImage{source: McpImageSourceRegistry, digest: digest}, nil
}

// mcpImageDigest admits a digest-pinned public registry image or local-build
// image and returns its digest. Tags are refused: activation pins one exact image.
func mcpImageDigest(image string) (string, error) {
	info, err := parseMcpImage(image)
	if err != nil {
		return "", err
	}
	return info.digest, nil
}

func validOwnApplicationHostname(hostname, workloadRef string) bool {
	parts := strings.Split(hostname, ".")
	if len(parts) < 2 || len(hostname) > 253 || parts[0] != workloadRef {
		return false
	}
	for _, part := range parts {
		if len(part) > 63 || !mcpDNSLabelFormat.MatchString(part) {
			return false
		}
	}
	return true
}

func validMcpEndpoint(raw string, port int, mcpPath string) bool {
	if raw == "" || len(raw) > 2048 || raw != strings.TrimSpace(raw) {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(raw, "#") || parsed.Host == "" {
		return false
	}
	effective := 80
	if parsed.Scheme == "https" {
		effective = 443
	}
	if p := parsed.Port(); p != "" {
		n, convErr := strconv.Atoi(p)
		if convErr != nil {
			return false
		}
		effective = n
	}
	return effective == port && parsed.Path == mcpPath && parsed.RawPath == ""
}

// McpContainerPlanDigest is canonicalAuthorityDigestV2(McpContainerPlanDigestDomain, plan)
// over the exact plan wire bytes: "sha256:" + hex(SHA-256(domain + "\n" + canonical JSON + "\n")).
func McpContainerPlanDigest(raw []byte) (string, error) {
	canonical, err := canonicalAuthorityJSON(raw)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	sum.Write([]byte(McpContainerPlanDigestDomain + "\n"))
	sum.Write(canonical)
	sum.Write([]byte("\n"))
	return "sha256:" + hex.EncodeToString(sum.Sum(nil)), nil
}

// canonicalAuthorityJSON is the Go twin of canonicalAuthorityJsonV2 in
// @kombiverselabs/execution-contracts: object keys sorted by UTF-16 code
// units, strings escaped as JSON.stringify does, safe integers only.
func canonicalAuthorityJSON(raw []byte) ([]byte, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("canonical JSON requires valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, errors.New("canonical JSON input is malformed")
	}
	if decoder.More() {
		return nil, errors.New("canonical JSON input must contain one value")
	}
	var out bytes.Buffer
	if err := writeCanonical(&out, value); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func writeCanonical(out *bytes.Buffer, value any) error {
	switch v := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case string:
		return writeCanonicalString(out, v)
	case json.Number:
		n, err := canonicalSafeInteger(v)
		if err != nil {
			return err
		}
		out.WriteString(strconv.FormatInt(n, 10))
	case []any:
		out.WriteByte('[')
		for i, entry := range v {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeCanonical(out, entry); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool { return utf16Less(keys[i], keys[j]) })
		out.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeCanonicalString(out, key); err != nil {
				return err
			}
			out.WriteByte(':')
			if err := writeCanonical(out, v[key]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return errors.New("canonical JSON value is not JSON")
	}
	return nil
}

func canonicalSafeInteger(number json.Number) (int64, error) {
	if n, err := strconv.ParseInt(string(number), 10, 64); err == nil {
		if n > maxSafeInteger || n < -maxSafeInteger {
			return 0, errors.New("canonical JSON accepts safe integers only")
		}
		return n, nil
	}
	f, err := strconv.ParseFloat(string(number), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || f != math.Trunc(f) || math.Abs(f) > maxSafeInteger {
		return 0, errors.New("canonical JSON accepts safe integers only")
	}
	return int64(f), nil
}

// writeCanonicalString escapes exactly as ECMAScript JSON.stringify: quote,
// backslash and C0 controls only (short forms for \b \f \n \r \t, otherwise
// lowercase \u00xx). HTML characters and U+2028/U+2029 stay literal.
func writeCanonicalString(out *bytes.Buffer, value string) error {
	if strings.ContainsRune(value, utf8.RuneError) {
		return errors.New("canonical JSON strings must be well-formed Unicode")
	}
	const hexDigits = "0123456789abcdef"
	out.WriteByte('"')
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if c < 0x20 {
				out.WriteString(`\u00`)
				out.WriteByte(hexDigits[c>>4])
				out.WriteByte(hexDigits[c&0x0f])
			} else {
				out.WriteByte(c)
			}
		}
	}
	out.WriteByte('"')
	return nil
}

func utf16Less(a, b string) bool {
	left, right := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(left) && i < len(right); i++ {
		if left[i] != right[i] {
			return left[i] < right[i]
		}
	}
	return len(left) < len(right)
}
