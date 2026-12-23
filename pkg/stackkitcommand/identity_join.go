package stackkitcommand

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// One Authority across servers (homelab identity target §4, P2). Homelab
// carries the join of a further server to the homelab's Authority as closed
// hand-off steps through the pinned StackKits CLI: the join request on the
// joining server, the Owner's approval at the Authority (the Owner's passkey
// step-up in the Authority's Hub is the gate, Homelab cannot answer it),
// the install of the Authority-signed trust bundle, the registration of the
// joined server's sign-in client, its binding after Wallet host delivery and
// the homelab DNS zone. Every document is public or sealed; Homelab signs
// none of them.
const (
	// IdentityJoinCapability marks an agent whose StackKits CLI runs the
	// identity join steps.
	IdentityJoinCapability = "stackkit.identity-join.v1"
	// MinIdentityJoinRelease is the first StackKits release with the joined
	// core and the identity join steps.
	MinIdentityJoinRelease = "v0.56.5"

	HandoffIdentityJoinRequest    = "identity-join-request"
	HandoffIdentityJoinApprove    = "identity-join-approve"
	HandoffIdentityJoinInstall    = "identity-join-install"
	HandoffIdentityClientRegister = "identity-client-register"
	HandoffIdentityClientBind     = "identity-client-bind"
	HandoffIdentityZoneSite       = "identity-zone-site"
	HandoffIdentityZoneInstall    = "identity-zone-install"
	// HandoffIdentityJoinRenew re-signs a Modern Cloud member's identity
	// bundle at Home for the client key the Owner approved at join, for the
	// hostnames Home's plan now routes from the member (design 4.3, S1a).
	HandoffIdentityJoinRenew = "identity-join-renew"
	// HandoffIdentityJoinInstallRenewal installs that bundle on the member.
	HandoffIdentityJoinInstallRenewal = "identity-join-install-renewal"

	// IdentityJoinRequestInputSchema is the input of identity-join-request:
	// the root fingerprint the Owner read at the Authority and the hostnames.
	IdentityJoinRequestInputSchema = "homelab.identity-join-request-input/v1"
)

var (
	identityJoinRootPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// memberServerRefPattern is a Cloud member's joined-server reference
	// <stackId>/<nodeRef> (StackKits identity splitHomeMemberOwnerRef).
	memberServerRefPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}/[a-z][a-z0-9-]{0,62}$`)
	identityJoinHostnamePattern = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	identityJoinSchemas         = map[string]string{
		HandoffIdentityJoinApprove:    "stackkit.homelab-join-request/v1",
		HandoffIdentityJoinInstall:    "stackkit.homelab-trust-bundle/v1",
		HandoffIdentityClientRegister: "stackkit.homelab-oidc-client-request/v1",
		HandoffIdentityClientBind:     "stackkit.homelab-oidc-client-binding/v1",
		HandoffIdentityZoneInstall:    "stackkit.homelab-dns-zone/v1",
		// The renewal is a trust bundle of the same schema.
		HandoffIdentityJoinInstallRenewal: homeTrustBundleSchema,
	}
)

func init() {
	handoffSteps = append(handoffSteps,
		HandoffStep{Name: HandoffIdentityJoinRequest, NeedsDocument: true, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityJoinApprove, Authority: true, NeedsDocument: true, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityJoinInstall, NeedsDocument: true, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityClientRegister, Authority: true, NeedsDocument: true, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityClientBind, NeedsDocument: true},
		HandoffStep{Name: HandoffIdentityZoneSite, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityZoneInstall, NeedsDocument: true, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityJoinRenew, Authority: true, RefPattern: memberServerRefPattern, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityJoinInstallRenewal, NeedsDocument: true, ProducesDocument: true},
	)
}

// IsIdentityJoinStep reports a hand-off step of the identity join.
func IsIdentityJoinStep(step string) bool {
	switch step {
	case HandoffIdentityJoinRequest, HandoffIdentityJoinApprove, HandoffIdentityJoinInstall, HandoffIdentityClientRegister,
		HandoffIdentityClientBind, HandoffIdentityZoneSite, HandoffIdentityZoneInstall,
		HandoffIdentityJoinRenew, HandoffIdentityJoinInstallRenewal,
		HandoffIdentityAppRequest, HandoffIdentityAppRegister, HandoffIdentityAppBind,
		HandoffIdentityMemberJoinRequest, HandoffIdentityMemberJoinApprove, HandoffIdentityMemberJoinInstall:
		return true
	}
	return false
}

// IsMemberRenewalStep reports the two steps of a Modern Cloud member's
// identity bundle renewal. They ship with the inter-site link steps
// (StackKits S1a-2): the link release gate and the link capability apply to
// them as to every link step.
func IsMemberRenewalStep(step string) bool {
	return step == HandoffIdentityJoinRenew || step == HandoffIdentityJoinInstallRenewal
}

// IdentityJoinRequestInput is the identity-join-request document.
type IdentityJoinRequestInput struct {
	Schema        string   `json:"schema"`
	AuthorityRoot string   `json:"authorityRoot"`
	Hostnames     []string `json:"hostnames"`
}

// ParseIdentityJoinRequestInput decodes the request input strictly: a
// 64-hex root fingerprint and 1 to 32 sorted, unique lowercase hostnames.
func ParseIdentityJoinRequestInput(raw []byte) (IdentityJoinRequestInput, error) {
	var input IdentityJoinRequestInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF {
		return input, fmt.Errorf("identity join request input is not one strict JSON document")
	}
	if input.Schema != IdentityJoinRequestInputSchema || !identityJoinRootPattern.MatchString(input.AuthorityRoot) ||
		len(input.Hostnames) == 0 || len(input.Hostnames) > 32 || !slices.IsSorted(input.Hostnames) {
		return input, fmt.Errorf("identity join request input needs the Authority root fingerprint and 1 to 32 sorted hostnames")
	}
	for index, host := range input.Hostnames {
		if len(host) > 253 || !identityJoinHostnamePattern.MatchString(host) || (index > 0 && input.Hostnames[index-1] == host) {
			return input, fmt.Errorf("identity join request input names an invalid or repeated hostname")
		}
	}
	return input, nil
}

// validateIdentityJoinDocument checks the document of an identity join step
// before dispatch: the request input strictly, every other document by its
// schema. StackKits verifies each document's content and signatures itself.
func validateIdentityJoinDocument(step string, document []byte) error {
	if step == HandoffIdentityJoinRequest {
		_, err := ParseIdentityJoinRequestInput(document)
		return err
	}
	if step == HandoffIdentityAppRequest {
		_, err := ParseIdentityAppRequestInput(document)
		return err
	}
	want, ok := identityJoinSchemas[step]
	if !ok {
		return nil
	}
	var head struct {
		Schema string `json:"schema"`
	}
	if json.Unmarshal(document, &head) != nil || head.Schema != want {
		return fmt.Errorf("StackKit identity join step %s needs a %s document", step, want)
	}
	return nil
}

// IdentityJoinArgs renders one identity join step as the pinned CLI argv.
// file is the workspace-relative input document, out the workspace-relative
// file the step writes its document to (empty when it prints it).
func IdentityJoinArgs(command *agentpb.StackKitCommand, file, out string) ([]string, error) {
	if IsIdentityAppStep(command.HandoffStep) {
		return identityAppArgs(command.HandoffStep, command.HandoffDocument, file, out)
	}
	if IsIdentityMemberJoinStep(command.HandoffStep) {
		return identityMemberJoinArgs(command.HandoffStep, file, out)
	}
	switch command.HandoffStep {
	case HandoffIdentityJoinRequest:
		input, err := ParseIdentityJoinRequestInput(command.HandoffDocument)
		if err != nil {
			return nil, err
		}
		args := []string{"identity", "join", "request", "--authority-root", input.AuthorityRoot}
		for _, host := range input.Hostnames {
			args = append(args, "--hostname", host)
		}
		return append(args, "--out", out), nil
	case HandoffIdentityJoinApprove:
		return []string{"identity", "join", "approve", "--request", file, "--out", out}, nil
	case HandoffIdentityJoinInstall:
		return []string{"identity", "join", "install", "--bundle", file}, nil
	case HandoffIdentityClientRegister:
		return []string{"identity", "join", "client", "register", "--request", file, "--out", out}, nil
	case HandoffIdentityClientBind:
		return []string{"identity", "join", "client", "bind", "--binding", file}, nil
	case HandoffIdentityZoneSite:
		return []string{"identity", "join", "zone", "site"}, nil
	case HandoffIdentityZoneInstall:
		return []string{"identity", "join", "zone", "install", "--zone", file}, nil
	case HandoffIdentityJoinRenew:
		if !memberServerRefPattern.MatchString(command.HandoffRef) {
			return nil, fmt.Errorf("StackKit member server reference is invalid")
		}
		return []string{"identity", "join", "renew", "--server", command.HandoffRef, "--out", out}, nil
	case HandoffIdentityJoinInstallRenewal:
		return []string{"identity", "join", "install-renewal", "--bundle", file}, nil
	}
	return nil, fmt.Errorf("StackKit identity join step %q has no command", command.HandoffStep)
}

// IdentityJoinWritesFile reports a step whose CLI writes its document to
// --out instead of printing it.
func IdentityJoinWritesFile(step string) bool {
	switch step {
	case HandoffIdentityJoinRequest, HandoffIdentityJoinApprove, HandoffIdentityClientRegister, HandoffIdentityJoinRenew,
		HandoffIdentityAppRequest, HandoffIdentityAppRegister, HandoffIdentityMemberJoinRequest, HandoffIdentityMemberJoinApprove:
		return true
	}
	return false
}

// homeTrustBundleSchema is StackKits identity HomeTrustBundleSchema;
// memberRenewalOutcomeSchema and memberNotIdentityJoined are StackKits
// identity MemberRenewalOutcomeSchema and MemberRenewalNotIdentityJoined.
const (
	homeTrustBundleSchema       = "stackkit.homelab-trust-bundle/v1"
	memberRenewalOutcomeSchema  = "stackkit.homelab-member-renewal-outcome/v1"
	memberNotIdentityJoined     = "not-identity-joined"
	memberRenewalMaxLifetime    = 90 * 24 * time.Hour
	memberRenewalThumbprintSize = 43
)

// The closed field sets of a renewed member bundle (StackKits identity
// HomeTrustBundle). Optional names are omitted when empty.
var (
	memberBundleFields         = []string{"schema", "authoritySiteRef", "ownerRef", "ownerSubject", "rootCertificatePem", "ownerCertificatePem", "pocketId", "revokedSubjects", "deviceIssuer", "identityDomain", "verificationState", "server", "clientKeyThumbprint", "requestNonce", "intermediateCertificatePem", "issuedAt", "expiresAt", "signature"}
	memberBundleOptional       = []string{"identitySubdomainPrefix", "identitySignInHost", "authorityLanAddress"}
	memberBundleServerFields   = []string{"ownerRef", "siteRef", "nodeRef", "hostnames"}
	memberBundleServerOptional = []string{"lanAddress"}
	memberBundlePocketIDFields = []string{"issuer", "clientId", "subject", "keys"}
	memberBundleIssuerFields   = []string{"issuer", "audience", "keyId", "key"}
	memberBundleEd25519Fields  = []string{"use", "kty", "kid", "crv", "alg", "x"}
	memberBundleSignature      = []string{"ownerRef", "keyId", "value"}
	memberRenewalOutcomeFields = []string{"schema", "outcome", "server"}
	memberRenewalInstallFields = []string{"renewed", "outcome", "authoritySiteRef", "hostnames", "issuedAt", "expiresAt"}
	// publicJWKFields are the members of a public JSON Web Key; a private
	// member (d, p, q, dp, dq, qi, k) is never among them.
	publicJWKFields      = []string{"kty", "use", "key_ops", "alg", "kid", "x5u", "x5c", "x5t", "x5t#S256", "n", "e", "crv", "x", "y"}
	identityLabelPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	base64URLPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// MemberRenewal is what Homelab reads from a renewed member bundle: who it is
// for, the hostnames and its window. Home signed it; the member verifies the
// signature against the Home key it pinned at fleet join.
type MemberRenewal struct {
	OwnerRef  string
	NodeRef   string
	Hostnames []string
	IssuedAt  time.Time
	ExpiresAt time.Time
	// NotIdentityJoined: Home has not joined this member's identity yet, so
	// there is no bundle to renew and nothing to install.
	NotIdentityJoined bool
}

// MemberRenewalSites are the site references of the Modern plan: Home's
// Authority site and the Cloud member's site.
type MemberRenewalSites struct {
	Authority, Member string
}

// ParseMemberRenewal reads what identity-join-renew produced for ref
// (<stackId>/<nodeRef>): either StackKits' outcome document for a member Home
// has not joined yet, or the renewed trust bundle. The bundle is checked
// against its complete public schema, closed at every level, before Homelab
// relays it: the member's own server reference, site and node, no
// intermediate CA and no request nonce, PEM certificates, public keys only,
// 0 to 32 sorted hostnames and a UTC window of at most 90 days.
//
//nolint:gocyclo // one ordered list of independent refusals
func ParseMemberRenewal(ref string, sites MemberRenewalSites, document []byte) (MemberRenewal, error) {
	fail := func(format string, args ...any) (MemberRenewal, error) {
		return MemberRenewal{}, fmt.Errorf("the renewed member bundle "+format, args...)
	}
	cut := strings.LastIndex(ref, "/")
	if cut <= 0 || sites.Authority == "" || sites.Member == "" {
		return fail("has no member reference or sites to be checked against")
	}
	node := ref[cut+1:]
	// The bytes checked are the bytes relayed: a name given twice at any depth
	// could hide one value behind another.
	if err := rejectDuplicateJSONNames(document); err != nil {
		return fail("%v", err)
	}
	var head struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(document, &head); err != nil {
		return fail("is not JSON")
	}
	if head.Schema != memberRenewalOutcomeSchema {
		return parseMemberBundle("the renewed member bundle", ref, sites, document, "", "")
	}
	var outcome struct {
		Schema  string `json:"schema"`
		Outcome string `json:"outcome"`
		Server  string `json:"server"`
	}
	if err := decodeClosedJSON(document, memberRenewalOutcomeFields, &outcome); err != nil {
		return fail("outcome %v", err)
	}
	if outcome.Outcome != memberNotIdentityJoined || outcome.Server != ref {
		return fail("outcome is %q for %q, not %q for %s", outcome.Outcome, outcome.Server, memberNotIdentityJoined, ref)
	}
	return MemberRenewal{OwnerRef: ref, NodeRef: node, NotIdentityJoined: true}, nil
}

// parseMemberBundle checks a member trust bundle Home signed for ref against
// its complete public schema, closed at every level. requestNonce and
// clientKey bind the bundle of a first join to the member's request; a renewed
// bundle carries no nonce and names its key itself (both empty). The caller
// has refused duplicate names.
//
//nolint:gocyclo // one ordered list of independent refusals
func parseMemberBundle(label, ref string, sites MemberRenewalSites, document []byte, requestNonce, clientKey string) (MemberRenewal, error) {
	fail := func(format string, args ...any) (MemberRenewal, error) {
		return MemberRenewal{}, fmt.Errorf(label+" "+format, args...)
	}
	node := ref[strings.LastIndex(ref, "/")+1:]
	var wire struct {
		Schema                     string          `json:"schema"`
		AuthoritySiteRef           string          `json:"authoritySiteRef"`
		OwnerRef                   string          `json:"ownerRef"`
		OwnerSubject               string          `json:"ownerSubject"`
		RootCertificatePEM         string          `json:"rootCertificatePem"`
		OwnerCertificatePEM        string          `json:"ownerCertificatePem"`
		PocketID                   json.RawMessage `json:"pocketId"`
		RevokedSubjects            []string        `json:"revokedSubjects"`
		DeviceIssuer               json.RawMessage `json:"deviceIssuer"`
		IdentityDomain             string          `json:"identityDomain"`
		IdentitySubdomainPrefix    string          `json:"identitySubdomainPrefix"`
		IdentitySignInHost         string          `json:"identitySignInHost"`
		AuthorityLANAddress        string          `json:"authorityLanAddress"`
		VerificationState          string          `json:"verificationState"`
		Server                     json.RawMessage `json:"server"`
		ClientKeyThumbprint        string          `json:"clientKeyThumbprint"`
		RequestNonce               string          `json:"requestNonce"`
		IntermediateCertificatePEM string          `json:"intermediateCertificatePem"`
		IssuedAt                   string          `json:"issuedAt"`
		ExpiresAt                  string          `json:"expiresAt"`
		Signature                  json.RawMessage `json:"signature"`
	}
	if err := decodeClosedJSONOptional(document, memberBundleFields, memberBundleOptional, &wire); err != nil {
		return fail("%v", err)
	}
	var server struct {
		OwnerRef   string   `json:"ownerRef"`
		SiteRef    string   `json:"siteRef"`
		NodeRef    string   `json:"nodeRef"`
		Hostnames  []string `json:"hostnames"`
		LANAddress string   `json:"lanAddress"`
	}
	if err := decodeClosedJSONOptional(wire.Server, memberBundleServerFields, memberBundleServerOptional, &server); err != nil {
		return fail("server %v", err)
	}
	var pocketID struct {
		Issuer   string          `json:"issuer"`
		ClientID string          `json:"clientId"`
		Subject  string          `json:"subject"`
		Keys     json.RawMessage `json:"keys"`
	}
	if err := decodeClosedJSON(wire.PocketID, memberBundlePocketIDFields, &pocketID); err != nil {
		return fail("Pocket ID pin %v", err)
	}
	var issuer struct {
		Issuer   string          `json:"issuer"`
		Audience string          `json:"audience"`
		KeyID    string          `json:"keyId"`
		Key      json.RawMessage `json:"key"`
	}
	if err := decodeClosedJSON(wire.DeviceIssuer, memberBundleIssuerFields, &issuer); err != nil {
		return fail("device issuer %v", err)
	}
	var signature struct {
		OwnerRef string `json:"ownerRef"`
		KeyID    string `json:"keyId"`
		Value    string `json:"value"`
	}
	if err := decodeClosedJSON(wire.Signature, memberBundleSignature, &signature); err != nil {
		return fail("signature %v", err)
	}
	issuedAt, issuedErr := time.Parse(time.RFC3339, wire.IssuedAt)
	expiresAt, expiresErr := time.Parse(time.RFC3339, wire.ExpiresAt)
	urnPrefix := "urn:stackkit:" + wire.AuthoritySiteRef + ":"
	switch {
	case wire.Schema != homeTrustBundleSchema:
		return fail("is not a %s document", homeTrustBundleSchema)
	case wire.AuthoritySiteRef != sites.Authority:
		return fail("names Authority site %q, not %q", wire.AuthoritySiteRef, sites.Authority)
	case server.OwnerRef != ref || server.NodeRef != node || server.SiteRef != sites.Member:
		return fail("is for another server or site than %s on %s", ref, sites.Member)
	case wire.IntermediateCertificatePEM != "":
		return fail("carries an intermediate CA")
	case wire.RequestNonce != requestNonce:
		return fail("does not answer the member's request")
	case clientKey != "" && wire.ClientKeyThumbprint != clientKey:
		return fail("is for another member key")
	case !plainToken(wire.OwnerRef) || !plainToken(wire.OwnerSubject) || !plainToken(wire.ClientKeyThumbprint) ||
		len(wire.ClientKeyThumbprint) != memberRenewalThumbprintSize || !base64URLPattern.MatchString(wire.ClientKeyThumbprint):
		return fail("names no Owner, Owner subject or client key thumbprint")
	case !singleCertificatePEM(wire.RootCertificatePEM) || !singleCertificatePEM(wire.OwnerCertificatePEM):
		return fail("carries a root or Owner certificate that is not one PEM certificate")
	case !identityJoinHostnamePattern.MatchString(wire.IdentityDomain) ||
		(wire.IdentitySubdomainPrefix != "" && !identityLabelPattern.MatchString(wire.IdentitySubdomainPrefix)) ||
		(wire.IdentitySignInHost != "" && !identityJoinHostnamePattern.MatchString(wire.IdentitySignInHost)):
		return fail("names an invalid identity domain")
	case wire.AuthorityLANAddress != "" && !canonicalAddress(wire.AuthorityLANAddress),
		server.LANAddress != "" && !canonicalAddress(server.LANAddress):
		return fail("names an invalid LAN address")
	case !httpsURL(wire.VerificationState) || !httpsURL(pocketID.Issuer):
		return fail("names a verification state or Pocket ID issuer that is not an https URL")
	case !plainToken(pocketID.ClientID) || pocketID.Subject != wire.OwnerSubject || slices.Contains(wire.RevokedSubjects, wire.OwnerSubject):
		return fail("Pocket ID pin does not name the Owner subject")
	case slices.ContainsFunc(wire.RevokedSubjects, func(subject string) bool { return !plainToken(subject) }):
		return fail("names an empty revoked subject")
	case !strings.HasPrefix(issuer.Issuer, urnPrefix) || !strings.HasPrefix(issuer.Audience, urnPrefix) || issuer.Issuer == issuer.Audience:
		return fail("device issuer is not this Authority's")
	case signature.OwnerRef != wire.OwnerRef || !plainToken(signature.KeyID) || !plainToken(signature.Value):
		return fail("signature does not name the Owner")
	case issuedErr != nil || expiresErr != nil || issuedAt.Location() != time.UTC || expiresAt.Location() != time.UTC ||
		!expiresAt.After(issuedAt) || expiresAt.Sub(issuedAt) > memberRenewalMaxLifetime:
		return fail("has no UTC window of at most 90 days")
	case len(server.Hostnames) > 32 || !slices.IsSorted(server.Hostnames):
		return fail("names more than 32 or unsorted hostnames")
	}
	if err := checkEd25519JWK(issuer.Key, issuer.KeyID); err != nil {
		return fail("device issuer key %v", err)
	}
	if err := checkPublicJWKSet(pocketID.Keys); err != nil {
		return fail("Pocket ID keys %v", err)
	}
	for index, host := range server.Hostnames {
		if len(host) > 253 || !identityJoinHostnamePattern.MatchString(host) || (index > 0 && server.Hostnames[index-1] == host) {
			return fail("names an invalid or repeated hostname")
		}
	}
	return MemberRenewal{OwnerRef: ref, NodeRef: node, Hostnames: server.Hostnames, IssuedAt: issuedAt, ExpiresAt: expiresAt}, nil
}

// decodeClosedJSONOptional is decodeClosedJSON with optional names, each
// allowed only when present.
func decodeClosedJSONOptional(raw []byte, required, optional []string, target any) error {
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil || present == nil {
		return errors.New("is not one JSON object")
	}
	names := slices.Clone(required)
	for _, name := range optional {
		if _, ok := present[name]; ok {
			names = append(names, name)
		}
	}
	return decodeClosedJSON(raw, names, target)
}

// checkEd25519JWK accepts exactly the public Ed25519 signing key StackKits
// writes for the device issuer, with keyID as its kid.
func checkEd25519JWK(raw json.RawMessage, keyID string) error {
	var key struct {
		Use string `json:"use"`
		Kty string `json:"kty"`
		Kid string `json:"kid"`
		Crv string `json:"crv"`
		Alg string `json:"alg"`
		X   string `json:"x"`
	}
	if err := decodeClosedJSON(raw, memberBundleEd25519Fields, &key); err != nil {
		return err
	}
	public, err := base64.RawURLEncoding.Strict().DecodeString(key.X)
	if key.Use != "sig" || key.Kty != "OKP" || key.Crv != "Ed25519" || key.Alg != "EdDSA" || !plainToken(keyID) || key.Kid != keyID ||
		err != nil || len(public) != ed25519.PublicKeySize {
		return errors.New("is not a public Ed25519 signing key with its key id")
	}
	return nil
}

// checkPublicJWKSet accepts a JSON Web Key Set of public RSA, EC or OKP keys.
func checkPublicJWKSet(raw json.RawMessage) error {
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := decodeClosedJSON(raw, []string{"keys"}, &set); err != nil {
		return err
	}
	if len(set.Keys) == 0 {
		return errors.New("are empty")
	}
	for _, rawKey := range set.Keys {
		var key map[string]json.RawMessage
		if err := json.Unmarshal(rawKey, &key); err != nil || key == nil {
			return errors.New("hold a key that is not one JSON object")
		}
		var kty string
		_ = json.Unmarshal(key["kty"], &kty)
		required := map[string][]string{"RSA": {"n", "e"}, "EC": {"crv", "x", "y"}, "OKP": {"crv", "x"}}[kty]
		if required == nil {
			return fmt.Errorf("hold a key of type %q", kty)
		}
		for name, value := range key {
			if !slices.Contains(publicJWKFields, name) {
				return fmt.Errorf("hold a key with the member %q", name)
			}
			if err := checkPublicJWKValue(name, value); err != nil {
				return fmt.Errorf("hold a key whose %s %v", name, err)
			}
		}
		for _, name := range required {
			if _, ok := key[name]; !ok {
				return fmt.Errorf("hold a %s key without %s", kty, name)
			}
		}
	}
	return nil
}

// checkPublicJWKValue requires the JSON type each public JWK member has:
// key_ops and x5c are arrays of strings, every other member one non-empty
// string, and the key material base64url.
func checkPublicJWKValue(name string, raw json.RawMessage) error {
	if name == "key_ops" || name == "x5c" {
		var values []string
		if err := json.Unmarshal(raw, &values); err != nil || len(values) == 0 || slices.Contains(values, "") {
			return errors.New("is not a list of strings")
		}
		return nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || value == "" {
		return errors.New("is not a string")
	}
	switch name {
	case "n", "e", "x", "y", "x5t", "x5t#S256":
		if !base64URLPattern.MatchString(value) {
			return errors.New("is not base64url")
		}
	}
	return nil
}

// rejectDuplicateJSONNames refuses a JSON document in which any object, at
// any depth, names a member twice. encoding/json keeps the last one, so a
// closed decode alone would not see the first.
func rejectDuplicateJSONNames(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var walk func() error
	walk = func() error {
		token, err := decoder.Token()
		if err != nil {
			return errors.New("is not JSON")
		}
		switch token {
		case json.Delim('{'):
			seen := map[string]bool{}
			for decoder.More() {
				nameToken, err := decoder.Token()
				if err != nil {
					return errors.New("is not JSON")
				}
				name, _ := nameToken.(string)
				if seen[name] {
					return fmt.Errorf("names %q twice in one object", name)
				}
				seen[name] = true
				if err := walk(); err != nil {
					return err
				}
			}
			if _, err := decoder.Token(); err != nil {
				return errors.New("is not JSON")
			}
		case json.Delim('['):
			for decoder.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			if _, err := decoder.Token(); err != nil {
				return errors.New("is not JSON")
			}
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("carries trailing data")
	}
	return nil
}

// plainToken is a non-empty value without surrounding or inner whitespace.
func plainToken(value string) bool {
	return value != "" && !strings.ContainsFunc(value, unicode.IsSpace)
}

// singleCertificatePEM is exactly one parseable PEM certificate.
func singleCertificatePEM(value string) bool {
	block, rest := pem.Decode([]byte(value))
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return false
	}
	_, err := x509.ParseCertificate(block.Bytes)
	return err == nil
}

// canonicalAddress is an IP address in its canonical text form.
func canonicalAddress(value string) bool {
	address, err := netip.ParseAddr(value)
	return err == nil && address.String() == value
}

// httpsURL is an absolute https URL with a host and no credentials.
func httpsURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil
}

// CheckMemberRenewalInstalled accepts the member's install-renewal report only
// when it installed exactly the renewal Home signed: renewed, from Home's
// Authority site, the same hostnames and the same window.
func CheckMemberRenewalInstalled(report []byte, sites MemberRenewalSites, renewal MemberRenewal) error {
	var wire struct {
		Renewed          bool     `json:"renewed"`
		Outcome          string   `json:"outcome"`
		AuthoritySiteRef string   `json:"authoritySiteRef"`
		Hostnames        []string `json:"hostnames"`
		IssuedAt         string   `json:"issuedAt"`
		ExpiresAt        string   `json:"expiresAt"`
	}
	if err := rejectDuplicateJSONNames(report); err != nil {
		return fmt.Errorf("the member's renewal install report %v", err)
	}
	if err := decodeClosedJSON(report, memberRenewalInstallFields, &wire); err != nil {
		return fmt.Errorf("the member's renewal install report %v", err)
	}
	issuedAt, issuedErr := time.Parse(time.RFC3339, wire.IssuedAt)
	expiresAt, expiresErr := time.Parse(time.RFC3339, wire.ExpiresAt)
	if !wire.Renewed || !validRenewalInstallOutcome(wire.Outcome) || wire.AuthoritySiteRef != sites.Authority || !slices.Equal(wire.Hostnames, renewal.Hostnames) ||
		issuedErr != nil || expiresErr != nil || !issuedAt.Equal(renewal.IssuedAt) || !expiresAt.Equal(renewal.ExpiresAt) {
		return fmt.Errorf("the member installed another renewal than Home signed")
	}
	return nil
}
