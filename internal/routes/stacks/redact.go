package stacks

import (
	"encoding/json"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kombifyio/homelab/pkg/secrets"
)

const recoverySensitiveKey = "recovery"

// redactUserConfigForStorage deep-copies the provided config and removes fields
// that look like secrets. This is used for persisting user_config in the DB.
//
// IMPORTANT:
// - The Unifier/orchestrator may still need the original config to run once.
// - Persisting plaintext secrets in the stack record is unsafe.
func redactUserConfigForStorage(in map[string]interface{}) map[string]interface{} {
	return secrets.RedactConfigForStorage(in)
}

func redactUserConfigRawForStorage(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	if parsed, ok := parseRawUserConfigMap(raw); ok {
		redacted := redactUserConfigForStorage(parsed)
		if data, marshalErr := json.Marshal(redacted); marshalErr == nil {
			return string(data)
		}
	}

	if secrets.RawContainsSensitiveMarker(raw) {
		return ""
	}
	return raw
}

func containsPlaintextRecoveryMaterialInRequest(req normalizedCreateStackRequest) bool {
	if containsPlaintextRecoveryMaterial(req.UserConfig, false) {
		return true
	}
	if containsPlaintextRecoveryMaterial(req.Options, false) {
		return true
	}
	raw := strings.TrimSpace(req.UserConfigRaw)
	if raw == "" {
		return false
	}
	if parsed, ok := parseRawUserConfigMap(raw); ok {
		return containsPlaintextRecoveryMaterial(parsed, false)
	}
	return rawContainsPlaintextRecoveryMarker(raw)
}

func parseRawUserConfigMap(raw string) (map[string]interface{}, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed != nil {
		return parsed, true
	}
	parsed = nil
	if err := yaml.Unmarshal([]byte(raw), &parsed); err == nil && parsed != nil {
		return parsed, true
	}
	return nil, false
}

func containsPlaintextRecoveryMaterial(value any, inRecoveryContext bool) bool {
	switch typed := value.(type) {
	case map[string]interface{}:
		return containsPlaintextRecoveryMap(typed, inRecoveryContext)
	case map[string]string:
		return containsPlaintextRecoveryStringMap(typed, inRecoveryContext)
	case []interface{}:
		for _, item := range typed {
			if containsPlaintextRecoveryMaterial(item, inRecoveryContext) {
				return true
			}
		}
	}
	return false
}

func containsPlaintextRecoveryMap(value map[string]interface{}, inRecoveryContext bool) bool {
	for key, item := range value {
		normalizedKey := normalizeSensitiveKey(key)
		nextRecoveryContext := nextPlaintextRecoveryContext(normalizedKey, inRecoveryContext)
		if isPlaintextRecoveryKey(normalizedKey, nextRecoveryContext) && hasPlaintextValue(item) {
			return true
		}
		if containsPlaintextRecoveryMaterial(item, nextRecoveryContext) {
			return true
		}
	}
	return false
}

func containsPlaintextRecoveryStringMap(value map[string]string, inRecoveryContext bool) bool {
	for key, item := range value {
		normalizedKey := normalizeSensitiveKey(key)
		nextRecoveryContext := nextPlaintextRecoveryContext(normalizedKey, inRecoveryContext)
		if isPlaintextRecoveryKey(normalizedKey, nextRecoveryContext) && strings.TrimSpace(item) != "" {
			return true
		}
	}
	return false
}

func nextPlaintextRecoveryContext(normalizedKey string, current bool) bool {
	return current || normalizedKey == recoverySensitiveKey || strings.Contains(normalizedKey, recoverySensitiveKey)
}

func isPlaintextRecoveryKey(normalizedKey string, inRecoveryContext bool) bool {
	if normalizedKey == "" {
		return false
	}
	if strings.Contains(normalizedKey, "hash") ||
		strings.Contains(normalizedKey, "ref") ||
		strings.Contains(normalizedKey, "reference") ||
		strings.Contains(normalizedKey, "present") {
		return false
	}
	if strings.Contains(normalizedKey, recoverySensitiveKey) && strings.Contains(normalizedKey, "passphrase") {
		return true
	}
	return inRecoveryContext && (normalizedKey == "passphrase" || normalizedKey == "plaintext")
}

func hasPlaintextValue(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case nil:
		return false
	default:
		return true
	}
}

func normalizeSensitiveKey(key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	replacer := strings.NewReplacer("_", "", "-", "", ".", "", " ", "")
	return replacer.Replace(key)
}

func rawContainsPlaintextRecoveryMarker(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.Contains(lower, recoverySensitiveKey) &&
		strings.Contains(lower, "passphrase")
}
