// Package homeassistant implements the Home Assistant API boundary. Reading an
// instance never grants mutation authority, nor infers its installation method.
package homeassistant

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/pkg/fulllocal"
)

type Observation struct {
	CoreVersion   string            `json:"core_version"`
	TimeZone      string            `json:"time_zone"`
	Components    []string          `json:"components"`
	ObservedAt    time.Time         `json:"observed_at"`
	Capabilities  map[string]bool   `json:"capabilities"`
	Compatibility CoreCompatibility `json:"compatibility"`
}

type Client struct {
	// endpoint is the owner-supplied origin. It identifies the instance and is
	// shown in receipts; no request is addressed to it.
	endpoint *url.URL
	// origin and wsOrigin address the one DNS answer that passed the address
	// policy. Requests target this pinned address, never the supplied string.
	origin   string
	wsOrigin string
	token    string
	http     *http.Client
	// address answers the pinned address every connection goes to.
	address func(context.Context) (string, error)
}

var ErrUnavailable = errors.New("home Assistant connection unavailable")

// errCertificate is an answer from the right address without a valid identity.
var errCertificate = fmt.Errorf("%w: certificate not accepted", ErrUnavailable)
var ErrUnauthorized = errors.New("home Assistant authorization denied")

// ErrSourceUnavailable stops an operation whose Home Assistant does not answer.
var ErrSourceUnavailable = fmt.Errorf("%w: the source does not answer", ErrUnavailable)

// sourceError names a source that does not answer and keeps every other error.
func sourceError(err error) error {
	if errors.Is(err, ErrUnavailable) {
		return ErrSourceUnavailable
	}
	return err
}

// ValidatedEndpoint is the admitted, normalized Home Assistant origin and the
// pinned address selected by the local address policy. It carries no credential.
type ValidatedEndpoint struct {
	Endpoint *url.URL
	Origin   string
	WSOrigin string
	Address  string
}

// ValidateLocalEndpoint admits an owner-supplied Home Assistant origin without
// storing or using a credential. HTTP is accepted only on private addresses,
// DNS answers are pinned, and redirects are refused by callers. The returned
// endpoint is normalized (no path/query/fragment) for display and later binding.
func ValidateLocalEndpoint(ctx context.Context, endpoint string) (ValidatedEndpoint, error) {
	named, err := parseLocalEndpoint(endpoint)
	if err != nil {
		return ValidatedEndpoint{}, err
	}
	return named.pin(ctx)
}

// errUnresolved is the one fault of an endpoint that may pass by itself.
var errUnresolved = errors.New("home Assistant address resolution failed")

// parseLocalEndpoint checks what needs no network. The result still addresses
// the name, so it may not be connected to before pin.
func parseLocalEndpoint(endpoint string) (ValidatedEndpoint, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || (u.Path != "" && u.Path != "/") {
		return ValidatedEndpoint{}, errors.New("home Assistant requires an HTTP(S) origin without credentials, path, query or fragment")
	}
	port := 443
	if u.Scheme == "http" {
		port = 80
	}
	if rawPort := u.Port(); rawPort != "" {
		parsed, parseErr := strconv.Atoi(rawPort)
		if parseErr != nil || parsed < 1 || parsed > 65535 {
			return ValidatedEndpoint{}, errors.New("home Assistant port is invalid")
		}
		port = parsed
	}
	u.Path = ""
	return ValidatedEndpoint{Endpoint: u}.at(net.JoinHostPort(u.Hostname(), strconv.Itoa(port))), nil
}

func (v ValidatedEndpoint) at(address string) ValidatedEndpoint {
	wsScheme := "wss"
	if v.Endpoint.Scheme == "http" {
		wsScheme = "ws"
	}
	v.Origin, v.WSOrigin, v.Address = v.Endpoint.Scheme+"://"+address, wsScheme+"://"+address, address
	return v
}

// pin resolves the name once and admits it only when every answer is allowed.
func (v ValidatedEndpoint) pin(ctx context.Context) (ValidatedEndpoint, error) {
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, v.Endpoint.Hostname())
	if err != nil || len(ips) == 0 {
		return ValidatedEndpoint{}, errUnresolved
	}
	for _, ip := range ips {
		if ip.IP.IsUnspecified() || ip.IP.IsMulticast() || ip.IP.IsLinkLocalUnicast() || (v.Endpoint.Scheme == "http" && !ip.IP.IsPrivate() && !ip.IP.IsLoopback()) {
			return ValidatedEndpoint{}, errors.New("home Assistant address is not permitted for local access")
		}
	}
	_, port, err := net.SplitHostPort(v.Address)
	if err != nil {
		return ValidatedEndpoint{}, err
	}
	return v.at(net.JoinHostPort(ips[0].IP.String(), port)), nil
}

// SameEndpoint reports whether two stored or supplied origins name the same
// address: case, a trailing slash and the default port make no difference.
func SameEndpoint(a, b string) bool {
	left, right := canonicalEndpoint(a), canonicalEndpoint(b)
	return left != "" && left == right
}

func canonicalEndpoint(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// NewLocalClient is exclusively for the owner-authorized local executor. HTTP
// is accepted only on private addresses. DNS answers are pinned for the lifetime
// of the client and redirects are refused, including same-origin redirects.
func NewLocalClient(ctx context.Context, endpoint, token string) (*Client, error) {
	validated, err := ValidateLocalEndpoint(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	if err = validToken(token); err != nil {
		return nil, err
	}
	return newPinnedClient(validated, token), nil
}

func validToken(token string) error {
	if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
		return errors.New("home Assistant token required")
	}
	return nil
}

// resolutionWait bounds one lookup of a configured name.
const resolutionWait = 5 * time.Second

// newConfiguredClient serves an entry of a private operator file, which is read
// while the server starts. A name that does not resolve then closes only this
// connection: every use looks it up again, and the first admitted address is
// pinned like at the start. Every other fault is refused at once.
func newConfiguredClient(ctx context.Context, endpoint, token string) (*Client, error) {
	lookup, cancel := context.WithTimeout(ctx, resolutionWait)
	defer cancel()
	client, err := NewLocalClient(lookup, endpoint, token)
	if !errors.Is(err, errUnresolved) {
		return client, err
	}
	if err = validToken(token); err != nil {
		return nil, err
	}
	named, err := parseLocalEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	slog.Warn("Home Assistant name does not resolve; its connection stays closed until it does", "host", named.Endpoint.Hostname())
	var first atomic.Pointer[string]
	return newClient(named, token, func(ctx context.Context) (string, error) {
		if address := first.Load(); address != nil {
			return *address, nil
		}
		lookup, cancel := context.WithTimeout(ctx, resolutionWait)
		defer cancel()
		pinned, err := named.pin(lookup)
		if err != nil {
			return "", err
		}
		first.CompareAndSwap(nil, &pinned.Address)
		return *first.Load(), nil
	}), nil
}

func newPinnedClient(validated ValidatedEndpoint, token string) *Client {
	return newClient(validated, token, func(context.Context) (string, error) { return validated.Address, nil })
}

// newClient connects only to what address answers, never to the name itself.
func newClient(validated ValidatedEndpoint, token string, address func(context.Context) (string, error)) *Client {
	// The pinned address is checked, not the name, so no second lookup can differ.
	// Requests are addressed to that address; the supplied name only selects the
	// TLS identity and the Host header.
	pinned := fulllocal.Dial((&net.Dialer{Timeout: 5 * time.Second}).DialContext)
	transport := &http.Transport{Proxy: nil, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
		TLSClientConfig: &tls.Config{ServerName: validated.Endpoint.Hostname(), MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			target, err := address(ctx)
			if err != nil {
				return nil, err
			}
			return pinned(ctx, network, target)
		},
	}
	return &Client{endpoint: validated.Endpoint, origin: validated.Origin, wsOrigin: validated.WSOrigin, token: token, address: address, http: &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// newRequest addresses target (a path with an optional query) to the pinned
// address and presents the owner-supplied authority as the Host.
func (c *Client) newRequest(ctx context.Context, method, target string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.origin+target, body)
	if err != nil {
		return nil, err
	}
	req.Host = c.endpoint.Host
	return req, nil
}

func (c *Client) Close()           { c.http.CloseIdleConnections() }
func (c *Client) Endpoint() string { return c.endpoint.String() }

// Observe uses the native authenticated read boundary. Components only report
// loaded integrations; they do not prove a connector session or any write grant.
func (c *Client) Observe(ctx context.Context) (Observation, error) {
	var config struct {
		Version    string   `json:"version"`
		TimeZone   string   `json:"time_zone"`
		Components []string `json:"components"`
	}
	if err := c.json(ctx, http.MethodGet, "/api/config", nil, &config); err != nil {
		return Observation{}, err
	}
	compatibility := EvaluateCoreCompatibility(config.Version, config.Components, nil)
	caps := map[string]bool{"core_rest_read": true, "mcp_integration_loaded": compatibility.MCPIntegrationLoaded, "supervisor_authorized": false, "backup_restore_authorized": false, "version_supported": compatibility.VersionSupported}
	observed := Observation{CoreVersion: config.Version, TimeZone: config.TimeZone, Components: config.Components, ObservedAt: time.Now().UTC(), Capabilities: caps, Compatibility: compatibility}
	if strings.TrimSpace(config.Version) == "" {
		return observed, fmt.Errorf("%w: home Assistant did not return a Core version", ErrVersionUnsupported)
	}
	return observed, nil
}

// mcpProbeLimit bounds how much of the MCP probe response is read.
const mcpProbeLimit = 64 * 1024

// mcpInitializeProbe is a read-only MCP initialize handshake. It opens no
// session and carries no mutation intent.
const mcpInitializeProbe = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"kombify-probe","version":"1.0"}}}`

// ProbeMCPEndpoint performs one bounded, authenticated, read-only MCP
// initialize request against the pinned address and reports whether the MCP
// endpoint answered. It proves only reachability: the response body is drained
// up to a fixed limit and never interpreted, so it grants no session and no
// mutation authority. Only 2xx proves the MCP endpoint is mounted and accepting
// initialize; 400/404/405 fail closed as unreachable (preventing proxy/WAF
// false positives); authorization and availability failures return
// ErrUnauthorized and ErrUnavailable.
func (c *Client) ProbeMCPEndpoint(ctx context.Context) (bool, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "/api/mcp", strings.NewReader(mcpInitializeProbe))
	if err != nil {
		return false, errors.New("invalid Home Assistant MCP probe request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return false, ErrUnavailable
	}
	defer resp.Body.Close()
	// Drain a bounded body so the connection can be reused; the content is
	// never read as authority.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, mcpProbeLimit))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return true, nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusMethodNotAllowed:
		return false, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return false, ErrUnauthorized
	case resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout:
		return false, ErrUnavailable
	default:
		return false, fmt.Errorf("home Assistant MCP endpoint returned HTTP %d", resp.StatusCode)
	}
}

// ProbeCapabilities observes the instance and, when the Core version is
// supported and the mcp_server integration is loaded, probes the MCP endpoint
// and folds the result into Compatibility and Capabilities. When the Core
// version is unsupported or unreadable, it returns the observation directly
// without probing MCP so callers still receive the compatibility diagnostic.
// When the probe fails, reachability is recorded as false so readiness fails
// closed, and the probe error is returned so an authorization or availability
// failure is not hidden. A nil return means the probe was not attempted or
// succeeded.
func (c *Client) ProbeCapabilities(ctx context.Context) (Observation, error) {
	observed, err := c.Observe(ctx)
	if err != nil && !errors.Is(err, ErrVersionUnsupported) {
		return Observation{}, err
	}
	if !observed.Compatibility.VersionSupported || !observed.Compatibility.MCPIntegrationLoaded {
		return observed, nil
	}
	reachable, probeErr := c.ProbeMCPEndpoint(ctx)
	if probeErr != nil {
		reachable = false
	}
	observed.Compatibility = EvaluateCoreCompatibility(observed.CoreVersion, observed.Components, boolRef(reachable))
	observed.Capabilities["mcp_endpoint_reachable"] = reachable
	return observed, probeErr
}

func boolRef(value bool) *bool { return &value }

// EntityIDs retains the identity inventory without persisting entity states,
// attributes, location data or configuration secrets in a workflow receipt.
func (c *Client) EntityIDs(ctx context.Context) ([]string, error) {
	var states []struct {
		ID string `json:"entity_id"`
	}
	if err := c.json(ctx, http.MethodGet, "/api/states", nil, &states); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(states))
	for _, state := range states {
		if state.ID == "" {
			return nil, errors.New("home Assistant returned an empty entity identity")
		}
		ids = append(ids, state.ID)
	}
	return ids, nil
}

func (c *Client) json(ctx context.Context, method, path string, body io.Reader, result any) error {
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return errors.New("invalid Home Assistant request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := c.http.Do(req)
	var untrusted *tls.CertificateVerificationError
	if errors.As(err, &untrusted) {
		return errCertificate
	}
	if err != nil {
		return ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return ErrUnauthorized
		}
		if resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 {
			return ErrUnavailable
		}
		return fmt.Errorf("home Assistant returned HTTP %d", resp.StatusCode)
	}
	if age := resp.Header.Get("Age"); age != "" && age != "0" {
		// Kept by something in between: it says nothing about now.
		return ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024+1))
	if err != nil || len(data) > 2*1024*1024 {
		return errors.New("invalid Home Assistant response size")
	}
	if err := json.Unmarshal(data, result); err != nil {
		return errors.New("invalid Home Assistant JSON response")
	}
	return nil
}
