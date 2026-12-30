package trust

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

const (
	homeNodeTestOrigin   = "https://homelab.kombify.io"
	homeNodeTestClientID = "homelab-web-client"
	homeNodeTestSubject  = "auth0|person-a"
	homeNodeTestTenant   = "tenant-a"
	homeNodeTestDevice   = "dvr_01HZY3K4M5N6P7Q8R9S0T1V2W3"
	homeNodeTestProof    = "eyJ0eXAiOiJkcG9wK2p3dCJ9.e30.c2ln"
)

type homeNodeTestMemberships struct {
	membership *controlplane.Membership
	err        error
}

func (m homeNodeTestMemberships) GetMembership(_ context.Context, tenantID, userID string) (*controlplane.Membership, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.membership == nil || m.membership.TenantID != tenantID || m.membership.UserID != userID {
		return nil, controlplane.ErrNotFound
	}
	return m.membership, nil
}

type homeNodeTestGateway struct {
	calls     int
	deviceID  string
	proof     string
	assertion HomeNodeDeviceAssertion
	refusal   *DeviceGatewayRefusal
	err       error
}

func (g *homeNodeTestGateway) ForwardDeviceProof(_ context.Context, deviceID, proof string) (HomeNodeDeviceAssertion, *DeviceGatewayRefusal, error) {
	g.calls++
	g.deviceID, g.proof = deviceID, proof
	return g.assertion, g.refusal, g.err
}

// homeNodeSessionFromCookie stands in for the browser-session verifier: a
// request carries the person's session only with the test cookie.
func homeNodeSessionFromCookie(r *http.Request) (HomeNodeSession, error) {
	if c, err := r.Cookie("homelab_session"); err != nil || c.Value != "valid" {
		return HomeNodeSession{}, errors.New("no session")
	}
	return HomeNodeSession{Subject: homeNodeTestSubject, TenantID: homeNodeTestTenant}, nil
}

func TestHomeNodePairingNeedsEveryBinding(t *testing.T) {
	complete := HomeNodePairingConfig{
		Origin: homeNodeTestOrigin, ClientID: homeNodeTestClientID, Session: homeNodeSessionFromCookie,
		Gateway: &homeNodeTestGateway{}, Memberships: homeNodeTestMemberships{},
		Stores: func() RouteStores { return RouteStores{} },
	}
	if NewHomeNodePairingHandler(complete) == nil {
		t.Fatal("a complete configuration must serve the route")
	}
	for name, mutate := range map[string]func(*HomeNodePairingConfig){
		"origin":      func(c *HomeNodePairingConfig) { c.Origin = "" },
		"client":      func(c *HomeNodePairingConfig) { c.ClientID = "" },
		"session":     func(c *HomeNodePairingConfig) { c.Session = nil },
		"gateway":     func(c *HomeNodePairingConfig) { c.Gateway = nil },
		"memberships": func(c *HomeNodePairingConfig) { c.Memberships = nil },
		"stores":      func(c *HomeNodePairingConfig) { c.Stores = nil },
	} {
		cfg := complete
		mutate(&cfg)
		if NewHomeNodePairingHandler(cfg) != nil {
			t.Fatalf("without %s the route must not exist", name)
		}
	}
}
