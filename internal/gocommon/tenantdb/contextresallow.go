package tenantdb

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

const MaxContextResAllow = 64

// ContextResAllowSchemaSQL installs resource ceiling accessors after ContextSchemaSQL.
//
//go:embed sql/kombify_ctx_res_allow_v1.sql
var ContextResAllowSchemaSQL string

// validResAllowID matches ^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$ and rejects "all" (case-insensitive).
func validResAllowID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	c0 := id[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	for i := 1; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return !strings.EqualFold(id, "all")
}

func validContextResAllow(ids []string) bool {
	if len(ids) > MaxContextResAllow {
		return false
	}
	if len(ids) <= 8 {
		for i, id := range ids {
			if !validResAllowID(id) {
				return false
			}
			for j := 0; j < i; j++ {
				if ids[j] == id {
					return false
				}
			}
		}
		return true
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if !validResAllowID(id) {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
	}
	return true
}

func decodeContextResAllow(raw []byte) (allowed []string, bounded bool, ok bool) {
	var claims map[string]json.RawMessage
	if json.Unmarshal(raw, &claims) != nil || claims == nil {
		return nil, true, false
	}
	value, present := claims["res_allow"]
	if !present {
		return nil, false, true
	}
	if json.Unmarshal(value, &allowed) != nil || len(allowed) == 0 || !validContextResAllow(allowed) {
		return nil, true, false
	}
	return allowed, true, true
}

// ContextResAllowPgx reads the verified ceiling in the current transaction.
// A nil, unbounded result must only be used after applying and checking identity.
func ContextResAllowPgx(ctx context.Context, tx PgxTxQuerier) (allowed []string, bounded bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT kombify_ctx.res_allow()`).Scan(&allowed); err != nil {
		return nil, false, fmt.Errorf("tenantdb: verify resource ceiling: %w", err)
	}
	if allowed == nil {
		return nil, false, nil
	}
	if len(allowed) == 0 || !validContextResAllow(allowed) {
		return nil, true, ErrContextRejected
	}
	return allowed, true, nil
}
