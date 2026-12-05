package tenantdb

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
)

// ContextCapabilitySchemaSQL adds capability accessors without changing the existing
// verified_context identity ABI. Apply after ContextSchemaSQL. Local proof
// grants no signed product capabilities; use its separately verified scopes. Consumers may narrow the default accessor EXECUTE ACLs.
//
//go:embed sql/kombify_ctx_capabilities_v1.sql
var ContextCapabilitySchemaSQL string

// validContextCapability matches ^[a-z][a-z0-9]*(?:[._-][a-z0-9]+)+$ with len <= 128.
func validContextCapability(s string) bool {
	if len(s) == 0 || len(s) > 128 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	segments := 0
	afterSep := false
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			afterSep = false
		} else if c == '.' || c == '_' || c == '-' {
			if afterSep {
				return false
			}
			afterSep = true
			segments++
		} else {
			return false
		}
	}
	return segments > 0 && !afterSep
}

func validContextCapabilities(capabilities []string) bool {
	if len(capabilities) > 128 {
		return false
	}
	if len(capabilities) <= 8 {
		for i, capability := range capabilities {
			if !validContextCapability(capability) {
				return false
			}
			for j := 0; j < i; j++ {
				if capabilities[j] == capability {
					return false
				}
			}
		}
		return true
	}
	seen := make(map[string]struct{}, len(capabilities))
	for _, capability := range capabilities {
		if !validContextCapability(capability) {
			return false
		}
		if _, dup := seen[capability]; dup {
			return false
		}
		seen[capability] = struct{}{}
	}
	return true
}

// Invalid or absent capability metadata never becomes an implicit capability. The
// signed identity remains compatible with pre-capability consumers.
func decodeContextCapabilities(raw json.RawMessage) []string {
	var capabilities []string
	if len(raw) == 0 || json.Unmarshal(raw, &capabilities) != nil || !validContextCapabilities(capabilities) {
		return nil
	}
	return capabilities
}

// ContextCapabilitiesPgx reads only database-verified capabilities. Call after
// ApplyContextTokenPgx and its identity comparison in the same transaction.
// An empty result grants nothing; SQL policies must enforce capabilities themselves.
func ContextCapabilitiesPgx(ctx context.Context, tx PgxTxQuerier) ([]string, error) {
	var capabilities []string
	if err := tx.QueryRow(ctx, `SELECT kombify_ctx.capabilities()`).Scan(&capabilities); err != nil {
		return nil, fmt.Errorf("tenantdb: verify context capabilities: %w", err)
	}
	return capabilities, nil
}
