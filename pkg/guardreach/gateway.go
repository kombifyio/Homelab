package guardreach

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

const (
	// DefaultGatewayURL is the public Gateway origin; the registration API is
	// served there for the Homelab control plane only.
	DefaultGatewayURL = "https://api.kombify.io"

	gatewayNodesPath       = "/v1/internal/connect/homelab-nodes"
	gatewayRevokePath      = gatewayNodesPath + "/revoke"
	gatewayEnrollmentPath  = gatewayNodesPath + "/enrollment"
	gatewayRevocationsPath = gatewayNodesPath + "/revocations"
	gatewayWriteScope      = "connect:homelab-nodes:write"
	gatewayReadScope       = "connect:homelab-nodes:read"
	gatewayReasonPrefix    = "connect_homelab_node_"
	gatewayMaxBody         = 64 << 10

	// gatewayTokenTTL stays under the 60 second ceiling Gateway enforces on
	// these routes.
	gatewayTokenTTL = 45 * time.Second
)

// Gateway is the Connect registration client of the Homelab control plane.
// Every call carries its own service token (caller homelab, audience
// kombify-gateway): EdDSA under the process Ed25519 service key when one is
// configured, otherwise HS256 with the Homelab-only Connect secret, never the
// shared service-auth secret: the exact scope of the operation, the owner as
// on_behalf_of with no roles, a lifetime under 60 seconds, a random one-use
// jti and a request_binding over the exact method, request target and body
// bytes sent. Gateway reads the subject's current Auth0 roles.
type Gateway struct {
	base   string
	secret string
	http   *http.Client
}

// GatewayConfig configures a Gateway client. Secret is the dedicated Homelab
// secret for the Connect homelab-nodes routes; there is no fallback to the
// shared SERVICE_AUTH_SECRET.
type GatewayConfig struct {
	BaseURL    string
	Secret     string
	HTTPClient *http.Client
}

// NewGateway validates the configuration. The base URL must be HTTPS outside
// loopback, like every other Gateway publisher of the control plane.
func NewGateway(cfg GatewayConfig) (*Gateway, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = DefaultGatewayURL
	}
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://127.0.0.1:") && !strings.HasPrefix(base, "http://localhost:") {
		return nil, errors.New("guardreach: Gateway URL must use HTTPS outside localhost")
	}
	if err := serviceauth.Check(); err != nil {
		return nil, fmt.Errorf("guardreach: %w", err)
	}
	secret := strings.TrimSpace(cfg.Secret)
	if secret == "" && !serviceauth.CanSign("") {
		return nil, errors.New("guardreach: the dedicated Gateway Connect service secret or the Ed25519 service key is required for Connect registration")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &Gateway{base: base, secret: secret, http: httpClient}, nil
}

// gatewayClaims is the service-token payload Gateway verifies on the Connect
// routes. servicecall.Claims has no jti and its bound-token issuer refuses an
// owner identity, so the token is built here with the same wire shape.
type gatewayClaims struct {
	Iss            string                     `json:"iss"`
	Aud            string                     `json:"aud"`
	Iat            int64                      `json:"iat"`
	Exp            int64                      `json:"exp"`
	Svc            string                     `json:"svc"`
	Scope          string                     `json:"scope"`
	OnBehalfOf     *servicecall.OnBehalfOf    `json:"on_behalf_of,omitempty"`
	JTI            string                     `json:"jti"`
	RequestBinding servicecall.RequestBinding `json:"request_binding"`
}

// mintToken signs one token for exactly this request.
func (g *Gateway) mintToken(scope string, obo *servicecall.OnBehalfOf, binding servicecall.RequestBinding, now time.Time) (string, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", fmt.Errorf("mint Gateway token id: %w", err)
	}
	payload, err := json.Marshal(gatewayClaims{
		Iss: "kombify-homelab", Aud: "kombify-gateway", Iat: now.Unix(), Exp: now.Add(gatewayTokenTTL).Unix(),
		Svc: "homelab", Scope: scope, OnBehalfOf: obo, JTI: base64.RawURLEncoding.EncodeToString(id), RequestBinding: binding,
	})
	if err != nil {
		return "", err
	}
	if token, ok, err := serviceauth.SignEdDSA(payload); err != nil || ok {
		return token, err
	}
	if g.secret == "" {
		return "", errors.New("guardreach: no Gateway Connect signing credential")
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(g.secret))
	mac.Write([]byte(signingInput))
	return signingInput + "." + enc.EncodeToString(mac.Sum(nil)), nil
}

// GatewayError is a structured Gateway denial. It carries the stable reason
// code only, never the response body.
type GatewayError struct {
	Status     int
	ReasonCode string
	Retryable  bool
}

func (e *GatewayError) Error() string {
	return fmt.Sprintf("Gateway answered HTTP %d (%s)", e.Status, firstNonEmpty(e.ReasonCode, "no reason code"))
}

// Node is the Connect homelab-node Gateway recorded.
type Node struct {
	NodeID            string
	Status            string
	BindingGeneration int64
	Created           bool
	// AgentEnvelope is the node's agent envelope verification key from the
	// registration answer, checked against the node id and generation; nil
	// while the Gateway hands none. AgentEnvelopeInvalid reports a key that
	// did not match its registration and was dropped.
	AgentEnvelope        *AgentEnvelopeKey
	AgentEnvelopeInvalid bool
	// SignInOrigin is the validated https://<host> homelab sign-in origin
	// Gateway stored for this active node binding (D-2026-12-16-08).
	SignInOrigin string
	// Enrollment is the enrollment Gateway holds for this binding; empty from a
	// Gateway that keeps none.
	Enrollment string
}

// NodeUpsert registers or refreshes one server for its owner.
type NodeUpsert struct {
	OwnerSubject, ConnectTenantID string
	HostProof                     string
	KeyThumbprint                 string
	// KeySuccession is the Guard's own proof that this key replaced the one
	// Gateway knows. The control plane passes it on and cannot make one.
	KeySuccession []string
	// Pairing and Reset name the enrollment this key belongs to.
	Pairing, Reset int64
	// EnrolledGeneration is the generation the pairing began at, 0 unless the
	// control plane saw it begin; it lets a server return after a revocation
	// Gateway recorded without a pairing.
	EnrolledGeneration int64
	// EnrolledSince and KeyChangedAt are what the owner sees about a server
	// Gateway listed before it could be paired by its own key; zero is left out.
	EnrolledSince, KeyChangedAt time.Time
	DisplayName, StackID        string
	Placement                   string
	// MCPHost is the https://<name>.kombify.me/mcp host of the server's product MCP (Gateway ADR 0042 rule 3); empty
	// registers none. Gateway refuses any host that is not a kombify.me name.
	MCPHost         string
	PaperworkOrigin *PaperworkOriginProof
	// SignInOrigin is the validated canonical https://<host> sign-in origin
	// registered for kombify-account human sign-in (D-2026-12-16-08). When
	// empty and ClearSignInOrigin is false, signin_origin is omitted
	// (preserves on same-generation refresh, clears on rebind).
	SignInOrigin string
	// ClearSignInOrigin explicitly sends `"signin_origin": null` to clear a
	// previously stored sign-in origin on same-generation refresh. Mutually
	// exclusive with a non-empty SignInOrigin.
	ClearSignInOrigin bool
}

type nodeBody struct {
	NodeID string `json:"node_id"`
	Status string `json:"status"`
	Guard  struct {
		BindingGeneration int64 `json:"binding_generation"`
		Enrollment        *struct {
			Pairing int64 `json:"pairing"`
			Reset   int64 `json:"reset"`
		} `json:"enrollment"`
	} `json:"guard"`
	AgentEnvelope *AgentEnvelopeKey `json:"agent_envelope"`
	SignInOrigin  string            `json:"signin_origin"`
}

// obo is the owner on a Connect registration token. Only the owner subject and
// the Connect tenant travel; no role does.
func (g *Gateway) obo(owner, connectTenant string) *servicecall.OnBehalfOf {
	return &servicecall.OnBehalfOf{Sub: owner, OrgID: connectTenant}
}

// PutNode upserts the homelab-node of one server. Gateway verifies the host
// proof itself; a server whose proof does not verify is never recorded.
func (g *Gateway) PutNode(ctx context.Context, in NodeUpsert) (*Node, error) {
	fields := map[string]any{
		"host_proof": in.HostProof, "guard_key_thumbprint": in.KeyThumbprint,
		"display_name": in.DisplayName, "stack_id": in.StackID, "placement": in.Placement,
		"enrollment": map[string]int64{"pairing": in.Pairing, "reset": in.Reset},
	}
	if in.EnrolledGeneration > 0 {
		fields["enrolled_generation"] = in.EnrolledGeneration
	}
	if !in.EnrolledSince.IsZero() {
		enrolled := map[string]int64{"since": in.EnrolledSince.Unix()}
		if !in.KeyChangedAt.IsZero() {
			enrolled["key_changed_at"] = in.KeyChangedAt.Unix()
		}
		fields["enrolled"] = enrolled
	}
	if n := len(in.KeySuccession); n > 0 {
		fields["key_succession"] = in.KeySuccession[max(0, n-guardidentity.MaxKeySuccessions):]
	}
	if in.MCPHost != "" {
		fields["mcp_host"] = in.MCPHost
	}
	if in.PaperworkOrigin != nil {
		fields["paperwork_route"] = in.PaperworkOrigin
	}
	if in.ClearSignInOrigin && in.SignInOrigin != "" {
		return nil, ErrSignInOriginInvalid
	}
	if in.ClearSignInOrigin {
		fields["signin_origin"] = nil
	} else if in.SignInOrigin != "" {
		origin, ok := ParseSignInOrigin(in.SignInOrigin)
		if !ok {
			return nil, ErrSignInOriginInvalid
		}
		fields["signin_origin"] = origin
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	var parsed nodeBody
	status, err := g.do(ctx, gatewayWriteScope, http.MethodPut, gatewayNodesPath, body, g.obo(in.OwnerSubject, in.ConnectTenantID), &parsed)
	if err != nil {
		return nil, err
	}
	node := &Node{NodeID: parsed.NodeID, Status: parsed.Status, BindingGeneration: parsed.Guard.BindingGeneration, Created: status == http.StatusCreated}
	if origin, ok := ParseSignInOrigin(parsed.SignInOrigin); ok {
		node.SignInOrigin = origin
	}
	if held := parsed.Guard.Enrollment; held != nil {
		node.Enrollment = enrollment(held.Pairing, held.Reset)
	}
	if key := parsed.AgentEnvelope; key != nil {
		if key.Validate(parsed.NodeID, parsed.Guard.BindingGeneration) == nil {
			node.AgentEnvelope = key
		} else {
			node.AgentEnvelopeInvalid = true
		}
	}
	return node, nil
}

// NodeRevoke names what a detach ends: the server under this worker, up to and
// including the pairing (0: whichever it has).
type NodeRevoke struct {
	OwnerSubject, ConnectTenantID, ServerID, WorkerID string
	Pairing                                           int64
	Reason                                            string
}

// RevokeNode detaches one server. It succeeds only when Gateway confirms that
// the binding is revoked, never knew the server, or holds another worker or a
// later pairing there; every other answer is repeated.
func (g *Gateway) RevokeNode(ctx context.Context, in NodeRevoke) error {
	fields := map[string]any{"server_id": in.ServerID, "reason": in.Reason, "worker_id": in.WorkerID}
	if in.Pairing > 0 {
		fields["pairing"] = in.Pairing
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	var parsed nodeBody
	if _, err := g.do(ctx, gatewayWriteScope, http.MethodPost, gatewayRevokePath, body, g.obo(in.OwnerSubject, in.ConnectTenantID), &parsed); err != nil {
		var denial *GatewayError
		if errors.As(err, &denial) && ((denial.Status == http.StatusNotFound && denial.ReasonCode == "node_not_found") ||
			(denial.Status == http.StatusConflict && denial.ReasonCode == "enrollment_superseded")) {
			return nil
		}
		return err
	}
	if parsed.Status != "revoked" {
		return errors.New("Gateway did not confirm the revocation")
	}
	return nil
}

// EndEarlierEnrollments reports a new pairing or an emergency replacement.
func (g *Gateway) EndEarlierEnrollments(ctx context.Context, owner, connectTenant, serverID, workerID, enrolled string) error {
	var pairing, reset int64
	if _, err := fmt.Sscanf(enrolled, "%d.%d", &pairing, &reset); err != nil {
		return fmt.Errorf("read enrollment: %w", err)
	}
	body, err := json.Marshal(map[string]any{
		"server_id": serverID, "worker_id": workerID, "enrollment": map[string]int64{"pairing": pairing, "reset": reset},
	})
	if err != nil {
		return err
	}
	var confirmed struct {
		EarlierEnded bool `json:"earlier_ended"`
	}
	if _, err := g.do(ctx, gatewayWriteScope, http.MethodPut, gatewayEnrollmentPath, body, g.obo(owner, connectTenant), &confirmed); err != nil {
		return err
	}
	if !confirmed.EarlierEnded {
		return errors.New("Gateway did not confirm the end of the earlier enrollment")
	}
	return nil
}

// Revocation is one event of the Gateway revocation log.
type Revocation struct {
	Seq               int64  `json:"seq"`
	NodeID            string `json:"node_id"`
	TenantID          string `json:"tenant_id"`
	ServerID          string `json:"server_id"`
	WorkerID          string `json:"worker_id"`
	KeyThumbprint     string `json:"guard_key_thumbprint"`
	BindingGeneration int64  `json:"binding_generation"`
	// Pairing is the revoked pairing; 0 in events from before Gateway kept it.
	Pairing   int64  `json:"pairing"`
	Reason    string `json:"reason"`
	RevokedBy string `json:"revoked_by"`
}

// RevocationPage is one page of the cursor.
type RevocationPage struct {
	Events     []Revocation `json:"events"`
	NextCursor int64        `json:"next_cursor"`
	HasMore    bool         `json:"has_more"`
}

// Revocations reads the log after a cursor with the control plane's machine
// token (no on_behalf_of), so it sees every tenant's events.
func (g *Gateway) Revocations(ctx context.Context, after int64, limit int) (*RevocationPage, error) {
	query := url.Values{"after": {strconv.FormatInt(after, 10)}, "limit": {strconv.Itoa(limit)}}
	var page RevocationPage
	if _, err := g.do(ctx, gatewayReadScope, http.MethodGet, gatewayRevocationsPath+"?"+query.Encode(), nil, nil, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

func (g *Gateway) do(ctx context.Context, scope, method, path string, body []byte, obo *servicecall.OnBehalfOf, out any, guardProof ...string) (int, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// The binding covers the exact bytes and request target of this call; a
	// nil body hashes as the empty body Gateway reads for a GET.
	binding, err := servicecall.NewRequestBinding(method, req.URL.RequestURI(), body)
	if err != nil {
		return 0, fmt.Errorf("bind Gateway request: %w", err)
	}
	token, err := g.mintToken(scope, obo, binding, time.Now())
	if err != nil {
		return 0, err
	}
	req.Header.Set(servicecall.HeaderServiceAuth, token)
	if len(guardProof) == 1 {
		req.Header.Set("X-Kombify-Guard-Proof", guardProof[0])
	}
	response, err := g.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("Gateway request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	data, readErr := io.ReadAll(io.LimitReader(response.Body, gatewayMaxBody+1))
	if readErr != nil {
		return response.StatusCode, fmt.Errorf("read Gateway response: %w", readErr)
	}
	if len(data) > gatewayMaxBody {
		return response.StatusCode, errors.New("Gateway response exceeds bounded envelope")
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return response.StatusCode, parseGatewayDenial(response.StatusCode, data)
	}
	if out != nil && json.Unmarshal(data, out) != nil {
		return response.StatusCode, errors.New("Gateway answered with an unreadable body")
	}
	return response.StatusCode, nil
}

var gatewayReasonTokenPattern = regexp.MustCompile("^[a-z0-9_-]{1,128}$")

func parseGatewayDenial(status int, body []byte) *GatewayError {
	denial := &GatewayError{Status: status, Retryable: status >= 500 || status == http.StatusTooManyRequests}
	var envelope struct {
		ReasonCode string `json:"reason_code"`
		Reason     string `json:"reason"`
		Retryable  *bool  `json:"retryable"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		reason := envelope.ReasonCode
		if reason == "" && gatewayReasonTokenPattern.MatchString(envelope.Reason) {
			reason = envelope.Reason
		}
		denial.ReasonCode = strings.TrimPrefix(reason, gatewayReasonPrefix)
		if envelope.Retryable != nil {
			denial.Retryable = *envelope.Retryable
		}
	}
	return denial
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
