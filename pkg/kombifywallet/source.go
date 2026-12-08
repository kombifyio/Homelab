// Package kombifywallet is Homelab's adapter to the central kombify Wallet
// (workspace Wallet plan, slice P3.3). In a hosted deployment that selects
// HOMELAB_WALLET_SOURCE=kombify, Homelab reads and writes every credential
// through the Wallet's product-service API instead of its legacy built-in
// wallet (wallet_items, encrypted with HOMELAB_ENCRYPTION_KEY).
//
// The package wraps kombify-go-common/walletservice. It adds what Homelab
// needs on top of the shared client: the boot switch, the node-access profile
// convention shared with Cloud and the Homelab UI, idempotent item writes, a
// create-right preflight and the mapping of Wallet failures to structured API
// denials. It never reads the environment outside Boot, never logs a value and
// never falls back to the legacy store: a Wallet that cannot answer fails the
// operation closed.
package kombifywallet

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/gocommon/walletservice"

	"github.com/kombifyio/homelab/pkg/config"
)

// Source says where Homelab keeps the credentials of its users.
type Source string

const (
	// SourceLegacy is the built-in wallet (wallet_items). It is the default and
	// the only source of Windows Standalone and self-hosted installations.
	SourceLegacy Source = "legacy"
	// SourceKombify is the central kombify Wallet. It is valid only in SaaS.
	SourceKombify Source = "kombify"
)

// Environment names. The service secret is the Homelab-only Gateway secret
// that already signs Gateway Connect calls; the Wallet routes accept no other.
const (
	EnvSource                 = "HOMELAB_WALLET_SOURCE"
	EnvServiceURL             = "HOMELAB_WALLET_SERVICE_URL"
	EnvRecipientKey           = "HOMELAB_WALLET_RECIPIENT_KEY"
	EnvRecipientGeneration    = "HOMELAB_WALLET_RECIPIENT_GENERATION"
	EnvCaptureKeyThumbprint   = "HOMELAB_WALLET_CAPTURE_KEY_THUMBPRINT"
	EnvServiceSecret          = "HOMELAB_GATEWAY_CONNECT_SERVICE_SECRET"
	envSharedServiceSecret    = "SERVICE_AUTH_SECRET"
	envSharedServiceSecretNxt = "SERVICE_AUTH_SECRET_NEXT"

	// ServiceID is Homelab's service id at the Wallet.
	ServiceID = "homelab"
	// DefaultServiceURL is the Gateway origin that serves /v1/wallet/service/*.
	DefaultServiceURL = "https://api.kombify.io"
)

// ParseSource reads HOMELAB_WALLET_SOURCE. An empty value is the legacy
// default; anything else must name a source.
func ParseSource(raw string) (Source, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(SourceLegacy):
		return SourceLegacy, nil
	case string(SourceKombify):
		return SourceKombify, nil
	default:
		return "", fmt.Errorf("%s must be %q or %q", EnvSource, SourceLegacy, SourceKombify)
	}
}

// IsKombify reports whether the source is the central kombify Wallet.
func (s Source) IsKombify() bool { return s == SourceKombify }

// Normalized returns the source, or the legacy default for an unset value, so
// an API response never reports an empty source.
func (s Source) Normalized() Source {
	if s == SourceKombify {
		return SourceKombify
	}
	return SourceLegacy
}

// Boot resolves the Wallet source for a deployment and builds the Wallet
// client when the source is kombify. The client is nil for the legacy source,
// which is how every caller tells the two modes apart.
//
// A kombify source fails the boot, with a message that names the setting and
// never a value, when the deployment is not SaaS or when the Wallet client
// configuration is incomplete. Nothing falls back to the legacy store.
func Boot(mode config.DeploymentMode, getenv func(string) string) (*Client, Source, error) {
	if getenv == nil {
		return nil, "", errors.New("kombify wallet boot requires an environment reader")
	}
	source, err := ParseSource(getenv(EnvSource))
	if err != nil {
		return nil, "", err
	}
	if !source.IsKombify() {
		return nil, SourceLegacy, nil
	}
	if !mode.IsSaaS() {
		return nil, "", fmt.Errorf("%s=%s is valid only in SaaS deployments; self-hosted and Windows Standalone installations keep the legacy wallet", EnvSource, SourceKombify)
	}
	// The per-caller Ed25519 identity signs the token when configured; the
	// dedicated service secret stays the HS256 fallback during transition.
	var signingKey ed25519.PrivateKey
	var signingKeyID string
	if rawKey := strings.TrimSpace(getenv(servicecall.EnvEd25519PrivateKey)); rawKey != "" {
		kid, key, parseErr := servicecall.ParseSigningKey(rawKey)
		if parseErr != nil {
			return nil, "", fmt.Errorf("%s=%s: %s: %w", EnvSource, SourceKombify, servicecall.EnvEd25519PrivateKey, parseErr)
		}
		signingKeyID, signingKey = kid, key
	}
	secret := strings.TrimSpace(getenv(EnvServiceSecret))
	switch {
	case secret == "" && signingKey == nil:
		return nil, "", fmt.Errorf("%s=%s requires %s or %s (Homelab Runtime's own Gateway service credential)", EnvSource, SourceKombify, servicecall.EnvEd25519PrivateKey, EnvServiceSecret)
	case secret != "" && secret == strings.TrimSpace(getenv(envSharedServiceSecret)):
		return nil, "", fmt.Errorf("%s must differ from %s; the Wallet routes never accept the shared secret", EnvServiceSecret, envSharedServiceSecret)
	case secret != "" && secret == strings.TrimSpace(getenv(envSharedServiceSecretNxt)):
		return nil, "", fmt.Errorf("%s must differ from %s; the Wallet routes never accept the shared secret", EnvServiceSecret, envSharedServiceSecretNxt)
	}
	origin := strings.TrimSpace(getenv(EnvServiceURL))
	if origin == "" {
		origin = DefaultServiceURL
	}
	wallet := walletservice.New(walletservice.Config{
		Origin:               origin,
		ServiceID:            ServiceID,
		ServiceSecret:        secret,
		SigningKey:           signingKey,
		SigningKeyID:         signingKeyID,
		RecipientKey:         getenv(EnvRecipientKey),
		RecipientGeneration:  getenv(EnvRecipientGeneration),
		CaptureKeyThumbprint: getenv(EnvCaptureKeyThumbprint),
	})
	// go-common v0.8.2 admits a keyless client; Homelab's custody paths always
	// need the recipient key, so a missing key still fails boot.
	if strings.TrimSpace(getenv(EnvRecipientKey)) == "" {
		return nil, "", fmt.Errorf("%s=%s is not usable: wallet client recipient_key_missing (check %s)", EnvSource, SourceKombify, EnvRecipientKey)
	}
	if !wallet.Enabled() {
		return nil, "", fmt.Errorf("%s=%s is not usable: wallet client %s (check %s, %s, %s, %s and %s)",
			EnvSource, SourceKombify, wallet.DisabledReason(), EnvServiceURL, servicecall.EnvEd25519PrivateKey, EnvServiceSecret, EnvRecipientKey, EnvRecipientGeneration)
	}
	return New(wallet), SourceKombify, nil
}
