// Role claim extraction from OIDC tokens.
//
// Auth0 delivers kombify platform roles via a namespaced custom claim set by
// a Post-Login Action:
//
//	"https://kombify.io/roles": ["global_admin"]
//
// Auth0 also surfaces flat "role" (string) and "roles" ([]string) claims in
// some legacy flows. This file provides extractors that understand both shapes
// and always return canonical kombify platform roles in descending privilege
// order.
//
// TypeScript counterpart:
//
//	@kombify/contracts — platform/packages/contracts/src/role-claims.ts
package role

import "strings"

// DefaultRoleClaimNamespace is the canonical Auth0 custom-claim namespace
// for kombify platform roles. Set by the "kombify Role Claim" Post-Login
// Action.
const DefaultRoleClaimNamespace = "https://kombify.io/roles"

// ExtractRoleFromClaims returns the highest-priority known role from a
// decoded OIDC claim set. It inspects, in order:
//
//  1. The namespaced claim (default "https://kombify.io/roles"), expected
//     to be a []string (Auth0 Post-Login Action shape).
//  2. A flat "roles" claim ([]string or []any of strings) for legacy / Kong
//     header forwards.
//  3. A flat "role" claim (string) for single-role legacy tokens.
//
// Unknown role strings are ignored. If no valid kombify role is found, the
// default [User] role is returned so downstream code can rely on a non-empty
// value.
func ExtractRoleFromClaims(claims map[string]any, namespace string) Role {
	if namespace == "" {
		namespace = DefaultRoleClaimNamespace
	}
	// The first role of the descending, stable order: the earliest valid role
	// with the strictly highest level.
	best, bestLevel, found := Role(""), 0, false
	forEachClaimedRole(claims, namespace, func(r Role) {
		if level := r.Level(); !found || level > bestLevel {
			best, bestLevel, found = r, level, true
		}
	})
	if !found {
		return User
	}
	return best
}

// ExtractAllRolesFromClaims returns every known kombify role present in the
// claim set, sorted in descending privilege order (highest first). Duplicate
// and unknown entries are removed. If no valid role is found, the result is
// [User] so callers always get a safe default.
func ExtractAllRolesFromClaims(claims map[string]any, namespace string) []Role {
	if namespace == "" {
		namespace = DefaultRoleClaimNamespace
	}
	all := extractAll(claims, namespace)
	if len(all) == 0 {
		return []Role{User}
	}
	return all
}

// extractAll is the shared worker: dedupe + validate + sort by hierarchy.
// Only valid roles are kept, so the result holds at most one entry per known
// role and the linear duplicate check stays bounded by the role set.
func extractAll(claims map[string]any, namespace string) []Role {
	var out []Role
	forEachClaimedRole(claims, namespace, func(r Role) {
		for _, have := range out {
			if have == r {
				return
			}
		}
		if out == nil {
			out = make([]Role, 0, len(AllRoles))
		}
		// Stable insertion in descending level order: r goes after every
		// role whose level is at least its own.
		level := r.Level()
		i := len(out)
		for i > 0 && out[i-1].Level() < level {
			i--
		}
		out = append(out, "")
		copy(out[i+1:], out[i:])
		out[i] = r
	})
	return out
}

// forEachClaimedRole calls fn for every valid role value in claim order: the
// namespaced claim, then "roles", then a string "role". Values are trimmed;
// blank and unknown values are skipped. Duplicates are passed through.
func forEachClaimedRole(claims map[string]any, namespace string, fn func(Role)) {
	if len(claims) == 0 {
		return
	}
	// 1. Namespaced claim (canonical shape).
	if v, ok := claims[namespace]; ok {
		forEachRoleValue(v, fn)
	}
	// 2. Flat "roles".
	if v, ok := claims["roles"]; ok {
		forEachRoleValue(v, fn)
	}
	// 3. Flat "role".
	if s, ok := claims["role"].(string); ok && s != "" {
		emitRole(s, fn)
	}
}

// forEachRoleValue walks the common JSON shapes for a "roles-ish" claim
// value: []string, []any (with string members), and a single string.
func forEachRoleValue(v any, fn func(Role)) {
	switch t := v.(type) {
	case []string:
		for _, s := range t {
			emitRole(s, fn)
		}
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				emitRole(s, fn)
			}
		}
	case string:
		if t != "" {
			emitRole(t, fn)
		}
	}
}

func emitRole(s string, fn func(Role)) {
	if r := Role(strings.TrimSpace(s)); r.IsValid() {
		fn(r)
	}
}
