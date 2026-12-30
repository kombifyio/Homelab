package jobs

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/secrets"
)

func resultString(result map[string]interface{}, key string) string {
	if result == nil {
		return ""
	}
	switch value := result[key].(type) {
	case string:
		return strings.TrimSpace(value)
	case fmt.Stringer:
		return strings.TrimSpace(value.String())
	default:
		return ""
	}
}

//nolint:goconst // StackKit output keys are external response wire fields.
func mergeStackKitOutputs(dst map[string]interface{}, result map[string]interface{}) {
	if dst == nil || result == nil {
		return
	}
	if nested, ok := result[metadataKeyStackKitOutputs].(map[string]interface{}); ok {
		for key, value := range nested {
			if key != "apply" && key != "observation" && key != "observations" {
				dst[key] = value
			}
		}
	}
	if commandResult, ok := result["command_result"].(map[string]interface{}); ok {
		mergeStackKitOutputs(dst, commandResult)
	}
	if data, ok := result["data"].(map[string]interface{}); ok {
		mergeStackKitOutputs(dst, data)
	}
	for _, key := range []string{"identity", "login_gateway", "recovery", "services", "metadata"} {
		if value, ok := result[key]; ok {
			dst[key] = value
		}
	}
	if observation := sanitizedRuntimeObservation(result); len(observation) > 0 {
		dst["observation"] = observation
	}
	if observations := sanitizedRuntimeObservations(result); len(observations) > 0 {
		dst["observations"] = observations
	}
	if apply := sanitizedStackKitApplySummary(result); len(apply) > 0 {
		dst["apply"] = apply
	}
	// The Cloud member's Apply of a Modern rollout, kept beside Home's.
	if cloud, ok := result[modernCloudNodeApplyField].(map[string]interface{}); ok {
		if apply := sanitizedStackKitApplySummary(cloud); len(apply) > 0 {
			dst[ModernCloudApplyOutputField] = apply
		}
	}
}

const stackKitEvidenceMaxStringLength = 4096

// sanitizedRuntimeObservation keeps the versioned, measured StackKits runtime
// observation across action proof and rollout output persistence. The action
// result can cross a service boundary, so obvious credentials and unbounded
// diagnostic values are excluded before they reach job/read-model storage.
func sanitizedRuntimeObservation(result map[string]interface{}) map[string]interface{} {
	if result == nil {
		return nil
	}
	if observation, ok := result["observation"].(map[string]interface{}); ok {
		return sanitizeStackKitEvidenceMap(observation, 0)
	}
	for _, nested := range nestedStackKitEvidenceMaps(result) {
		if observation := sanitizedRuntimeObservation(nested); len(observation) > 0 {
			return observation
		}
	}
	return nil
}

func sanitizedRuntimeObservations(result map[string]interface{}) []interface{} {
	if result == nil {
		return nil
	}
	if observations, ok := result["observations"].([]interface{}); ok {
		sanitized := make([]interface{}, 0, len(observations))
		for _, value := range observations {
			observation, ok := value.(map[string]interface{})
			if !ok {
				continue
			}
			if observation = sanitizeStackKitEvidenceMap(observation, 0); len(observation) > 0 {
				sanitized = append(sanitized, observation)
			}
		}
		if len(sanitized) > 0 {
			return sanitized
		}
	}
	for _, nested := range nestedStackKitEvidenceMaps(result) {
		if observations := sanitizedRuntimeObservations(nested); len(observations) > 0 {
			return observations
		}
	}
	return nil
}

func sanitizedStackKitApplyOutcomes(result map[string]interface{}) map[string]interface{} {
	if outcomes, ok := result["outcomes"].(map[string]interface{}); ok {
		return sanitizeStackKitEvidenceMap(outcomes, 0)
	}
	for _, nested := range nestedStackKitEvidenceMaps(result) {
		if outcomes := sanitizedStackKitApplyOutcomes(nested); len(outcomes) > 0 {
			return outcomes
		}
	}
	return nil
}

func sanitizedStackKitApplySummary(result map[string]interface{}) map[string]interface{} {
	if result == nil {
		return nil
	}
	if apply, ok := result["apply"].(map[string]interface{}); ok {
		return sanitizeStackKitEvidenceMap(apply, 0)
	}
	for _, nested := range nestedStackKitEvidenceMaps(result) {
		if apply := sanitizedStackKitApplySummary(nested); len(apply) > 0 {
			return apply
		}
	}
	return nil
}

func nestedStackKitEvidenceMaps(result map[string]interface{}) []map[string]interface{} {
	nested := make([]map[string]interface{}, 0, 3)
	for _, key := range []string{metadataKeyStackKitOutputs, "command_result", "data"} {
		if value, ok := result[key].(map[string]interface{}); ok {
			nested = append(nested, value)
		}
	}
	return nested
}

func sanitizeStackKitEvidenceMap(input map[string]interface{}, depth int) map[string]interface{} {
	if len(input) == 0 || depth > 8 {
		return nil
	}
	out := make(map[string]interface{}, len(input))
	for key, value := range input {
		key = strings.TrimSpace(key)
		if key == "" || secrets.SensitiveKey(key) {
			continue
		}
		if sanitized, ok := sanitizeStackKitEvidenceValue(value, depth+1); ok {
			out[key] = sanitized
		}
	}
	return out
}

func sanitizeStackKitEvidenceValue(value interface{}, depth int) (interface{}, bool) {
	switch typed := value.(type) {
	case nil:
		return nil, false
	case string:
		value := strings.TrimSpace(typed)
		if len(value) > stackKitEvidenceMaxStringLength {
			return nil, false
		}
		return secrets.Redact(value), true
	case bool, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, json.Number:
		return typed, true
	case map[string]interface{}:
		value := sanitizeStackKitEvidenceMap(typed, depth)
		return value, len(value) > 0
	case []interface{}:
		if depth > 8 || len(typed) > 128 {
			return nil, false
		}
		out := make([]interface{}, 0, len(typed))
		for _, item := range typed {
			if sanitized, ok := sanitizeStackKitEvidenceValue(item, depth+1); ok {
				out = append(out, sanitized)
			}
		}
		return out, true
	default:
		return nil, false
	}
}
