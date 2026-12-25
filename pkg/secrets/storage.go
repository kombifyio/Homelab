package secrets

import "strings"

// encryptedValuePrefix marks an enc:v1 ciphertext (pkg/auth). A value that
// already carries it is custody, not plaintext, and may be stored.
const encryptedValuePrefix = "enc:v1:"

// RedactConfigForStorage deep-copies a configuration document and drops every
// key that names secret material (IsSensitiveConfigKey), at any depth. It is
// the one rule for user configuration persisted in a stack record: the create
// route and the orchestrator's stack backfill both store only its result.
func RedactConfigForStorage(in map[string]any) map[string]any {
	out, ok := redactConfigAny(in).(map[string]any)
	if !ok || out == nil {
		return map[string]any{}
	}
	return out
}

func redactConfigAny(value any) any {
	switch typed := storageContainer(value).(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			if IsSensitiveConfigKey(key) {
				continue
			}
			out[key] = redactConfigAny(item)
		}
		return out
	case []any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, redactConfigAny(item))
		}
		return out
	default:
		return value
	}
}

// storageContainer gives typed metadata and object lists the same traversal
// as their JSON-decoded forms, before they are serialized into storage.
func storageContainer(value any) any {
	switch typed := value.(type) {
	case map[string]string:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = item
		}
		return out
	case []map[string]any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = item
		}
		return out
	case []map[string]string:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = item
		}
		return out
	default:
		return value
	}
}

// IsSensitiveConfigKey reports a configuration key that names secret
// material, including provider-prefixed credential names.
func IsSensitiveConfigKey(key string) bool {
	k := normalizedStorageKey(key)
	for _, marker := range []string{"password", "secret", "passphrase", "token", "private"} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	for _, marker := range []string{"apikey", "accesskey", "authorization", "credential"} {
		if strings.Contains(k, marker) {
			// These names also carry non-secret configuration used by later
			// rollouts. Keep references and metadata, not credential values.
			for _, suffix := range []string{"ref", "reference", "id", "endpoint", "url", "mode", "generation"} {
				if strings.HasSuffix(k, suffix) {
					return false
				}
			}
			return true
		}
	}
	return false
}

func normalizedStorageKey(key string) string {
	return strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(key)))
}

// RawContainsSensitiveMarker reports raw configuration text that mentions a
// secret-bearing name; such text is not stored when it cannot be parsed and
// redacted key by key.
func RawContainsSensitiveMarker(raw string) bool {
	lower := normalizedStorageKey(raw)
	for _, marker := range []string{"password", "passphrase", "secret", "token", "privatekey", "apikey", "accesskey", "authorization", "credential"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// StripPlaintextSecretValues deep-copies a runtime document (a job result or
// the stack runtime summary built from it) and drops every key that names
// secret material and holds a plaintext string. Metadata about a secret (its
// expiry, presence, reference, digest or identifier) and enc:v1 ciphertext
// stay. It returns the copy and the dotted paths it dropped.
func StripPlaintextSecretValues(in map[string]any) (map[string]any, []string) {
	var dropped []string
	out, _ := stripSecretAny(in, "", &dropped).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	return out, dropped
}

func stripSecretAny(value any, path string, dropped *[]string) any {
	switch typed := storageContainer(value).(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			child := key
			if path != "" {
				child = path + "." + key
			}
			if plaintextSecretEntry(key, item) {
				*dropped = append(*dropped, child)
				continue
			}
			out[key] = stripSecretAny(item, child, dropped)
		}
		return out
	case []any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, stripSecretAny(item, path+"[]", dropped))
		}
		return out
	default:
		return value
	}
}

// secretMetadataSuffixes name keys that describe a secret without holding it.
var secretMetadataSuffixes = []string{
	"expiresat", "expiry", "present", "ref", "reference", "hash", "sha256", "digest",
	"id", "label", "at", "count", "required", "mode", "method", "kind", "type", "status", "source",
	"endpoint", "url", "generation",
}

func plaintextSecretEntry(key string, value any) bool {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" || strings.HasPrefix(text, encryptedValuePrefix) {
		return false
	}
	return NamesPlaintextSecret(key)
}

// NamesPlaintextSecret reports a key whose value is secret material itself, not
// metadata about it such as its expiry, reference or digest.
func NamesPlaintextSecret(key string) bool {
	normalized := normalizedStorageKey(key)
	sensitive := false
	for _, marker := range []string{"token", "password", "secret", "passphrase", "privatekey", "apikey", "accesskey", "authorization", "credential"} {
		if strings.Contains(normalized, marker) {
			sensitive = true
			break
		}
	}
	if !sensitive {
		return false
	}
	for _, suffix := range secretMetadataSuffixes {
		if strings.HasSuffix(normalized, suffix) {
			return false
		}
	}
	return true
}
