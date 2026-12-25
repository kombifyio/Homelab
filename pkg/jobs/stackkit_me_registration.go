package jobs

import (
	"context"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// MeRegistrationResultField names the delivery of a home's kombify.me
// registration in a rollout's result.
const MeRegistrationResultField = "me_registration"

// MeRegistrationWriter writes the registration of the home's own kombify.me
// address for server into the owner's Wallet and returns its item id.
type MeRegistrationWriter func(ctx context.Context, server WalletHostTarget) (string, error)

// HomeAddressKeptResultField says that a removal left the home its own
// kombify.me address: the owner had detached its server, where the home goes on.
const HomeAddressKeptResultField = "home_address_kept"

// ReleaseAddressPayloadField is the owner's statement, made with the removal of
// a home on a detached server, that the server no longer exists and the address
// is to be given up as well.
const ReleaseAddressPayloadField = "offline_removal_release_address"

// AddressKeeper records the address a removal leaves to a home its owner
// detached, so that the erasure of the person's data still finds it, and
// reports whether there is one. It must be idempotent.
type AddressKeeper func(ctx context.Context, tenantID, ownerID, stackID string) (kept bool, err error)

// AddressRelease gives a destroyed home's own kombify.me address up again. It
// must be idempotent: a retried destroy calls it again. The entry of a home
// whose server its owner detached is removed without it.
type AddressRelease func(ctx context.Context, tenantID, ownerID, stackID string) error

// deliverMeRegistration seals the registration of the home's own kombify.me
// address to its server; openHomeAddress starts the tunnel with it. A home
// without one gets nil. The registration is renewed on every rollout, so a
// rebuilt server gets it back.
func deliverMeRegistration(ctx context.Context, cfg StackKitLifecycleConfig, jobID string, req StackKitLifecycleRequest, release stackkitrelease.Release) (map[string]interface{}, error) {
	if req.DryRun || cfg.MeRegistration == nil {
		return nil, nil
	}
	write, err := cfg.MeRegistration(ctx, req)
	if err != nil || write == nil {
		return nil, err
	}
	outcome := map[string]interface{}{}
	delivery := req
	delivery.registryProduct = stackkitcommand.MeRegistrationWorkload
	_, _, err = deliverWalletItemToNode(ctx, cfg, jobID+"-me-registration", delivery, release, outcome, func(string, int, string) {}, func(server WalletHostTarget) (string, bool, error) {
		itemID, err := write(ctx, server)
		if err == nil {
			outcome["wallet_item_id"] = itemID
		}
		return itemID, false, err
	})
	return outcome, err
}
