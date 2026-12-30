// Package core provides the central domain model for kombify-Homelab.
//
// This package is the single source of truth for all spec types and interfaces
// used across the two architectural pillars:
//
//   - Pillar 1 (Unifier Engine): IntentSpec, RequirementsSpec, UnifiedSpec, ServicePlacement
//   - Pillar 2 (Runtime Intelligence Layer): Worker types, agent capabilities, health states
//
// CONTRACT: See CONTRACT.md in this directory for authoritative constraints.
// ARCHITECTURE: See docs/architecture/ARCHITECTURE_V2.md
package core

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// Unifier is the main interface for spec-driven infrastructure provisioning.
// It validates user specs against CUE schemas, resolves dependencies,
// and generates OpenTofu configurations.
//
// Architecture: Pillar 1 — Unifier Engine (6-Phase Pipeline)
//
//	Phase 1: IntentSpec parsing and pre-validation
//	Phase 2: IntentSpec → RequirementsSpec (StackKit, Add-Ons, workers)
//	Phase 3+4: Worker Registry + System-Info (agents report capabilities)
//	Phase 5: RequirementsSpec + Workers → UnifiedSpec (placement engine)
//	Phase 6: UnifiedSpec → IaC generation (tfvars + HCL)
//
// See: docs/architecture/ARCHITECTURE_V2.md Section 3
// See: pkg/unifier/CONTRACT.md
type Unifier interface {
	// Analyze examines an IntentSpec and produces RequirementsSpec.
	// This is Phase 1: determine StackKit, required workers, credentials, pre-checks.
	// Returns RequirementsSpec even with incomplete input (robustness principle).
	Analyze(spec *KombinationSpec) (*RequirementsSpec, error)

	// Validate checks a spec against CUE schemas and policies.
	// Returns validation errors without executing any infrastructure changes.
	Validate(spec *KombinationSpec) (*ValidationResult, error)

	// Unify merges user spec with system policies and resolves all computed values.
	// Returns a fully resolved configuration ready for OpenTofu generation.
	// This is Phase 2: requires workers to be registered for service placement.
	Unify(spec *KombinationSpec, workers []Worker) (*UnifiedSpec, error)

	// Provision creates or updates infrastructure based on a unified spec.
	Provision(unified *UnifiedSpec) error

	// Destroy tears down infrastructure for a stack.
	Destroy(stackID string) error

	// Status returns the current status of a stack.
	Status(stackID string) (*StackStatus, error)
}

// ValidationResult contains the outcome of spec validation.
type ValidationResult struct {
	Valid  bool              `json:"valid"`
	Errors []ValidationError `json:"errors,omitempty"`
}

// ValidationError represents a single validation error.
type ValidationError struct {
	Path    string `json:"path"`    // JSON path to the invalid field (e.g., "nodes[0].provider")
	Code    string `json:"code"`    // Error code (e.g., "required", "invalid_value")
	Message string `json:"message"` // Human-readable error message
}

// InputSpec represents raw/partial user input.
//
// Architecture note:
//   - InputSpec is intentionally permissive (all optional) to support the Easy-Path
//     and to allow agent-driven node discovery/registration later.
//   - The Unifier pipeline normalizes InputSpec into a KombinationSpec and only then
//     produces a UnifiedSpec.
type InputSpec struct {
	Name            *string           `json:"name,omitempty" yaml:"name,omitempty"`
	Version         *string           `json:"version,omitempty" yaml:"version,omitempty"`
	Kit             *string           `json:"kit,omitempty" yaml:"kit,omitempty"`
	StackKit        *string           `json:"stackkit,omitempty" yaml:"stackkit,omitempty"`
	Mode            *string           `json:"mode,omitempty" yaml:"mode,omitempty"`
	Runtime         *string           `json:"runtime,omitempty" yaml:"runtime,omitempty"`
	Context         *string           `json:"context,omitempty" yaml:"context,omitempty"`
	Domain          *string           `json:"domain,omitempty" yaml:"domain,omitempty"`
	SubdomainPrefix *string           `json:"subdomainPrefix,omitempty" yaml:"subdomainPrefix,omitempty"`
	Email           *string           `json:"email,omitempty" yaml:"email,omitempty"`
	AdminEmail      *string           `json:"adminEmail,omitempty" yaml:"adminEmail,omitempty"`
	Compute         *InputComputeSpec `json:"compute,omitempty" yaml:"compute,omitempty"`
	PAAS            *string           `json:"paas,omitempty" yaml:"paas,omitempty"`
	Nodes           []InputNodeSpec   `json:"nodes,omitempty" yaml:"nodes,omitempty"`
	Services        InputServiceSpecs `json:"services,omitempty" yaml:"services,omitempty"`
	Network         *InputNetworkSpec `json:"network,omitempty" yaml:"network,omitempty"`
	SSH             *InputSSHConfig   `json:"ssh,omitempty" yaml:"ssh,omitempty"`
	VPN             *InputVPNSpec     `json:"vpn,omitempty" yaml:"vpn,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty" yaml:"metadata,omitempty"`
}

// InputComputeSpec is the raw/partial StackKits compute section.
type InputComputeSpec struct {
	Tier *string `json:"tier,omitempty" yaml:"tier,omitempty"`
}

// InputNodeSpec is the raw/partial form of NodeSpec.
type InputNodeSpec struct {
	Name     *string           `json:"name,omitempty" yaml:"name,omitempty"`
	Type     *string           `json:"type,omitempty" yaml:"type,omitempty"`
	Role     *string           `json:"role,omitempty" yaml:"role,omitempty"`
	Provider *string           `json:"provider,omitempty" yaml:"provider,omitempty"`
	IP       *string           `json:"ip,omitempty" yaml:"ip,omitempty"`
	Host     *string           `json:"host,omitempty" yaml:"host,omitempty"`
	Services []string          `json:"services,omitempty" yaml:"services,omitempty"`
	SSH      *InputSSHConfig   `json:"ssh,omitempty" yaml:"ssh,omitempty"`
	Tags     map[string]string `json:"tags,omitempty" yaml:"tags,omitempty"`
}

// InputSSHConfig is the raw/partial form of SSHConfig.
type InputSSHConfig struct {
	Host *string `json:"host,omitempty" yaml:"host,omitempty"`
	Port *int    `json:"port,omitempty" yaml:"port,omitempty"`
	User *string `json:"user,omitempty" yaml:"user,omitempty"`
}

// InputServiceSpec is the raw/partial form of ServiceSpec.
type InputServiceSpec struct {
	Name  *string  `json:"name,omitempty" yaml:"name,omitempty"`
	Type  *string  `json:"type,omitempty" yaml:"type,omitempty"`
	Node  *string  `json:"node,omitempty" yaml:"node,omitempty"`
	Needs []string `json:"needs,omitempty" yaml:"needs,omitempty"`
}

// InputServiceSpecs accepts both Homelab's legacy service array and the
// StackKits stack-spec service map:
//
//	services:
//	  immich:
//	    enabled: true
type InputServiceSpecs []InputServiceSpec

//nolint:gocyclo // YAML compatibility supports legacy map/list service shapes in one decoder.
func (s *InputServiceSpecs) UnmarshalYAML(value *yaml.Node) error {
	if value == nil {
		return nil
	}
	switch value.Kind {
	case yaml.SequenceNode:
		var items []InputServiceSpec
		if err := value.Decode(&items); err != nil {
			return err
		}
		*s = items
		return nil
	case yaml.MappingNode:
		items := make([]InputServiceSpec, 0, len(value.Content)/2)
		for i := 0; i+1 < len(value.Content); i += 2 {
			name := strings.TrimSpace(value.Content[i].Value)
			if name == "" {
				continue
			}
			if value.Content[i+1].Kind == yaml.ScalarNode {
				var enabled bool
				if err := value.Content[i+1].Decode(&enabled); err == nil {
					if enabled {
						items = append(items, InputServiceSpec{Name: &name})
					}
					continue
				}
			}
			var raw struct {
				Enabled *bool    `yaml:"enabled,omitempty"`
				Type    *string  `yaml:"type,omitempty"`
				Kind    *string  `yaml:"kind,omitempty"`
				Node    *string  `yaml:"node,omitempty"`
				Needs   []string `yaml:"needs,omitempty"`
			}
			if err := value.Content[i+1].Decode(&raw); err != nil {
				return err
			}
			if raw.Enabled != nil && !*raw.Enabled {
				continue
			}
			spec := InputServiceSpec{Name: &name, Needs: raw.Needs}
			if raw.Type != nil && strings.TrimSpace(*raw.Type) != "" {
				spec.Type = raw.Type
			} else if raw.Kind != nil && strings.TrimSpace(*raw.Kind) != "" {
				spec.Type = raw.Kind
			}
			if raw.Node != nil && strings.TrimSpace(*raw.Node) != "" {
				spec.Node = raw.Node
			}
			items = append(items, spec)
		}
		*s = items
		return nil
	default:
		var items []InputServiceSpec
		if err := value.Decode(&items); err != nil {
			return err
		}
		*s = items
		return nil
	}
}

// InputNetworkSpec is the raw/partial form of NetworkSpec.
type InputNetworkSpec struct {
	VPN    *string `json:"vpn,omitempty" yaml:"vpn,omitempty"`
	Domain *string `json:"domain,omitempty" yaml:"domain,omitempty"`
	Mode   *string `json:"mode,omitempty" yaml:"mode,omitempty"`
	Subnet *string `json:"subnet,omitempty" yaml:"subnet,omitempty"`
}

// InputVPNSpec is the raw/partial StackKits VPN section.
type InputVPNSpec struct {
	Enabled *bool   `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Type    *string `json:"type,omitempty" yaml:"type,omitempty"`
}
