package middleware

import (
	"compress/gzip"
	"io"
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
		for rest := header; ; {
			part, after, hasComma := strings.Cut(rest, ",")
			name, params, _ := strings.Cut(part, ";")
			name = strings.TrimSpace(name)
			if strings.EqualFold(name, "gzip") {
				return encodingAllowed(params)
			}
			if name == "*" {
				wildcard = encodingAllowed(params)
			}
			if !hasComma {
				break
			}
			rest = after
		}
	}
	return wildcard
}

func encodingAllowed(params string) bool {
	if params == "" {
		return true
	}
	for rest := params; ; {
		p, after, hasSemi := strings.Cut(rest, ";")
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
			weight, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return err == nil && weight > 0 && weight <= 1
		}
		if !hasSemi {
			break
		}
		rest = after
	}
	return true
}

func isCompressibleContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.TrimSpace(mediaType)
	if mediaType == "" {
		return false
	}
	// Stack-lowercase short media types to avoid heap allocation on every response.
	if len(mediaType) <= 64 {
		var buf [64]byte
		for i := 0; i < len(mediaType); i++ {
			c := mediaType[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[i] = c
		}
		lower := string(buf[:len(mediaType)])
		switch lower {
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
		return strings.HasSuffix(lower, "+json") || strings.HasSuffix(lower, "+xml")
	}
	return hasASCIIFoldSuffix(mediaType, "+json") || hasASCIIFoldSuffix(mediaType, "+xml")
}

func hasASCIIFoldSuffix(s, lowerSuffix string) bool {
	if len(s) < len(lowerSuffix) {
		return false
	}
	off := len(s) - len(lowerSuffix)
	for i := 0; i < len(lowerSuffix); i++ {
		c := s[off+i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerSuffix[i] {
			return false
		}
	}
	return true
}

func containsASCIIFold(s, lowerSub string) bool {
	if len(lowerSub) == 0 {
		return true
	}
	if len(s) < len(lowerSub) {
		return false
	}
	limit := len(s) - len(lowerSub)
	for i := 0; i <= limit; i++ {
		matched := true
		for j := 0; j < len(lowerSub); j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerSub[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func appendVaryHeader(h http.Header, value string) {
	for _, existing := range h.Values("Vary") {
		for rest := existing; ; {
			token, after, hasComma := strings.Cut(rest, ",")
			if strings.EqualFold(strings.TrimSpace(token), value) {
				return
			}
			if !hasComma {
				break
			}
			rest = after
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
	if cc := h.Get("Cache-Control"); cc != "" && containsASCIIFold(cc, "no-store") {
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
