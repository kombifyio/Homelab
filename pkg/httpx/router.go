package httpx

import (
	"net/http"
	"strings"
	"sync"
)

type leafRouteKey struct {
	method string
	shape  string
}

// Route is a single registered route. BindFunc attaches route-scoped
// middleware that runs after the inherited group/router middleware and before
// the handler. It mirrors PocketBase's router.Route[T].BindFunc, returning the
// Route for chaining.
type Route struct {
	method      string
	path        string
	shape       string
	handler     HandlerFunc
	middlewares []MiddlewareFunc
	router      *Router
	// global is how many leading middlewares came from the router's root
	// group (the process-wide chain bound with Router.BindFunc).
	global int
}

// BindFunc attaches route-scoped middleware and returns the Route for chaining.
func (r *Route) BindFunc(mw ...MiddlewareFunc) *Route {
	r.middlewares = append(r.middlewares, mw...)
	if r.router != nil {
		r.router.invalidateMux()
	}
	return r
}

// RouterGroup is a route sub-tree sharing a path prefix and a middleware stack.
// It is the httpx analogue of PocketBase's router.RouterGroup[T].
//
// Middleware bound on a group via BindFunc applies to every route registered on
// that group and on any nested group, executed in registration order before the
// route handler. This matches PocketBase semantics.
//
// The type is named RouterGroup (not Group) so that Router can embed it as a
// field whose name does not collide with the promoted Group(prefix) method —
// exactly the layout PocketBase uses.
type RouterGroup struct {
	prefix      string
	middlewares []MiddlewareFunc
	router      *Router
	// global is how many leading middlewares this nested group copied from
	// the root group; the root group counts all of its own.
	global int
}

// globalCount is the number of leading middlewares in this group's stack that
// belong to the router's root group.
func (g *RouterGroup) globalCount() int {
	if g.router != nil && g == g.router.RouterGroup {
		return len(g.middlewares)
	}
	return g.global
}

// Group creates a nested sub-group with the given prefix appended to the
// current prefix. The child inherits the parent's middleware.
func (g *RouterGroup) Group(prefix string) *RouterGroup {
	child := &RouterGroup{
		prefix:      joinPath(g.prefix, prefix),
		middlewares: append([]MiddlewareFunc(nil), g.middlewares...),
		router:      g.router,
		global:      g.globalCount(),
	}
	return child
}

// BindFunc appends middleware to this group's stack and returns the group for
// chaining. Mirrors router.RouterGroup[T].BindFunc.
func (g *RouterGroup) BindFunc(mw ...MiddlewareFunc) *RouterGroup {
	g.middlewares = append(g.middlewares, mw...)
	if g.router != nil {
		g.router.invalidateMux()
	}
	return g
}

// Route registers a handler for an explicit method+path. Lower-level entry
// point used by the GET/POST/... helpers. Mirrors router.RouterGroup[T].Route.
func (g *RouterGroup) Route(method, path string, handler HandlerFunc) *Route {
	fullPath := joinPath(g.prefix, path)
	rt := &Route{
		method:      strings.ToUpper(method),
		path:        fullPath,
		shape:       pathShape(fullPath),
		handler:     handler,
		middlewares: append([]MiddlewareFunc(nil), g.middlewares...),
		router:      g.router,
		global:      g.globalCount(),
	}
	g.router.routes = append(g.router.routes, rt)
	if g.router.leafByKey == nil {
		g.router.leafByKey = make(map[leafRouteKey]*Route)
	}
	key := leafRouteKey{method: rt.method, shape: rt.shape}
	if _, exists := g.router.leafByKey[key]; !exists {
		g.router.leafByKey[key] = rt
	}
	g.router.invalidateMux()
	return rt
}

// GET registers a GET handler.
func (g *RouterGroup) GET(path string, handler HandlerFunc) *Route {
	return g.Route(http.MethodGet, path, handler)
}

// POST registers a POST handler.
func (g *RouterGroup) POST(path string, handler HandlerFunc) *Route {
	return g.Route(http.MethodPost, path, handler)
}

// PUT registers a PUT handler.
func (g *RouterGroup) PUT(path string, handler HandlerFunc) *Route {
	return g.Route(http.MethodPut, path, handler)
}

// DELETE registers a DELETE handler.
func (g *RouterGroup) DELETE(path string, handler HandlerFunc) *Route {
	return g.Route(http.MethodDelete, path, handler)
}

// PATCH registers a PATCH handler.
func (g *RouterGroup) PATCH(path string, handler HandlerFunc) *Route {
	return g.Route(http.MethodPatch, path, handler)
}

// HEAD registers a HEAD handler.
func (g *RouterGroup) HEAD(path string, handler HandlerFunc) *Route {
	return g.Route(http.MethodHead, path, handler)
}

// OPTIONS registers an OPTIONS handler.
func (g *RouterGroup) OPTIONS(path string, handler HandlerFunc) *Route {
	return g.Route(http.MethodOptions, path, handler)
}

// Any registers a handler for all methods on the given path (no method token in
// the ServeMux pattern). Mirrors router.RouterGroup[T].Any.
func (g *RouterGroup) Any(path string, handler HandlerFunc) *Route {
	return g.Route("", path, handler)
}

// Router is the top-level HTTP router. It embeds the root *RouterGroup, so
// router.GET(...), router.BindFunc(...), router.Group(...) all work directly —
// matching the PocketBase Router[T] surface (se.Router.GET / se.Router.BindFunc
// / se.Router.Group).
//
// Build a net/http handler with BuildMux (or hand the Router straight to
// NewServer, which calls it).
type Router struct {
	*RouterGroup

	routes    []*Route
	leafByKey map[leafRouteKey]*Route
	// notFound is invoked when no route matches. Defaults to a standardized
	// 404 envelope.
	notFound HandlerFunc
	// methodNotAllowed is invoked when the path matches but the method does
	// not. Defaults to a standardized 405 envelope.
	methodNotAllowed HandlerFunc

	muxMu         sync.RWMutex
	muxVersion    uint64
	cachedVersion uint64
	cachedMux     *http.ServeMux
}

// NewRouter creates an empty Router with a root group.
func NewRouter() *Router {
	r := &Router{
		leafByKey: make(map[leafRouteKey]*Route),
	}
	r.RouterGroup = &RouterGroup{router: r}
	r.notFound = defaultNotFound
	r.methodNotAllowed = defaultMethodNotAllowed
	return r
}

func (r *Router) invalidateMux() {
	r.muxMu.Lock()
	r.muxVersion++
	r.cachedMux = nil
	r.muxMu.Unlock()
}

// SetNotFound overrides the no-route-matched handler.
func (r *Router) SetNotFound(h HandlerFunc) {
	r.notFound = h
	r.invalidateMux()
}

// SetMethodNotAllowed overrides the wrong-method handler.
func (r *Router) SetMethodNotAllowed(h HandlerFunc) {
	r.methodNotAllowed = h
	r.invalidateMux()
}

// BuildMux assembles a *http.ServeMux from the registered routes.
//
// Each route is registered under a Go 1.22 method+path pattern
// ("GET /api/v1/agents/{id}"), so r.PathValue("id") works in handlers. The
// route's inherited group middleware plus its route-scoped middleware are
// composed into the per-request chain consumed by Event.Next().
//
// A single outer catch-all translates ServeMux route misses into the
// standardized 404/405 envelopes without registering competing wildcard
// fallbacks.
func (r *Router) BuildMux() *http.ServeMux {
	routes := http.NewServeMux()

	for _, rt := range r.routes {
		rt := rt

		pattern := rt.path
		if rt.method != "" {
			pattern = rt.method + " " + rt.path
		}

		chain := rt.middlewares
		handler := rt.handler

		routes.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
			r.dispatch(w, req, chain, handler)
		})
	}

	// Let the inner ServeMux determine whether an empty match is a 404 or 405,
	// then render that result through the router-level handlers. Keeping the
	// catch-all outside the route mux preserves ServeMux's method detection even
	// when wildcard route shapes overlap.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		handler, pattern := routes.Handler(req)
		if pattern != "" {
			routes.ServeHTTP(w, req)
			return
		}

		probe := &statusProbe{header: make(http.Header)}
		handler.ServeHTTP(probe, req)
		switch probe.status {
		case http.StatusMethodNotAllowed:
			r.dispatch(w, req, r.middlewares, r.methodNotAllowed)
		case http.StatusNotFound:
			r.dispatch(w, req, r.middlewares, r.notFound)
		default:
			routes.ServeHTTP(w, req)
		}
	})

	return mux
}

type statusProbe struct {
	header http.Header
	status int
}

func (p *statusProbe) Header() http.Header { return p.header }

func (p *statusProbe) WriteHeader(status int) { p.status = status }

func (p *statusProbe) Write(body []byte) (int, error) {
	if p.status == 0 {
		p.status = http.StatusOK
	}
	return len(body), nil
}

// dispatch builds the Event, composes the middleware chain in front of the leaf
// handler, and runs it. The chain is [middleware..., handler] driven by
// Event.Next(); any error returned bubbles up and is rendered as an envelope.
func (r *Router) dispatch(w http.ResponseWriter, req *http.Request, chain []MiddlewareFunc, handler HandlerFunc) {
	e := &Event{
		Response: w,
		Request:  req,
		Auth:     authFromContext(req.Context()),
		chain:    chain,
		index:    0,
		final:    handler,
	}
	if err := e.Next(); err != nil {
		renderError(e, err)
	}
}

// ServeHTTP lets a Router be used directly as an http.Handler.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.muxMu.RLock()
	mux := r.cachedMux
	version := r.muxVersion
	cachedVer := r.cachedVersion
	r.muxMu.RUnlock()
	if mux == nil || cachedVer != version {
		built := r.BuildMux()
		r.muxMu.Lock()
		if r.muxVersion == version {
			r.cachedMux = built
			r.cachedVersion = version
		}
		mux = built
		r.muxMu.Unlock()
	}
	mux.ServeHTTP(w, req)
}

// joinPath concatenates URL path segments, collapsing duplicate slashes and
// preserving a single leading slash.
func joinPath(base, p string) string {
	switch {
	case base == "" && p == "":
		return ""
	case base == "":
		return ensureLeadingSlash(p)
	case p == "":
		return ensureLeadingSlash(base)
	}
	b := strings.TrimRight(base, "/")
	s := strings.TrimLeft(p, "/")
	if b == "" {
		return "/" + s
	}
	return ensureLeadingSlash(b) + "/" + s
}

func ensureLeadingSlash(p string) string {
	if p == "" || strings.HasPrefix(p, "/") {
		return p
	}
	return "/" + p
}

// LeafHandler returns the handler registered for method and a path template,
// together with the registered path pattern. Wildcard segments match by
// position, so "/stacks/{stackId}" finds a route registered as "/stacks/{id}".
// The handler is the bare leaf: none of the router or group middleware runs.
// Callers that invoke it must already hold a verified request context: the
// process-wide chain bound on the root group ran on that caller's own request.
func (r *Router) LeafHandler(method, template string) (HandlerFunc, string, bool) {
	method = strings.ToUpper(strings.TrimSpace(method))
	want := pathShape(template)
	rt, ok := r.leafByKey[leafRouteKey{method: method, shape: want}]
	if !ok {
		return nil, "", false
	}
	// Route- or group-bound middleware may carry authorization that a
	// bare handler call would skip, so such routes are never exposed
	// as leaf handlers (fail closed). The root group's chain every
	// route inherits is not one of them.
	if len(rt.middlewares) > rt.global {
		return nil, "", false
	}
	return rt.handler, rt.path, true
}

// pathShape replaces every wildcard segment with "{}" so templates compare by
// structure rather than wildcard names.
func pathShape(p string) string {
	if strings.IndexByte(p, '{') < 0 {
		return p
	}
	var b strings.Builder
	b.Grow(len(p))
	rest := p
	first := true
	for {
		segment, next, hasSlash := strings.Cut(rest, "/")
		if !first {
			b.WriteByte('/')
		}
		first = false
		if len(segment) >= 2 && segment[0] == '{' && segment[len(segment)-1] == '}' {
			b.WriteString("{}")
		} else {
			b.WriteString(segment)
		}
		if !hasSlash {
			break
		}
		rest = next
	}
	return b.String()
}

// Invoke runs one leaf handler without any middleware and renders a returned
// error exactly like the router does. auth nil derives the principal from the
// request context.
func Invoke(w http.ResponseWriter, req *http.Request, auth *Principal, handler HandlerFunc) {
	if auth == nil {
		auth = authFromContext(req.Context())
	}
	e := &Event{Response: w, Request: req, Auth: auth, final: handler}
	if err := e.Next(); err != nil {
		renderError(e, err)
	}
}
