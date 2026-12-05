package httputil

import (
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
)

type frameOriginsCacheEntry struct {
	raw string
	csp string
}

var frameOriginsCache atomic.Pointer[frameOriginsCacheEntry]

func cachedFrameAncestorsCSP(origins string) string {
	if entry := frameOriginsCache.Load(); entry != nil && entry.raw == origins {
		return entry.csp
	}
	var safe []string
	// Accept both comma and space as separators (users mix them up).
	for _, o := range splitOrigins(origins) {
		if sanitized := sanitizeOrigin(o); sanitized != "" {
			safe = append(safe, sanitized)
		}
	}
	var csp string
	if len(safe) > 0 {
		csp = "frame-ancestors 'self' " + strings.Join(safe, " ")
	}
	frameOriginsCache.Store(&frameOriginsCacheEntry{raw: origins, csp: csp})
	return csp
}

// ApplySecurityHeaders sets a minimal set of security headers.
//
// Set ALLOWED_FRAME_ORIGINS to a comma or space-separated list of origins
// (e.g. "https://kombify.io https://kombify.space" or
// "https://kombify.io,https://kombify.space") to allow embedding in iframes.
// When set, X-Frame-Options is replaced with Content-Security-Policy:
// frame-ancestors to allow embedding in the kombify Cloud portal.
// Each origin is validated as a proper URL origin to prevent CSP injection.
func ApplySecurityHeaders(h http.Header) {
	h["X-Content-Type-Options"] = []string{"nosniff"}
	if origins := os.Getenv("ALLOWED_FRAME_ORIGINS"); origins != "" {
		if csp := cachedFrameAncestorsCSP(origins); csp != "" {
			h["Content-Security-Policy"] = []string{csp}
		} else {
			h["X-Frame-Options"] = []string{"DENY"}
		}
	} else {
		h["X-Frame-Options"] = []string{"DENY"}
	}
	h["Referrer-Policy"] = []string{"strict-origin-when-cross-origin"}
	h["Permissions-Policy"] = []string{"geolocation=(), microphone=(), camera=()"}
	h["Strict-Transport-Security"] = []string{"max-age=31536000; includeSubDomains"}
	h["X-Xss-Protection"] = []string{"1; mode=block"}
}

// splitOrigins splits an origin string by both commas and whitespace,
// handling mixed separators like "https://a.com, https://b.com".
func splitOrigins(s string) []string {
	// Replace commas with spaces, then split on whitespace.
	return strings.Fields(strings.ReplaceAll(s, ",", " "))
}

// sanitizeOrigin validates that a string is a proper URL origin (scheme://host)
// and does not contain characters that could inject additional CSP directives.
func sanitizeOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	if u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// SecurityHeadersMiddleware applies security headers to all responses.
func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ApplySecurityHeaders(w.Header())
		next.ServeHTTP(w, r)
	})
}
