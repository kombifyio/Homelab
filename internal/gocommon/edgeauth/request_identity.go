package edgeauth

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
)

// extractIdentity builds an Identity from the edge-injected request headers.
func extractIdentity(r *http.Request) *identity.Identity {
	h := r.Header
	id := &identity.Identity{
		UserID: headerTrimmed(h, canonHeaderUserID),
		OrgID:  headerTrimmed(h, canonHeaderOrgID),
		Email:  headerTrimmed(h, canonHeaderUserEmail),
		Tier:   headerTrimmed(h, canonHeaderUserTier),
	}
	if rolesHeader := headerTrimmed(h, canonHeaderUserRoles); rolesHeader != "" {
		id.Roles = splitCommaTrimmed(rolesHeader)
	}
	return id
}

func splitCommaTrimmed(s string) []string {
	n := strings.Count(s, ",") + 1
	out := make([]string, 0, n)
	for s != "" {
		var part string
		part, s, _ = strings.Cut(s, ",")
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// IsEdgeAuthenticated reports whether the request carries a supported
// Cloudflare Edge Router identity marker. It does not verify the signature and
// must not be used as an authorization decision.
func IsEdgeAuthenticated(r *http.Request) bool {
	return isSupportedEdgeAuthValue(headerTrimmed(r.Header, canonHeaderEdgeAuth))
}

// StepUpClaims are the authentication facts a verified v7 envelope binds:
// the Auth0 `amr` values, the `acr` value and `auth_time`. A zero AuthTime
// means the token named none.
type StepUpClaims struct {
	AMR      []string
	ACR      string
	AuthTime time.Time
}

type stepUpContextKey struct{}

// validAuthTime checks the strict auth_time form shared with the TypeScript
// verifier: positive decimal Unix seconds (^[1-9][0-9]{0,15}$), no sign,
// spaces or leading zero.
func validAuthTime(raw string) bool {
	if len(raw) == 0 || len(raw) > 16 || raw[0] < '1' || raw[0] > '9' {
		return false
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return true
}

// StepUpFromContext returns the step-up claims Middleware attached after
// verifying a v7 envelope. Any other version, an unverified request or a
// disabled middleware yields ok=false: origins treat that as "no fresh
// multi-factor sign-in" and fail closed.
func StepUpFromContext(ctx context.Context) (StepUpClaims, bool) {
	if ctx == nil {
		return StepUpClaims{}, false
	}
	claims, ok := ctx.Value(stepUpContextKey{}).(StepUpClaims)
	if !ok {
		return StepUpClaims{}, false
	}
	claims.AMR = append([]string(nil), claims.AMR...)
	return claims, true
}

// stepUpClaimsFromVerifiedRequest reads the step-up headers of a request
// whose envelope already verified. Only v7 and v9 cover them; below v7 they
// are unsigned and ignored.
func stepUpClaimsFromVerifiedRequest(r *http.Request) (StepUpClaims, bool) {
	h := r.Header
	signature := headerTrimmed(h, canonHeaderEdgeSignature)
	if !strings.HasPrefix(signature, EdgeSignatureVersionV7+"=") &&
		!strings.HasPrefix(signature, EdgeSignatureVersionV9+"=") {
		return StepUpClaims{}, false
	}
	claims := StepUpClaims{ACR: headerTrimmed(h, canonHeaderUserACR)}
	if amr := headerGet(h, canonHeaderUserAMR); amr != "" {
		claims.AMR = splitCommaTrimmed(amr)
	}
	if raw := headerGet(h, canonHeaderUserAuthTime); validAuthTime(raw) {
		seconds, _ := strconv.ParseInt(raw, 10, 64)
		claims.AuthTime = time.Unix(seconds, 0).UTC()
	}
	return claims, true
}

// emailVerifiedFromVerifiedRequest reports the email_verified fact of a request
// whose envelope already verified. It is true only for a v9 envelope that
// signs exactly EmailVerifiedTrue together with a non-empty email; every other
// version or value fails closed to false.
func emailVerifiedFromVerifiedRequest(r *http.Request) bool {
	h := r.Header
	if !strings.HasPrefix(headerTrimmed(h, canonHeaderEdgeSignature), EdgeSignatureVersionV9+"=") {
		return false
	}
	return headerTrimmed(h, canonHeaderUserEmailVerified) == EmailVerifiedTrue &&
		headerTrimmed(h, canonHeaderUserEmail) != ""
}
