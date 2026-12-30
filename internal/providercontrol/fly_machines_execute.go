package providercontrol

import (
	"context"
	"errors"
	"strings"
)

func (c *FlyMachinesControl) Execute(ctx context.Context, identity FlyMachinesIdentity, request FlyMachinesRequest) (FlyMachineCommandResult, error) {
	return c.execute(ctx, identity, request, c.admit)
}

func (c *FlyMachinesControl) execute(ctx context.Context, identity FlyMachinesIdentity, request FlyMachinesRequest, admit FlyMachinesAdmission) (FlyMachineCommandResult, error) {
	ctx, cancel := context.WithTimeout(ctx, FlyMachinesSynchronousBudget)
	defer cancel()
	binding, spec, err := c.resolveCommand(identity, request)
	if err != nil {
		return FlyMachineCommandResult{}, err
	}
	digest, err := flyMachineRequestDigest(identity, request, binding.App, spec)
	if err != nil {
		return FlyMachineCommandResult{}, err
	}
	// Authorize before acquiring a per-generation database connection and lock.
	budget, err := admit(ctx, identity, request)
	if err != nil {
		return FlyMachineCommandResult{}, err
	}
	claim := FlyMachineClaimRequest{
		Identity:      identity,
		Request:       request,
		FlyApp:        binding.App,
		CustodyHash:   flyMachineCustodyHash(identity.TenantID, identity.SubjectID, request.GenerationID, request.AppID, binding.App, binding.Network),
		Spec:          spec,
		RequestDigest: digest,
		Budget:        budget,
	}
	var result FlyMachineCommandResult
	err = c.custody.WithGeneration(ctx, identity.TenantID, request.GenerationID, func(ctx context.Context, store FlyMachinesLockedCustody) error {
		command := &flyMachineCommand{
			control:  c,
			store:    store,
			identity: identity,
			request:  request,
			digest:   digest,
			binding:  binding,
			result:   &result,
		}
		return command.run(ctx, claim)
	})
	if err != nil {
		return FlyMachineCommandResult{}, err
	}
	return result, nil
}

// resolveCommand validates the caller's command and returns the server-owned
// tenant binding and machine spec it may act on.
func (c *FlyMachinesControl) resolveCommand(identity FlyMachinesIdentity, request FlyMachinesRequest) (FlyMachinesTenantBinding, FlyMachineSpec, error) {
	if !flyTenantIDValid(identity.TenantID) ||
		identity.SubjectID == "" || strings.TrimSpace(identity.SubjectID) != identity.SubjectID ||
		!flyIdentifierValid(request.CommandID) || !flyIdentifierValid(request.GenerationID) {
		return FlyMachinesTenantBinding{}, FlyMachineSpec{}, managedAppRefuse("identity_refused", "use an authenticated identity, command, generation and allocated slot")
	}
	binding, ok := c.tenants[identity.TenantID]
	if !ok {
		return FlyMachinesTenantBinding{}, FlyMachineSpec{}, managedAppRefuse("tenant_isolation_unavailable", "provision a dedicated tenant-isolated Fly app and network before dispatching Fly Machine workloads")
	}
	// Cleanup works from the persisted generation: an app that left the catalog
	// must stay visible, stoppable and removable.
	app, ok := c.apps[request.AppID]
	if !ok && !IsManagedAppCleanup(string(request.Action)) {
		return FlyMachinesTenantBinding{}, FlyMachineSpec{}, managedAppRefuse("catalog_refused", "select a curated lightweight application")
	}
	if err := flyMachineActionRefusal(request); err != nil {
		return FlyMachinesTenantBinding{}, FlyMachineSpec{}, err
	}
	if err := c.backupRefusal(request); err != nil {
		return FlyMachinesTenantBinding{}, FlyMachineSpec{}, err
	}
	spec := FlyMachineSpec{Region: FlyMachinesRegion, IsolationClass: FlyMachinesIsolation, MemoryMB: app.MemoryMB}
	if ok {
		spec.Image, spec.InternalPort = app.Runtime.Image, app.Runtime.Port
	}
	return binding, spec, nil
}

func flyMachineActionRefusal(request FlyMachinesRequest) error {
	switch request.Action {
	case FlyMachineActionProvision, FlyMachineActionStart, FlyMachineActionStop, FlyMachineActionWake,
		FlyMachineActionObserve, FlyMachineActionBackup, FlyMachineActionRestore, FlyMachineActionDecommission:
	default:
		return managedAppRefuse("action_refused", "use an implemented workload action")
	}
	if request.Action == FlyMachineActionProvision && request.MachineID != "" {
		return managedAppRefuse("handle_refused", "do not supply a machine ID for provision; the custody ledger records it")
	}
	if request.MachineID != "" && !flyMachinePathID(request.MachineID) {
		return managedAppRefuse("handle_mismatch", "supply a valid Fly Machine handle or omit it to use the custody ledger")
	}
	return nil
}

func (c *FlyMachinesControl) backupRefusal(request FlyMachinesRequest) error {
	if (request.Action == FlyMachineActionRestore) != (request.Backup != nil) {
		return managedAppRefuse("backup_refused", "attach a backup artifact only for restore")
	}
	if request.Backup != nil && !request.Backup.valid() {
		return managedAppRefuse("backup_refused", "supply a valid R2 backup artifact reference and SHA-256 digest")
	}
	if (request.Action == FlyMachineActionBackup || request.Action == FlyMachineActionRestore) && !c.backupReady() {
		return managedAppRefuse("backup_unavailable", "configure EU R2 custody and a workload data-plane transport before running Fly Machine backup or restore")
	}
	return nil
}

// flyMachineCommand is one admitted command inside its generation lock. The
// custody ledger's generation, never the request, names the app and machine.
type flyMachineCommand struct {
	control  *FlyMachinesControl
	store    FlyMachinesLockedCustody
	identity FlyMachinesIdentity
	request  FlyMachinesRequest
	digest   string
	binding  FlyMachinesTenantBinding
	gen      FlyMachineGeneration
	adapter  *FlyMachinesAdapter
	handle   FlyMachineHandle
	result   *FlyMachineCommandResult
}

func (m *flyMachineCommand) run(ctx context.Context, claim FlyMachineClaimRequest) error {
	outcome, err := m.store.Claim(ctx, claim)
	if err != nil {
		return err
	}
	if outcome.Cached != nil {
		*m.result = *outcome.Cached
		return nil
	}
	m.gen = outcome.Generation
	if m.gen.Released {
		// Idempotent replay of decommission or observe against an already released
		// generation uses the durably persisted deterministic absence evidence.
		return m.completeAbsent(ctx, m.gen.MachineID, m.gen.AbsenceEvidenceRef)
	}
	owner := FlyMachineOwner{
		TenantID:    m.gen.TenantID,
		WorkloadID:  m.gen.GenerationID,
		SlotRef:     m.gen.AppID,
		CustodyHash: m.gen.CustodyHash,
	}
	m.adapter, err = newFlyMachinesAdapter(m.gen.FlyApp, m.binding.Token, owner, m.control.r2, m.control.apiBase)
	if err != nil {
		refusal := &ManagedAppRefusal{Code: "ownership_refused", Repair: "repair the generation custody binding before dispatch"}
		if rejectErr := m.reject(ctx, refusal); rejectErr != nil {
			return rejectErr
		}
		return refusal
	}
	m.handle = FlyMachineHandle{App: m.gen.FlyApp, MachineID: m.gen.MachineID, Owner: owner}

	// Reconcile unconfirmed provisions (machine_id == "") via Fly's metadata-
	// filtered machine list before observe/stop/decommission so lost create
	// responses never orphan a running Fly machine or leak a Managed App slot.
	if m.request.Action != FlyMachineActionProvision && m.handle.MachineID == "" {
		settled, reconcileErr := m.reconcileUnconfirmed(ctx)
		if settled || reconcileErr != nil {
			return reconcileErr
		}
	}
	return m.dispatch(ctx)
}

// reconcileUnconfirmed looks up the machine a lost create response left behind.
// settled reports that the command is already answered.
func (m *flyMachineCommand) reconcileUnconfirmed(ctx context.Context) (settled bool, err error) {
	discovered, found, err := m.adapter.FindOwned(ctx)
	if err != nil {
		return false, err
	}
	decommission := m.request.Action == FlyMachineActionDecommission
	if !found {
		if decommission {
			return true, m.releaseNeverCreated(ctx)
		}
		return true, m.complete(ctx, m.outcome("", "not_found"))
	}
	if err = m.recordMachine(ctx, discovered.ID); err != nil {
		return false, err
	}
	m.handle.MachineID = discovered.ID
	if !flyMachineAbsent(discovered) {
		return false, nil
	}
	if decommission {
		return true, m.release(ctx, discovered.ID, flyAbsenceEvidenceRef(m.gen.FlyApp, discovered.ID, m.gen.GenerationID))
	}
	return true, m.complete(ctx, m.outcome(discovered.ID, "destroyed"))
}

func (m *flyMachineCommand) releaseNeverCreated(ctx context.Context) error {
	if m.gen.ProvisionInFlight {
		// Do not release a slot while the initial provision command's
		// claim window is still open; Fly may still be creating the machine.
		return m.refuse(ctx, &ManagedAppRefusal{
			Code:   "absence_pending",
			Repair: "wait until the in-flight provision claim window expires and retry decommission with a new command ID",
		})
	}
	return m.release(ctx, "", flyAbsenceNeverCreatedRef(m.gen.FlyApp, m.gen.GenerationID))
}

// release purges the workload's backups, tombstones the generation and frees
// its slot, in that order.
func (m *flyMachineCommand) release(ctx context.Context, machineID, evidenceRef string) error {
	if err := m.control.purgeR2(ctx, m.gen.TenantID, m.gen.GenerationID); err != nil {
		return err
	}
	if err := markReleasedDetached(ctx, m.store, m.gen.TenantID, m.gen.GenerationID, evidenceRef); err != nil {
		return err
	}
	return m.completeAbsent(ctx, machineID, evidenceRef)
}

func (m *flyMachineCommand) outcome(machineID, state string) FlyMachineCommandResult {
	return FlyMachineCommandResult{
		App:          m.gen.FlyApp,
		Region:       FlyMachinesRegion,
		GenerationID: m.gen.GenerationID,
		AppID:        m.gen.AppID,
		MachineID:    machineID,
		State:        state,
	}
}

func (m *flyMachineCommand) completeAbsent(ctx context.Context, machineID, evidenceRef string) error {
	result := m.outcome(machineID, "absent")
	result.EvidenceRef = evidenceRef
	return m.complete(ctx, result)
}

func (m *flyMachineCommand) complete(ctx context.Context, result FlyMachineCommandResult) error {
	*m.result = result
	return completeDetached(ctx, m.store, m.identity, m.request, m.digest, result)
}

func (m *flyMachineCommand) reject(ctx context.Context, refusal *ManagedAppRefusal) error {
	return rejectDetached(ctx, m.store, m.identity, m.request, m.digest, refusal)
}

// refuse records the refusal and returns it, joined with a failed record.
func (m *flyMachineCommand) refuse(ctx context.Context, refusal *ManagedAppRefusal) error {
	if rejectErr := m.reject(ctx, refusal); rejectErr != nil {
		return errors.Join(refusal, rejectErr)
	}
	return refusal
}
