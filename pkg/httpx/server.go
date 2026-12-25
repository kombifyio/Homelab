package httpx

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"
)

type drainingContextKey struct{}

// Draining returns a channel that closes as soon as the owning Server starts
// graceful shutdown, or nil when ctx did not originate from an httpx.Server.
// Long-lived SSE and idle long-poll handlers select on it so they exit at once
// instead of holding Server.Shutdown open until the drain deadline.
func Draining(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	ch, _ := ctx.Value(drainingContextKey{}).(<-chan struct{})
	return ch
}

// ServerConfig configures the httpx HTTP server. It is a plain value type with
// no dependency on pkg/config, keeping pkg/httpx self-contained; the caller maps
// its config.ServerConfig onto these fields.
type ServerConfig struct {
	// Addr is the listen address, e.g. ":5260".
	Addr string

	// ReadTimeout bounds reading the entire request including body.
	// Zero uses DefaultReadTimeout.
	ReadTimeout time.Duration

	// ReadHeaderTimeout bounds reading request headers.
	// Zero uses DefaultReadHeaderTimeout.
	ReadHeaderTimeout time.Duration

	// WriteTimeout bounds writing the response.
	// Zero uses DefaultWriteTimeout.
	WriteTimeout time.Duration

	// IdleTimeout bounds keep-alive idle connections.
	// Zero uses DefaultIdleTimeout.
	IdleTimeout time.Duration

	// MaxHeaderBytes bounds request header size. Zero uses the net/http default.
	MaxHeaderBytes int

	// ShutdownTimeout bounds graceful shutdown drain time.
	// Zero uses DefaultShutdownTimeout.
	ShutdownTimeout time.Duration
}

// Server defaults. Conservative production-safe values; override via ServerConfig.
const (
	DefaultReadTimeout       = 30 * time.Second
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultWriteTimeout      = 60 * time.Second
	DefaultIdleTimeout       = 120 * time.Second
	DefaultShutdownTimeout   = 15 * time.Second
)

// Server owns the *http.Server built from a Router, applies the configured
// timeouts, and provides graceful shutdown. It is the PB-free replacement for
// PocketBase serving the embedded mux.
type Server struct {
	httpServer      *http.Server
	shutdownTimeout time.Duration
	draining        chan struct{}
	drainOnce       sync.Once
}

// NewServer constructs a Server. The Router is compiled to a *http.ServeMux via
// router.BuildMux and installed as the http.Server handler. Middleware bound on
// the router/groups is applied per-route through the Event chain.
func NewServer(router *Router, cfg ServerConfig) *Server {
	readTimeout := cfg.ReadTimeout
	if readTimeout == 0 {
		readTimeout = DefaultReadTimeout
	}
	readHeaderTimeout := cfg.ReadHeaderTimeout
	if readHeaderTimeout == 0 {
		readHeaderTimeout = DefaultReadHeaderTimeout
	}
	writeTimeout := cfg.WriteTimeout
	if writeTimeout == 0 {
		writeTimeout = DefaultWriteTimeout
	}
	idleTimeout := cfg.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = DefaultIdleTimeout
	}
	shutdownTimeout := cfg.ShutdownTimeout
	if shutdownTimeout == 0 {
		shutdownTimeout = DefaultShutdownTimeout
	}

	draining := make(chan struct{})
	var drainingRecv <-chan struct{} = draining
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           router.BuildMux(),
		ReadTimeout:       readTimeout,
		ReadHeaderTimeout: readHeaderTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		BaseContext: func(net.Listener) context.Context {
			return context.WithValue(context.Background(), drainingContextKey{}, drainingRecv)
		},
	}

	return &Server{
		httpServer:      srv,
		shutdownTimeout: shutdownTimeout,
		draining:        draining,
	}
}

// Start begins serving and blocks until the server stops. It returns nil on a
// clean shutdown (http.ErrServerClosed) and the underlying error otherwise.
func (s *Server) Start() error {
	err := s.httpServer.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// Shutdown gracefully drains in-flight requests, bounded by the configured
// shutdown timeout (or the provided ctx, whichever fires first). It signals
// Draining first so long-lived SSE and idle long-poll handlers exit cleanly
// without delaying job handover.
func (s *Server) Shutdown(ctx context.Context) error {
	s.drainOnce.Do(func() { close(s.draining) })
	shutdownCtx, cancel := context.WithTimeout(ctx, s.shutdownTimeout)
	defer cancel()
	return s.httpServer.Shutdown(shutdownCtx)
}
