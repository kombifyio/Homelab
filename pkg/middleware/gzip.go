package middleware

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/pkg/httpx"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		return w
	},
}

// GzipMiddleware compresses compressible HTTP responses (SPA assets and JSON
// API responses) when the client advertises gzip support. Streaming SSE,
// upgrades, range requests, already-encoded bodies, and non-compressible types
// pass through untouched.
func GzipMiddleware(e *httpx.Event) error {
	if e == nil {
		return nil
	}
	if e.Request == nil || e.Response == nil {
		return e.Next()
	}
	if !requestAcceptsGzip(e.Request) {
		return e.Next()
	}
	orig := e.Response
	gw := &gzipResponseWriter{ResponseWriter: orig, head: e.Request.Method == http.MethodHead}
	e.Response = gw
	defer func() {
		gw.close()
		e.Response = orig
	}()
	return e.Next()
}

func requestAcceptsGzip(r *http.Request) bool {
	if r.Header.Get("Upgrade") != "" || r.Header.Get("Range") != "" {
		return false
	}
	var wildcard bool
	for _, header := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(header, ",") {
			name, params, _ := strings.Cut(part, ";")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "gzip":
				return encodingAllowed(params)
			case "*":
				wildcard = encodingAllowed(params)
			}
		}
	}
	return wildcard
}

func encodingAllowed(params string) bool {
	for _, p := range strings.Split(params, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		weight, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err == nil && weight > 0 && weight <= 1
	}
	return true
}

func isCompressibleContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(contentType, ";")[0])
	}
	mediaType = strings.ToLower(mediaType)
	switch mediaType {
	case "application/json",
		"application/wasm",
		"text/html",
		"text/css",
		"text/javascript",
		"application/javascript",
		"image/svg+xml",
		"text/plain",
		"application/xml",
		"text/xml":
		return true
	}
	return strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
}

func appendVaryHeader(h http.Header, value string) {
	for _, existing := range h.Values("Vary") {
		for _, token := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(token), value) {
				return
			}
		}
	}
	h.Add("Vary", value)
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	head        bool
	decided     bool
	compressing bool
}

func (w *gzipResponseWriter) decide(status int, sniff []byte) {
	if w.decided {
		return
	}
	w.decided = true
	if (status >= 100 && status < 200) || status == http.StatusNoContent || status == http.StatusNotModified {
		return
	}
	h := w.Header()
	if h.Get("Content-Encoding") != "" {
		return
	}
	if strings.Contains(strings.ToLower(h.Get("Cache-Control")), "no-store") {
		return
	}
	ct := h.Get("Content-Type")
	sniffed := false
	if ct == "" && len(sniff) > 0 {
		ct = http.DetectContentType(sniff)
		sniffed = true
	}
	if !isCompressibleContentType(ct) {
		return
	}
	if sniffed {
		h.Set("Content-Type", ct)
	}
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	h.Set("Content-Encoding", "gzip")
	appendVaryHeader(h, "Accept-Encoding")
	if w.head {
		return
	}
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
	w.compressing = true
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	w.decide(status, nil)
	w.ResponseWriter.WriteHeader(status)
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.decided {
		w.decide(http.StatusOK, p)
	}
	if w.compressing {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *gzipResponseWriter) Flush() {
	if !w.decided {
		w.decide(http.StatusOK, nil)
	}
	if w.compressing && w.gz != nil {
		_ = w.gz.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *gzipResponseWriter) close() {
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		gzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}
