package androidreadiness

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"math/big"
	"testing"
	"time"
)

type verifier Claims

func (v verifier) Verify(context.Context, []byte) (Claims, error) { return Claims(v), nil }
func TestAdmissionBindingsAndPatch(t *testing.T) {
	now := time.Now().UTC()
	a := Admission{Evidence: []byte("cert"), Challenge: []byte("nonce"), DPoPPublicKey: []byte("key"), Package: "companion", SigningDigest: []byte("digest"), LocalOnly: true, RevocationListObservedAt: now, RevocationListMaxAge: time.Hour}
	c := Claims{Challenge: a.Challenge, PublicKey: a.DPoPPublicKey, Package: a.Package, SigningDigest: a.SigningDigest, BootState: "verified", DeviceLocked: true, SecurityLevel: "tee", OSPatch: now.Add(-time.Hour), VendorPatch: now.Add(-100 * 24 * time.Hour)}
	trust, err := VerifyAdmission(context.Background(), verifier(c), a, now)
	if err != nil || trust.status != "warning" {
		t.Fatalf("older vendor patch: %v %v", trust, err)
	}
	bad := c
	bad.PublicKey = []byte("other")
	if _, err = VerifyAdmission(context.Background(), verifier(bad), a, now); err == nil {
		t.Fatal("wrong key admitted")
	}
	bad = c
	bad.OSPatch = time.Time{}
	if _, err = VerifyAdmission(context.Background(), verifier(bad), a, now); err == nil {
		t.Fatal("missing patch admitted")
	}
	a.RevocationListObservedAt = now.Add(-2 * time.Hour)
	if _, err = VerifyAdmission(context.Background(), verifier(c), a, now); err == nil {
		t.Fatal("stale revocation list admitted")
	}
}
func TestBurnInPreventsAvailableCompute(t *testing.T) {
	now := time.Now()
	f := Facts{SchemaVersion: SchemaVersion, ObservedAt: now, API: Fact[int]{true, 34}, RAMBytes: Fact[int64]{true, 8_000_000_000}, FreeBytes: Fact[int64]{true, 16 << 30}, CoinstallVerified: Fact[bool]{true, true}}
	got := Evaluate(f, Trust{status: "pass"}, now).UseCases["U4"]
	if !got.Eligible || got.AvailableNow || got.Status != "provisional" {
		t.Fatalf("%+v", got)
	}
}

func TestX509AndroidAttestation(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	digest := sha256.Sum256([]byte("approved release signer"))
	challenge := make([]byte, 32)
	_, _ = rand.Read(challenge)
	for _, tc := range []struct {
		name                                                                                                         string
		level                                                                                                        int
		unlocked, wrongChallenge, untrusted, wrongSigner, wrongKey, expired, unverified, softwareKeymaster, imported bool
	}{
		{name: "valid TEE", level: 1}, {name: "valid StrongBox", level: 2},
		{name: "wrong challenge", level: 1, wrongChallenge: true}, {name: "unlocked bootloader", level: 1, unlocked: true},
		{name: "software only", level: 0}, {name: "untrusted root", level: 1, untrusted: true},
		{name: "wrong signer", level: 1, wrongSigner: true}, {name: "wrong DPoP key", level: 1, wrongKey: true},
		{name: "expired leaf", level: 1, expired: true}, {name: "unverified boot", level: 1, unverified: true},
		{name: "software keymaster", level: 1, softwareKeymaster: true}, {name: "imported key", level: 1, imported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			intermediateKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			makeCert := func(serial int64, ca bool) *x509.Certificate {
				return &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: tc.name}, NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: ca, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
			}
			root := makeCert(1, true)
			rootDER, err := x509.CreateCertificate(rand.Reader, root, root, &rootKey.PublicKey, rootKey)
			if err != nil {
				t.Fatal(err)
			}
			root, err = x509.ParseCertificate(rootDER)
			if err != nil {
				t.Fatal(err)
			}
			intermediate := makeCert(2, true)
			intermediateDER, err := x509.CreateCertificate(rand.Reader, intermediate, root, &intermediateKey.PublicKey, rootKey)
			if err != nil {
				t.Fatal(err)
			}
			intermediate, err = x509.ParseCertificate(intermediateDER)
			if err != nil {
				t.Fatal(err)
			}
			marshal := func(v any) []byte {
				b, err := asn1.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			tagged := func(tag int, v any) []byte {
				return marshal(asn1.RawValue{Class: 2, Tag: tag, IsCompound: true, Bytes: marshal(v)})
			}
			bootState := asn1.Enumerated(0)
			if tc.unverified {
				bootState = 2
			}
			origin := 0
			if tc.imported {
				origin = 2
			}
			tee := append(tagged(702, origin), tagged(704, rootOfTrust{[]byte("boot key"), !tc.unlocked, bootState, []byte("boot hash")})...)
			tee = append(tee, tagged(706, 202612)...)
			tee = append(tee, tagged(718, 20261201)...)
			tee = append(tee, tagged(719, 20261128)...)
			signer := digest[:]
			if tc.wrongSigner {
				bad := sha256.Sum256([]byte("debug signer"))
				signer = bad[:]
			}
			app := marshal(applicationID{[]attestationPackage{{[]byte("io.kombify.companion"), 1}}, [][]byte{signer}})
			nonce := challenge
			if tc.wrongChallenge {
				nonce = make([]byte, 32)
			}
			keymaster := tc.level
			if tc.softwareKeymaster {
				keymaster = 0
			}
			kd := keyDescription{4, asn1.Enumerated(tc.level), 41, asn1.Enumerated(keymaster), nonce, nil, asn1.RawValue{Tag: 16, IsCompound: true, Bytes: tagged(709, app)}, asn1.RawValue{Tag: 16, IsCompound: true, Bytes: tee}}
			leaf := makeCert(3, false)
			leaf.KeyUsage = x509.KeyUsageDigitalSignature
			if tc.expired {
				leaf.NotAfter = now.Add(-time.Hour)
			}
			leaf.ExtraExtensions = []pkix.Extension{{Id: androidKeyAttestationOID, Value: marshal(kd)}}
			leafDER, err := x509.CreateCertificate(rand.Reader, leaf, intermediate, &leafKey.PublicKey, intermediateKey)
			if err != nil {
				t.Fatal(err)
			}
			pool := x509.NewCertPool()
			if !tc.untrusted {
				pool.AddCert(root)
			}
			thumb, err := P256JWKThumbprint(&leafKey.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wrongKey {
				thumb = "other-key"
			}
			v := &X509AttestationVerifier{RootCAs: pool, Now: func() time.Time { return now }, Challenge: challenge, DPoPThumbprint: thumb, Package: "io.kombify.companion", SigningDigests: [][]byte{digest[:]}}
			evidence, err := json.Marshal([][]byte{leafDER, intermediateDER, rootDER})
			if err != nil {
				t.Fatal(err)
			}
			claims, err := v.Verify(context.Background(), evidence)
			valid := tc.name == "valid TEE" || tc.name == "valid StrongBox"
			if !valid {
				if err == nil {
					t.Fatal("invalid chain admitted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			expectedLevel := "tee"
			if tc.level == 2 {
				expectedLevel = "strongbox"
			}
			if claims.SecurityLevel != expectedLevel || !claims.VendorPatch.Equal(time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)) {
				t.Fatalf("unexpected claims %+v", claims)
			}
			admission := Admission{Evidence: evidence, Challenge: challenge, DPoPPublicKey: []byte(thumb), Package: v.Package, SigningDigest: digest[:]}
			trust, err := VerifyAdmission(context.Background(), v, admission, now)
			if err != nil || trust.status != "pass" {
				t.Fatalf("admission: %+v %v", trust, err)
			}
		})
	}
}
