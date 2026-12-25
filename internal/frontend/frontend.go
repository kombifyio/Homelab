package frontend

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
)

// PublicRuntimeConfigNames are the public browser settings that differ between
// Preview and Stable. They are read from the serving process environment and
// injected into index.html, so one image serves every channel; the build
// (app/vite.config.ts) reads them from window.__HOMELAB_PUBLIC_CONFIG__.
var PublicRuntimeConfigNames = []string{
	"VITE_GATEWAY_API_BASE",
	"VITE_AUTH0_DOMAIN",
	"VITE_AUTH0_SPA_CLIENT_ID",
	"VITE_AUTH0_AUDIENCE",
}

// publicRuntimeConfigScript returns the inline script that publishes the
// public runtime config and, when given, the client bootstrap payload
// (app/src/lib/client/bootstrap.ts). json.Marshal escapes <, > and &, so a
// value cannot close the script element.
func publicRuntimeConfigScript(clientBootstrap []byte) []byte {
	values := make(map[string]string, len(PublicRuntimeConfigNames))
	for _, name := range PublicRuntimeConfigNames {
		values[name] = strings.TrimSpace(os.Getenv(name))
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil
	}
	script := "window.__HOMELAB_PUBLIC_CONFIG__=Object.freeze(" + string(encoded) + ");"
	if len(clientBootstrap) > 0 {
		script += "window.__HOMELAB_CLIENT_BOOTSTRAP__=" + string(clientBootstrap) + ";"
	}
	return []byte("<script>" + script + "</script>")
}

// withPublicRuntimeConfig places the config script first in <head>, ahead of
// every script that reads it.
func withPublicRuntimeConfig(body, clientBootstrap []byte) []byte {
	script := publicRuntimeConfigScript(clientBootstrap)
	marker := []byte("<head>")
	index := bytes.Index(body, marker)
	if script == nil || index < 0 {
		return body
	}
	at := index + len(marker)
	out := make([]byte, 0, len(body)+len(script))
	out = append(out, body[:at]...)
	out = append(out, script...)
	return append(out, body[at:]...)
}

// Handler serves the embedded web app. clientBootstrap is the JSON of the
// public client bootstrap payload, placed into every page document.
func Handler(clientBootstrap []byte) (http.Handler, bool) {
	content, ok := staticContent()
	if !ok {
		return nil, false
	}
	return &spaHandler{
		content:         content,
		files:           http.FileServer(http.FS(content)),
		clientBootstrap: clientBootstrap,
		etags:           make(map[string]string),
	}, true
}

type spaHandler struct {
	content         fs.FS
	files           http.Handler
	clientBootstrap []byte
	mu              sync.RWMutex
	etags           map[string]string
}

func (h *spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}

	cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if cleanPath == "." || cleanPath == "" || cleanPath == "index.html" {
		h.serveIndex(w, r)
		return
	}

	if fileExists(h.content, cleanPath) {
		w.Header().Add("Vary", "Accept-Encoding")
		if strings.HasPrefix(cleanPath, "_app/immutable/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if etag := h.etagFor(cleanPath); etag != "" {
			w.Header().Set("ETag", etag)
		}
		h.files.ServeHTTP(w, r)
		return
	}

	if path.Ext(cleanPath) == "" {
		h.serveIndex(w, r)
		return
	}

	http.NotFound(w, r)
}

func (h *spaHandler) etagFor(cleanPath string) string {
	h.mu.RLock()
	tag, ok := h.etags[cleanPath]
	h.mu.RUnlock()
	if ok {
		return tag
	}
	data, err := fs.ReadFile(h.content, cleanPath)
	if err != nil {
		return ""
	}
	tag = weakETag(data)
	h.mu.Lock()
	h.etags[cleanPath] = tag
	h.mu.Unlock()
	return tag
}

func weakETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `W/"` + hex.EncodeToString(sum[:16]) + `"`
}

func (h *spaHandler) serveIndex(w http.ResponseWriter, r *http.Request) {
	body, err := fs.ReadFile(h.content, "index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	body = withPublicRuntimeConfig(body, h.clientBootstrap)
	w.Header().Add("Vary", "Accept-Encoding")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	etag := weakETag(body)
	w.Header().Set("ETag", etag)
	for _, header := range r.Header.Values("If-None-Match") {
		for _, candidate := range strings.Split(header, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "*" || strings.TrimPrefix(candidate, "W/") == strings.TrimPrefix(etag, "W/") {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func fileExists(content fs.FS, name string) bool {
	info, err := fs.Stat(content, name)
	return err == nil && !info.IsDir()
}
