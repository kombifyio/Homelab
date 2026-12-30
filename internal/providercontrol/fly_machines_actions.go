package providercontrol

import (
	"context"
	"errors"
	"time"
)

func (m *flyMachineCommand) dispatch(ctx context.Context) error {
	switch m.request.Action {
	case FlyMachineActionProvision:
		return m.provision(ctx)
	case FlyMachineActionStart:
		return m.transition(ctx, m.adapter.Start, "started")
	case FlyMachineActionStop:
		return m.transition(ctx, m.adapter.Stop, "stopped")
	case FlyMachineActionWake:
		return m.transition(ctx, m.adapter.Wake, "started")
	case FlyMachineActionObserve:
		return m.observe(ctx)
	case FlyMachineActionBackup:
		return m.backup(ctx)
	case FlyMachineActionRestore:
		return m.restore(ctx)
	case FlyMachineActionDecommission:
		return m.decommission(ctx)
	}
	return managedAppRefuse("action_refused", "use an implemented workload action")
}

func (m *flyMachineCommand) transition(ctx context.Context, apply func(context.Context, FlyMachineHandle) error, state string) error {
	if err := apply(ctx, m.handle); err != nil {
		return err
	}
	return m.complete(ctx, m.outcome(m.handle.MachineID, state))
}

func (m *flyMachineCommand) provision(ctx context.Context) error {
	if err := m.verifyTenantNetwork(ctx); err != nil {
		return err
	}
	created, provErr := m.adapter.Provision(ctx, m.gen.Spec)
	if created.MachineID != "" {
		// Persist the created Fly machine ID on a detached bounded context so
		// request cancellation never orphans a running Fly machine.
		if recErr := m.recordMachine(ctx, created.MachineID); recErr != nil {
			if provErr != nil {
				return errors.Join(provErr, recErr)
			}
			return recErr
		}
		if provErr != nil {
			// Best-effort immediate stop so a drifted or non-fra machine is not
			// left running while awaiting operator/tenant cleanup.
			m.stopDetached(ctx, created)
			return provErr
		}
	}
	if provErr != nil {
		return m.settleFailedCreate(ctx, provErr)
	}
	result := m.outcome(created.MachineID, "started")
	result.EvidenceRef = flyProvisionEvidenceRef(m.gen.FlyApp, created.MachineID, m.gen.GenerationID)
	return m.complete(ctx, result)
}

// verifyTenantNetwork reads the tenant's Fly app back from Fly's API before
// creating any machine to prove the app runs on its dedicated non-default network.
func (m *flyMachineCommand) verifyTenantNetwork(ctx context.Context) error {
	netErr := m.adapter.VerifyAppNetwork(ctx, m.binding.Network)
	if netErr == nil || !errors.Is(netErr, ErrFlyMachineIsolation) {
		return netErr
	}
	return m.refuseAndRelease(ctx, netErr, flyNetworkRefusedEvidenceRef(m.gen.FlyApp, m.gen.GenerationID), &ManagedAppRefusal{
		Code:   "tenant_isolation_unavailable",
		Repair: "verify that the tenant Fly app is bound to its dedicated non-default Fly network",
	})
}

// settleFailedCreate handles a create without a machine handle. On a definitive
// 4xx refusal from Fly (excluding 408 timeout / 409 conflict) it verifies via one
// FindOwned readback that no machine with this deterministic name exists before
// tombstoning the generation and releasing the slot.
func (m *flyMachineCommand) settleFailedCreate(ctx context.Context, provErr error) error {
	if !isDefinitiveFlyCreateRefusal(provErr) {
		return provErr
	}
	discovered, found, findErr := m.adapter.FindOwned(ctx)
	if findErr != nil {
		return provErr
	}
	if found {
		if recErr := m.recordMachine(ctx, discovered.ID); recErr != nil {
			return errors.Join(provErr, recErr)
		}
		m.stopDetached(ctx, FlyMachineHandle{App: m.gen.FlyApp, MachineID: discovered.ID, Owner: m.handle.Owner})
		return provErr
	}
	return m.refuseAndRelease(ctx, provErr, flyCreateRefusedEvidenceRef(m.gen.FlyApp, m.gen.GenerationID), &ManagedAppRefusal{
		Code:   "provider_provision_refused",
		Repair: "resolve the Fly.io placement or credential refusal and retry with a new generation ID",
	})
}

// refuseAndRelease records the refusal together with the released slot. A failed
// record surfaces the provider's cause instead of the refusal.
func (m *flyMachineCommand) refuseAndRelease(ctx context.Context, cause error, evidenceRef string, refusal *ManagedAppRefusal) error {
	if err := rejectAndReleaseDetached(ctx, m.store, m.identity, m.request, m.digest, evidenceRef, refusal); err != nil {
		return errors.Join(cause, err)
	}
	return refusal
}

func (m *flyMachineCommand) recordMachine(ctx context.Context, machineID string) error {
	return recordMachineIDDetached(ctx, m.store, m.gen.TenantID, m.gen.GenerationID, machineID)
}

func (m *flyMachineCommand) stopDetached(ctx context.Context, handle FlyMachineHandle) {
	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stopCancel()
	_ = m.adapter.Stop(stopCtx, handle)
}

func (m *flyMachineCommand) observe(ctx context.Context) error {
	obs, err := m.adapter.Observe(ctx, m.handle)
	if errors.Is(err, ErrFlyMachineNotFound) {
		// Never release a Managed App slot on Observe 404 (a renamed/missing app
		// must not release slots). Explicit Decommission owns slot release.
		return m.complete(ctx, m.outcome(m.handle.MachineID, "not_found"))
	}
	if err != nil {
		return err
	}
	result := m.outcome(m.handle.MachineID, obs.State)
	result.Health = obs.Health
	return m.complete(ctx, result)
}

func (m *flyMachineCommand) backup(ctx context.Context) error {
	manifest, err := m.adapter.Backup(ctx, m.handle)
	if err != nil {
		return err
	}
	artifact := manifest.Artifact
	result := m.outcome(m.handle.MachineID, "backed_up")
	result.Backup = &artifact
	return m.complete(ctx, result)
}

func (m *flyMachineCommand) restore(ctx context.Context) error {
	artifact := *m.request.Backup
	if err := m.adapter.Restore(ctx, m.handle, FlyBackupManifest{Source: m.handle, Artifact: artifact}); err != nil {
		return err
	}
	result := m.outcome(m.handle.MachineID, "restored")
	result.Backup = &artifact
	return m.complete(ctx, result)
}

func (m *flyMachineCommand) decommission(ctx context.Context) error {
	absence, err := m.adapter.Decommission(ctx, m.handle)
	if errors.Is(err, ErrFlyMachineAbsencePending) {
		return m.refuse(ctx, &ManagedAppRefusal{
			Code:   "absence_pending",
			Repair: "retry decommission with a new command ID until Fly confirms the exact machine is destroyed",
		})
	}
	if err != nil {
		return err
	}
	return m.release(ctx, absence.Handle.MachineID, flyAbsenceEvidenceRef(m.gen.FlyApp, absence.Handle.MachineID, m.gen.GenerationID))
}
