package edgeauth

import (
	"crypto/hmac"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/internal/hmacpool"
)

// verifyReceivedEnvelope accepts one received request: its signature, then the
// body the nonce binds, then the single use of that nonce. The body comes
// before the claim, so a swapped body does not use up the nonce of the genuine
// request.
func verifyReceivedEnvelope(r *http.Request, cfg Config) error {
	if err := verifyEdgeSignature(r, cfg); err != nil {
		return err
	}
	nonce := headerTrimmed(r.Header, canonHeaderEdgeNonce)
	if !cfg.BodyAlreadyVerified {
		if err := verifyBoundEdgeBody(r, nonce); err != nil {
			return err
		}
	}
	if cfg.ReplayGuard != nil && cfg.ReplayGuard.Seen(r.Context(), headerTrimmed(r.Header, canonHeaderEdgeKeyID), nonce) {
		return ErrEdgeNonceReplayed
	}
	return nil
}

func hasExpectedServices(allowed []string) bool {
	for _, service := range allowed {
		if strings.TrimSpace(service) != "" {
			return true
		}
	}
	return false
}

// expectedServiceAllowed reports whether the signed service is one of the
// non-blank allowed names. An empty allow list admits every service.
func expectedServiceAllowed(allowed []string, signed string) bool {
	if !hasExpectedServices(allowed) {
		return true
	}
	signed = strings.TrimSpace(signed)
	for _, service := range allowed {
		if service = strings.TrimSpace(service); service != "" && service == signed {
			return true
		}
	}
	return false
}

// edgeSignatureVersionFromHeader returns the supported signature version encoded
// in the "<version>=<sig>" header. Older versions stay accepted during the
// staged rollout; origins separately decide which protected fields they need.
func edgeSignatureVersionFromHeader(signature string) (string, error) {
	switch {
	case strings.HasPrefix(signature, EdgeSignatureVersionV9+"="):
		return EdgeSignatureVersionV9, nil
	case strings.HasPrefix(signature, EdgeSignatureVersionV7+"="):
		return EdgeSignatureVersionV7, nil
	case strings.HasPrefix(signature, EdgeSignatureVersionV5+"="):
		return EdgeSignatureVersionV5, nil
	case strings.HasPrefix(signature, EdgeSignatureVersionV4+"="):
		return EdgeSignatureVersionV4, nil
	case strings.HasPrefix(signature, edgeSignatureVersionV2+"="):
		return edgeSignatureVersionV2, nil
	case strings.HasPrefix(signature, edgeSignatureVersion+"="):
		return edgeSignatureVersion, nil
	default:
		return "", fmt.Errorf("edge_signature_version_invalid")
	}
}

// buildSignaturePayload reconstructs the edge-signature payload for the given
// signature version. v1 binds identity + route headers; v2 additionally binds
// entitlements and knowledge tier; v4 additionally binds the verified issuer,
// OAuth client, and client-registration-derived product/workload context. v5
// additionally binds the selected resource scope. v7 additionally binds the
// principal/agent attestation and the step-up facts; its issuer may be empty,
// as in the Gateway's v6. v9 appends the email_verified value after the v7
// fields, immediately before timestamp and nonce. The field order must match the Cloudflare edge signer
// (kombify-Gateway/cloudflare-edge/src/edge-signature.ts).
func buildSignaturePayload(version, method, signedPath, keyID string, r *http.Request, timestamp, nonce string) string {
	h := r.Header
	bindsStepUp := version == EdgeSignatureVersionV7 || version == EdgeSignatureVersionV9
	bindsIssuer := version == EdgeSignatureVersionV4 || version == EdgeSignatureVersionV5 || bindsStepUp
	bindsEntitlements := version == edgeSignatureVersionV2 || bindsIssuer

	var b strings.Builder
	b.Grow(384)
	b.WriteString(version)
	b.WriteByte('\n')
	b.WriteString(keyID)
	b.WriteByte('\n')
	b.WriteString(upperMethod(method))
	b.WriteByte('\n')
	b.WriteString(signedPath)
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderEdgeAuth))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderEdgeService))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderPublicPrefix))
	if bindsIssuer {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserIssuer))
	}
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserID))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderOrgID))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserEmail))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserTier))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserRoles))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserScope))
	if bindsEntitlements {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderEntitlements))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderKnowledgeTier))
	}
	if bindsIssuer {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderClientID))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderProductID))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAIWorkload))
	}
	if version == EdgeSignatureVersionV5 || bindsStepUp {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderResourceScope))
	}
	if bindsStepUp {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderPrincipalType))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAgentID))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAgentClass))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAgentPerimeter))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAgentPolicy))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserAMR))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserACR))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserAuthTime))
	}
	if version == EdgeSignatureVersionV9 {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserEmailVerified))
	}
	b.WriteByte('\n')
	b.WriteString(timestamp)
	b.WriteByte('\n')
	b.WriteString(nonce)
	return b.String()
}

// AIContextBoundBySignature reports whether the request's already-verified
// edge envelope cryptographically covers client, product, and workload. It is
// a version capability check, not independent authentication proof, and must
// only be used after Middleware has accepted the request.
func AIContextBoundBySignature(r *http.Request) bool {
	signature := headerTrimmed(r.Header, canonHeaderEdgeSignature)
	return strings.HasPrefix(signature, EdgeSignatureVersionV4+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV5+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV7+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV9+"=")
}

// AIResourceContextBoundBySignature reports whether the already-verified edge
// envelope also covers the resource scope. Call it only after Middleware has
// accepted the request.
func AIResourceContextBoundBySignature(r *http.Request) bool {
	signature := headerTrimmed(r.Header, canonHeaderEdgeSignature)
	return strings.HasPrefix(signature, EdgeSignatureVersionV5+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV7+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV9+"=")
}

func signPayload(secret, payload string) string {
	sum := hmacpool.For(secret).Sum(payload)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// verifyHMACPayload checks presented against base64url(HMAC-SHA256(secret, payload))
// in constant time without heap-allocating the encoded signature strings.
func verifyHMACPayload(secret, payload, presented string) bool {
	const encodedHMACLen = 43 // base64.RawURLEncoding.EncodedLen(sha256.Size)
	if len(presented) != encodedHMACLen {
		return false
	}
	var expectedBuf [encodedHMACLen]byte
	var presentedBuf [encodedHMACLen]byte
	sum := hmacpool.For(secret).Sum(payload)
	base64.RawURLEncoding.Encode(expectedBuf[:], sum[:])
	copy(presentedBuf[:], presented)
	return hmac.Equal(presentedBuf[:], expectedBuf[:])
}

// signedPathMatches reports whether signed equals the request's escaped path
// ("/" when empty) followed by "?" and the raw query when one is present. It
// compares in place instead of concatenating the expected value.
func signedPathMatches(r *http.Request, signed string) bool {
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	query := r.URL.RawQuery
	if query == "" {
		return signed == path
	}
	return len(signed) == len(path)+1+len(query) &&
		signed[:len(path)] == path &&
		signed[len(path)] == '?' &&
		signed[len(path)+1:] == query
}

func validateTimestamp(raw string, window time.Duration) error {
	return validateTimestampAt(raw, window, time.Now())
}

func validateTimestampAt(raw string, window time.Duration, now time.Time) error {
	if window <= 0 {
		window = defaultSignatureWindow
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("edge_signature_timestamp_invalid")
	}
	ts := time.Unix(seconds, 0)
	if ts.Before(now.Add(-window)) || ts.After(now.Add(window)) {
		return fmt.Errorf("edge_signature_timestamp_out_of_window")
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func isSupportedEdgeAuthValue(value string) bool {
	return strings.EqualFold(value, EdgeAuthValueJWT) || strings.EqualFold(value, EdgeAuthValueAPIKey) ||
		strings.EqualFold(value, EdgeAuthValueServiceAuth)
}

func hasUnsignedIdentityHeaders(r *http.Request) bool {
	h := r.Header
	for _, header := range unsignedIdentityCanonHeaders {
		if headerTrimmed(h, header) != "" {
			return true
		}
	}
	return false
}
