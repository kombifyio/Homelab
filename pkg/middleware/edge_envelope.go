package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"

	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// VerifiedEdgeEnvelope carries the original signed Gateway request. It is not
// an identity or a reconstructed decision. Receivers must rerun the canonical
// middleware; decoding this wire object grants nothing.
type VerifiedEdgeEnvelope struct {
	Method     string      `json:"method"`
	RequestURI string      `json:"request_uri"`
	Header     http.Header `json:"header"`
}
type verifiedEdgeEnvelopeKey struct{}

func cloneEdgeEnvelope(r *http.Request) *VerifiedEdgeEnvelope {
	capHint := len(r.Header)
	if capHint > 20 {
		capHint = 20
	}
	header := make(http.Header, capHint)
	for name, values := range r.Header {
		if isEdgeEnvelopeHeader(name) {
			copied := make([]string, len(values))
			copy(copied, values)
			header[name] = copied
		}
	}
	return &VerifiedEdgeEnvelope{Method: r.Method, RequestURI: r.URL.RequestURI(), Header: header}
}

func isEdgeEnvelopeHeader(name string) bool {
	if hasASCIIFoldPrefix(name, "x-kombify-") {
		return !strings.EqualFold(name, "x-kombify-service-auth")
	}
	return hasASCIIFoldPrefix(name, "x-user-") ||
		strings.EqualFold(name, "x-org-id") ||
		strings.EqualFold(name, "x-request-id")
}

func hasASCIIFoldPrefix(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerPrefix[i] {
			return false
		}
	}
	return true
}

// VerifiedEdgeEnvelopeFromContext returns a detached copy only from the
// successful signed branch of EdgeIdentityMiddlewareWithConfig.
func VerifiedEdgeEnvelopeFromContext(ctx context.Context) *VerifiedEdgeEnvelope {
	if ctx == nil {
		return nil
	}
	envelope, _ := ctx.Value(verifiedEdgeEnvelopeKey{}).(*VerifiedEdgeEnvelope)
	if envelope == nil {
		return nil
	}
	out := *envelope
	out.Header = envelope.Header.Clone()
	return &out
}

// ReverifyEdgeEnvelope invokes the existing middleware, including the common
// identity nonce guard, decision sealing, signed entitlements and profile.
// Neither service authentication nor legacy shared-secret trust can enter it.
func ReverifyEdgeEnvelope(envelope *VerifiedEdgeEnvelope, cfg *config.Config) (context.Context, error) {
	if envelope == nil || cfg == nil || !cfg.DeploymentMode.IsSaaS() || !strings.HasPrefix(envelope.RequestURI, "/") || strings.HasPrefix(envelope.RequestURI, "//") {
		return nil, errors.New("signed Gateway envelope required")
	}
	// The envelope carries headers only. Its body belongs to the process that
	// received the request, so this path alone says so (bodyVerifiedOnReceipt).
	r, err := http.NewRequestWithContext(context.Background(), envelope.Method, "https://gateway.invalid"+envelope.RequestURI, nil)
	if err != nil {
		return nil, err
	}
	r.Header = envelope.Header.Clone()
	// Reapply the same positive header projection even for an untrusted wire.
	r.Header = cloneEdgeEnvelope(r).Header
	recorder := httptest.NewRecorder()
	e := &httpx.Event{Request: r, Response: recorder}
	identity := edgeIdentityConfigFrom(cfg, localEdgeReplayGuard)
	identity.bodyVerifiedOnReceipt = true
	if err := edgeIdentityMiddleware(identity)(e); err != nil {
		return nil, err
	}
	if recorder.Code == http.StatusServiceUnavailable && recorder.Header().Get(commonedgeauth.HeaderErrorCode) == commonedgeauth.ErrorCodeEdgeHopUnverifiable {
		return nil, &edgeSignatureRejection{status: recorder.Code, reason: commonedgeauth.ErrorCodeEdgeHopUnverifiable, hopFault: true}
	}
	if !IsEdgeAuthenticated(e.Request.Context()) || VerifiedEdgeEnvelopeFromContext(e.Request.Context()) == nil {
		return nil, errors.New("gateway envelope rejected")
	}
	return e.Request.Context(), nil
}
