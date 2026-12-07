package androidreadiness

import (
	"bytes"
	"context"
	"errors"
	"time"
)

// Verifier must validate the Android certificate chain and revocation status
// against trusted roots before returning claims. Callers must never construct
// claims from unverified client JSON.
type Verifier interface {
	Verify(context.Context, []byte) (Claims, error)
}
type Claims struct {
	Challenge     []byte
	PublicKey     []byte
	Package       string
	SigningDigest []byte
	BootState     string
	DeviceLocked  bool
	SecurityLevel string
	OSPatch       time.Time
	VendorPatch   time.Time
}
type Admission struct {
	Evidence                 []byte
	Challenge                []byte
	DPoPPublicKey            []byte
	Package                  string
	SigningDigest            []byte
	LocalOnly                bool
	RevocationListObservedAt time.Time
	RevocationListMaxAge     time.Duration
}

type Trust struct{ status string }

// VerifyAdmission validates bindings and the common U2-U6 trust floor. A
// trusted verifier must establish certificate and revocation-list validity.
func VerifyAdmission(ctx context.Context, verifier Verifier, a Admission, now time.Time) (Trust, error) {
	deny := func() (Trust, error) { return Trust{}, errors.New("androidreadiness: attestation admission denied") }
	if verifier == nil || len(a.Evidence) == 0 || len(a.Challenge) == 0 || len(a.DPoPPublicKey) == 0 || a.Package == "" || len(a.SigningDigest) == 0 {
		return deny()
	}
	if a.LocalOnly && (a.RevocationListMaxAge <= 0 || a.RevocationListObservedAt.IsZero() || a.RevocationListObservedAt.After(now) || now.Sub(a.RevocationListObservedAt) > a.RevocationListMaxAge) {
		return deny()
	}
	c, err := verifier.Verify(ctx, a.Evidence)
	if err != nil || !bytes.Equal(c.Challenge, a.Challenge) || !bytes.Equal(c.PublicKey, a.DPoPPublicKey) || c.Package != a.Package || !bytes.Equal(c.SigningDigest, a.SigningDigest) || c.BootState != "verified" || !c.DeviceLocked || (c.SecurityLevel != "tee" && c.SecurityLevel != "strongbox") || c.OSPatch.IsZero() {
		return deny()
	}
	patch := c.OSPatch
	if !c.VendorPatch.IsZero() && c.VendorPatch.Before(patch) {
		patch = c.VendorPatch
	}
	if patch.After(now) || now.Sub(patch) > 180*24*time.Hour {
		return deny()
	}
	if now.Sub(patch) > 90*24*time.Hour {
		return Trust{status: "warning"}, nil
	}
	return Trust{status: "pass"}, nil
}
