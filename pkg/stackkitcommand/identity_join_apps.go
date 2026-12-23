package stackkitcommand

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// Applications that sign people in themselves on a joined server (StackKits
// docs/IDENTITY-STACKKITS.md "Applications with their own sign-in"). Homelab
// carries three closed steps: the joined server signs the list of its
// applications (identity-app-request), the Authority registers it after the
// Owner's passkey step-up in its Hub (identity-app-register), and the joined
// server takes the sealed answer into custody (identity-app-bind). The request
// is signed and the answer's secrets are sealed to a key that never leaves the
// joined server; Homelab signs and opens neither.
const (
	// IdentityJoinAppsCapability marks an agent whose StackKits CLI runs the
	// three steps.
	IdentityJoinAppsCapability = "stackkit.identity-join-apps.v1"
	// MinJoinedAppSignInRelease is the first StackKits release with
	// `stackkit identity join app`.
	MinJoinedAppSignInRelease = "v0.69.10"

	HandoffIdentityAppRequest  = "identity-app-request"
	HandoffIdentityAppRegister = "identity-app-register"
	HandoffIdentityAppBind     = "identity-app-bind"

	// IdentityAppRequestInputSchema is the input of identity-app-request.
	IdentityAppRequestInputSchema = "homelab.identity-app-request-input/v1"
	// IdentityAppRequestSchema and IdentityAppAnswerSchema are StackKits
	// identity HomeJoinAppsRequestSchema and HomeJoinAppsSchema.
	IdentityAppRequestSchema = "stackkit.homelab-app-sign-in-request/v1"
	IdentityAppAnswerSchema  = "stackkit.homelab-app-sign-in/v1"
	identityAppRequestType   = "stackkit-join-apps-request+jwt"
)

var identityAppWorkloadPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,40}$`)

func init() {
	handoffSteps = append(handoffSteps,
		HandoffStep{Name: HandoffIdentityAppRequest, NeedsDocument: true, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityAppRegister, Authority: true, NeedsDocument: true, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityAppBind, NeedsDocument: true, ProducesDocument: true},
	)
	identityJoinSchemas[HandoffIdentityAppRegister] = IdentityAppRequestSchema
	identityJoinSchemas[HandoffIdentityAppBind] = IdentityAppAnswerSchema
}

// IsIdentityAppStep reports one of the three application sign-in steps.
func IsIdentityAppStep(step string) bool {
	return step == HandoffIdentityAppRequest || step == HandoffIdentityAppRegister || step == HandoffIdentityAppBind
}

// IdentityAppRequestInput is the identity-app-request document: whether every
// application asks for a new secret.
type IdentityAppRequestInput struct {
	Schema string `json:"schema"`
	Rotate bool   `json:"rotate"`
}

// IdentityAppRequestDocument is the input of one request step.
func IdentityAppRequestDocument(rotate bool) []byte {
	raw, _ := json.Marshal(IdentityAppRequestInput{Schema: IdentityAppRequestInputSchema, Rotate: rotate})
	return raw
}

// ParseIdentityAppRequestInput decodes the request input strictly.
func ParseIdentityAppRequestInput(raw []byte) (IdentityAppRequestInput, error) {
	var input IdentityAppRequestInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF || input.Schema != IdentityAppRequestInputSchema {
		return input, fmt.Errorf("identity app request input is not one strict %s document", IdentityAppRequestInputSchema)
	}
	return input, nil
}

// identityAppArgs renders one application sign-in step as the pinned CLI argv.
func identityAppArgs(step string, document []byte, file, out string) ([]string, error) {
	switch step {
	case HandoffIdentityAppRequest:
		input, err := ParseIdentityAppRequestInput(document)
		if err != nil {
			return nil, err
		}
		args := []string{"identity", "join", "app", "request", "--out", out}
		if input.Rotate {
			args = append(args, "--rotate")
		}
		return args, nil
	case HandoffIdentityAppRegister:
		return []string{"identity", "join", "app", "register", "--request", file, "--out", out}, nil
	case HandoffIdentityAppBind:
		return []string{"identity", "join", "app", "bind", "--clients", file}, nil
	}
	return nil, fmt.Errorf("StackKit identity app step %q has no command", step)
}

// IdentityAppApplication is what one application of a request declares.
type IdentityAppApplication struct {
	WorkloadRef       string          `json:"workloadRef"`
	CallbackURLs      []string        `json:"callbackUrls"`
	RequiredPrivilege string          `json:"requiredPrivilege,omitempty"`
	Audience          json.RawMessage `json:"audience,omitempty"`
	Public            bool            `json:"public,omitempty"`
	NewSecret         bool            `json:"newSecret,omitempty"`
}

// IdentityAppRequest is what Homelab reads from a signed request to decide
// whether the Authority must register it. StackKits verifies the signature;
// Homelab only reads the public claims and carries the document.
type IdentityAppRequest struct {
	// Code is the short code the joined server printed and the Hub shows.
	Code string
	// ServerRef and KeyID name the joined server and the key that signed it.
	ServerRef    string
	KeyID        string
	Authority    string
	Applications []IdentityAppApplication
	// serverDigest covers the server, its key and the Authority;
	// applicationDigests what each application declares. Neither covers the
	// request's time, id, recipient key or newSecret: unchanged digests mean
	// the bound clients still fit.
	serverDigest       string
	applicationDigests map[string]string
}

// ServerDigest is the digest of the server, its key and the Authority.
func (request IdentityAppRequest) ServerDigest() string { return request.serverDigest }

// ApplicationDigests maps each application to the digest of its callbacks,
// admission, audience and kind.
func (request IdentityAppRequest) ApplicationDigests() map[string]string {
	digests := make(map[string]string, len(request.applicationDigests))
	for ref, digest := range request.applicationDigests {
		digests[ref] = digest
	}
	return digests
}

// Workloads lists the requested applications.
func (request IdentityAppRequest) Workloads() []string {
	refs := make([]string, 0, len(request.Applications))
	for _, app := range request.Applications {
		refs = append(refs, app.WorkloadRef)
	}
	return refs
}

// NeedsNewSecret reports an application without a bound client or secret.
func (request IdentityAppRequest) NeedsNewSecret() bool {
	return slices.ContainsFunc(request.Applications, func(app IdentityAppApplication) bool { return app.NewSecret })
}

// ParseIdentityAppRequest reads a request document's public claims.
func ParseIdentityAppRequest(document []byte) (IdentityAppRequest, error) {
	fail := func(reason string) (IdentityAppRequest, error) {
		return IdentityAppRequest{}, fmt.Errorf("the joined server's sign-in request %s", reason)
	}
	var wire struct {
		Schema string `json:"schema"`
		Signed string `json:"signed"`
	}
	if err := decodeClosedJSON(document, []string{"schema", "signed"}, &wire); err != nil || wire.Schema != IdentityAppRequestSchema {
		return fail("is not a " + IdentityAppRequestSchema + " document")
	}
	parts := strings.Split(wire.Signed, ".")
	if len(parts) != 3 {
		return fail("is not one signed token")
	}
	var header struct {
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}
	var claims struct {
		Iss          string                   `json:"iss"`
		Aud          json.RawMessage          `json:"aud"`
		Applications []IdentityAppApplication `json:"applications"`
	}
	rawHeader, headerErr := base64.RawURLEncoding.DecodeString(parts[0])
	rawClaims, claimsErr := base64.RawURLEncoding.DecodeString(parts[1])
	if headerErr != nil || claimsErr != nil || json.Unmarshal(rawHeader, &header) != nil || json.Unmarshal(rawClaims, &claims) != nil {
		return fail("is unreadable")
	}
	authority := ""
	if json.Unmarshal(claims.Aud, &authority) != nil {
		var list []string
		if json.Unmarshal(claims.Aud, &list) != nil || len(list) != 1 {
			return fail("names no single Authority")
		}
		authority = list[0]
	}
	if header.Typ != identityAppRequestType || !plainToken(header.Kid) || !plainToken(claims.Iss) || !plainToken(authority) || len(claims.Applications) > 32 {
		return fail("does not name its server, key and Authority")
	}
	for index, app := range claims.Applications {
		if !identityAppWorkloadPattern.MatchString(app.WorkloadRef) || (index > 0 && claims.Applications[index-1].WorkloadRef >= app.WorkloadRef) {
			return fail("lists an invalid, repeated or unsorted application")
		}
	}
	digestOf := func(value any) string {
		raw, _ := json.Marshal(value)
		sum := sha256.Sum256(raw)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	digests := map[string]string{}
	for _, app := range claims.Applications {
		digests[app.WorkloadRef] = digestOf(struct {
			CallbackURLs      []string        `json:"callbackUrls"`
			RequiredPrivilege string          `json:"requiredPrivilege"`
			Audience          json.RawMessage `json:"audience,omitempty"`
			Public            bool            `json:"public"`
		}{app.CallbackURLs, app.RequiredPrivilege, app.Audience, app.Public})
	}
	code := sha256.Sum256([]byte(wire.Signed))
	return IdentityAppRequest{
		Code:      hex.EncodeToString(code[:4]) + "-" + hex.EncodeToString(code[4:8]),
		ServerRef: claims.Iss, KeyID: header.Kid, Authority: authority, Applications: claims.Applications,
		serverDigest:       digestOf([]string{claims.Iss, header.Kid, authority}),
		applicationDigests: digests,
	}, nil
}
