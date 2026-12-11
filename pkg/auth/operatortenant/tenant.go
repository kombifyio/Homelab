// Package operatortenant reserves an auth-only scope for hosted break-glass.
// It has no customer tenant row, user memberships or data-plane authority.
package operatortenant

import (
	"errors"
	"strings"
)

const ID = "ops:break-glass"

var ErrReserved = errors.New("the break-glass operator tenant cannot hold user memberships or serve user data")

func IsReserved(tenantID string) bool {
	return strings.EqualFold(strings.TrimSpace(tenantID), ID)
}
