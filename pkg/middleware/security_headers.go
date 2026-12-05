package middleware

import (
	"net/http"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/internal/gocommon/httputil"

	"github.com/kombifyio/homelab/pkg/config"
)

type securityHeaderCSPKey struct {
	host    string
	mode    config.DeploymentMode
	baseCSP string
}

type securityHeaderCSPEntry struct {
	hasOrigins bool
	mergedCSP  string
}

const maxSecurityHeaderCSPCacheEntries = 256

var (
	securityHeaderCSPCacheMu sync.RWMutex
	securityHeaderCSPCache   = make(map[securityHeaderCSPKey]securityHeaderCSPEntry, 16)
)

// ApplyRequestSecurityHeaders adds request-aware frame-ancestor handling for SaaS hosts.
func ApplyRequestSecurityHeaders(h http.Header, r *http.Request, mode config.DeploymentMode) {
	httputil.ApplySecurityHeaders(h)

	if r == nil || !mode.IsSaaS() {
		return
	}
	host := r.Host
	if host == "" && r.URL != nil {
		host = r.URL.Host
	}
	if host == "" {
		return
	}

	previewOrigin := inferCloudPreviewOrigin(r)
	if previewOrigin == "" {
		baseCSP := h.Get("Content-Security-Policy")
		cacheable := len(host) <= 253 && len(baseCSP) <= 4096
		key := securityHeaderCSPKey{
			host:    host,
			mode:    mode,
			baseCSP: baseCSP,
		}
		if cacheable {
			securityHeaderCSPCacheMu.RLock()
			entry, hit := securityHeaderCSPCache[key]
			securityHeaderCSPCacheMu.RUnlock()
			if hit {
				if entry.hasOrigins {
					h.Del("X-Frame-Options")
					h.Set("Content-Security-Policy", entry.mergedCSP)
				}
				return
			}
		}
		origins := config.InferredSaaSFrameOrigins(host, mode)
		if len(origins) == 0 {
			return
		}
		mergedCSP := buildMergedFrameAncestorsCSP(baseCSP, origins)
		if cacheable {
			storeSecurityHeaderCSPCache(key, securityHeaderCSPEntry{hasOrigins: true, mergedCSP: mergedCSP})
		}
		h.Del("X-Frame-Options")
		h.Set("Content-Security-Policy", mergedCSP)
		return
	}

	origins := config.InferredSaaSFrameOrigins(host, mode)
	origins = append(origins, previewOrigin)
	mergeFrameAncestors(h, origins)
}

func storeSecurityHeaderCSPCache(key securityHeaderCSPKey, entry securityHeaderCSPEntry) {
	securityHeaderCSPCacheMu.Lock()
	if len(securityHeaderCSPCache) < maxSecurityHeaderCSPCacheEntries {
		securityHeaderCSPCache[key] = entry
	}
	securityHeaderCSPCacheMu.Unlock()
}

func inferCloudPreviewOrigin(r *http.Request) string {
	// A kombify Cloud PR preview frames this app from its own onrender.com
	// origin. The document request for the frame carries that origin as the
	// Referer (Cloud's strict-origin-when-cross-origin policy keeps the
	// origin), so the exact preview origin joins the ancestors for this
	// request only.
	if ref := r.Header.Get("Referer"); ref != "" && containsASCIIFold(ref, "onrender.com") {
		if preview := config.CloudPreviewFrameOrigin(ref); preview != "" {
			return preview
		}
	}
	if origin := r.Header.Get("Origin"); origin != "" && containsASCIIFold(origin, "onrender.com") {
		if preview := config.CloudPreviewFrameOrigin(origin); preview != "" {
			return preview
		}
	}
	return ""
}

func mergeFrameAncestors(h http.Header, origins []string) {
	mergedCSP := buildMergedFrameAncestorsCSP(h.Get("Content-Security-Policy"), origins)
	h.Del("X-Frame-Options")
	h.Set("Content-Security-Policy", mergedCSP)
}

func buildMergedFrameAncestorsCSP(csp string, origins []string) string {
	directives := strings.Split(csp, ";")
	keptDirectives := make([]string, 0, len(directives))
	ancestors := make([]string, 0, len(origins)+1)

	addAncestor := func(raw string) {
		origin := sanitizeFrameAncestor(raw)
		if origin == "" {
			return
		}
		for _, existing := range ancestors {
			if existing == origin {
				return
			}
		}
		ancestors = append(ancestors, origin)
	}

	addAncestor("'self'")
	for _, directive := range directives {
		directive = strings.TrimSpace(directive)
		if directive == "" {
			continue
		}
		fields := strings.Fields(directive)
		if len(fields) > 0 && strings.EqualFold(fields[0], "frame-ancestors") {
			for _, ancestor := range fields[1:] {
				addAncestor(ancestor)
			}
			continue
		}
		keptDirectives = append(keptDirectives, directive)
	}
	for _, origin := range origins {
		addAncestor(origin)
	}

	nextDirectives := append(
		[]string{"frame-ancestors " + strings.Join(ancestors, " ")},
		keptDirectives...,
	)
	return strings.Join(nextDirectives, "; ")
}

func sanitizeFrameAncestor(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "'self'" {
		return raw
	}

	return config.SanitizeOrigin(raw)
}
