package tenantdb

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
)

// ContextScopeSchemaSQL adds capability accessors without changing the existing
// verified_context identity ABI. Apply after ContextSchemaSQL and, when used,
// LocalContextSchemaSQL. Consumers may narrow the default accessor EXECUTE ACLs.
//
//go:embed sql/kombify_ctx_scopes_v1.sql
var ContextScopeSchemaSQL string

// validContextScope matches ^[A-Za-z][A-Za-z0-9:_./-]{0,127}$.
func validContextScope(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == ':', c == '_', c == '.', c == '/', c == '-':
		default:
			return false
		}
	}
	return true
}

func validContextScopes(scopes []string) bool {
	if len(scopes) > 128 {
		return false
	}
	if len(scopes) <= 8 {
		for i, scope := range scopes {
			if !validContextScope(scope) {
				return false
			}
			for j := 0; j < i; j++ {
				if scopes[j] == scope {
					return false
				}
			}
		}
		return true
	}
	seen := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		if !validContextScope(scope) {
			return false
		}
		if _, dup := seen[scope]; dup {
			return false
		}
		seen[scope] = struct{}{}
	}
	return true
}

// Invalid or absent scope metadata never becomes an implicit capability. The
// signed identity remains compatible with pre-scope consumers.
func decodeContextScopes(raw json.RawMessage) []string {
	var scopes []string
	if len(raw) == 0 || json.Unmarshal(raw, &scopes) != nil || !validContextScopes(scopes) {
		return nil
	}
	return scopes
}

// ContextScopesPgx reads only database-verified capabilities. Call after
// ApplyContextTokenPgx and its identity comparison in the same transaction.
// An empty result grants nothing; SQL policies must enforce scopes themselves.
func ContextScopesPgx(ctx context.Context, tx PgxTxQuerier) ([]string, error) {
	var scopes []string
	if err := tx.QueryRow(ctx, `SELECT kombify_ctx.scopes()`).Scan(&scopes); err != nil {
		return nil, fmt.Errorf("tenantdb: verify context scopes: %w", err)
	}
	return scopes, nil
}
