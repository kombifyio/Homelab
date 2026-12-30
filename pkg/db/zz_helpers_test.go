package db

// Helpers of retired unit tests that the remaining boundary tests of this package still use.

import (
	"fmt"
	"net/url"
	"strings"
)

func postgresDSNWithSearchPath(dsn, searchPath string) (string, error) {
	lowerDSN := strings.ToLower(strings.TrimSpace(dsn))
	if strings.HasPrefix(lowerDSN, "postgres://") || strings.HasPrefix(lowerDSN, "postgresql://") {
		parsed, err := url.Parse(dsn)
		if err != nil {
			return "", fmt.Errorf("parse PostgreSQL URL: %w", err)
		}
		query := parsed.Query()
		query.Set("search_path", searchPath)
		parsed.RawQuery = query.Encode()
		return parsed.String(), nil
	}
	// Generated schema names contain only [a-z0-9_], so they are safe as an
	// unquoted libpq keyword value. Appending makes this value authoritative if
	// the dedicated external test DSN already supplied a search_path.
	return strings.TrimSpace(dsn) + " search_path=" + searchPath, nil
}
