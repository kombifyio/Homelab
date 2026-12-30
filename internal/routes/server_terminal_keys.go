package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/executionchannel"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/middleware"
	"golang.org/x/crypto/ssh"
)

func (h *serverTerminalHandlers) authorizeUserKey(e *httpx.Event) error {
	server, ownerID, err := h.ownedServer(e, "homelab.servers.access.authorize-key")
	if err != nil || server == nil {
		return err
	}
	if serverTerminalDemoRestricted(e.Request.Context(), server.TenantID, ownerID) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"This action is disabled on the kombify demo account", demoRestrictedDetails("runtime_ssh"))
	}
	if h.wallet == nil && h.kombify == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wallet custody is unavailable", nil)
	}
	if !executionchannel.OwnerSSHAccessFromMetadata(server.Metadata).Enabled() {
		return ownerSSHAccessDisabled(e)
	}
	var request authorizeServerKeyRequest
	if bindErr := e.BindBody(&request); bindErr != nil || !request.Confirm || strings.TrimSpace(request.WalletItemID) == "" {
		return httpx.BadRequest(e, "A confirmed Wallet SSH key is required", nil)
	}
	timestamp := firstNonEmptyWallet(request.ReauthTimestamp, e.Request.Header.Get("X-Kombify-Reauth-Timestamp"), e.Request.Header.Get("X-Homelab-Reauth-Timestamp"))
	signature := firstNonEmptyWallet(request.ReauthSignature, e.Request.Header.Get("X-Kombify-Reauth-Signature"), e.Request.Header.Get("X-Homelab-Reauth-Signature"))
	// The same rule as opening a terminal: through the Gateway the signed
	// sign-in time alone decides, and no HMAC or session proof stands in.
	reauthenticated := false
	if middleware.IsEdgeAuthenticated(e.Request.Context()) {
		reauthenticated = h.edgeSignInFresh(e, *server, ownerID)
	} else {
		reauthenticated = h.validReauth(e.Request.Context(), ownerID, server.ID, timestamp, signature)
	}
	if !reauthenticated {
		h.audit(e.Request.Context(), *server, ownerID, "server_ssh_key_denied", "warning", map[string]any{"error_class": "reauth_required"})
		return stepUpRequired(e, "Fresh server-access re-authentication required", serverAccessStepUpReason)
	}
	publicKey, userFingerprint, ok := h.userPublicKey(e, *server, ownerID, strings.TrimSpace(request.WalletItemID))
	if !ok {
		return nil
	}
	target, targetErr := h.resolveTarget(e.Request.Context(), *server, ownerID)
	if targetErr != nil || !executionchannel.HasCredential(target) {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Managed server access is unavailable", nil)
	}
	hostFingerprint, _, _, hostErr := executionchannel.PinnedHostKey(target.SSHHostKey)
	if hostErr != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Confirmed server host key is required", nil)
	}
	installCtx, cancel := context.WithTimeout(e.Request.Context(), 30*time.Second)
	defer cancel()
	installer := h.installKey
	if installer == nil {
		installer = installAuthorizedKey
	}
	if installErr := installer(installCtx, target, hostFingerprint, publicKey); installErr != nil {
		h.audit(e.Request.Context(), *server, ownerID, "server_ssh_key_denied", "warning", map[string]any{"error_class": "installation_failed"})
		return httpx.Error(e, http.StatusBadGateway, ksapi.ErrCodeUnavailable, "SSH public key installation failed", nil)
	}
	if persistErr := h.persistUserKeyFingerprint(e.Request.Context(), *server, userFingerprint); persistErr != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "SSH key was installed but access evidence could not be persisted; refresh and retry", nil)
	}
	if h.channel != nil {
		if grantErr := h.channel.RecordAuthorizedOwnerKey(e.Request.Context(), *server, executionchannel.OwnerSSHKey{
			Fingerprint: userFingerprint, PublicKey: publicKey,
		}, ownerID); grantErr != nil {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "SSH key was installed but the owner SSH grant could not be persisted; refresh and retry", nil)
		}
	}
	metadata := make(map[string]any, len(server.Metadata)+1)
	for key, value := range server.Metadata {
		metadata[key] = value
	}
	metadata["user_ssh_key_fingerprint"] = userFingerprint
	server.Metadata = metadata
	h.audit(e.Request.Context(), *server, ownerID, "server_ssh_key_authorized", "info", map[string]any{"user_key_fingerprint": userFingerprint})
	return httpx.Success(e, http.StatusOK, h.resolveAccess(e.Request.Context(), *server, ownerID))
}

// userPublicKey reads the SSH public key to authorize. A kombify Wallet item
// id is read through the kombify Wallet (the node access item's public key, or
// the one derived from its private key); any other id is a legacy wallet row.
// When it cannot produce a key it has already answered the request and ok is
// false.
func (h *serverTerminalHandlers) userPublicKey(e *httpx.Event, server controlplane.ServerRuntime, ownerID, itemID string) (publicKey, fingerprint string, ok bool) {
	if h.kombify != nil && kombifywallet.IsItemID(itemID) {
		access, err := h.kombify.NodeAccess(e.Request.Context(), ownerID, itemID)
		if err != nil {
			h.audit(e.Request.Context(), server, ownerID, "server_ssh_key_denied", "warning", map[string]any{"error_class": "wallet_item_unavailable"})
			_ = kombifywallet.Denied(err).Write(e)
			return "", "", false
		}
		defer access.Wipe()
		publicKey, fingerprint, err = access.PublicKeyLine()
		if err != nil {
			_ = kombifywallet.Denied(err).Write(e)
			return "", "", false
		}
		return publicKey, fingerprint, true
	}
	if h.kombify != nil {
		// kombify Wallet mode never reads a legacy wallet_items row.
		_ = kombifywallet.ItemInvalid().Write(e)
		return "", "", false
	}
	if h.wallet == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wallet custody is unavailable", nil)
		return "", "", false
	}
	item, itemErr := h.wallet.GetWalletItem(e.Request.Context(), server.TenantID, itemID)
	if itemErr != nil || item == nil || !walletItemOwnedBy(item.Metadata, ownerID) {
		_ = httpx.NotFound(e, "Wallet SSH key not found")
		return "", "", false
	}
	publicKey, fingerprint, keyErr := walletSSHPublicKey(item)
	if keyErr != nil {
		_ = httpx.BadRequest(e, "Wallet item does not contain a valid SSH public key", nil)
		return "", "", false
	}
	return publicKey, fingerprint, true
}

// ownerSSHAccessDisabled explains why key authorization is refused and how to
// restore it, without dispatching any node change.
func ownerSSHAccessDisabled(e *httpx.Event) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Owner SSH access is disabled for this server", map[string]any{
		"error_code":  "managed_ssh_access_disabled",
		"reason_code": "owner_ssh_access_disabled",
		"retryable":   false,
		"user_guidance": map[string]any{
			"title": "SSH access is turned off",
			"body":  "Direct SSH for this managed server was disabled. No key was installed.",
			"next_steps": []string{
				"Turn SSH access on for this server, then authorize your Wallet SSH key again.",
			},
		},
	})
}

func installAuthorizedKey(ctx context.Context, target *jobs.ManagedRuntimeTarget, hostFingerprint, publicKey string) error {
	client, err := executionchannel.Dial(ctx, target, hostFingerprint)
	if err != nil {
		return err
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	session.Stdin = strings.NewReader(publicKey + "\n")
	done := make(chan error, 1)
	go func() {
		_, runErr := session.CombinedOutput(`set -eu; umask 077; mkdir -p "$HOME/.ssh"; touch "$HOME/.ssh/authorized_keys"; IFS= read -r key; grep -qxF -e "$key" "$HOME/.ssh/authorized_keys" || printf '%s\n' "$key" >> "$HOME/.ssh/authorized_keys"; chmod 700 "$HOME/.ssh"; chmod 600 "$HOME/.ssh/authorized_keys"`)
		done <- runErr
	}()
	select {
	case <-ctx.Done():
		_ = session.Close()
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func walletSSHPublicKey(item *controlplane.WalletItem) (string, string, error) {
	if item == nil {
		return "", "", errors.New("wallet item missing")
	}
	candidates := []string{walletString(item.Metadata["public_key"])}
	for _, line := range strings.Split(walletString(item.Metadata["notes"]), "\n") {
		candidates = append(candidates, strings.TrimSpace(line))
	}
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || len(candidate) > 16*1024 {
			continue
		}
		key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(candidate))
		if err == nil && len(strings.TrimSpace(string(rest))) == 0 {
			return candidate, ssh.FingerprintSHA256(key), nil
		}
	}
	return "", "", errors.New("wallet SSH public key missing")
}

func (h *serverTerminalHandlers) persistUserKeyFingerprint(ctx context.Context, server controlplane.ServerRuntime, fingerprint string) error {
	events, ok := h.servers.(controlplane.ServerEventStore)
	if !ok {
		return errors.New("canonical server event store unavailable")
	}
	for attempt := 0; attempt < 2; attempt++ {
		current, err := h.servers.GetServerRuntime(ctx, server.TenantID, server.ID)
		if err != nil || current == nil {
			return firstNonNilError(err, controlplane.ErrNotFound)
		}
		_, err = events.ApplyServerEvent(ctx, controlplane.ServerEvent{
			TenantID: current.TenantID, ServerID: current.ID, ExpectedRevision: current.Revision,
			Generation: current.Generation, Authority: controlplane.ServerEventAuthorityControlPlane,
			Source: "server-access", SourceID: "server-access", ObservedAt: h.now().UTC(),
			Runtime: controlplane.ServerRuntime{Metadata: map[string]any{"user_ssh_key_fingerprint": fingerprint}},
		})
		if !errors.Is(err, controlplane.ErrConflict) {
			return err
		}
	}
	return controlplane.ErrConflict
}

func firstNonNilError(err, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}
