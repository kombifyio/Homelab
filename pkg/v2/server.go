package v2

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/v2/auth/session"
)

// DefaultSessionCookieName preserves the established Homelab browser wire.
// The shared authsession package intentionally defaults to kombify_session.
const DefaultSessionCookieName = "homelab_session"

// Server is the HTTP surface of the Homelab V2 core. At Phase 1 it serves
// /api/v2/health and reports the wired DB backend status. Phase 2 adds an
// optional authenticated /api/v2/whoami endpoint when a session manager is
// attached.
//
// Server is safe to construct without a DB or session manager; missing
// dependencies simply hide the dependent endpoints.
type Server struct {
	startedAt time.Time
	db        *db.DB
	sessions  *authsession.Manager
	auth      AuthHandlers
	cookie    string
}

// AuthHandlers groups optional V2 auth endpoints.
type AuthHandlers struct {
	Providers     http.Handler
	Login         http.Handler
	Callback      http.Handler
	Logout        http.Handler
	NativeStart   http.Handler
	NativeHandoff http.Handler
	NativeRedeem  http.Handler
	// DeviceSignIn is the device sign-in of a desktop program on this device
	// (desktop-device-sign-in.v2.md §6.2): the client's DPoP proof in, the
	// product session out.
	DeviceSignIn http.Handler
	// DeviceGatewayToken is the Gateway API token of the desktop client's
	// signed-in person (platform-1fttu5): the product session and the device's
	// DPoP proof in, one short-lived kombify API access token out, never a
	// refresh token or a cookie.
	DeviceGatewayToken http.Handler
	// DeviceEnroll is the enrollment of a desktop program's device key through
	// this server (desktop-device-sign-in.v2.md §4, "Server programs"): the
	// product session, the §4 body and the shell's DPoP proof in, the Gateway's
	// answer out. A `server` program never enrolls any other way.
	DeviceEnroll http.Handler
	// HomeNodePairing mints the pairing token of this device's Windows Home
	// Node for the signed-in person (platform-cq9chd): the product session and
	// the device's DPoP proof in, a ten-minute single-use token out.
	HomeNodePairing http.Handler

	// Local credential surface (V1-shaped routes for frontend parity with
	// kombify-Simulate). Optional; nil disables the local provider entirely.
	Methods          http.Handler
	LocalLogin       http.Handler
	LocalLogout      http.Handler
	BreakGlassClaim  http.Handler
	BreakGlassReveal http.Handler
}

// Option configures a Server.
type Option func(*Server)

// WithDB attaches a *db.DB handle so the health endpoint can report
// connectivity and the V2 services can use Postgres.
func WithDB(d *db.DB) Option {
	return func(s *Server) { s.db = d }
}

// WithSession attaches a session manager so authenticated routes
// (/api/v2/whoami and friends) become available.
func WithSession(m *authsession.Manager) Option {
	return func(s *Server) { s.sessions = m }
}

// WithSessionCookieName overrides the default cookie name used by authenticated
// browser routes like /api/v2/whoami.
func WithSessionCookieName(name string) Option {
	return func(s *Server) {
		if strings.TrimSpace(name) != "" {
			s.cookie = strings.TrimSpace(name)
		}
	}
}

// WithAuthHandlers wires optional auth endpoints under /api/v2/auth/*.
func WithAuthHandlers(h AuthHandlers) Option {
	return func(s *Server) { s.auth = h }
}

// MergeAuthHandlers updates the server's auth handlers in-place. Non-nil
// fields in h replace the corresponding existing handlers; nil fields are
// preserved. This lets late-binding setup (e.g. PocketBase OnServe hooks)
// add local-credential handlers after the server is constructed.
func (s *Server) MergeAuthHandlers(h AuthHandlers) {
	if h.Providers != nil {
		s.auth.Providers = h.Providers
	}
	if h.Login != nil {
		s.auth.Login = h.Login
	}
	if h.Callback != nil {
		s.auth.Callback = h.Callback
	}
	if h.Logout != nil {
		s.auth.Logout = h.Logout
	}
	if h.NativeStart != nil {
		s.auth.NativeStart = h.NativeStart
	}
	if h.NativeHandoff != nil {
		s.auth.NativeHandoff = h.NativeHandoff
	}
	if h.NativeRedeem != nil {
		s.auth.NativeRedeem = h.NativeRedeem
	}
	if h.DeviceSignIn != nil {
		s.auth.DeviceSignIn = h.DeviceSignIn
	}
	if h.DeviceGatewayToken != nil {
		s.auth.DeviceGatewayToken = h.DeviceGatewayToken
	}
	if h.DeviceEnroll != nil {
		s.auth.DeviceEnroll = h.DeviceEnroll
	}
	if h.HomeNodePairing != nil {
		s.auth.HomeNodePairing = h.HomeNodePairing
	}
	if h.Methods != nil {
		s.auth.Methods = h.Methods
	}
	if h.LocalLogin != nil {
		s.auth.LocalLogin = h.LocalLogin
	}
	if h.LocalLogout != nil {
		s.auth.LocalLogout = h.LocalLogout
	}
	if h.BreakGlassClaim != nil {
		s.auth.BreakGlassClaim = h.BreakGlassClaim
	}
	if h.BreakGlassReveal != nil {
		s.auth.BreakGlassReveal = h.BreakGlassReveal
	}
}

// NewServer constructs a V2 HTTP server skeleton.
func NewServer(opts ...Option) *Server {
	s := &Server{startedAt: time.Now().UTC(), cookie: DefaultSessionCookieName}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Routes returns an http.Handler exposing the V2 surface under /api/v2/*.
//
// At Phase 1 the only route is GET /api/v2/health. Phase 2 adds
// GET /api/v2/whoami behind the session renewal middleware; without a session
// authority that route answers a retryable 503 instead of disappearing.
// Response keys are part of the public contract; downstream consumers (CI
// smoke tests, uptime monitors, the strangler legacy-shim) depend on them.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/health", s.handleHealth)
	mux.Handle("GET /api/v2/whoami", session.RenewalHandler(s.sessions, s.cookie, s.handleWhoAmI))
	if s.auth.Providers != nil {
		mux.Handle("GET /api/v2/auth/providers", s.auth.Providers)
	}
	if s.auth.Login != nil {
		mux.Handle("GET /api/v2/auth/login", s.auth.Login)
	}
	if s.auth.Callback != nil {
		mux.Handle("GET /api/v2/auth/callback", s.auth.Callback)
	}
	if s.auth.Logout != nil {
		mux.Handle("GET /api/v2/auth/logout", s.auth.Logout)
	}
	if s.auth.NativeStart != nil {
		mux.Handle("POST /api/v2/auth/native/start", s.auth.NativeStart)
	}
	if s.auth.NativeHandoff != nil {
		mux.Handle("GET /api/v2/auth/native/handoff", s.auth.NativeHandoff)
	}
	if s.auth.NativeRedeem != nil {
		mux.Handle("POST /api/v2/auth/native/redeem", s.auth.NativeRedeem)
	}
	if s.auth.DeviceSignIn != nil {
		mux.Handle("POST /api/v2/auth/device/sign-in", s.auth.DeviceSignIn)
	}
	if s.auth.DeviceGatewayToken != nil {
		mux.Handle("POST /api/v2/auth/device/gateway-token", s.auth.DeviceGatewayToken)
	}
	if s.auth.DeviceEnroll != nil {
		mux.Handle("POST /api/v2/auth/device/enroll", s.auth.DeviceEnroll)
	}
	if s.auth.HomeNodePairing != nil {
		mux.Handle("POST /api/v2/home-node/pairing", s.auth.HomeNodePairing)
	}
	if s.auth.Methods != nil {
		mux.Handle("GET /api/v1/auth/methods", s.auth.Methods)
	}
	if s.auth.LocalLogin != nil {
		mux.Handle("POST /api/v1/auth/login", s.auth.LocalLogin)
	}
	if s.auth.LocalLogout != nil {
		mux.Handle("POST /api/v1/auth/logout", s.auth.LocalLogout)
	}
	if s.auth.BreakGlassClaim != nil {
		mux.Handle("POST /api/v1/auth/breakglass/claim", s.auth.BreakGlassClaim)
	}
	if s.auth.BreakGlassReveal != nil {
		mux.Handle("GET /api/v1/auth/breakglass/reveal", s.auth.BreakGlassReveal)
	}
	return mux
}

// WhoAmIResponse is the JSON body returned by /api/v2/whoami.
type WhoAmIResponse struct {
	CreationScope string `json:"creationScope,omitempty"`
	Subject       string `json:"subject"`
	TenantID      string `json:"tenantId"`
	OrgID         string `json:"orgId,omitempty"`
	Email         string `json:"email,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Role          string `json:"role,omitempty"`
	// DeviceID is the device record this session is signed against
	// (desktop-device-sign-in.v2.md §3 and §6.2), absent for a session that names
	// none: a browser session, a local Owner session, or one minted before the
	// binding existed. A native program reads it back here to learn whether its own
	// session still has to be bound by a device-key proof (platform-mefvuk.1.1);
	// the value comes from the verified session token, never from the request.
	DeviceID string `json:"deviceId,omitempty"`
}

// handleWhoAmI is the app's session probe. RenewalHandler in front of it owns
// the answer for a missing or expired session (renewal, never a sign-in error)
// and hands it the verified claims and the exact token it verified.
func (s *Server) handleWhoAmI(w http.ResponseWriter, r *http.Request, c *authsession.Claims, token string) {
	resp := WhoAmIResponse{
		Subject:  c.Subject,
		TenantID: c.TenantID,
		OrgID:    c.OrgID,
		Email:    c.Email,
		Provider: c.Provider,
		Role:     c.Role,
		DeviceID: sessionpolicy.VerifiedDeviceID(token),
	}
	// Use the same projected home as the data handlers, after membership
	// recovery. The session itself still has to name this exact person.
	if id := identity.FromContext(r.Context()); id != nil && id.IsAuthenticated() && id.UserID == c.Subject {
		resp.CreationScope = sessionpolicy.CreationScope(id.OrgID, id.UserID)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// HealthDBStatus reports the DB-side health snapshot.
type HealthDBStatus struct {
	Status  string `json:"status"`            // "ok" | "error" | "disabled"
	Backend string `json:"backend,omitempty"` // postgres | pocketbase | sqlite
	Error   string `json:"error,omitempty"`
}

// HealthResponse is the JSON body returned by /api/v2/health.
type HealthResponse struct {
	Status         string         `json:"status"`
	Version        string         `json:"version"`
	UptimeSeconds  int64          `json:"uptimeSeconds"`
	StartedAtRFC33 string         `json:"startedAt"`
	DB             HealthDBStatus `json:"db"`
}

func (s *Server) checkDB(ctx context.Context) HealthDBStatus {
	if s.db == nil || s.db.DB == nil {
		return HealthDBStatus{Status: "disabled"}
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.db.PingContext(pingCtx); err != nil {
		return HealthDBStatus{
			Status:  "error",
			Backend: string(s.db.Backend()),
			Error:   err.Error(),
		}
	}
	return HealthDBStatus{Status: "ok", Backend: string(s.db.Backend())}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	dbStatus := s.checkDB(r.Context())
	overall := "ok"
	if dbStatus.Status == "error" {
		overall = "degraded"
	}
	resp := HealthResponse{
		Status:         overall,
		Version:        Version,
		UptimeSeconds:  int64(time.Since(s.startedAt).Seconds()),
		StartedAtRFC33: s.startedAt.Format(time.RFC3339),
		DB:             dbStatus,
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if overall != "ok" {
		w.WriteHeader(http.StatusServiceUnavailable)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_ = json.NewEncoder(w).Encode(resp)
}
