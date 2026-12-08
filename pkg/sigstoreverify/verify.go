package sigstoreverify

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

const PinnedGitHubTrustedRootSHA256 = "6927a9dbde2d0e1023558eb3dde08a4acc84da862ee4ddb55a2f710ca9a17c60"

//go:embed sigstore-trusted-root.json
var trustedRoot []byte

//go:embed github-trusted-root.json
var githubTrustedRoot []byte

type Identity struct {
	Issuer        string
	SANRegexp     string
	Extensions    certificate.Extensions
	BuildTriggers []string
}

type Options struct {
	Identity              Identity
	TrustedRootJSON       []byte
	Material              root.TrustedMaterial
	GitHubPrivateInstance bool
	PredicateType         string
	SubjectName           string
}

type Verifier struct {
	inner         *verify.Verifier
	identity      verify.CertificateIdentity
	triggers      []string
	predicateType string
	subjectName   string
}

func New(opts Options) (*Verifier, error) {
	if opts.Identity.Issuer == "" || opts.Identity.SANRegexp == "" {
		return nil, errors.New("a signer needs an issuer and a subject pattern")
	}
	if _, err := regexp.Compile(opts.Identity.SANRegexp); err != nil {
		return nil, err
	}
	san, err := verify.NewSANMatcher("", opts.Identity.SANRegexp)
	if err != nil {
		return nil, err
	}
	issuer, err := verify.NewIssuerMatcher(opts.Identity.Issuer, "")
	if err != nil {
		return nil, err
	}
	identity, err := verify.NewCertificateIdentity(san, issuer, opts.Identity.Extensions)
	if err != nil {
		return nil, err
	}
	material := opts.Material
	if material == nil {
		rootJSON := opts.TrustedRootJSON
		if len(rootJSON) == 0 {
			if opts.GitHubPrivateInstance {
				trimmed := bytes.TrimSpace(githubTrustedRoot)
				sum := sha256.Sum256(trimmed)
				if hex.EncodeToString(sum[:]) != PinnedGitHubTrustedRootSHA256 {
					return nil, errors.New("embedded GitHub Sigstore trusted root digest mismatch")
				}
				rootJSON = trimmed
			} else {
				rootJSON = trustedRoot
			}
		}
		material, err = root.NewTrustedRootFromJSON(rootJSON)
		if err != nil {
			return nil, fmt.Errorf("load pinned Sigstore root: %w", err)
		}
	}
	var options []verify.VerifierOption
	if opts.GitHubPrivateInstance {
		// GitHub's private Sigstore instance authenticates signing time with RFC3161 TSA.
		options = []verify.VerifierOption{verify.WithSignedTimestamps(1)}
	} else {
		options = []verify.VerifierOption{verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1)}
		if opts.Material == nil {
			options = append(options, verify.WithSignedCertificateTimestamps(1))
		}
	}
	inner, err := verify.NewVerifier(material, options...)
	if err != nil {
		return nil, err
	}
	return &Verifier{
		inner:         inner,
		identity:      identity,
		triggers:      append([]string(nil), opts.Identity.BuildTriggers...),
		predicateType: opts.PredicateType,
		subjectName:   opts.SubjectName,
	}, nil
}

func (v *Verifier) Verify(raw, bundleJSON []byte) error {
	if len(bundleJSON) == 0 || len(bundleJSON) > 4<<20 {
		return errors.New("invalid signature bundle size")
	}
	digest := sha256.Sum256(raw)
	scanner := bufio.NewScanner(bytes.NewReader(bundleJSON))
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		entity := &bundle.Bundle{}
		if err := entity.UnmarshalJSON(line); err != nil {
			return errors.New("invalid signature bundle")
		}
		if v.VerifyDigest(entity, digest[:]) == nil {
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return errors.New("no signature bundle matched")
}

func (v *Verifier) VerifyDigest(entity verify.SignedEntity, digest []byte) error {
	result, err := v.inner.Verify(entity, verify.NewPolicy(verify.WithArtifactDigest("sha256", digest), verify.WithCertificateIdentity(v.identity)))
	if err != nil {
		return errors.New("signature verification failed")
	}
	if v.predicateType != "" {
		if result == nil || result.Statement == nil || result.Statement.GetPredicateType() != v.predicateType {
			return errors.New("attestation predicate type rejected")
		}
	}
	if v.subjectName != "" {
		if result == nil || result.Statement == nil {
			return errors.New("attestation statement missing")
		}
		digestHex := hex.EncodeToString(digest)
		matched := false
		for _, subject := range result.Statement.GetSubject() {
			if subject.GetName() == v.subjectName && subject.GetDigest()["sha256"] == digestHex {
				matched = true
				break
			}
		}
		if !matched {
			return errors.New("attestation subject rejected")
		}
	}
	if len(v.triggers) == 0 {
		return nil
	}
	if result == nil || result.Signature == nil || result.Signature.Certificate == nil {
		return errors.New("signature certificate missing")
	}
	for _, trigger := range v.triggers {
		if trigger == result.Signature.Certificate.BuildTrigger {
			return nil
		}
	}
	return errors.New("signer build trigger rejected")
}
