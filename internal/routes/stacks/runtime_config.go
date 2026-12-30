//nolint:goconst
package stacks

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

type managedRuntimeFeatureChecker interface {
	IsEnabled(ctx context.Context, featureKey string, userID string) (bool, error)
}

func runtimeConfigFromRequest(req normalizedCreateStackRequest) map[string]interface{} {
	if req.UserConfig != nil {
		config := cloneMapForMutation(req.UserConfig)
		applyCanonicalProviderID(config, req.ProviderID)
		return config
	}
	if strings.TrimSpace(req.UserConfigRaw) == "" {
		return nil
	}
	if parsed, ok := parseRawUserConfigMap(req.UserConfigRaw); ok {
		applyCanonicalProviderID(parsed, req.ProviderID)
		return parsed
	}
	return nil
}

func runtimePolicyConfigFromRequest(req normalizedCreateStackRequest) map[string]interface{} {
	config := cloneMapForMutation(runtimeConfigFromRequest(req))
	if config == nil {
		config = map[string]interface{}{}
	}
	if len(req.Options) > 0 {
		options := cloneMapForMutation(req.Options)
		config["options"] = options
		for key, value := range options {
			if _, exists := config[key]; !exists {
				config[key] = value
			}
		}
	}
	applyCanonicalProviderID(config, req.ProviderID)
	return config
}

func validateDeploymentLane(req normalizedCreateStackRequest, mode config.DeploymentMode) string {
	policyConfig := runtimePolicyConfigFromRequest(req)
	fields := runtimeFieldsFromConfig(policyConfig)
	if mode.IsSaaS() || (mode.IsSelfHosted() && monthlyruntime.LocalManagedRuntimeE2EAllowed()) {
		return ""
	}
	if hasManagedRuntimeFields(policyConfig, fields) {
		return "Managed monthly runtime can only be created from kombify Cloud mode"
	}
	return ""
}

func evaluateManagedRuntimeEntitlement(ctx context.Context, req normalizedCreateStackRequest, userID string, checker managedRuntimeFeatureChecker, mode config.DeploymentMode) monthlyruntime.ManagedRuntimeEntitlementDecision {
	policyConfig := runtimePolicyConfigFromRequest(req)
	fields := runtimeFieldsFromConfig(policyConfig)
	if !hasManagedRuntimeFields(policyConfig, fields) {
		return monthlyruntime.ManagedRuntimeEntitlementDecision{}
	}
	providerID := fieldString(fields, providercatalog.ProviderIDField)
	offeringID := fieldString(fields, "runtime_offering_id")
	if offeringID == "" {
		offeringID = string(monthlyruntime.DefaultOfferingID())
	}
	lane := monthlyruntime.DeploymentLaneFromMode(mode)
	return monthlyruntime.EvaluateManagedRuntimeCreateEntitlement(ctx, checker, userID, lane, providerID, offeringID)
}

func hasManagedRuntimeFields(policyConfig map[string]interface{}, fields map[string]any) bool {
	if hasManagedRuntimeCreatePolicy(policyConfig) {
		return true
	}
	for _, key := range []string{
		"runtime_offering_id",
		providercatalog.ProviderIDField,
		"lease_id",
		"simulate_node_lifecycle",
	} {
		if fieldString(fields, key) != "" {
			return true
		}
	}
	switch strings.ToLower(fieldString(fields, "server_provisioning_mode")) {
	case runtimeModeKombifyCloud:
		return true
	}
	switch strings.ToLower(fieldString(fields, "server_mode")) {
	case runtimeModeMonthlyRuntime, runtimeModeManagedCloud:
		return true
	}
	if strings.EqualFold(fieldString(fields, "runtime_lane"), runtimeModeMonthlyRuntime) {
		return true
	}
	return strings.EqualFold(fieldString(fields, "billing_mode"), "subscription")
}

func fieldString(fields map[string]any, key string) string {
	value, ok := fields[key]
	if !ok || value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func normalizeRuntimeStackKitRef(value, defaultKit string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return ""
	case "basement", "basementkit", "basement-kit":
		return "basement-kit"
	case "cloud", "cloudkit", "kombify-cloud-kit", "cloud-kit":
		return "cloud-kit"
	default:
		return value
	}
}

func isManagedLeaseProvider(provider string) bool {
	return providercatalog.IsCanonicalProviderID(provider)
}

// runtimeSelection is the server placement read from a stack config, before and
// after defaulting.
type runtimeSelection struct {
	serverMode             string
	runtimeLane            string
	providerID             string
	stackKitRef            string
	serverProvisioningMode string
	serverConnectionMode   string
	providerRegion         string
	ionosDatacenter        string
}

//nolint:goconst // Runtime projection accepts several legacy and StackKit wire keys.
func runtimeFieldsFromConfig(config map[string]interface{}) map[string]any {
	selection := readRuntimeSelection(config)
	selection.applyServerDefaults()
	selection.alignIONOSDatacenter()
	selection.applyStackKitDefault()

	fields := map[string]any{}
	setSelectedRuntimeFields(fields, selection)
	setConfiguredRuntimeFields(fields, config)
	setServerAccessFlags(fields, config, selection.serverProvisioningMode)
	return fields
}

func readRuntimeSelection(config map[string]interface{}) runtimeSelection {
	return runtimeSelection{
		serverMode:  runtimeStringFromConfig(config, "server_mode"),
		runtimeLane: runtimeStringFromConfig(config, "runtime_lane"),
		providerID:  runtimeStringFromConfig(config, providercatalog.ProviderIDField),
		stackKitRef: firstNonEmpty(
			runtimeStringFromConfig(config, "stackkit_foundation"),
			runtimeStringFromConfig(config, "stackkit_catalog_ref"),
			runtimeStringFromConfig(config, "stackkit"),
			runtimeStringFromConfig(config, "kit"),
		),
		serverProvisioningMode: runtimeStringFromConfig(config, "server_provisioning_mode"),
		serverConnectionMode:   runtimeStringFromConfig(config, "server_connection_mode"),
		providerRegion:         runtimeStringFromConfig(config, "provider_region"),
		ionosDatacenter:        runtimeStringFromConfig(config, "ionos_datacenter"),
	}
}

// applyServerDefaults fills server mode, lane, provisioning and connection mode.
// The order matters: later defaults read the earlier ones.
func (s *runtimeSelection) applyServerDefaults() {
	if s.serverMode == "" && s.providerID != "" {
		s.serverMode = runtimeModeMonthlyRuntime
	}
	s.applyUserOwnedDefaults()
	if s.runtimeLane == "" && s.serverMode == runtimeModeMonthlyRuntime {
		s.runtimeLane = runtimeModeMonthlyRuntime
	}
	if s.serverProvisioningMode == "" && s.serverMode == runtimeModeMonthlyRuntime {
		s.serverProvisioningMode = runtimeModeKombifyCloud
	}
	if s.serverConnectionMode == "" && s.serverProvisioningMode == runtimeModeKombifyCloud {
		s.serverConnectionMode = "managed-subscription"
	}
}

// applyUserOwnedDefaults covers the provisioning modes for a server the user owns.
func (s *runtimeSelection) applyUserOwnedDefaults() {
	connectionMode := ""
	switch strings.ToLower(strings.TrimSpace(s.serverProvisioningMode)) {
	case "hypervisor":
		connectionMode = "substrate-guard"
	case runtimeProvisioningConnectRemote:
		connectionMode = "remote-ssh"
	case runtimeProvisioningInstall:
		connectionMode = "agent-oneliner"
	default:
		return
	}
	if s.serverMode == "" {
		s.serverMode = runtimeModeUserOwned
	}
	if s.serverConnectionMode == "" {
		s.serverConnectionMode = connectionMode
	}
}

func (s *runtimeSelection) alignIONOSDatacenter() {
	if s.providerID != providercatalog.ProviderIONOS {
		return
	}
	ordered := firstNonEmpty(s.ionosDatacenter, s.providerRegion)
	if _, err := monthlyruntime.CanonicalOrderRegion(s.providerID, ordered); err != nil {
		// Kept as ordered, so that the admission refuses it instead of the
		// server being built somewhere else.
		s.ionosDatacenter, s.providerRegion = ordered, ordered
		return
	}
	s.ionosDatacenter = monthlyruntime.NormalizeIONOSDatacenter(ordered)
	s.providerRegion = s.ionosDatacenter
}

// applyStackKitDefault normalizes the requested kit, or picks the kit that fits
// the placement.
func (s *runtimeSelection) applyStackKitDefault() {
	defaultStackKit := "basement-kit"
	if s.serverProvisioningMode == runtimeModeKombifyCloud || s.serverMode == runtimeModeMonthlyRuntime || isManagedLeaseProvider(s.providerID) {
		defaultStackKit = "cloud-kit"
	}
	s.stackKitRef = normalizeRuntimeStackKitRef(s.stackKitRef, defaultStackKit)
	if s.stackKitRef == "" {
		s.stackKitRef = defaultStackKit
	}
}

func setRuntimeString(fields map[string]any, field, value string) {
	value = strings.TrimSpace(value)
	if value != "" {
		fields[field] = value
	}
}

func setSelectedRuntimeFields(fields map[string]any, selection runtimeSelection) {
	setRuntimeString(fields, "server_mode", selection.serverMode)
	setRuntimeString(fields, "runtime_lane", selection.runtimeLane)
	setRuntimeString(fields, providercatalog.ProviderIDField, selection.providerID)
	setRuntimeString(fields, "provider_region", selection.providerRegion)
	setRuntimeString(fields, "ionos_datacenter", selection.ionosDatacenter)
	setRuntimeString(fields, "stackkit_catalog_ref", selection.stackKitRef)
	setRuntimeString(fields, "server_provisioning_mode", selection.serverProvisioningMode)
	setRuntimeString(fields, "server_connection_mode", selection.serverConnectionMode)
}

// setConfiguredRuntimeFields copies the values that take no defaulting.
func setConfiguredRuntimeFields(fields map[string]any, config map[string]interface{}) {
	for _, key := range []string{
		"runtime_phase",
		"runtime_offering_id",
		"lease_id",
		"simulate_node_lifecycle",
		"desired_state",
		"billing_mode",
		"billing_cadence",
		"verification_status",
		"server_remote_auth_method",
	} {
		setRuntimeString(fields, key, runtimeStringFromConfig(config, key))
	}
	setRuntimeString(fields, "server_remote_credential_ref", firstNonEmpty(
		runtimeStringFromConfig(config, "server_remote_credential_ref"),
		runtimeStringFromConfig(config, "server_remote_ssh_key_label"),
	))
}

func setServerAccessFlags(fields map[string]any, config map[string]interface{}, provisioningMode string) {
	setServerPresenceFlag(fields, config, "server_remote_host_present", "server_remote_host")
	setServerPresenceFlag(fields, config, "server_remote_user_present", "server_remote_user")
	if value, present := runtimeBoolFromConfig(config, "server_remote_use_sudo"); present {
		fields["server_remote_use_sudo"] = value
	}
	if value, present := runtimeBoolFromConfig(config, "server_install_command_required"); present {
		fields["server_install_command_required"] = value
	} else if provisioningMode == runtimeProvisioningInstall {
		fields["server_install_command_required"] = true
	}
}

// setServerPresenceFlag prefers an explicit flag and otherwise records that the
// value itself was supplied.
func setServerPresenceFlag(fields map[string]any, config map[string]interface{}, flagKey, valueKey string) {
	if value, present := runtimeBoolFromConfig(config, flagKey); present {
		fields[flagKey] = value
	} else if strings.TrimSpace(runtimeStringFromConfig(config, valueKey)) != "" {
		fields[flagKey] = true
	}
}

func runtimeStringFromConfig(config map[string]interface{}, key string) string {
	return firstNonEmpty(
		provisioningValueFromMap(config, key),
		provisioningValueFromNestedMap(config, "metadata", key),
		provisioningValueFromNestedMap(config, "options", key),
	)
}

func runtimeBoolFromConfig(config map[string]interface{}, key string) (bool, bool) {
	for _, value := range []interface{}{
		config[key],
		nestedValueFromMap(config, "metadata", key),
		nestedValueFromMap(config, "options", key),
	} {
		switch v := value.(type) {
		case bool:
			return v, true
		case string:
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "1", "true", "yes", "on":
				return true, true
			case "0", "false", "no", "off":
				return false, true
			}
		}
	}
	return false, false
}

func nestedValueFromMap(spec map[string]interface{}, parentKey, key string) interface{} {
	nested, ok := mapFromAny(spec[parentKey])
	if !ok {
		return nil
	}
	return nested[key]
}

func provisioningValueFromNestedMap(spec map[string]interface{}, parentKey, key string) string {
	nested, ok := mapFromAny(spec[parentKey])
	if !ok {
		return ""
	}
	return provisioningValueFromMap(nested, key)
}

func provisioningValueFromMap(spec map[string]interface{}, key string) string {
	if spec == nil {
		return ""
	}
	return stringFromAny(spec[key])
}

func mapFromAny(value interface{}) (map[string]interface{}, bool) {
	switch v := value.(type) {
	case map[string]interface{}:
		return v, true
	case map[string]string:
		out := make(map[string]interface{}, len(v))
		for key, item := range v {
			out[key] = item
		}
		return out, true
	case json.RawMessage:
		var out map[string]interface{}
		if err := json.Unmarshal(v, &out); err == nil {
			return out, true
		}
		return nil, false
	case []byte:
		var out map[string]interface{}
		if err := json.Unmarshal(v, &out); err == nil {
			return out, true
		}
		return nil, false
	default:
		return nil, false
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

//nolint:goconst // Provider and metadata names are external wizard/StackKit wire values.
func hasManagedRuntimeCreatePolicy(spec map[string]interface{}) bool {
	if spec == nil {
		return false
	}
	if strings.EqualFold(stringFromAny(spec["provider"]), "cloud") {
		return true
	}
	if metadata, ok := spec["metadata"].(map[string]interface{}); ok {
		if isManagedRuntimeMetadata(metadata) {
			return true
		}
	}
	if metadata, ok := spec["metadata"].(map[string]string); ok {
		asAny := make(map[string]interface{}, len(metadata))
		for key, value := range metadata {
			asAny[key] = value
		}
		if isManagedRuntimeMetadata(asAny) {
			return true
		}
	}
	for _, node := range sliceFromAny(spec["nodes"]) {
		nodeMap, ok := node.(map[string]interface{})
		if !ok {
			continue
		}
		provider := stringFromAny(nodeMap["provider"])
		if provider == "cloud" || provider == runtimeModeManagedCloud ||
			providercatalog.IsCanonicalProviderID(stringFromAny(nodeMap[providercatalog.ProviderIDField])) {
			return true
		}
	}
	return false
}

//nolint:goconst // Metadata names are external wizard/StackKit wire values.
func isManagedRuntimeMetadata(metadata map[string]interface{}) bool {
	switch strings.ToLower(strings.TrimSpace(stringFromAny(metadata["server_provisioning_mode"]))) {
	case runtimeModeKombifyCloud:
		return true
	}
	switch strings.ToLower(strings.TrimSpace(stringFromAny(metadata["server_mode"]))) {
	case runtimeModeMonthlyRuntime, runtimeModeManagedCloud:
		return true
	}
	if strings.EqualFold(stringFromAny(metadata["runtime_lane"]), runtimeModeMonthlyRuntime) {
		return true
	}
	return providercatalog.IsCanonicalProviderID(stringFromAny(metadata[providercatalog.ProviderIDField]))
}

func stringFromAny(value interface{}) string {
	switch v := value.(type) {
	case string:
		return v
	default:
		return ""
	}
}

func sliceFromAny(value interface{}) []interface{} {
	switch v := value.(type) {
	case []interface{}:
		return v
	case []map[string]interface{}:
		out := make([]interface{}, 0, len(v))
		for _, item := range v {
			out = append(out, item)
		}
		return out
	default:
		return nil
	}
}
