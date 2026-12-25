package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/specv2"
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
	// A home that went home-only keeps its address reserved, but its server
	// needs no registration until it is reached from outside again.
	if !ok || req.Operation != jobs.StackKitLifecycleHomeReach && jobs.OwnHomeAddress(stack.config) == "" {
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
// no longer counts as one of the account's homelabs. Of a homelab whose record
// is removed it gives up the address the removal had left to the home: only the
// erasure of the person's data asks for that.
func (o *Orchestrator) ReleaseAddress(ctx context.Context, tenantID, ownerID, stackID string) error {
	store := o.effectiveStackStore()
	if store == nil || tenantID == "" || ownerID == "" || stackID == "" {
		return nil
	}
	read := meenrollment.FromStackConfig
	stack, err := store.GetStack(ctx, tenantID, stackID)
	if archive, archived := store.(controlplane.ArchivedStackReceiptReader); archived && errors.Is(err, controlplane.ErrNotFound) {
		read = meenrollment.KeptFromStackConfig
		stack, err = archive.GetStackIncludingDeleted(ctx, tenantID, stackID)
	}
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	enrollment, ok := read(stack.Config)
	if !ok || stack.OwnerSubjectID != ownerID {
		return nil
	}
	if o.addressEnrollment == nil {
		return errors.New("this installation cannot release the home's kombify.me address")
	}
	return o.addressEnrollment.Release(ctx, meenrollment.Homelab{TenantID: tenantID, OwnerID: ownerID, StackID: stackID}, enrollment)
}

// keepAddress records the enrollment a removed homelab leaves to its home, which
// goes on without this installation, and reports whether that home has an
// address of its own. A repeat changes nothing.
func (o *Orchestrator) keepAddress(ctx context.Context, tenantID, ownerID, stackID string) (bool, error) {
	store := o.effectiveStackStore()
	if store == nil || tenantID == "" || ownerID == "" || stackID == "" {
		return false, nil
	}
	for attempt := 0; ; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) {
			return false, nil // An earlier attempt removed the record after this step and reported it.
		}
		if err != nil {
			return false, err
		}
		if stack.OwnerSubjectID != ownerID {
			return false, controlplane.ErrNotFound
		}
		holds := jobs.HoldsOwnHomeAddress(stack.Config)
		enrollment, ok := meenrollment.FromStackConfig(stack.Config)
		if _, kept := meenrollment.KeptFromStackConfig(stack.Config); !ok || kept {
			return holds, nil
		}
		config := cloneProvisionSpec(stack.Config)
		config[meenrollment.KeptConfigKey] = enrollment.KeptMap()
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		})
		if !errors.Is(err, controlplane.ErrConflict) || attempt == 4 {
			return holds, err
		}
	}
}

// InspectPendingHomeAddress reads the stored pending home-address state for a
// Proxmox VE guest founding stack (platform-7rni.10.122).
func (o *Orchestrator) InspectPendingHomeAddress(ctx context.Context, tenantID, ownerID, stackID, serverID string) (jobs.PendingHomeAddressState, error) {
	store := o.effectiveStackStore()
	if store == nil || tenantID == "" || stackID == "" {
		return jobs.PendingHomeAddressState{}, nil
	}
	stack, err := store.GetStack(ctx, tenantID, stackID)
	if err != nil {
		return jobs.PendingHomeAddressState{}, err
	}
	if ownerID != "" && stack.OwnerSubjectID != ownerID {
		return jobs.PendingHomeAddressState{}, controlplane.ErrNotFound
	}
	specV2, _ := stack.Config["stack_spec_v2"].(map[string]any)
	domain := jobs.StackDomainBase(stack.Config)
	email, _ := stack.Config[jobs.HomeAddressEmailConfigKey].(string)
	pending, _ := stack.Config[jobs.PendingHomeAddressConfigKey].(bool)
	ownerEmail := pendingHomeAddressOwnerEmail(stack.Config)
	agentID := ""
	if serverID != "" {
		if servers := o.canonicalServerRuntimeStore(); servers != nil {
			if server, srvErr := servers.GetServerRuntime(ctx, tenantID, serverID); srvErr == nil && server != nil {
				agentID = strings.TrimSpace(server.WorkerID)
			}
		}
	}
	return jobs.PendingHomeAddressState{
		Pending:    pending || domain == specv2.InstallZonePreview,
		SpecV2:     cloneProvisionSpec(specV2),
		Domain:     domain,
		Email:      strings.TrimSpace(email),
		OwnerEmail: ownerEmail,
		StackName:  stack.Name,
		AgentID:    agentID,
	}, nil
}

// CommitPendingHomeAddress binds a newly confirmed <base>.kombify.me address
// onto a Proxmox VE guest founding stack before DeployHandler runs.
func (o *Orchestrator) CommitPendingHomeAddress(ctx context.Context, tenantID, ownerID, stackID, domain, email string) (map[string]any, error) {
	store := o.effectiveStackStore()
	if store == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	unlock := o.stackLocks.lock(stackID)
	defer unlock()
	for attempt := 0; ; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return nil, err
		}
		if ownerID != "" && stack.OwnerSubjectID != ownerID {
			return nil, controlplane.ErrNotFound
		}
		storedSpec, _ := stack.Config["stack_spec_v2"].(map[string]any)
		currentDomain := jobs.StackDomainBase(stack.Config)
		if currentDomain != specv2.InstallZonePreview {
			if strings.EqualFold(currentDomain, domain) {
				return cloneProvisionSpec(storedSpec), nil
			}
			return nil, fmt.Errorf("stack %s already committed address %q", stackID, currentDomain)
		}
		updatedSpec, err := specv2.BindPendingInstallZone(storedSpec, domain)
		if err != nil {
			return nil, err
		}
		config := cloneProvisionSpec(stack.Config)
		if config == nil {
			config = map[string]any{}
		}
		config["stack_spec_v2"] = updatedSpec
		config[jobs.HomeAddressEmailConfigKey] = strings.TrimSpace(email)
		delete(config, jobs.PendingHomeAddressConfigKey)
		delete(config, jobs.PendingHomeAddressEmailConfigKey)
		delete(config, jobs.PendingHomeAddressHomeOnlyConfigKey)
		syncResolvedPendingHomeAddressConfig(config, domain, strings.TrimSpace(email))
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		})
		if errors.Is(err, controlplane.ErrConflict) && attempt < 4 {
			continue
		}
		if err != nil {
			return nil, err
		}
		return updatedSpec, nil
	}
}

// SwitchPendingHomeAddressToHomeOnly switches a Proxmox VE guest founding stack
// awaiting its kombify.me confirmation to home-only (lab.home) so its waiting
// provision job continues straight into DeployHandler.
func (o *Orchestrator) SwitchPendingHomeAddressToHomeOnly(ctx context.Context, tenantID, ownerID, stackID string) error {
	store := o.effectiveStackStore()
	if store == nil {
		return ErrStackKitLifecycleUnavailable
	}
	unlock := o.stackLocks.lock(stackID)
	defer unlock()
	for attempt := 0; ; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return err
		}
		if ownerID != "" && stack.OwnerSubjectID != ownerID {
			return controlplane.ErrNotFound
		}
		storedSpec, _ := stack.Config["stack_spec_v2"].(map[string]any)
		if jobs.StackDomainBase(stack.Config) != specv2.InstallZonePreview {
			return controlplane.ErrConflict
		}
		updatedSpec, err := specv2.SwitchPendingInstallZoneToHomeOnly(storedSpec)
		if err != nil {
			return err
		}
		config := cloneProvisionSpec(stack.Config)
		if config == nil {
			config = map[string]any{}
		}
		config["stack_spec_v2"] = updatedSpec
		config[jobs.PendingHomeAddressHomeOnlyConfigKey] = true
		delete(config, jobs.PendingHomeAddressConfigKey)
		delete(config, jobs.PendingHomeAddressEmailConfigKey)
		delete(config, jobs.HomeAddressEmailConfigKey)
		syncResolvedPendingHomeAddressConfig(config, "lab.home", "")
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		})
		if errors.Is(err, controlplane.ErrConflict) && attempt < 4 {
			continue
		}
		return err
	}
}

// RecordPendingHomeAddressEmail updates the expected confirmation e-mail on a
// stack that is still awaiting its Proxmox VE guest's kombify.me confirmation
// when the authenticated owner explicitly requests a confirmation mail to a
// corrected address. For stacks not awaiting confirmation it is a no-op.
func (o *Orchestrator) RecordPendingHomeAddressEmail(ctx context.Context, tenantID, ownerID, stackID, email string) error {
	store := o.effectiveStackStore()
	email = strings.ToLower(strings.TrimSpace(email))
	if store == nil || tenantID == "" || stackID == "" || email == "" {
		return nil
	}
	unlock := o.stackLocks.lock(stackID)
	defer unlock()
	for attempt := 0; ; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if ownerID != "" && stack.OwnerSubjectID != ownerID {
			return nil
		}
		if jobs.StackDomainBase(stack.Config) != specv2.InstallZonePreview {
			return nil
		}
		config := cloneProvisionSpec(stack.Config)
		if config == nil {
			config = map[string]any{}
		}
		config[jobs.PendingHomeAddressEmailConfigKey] = email
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		})
		if errors.Is(err, controlplane.ErrConflict) && attempt < 4 {
			continue
		}
		return err
	}
}

func syncResolvedPendingHomeAddressConfig(config map[string]any, domain, email string) {
	if config == nil {
		return
	}
	if userConfig := mapFromConfig(config, "user_config"); userConfig != nil {
		if domain != "" {
			userConfig["domain"] = domain
			userConfig["domain_base"] = domain
			if netMap := mapFromConfig(userConfig, "network"); netMap != nil {
				if domMap := mapFromConfig(netMap, "domain"); domMap != nil {
					domMap["base"] = domain
					netMap["domain"] = domMap
				} else {
					netMap["domain"] = domain
				}
				userConfig["network"] = netMap
			}
		}
		if email != "" {
			userConfig[jobs.HomeAddressEmailConfigKey] = email
		} else {
			delete(userConfig, jobs.HomeAddressEmailConfigKey)
		}
		delete(userConfig, jobs.PendingHomeAddressConfigKey)
		delete(userConfig, jobs.PendingHomeAddressEmailConfigKey)
		config["user_config"] = userConfig
	}
	if raw, ok := config["user_config_raw"].(string); ok && strings.Contains(strings.ToLower(raw), specv2.InstallZonePreview) {
		delete(config, "user_config_raw")
	}
}

func pendingHomeAddressOwnerEmail(config map[string]any) string {
	if config != nil {
		if requested, _ := config[jobs.PendingHomeAddressEmailConfigKey].(string); strings.TrimSpace(requested) != "" && !strings.HasSuffix(strings.ToLower(strings.TrimSpace(requested)), ".invalid") {
			return strings.TrimSpace(requested)
		}
	}
	for _, holder := range []map[string]any{config, mapFromConfig(config, "user_config")} {
		owner := mapFromConfig(holder, "owner")
		if email, _ := owner["email"].(string); strings.TrimSpace(email) != "" && !strings.HasSuffix(strings.ToLower(strings.TrimSpace(email)), ".invalid") {
			return strings.TrimSpace(email)
		}
	}
	return ""
}

func mapFromConfig(parent map[string]any, key string) map[string]any {
	if parent == nil {
		return nil
	}
	child, _ := parent[key].(map[string]any)
	return child
}
