// Package routes provides REST API routes for kombifyHomelab.
// This file contains tunnel management routes for Sprint 14 (Seamless Networking).
package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/routes/trust"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/tunnel"
)

// RegisterTunnelRoutes registers tunnel management routes.
// This should be called from main.go during server setup.
// pairing mints the enrollment token of an install command that names none.
func RegisterTunnelRoutes(r *httpx.Router, resolver *tunnel.RegistryURLResolver, pairing trust.RouteStores) {
	if resolver == nil {
		return
	}

	r.GET("/api/v1/tunnel/registry-url", func(e *httpx.Event) error {
		if _, err := requireAuth(e); err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(e.Request.Context(), 90*time.Second)
		defer cancel()

		url, err := connectAddress(ctx, resolver)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, err.Error(), nil)
		}

		response := map[string]any{
			"url":             url,
			"mode":            string(resolver.GetCurrentMode()),
			"connect_command": tunnel.ConnectCommand(url),
			"address_missing": resolver.AddressMissing(url),
		}
		if pin := resolver.LocalBridgePin(url); pin != "" {
			response["lan_pin"] = pin
			response["connect_command"] = ""
		} else if response["address_missing"] == true {
			response["connect_command"] = ""
		}
		return httpx.Success(e, http.StatusOK, response)
	})

	r.GET("/api/v1/tunnel/status", func(e *httpx.Event) error {
		if _, err := requireAuth(e); err != nil {
			return err
		}

		status := resolver.Status()

		return httpx.Success(e, http.StatusOK, map[string]any{
			"mode":         string(status.Mode),
			"url":          status.URL,
			"valid_until":  status.ValidUntil,
			"tunnel_state": status.TunnelStatus.State.String(),
			"tunnel_error": status.TunnelStatus.Error,
			"local_port":   status.TunnelStatus.LocalPort,
			"tunnel_url":   status.TunnelStatus.URL,
		})
	})

	r.POST("/api/v1/tunnel/start", func(e *httpx.Event) error {
		if _, err := requireAuth(e); err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(e.Request.Context(), 90*time.Second)
		defer cancel()

		url, err := resolver.GetRegistryURL(ctx)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, err.Error(), nil)
		}

		response := map[string]any{
			"url":  url,
			"mode": string(resolver.GetCurrentMode()),
		}
		if pin := resolver.LocalBridgePin(url); pin != "" {
			response["lan_pin"] = pin
		}
		return httpx.Success(e, http.StatusOK, response)
	})

	r.POST("/api/v1/tunnel/stop", func(e *httpx.Event) error {
		if _, err := requireAuth(e); err != nil {
			return err
		}

		err := resolver.Stop()
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, err.Error(), nil)
		}

		return httpx.Success(e, http.StatusOK, map[string]any{
			"message": "tunnel stopped",
		})
	})

	// Generate install commands for workers.
	// Tokens are accepted only in the request body so they don't leak through
	// URL logs, browser history, referrers, or reverse-proxy request paths.
	r.POST("/api/v1/tunnel/install-command", func(e *httpx.Event) error {
		return tunnelInstallCommand(e, resolver, pairing)
	})

	// Validate a given URL (used by UI to pre-check custom URLs)
	// POST /api/v1/tunnel/validate-url
	r.POST("/api/v1/tunnel/validate-url", func(e *httpx.Event) error {
		if _, err := requireAuth(e); err != nil {
			return err
		}

		var req struct {
			URL string `json:"url"`
		}

		if err := e.BindBody(&req); err != nil {
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "invalid request body", nil)
		}

		if req.URL == "" {
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "url is required", nil)
		}

		err := tunnel.ValidateURL(req.URL)
		if err != nil {
			return httpx.Success(e, http.StatusOK, map[string]any{
				"valid":   false,
				"error":   err.Error(),
				"message": "This URL cannot be used for worker registration",
			})
		}

		return httpx.Success(e, http.StatusOK, map[string]any{
			"valid":   true,
			"message": "URL is valid for worker registration",
		})
	})

	// Network topology detection endpoint (Sprint 15.2)
	r.GET("/api/v1/tunnel/topology", func(e *httpx.Event) error {
		if _, err := requireAuth(e); err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(e.Request.Context(), 10*time.Second)
		defer cancel()

		detector := tunnel.NewTopologyDetector(resolver.Log())
		topology, err := detector.Detect(ctx)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Topology detection failed", nil)
		}

		return httpx.Success(e, http.StatusOK, topology)
	})
}

// connectAddress resolves the address servers connect to. A self-hosted
// installation that has none at all answers "", which AddressMissing reports.
func connectAddress(ctx context.Context, resolver *tunnel.RegistryURLResolver) (string, error) {
	url, err := resolver.GetRegistryURL(ctx)
	if errors.Is(err, tunnel.ErrNoValidURL) && resolver.AddressMissing("") {
		return "", nil
	}
	return url, err
}

const (
	// installCommandAgentGuidance is the answer to an agent, which gets no
	// command: the command carries the pairing token.
	installCommandAgentGuidance = "No install command was prepared, because it carries a one-time pairing token. The person opens " +
		"Connect server in Homelab (/servers/connect) with their own sign-in and runs the command shown there on the server."
	// guardReinstallAgentGuidance is that answer for mode reinstall-guard. The
	// person's own page offers the command only while the Guard needs it.
	guardReinstallAgentGuidance = "No reinstall command was prepared, because it carries a one-time pairing token. The person opens the " +
		"server's page in its homelab with their own sign-in and chooses \"Get command\" under \"Reinstall the Guard\". " +
		"Homelab offers it there while the server's Guard update state is reinstall_required."
)

// tunnelInstallCommand answers the install commands for a new server. A
// caller that names no pairing token gets a fresh one minted for it. An agent
// gets no command and no token is minted for it (trust.CredentialWithheld).
func tunnelInstallCommand(e *httpx.Event, resolver *tunnel.RegistryURLResolver, pairing trust.RouteStores) error {
	if e.Request.Method != http.MethodPost {
		return httpx.MethodNotAllowed(e, e.Request.Method)
	}
	userID, err := requireAuth(e)
	if err != nil {
		return err
	}

	var req struct {
		Token string `json:"token"`
		// Mode "reinstall-guard" answers the command that brings the Guard of an
		// enrolled server forward in place; the capability only downloads it.
		Mode string `json:"mode"`
		// EnvironmentClass classifies the server being enrolled ("local" or "cloud").
		EnvironmentClass string `json:"environment_class"`
	}
	if err := e.BindBody(&req); err != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "invalid request body", nil)
	}
	envClass := strings.ToLower(strings.TrimSpace(req.EnvironmentClass))
	if envClass != "" && envClass != "local" && envClass != "cloud" {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "environment_class must be local or cloud", nil)
	}
	connect := req.Mode == "connect"
	if connect && req.Token != "" {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "connect prepares a fresh pairing", nil)
	}
	reinstall := req.Mode == installCommandModeReinstallGuard
	if req.Mode != "" && req.Mode != installCommandModeInstall && !reinstall && !connect {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "mode must be install, connect or reinstall-guard", nil)
	}
	tokenName := "Install command"
	if reinstall {
		tokenName = "Guard reinstall"
	}

	ctx, cancel := context.WithTimeout(e.Request.Context(), 90*time.Second)
	defer cancel()

	if connect {
		registryURL, err := connectAddress(ctx, resolver)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Connection origin is unavailable", nil)
		}
		if resolver.AddressMissing(registryURL) {
			return httpx.Success(e, http.StatusOK, map[string]any{"command": "", "registry_url": registryURL, "address_missing": true})
		}
	}

	withheld := trust.CredentialWithheld(ctx)
	binaryPins := ""
	if !connect && !withheld {
		// Fail closed before minting a pairing token when a signed Guard
		// release lacks fresh policy, provenance, or artifact signatures.
		_, pins, status, msg := verifiedGuardInstallPins(time.Now().UTC(), nil)
		if status != 0 {
			return httpx.Error(e, status, ksapi.ErrCodeUnavailable, msg, nil)
		}
		binaryPins = formatGuardBinaryPins(pins)
	}
	var minted *trust.MintedStackPairing
	if req.Token == "" || withheld {
		// No token is minted for a command that cannot be generated.
		registryURL, err := resolver.GetRegistryURL(ctx)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, err.Error(), nil)
		}
		if pairing.Workers == nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Pairing token authority is temporarily unavailable", map[string]any{
				"reason_code": "pairing_token_authority_unavailable", "retryable": true,
			})
		}
		tenantID, err := tenantguard.TenantScope(requestExplicitTenantID(e), userID, "homelab.trust.pairing-tokens.create")
		if err != nil {
			return err
		}
		if withheld {
			guidance := installCommandAgentGuidance
			if reinstall {
				guidance = guardReinstallAgentGuidance
			}
			return httpx.Success(e, http.StatusOK, map[string]any{"registry_url": registryURL, "guidance": guidance})
		}
		token, err := trust.MintStackPairingTokenOnly(ctx, pairing, tenantID, userID, nil, trust.PairingTokenParams{
			Name:             tokenName,
			EnvironmentClass: envClass,
		})
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, token.FailureMessage(), nil)
		}
		minted, req.Token = &token, token.Token
	}

	if connect {
		registryURL, err := resolver.GetRegistryURL(ctx)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Connection origin is unavailable", nil)
		}
		command, pin := tunnel.ConnectCommand(registryURL), resolver.LocalBridgePin(registryURL)
		if pin != "" {
			command = ""
		}
		e.Response.Header().Set("Cache-Control", "no-store")
		return httpx.Success(e, http.StatusOK, map[string]any{
			"command":      command,
			"pairing":      minted.Token,
			"expires_at":   minted.ExpiresAt,
			"registry_url": registryURL,
			"lan_pin":      pin,
		})
	}
	if reinstall {
		return tunnelGuardReinstallCommand(ctx, e, resolver, req.Token, binaryPins, minted)
	}
	linuxCmd, err := resolver.GenerateInstallCommandWithPins(ctx, req.Token, binaryPins)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, err.Error(), nil)
	}

	windowsCmd, err := resolver.GenerateInstallCommandPS(ctx, req.Token)
	if errors.Is(err, tunnel.ErrLANBridgeLinuxOnly) {
		windowsCmd, err = "", nil
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, err.Error(), nil)
	}

	registryURL, _ := resolver.GetRegistryURL(ctx)

	response := map[string]any{
		"linux":        linuxCmd,
		"registry_url": registryURL,
	}
	// The LAN bridge has no Windows command; the key is then absent.
	if windowsCmd != "" {
		response["windows"] = windowsCmd
	}
	if minted != nil {
		response["pairing_token_id"] = minted.TokenID
		response["expires_at"] = minted.ExpiresAt
	}
	return httpx.Success(e, http.StatusOK, response)
}

// Install command modes of POST /api/v1/tunnel/install-command.
const (
	installCommandModeInstall        = "install"
	installCommandModeReinstallGuard = "reinstall-guard"
)

// tunnelGuardReinstallCommand answers the Linux command that reinstalls the
// Guard of an enrolled server in place. The Guard is a Linux service, so there
// is no Windows command.
func tunnelGuardReinstallCommand(ctx context.Context, e *httpx.Event, resolver *tunnel.RegistryURLResolver, token, binaryPins string, minted *trust.MintedStackPairing) error {
	linuxCmd, err := resolver.GenerateGuardReinstallCommandWithPins(ctx, token, binaryPins)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, err.Error(), nil)
	}
	registryURL, _ := resolver.GetRegistryURL(ctx)
	response := map[string]any{"linux": linuxCmd, "registry_url": registryURL}
	if minted != nil {
		response["pairing_token_id"] = minted.TokenID
		response["expires_at"] = minted.ExpiresAt
	}
	return httpx.Success(e, http.StatusOK, response)
}
