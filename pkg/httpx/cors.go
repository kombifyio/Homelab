package httpx

import (
	"net/http"
	"strconv"
	"strings"
)

// CORSConfig configures the CORS middleware. It mirrors the subset of
// PocketBase's apis.CORSConfig that the Homelab control plane uses: an
// explicit origin allowlist (with optional "*"), method/header allowlists,
// credentials, exposed headers, and a preflight max-age.
type CORSConfig struct {
	// AllowOrigins is the set of allowed origins. "*" allows any origin.
	AllowOrigins []string
	// AllowMethods is sent in Access-Control-Allow-Methods on preflight.
	AllowMethods []string
	// AllowHeaders is sent in Access-Control-Allow-Headers on preflight.
	AllowHeaders []string
	// ExposeHeaders is sent in Access-Control-Expose-Headers on simple requests.
	ExposeHeaders []string
	// AllowCredentials sets Access-Control-Allow-Credentials: true when matched.
	AllowCredentials bool
	// MaxAge sets Access-Control-Max-Age (seconds) on preflight when > 0.
	MaxAge int
}

// CORS returns an httpx middleware enforcing the given CORS policy.
//
// Behavior matches PocketBase apis.CORS for the configuration the control
// plane uses: requests without an Origin pass through (OPTIONS short-circuits
// with 204); an allowed Origin is reflected with the credentials/expose
// headers; a preflight OPTIONS with an allowed Origin returns 204 with the
// method/header/max-age preflight headers; a disallowed Origin passes the
// request through unannotated (the browser then blocks the response).
func CORS(config CORSConfig) MiddlewareFunc {
	allowMethods := strings.Join(config.AllowMethods, ",")
	allowHeaders := strings.Join(config.AllowHeaders, ",")
	exposeHeaders := strings.Join(config.ExposeHeaders, ",")
	maxAge := "0"
	if config.MaxAge > 0 {
		maxAge = strconv.Itoa(config.MaxAge)
	}

	allowAny := false
	originsBeforeStar := make(map[string]struct{}, len(config.AllowOrigins))
	for _, o := range config.AllowOrigins {
		if o == "*" {
			allowAny = true
			break
		}
		originsBeforeStar[o] = struct{}{}
	}

	return func(e *Event) error {
		req := e.Request
		header := e.Response.Header()
		origin := req.Header.Get("Origin")

		header.Add("Vary", "Origin")

		preflight := req.Method == http.MethodOptions

		if origin == "" {
			if !preflight {
				return e.Next()
			}
			return e.NoContent(http.StatusNoContent)
		}

		allowOrigin := ""
		if _, ok := originsBeforeStar[origin]; ok {
			allowOrigin = origin
		} else if allowAny {
			allowOrigin = "*"
		}

		if allowOrigin == "" {
			if !preflight {
				return e.Next()
			}
			return e.NoContent(http.StatusNoContent)
		}

		header.Set("Access-Control-Allow-Origin", allowOrigin)
		if config.AllowCredentials {
			header.Set("Access-Control-Allow-Credentials", "true")
		}

		if !preflight {
			if exposeHeaders != "" {
				header.Set("Access-Control-Expose-Headers", exposeHeaders)
			}
			return e.Next()
		}

		// Preflight request.
		header.Add("Vary", "Access-Control-Request-Method")
		header.Add("Vary", "Access-Control-Request-Headers")
		header.Set("Access-Control-Allow-Methods", allowMethods)
		if allowHeaders != "" {
			header.Set("Access-Control-Allow-Headers", allowHeaders)
		} else if h := req.Header.Get("Access-Control-Request-Headers"); h != "" {
			header.Set("Access-Control-Allow-Headers", h)
		}
		if config.MaxAge != 0 {
			header.Set("Access-Control-Max-Age", maxAge)
		}
		return e.NoContent(http.StatusNoContent)
	}
}
