package jobs

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// provisionValidateSpec extracts the spec from the job payload and parses it
// into a KombinationSpec, handling the StackKits, full-spec, and wizard formats.
func provisionValidateSpec(job *Job, q *Queue) (any, *core.KombinationSpec, error) {
	// ============================================================
	// STEP 1: VALIDATE - Extract and validate spec (PreValidation)
	// ============================================================
	job.setStep(StepValidate)
	q.UpdateProgress(job.ID, 5, "Pre-validating configuration...")

	specData, ok := job.Payload["spec"]
	if !ok {
		return nil, nil, wrapProvisionError(StepValidate, "missing 'spec' in job payload",
			"The stack creation request did not include a configuration. Please try again from the wizard.")
	}

	// Convert spec from UI format to KombinationSpec
	specJSON, err := json.Marshal(specData)
	if err != nil {
		return nil, nil, wrapProvisionCause(StepValidate, fmt.Errorf("failed to marshal spec: %w", err),
			"The configuration format is invalid. This is likely a bug in the UI.")
	}

	// Load spec - handle both full KombinationSpec and UI wizard format.
	dataMap, ok := specData.(map[string]interface{})
	if !ok {
		return nil, nil, wrapProvisionError(StepValidate, "spec must be a JSON object",
			"The stack creation request did not include a valid configuration object.")
	}

	var spec *core.KombinationSpec
	if projected := mapFromInterface(dataMap[payloadKeyStackSpecV2]); len(projected) > 0 {
		if canonErr := specv2.RequireCanonicalV2(projected); canonErr != nil {
			return nil, nil, wrapProvisionCause(StepValidate, canonErr,
				"The configuration is not an Architecture v2 StackSpec. Found a new kit instead of sending a v1 or mixed document to StackKits.")
		}
		parsed, parseErr := convertUIConfigToSpec(provisionSpecFromCanonicalV2(dataMap, projected))
		if parseErr != nil {
			return nil, nil, wrapProvisionCause(StepValidate, fmt.Errorf("failed to parse Architecture v2 StackSpec: %w", parseErr),
				"Could not parse the Architecture v2 stack-spec. Please check your wizard selections and try again.")
		}
		spec = parsed
	} else if dataMap["stackkit"] != nil {
		if mixed := specv2.MixedVersionFields(dataMap); len(mixed) > 0 {
			return nil, nil, wrapProvisionError(StepValidate, fmt.Sprintf("v1 StackSpec cannot carry Architecture v2 fields %s", strings.Join(mixed, ", ")),
				"The configuration mixed Architecture v2 fields onto a v1 stack-spec. Found a new Architecture v2 kit instead of sending the mixed document to StackKits.")
		}
		parsed, parseErr := convertUIConfigToSpec(specData)
		if parseErr != nil {
			return nil, nil, wrapProvisionCause(StepValidate, fmt.Errorf("failed to parse StackKits spec: %w", parseErr),
				"Could not parse the StackKits stack-spec. Please check your wizard selections and try again.")
		}
		spec = parsed
	} else if _, hasNodes := dataMap["nodes"]; hasNodes || dataMap["kit"] != nil {
		// Full spec format
		var parsed core.KombinationSpec
		if err := json.Unmarshal(specJSON, &parsed); err != nil {
			return nil, nil, wrapProvisionCause(StepValidate, fmt.Errorf("failed to parse spec JSON: %w", err),
				"The configuration format is invalid. This is likely a bug in the UI.")
		}
		spec = &parsed
	} else {
		// Wizard UI format -> map to spec with defaults
		parsed, parseErr := convertUIConfigToSpec(specData)
		if parseErr != nil {
			return nil, nil, wrapProvisionCause(StepValidate, fmt.Errorf("failed to parse spec: %w", parseErr),
				"Could not parse the configuration. Please check your wizard selections and try again.")
		}
		spec = parsed
	}

	q.UpdateProgress(job.ID, 8, "Pre-validation passed")
	return specData, spec, nil
}

// provisionResolveStackKit creates review metadata for the proposed StackSpec.
// It deliberately does not validate or resolve the StackKits-owned contract.
func provisionResolveStackKit(_ *ProvisionConfig, job *Job, q *Queue, spec *core.KombinationSpec) (*core.RequirementsSpec, error) {
	// ============================================================
	// STEP 2: SAVE_CONFIG - Saving configuration
	// ============================================================
	job.setStep(StepSaveConfig)
	q.UpdateProgress(job.ID, 10, "Saving configuration...")

	q.UpdateProgress(job.ID, 12, "Preparing reviewable StackSpec proposal...")

	// ============================================================
	// STEP 3: FIND_STACKKIT - Review proposed StackKit
	// ============================================================
	job.setStep(StepFindStackKit)
	q.UpdateProgress(job.ID, 18, "Preparing StackKit choice for operator review...")

	requirementsSpec, err := buildReviewableRequirements(spec)
	if err != nil {
		return nil, wrapProvisionCause(
			StepFindStackKit,
			fmt.Errorf("failed to prepare StackSpec proposal: %w", err),
			"Could not prepare the configuration proposal for review.",
		)
	}
	q.UpdateProgress(job.ID, 25, "StackSpec proposal ready for review")
	return requirementsSpec, nil
}

// provisionArtifacts holds the persisted-spec paths and hashes produced during
// the provision STEP 4 persistence phase.
type provisionArtifacts struct {
	intentPath    string
	intentHash    string
	stackSpecPath string
	stackSpecHash string
	reqPath       string
}

// provisionPersistArtifacts persists the byte-exact intent, the optional
// StackKits handoff spec, and the derived requirements-spec.yaml.
func provisionPersistArtifacts(cfg *ProvisionConfig, job *Job, q *Queue, spec *core.KombinationSpec, specData any, requirementsSpec *core.RequirementsSpec) (*provisionArtifacts, error) {
	// ============================================================
	// STEP 4: Persist Intent + Requirements (system-owned outputs)
	// ============================================================
	job.setStep(StepCreateSpec)
	q.UpdateProgress(job.ID, 60, "Persisting intent + requirements...")

	persister, err := newSpecPersister(cfg, job)
	if err != nil {
		return nil, wrapProvisionCause(StepCreateSpec, fmt.Errorf("failed to init persister: %w", err),
			"Could not initialize spec persistence.")
	}

	stackSpecBytes, stackSpecBytesErr := stackKitSpecBytesForPayload(specData)
	if stackSpecBytesErr != nil {
		return nil, wrapProvisionCause(StepCreateSpec, fmt.Errorf("failed to serialize StackKits spec: %w", stackSpecBytesErr),
			"Could not serialize the StackKits stack-spec for the rollout handoff.")
	}

	// Persist byte-exact intent.
	var intentBytes []byte
	if raw, ok := job.Payload["intent_raw"].(string); ok && strings.TrimSpace(raw) != "" {
		intentBytes = []byte(raw)
	} else {
		loader := unifier.NewLoader()
		yamlBytes, yErr := loader.ToYAML(spec)
		if yErr != nil {
			return nil, wrapProvisionCause(StepCreateSpec, fmt.Errorf("failed to serialize intent: %w", yErr),
				"Could not serialize your configuration for persistence.")
		}
		intentBytes = yamlBytes
	}

	intentPath, intentHash, err := persister.SaveIntentBytes(intentBytes)
	if err != nil {
		return nil, wrapProvisionCause(StepCreateSpec, fmt.Errorf("failed to persist intent: %w", err),
			"Could not persist your configuration.")
	}

	stackSpecPath := ""
	stackSpecHash := ""
	if len(stackSpecBytes) > 0 {
		stackSpecPath, stackSpecHash, err = persister.SaveStackSpecBytes(stackSpecBytes)
		if err != nil {
			return nil, wrapProvisionCause(StepCreateSpec, fmt.Errorf("failed to persist StackKits spec: %w", err),
				"Could not persist the StackKits stack-spec handoff.")
		}
	}

	// Wizard-run projections (payload stack_spec_v2) persist beside the v1
	// handoff; artifact generation executes them instead of a template-derived
	// canonical document.
	if _, projErr := persistProjectedStackSpec(persister, specData); projErr != nil {
		return nil, wrapProvisionCause(StepCreateSpec, fmt.Errorf("failed to persist projected StackSpec: %w", projErr),
			"Could not persist the projected Architecture v2 spec.")
	}

	// Persist requirements-spec.yaml
	var reqPath string
	if reused := reusableRequirementsPath(job, persister, intentHash); reused != "" && requirementsSpec != nil {
		// A wait replay derives the same requirements from the same intent;
		// rewriting them would only churn their generated timestamp.
		reqPath = reused
	} else if requirementsSpec != nil {
		p, saveErr := persister.SaveRequirementsSpec(requirementsSpec, intentPath)
		if saveErr != nil {
			return nil, wrapProvisionCause(StepCreateSpec, fmt.Errorf("failed to persist requirements: %w", saveErr),
				"Could not persist derived requirements.")
		}
		reqPath = p
	}

	return &provisionArtifacts{
		intentPath:    intentPath,
		intentHash:    intentHash,
		stackSpecPath: stackSpecPath,
		stackSpecHash: stackSpecHash,
		reqPath:       reqPath,
	}, nil
}

// reusableRequirementsPath returns the requirements file this job already
// persisted for the exact same intent, when it still exists on this host.
func reusableRequirementsPath(job *Job, persister *unifier.SpecPersister, intentHash string) string {
	previous := job.Snapshot().Result
	path := stringFromMap(previous, "requirements_path")
	if path == "" || intentHash == "" || stringFromMap(previous, "intent_sha256") != intentHash ||
		!persister.RequirementsSpecExists() {
		return ""
	}
	current, err := filepath.Abs(persister.GetRequirementsSpecPath())
	if err != nil || filepath.Clean(path) != current {
		return ""
	}
	return path
}
