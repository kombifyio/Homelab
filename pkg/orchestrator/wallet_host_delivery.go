package orchestrator

import (
	"context"
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
)

// walletHostDeliveryAdapter seals kombify Wallet items to StackKits nodes for
// ai_provider through the configured Wallet client.
type walletHostDeliveryAdapter struct {
	wallet    *kombifywallet.Client
	authority kombifywallet.HostAuthority
}

// walletHostDelivery returns nil unless both the Wallet and its delivering key
// are configured, so ai_provider fails closed.
func walletHostDelivery(wallet *kombifywallet.Client, authority *kombifywallet.HostAuthority) jobs.WalletHostDelivery {
	if !wallet.Enabled() || authority == nil {
		return nil
	}
	return walletHostDeliveryAdapter{wallet: wallet, authority: *authority}
}

func (a walletHostDeliveryAdapter) Authority() (string, string, error) {
	if a.authority.Key == "" || a.authority.KeyID == "" {
		return "", "", errors.New("kombify Wallet delivering key is not configured")
	}
	return a.authority.Key, a.authority.KeyID, nil
}

func (a walletHostDeliveryAdapter) DeliverItem(ctx context.Context, owner, itemID string, rotate bool, target jobs.WalletHostTarget, statement []byte, challenge string, expiresAt time.Time) (jobs.WalletHostEnvelope, error) {
	sealed, err := a.wallet.HostDeliver(ctx, owner, itemID, rotate, target.SiteRef, target.NodeRef, kombifywallet.PlacementRef(target.AgentID), statement, challenge, expiresAt)
	if err != nil {
		return jobs.WalletHostEnvelope{}, err
	}
	return jobs.WalletHostEnvelope{Envelope: sealed.Envelope, Version: sealed.Version}, nil
}

// identityJoinWalletAdapter stores a joined server's sign-in client secret
// as a generic secret of that server's deployment in the owner's kombify
// Wallet, from where host delivery seals it to the server.
type identityJoinWalletAdapter struct {
	wallet *kombifywallet.Client
}

// identityJoinWallet returns nil unless the Wallet and its delivering key are
// configured, so the homelab identity join fails closed.
func identityJoinWallet(wallet *kombifywallet.Client, authority *kombifywallet.HostAuthority) jobs.HomelabIdentityJoinWallet {
	if !wallet.Enabled() || authority == nil {
		return nil
	}
	return identityJoinWalletAdapter{wallet: wallet}
}

func (a identityJoinWalletAdapter) StoreIdentityClientSecret(ctx context.Context, owner, stackID, clientID string, server jobs.WalletHostTarget, secret []byte) (string, bool, error) {
	scope, ok := kombifywallet.ProjectScope(stackID)
	if !ok {
		return "", false, errors.New("the stack id is not a kombify Wallet project reference")
	}
	result, err := a.wallet.Ensure(ctx, owner, kombifywallet.ItemSpec{
		Type: kombifywallet.ItemTypeGenericSecret, DisplayName: "Homelab sign-in client " + clientID, Scope: scope,
		Description: "Client secret of this server's TinyAuth at the homelab Authority's Pocket ID; delivered only to this server.",
		Value:       secret,
		Server:      walletServer(server),
	})
	if err != nil {
		return "", false, err
	}
	return result.ItemID, result.Versioned, nil
}

// walletServer is the node an item Homelab writes for one server is sealed to.
func walletServer(target jobs.WalletHostTarget) *kombifywallet.HostTarget {
	return &kombifywallet.HostTarget{SiteRef: target.SiteRef, NodeRef: target.NodeRef, TenantRef: target.TenantRef, OwnerPublicKey: target.OwnerPublicKey}
}
