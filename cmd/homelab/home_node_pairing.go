package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"
	"github.com/kombifyio/homelab/internal/gocommon/servicecall"

	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/internal/routes/trust"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/trustedproxy"
)

// newHomeNodePairingHandler returns the one-click Home Node pairing route
// (POST /api/v2/home-node/pairing, platform-cq9chd), or nil where the device
// sign-in cannot exist either: no hosted Homelab origin, no browser-session
// policy, no Auth0 provider of the kombify issuer, no Ed25519 service identity.
// The decisions live in internal/routes/trust; this wires the session, the
// Gateway forward of the device sign-in and the pairing-token stores.
func newHomeNodePairingHandler(boot *v2Boot, provider *oidcclient.Provider, origin string) http.Handler {
	if boot == nil || !boot.saasMode || boot.browserSessions == nil || boot.authStore == nil ||
		origin != "https://homelab.kombify.io" || provider == nil || provider.Kind() != oidcclient.KindAuth0 ||
		strings.TrimRight(strings.TrimSpace(provider.Issuer()), "/") != deviceSignInIssuer {
		return nil
	}
	call := newDeviceGatewayCall()
	if call == nil {
		return nil
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	handler := trust.NewHomeNodePairingHandler(trust.HomeNodePairingConfig{
		Origin:   origin,
		ClientID: provider.ClientID(),
		// The cookie pair the browser login and the device sign-in mint: the
		// session and its origin anchor, both verified and naming one identity.
		Session: func(r *http.Request) (trust.HomeNodeSession, error) {
			transfer, err := boot.browserSessions.VerifyTransfer(r)
			if err != nil {
				return trust.HomeNodeSession{}, err
			}
			return trust.HomeNodeSession{Subject: transfer.Claims.Subject, TenantID: transfer.Claims.TenantID}, nil
		},
		Gateway: homeNodeGatewayForwarder{
			call: call.WithHTTPClient(&http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: noRedirect}),
		},
		Memberships: boot.authStore,
		Stores: func() trust.RouteStores {
			return trust.RouteStores{Workers: workerControlPlaneStore(boot)}
		},
		GuardBinaryPins: func() (string, error) {
			return routes.VerifiedGuardBinaryPins(time.Now().UTC())
		},
		Log: logger.Default().Logger,
	})
	if handler == nil {
		return nil
	}
	// One budget per client address, like the device sign-in: each pairing
	// spends one Gateway nonce of this server's address.
	limiter := middleware.NewRateLimiter(deviceSignInRateLimitRPS, deviceSignInRateLimitBurst)
	return limitDeviceSignInByIP(limiter, trustedproxy.FromEnv(), handler)
}

// homeNodeGatewayForwarder has the Gateway check the device proof of the
// pairing route; no assertion is issued for it.
type homeNodeGatewayForwarder struct {
	call *servicecall.Client
}

func (f homeNodeGatewayForwarder) ForwardDeviceProof(ctx context.Context, deviceID, proof string) (trust.HomeNodeDeviceAssertion, *trust.DeviceGatewayRefusal, error) {
	answer, refusal, err := checkDeviceProof(ctx, f.call, deviceID, proof)
	if err != nil || refusal != nil {
		return trust.HomeNodeDeviceAssertion{}, refusal, err
	}
	return trust.HomeNodeDeviceAssertion{
		DeviceID: answer.DeviceID,
		ClientID: answer.ClientID,
		Subject:  answer.Subject,
	}, nil, nil
}
