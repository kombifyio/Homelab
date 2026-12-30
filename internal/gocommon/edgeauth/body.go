package edgeauth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
)

// The edge signature covers the nonce but not the body. The Gateway therefore
// states the body inside the nonce of a write:
//
//   - "<anything>.b1.<43 characters>": unpadded base64url SHA-256 of the raw
//     body bytes (an empty write binds the digest of zero bytes);
//   - "<anything>.s1": the Gateway says this body is not bound (streamed, or
//     larger than MaxBoundEdgeBodyBytes);
//   - neither: a read, or a Gateway that does not state bodies.
const (
	boundEdgeBodyMarker       = ".b1."
	boundEdgeBodyDigestLength = 43
	// MaxBoundEdgeBodyBytes is the largest body the Gateway binds. A bound
	// nonce on a larger body is refused.
	MaxBoundEdgeBodyBytes = 1 << 20
)

// ErrEdgeBodyMismatch means a correctly signed envelope arrived with another
// body than the one the Gateway signed it for.
var ErrEdgeBodyMismatch = errors.New("edge_signature_body_mismatch")

type restoredBody struct {
	io.Reader
	io.Closer
}

// verifyBoundEdgeBody compares the body with the digest inside a verified
// nonce. It buffers a bound body and hands the complete bytes back through
// r.Body, so a caller that passed a copy of its request must continue with the
// copy's Body.
//
// Middleware always calls it unless Config.BodyAlreadyVerified says that there is
// no body to compare. A request without a body states the digest of zero bytes.
func verifyBoundEdgeBody(r *http.Request, nonce string) error {
	marker := strings.LastIndex(nonce, boundEdgeBodyMarker)
	if marker < 0 {
		return nil
	}
	want := nonce[marker+len(boundEdgeBodyMarker):]
	if len(want) != boundEdgeBodyDigestLength {
		return ErrEdgeBodyMismatch
	}
	var body []byte
	if r.Body != nil {
		if r.ContentLength > MaxBoundEdgeBodyBytes {
			return ErrEdgeBodyMismatch
		}
		read, err := io.ReadAll(io.LimitReader(r.Body, MaxBoundEdgeBodyBytes+1))
		if err != nil || len(read) > MaxBoundEdgeBodyBytes {
			return ErrEdgeBodyMismatch
		}
		body = read
		r.Body = restoredBody{Reader: bytes.NewReader(body), Closer: r.Body}
	}
	digest := sha256.Sum256(body)
	if base64.RawURLEncoding.EncodeToString(digest[:]) != want {
		return ErrEdgeBodyMismatch
	}
	return nil
}
