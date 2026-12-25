package orchestrator

import (
	"context"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/meenrollment"
)

// ConfigureAddressEnrollment installs what gives a home on the person's own
// server its kombify.me address. It is set before ConfigureStackKitCommander.
func (o *Orchestrator) ConfigureAddressEnrollment(service *meenrollment.Service) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.addressEnrollment = service
}

// meRegistration returns the writer of the stack's kombify.me registration,
// nil for a stack without an address of its own.
func (o *Orchestrator) meRegistration(ctx context.Context, req jobs.StackKitLifecycleRequest) (jobs.MeRegistrationWriter, error) {
	stack, err := o.findStackForJob(ctx, req.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID})
	if err != nil {
		return nil, err
	}
	enrollment, ok := meenrollment.FromStackConfig(stack.config)
	if !ok {
		return nil, nil
	}
	service, wallet := o.addressEnrollment, o.cfg.KombifyWallet
	if service == nil || !wallet.Enabled() {
		return nil, errors.New("this installation cannot renew the home's kombify.me registration")
	}
	scope, ok := kombifywallet.ProjectScope(req.StackID)
	if !ok {
		return nil, errors.New("the stack id is not a kombify Wallet project reference")
	}
	homelab := meenrollment.Homelab{TenantID: req.TenantID, OwnerID: req.OwnerID, StackID: req.StackID}
	return func(ctx context.Context, server jobs.WalletHostTarget) (string, error) {
		base, registration, err := service.Enroll(ctx, homelab, enrollment)
		if err != nil {
			return "", fmt.Errorf("renew the home's kombify.me registration: %w", err)
		}
		defer clear(registration)
		item, err := wallet.Ensure(ctx, req.OwnerID, kombifywallet.ItemSpec{
			Type: kombifywallet.ItemTypeGenericSecret, Scope: scope,
			DisplayName: "kombify.me address " + base,
			Description: "Registration of this home's kombify.me address and tunnel; delivered only to its server.",
			Value:       registration,
			Server:      walletServer(server),
		})
		if err != nil {
			return "", err
		}
		return item.ItemID, nil
	}, nil
}

// ownHomeAddress is the kombify.me address the stored homelab enrolled itself,
// or "".
func (o *Orchestrator) ownHomeAddress(ctx context.Context, tenantID, stackID string) (string, error) {
	store := o.effectiveStackStore()
	if store == nil || tenantID == "" || stackID == "" {
		return "", nil
	}
	stack, err := store.GetStack(ctx, tenantID, stackID)
	if err != nil {
		return "", err
	}
	return jobs.OwnHomeAddress(stack.Config), nil
}

// ReleaseAddress gives a destroyed stack's own kombify.me address up, so it
// no longer counts as one of the account's homelabs.
func (o *Orchestrator) ReleaseAddress(ctx context.Context, tenantID, ownerID, stackID string) error {
	store := o.effectiveStackStore()
	if store == nil || tenantID == "" || ownerID == "" || stackID == "" {
		return nil
	}
	stack, err := store.GetStack(ctx, tenantID, stackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	enrollment, ok := meenrollment.FromStackConfig(stack.Config)
	if !ok || stack.OwnerSubjectID != ownerID {
		return nil
	}
	if o.addressEnrollment == nil {
		return errors.New("this installation cannot release the home's kombify.me address")
	}
	return o.addressEnrollment.Release(ctx, meenrollment.Homelab{TenantID: tenantID, OwnerID: ownerID, StackID: stackID}, enrollment)
}
