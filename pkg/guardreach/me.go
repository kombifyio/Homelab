package guardreach

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/kombifyme"
)

const meZoneDomain = "kombify.me"

// Me is the kombify.me client of the control plane. It acts only with the
// platform kombify.me identity (the Homelab `kbi_` key), the single identity
// Me's Guard binding API accepts.
type Me struct{ client *kombifyme.Client }

// NewMe wraps a kombify.me client. The client must carry the platform key.
func NewMe(client *kombifyme.Client) *Me { return &Me{client: client} }

// MeError is a structured kombify.me denial; it never carries a body.
type MeError struct {
	Status     int
	ReasonCode string
	Retryable  bool
}

func (e *MeError) Error() string {
	return fmt.Sprintf("kombify.me answered HTTP %d (%s)", e.Status, firstNonEmpty(e.ReasonCode, "no reason code"))
}

// saysMe reports whether kombify.me refused a Guard binding call with this status
// for this reason. Its Guard API names every reason with the prefix guard_relay_.
// The same words under another status, a 503 say, decide nothing.
func saysMe(err error, status int, reason string) bool {
	var denial *MeError
	return errors.As(err, &denial) && denial.Status == status && denial.ReasonCode == "guard_relay_"+reason
}

func meFailure(err error) error {
	var upstream *kombifyme.UpstreamError
	if !errors.As(err, &upstream) {
		return err
	}
	out := &MeError{Status: upstream.Status, Retryable: upstream.Status >= 500 || upstream.Status == http.StatusTooManyRequests}
	if body, ok := upstream.Body.(map[string]any); ok {
		out.ReasonCode, _ = body["reason_code"].(string)
		if out.ReasonCode == "" {
			out.ReasonCode, _ = body["error_code"].(string)
		}
		if retryable, ok := body["retryable"].(bool); ok {
			out.Retryable = retryable
		}
	}
	return out
}

// Route is one tunnel route kombify.me holds for a server: Name is the route
// name (<base>-<service> or, in an install zone, <service>.<base>).
type Route struct {
	Name string
	FQDN string
}

func field(response *kombifyme.UpstreamResponse, key string) string {
	if response == nil {
		return ""
	}
	body, _ := response.Body.(map[string]any)
	value, _ := body[key].(string)
	return strings.TrimSpace(value)
}

func boundTo(response *kombifyme.UpstreamResponse, address kombifyme.ManagedAddress) bool {
	return field(response, "binding_owner_ref") == address.OwnerRef && field(response, "binding_stack_ref") == address.StackRef
}

// Address layouts kombify.me holds for a base (decision D-72): flat routes are
// <base>-<service>.kombify.me; an install zone is <base>.kombify.me with
// routes <service>.<base>.kombify.me.
const (
	layoutFlat = "flat"
	layoutZone = "zone"
)

// Reason codes of a refused placement in a stack's install zone, reported as
// kombify_me_<code> on the Me target.
const (
	reasonInstallZoneBaseFlat     = "install_zone_base_flat"
	reasonInstallZoneBaseMismatch = "install_zone_base_mismatch"
)

// RoutePlacement says where a route may go within the stack's base.
type RoutePlacement struct {
	// ZoneDefault lets a base without routes become an install zone with this
	// route; without it such a base stays flat. A base that holds a layout
	// keeps it.
	ZoneDefault bool
	// Zone is the stack's own install zone, <base>.kombify.me, when that is
	// the stack's spec domain and so its immutable identity origin. A route of
	// such a stack is always a zone route of exactly that base: the stack's
	// own domain serves its services only through <service>.<base>.kombify.me,
	// and a flat route would make the base flat for good. A base that is flat
	// or not the stack's domain refuses the route.
	Zone string
	// Passthrough serves every path unchanged. kombify.me confirms the address
	// for linked Paperwork sign-in in this mode only (paperworkPassthrough).
	Passthrough bool
}

// zoneOfAddress reports whether zone, <base>.kombify.me, can be the base
// kombify.me derives for address.
func zoneOfAddress(zone string, address kombifyme.ManagedAddress) bool {
	base, ok := strings.CutSuffix(zone, "."+meZoneDomain)
	label := strings.TrimSpace(address.Label)
	return ok && label != "" && !strings.Contains(base, ".") &&
		strings.HasPrefix(base, "sh-"+label+"-") && len(base) > len("sh-"+label+"-")
}

// EnsureRoute makes the server's default route exist under the stack's managed
// base address as an exposed tunnel route, published until `until`: base
// address, tunnel service bound to the same owner and stack, then exposure.
// The route joins the layout kombify.me already holds for the base; a base
// without routes becomes an install zone when place.ZoneDefault is set and
// stays flat otherwise, and a stack whose spec domain is an install zone
// (place.Zone) always gets a zone route. Every step is idempotent, and a
// response that does not prove the binding or the layout is refused instead of
// trusted.
func (m *Me) EnsureRoute(ctx context.Context, address kombifyme.ManagedAddress, service, localAddr, description string, place RoutePlacement, until time.Time) (Route, error) {
	// kombify.me names the address's base sh-<Label>-<device fingerprint>. A
	// zone that cannot be that base (the preview address sh.kombify.me, or
	// another stack's zone) is refused before kombify.me allocates a base.
	if place.Zone != "" && !zoneOfAddress(place.Zone, address) {
		return Route{}, &MeError{Status: http.StatusBadGateway, ReasonCode: reasonInstallZoneBaseMismatch}
	}
	profile, err := m.client.Forward(ctx, http.MethodGet, "auth/me", nil, "")
	if err != nil {
		return Route{}, meFailure(err)
	}
	fingerprint := field(profile, "device_fingerprint")
	if fingerprint == "" {
		return Route{}, &MeError{Status: http.StatusBadGateway, ReasonCode: "platform_identity_without_fingerprint"}
	}
	service = strings.ToLower(strings.TrimSpace(service))
	for restarted := false; ; restarted = true {
		base, err := m.client.Forward(ctx, http.MethodPost, "subdomains/auto-register", map[string]any{
			"homelab_name": address.Label, "kind": "self-hosted", "device_fingerprint": fingerprint,
			"description": description, "binding": address.Binding(),
		}, "")
		if err != nil {
			return Route{}, meFailure(err)
		}
		baseID, baseName := field(base, "id"), field(base, "name")
		if baseID == "" || baseName == "" || field(base, "subdomain_kind") != "base" ||
			field(base, "fqdn") != baseName+"."+meZoneDomain || !boundTo(base, address) {
			return Route{}, &MeError{Status: http.StatusBadGateway, ReasonCode: "base_binding_unproven"}
		}
		held, ok := heldLayout(base)
		if !ok {
			return Route{}, &MeError{Status: http.StatusBadGateway, ReasonCode: ReasonLayoutUnsupported}
		}
		layout := held
		switch {
		case place.Zone != "":
			if baseName+"."+meZoneDomain != place.Zone {
				return Route{}, &MeError{Status: http.StatusBadGateway, ReasonCode: reasonInstallZoneBaseMismatch}
			}
			if held == layoutFlat {
				return Route{}, &MeError{Status: http.StatusConflict, ReasonCode: reasonInstallZoneBaseFlat}
			}
			layout = layoutZone
		case layout == "":
			layout = layoutFlat
			if place.ZoneDefault {
				layout = layoutZone
			}
		}
		routeName := baseName + "-" + service
		request := map[string]any{
			"base_subdomain_name": baseName, "service_name": service, "local_addr": localAddr,
			"target_type": "tunnel", "description": description, "binding": address.Binding(),
			// A bound tunnel route is a finite publication at kombify.me; the
			// reconciler renews it while the owner keeps it published.
			"expires_at": until.UTC().Format(time.RFC3339),
		}
		if layout == layoutZone {
			request["layout"] = layoutZone
			routeName = service + "." + baseName
		}
		if place.Passthrough {
			request["routing_mode"] = "passthrough"
		}
		route, err := m.client.Forward(ctx, http.MethodPost, "subdomains/auto-register/service", request, "")
		if err != nil {
			// If the lease sweep deleted the base or route while service
			// registration waited, restart once from subdomains/auto-register
			// so the base is re-created or re-read before registering again.
			if !restarted && kombifyme.IsConcurrentUpdate(err) {
				continue
			}
			return Route{}, meFailure(err)
		}
		if field(route, "id") == "" || field(route, "name") != routeName || field(route, "parent_id") != baseID ||
			field(route, "fqdn") != routeName+"."+meZoneDomain || field(route, "target_type") != "tunnel" || !boundTo(route, address) {
			return Route{}, &MeError{Status: http.StatusBadGateway, ReasonCode: "route_binding_unproven"}
		}
		// The publication must hold a live deadline: a route without one, or one
		// already past, is not the finite publication this request asked for.
		if expires, err := time.Parse(time.RFC3339Nano, field(route, "expires_at")); err != nil || !time.Now().Before(expires) {
			return Route{}, &MeError{Status: http.StatusBadGateway, ReasonCode: "route_expiry_unproven"}
		}
		routeID := field(route, "id")
		exposed, err := m.client.Forward(ctx, http.MethodPut,
			"subdomains/"+url.PathEscape(baseID)+"/services/"+url.PathEscape(routeID)+"/expose", map[string]any{"exposed": true}, "")
		if err != nil {
			return Route{}, meFailure(err)
		}
		if body, _ := exposed.Body.(map[string]any); body["id"] != routeID || body["exposed"] != true {
			return Route{}, &MeError{Status: http.StatusBadGateway, ReasonCode: "route_not_exposed"}
		}
		return Route{Name: routeName, FQDN: routeName + "." + meZoneDomain}, nil
	}
}

// heldLayout reads the layout kombify.me holds for a base: "" while the base
// has no routes (the member absent or null), otherwise "flat" or "zone". Any
// other value, including a non-string one, is not a layout this client knows.
func heldLayout(base *kombifyme.UpstreamResponse) (string, bool) {
	body, _ := base.Body.(map[string]any)
	raw, present := body["layout"]
	if !present || raw == nil {
		return "", true
	}
	value, isString := raw.(string)
	switch value = strings.TrimSpace(value); {
	case isString && (value == layoutFlat || value == layoutZone):
		return value, true
	default:
		return "", false
	}
}

var paperworkCallbackHostname = regexp.MustCompile(
	`^(?:[a-z0-9](?:[a-z0-9-]{0,46}[a-z0-9])?-paperwork-[0-9a-f]{4}|paperwork-[0-9a-f]{4}\.[a-z0-9](?:[a-z0-9-]{0,46}[a-z0-9])?)\.kombify\.me$`,
)

// isPaperworkCallbackHostname reports whether a registered kombify.me address is
// one of the two exact managed Paperwork callback hostnames: flat
// (<base>-paperwork-<hex4>.kombify.me) or zone (paperwork-<hex4>.<base>.kombify.me).
func isPaperworkCallbackHostname(ref string) bool {
	return strings.Contains(ref, "paperwork-") && paperworkCallbackHostname.MatchString(ref)
}

// MeRegistration is the Guard binding of one server at kombify.me.
type MeRegistration struct {
	TenantID, ServerID, WorkerID string
	Address                      kombifyme.ManagedAddress
	KeyThumbprint                string
	Generation                   int64
	Routes                       []string
	// KeySuccession proves a routine renewal: without it kombify.me takes a new
	// key for a new server binding.
	KeySuccession []string
}

// RegisterServer binds the server, its key and its routes at kombify.me. A
// higher generation replaces worker and key and closes the old key's sessions.
func (m *Me) RegisterServer(ctx context.Context, in MeRegistration) error {
	request := map[string]any{
		"tenant_id": in.TenantID, "server_id": in.ServerID, "owner_ref": in.Address.OwnerRef, "stack_ref": in.Address.StackRef,
		"worker_id": in.WorkerID, "guard_key_thumbprint": in.KeyThumbprint, "generation": in.Generation, "routes": in.Routes,
	}
	if len(in.KeySuccession) > 0 {
		request["key_succession"] = in.KeySuccession
	}
	response, err := m.client.Forward(ctx, http.MethodPut, "guard/servers", request, "")
	if err != nil {
		return meFailure(err)
	}
	body, _ := response.Body.(map[string]any)
	if generation, _ := body["generation"].(float64); int64(generation) != in.Generation || body["state"] != "active" {
		return &MeError{Status: http.StatusBadGateway, ReasonCode: "binding_unproven"}
	}
	return nil
}

// RevokeServer detaches one server up to generation. It succeeds only when
// kombify.me says that it keeps every registration up to there out, also one that
// is still on its way to it, or that it holds a higher generation by now and
// changed nothing. That it does not know the server is no such answer.
func (m *Me) RevokeServer(ctx context.Context, tenantID, serverID string, generation int64, reason string) error {
	response, err := m.client.Forward(ctx, http.MethodPost, "guard/servers/revoke", map[string]any{
		"tenant_id": tenantID, "server_id": serverID, "generation": generation, "reason": reason,
	}, "")
	if err != nil {
		if failure := meFailure(err); !saysMe(failure, http.StatusConflict, "binding_superseded") {
			return failure
		}
		return nil
	}
	body, _ := response.Body.(map[string]any)
	through, _ := body["revoked_through"].(float64)
	if response.Status != http.StatusOK || body["state"] != "revoked" || through != math.Trunc(through) || int64(through) < generation {
		return &MeError{Status: http.StatusBadGateway, ReasonCode: "revocation_unproven", Retryable: true}
	}
	return nil
}

// DeregisterBinding removes every kombify.me subdomain, install-zone wildcard
// record and tunnel of one managed-address binding and proves nothing remains
// through an independent readback. It is idempotent: a binding kombify.me holds
// no routes for succeeds with zero remaining routes.
func (m *Me) DeregisterBinding(ctx context.Context, address kombifyme.ManagedAddress) error {
	if strings.TrimSpace(address.OwnerRef) == "" || strings.TrimSpace(address.StackRef) == "" {
		return &MeError{Status: http.StatusBadRequest, ReasonCode: "binding_missing"}
	}
	response, err := m.client.Forward(ctx, http.MethodPost, "subdomains/deregister", map[string]any{
		"binding": address.Binding(),
	}, "")
	if err != nil {
		return meFailure(err)
	}
	body, _ := response.Body.(map[string]any)
	if !deregisterReceiptMatches(body, address) {
		return &MeError{Status: http.StatusBadGateway, ReasonCode: "deregistration_unproven", Retryable: true}
	}
	readback, err := m.client.Forward(ctx, http.MethodGet, "subdomains?binding_stack_ref="+url.QueryEscape(address.StackRef), nil, "")
	if err != nil {
		return meFailure(err)
	}
	routes, ok := readback.Body.([]any)
	if !ok || len(routes) != 0 {
		return &MeError{Status: http.StatusBadGateway, ReasonCode: "deregistration_unproven", Retryable: true}
	}
	return nil
}

func deregisterReceiptMatches(body map[string]any, address kombifyme.ManagedAddress) bool {
	if body == nil {
		return false
	}
	remaining, ok := body["remaining"].(float64)
	if !ok || remaining != 0 {
		return false
	}
	binding, ok := body["binding"].(map[string]any)
	if !ok {
		return false
	}
	ownerRef, _ := binding["owner_ref"].(string)
	stackRef, _ := binding["stack_ref"].(string)
	if strings.TrimSpace(ownerRef) != address.OwnerRef || strings.TrimSpace(stackRef) != address.StackRef {
		return false
	}
	if !recordsInStates(body, "origin_records", "absent", "retained_in_use") ||
		!recordsInStates(body, "zone_records", "absent") ||
		!tunnelReceiptsAbsent(body) {
		return false
	}
	return true
}

func recordsInStates(body map[string]any, key string, allowed ...string) bool {
	raw, present := body[key]
	if !present || raw == nil {
		return true
	}
	items, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			return false
		}
		name, _ := entry["name"].(string)
		state, _ := entry["state"].(string)
		if strings.TrimSpace(name) == "" {
			return false
		}
		matched := false
		for _, want := range allowed {
			if state == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func tunnelReceiptsAbsent(body map[string]any) bool {
	raw, present := body["tunnel_records"]
	if !present || raw == nil {
		return true
	}
	items, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			return false
		}
		if tunnel, _ := entry["tunnel"].(string); tunnel != "absent" {
			return false
		}
		if !recordsInStates(entry, "dns_records", "absent") {
			return false
		}
	}
	return true
}
