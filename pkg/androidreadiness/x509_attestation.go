package androidreadiness

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

var androidKeyAttestationOID = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17}
var ErrX509Attestation = errors.New("androidreadiness: Android key attestation rejected")

// X509AttestationVerifier verifies leaf-first DER chains carried as a JSON array
// of base64 certificates. Bindings come from server-side enrollment and challenge
// custody, never from unverified claims in the request.
type X509AttestationVerifier struct {
	RootCAs        *x509.CertPool
	Now            func() time.Time
	Challenge      []byte
	DPoPThumbprint string
	Package        string
	SigningDigests [][]byte
	// CheckRevocation, when configured, must fail closed on unavailable status.
	CheckRevocation func(context.Context, []*x509.Certificate) error
}

var _ Verifier = (*X509AttestationVerifier)(nil)

type keyDescription struct {
	AttestationVersion       int
	AttestationSecurityLevel asn1.Enumerated
	KeymasterVersion         int
	KeymasterSecurityLevel   asn1.Enumerated
	Challenge                []byte
	UniqueID                 []byte
	SoftwareEnforced         asn1.RawValue
	TEEEnforced              asn1.RawValue
}

type rootOfTrust struct {
	VerifiedBootKey   []byte
	DeviceLocked      bool
	VerifiedBootState asn1.Enumerated
	VerifiedBootHash  []byte `asn1:"optional"`
}
type attestationPackage struct {
	Name    []byte
	Version int64
}
type applicationID struct {
	Packages []attestationPackage `asn1:"set"`
	Digests  [][]byte             `asn1:"set"`
}

// P256JWKThumbprint returns the RFC 7638 SHA-256 thumbprint of a P-256 key.
func P256JWKThumbprint(key *ecdsa.PublicKey) (string, error) {
	//lint:ignore SA1019 (*ecdsa.PublicKey).Bytes panics on nil X/Y coordinates in Go 1.27
	if key == nil || key.Curve != elliptic.P256() || key.X == nil || key.Y == nil {
		return "", ErrX509Attestation
	}
	raw, err := key.Bytes()
	if err != nil || len(raw) != 65 || raw[0] != 0x04 {
		return "", ErrX509Attestation
	}
	x := base64.RawURLEncoding.EncodeToString(raw[1:33])
	y := base64.RawURLEncoding.EncodeToString(raw[33:65])
	canonical := fmt.Sprintf(`{"crv":"P-256","kty":"EC","x":"%s","y":"%s"}`, x, y)
	digest := sha256.Sum256([]byte(canonical))
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

func (v *X509AttestationVerifier) Verify(ctx context.Context, evidence []byte) (Claims, error) {
	deny := func() (Claims, error) { return Claims{}, ErrX509Attestation }
	if v == nil || v.RootCAs == nil || len(v.Challenge) != 32 || v.DPoPThumbprint == "" || v.Package == "" || len(v.SigningDigests) == 0 || len(evidence) > 256<<10 || ctx.Err() != nil {
		return deny()
	}
	var chain [][]byte
	if json.Unmarshal(evidence, &chain) != nil || len(chain) < 2 || len(chain) > 10 {
		return deny()
	}
	certs := make([]*x509.Certificate, 0, len(chain))
	for _, der := range chain {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return deny()
		}
		certs = append(certs, c)
	}
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	if _, err := certs[0].Verify(x509.VerifyOptions{Roots: v.RootCAs, Intermediates: intermediates, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return deny()
	}
	if v.CheckRevocation != nil && v.CheckRevocation(ctx, certs) != nil {
		return deny()
	}
	key, ok := certs[0].PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return deny()
	}
	thumb, err := P256JWKThumbprint(key)
	if err != nil || subtle.ConstantTimeCompare([]byte(thumb), []byte(v.DPoPThumbprint)) != 1 {
		return deny()
	}
	var ext []byte
	for _, e := range certs[0].Extensions {
		if e.Id.Equal(androidKeyAttestationOID) {
			if ext != nil {
				return deny()
			}
			ext = e.Value
		}
	}
	var kd keyDescription
	if !unmarshalExact(ext, &kd) || (kd.AttestationSecurityLevel != 1 && kd.AttestationSecurityLevel != 2) || (kd.KeymasterSecurityLevel != 1 && kd.KeymasterSecurityLevel != 2) || subtle.ConstantTimeCompare(kd.Challenge, v.Challenge) != 1 {
		return deny()
	}
	tee, err := authorizationFields(kd.TEEEnforced)
	if err != nil {
		return deny()
	}
	software, err := authorizationFields(kd.SoftwareEnforced)
	if err != nil {
		return deny()
	}
	var root rootOfTrust
	if !unmarshalExact(tee[704], &root) || !root.DeviceLocked || root.VerifiedBootState != 0 {
		return deny()
	}
	// Tag 702 (origin) in teeEnforced must be KM_ORIGIN_GENERATED (0); imported keys are refused.
	var origin int
	if !unmarshalExact(tee[702], &origin) || origin != 0 {
		return deny()
	}
	patch, err := parsePatch(tee[706], false)
	if err != nil {
		return deny()
	}
	vendor, err := optionalPatch(tee[718])
	if err != nil {
		return deny()
	}
	boot, err := optionalPatch(tee[719])
	if err != nil {
		return deny()
	}
	// Admission applies the oldest hardware-enforced patch, including boot firmware.
	if !boot.IsZero() && (vendor.IsZero() || boot.Before(vendor)) {
		vendor = boot
	}
	appDER := software[709]
	if len(tee[709]) > 0 {
		if len(appDER) > 0 {
			return deny()
		}
		appDER = tee[709]
	}
	var appOctets []byte
	var app applicationID
	if !unmarshalExact(appDER, &appOctets) || !unmarshalExact(appOctets, &app) || len(app.Packages) != 1 || string(app.Packages[0].Name) != v.Package || len(app.Digests) == 0 {
		return deny()
	}
	for _, digest := range app.Digests {
		approved := false
		for _, expected := range v.SigningDigests {
			if len(digest) == sha256.Size && subtle.ConstantTimeCompare(digest, expected) == 1 {
				approved = true
			}
		}
		if !approved {
			return deny()
		}
	}
	level := "tee"
	if kd.AttestationSecurityLevel == 2 && kd.KeymasterSecurityLevel == 2 {
		level = "strongbox"
	}
	return Claims{Challenge: kd.Challenge, PublicKey: []byte(thumb), Package: v.Package, SigningDigest: app.Digests[0], BootState: "verified", DeviceLocked: true, SecurityLevel: level, OSPatch: patch, VendorPatch: vendor}, nil
}

func unmarshalExact(der []byte, out any) bool {
	rest, err := asn1.Unmarshal(der, out)
	return err == nil && len(rest) == 0
}
func authorizationFields(value asn1.RawValue) (map[int][]byte, error) {
	if value.Class != 0 || value.Tag != asn1.TagSequence || !value.IsCompound {
		return nil, ErrX509Attestation
	}
	out := make(map[int][]byte)
	remaining := value.Bytes
	for len(remaining) > 0 {
		var field asn1.RawValue
		rest, err := asn1.Unmarshal(remaining, &field)
		if err != nil || field.Class != 2 || !field.IsCompound || len(field.Bytes) == 0 {
			return nil, ErrX509Attestation
		}
		if _, ok := out[field.Tag]; ok {
			return nil, ErrX509Attestation
		}
		out[field.Tag] = field.Bytes
		remaining = rest
	}
	return out, nil
}
func optionalPatch(der []byte) (time.Time, error) {
	if len(der) == 0 {
		return time.Time{}, nil
	}
	return parsePatch(der, true)
}
func parsePatch(der []byte, day bool) (time.Time, error) {
	var value int
	if !unmarshalExact(der, &value) {
		return time.Time{}, ErrX509Attestation
	}
	layout := "200601"
	width := 6
	if day {
		layout = "20060102"
		width = 8
	}
	encoded := strconv.Itoa(value)
	if len(encoded) != width {
		return time.Time{}, ErrX509Attestation
	}
	patch, err := time.Parse(layout, encoded)
	if err != nil {
		return time.Time{}, ErrX509Attestation
	}
	return patch, nil
}
