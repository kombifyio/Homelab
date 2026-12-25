package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/discovery"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/remoteguard"
)

type wizardRemoteSSHTester interface {
	TestSSH(ctx context.Context, host string, port int, username, password string) error
	TestSSHWithKey(ctx context.Context, host string, port int, username, privateKey string) error
}

type wizardRemoteSSHTestRequest struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	User        string `json:"user"`
	AuthMethod  string `json:"auth_method"`
	Password    string `json:"password,omitempty"`
	SSHKeyLabel string `json:"ssh_key_label,omitempty"`
	PrivateKey  string `json:"private_key,omitempty"`
	// SSHWalletItemID names the kombify Wallet node access item to test with.
	// A deployment that reads the kombify Wallet requires it and refuses
	// Password, SSHKeyLabel and PrivateKey; a legacy deployment refuses it.
	SSHWalletItemID string `json:"ssh_wallet_item_id,omitempty"`
}

func (h wizardRouteHandlers) testRemoteSSH(e *httpx.Event) error {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	if h.cfg.RemoteSSHTester == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Remote SSH testing is not configured", map[string]any{
			inventoryReasonCodeField:          "wizard_remote_ssh_unavailable",
			managedRuntimeDetailsRetryableKey: true,
		})
	}

	login, handled, err := h.readRemoteSSHLogin(e, ownerID, "homelab.wizard.remote.test-ssh")
	if handled {
		return err
	}
	target := login.credentials
	var testErr error
	if target.PrivateKey == "" {
		testErr = h.cfg.RemoteSSHTester.TestSSH(e.Request.Context(), target.Host, target.Port, target.User, target.Password)
	} else {
		testErr = h.cfg.RemoteSSHTester.TestSSHWithKey(e.Request.Context(), target.Host, target.Port, target.User, target.PrivateKey)
	}
	if testErr != nil {
		return httpx.Success(e, http.StatusOK, map[string]any{
			routeSuccessField: false,
			routeErrorField:   testErr.Error(),
		})
	}
	answer := map[string]any{
		routeSuccessField: true,
		routeMessageField: "SSH connection successful",
	}
	if h.cfg.ServerReach != nil {
		// Only a proven "no connection" is reported. A server without curl, for
		// example, leaves the question open and the setup answers it.
		if reachErr := h.cfg.ServerReach(e.Request.Context(), login.tenantID, target); remoteguard.IsUnreachable(reachErr) {
			answer["homelab_reachable"] = false
		}
	}
	return httpx.Success(e, http.StatusOK, answer)
}

// remoteSSHLogin is the checked target and login of one connect-remote call.
type remoteSSHLogin struct {
	tenantID    string
	ownerID     string
	credentials remoteguard.Credentials
}

// readRemoteSSHLogin checks a connect-remote request and resolves its login:
// the typed password, a stored SSH key or the kombify Vault item. When handled
// is true the answer is already written and err is what the handler returns.
func (h wizardRouteHandlers) readRemoteSSHLogin(e *httpx.Event, ownerID, scope string) (login remoteSSHLogin, handled bool, err error) {
	req, err := decodeWizardRemoteSSHTestRequest(e.Request.Body)
	if err != nil {
		return login, true, httpx.BadRequest(e, "Invalid request body")
	}
	if validationErr := validateWizardRemoteSSHTestRequest(req); validationErr != nil {
		return login, true, httpx.BadRequest(e, validationErr.Error())
	}

	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, scope)
	if tenantErr != nil {
		return login, true, tenantErr
	}
	// An agent tests only a target the person entered in the wizard, before any
	// credential is read (platform-x21l30).
	if preenrollment.AgentCall(e.Request.Context()) && !h.personEnteredRemoteTarget(e.Request.Context(), tenantID, ownerID,
		preenrollment.Target{Host: req.Host, Port: req.Port, User: req.User}) {
		return login, true, preenrollment.Refuse(e)
	}

	password := strings.TrimSpace(req.Password)
	privateKey := strings.TrimSpace(req.PrivateKey)
	authMethod := normalizeWizardRemoteAuthMethod(req.AuthMethod)

	if h.cfg.KombifyWallet != nil {
		access, denial := h.walletNodeAccess(e.Request.Context(), ownerID, req, authMethod)
		if denial != nil {
			return login, true, denial.Write(e)
		}
		defer access.Wipe()
		if authMethod == "password" {
			password = access.Password.Reveal()
		} else {
			privateKey = access.PrivateKey.Reveal()
		}
		// The caller works with the delivered secret; the plain-string copy
		// lives for this request only.
		req.SSHKeyLabel = ""
	} else if strings.TrimSpace(req.SSHWalletItemID) != "" {
		return login, true, kombifywallet.ItemUnsupported().Write(e)
	}

	switch authMethod {
	case "password":
		if password == "" {
			return login, true, httpx.BadRequest(e, "Password is required for password authentication")
		}
	case "ssh-key":
		if privateKey == "" && strings.TrimSpace(req.SSHKeyLabel) != "" {
			resolvedKey, resolveErr := h.resolveWalletCredentialSecret(
				e.Request.Context(),
				tenantID,
				ownerID,
				strings.TrimSpace(req.SSHKeyLabel),
				"ssh_key",
			)
			if resolveErr != nil {
				return login, true, httpx.BadRequest(e, resolveErr.Error())
			}
			privateKey = resolvedKey
		}
		if privateKey == "" {
			return login, true, httpx.BadRequest(e, "Provide an SSH key label that matches a wallet SSH key, or supply a private key for this test")
		}
	default:
		return login, true, httpx.BadRequest(e, "Unsupported authentication method")
	}

	login = remoteSSHLogin{tenantID: tenantID, ownerID: ownerID, credentials: remoteguard.Credentials{
		Host: strings.TrimSpace(req.Host), Port: req.Port, User: strings.TrimSpace(req.User),
	}}
	if authMethod == "password" {
		login.credentials.Password = password
	} else {
		login.credentials.PrivateKey = privateKey
	}
	return login, false, nil
}

// WizardRemoteTargetStacks lists the stacks whose connect-remote target the
// person may have entered.
type WizardRemoteTargetStacks interface {
	ListStacksByTenant(ctx context.Context, tenantID string) ([]controlplane.Stack, error)
}

// personEnteredRemoteTarget reports whether target is the connect-remote
// target the person entered themselves on one of their stacks. A target an
// agent stored, or a planned inventory row, does not count.
func (h wizardRouteHandlers) personEnteredRemoteTarget(ctx context.Context, tenantID, ownerID string, target preenrollment.Target) bool {
	key := target.Key()
	if h.cfg.Stacks == nil || key == "" {
		return false
	}
	stacks, err := h.cfg.Stacks.ListStacksByTenant(ctx, tenantID)
	if err != nil {
		return false
	}
	for _, stack := range stacks {
		if stack.DeletedAt == nil && strings.TrimSpace(stack.OwnerSubjectID) == ownerID && preenrollment.PersonEntered(stack.Config) &&
			preenrollment.StoredTarget(stack.Config).Key() == key {
			return true
		}
	}
	return false
}

// walletNodeAccess resolves the kombify Wallet item a connection test names. A
// deployment that reads the kombify Wallet accepts no label and no secret typed
// into the request, and uses the item only for the host it is saved for.
func (h wizardRouteHandlers) walletNodeAccess(ctx context.Context, ownerID string, req wizardRemoteSSHTestRequest, authMethod string) (*kombifywallet.NodeAccess, *kombifywallet.Denial) {
	itemID := strings.TrimSpace(req.SSHWalletItemID)
	if itemID == "" || strings.TrimSpace(req.SSHKeyLabel) != "" || strings.TrimSpace(req.Password) != "" || strings.TrimSpace(req.PrivateKey) != "" {
		return nil, kombifywallet.ItemRequired()
	}
	if !kombifywallet.IsItemID(itemID) {
		return nil, kombifywallet.ItemInvalid()
	}
	access, err := h.cfg.KombifyWallet.NodeAccess(ctx, ownerID, itemID)
	if err != nil {
		return nil, kombifywallet.Denied(err)
	}
	check := access.RequirePrivateKey
	if authMethod == "password" {
		check = access.RequirePassword
	}
	if err := check(); err != nil {
		access.Wipe()
		return nil, kombifywallet.Denied(err)
	}
	if err := access.RequireHost(req.Host); err != nil {
		access.Wipe()
		return nil, kombifywallet.Denied(err)
	}
	return access, nil
}

func decodeWizardRemoteSSHTestRequest(body io.Reader) (wizardRemoteSSHTestRequest, error) {
	var req wizardRemoteSSHTestRequest
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		return wizardRemoteSSHTestRequest{}, err
	}
	if req.Port == 0 {
		req.Port = 22
	}
	return req, nil
}

func validateWizardRemoteSSHTestRequest(req wizardRemoteSSHTestRequest) error {
	if strings.TrimSpace(req.Host) == "" {
		return errors.New("host is required")
	}
	if strings.TrimSpace(req.User) == "" {
		return errors.New("user is required")
	}
	if req.Port < 1 || req.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	return nil
}

func normalizeWizardRemoteAuthMethod(value string) string {
	switch strings.TrimSpace(strings.ToLower(value)) {
	case "password":
		return "password"
	default:
		return "ssh-key"
	}
}

func (h wizardRouteHandlers) resolveWalletCredentialSecret(
	ctx context.Context,
	tenantID, ownerID, label, kind string,
) (string, error) {
	if h.cfg.Wallet == nil {
		return "", errors.New("wallet is not configured; store the SSH key in your wallet before testing by label")
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return "", errors.New("SSH key label is required")
	}
	items, err := h.cfg.Wallet.ListWalletItems(ctx, tenantID, "")
	if err != nil {
		return "", errors.New("could not load wallet credentials for SSH key lookup")
	}
	for _, item := range items {
		if !walletItemOwnedBy(item.Metadata, ownerID) {
			continue
		}
		name := strings.TrimSpace(walletString(item.Metadata["name"]))
		if !strings.EqualFold(name, label) {
			continue
		}
		itemKind := strings.TrimSpace(firstNonEmptyWallet(
			walletString(item.Metadata["kind"]),
			item.ItemType,
		))
		if itemKind != kind {
			continue
		}
		secret, revealErr := walletRevealField(walletString(item.Metadata["secret"]))
		if revealErr != nil {
			return "", errors.New("could not decrypt the matching wallet credential")
		}
		secret = strings.TrimSpace(secret)
		if secret == "" {
			return "", errors.New("the matching wallet credential has no secret material")
		}
		return secret, nil
	}
	return "", errors.New("no wallet credential matched the SSH key label")
}

// discoveryRemoteSSHAdapter exposes key-based and password-based probes from
// the shared discovery service without LAN ownership checks.
type discoveryRemoteSSHAdapter struct {
	service *discovery.Service
}

func NewDiscoveryRemoteSSHAdapter(service *discovery.Service) wizardRemoteSSHTester {
	if service == nil {
		return nil
	}
	return discoveryRemoteSSHAdapter{service: service}
}

func (a discoveryRemoteSSHAdapter) TestSSH(ctx context.Context, host string, port int, username, password string) error {
	return a.service.TestSSH(ctx, host, port, username, password)
}

func (a discoveryRemoteSSHAdapter) TestSSHWithKey(ctx context.Context, host string, port int, username, privateKey string) error {
	return a.service.TestSSHWithKey(ctx, host, port, username, privateKey)
}

var _ wizardRemoteSSHTester = discoveryRemoteSSHAdapter{}
