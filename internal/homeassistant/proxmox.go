package homeassistant

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/substrate"
)

// ProxmoxMigrationRuntime controls only the exact locally granted source and
// target. Imported source authority is power-only; this adapter has no delete.
type AdmittedHAOSGuest struct {
	LeaseID, OperationID string
	Spec                 substrate.GuestSpec
	Ready                bool
}
type AdmittedHAOSProvisioner interface {
	PrepareIsolatedGuest(context.Context) (AdmittedHAOSGuest, error)
	// ReservedGuest reads the guest an earlier PrepareIsolatedGuest reserved,
	// without reserving or changing anything.
	ReservedGuest(context.Context) (AdmittedHAOSGuest, error)
}

type ProxmoxMigrationRuntime struct {
	SourceLifecycle SourceLifecycle
	Provisioner     AdmittedHAOSProvisioner
	Source, Target  *substrate.Client
	SourceGrant     substrate.ObservedGuestGrant
	TargetSpec      substrate.GuestSpec
	Management      substrate.ManagementIsolation
	Production      substrate.ProductionNetworkPolicy
	USB             *substrate.USBTransferGrant
	use             sync.Mutex
}

// Hold gives one step the target for itself: a move, its return and an isolated
// restore share it.
func (p *ProxmoxMigrationRuntime) Hold() func() {
	p.use.Lock()
	return p.use.Unlock
}

// admit takes over the target only from its retained reservation.
func (p *ProxmoxMigrationRuntime) admit(guest AdmittedHAOSGuest) error {
	if guest.LeaseID == "" || guest.OperationID == "" || guest.Spec.ProfileID != "haos" || !guest.Spec.Isolated || guest.Spec.ID == p.SourceGrant.ID {
		return errors.New("exact admitted isolated HAOS guest required")
	}
	if (p.TargetSpec.ID != 0 && p.TargetSpec.ID != guest.Spec.ID) || (p.TargetSpec.Name != "" && p.TargetSpec.Name != guest.Spec.Name) || (p.TargetSpec.OperationTag != "" && p.TargetSpec.OperationTag != guest.Spec.OperationTag) {
		return ErrUnauthorized
	}
	p.TargetSpec = guest.Spec
	return nil
}

// knownTarget reads the retained reservation before every step, also long after
// the target was prepared and after a restart of Homelab. A reservation that
// ended or names another guest than before is refused.
func (p *ProxmoxMigrationRuntime) knownTarget(ctx context.Context) error {
	if p.Provisioner == nil {
		return errors.New("admitted isolated HAOS provisioner required")
	}
	guest, err := p.Provisioner.ReservedGuest(ctx)
	if err != nil {
		return err
	}
	return p.admit(guest)
}

func (p *ProxmoxMigrationRuntime) PrepareIsolated(ctx context.Context) (bool, error) {
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if (p.Source == nil && p.SourceLifecycle == nil) || p.Target == nil || p.Provisioner == nil {
		return false, errors.New("admitted isolated HAOS provisioner required")
	}
	if err := p.sourceStaysOff(ctx); err != nil {
		return false, err
	}
	admitted, err := p.Provisioner.PrepareIsolatedGuest(ctx)
	if err != nil {
		return false, err
	}
	if err := p.admit(admitted); err != nil {
		return false, err
	}
	if !admitted.Ready {
		return false, nil
	}
	// A target that was open to production holds the household's changes. It is
	// never prepared for another restore.
	if made, _, err := p.Target.ProductionRules(ctx, p.TargetSpec.GuestIdentity); err != nil {
		return false, err
	} else if made != 0 {
		return false, errors.New("target was active before; its data is kept")
	}
	guest, err := p.Target.Guest(ctx, p.TargetSpec.ID)
	if err != nil {
		return false, err
	}
	stopped, err := guestStopped(guest.Status)
	if err != nil {
		return false, err
	}
	if stopped {
		if err := p.Target.ConfigureManagementIsolation(ctx, p.TargetSpec.GuestIdentity, p.Management); err != nil {
			return false, err
		}
	}
	if ok, err := p.VerifyIsolation(ctx); err != nil || !ok {
		return false, err
	}
	out, err := p.Target.SubmitLifecycle(ctx, p.TargetSpec.GuestIdentity, "start")
	if err != nil {
		return false, err
	}
	return p.targetState(ctx, "running", out)
}
func (p *ProxmoxMigrationRuntime) VerifyIsolation(ctx context.Context) (bool, error) {
	if err := p.knownTarget(ctx); err != nil {
		return false, err
	}
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if _, err := p.Target.VerifyManagementIsolation(ctx, p.TargetSpec.GuestIdentity, p.Management); err != nil {
		return false, err
	}
	if err := p.noRadioAttachments(ctx); err != nil {
		return false, err
	}
	devices, err := p.Target.Devices(ctx, p.TargetSpec.ID)
	if err != nil {
		return false, err
	}
	if len(devices) != 0 {
		return false, errors.New("restore target has a physical device attachment")
	}
	return true, nil
}
func (p *ProxmoxMigrationRuntime) TargetAdapter(ctx context.Context) (string, error) {
	if err := p.knownTarget(ctx); err != nil {
		return "", err
	}
	return p.Target.ManagementAdapter(ctx, p.TargetSpec.GuestIdentity)
}

// SourceAdapters reads the exact granted guest, whether it runs or not.
func (p *ProxmoxMigrationRuntime) SourceAdapters(ctx context.Context) ([]string, error) {
	if p.SourceLifecycle != nil {
		return nil, nil
	}
	if _, err := p.SourceStopped(ctx); err != nil {
		return nil, err
	}
	return p.Source.Adapters(ctx, p.SourceGrant.ID)
}
func (p *ProxmoxMigrationRuntime) StopSource(ctx context.Context) (bool, error) {
	return p.stopSourceChecked(ctx, nil)
}

// stopSourceChecked runs every read-only pre-check before invoking beforeStop
// right ahead of dispatching a shutdown or stop command to the original. If a
// pre-check fails, neither cutover nor shutdown dispatch is recorded.
func (p *ProxmoxMigrationRuntime) stopSourceChecked(ctx context.Context, beforeStop func(ctx context.Context) (context.Context, context.CancelFunc, error)) (bool, error) {
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if stopped, err := p.SourceStopped(ctx); err != nil {
		return false, err
	} else if stopped {
		if beforeStop != nil {
			_, cancel, err := beforeStop(ctx)
			if err != nil {
				return false, err
			}
			defer cancel()
		}
		return true, nil
	}
	if err := p.sourceStaysOff(ctx); err != nil {
		return false, err
	}
	if err := p.SourceReturnable(ctx); err != nil {
		return false, err
	}
	// What keeps the target from its production network or its radio is found
	// while the original still runs.
	if err := p.knownTarget(ctx); err != nil {
		return false, err
	}
	if err := p.Target.VerifyProductionNetwork(ctx, p.TargetSpec, p.Management, p.Production, false); err != nil {
		return false, err
	}
	if p.USB != nil {
		if err := p.Target.VerifyUSBUnassigned(ctx, *p.USB, p.TargetSpec.GuestIdentity); err != nil {
			return false, err
		}
	}
	if p.SourceLifecycle != nil {
		if beforeStop != nil {
			var cancel context.CancelFunc
			var err error
			ctx, cancel, err = beforeStop(ctx)
			if err != nil {
				return false, err
			}
			defer cancel()
		}
		return p.SourceLifecycle.Stop(ctx)
	}
	grant, err := p.sourceGrant(ctx)
	if err != nil {
		return false, err
	}
	if !grant.ExpiresAt.After(time.Now()) || !grant.AllowStop {
		return false, substrate.ErrOwnership
	}
	guest, err := p.Source.Guest(ctx, grant.ID)
	if err != nil {
		return false, err
	}
	if guest.Name != grant.Name || substrate.GuestConfigDigest(guest) != grant.ConfigDigest {
		return false, substrate.ErrOwnership
	}
	if guest.Lock != "" {
		return false, fmt.Errorf("%w: %w: guest is locked", substrate.ErrTransient, substrate.ErrOwnership)
	}
	stopped, err := guestStopped(guest.Status)
	if err != nil {
		return false, err
	}
	if stopped {
		if beforeStop != nil {
			_, cancel, err := beforeStop(ctx)
			if err != nil {
				return false, err
			}
			defer cancel()
		}
		return true, nil
	}
	if beforeStop != nil {
		var cancel context.CancelFunc
		ctx, cancel, err = beforeStop(ctx)
		if err != nil {
			return false, err
		}
		defer cancel()
	}
	// The original writes its state and switches itself off. One that does not
	// keeps running and ends the move; only its observed state counts, so a
	// repeated request that Proxmox turns down is no failure.
	if _, err = p.Source.SubmitObservedLifecycle(ctx, grant, "shutdown"); err != nil {
		return false, err
	}
	return p.SourceStopped(ctx)
}
func (p *ProxmoxMigrationRuntime) StartSource(ctx context.Context) (bool, error) {
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if ok, err := p.TargetStopped(ctx); err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("target must be stopped before source start")
	}
	if p.SourceLifecycle != nil {
		return p.SourceLifecycle.Start(ctx)
	}
	grant, err := p.sourceGrant(ctx)
	if err != nil {
		return false, err
	}
	_, err = p.Source.SubmitObservedLifecycle(ctx, grant, "start")
	if err != nil {
		return false, err
	}
	g, err := p.Source.Guest(ctx, p.SourceGrant.ID)
	if err != nil {
		return false, err
	}
	stopped, err := guestStopped(g.Status)
	if err != nil {
		return false, err
	}
	return !stopped, nil
}
func (p *ProxmoxMigrationRuntime) StopTarget(ctx context.Context) (bool, error) {
	return p.endTarget(ctx, "stop")
}
func (p *ProxmoxMigrationRuntime) ShutdownTarget(ctx context.Context) (bool, error) {
	return p.endTarget(ctx, "shutdown")
}
func (p *ProxmoxMigrationRuntime) endTarget(ctx context.Context, action string) (bool, error) {
	if err := p.knownTarget(ctx); err != nil {
		return false, err
	}
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	out, err := p.Target.SubmitLifecycle(ctx, p.TargetSpec.GuestIdentity, action)
	if err != nil {
		return false, err
	}
	if action == "shutdown" {
		out = substrate.Submission{} // only the observed state counts
	}
	return p.targetState(ctx, "stopped", out)
}
func (p *ProxmoxMigrationRuntime) StartTarget(ctx context.Context) (bool, error) {
	if err := p.knownTarget(ctx); err != nil {
		return false, err
	}
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if ok, err := p.SourceStopped(ctx); err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("source must be stopped before target start")
	}
	// Somebody else may have changed it since it was connected.
	if err := p.Target.VerifyProductionNetwork(ctx, p.TargetSpec, p.Management, p.Production, true); err != nil {
		return false, err
	}
	out, err := p.Target.SubmitLifecycle(ctx, p.TargetSpec.GuestIdentity, "start")
	if err != nil {
		return false, err
	}
	return p.targetState(ctx, "running", out)
}
func (p *ProxmoxMigrationRuntime) StartTargetIsolated(ctx context.Context) (bool, error) {
	if ok, err := p.TransferToSource(ctx); err != nil || !ok {
		return false, err
	}
	if ok, err := p.VerifyIsolation(ctx); err != nil || !ok {
		return false, err
	}
	out, err := p.Target.SubmitLifecycle(ctx, p.TargetSpec.GuestIdentity, "start")
	if err != nil {
		return false, err
	}
	return p.targetState(ctx, "running", out)
}

// SourceReturnable proves before anything is stopped that the original can
// still be started: a grant that ran out would leave the household without
// either system.
func (p *ProxmoxMigrationRuntime) SourceReturnable(ctx context.Context) error {
	if p.SourceLifecycle != nil {
		_, err := p.SourceLifecycle.Stopped(ctx)
		return err
	}
	until := time.Now().Add(time.Hour)
	if !p.SourceGrant.AllowStart || !p.SourceGrant.ExpiresAt.After(until) || (p.USB != nil && !p.USB.ExpiresAt.After(until)) {
		return errors.New("the grant to start the original has ended or ends soon; renew it first")
	}
	_, err := p.SourceStopped(ctx)
	return err
}

// sourceStaysOff refuses an original that its own host would start again next
// to the active target. The power grant does not cover changing that setting.
func (p *ProxmoxMigrationRuntime) sourceStaysOff(ctx context.Context) error {
	if p.SourceLifecycle != nil {
		return p.SourceLifecycle.VerifyStaysOff(ctx)
	}
	guest, err := p.Source.Guest(ctx, p.SourceGrant.ID)
	if err != nil {
		return err
	}
	if substrate.StartsAtBoot(guest) {
		return errors.New("source starts with its host; switch off its autostart and renew its grant before the move")
	}
	return nil
}

// guestStopped requires explicit Proxmox evidence that a guest is stopped or
// running. Any other state (such as unknown, paused or empty) fails closed
// with an error so callers never mistake it for running or stopped.
func guestStopped(status string) (bool, error) {
	switch status {
	case "stopped":
		return true, nil
	case "running":
		return false, nil
	default:
		return false, fmt.Errorf("guest power state is neither running nor stopped: %q", status)
	}
}

func (p *ProxmoxMigrationRuntime) SourceStopped(ctx context.Context) (bool, error) {
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if p.SourceLifecycle != nil {
		return p.SourceLifecycle.Stopped(ctx)
	}
	if p.Source == nil {
		return false, errors.New("source substrate client required")
	}
	g, err := p.Source.Guest(ctx, p.SourceGrant.ID)
	if err != nil {
		return false, err
	}
	grant, grantErr := p.sourceGrant(ctx)
	if grantErr != nil {
		return false, grantErr
	}
	if g.Name != grant.Name || substrate.GuestConfigDigest(g) != grant.ConfigDigest {
		return false, errors.New("source identity changed")
	}
	return guestStopped(g.Status)
}
func (p *ProxmoxMigrationRuntime) TargetStopped(ctx context.Context) (bool, error) {
	if err := p.knownTarget(ctx); err != nil {
		return false, err
	}
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if p.Target == nil {
		return false, errors.New("target substrate client required")
	}
	g, err := p.Target.Guest(ctx, p.TargetSpec.ID)
	if err != nil {
		return false, err
	}
	if g.Name != p.TargetSpec.Name || !strings.Contains(";"+g.Tags+";", ";"+p.TargetSpec.OperationTag+";") {
		return false, errors.New("target ownership changed")
	}
	return guestStopped(g.Status)
}

// ObserveSystems uses no state of a running step: the target is the one the
// reservation names now.
func (p *ProxmoxMigrationRuntime) ObserveSystems(ctx context.Context) (original, target SystemState) {
	original, target = SystemUnknown, SystemUnknown
	var both sync.WaitGroup
	both.Go(func() {
		if stopped, err := p.SourceStopped(ctx); err == nil && stopped {
			original = SystemStopped
		} else if err == nil {
			original = SystemRunning
		}
	})
	both.Go(func() { target = p.observeTarget(ctx) })
	both.Wait()
	return original, target
}
func (p *ProxmoxMigrationRuntime) observeTarget(ctx context.Context) SystemState {
	if p.Provisioner == nil || p.Target == nil {
		return SystemUnknown
	}
	reserved, err := p.Provisioner.ReservedGuest(ctx)
	if err != nil {
		return SystemUnknown
	}
	seen := ProxmoxMigrationRuntime{SourceLifecycle: p.SourceLifecycle, Provisioner: p.Provisioner, Source: p.Source, Target: p.Target, SourceGrant: p.SourceGrant, TargetSpec: reserved.Spec, Management: p.Management, USB: p.USB}
	stopped, err := seen.TargetStopped(ctx)
	if err != nil {
		return SystemUnknown
	}
	if stopped {
		return SystemStopped
	}
	if isolated, err := seen.VerifyIsolation(ctx); err == nil && isolated {
		return SystemIsolated
	} else if ctx.Err() != nil || substrateTransient(err) {
		return SystemUnknown
	}
	return SystemRunning
}
func (p *ProxmoxMigrationRuntime) TransferToTarget(ctx context.Context) (bool, error) {
	if err := p.knownTarget(ctx); err != nil {
		return false, err
	}
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if ok, err := p.SourceStopped(ctx); err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("source must be stopped before network transfer")
	}
	if err := p.noRadioAttachments(ctx); err != nil {
		return false, err
	}
	if ok, err := p.StopTarget(ctx); err != nil || !ok {
		return false, err
	}
	if p.USB != nil {
		if err := p.Target.TransferUSB(ctx, *p.USB, p.TargetSpec.GuestIdentity, true); err != nil {
			return false, err
		}
	}
	if err := p.Target.ActivateProductionNetwork(ctx, p.TargetSpec, p.Management, p.Production); err != nil {
		return false, err
	}
	return true, nil
}
func (p *ProxmoxMigrationRuntime) TransferToSource(ctx context.Context) (bool, error) {
	if err := p.verifyUSBSource(ctx); err != nil {
		return false, err
	}
	if ok, err := p.TargetStopped(ctx); err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("target must be stopped before network return")
	}
	if err := p.noRadioAttachments(ctx); err != nil {
		return false, err
	}
	if p.USB != nil {
		if err := p.Target.TransferUSB(ctx, *p.USB, p.TargetSpec.GuestIdentity, false); err != nil {
			return false, err
		}
	}
	if err := p.Target.DeactivateProductionNetwork(ctx, p.TargetSpec.GuestIdentity); err != nil {
		return false, err
	}
	return true, nil
}
func (p *ProxmoxMigrationRuntime) noRadioAttachments(ctx context.Context) error {
	if p.SourceLifecycle != nil {
		if p.USB != nil {
			return errors.New("container USB transfer requires a supported explicit adapter")
		}
		if err := p.SourceLifecycle.VerifyNoRadios(ctx); err != nil {
			return err
		}
	}
	for _, entry := range []struct {
		client *substrate.Client
		id     int
	}{{p.Source, p.SourceGrant.ID}, {p.Target, p.TargetSpec.ID}} {
		if entry.client == nil {
			continue
		}
		devices, err := entry.client.Devices(ctx, entry.id)
		if err != nil {
			return err
		}
		for _, device := range devices {
			if p.USB == nil || device != p.USB.Slot {
				return errors.New("radio/PCI migration requires an explicitly selected serial-verified exclusive transfer adapter")
			}
		}
	}
	return nil
}
func (p *ProxmoxMigrationRuntime) targetState(ctx context.Context, state string, out substrate.Submission) (bool, error) {
	if out.TaskRef != "" {
		task, err := p.Target.ObserveTask(ctx, out.TaskRef)
		if err != nil {
			return false, err
		}
		if task.Complete() && !task.Succeeded() {
			return false, errors.New("target lifecycle failed")
		}
	}
	g, err := p.Target.Guest(ctx, p.TargetSpec.ID)
	if err != nil {
		return false, err
	}
	if _, err := guestStopped(g.Status); err != nil {
		return false, err
	}
	return g.Status == state, nil
}

func (p *ProxmoxMigrationRuntime) verifyUSBSource(ctx context.Context) error {
	if p.USB == nil {
		return nil
	}
	_, err := p.sourceGrant(ctx)
	return err
}

func (p *ProxmoxMigrationRuntime) sourceGrant(ctx context.Context) (substrate.ObservedGuestGrant, error) {
	grant := p.SourceGrant
	if p.USB == nil {
		return grant, nil
	}
	if p.SourceLifecycle != nil {
		return grant, ErrUnauthorized
	}
	return p.Source.VerifyUSBPowerSource(ctx, p.Target, *p.USB, grant)
}
