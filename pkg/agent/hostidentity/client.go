package hostidentity

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/pkg/guardidentity"
)

// Mode is how requests to the control plane are authenticated.
type Mode int

const (
	// ModeLegacy sends the bearer credential alone. It is used until a host key
	// is bound and against control planes that predate host identity.
	ModeLegacy Mode = iota
	// ModeHostKey sends a key-bound access token plus a proof per request.
	ModeHostKey
)

var (
	// ErrRevoked means the control plane revoked this identity.
	ErrRevoked = errors.New("kombify Guard identity was revoked by the control plane")
	// ErrRecoveryNeeded means the binding cannot complete without re-pairing.
	ErrRecoveryNeeded = errors.New("kombify Guard needs a new pairing capability to recover its identity")
	// ErrAlreadyBound means the Guard holds a confirmed binding; it is not
	// enrolled again until the server is detached.
	ErrAlreadyBound = errors.New("kombify Guard is already bound to this server; detach it before pairing it again")
	// ErrDowngradeRefused means a Guard that holds a bound host key was told
	// that host identity is unsupported. That answer is an outage or an attack
	// (a path that strips the identity endpoints), never a reason to fall back to
	// the bearer credential, so the Guard keeps waiting instead.
	ErrDowngradeRefused = errors.New("kombify Guard refuses to fall back to its bearer credential: the control plane reports no host identity for a key-bound server")
)

// APIError is a structured denial from the control plane. It never carries a
// response body beyond the bounded error envelope.
type APIError struct {
	Status    int
	Code      string
	Reason    string
	Retryable bool
	// ClockOffset is the server Date minus the local clock when it was sent.
	ClockOffset time.Duration
}

func (e *APIError) Error() string {
	parts := []string{fmt.Sprintf("control plane answered HTTP %d", e.Status)}
	if e.Code != "" {
		parts = append(parts, e.Code)
	}
	if e.Reason != "" {
		parts = append(parts, e.Reason)
	}
	return strings.Join(parts, ": ")
}

// Endpoints are the control-plane URLs of the identity protocol.
type Endpoints struct {
	TokenURL  string
	BindURL   string
	RotateURL string
}

// ClientConfig configures a Client.
type ClientConfig struct {
	Manager    *Manager
	Endpoints  Endpoints
	AgentToken string
	// TenantID is sent as the tenant hint the credential lookup needs.
	TenantID string
	// HTTPClient carries the identity calls themselves; it must not use the
	// Client's own Transport. A default with a short timeout and no redirects
	// is used when nil.
	HTTPClient *http.Client
	Logger     *slog.Logger
	// Probe is set when the control plane did not advertise identity endpoints
	// (an enrollment that predates them): a plain 401 or a missing endpoint then
	// means "host identity unsupported here", not "credential rejected".
	Probe bool
	// RotateAfter overrides DefaultRotateAfter.
	RotateAfter time.Duration
	Now         func() time.Time
}

// Client proves possession of the Guard identity key to the control plane.
type Client struct {
	cfg    ClientConfig
	log    *slog.Logger
	origin string

	exchangeMu sync.Mutex
	mu         sync.Mutex
	mode       Mode
	token      string
	expires    time.Time
	// continuity is what the last exchange said about a key rotation.
	continuity guardidentity.KeyContinuity
	// pendingApproval is set while a key bind waits for the owner; Maintain then
	// looks again at pendingApprovalRetry instead of its slow cadence.
	pendingApproval atomic.Bool
}

// NewClient validates the configuration.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Manager == nil {
		return nil, errors.New("kombify Guard identity manager is required")
	}
	if strings.TrimSpace(cfg.AgentToken) == "" {
		return nil, errors.New("kombify Guard runtime credential is required")
	}
	parsed, err := url.Parse(strings.TrimSpace(cfg.Endpoints.TokenURL))
	if err != nil || parsed.Host == "" {
		return nil, errors.New("kombify Guard identity token URL is required")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.RotateAfter <= 0 {
		cfg.RotateAfter = DefaultRotateAfter
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Client{cfg: cfg, log: logger.With("component", "guard-identity"), origin: strings.ToLower(parsed.Scheme + "://" + parsed.Host)}, nil
}

// DeriveEndpoints builds the identity URLs from a worker heartbeat URL for
// enrollments that predate the identity_* fields.
func DeriveEndpoints(heartbeatURL string) Endpoints {
	base := strings.TrimSuffix(strings.TrimSpace(heartbeatURL), "/heartbeat")
	if base == strings.TrimSpace(heartbeatURL) || base == "" {
		return Endpoints{}
	}
	return Endpoints{TokenURL: base + "/identity/token", BindURL: base + "/identity/bind", RotateURL: base + "/identity/rotate"}
}

// UseHostKey switches to key-bound requests without a preceding Establish. It
// is for short-lived helper processes of a Guard whose identity the main
// process already established: the access token is exchanged lazily.
func (c *Client) UseHostKey() error {
	if err := c.cfg.Manager.EnsureKey(); err != nil {
		return err
	}
	c.setMode(ModeHostKey)
	return nil
}

// Mode reports the current authentication mode.
func (c *Client) Mode() Mode {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mode
}

func (c *Client) setMode(mode Mode) {
	c.mu.Lock()
	c.mode = mode
	c.mu.Unlock()
}

// Establish brings the identity to a usable state: it exchanges the credential
// for a key-bound access token, binds the key first when the control plane does
// not know it yet (an upgraded legacy worker), and confirms an unconfirmed
// redemption. Transient failures are returned as ordinary errors for the
// caller to retry; ErrRevoked and ErrRecoveryNeeded are terminal until a new
// pairing. A control plane without host identity leaves the legacy mode.
func (c *Client) Establish(ctx context.Context) (Mode, error) {
	if err := c.cfg.Manager.EnsureKey(); err != nil {
		if errors.Is(err, ErrKeyLost) {
			return ModeLegacy, ErrRecoveryNeeded
		}
		return ModeLegacy, err
	}
	staged, unsettled := c.cfg.Manager.PendingRotation()
	if staged != nil {
		held, stagedErr := c.stagedKeyHeld(ctx, staged)
		if held {
			if err := c.cfg.Manager.CommitRotation(); err != nil {
				return ModeLegacy, err
			}
			c.log.Info("guard_identity_rotation_completed")
		}
		unsettled = stagedErr
	}
	err := c.exchangeAndStore(ctx)
	var apiErr *APIError
	if unsettled != nil && errors.As(err, &apiErr) && apiErr.Reason == guardidentity.ReasonKeyMismatch {
		// The control plane may hold the staged key: this is no lost binding yet.
		return ModeLegacy, fmt.Errorf("an earlier key rotation is still unresolved: %w", unsettled)
	}
	if errors.As(err, &apiErr) && apiErr.Code == guardidentity.CodeProofInvalid && apiErr.Reason == guardidentity.ReasonIdentityUnbound {
		if bindErr := c.bind(ctx); bindErr != nil {
			if c.awaitingApproval(bindErr) {
				return ModeLegacy, nil
			}
			return ModeLegacy, c.classify(bindErr)
		}
		err = c.exchangeAndStore(ctx)
	}
	if err != nil {
		if c.awaitingApproval(err) {
			return ModeLegacy, nil
		}
		return c.modeAfterFailure(err)
	}
	if recordErr := c.cfg.Manager.SetState(StateBound, ""); recordErr != nil {
		c.log.Warn("guard_identity_state_not_persisted", "error", recordErr.Error())
	}
	c.setMode(ModeHostKey)
	return ModeHostKey, nil
}

// awaitingApproval reports a key bind that the owner has not approved yet. The
// Guard is not failing: it keeps reporting on its bearer credential, which is
// observe-only, and looks again shortly (Maintain), so its key binds as soon as
// the owner approves the fingerprint logged here.
func (c *Client) awaitingApproval(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != guardidentity.CodeIdentityUpgradePending {
		return false
	}
	c.setMode(ModeLegacy)
	c.pendingApproval.Store(true)
	fingerprint := c.cfg.Manager.Record().KeyThumbprint
	if apiErr.Reason == guardidentity.ReasonOtherKeyPending {
		c.log.Warn("guard_identity_other_key_pending",
			"key_thumbprint", fingerprint,
			"guidance", "a different key awaits owner approval for this server; if that key is not this server's, reject it in the kombify dashboard and rotate the server credential")
		return true
	}
	c.log.Warn("guard_identity_awaiting_owner_approval",
		"key_thumbprint", fingerprint,
		"guidance", "approve this key fingerprint in the kombify dashboard; until then this server reports but receives no commands")
	return true
}

func (c *Client) modeAfterFailure(err error) (Mode, error) {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == "" && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusMethodNotAllowed ||
		apiErr.Status == http.StatusNotImplemented || (c.cfg.Probe && apiErr.Status == http.StatusUnauthorized)) {
		if c.cfg.Manager.Record().State == StateBound {
			// Downgrade protection: a key-bound Guard never returns to the bearer
			// credential because the control plane claims not to know identity.
			c.log.Error("guard_identity_downgrade_refused", "status", apiErr.Status,
				"guidance", "this server holds a bound host key; check the path to the control plane (proxy, DNS, origin) and retry. The Guard will not fall back to its bearer credential.")
			return ModeLegacy, ErrDowngradeRefused
		}
		// The control plane predates host identity: keep the bearer credential
		// and let the caller look again later.
		c.log.Warn("guard_identity_unsupported_by_control_plane")
		c.setMode(ModeLegacy)
		return ModeLegacy, nil
	}
	return ModeLegacy, c.classify(err)
}

// reasonCredentialRejected records a bare 401 on the worker credential.
const reasonCredentialRejected = "credential_rejected"

// classify maps a denial onto the terminal conditions and records the state.
func (c *Client) classify(err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	manager := c.cfg.Manager
	switch {
	case apiErr.Code == guardidentity.CodeIdentityRevoked:
		_ = manager.SetState(StateRevoked, guardidentity.CodeIdentityRevoked)
		return ErrRevoked
	case apiErr.Code == guardidentity.CodeIdentityAlreadyBound,
		apiErr.Code == guardidentity.CodeProofInvalid && apiErr.Reason == guardidentity.ReasonKeyMismatch:
		_ = manager.SetState(StateRecoveryNeeded, "bound_to_another_key")
		return fmt.Errorf("%w: the control plane holds a different key for this server", ErrRecoveryNeeded)
	case apiErr.Code == "" && apiErr.Status == http.StatusUnauthorized && c.tenantRebindAcceptedAfterRefusal():
		// The operator moved this server to its canonical tenant and the
		// control plane accepts the offered credential: the stored offer is
		// applied on restart instead of asking for a new pairing.
		return ErrTenantRebindReady
	case apiErr.Code == "" && apiErr.Status == http.StatusUnauthorized:
		_ = manager.SetState(StateRecoveryNeeded, reasonCredentialRejected)
		return fmt.Errorf("%w: the worker credential was rejected", ErrRecoveryNeeded)
	case apiErr.Reason == guardidentity.ReasonProofClock:
		c.log.Warn("guard_identity_clock_skew",
			"clock_offset", apiErr.ClockOffset.Round(time.Second).String(),
			"guidance", "synchronize the server clock (NTP); proofs are accepted within 60 seconds")
	}
	return err
}

func (c *Client) exchangeAndStore(ctx context.Context) error {
	token, expires, err := c.exchange(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.token, c.expires = token, expires
	c.mu.Unlock()
	return nil
}

func (c *Client) newRequest(ctx context.Context, endpoint string, body []byte, key ed25519.PrivateKey) (*http.Request, error) {
	return c.newRequestAs(ctx, endpoint, body, key, c.cfg.AgentToken, c.cfg.TenantID)
}

// tenantRebindProbeTimeout bounds the one proof of an offered credential.
const tenantRebindProbeTimeout = 15 * time.Second

// ProbeTenantRebind is called after the control plane refused the legacy
// credential. With a stored offer it asks the control plane, once, to exchange
// the offered credential under the canonical tenant with this host key. Only an
// answer that authenticated the offered credential (an access token, or an
// identity answer the credential check precedes) marks the offer ready; any
// other answer keeps the Guard on its legacy binding and normal recovery.
func (c *Client) ProbeTenantRebind(ctx context.Context) bool {
	manager := c.cfg.Manager
	offer, ok := manager.PendingTenantRebind()
	if !ok || manager.Key() == nil || c.cfg.Endpoints.TokenURL == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, tenantRebindProbeTimeout)
	defer cancel()
	req, err := c.newRequestAs(ctx, c.cfg.Endpoints.TokenURL, nil, manager.Key(), offer.AgentToken, offer.Directive.ToTenantID)
	if err != nil {
		return false
	}
	_, err = c.do(req)
	var apiErr *APIError
	accepted := err == nil || (errors.As(err, &apiErr) &&
		(apiErr.Code == guardidentity.CodeIdentityUpgradePending ||
			(apiErr.Code == guardidentity.CodeProofInvalid && apiErr.Reason == guardidentity.ReasonIdentityUnbound)))
	if !accepted {
		c.log.Warn("guard_tenant_rebind_probe_refused", "directive_id", offer.Directive.DirectiveID)
		return false
	}
	if markErr := manager.MarkTenantRebindReady(offer.Directive.DirectiveID); markErr != nil {
		return false
	}
	c.log.Warn("guard_tenant_rebind_ready", "directive_id", offer.Directive.DirectiveID,
		"from_tenant", offer.Directive.FromTenantID, "to_tenant", offer.Directive.ToTenantID)
	return true
}

func (c *Client) tenantRebindAcceptedAfterRefusal() bool {
	return c.ProbeTenantRebind(context.Background())
}

func (c *Client) newRequestAs(ctx context.Context, endpoint string, body []byte, key ed25519.PrivateKey, agentToken, tenantID string) (*http.Request, error) {
	proof, err := guardidentity.SignProof(key, guardidentity.ProofInput{Method: http.MethodPost, URL: endpoint, Now: c.cfg.Now()})
	if err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(agentToken))
	req.Header.Set(guardidentity.ProofHeader, proof)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tenant := strings.TrimSpace(tenantID); tenant != "" {
		req.Header.Set("X-Kombify-Tenant-ID", tenant)
	}
	return req, nil
}

func (c *Client) do(req *http.Request) ([]byte, error) {
	response, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	payload, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if readErr != nil {
		return nil, readErr
	}
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return payload, nil
	}
	return nil, parseAPIError(response, payload, c.cfg.Now())
}

func parseAPIError(response *http.Response, payload []byte, now time.Time) *APIError {
	apiErr := &APIError{Status: response.StatusCode}
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Reason    string `json:"reason"`
				Retryable bool   `json:"retryable"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(payload, &envelope) == nil && strings.HasPrefix(envelope.Error.Code, "guard_") {
		apiErr.Code, apiErr.Reason, apiErr.Retryable = envelope.Error.Code, envelope.Error.Details.Reason, envelope.Error.Details.Retryable
	}
	if date, err := http.ParseTime(response.Header.Get("Date")); err == nil {
		apiErr.ClockOffset = date.Sub(now)
	}
	return apiErr
}

func (c *Client) exchange(ctx context.Context) (string, time.Time, error) {
	req, err := c.newRequest(ctx, c.cfg.Endpoints.TokenURL, nil, c.cfg.Manager.Key())
	if err != nil {
		return "", time.Time{}, err
	}
	payload, err := c.do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	var envelope struct {
		Data struct {
			AccessToken   string                      `json:"access_token"`
			ExpiresIn     int                         `json:"expires_in"`
			KeyContinuity guardidentity.KeyContinuity `json:"key_continuity"`
		} `json:"data"`
	}
	if json.Unmarshal(payload, &envelope) != nil || envelope.Data.AccessToken == "" || envelope.Data.ExpiresIn <= 0 {
		return "", time.Time{}, errors.New("control plane returned an unusable access token response")
	}
	c.mu.Lock()
	c.continuity = envelope.Data.KeyContinuity
	c.mu.Unlock()
	return envelope.Data.AccessToken, c.cfg.Now().Add(time.Duration(envelope.Data.ExpiresIn) * time.Second), nil
}

// bind registers the identity key of an upgraded legacy worker, authenticated
// by the current bearer credential.
func (c *Client) bind(ctx context.Context) error {
	rec := c.cfg.Manager.Record()
	attempt := rec.AttemptID
	if attempt == "" {
		var err error
		if attempt, err = c.cfg.Manager.BeginAttempt(); err != nil {
			return err
		}
		if err := c.cfg.Manager.SetState(StateUnbound, ""); err != nil {
			return err
		}
	}
	key := c.cfg.Manager.Key()
	body, err := json.Marshal(map[string]any{"public_key": guardidentity.PublicJWK(key), "attempt_id": attempt})
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, c.cfg.Endpoints.BindURL, body, key)
	if err != nil {
		return err
	}
	if _, err := c.do(req); err != nil {
		return err
	}
	c.log.Info("guard_identity_key_bound")
	return nil
}

// accessToken returns a valid access token, exchanging when it is missing,
// close to expiry or forced. Exchanges are serialized so concurrent requests
// share one.
func (c *Client) accessToken(ctx context.Context, force bool) (string, error) {
	c.exchangeMu.Lock()
	defer c.exchangeMu.Unlock()
	c.mu.Lock()
	if !force && c.token != "" && c.cfg.Now().Before(c.expires.Add(-time.Minute)) {
		token := c.token
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()
	token, expires, err := c.exchange(ctx)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code == guardidentity.CodeIdentityRevoked {
			_ = c.cfg.Manager.SetState(StateRevoked, guardidentity.CodeIdentityRevoked)
		}
		return "", err
	}
	c.mu.Lock()
	c.token, c.expires = token, expires
	c.mu.Unlock()
	return token, nil
}

// refreshAccessToken exchanges the credential for a fresh access token after
// the control plane rejected rejectedToken. If another goroutine already
// replaced rejectedToken with a valid token, that token is returned without a
// second exchange.
func (c *Client) refreshAccessToken(ctx context.Context, rejectedToken string) (string, error) {
	c.exchangeMu.Lock()
	defer c.exchangeMu.Unlock()
	c.mu.Lock()
	if c.token != "" && c.token != rejectedToken && c.cfg.Now().Before(c.expires.Add(-time.Minute)) {
		token := c.token
		c.mu.Unlock()
		return token, nil
	}
	if c.token == rejectedToken {
		c.token, c.expires = "", time.Time{}
	}
	c.mu.Unlock()
	token, expires, err := c.exchange(ctx)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code == guardidentity.CodeIdentityRevoked {
			_ = c.cfg.Manager.SetState(StateRevoked, guardidentity.CodeIdentityRevoked)
		}
		return "", err
	}
	c.mu.Lock()
	c.token, c.expires = token, expires
	c.mu.Unlock()
	return token, nil
}

func (c *Client) dropToken() {
	c.mu.Lock()
	c.token, c.expires = "", time.Time{}
	c.mu.Unlock()
}

func (c *Client) dropTokenIf(rejectedToken string) {
	c.mu.Lock()
	if c.token == rejectedToken {
		c.token, c.expires = "", time.Time{}
	}
	c.mu.Unlock()
}

// Rotate swaps the identity key. The new key is staged on disk first, the
// request is authenticated by the current key, and the new key proves
// possession with its own proof; the local switch follows the control plane's
// acceptance.
func (c *Client) Rotate(ctx context.Context) error {
	if c.Mode() != ModeHostKey {
		return errors.New("key rotation requires an established host identity")
	}
	if err := c.cfg.Manager.FinishSwap(); err != nil {
		return err
	}
	staged, err := c.cfg.Manager.PendingRotation()
	if err != nil {
		return err
	}
	if staged != nil {
		// An earlier rotation got no final answer. Settle it first: the control
		// plane may already hold the staged key.
		switch held, err := c.stagedKeyHeld(ctx, staged); {
		case err != nil:
			return fmt.Errorf("an earlier key rotation is still unresolved; it is retried on the next maintenance pass: %w", err)
		case held:
			c.log.Info("guard_identity_rotation_completed")
			return c.commitRotation(ctx)
		}
	}
	// The exchange also says whether a renewal now keeps the server's pairing.
	if _, err := c.accessToken(ctx, true); err != nil {
		return err
	}
	c.mu.Lock()
	continuity := c.continuity
	c.mu.Unlock()
	switch continuity.State {
	case guardidentity.ContinuityNone, guardidentity.ContinuityRequired:
	default:
		return errors.New("the control plane cannot keep the server's pairing over a key rotation yet; the key stays and the rotation is retried")
	}
	next, err := c.cfg.Manager.StageRotation()
	if err != nil {
		return err
	}
	if err := c.submitRotation(ctx, next, continuity); err != nil {
		return err
	}
	return c.commitRotation(ctx)
}

func (c *Client) commitRotation(ctx context.Context) error {
	committed := c.cfg.Manager.CommitRotation()
	// Also after a failed file step the new key may be in use; the token of the old one is not.
	c.dropToken()
	if committed != nil {
		return committed
	}
	_, err := c.accessToken(ctx, true)
	return err
}

// maxRotationAnswer bounds the answer to a key rotation; a longer success answer
// was not read in full and confirms nothing.
const maxRotationAnswer = 64 << 10

func (c *Client) submitRotation(ctx context.Context, next ed25519.PrivateKey, continuity guardidentity.KeyContinuity) error {
	newProof, err := guardidentity.SignProof(next, guardidentity.ProofInput{Method: http.MethodPost, URL: c.cfg.Endpoints.RotateURL, Now: c.cfg.Now()})
	if err != nil {
		return err
	}
	succession, err := c.cfg.Manager.StateSuccession(next, continuity)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"new_public_key": guardidentity.PublicJWK(next), "new_key_proof": newProof, "key_succession": succession})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoints.RotateURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if tenant := strings.TrimSpace(c.cfg.TenantID); tenant != "" {
		request.Header.Set("X-Kombify-Tenant-ID", tenant)
	}
	response, err := c.authorizedRoundTrip(c.cfg.HTTPClient.Transport, request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxRotationAnswer+1))
	if err != nil {
		return fmt.Errorf("read the control plane's answer to the key rotation: %w", err)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		// No answer to this request drops the staged key: a refused clock, a
		// proxy or a lost connection says nothing about an earlier attempt that
		// may have been accepted. stagedKeyHeld settles it.
		return parseAPIError(response, payload, c.cfg.Now())
	}
	if len(payload) > maxRotationAnswer {
		return errors.New("the control plane's answer to the key rotation is too long; the rotation is settled on the next maintenance pass")
	}
	if !namesKey(payload, next) {
		return errors.New("the control plane did not confirm the new identity key; the rotation is settled on the next maintenance pass")
	}
	return nil
}

// identityBindingHostKey is how the control plane names a worker bound to its host key.
const identityBindingHostKey = "host_key"

// namesKey reports whether an answer of the control plane says in full that key
// is the bound identity key. A success without it, for example from a proxy, or
// one that is cut off confirms nothing.
func namesKey(payload []byte, key ed25519.PrivateKey) bool {
	var envelope struct {
		Data struct {
			State         string `json:"identity_state"`
			Binding       string `json:"identity_binding"`
			KeyThumbprint string `json:"key_thumbprint"`
		} `json:"data"`
	}
	thumbprint, err := guardidentity.PublicJWK(key).Thumbprint()
	return err == nil && json.Unmarshal(payload, &envelope) == nil && envelope.Data.KeyThumbprint == thumbprint &&
		envelope.Data.State == string(StateBound) && envelope.Data.Binding == identityBindingHostKey
}

// stagedKeyHeld asks the control plane whether the staged key is already the
// identity key, by proving it. Only "this is not the key" is an answer; the
// staged key is then submitted again. Everything else leaves both keys.
func (c *Client) stagedKeyHeld(ctx context.Context, staged ed25519.PrivateKey) (bool, error) {
	req, err := c.newRequest(ctx, c.cfg.Endpoints.TokenURL, nil, staged)
	if err != nil {
		return false, err
	}
	payload, err := c.do(req)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == guardidentity.CodeProofInvalid && apiErr.Reason == guardidentity.ReasonKeyMismatch {
		return false, nil
	}
	if err == nil && !namesKey(payload, staged) {
		return false, errors.New("the control plane did not say which identity key it holds")
	}
	return err == nil, err
}

// MaybeRotate rotates the key when it is older than the rotation interval. An
// unfinished swap comes first: its record already carries the new key's age.
func (c *Client) MaybeRotate(ctx context.Context) error {
	if err := c.cfg.Manager.FinishSwap(); err != nil {
		return err
	}
	if c.Mode() != ModeHostKey || c.cfg.Manager.KeyAge() < c.cfg.RotateAfter {
		return nil
	}
	c.log.Info("guard_identity_rotating_key", "key_age", c.cfg.Manager.KeyAge().Round(time.Hour).String())
	return c.Rotate(ctx)
}

// Maintain runs until ctx ends. On every tick a Guard still on the bearer
// credential (a control plane that predated host identity) tries to bind its
// key again, and a key-bound Guard rotates a key older than the rotation
// interval.
func (c *Client) Maintain(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	for {
		wait := interval
		if c.pendingApproval.Load() && c.Mode() == ModeLegacy && wait > pendingApprovalRetry {
			wait = pendingApprovalRetry
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if c.Mode() == ModeLegacy {
			c.pendingApproval.Store(false)
			if mode, err := c.Establish(ctx); err != nil {
				c.log.Warn("guard_identity_retry_failed", "error", err.Error())
			} else if mode == ModeHostKey {
				c.log.Info("guard_identity_bound_after_retry")
			}
			continue
		}
		if err := c.MaybeRotate(ctx); err != nil {
			c.log.Warn("guard_identity_rotation_failed", "error", err.Error())
		}
	}
}

// pendingApprovalRetry is how often a Guard whose key awaits the owner looks
// again; approval then reaches the server within about a minute.
const pendingApprovalRetry = time.Minute
