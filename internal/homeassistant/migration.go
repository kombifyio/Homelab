package homeassistant

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/substrate"
	"github.com/kombifyio/homelab/internal/substrateprovision"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/ril/workflows"
)

// MigrationRuntime is bound by the local substrate executor, never by request
// booleans. Done means a fresh native observation proved the postcondition.
// Isolation includes an API-reachable management channel, blocked production
// egress and detached radios. StopSource includes every source app/container.
type MigrationRuntime interface {
	PrepareIsolated(context.Context) (bool, error)
	VerifyIsolation(context.Context) (bool, error)
	// TargetAdapter is the hardware address of the reserved target's management
	// adapter, read where the target is hosted and never from the target itself.
	TargetAdapter(context.Context) (string, error)
	// SourceAdapters are the hardware addresses of the network adapters of the
	// guest that StopSource and StartSource act on, none for a container.
	SourceAdapters(context.Context) ([]string, error)
	StopSource(context.Context) (bool, error)
	StartSource(context.Context) (bool, error)
	// StopTarget powers the target off. Only a target whose state is already
	// kept, or that was never used, is stopped like this.
	StopTarget(context.Context) (bool, error)
	// ShutdownTarget lets the target write its state and switch itself off.
	ShutdownTarget(context.Context) (bool, error)
	StartTarget(context.Context) (bool, error)
	// StartTargetIsolated starts a stopped target only after its devices were
	// returned and its isolation was observed.
	StartTargetIsolated(context.Context) (bool, error)
	// SourceReturnable proves that the original can be started again.
	SourceReturnable(context.Context) error
	// Hold keeps every other step off the target until it is released.
	Hold() func()
	TransferToTarget(context.Context) (bool, error)
	TransferToSource(context.Context) (bool, error)
	// SourceStopped returns true,nil only when the original is explicitly proven
	// stopped and false,nil only when it is explicitly proven running; any other
	// or unverified state returns an error.
	SourceStopped(context.Context) (bool, error)
	// TargetStopped returns true,nil only when the target is explicitly proven
	// stopped and false,nil only when it is explicitly proven running; any other
	// or unverified state returns an error.
	TargetStopped(context.Context) (bool, error)
	// ObserveSystems reads both systems for display. It changes nothing and
	// does not wait for a step that holds the target.
	ObserveSystems(context.Context) (original, target SystemState)
}

// SystemState is what was just observed of one of both systems.
type SystemState string

const (
	SystemRunning SystemState = "running"
	SystemStopped SystemState = "stopped"
	// SystemIsolated is a target that runs, provably without devices and
	// production network. A target whose isolation is not proven is running.
	SystemIsolated SystemState = "isolated"
	SystemUnknown  SystemState = "unknown"
)

type OperationCustody interface {
	// Lookup reads a receipt without claiming its operation.
	Lookup(context.Context, string) (map[string]any, bool, error)
	// ListCopies reads a page of completed index entries. A nil target list
	// is reserved for a store the person assigned.
	ListCopies(ctx context.Context, prefix, after string, targets []string, limit int) ([]map[string]any, error)
	Claim(context.Context, string) (bool, map[string]any, error)
	// Save never changes a completed receipt; it answers errReceiptComplete.
	Save(context.Context, string, map[string]any) error
	// Advance replaces one record that still reads as seen and claims others with
	// their receipts, all or nothing. It says whether it did.
	Advance(ctx context.Context, key string, seen, next map[string]any, added map[string]map[string]any) (bool, error)
	RecoveryKey(context.Context, string) (string, error)
	ReadRecoveryKey(context.Context, string) (string, error)
}
type ArchiveStore interface {
	// Put reads the whole copy before it writes anything, so a reader that fails
	// at its end keeps the copy out of the store.
	Put(context.Context, string, io.Reader) (backupstore.ArchiveReceipt, error)
	Open(context.Context, backupstore.ArchiveReceipt) (io.ReadCloser, error)
	Verify(context.Context, backupstore.ArchiveReceipt) error
	// Target names this exact store without revealing its address or access.
	Target() string
}

// MigrationBinding is trusted owner configuration. Tokens remain inside the
// clients; request input selects only these exact, already-authorized IDs.
type MigrationBinding struct {
	ProvisionRequest                                                                      substrateprovision.Request
	SourceBackup                                                                          NativeBackup
	OwnerID, SourceServiceID, TargetBindingRef, AuthorizationRef, DependencyAssessmentRef string
	SourceCore, TargetCore                                                                *Client
	SourceSupervisor, TargetSupervisor                                                    *Supervisor
	Custody                                                                               OperationCustody
	Archives                                                                              ArchiveSource
	Runtime                                                                               MigrationRuntime
	Container                                                                             ContainerInventory
	ExternalData                                                                          []ExternalData
}

func (b *MigrationBinding) Activities() map[string]workflow.ActivityFunc {
	return map[string]workflow.ActivityFunc{
		workflows.ActHAAssess:             b.assess,
		workflows.ActHASourceArchive:      b.archive(false),
		workflows.ActHAProvisionIsolated:  b.provision([]string{"fresh_haos", "devices_isolated", "egress_isolated", "target_identity_bound"}),
		workflows.ActHARestoreIsolated:    b.restore,
		workflows.ActHAVerifyRestore:      b.verifyRestore,
		workflows.ActHAStopSource:         b.ofArchivedSource(b.stopSource),
		workflows.ActHATransferToTarget:   b.cutoverStep(b.RuntimeTransferTarget, []string{"exclusive_device_ownership", "network_assignment_verified", "previous_instance_stopped"}),
		workflows.ActHAStartTarget:        b.cutoverStep(b.RuntimeStartTarget, []string{"target_started"}),
		workflows.ActHAVerifyTarget:       b.verifyActive(false),
		workflows.ActHATargetArchive:      b.ofArchivedSource(b.archive(true)),
		workflows.ActHAStopTarget:         b.ofArchivedSource(b.runtimeStep(b.RuntimeStopTarget, []string{"stopped", "apps_stopped", "device_control_quiesced", "identity_verified"})),
		workflows.ActHATargetFinalArchive: b.archive(true),
		workflows.ActHAStopCopiedTarget:   b.runtimeStep(b.RuntimeStopCopiedTarget, []string{"stopped", "apps_stopped", "device_control_quiesced", "identity_verified"}),
		workflows.ActHATransferToSource:   b.runtimeStep(b.RuntimeTransferSource, []string{"exclusive_device_ownership", "network_assignment_verified", "previous_instance_stopped"}),
		workflows.ActHAStartSource:        b.ofArchivedSource(b.runtimeStep(b.RuntimeStartSource, []string{"source_started"})),
		workflows.ActHAVerifySource:       b.verifyActive(true),
	}
}
func (b *MigrationBinding) authorize(input map[string]any) error {
	if b == nil || b.SourceCore == nil || b.TargetCore == nil || b.sourceBackup() == nil || b.TargetSupervisor == nil || b.Custody == nil || b.Archives == nil || b.Runtime == nil || b.DependencyAssessmentRef == "" {
		return errors.New("home Assistant native migration binding incomplete")
	}
	req, _ := input["request"].(map[string]any)
	if str(input, "owner_id") != b.OwnerID || b.OwnerID == "" || str(req, "source_service_id") != b.SourceServiceID || b.SourceServiceID == "" || str(req, "target_binding_ref") != b.TargetBindingRef || b.TargetBindingRef == "" || str(req, "authorization_ref") != b.AuthorizationRef || b.AuthorizationRef == "" {
		return errors.New("home Assistant migration binding authorization denied")
	}
	return nil
}
func (b *MigrationBinding) assess(ctx context.Context, input map[string]any) (map[string]any, error) {
	if err := b.authorize(input); err != nil {
		return nil, err
	}
	if err := b.separateTarget(ctx); err != nil {
		return nil, err
	}
	platform, err := b.sourceBackup().Observe(ctx)
	if err != nil {
		return nil, err
	}
	observation, err := b.SourceCore.Observe(ctx)
	if err != nil {
		return nil, err
	}
	if !b.sourceBackup().BackupAllowed() || !b.TargetSupervisor.grants.Restore || !b.TargetSupervisor.grants.Backup {
		return nil, errors.New("native source backup, target restore and rollback-backup grants required")
	}
	out := proof("source_identity_verified", "native_backup_available", "dependency_assessment_configured", "lifecycle_authorized", "target_binding_verified")
	out["installation_method"] = platform.InstallationMethod
	out["platform_observation"] = platform
	out["core_observation"] = observation
	out["dependency_assessment_ref"] = b.DependencyAssessmentRef
	return out, nil
}

func (b *MigrationBinding) archive(target bool) workflow.ActivityFunc {
	return func(ctx context.Context, input map[string]any) (map[string]any, error) {
		if err := b.authorize(input); err != nil {
			return nil, err
		}
		s := b.sourceBackup()
		if target {
			s = b.restoredSupervisor()
		}
		core := b.SourceCore
		if target {
			core = b.TargetCore
		}
		archives, err := b.Archives.Bind(ctx)
		if err != nil {
			return nil, err
		}
		key := workflow.IdempotencyKeyFromContext(ctx)
		if target {
			if ready, err := b.targetForBackup(ctx, key); err != nil {
				return nil, err
			} else if !ready {
				return pending(), nil
			}
		}
		adapter := ""
		if source, haos := s.(*Supervisor); haos && !target {
			if adapter, err = b.sourceGuest(ctx, source); err != nil {
				return nil, err
			}
		}
		state, err := core.stateBefore(ctx, b.Custody, key)
		if err != nil {
			return nil, err
		}
		out, err := createNativeArchive(ctx, key, s, core, state, b.Custody, archives, b.DependencyAssessmentRef, "", archiveProvenance{})
		if _, container := s.(*CoreBackup); !container {
			if out, err = declaredDependencies(out, err); err != nil || out["pending"] == true {
				return out, err
			}
			if !target {
				out[sourceAdapterField] = adapter
				return out, nil
			}
			// Without its devices and the production network the target changed
			// nothing for the household since: this copy is its final state.
			if _, err = b.Runtime.VerifyIsolation(ctx); substrateTransient(err) {
				return nil, err
			}
			out["isolated"] = err == nil
			return out, nil
		}
		if err != nil || out["pending"] == true {
			return out, err
		}
		// A Container source goes no further than its archive until the copy
		// itself was opened and every external part is accounted for.
		assessment, err := assessContainerArchive(ctx, out, key, b.Custody, core, archives, b.Container, b.ExternalData)
		if err != nil {
			return nil, err
		}
		if !assessment.IsolatedRestoreReady {
			return nil, fmt.Errorf("home Assistant Container backup is not complete enough to restore: %s", strings.Join(assessment.reasons(), ", "))
		}
		if !assessment.SourceState.Current {
			return nil, assessment.SourceState.unproven()
		}
		out["external_dependencies_accounted"] = true
		out["recovery"] = assessment
		return out, nil
	}
}

// targetForBackup says when the target can be backed up. No target is left
// without a copy of its own from this return, whatever an earlier one made or
// the retained run says about it. A stopped target is started for the copy only
// without its devices and its production network, so it can control nothing.
func (b *MigrationBinding) targetForBackup(ctx context.Context, key string) (bool, error) {
	if _, begun, err := b.Custody.Lookup(ctx, key); err != nil || begun {
		return begun, err
	}
	if err := b.Runtime.SourceReturnable(ctx); err != nil {
		return false, err
	}
	stopped, err := b.Runtime.TargetStopped(ctx)
	if err != nil {
		return false, err
	}
	if !stopped {
		sourceStopped, err := b.Runtime.SourceStopped(ctx)
		if err != nil {
			return false, err
		}
		if !sourceStopped {
			// Two running systems: only an isolated target may go on.
			if _, err = b.Runtime.VerifyIsolation(ctx); err != nil {
				if substrateTransient(err) {
					return false, err
				}
				stopped, err = b.Runtime.ShutdownTarget(ctx)
				if err != nil || !stopped {
					return false, err
				}
			}
		}
	}
	if stopped {
		if started, err := b.Runtime.StartTargetIsolated(ctx); err != nil || !started {
			return false, err
		}
	}
	// A backup ordered while Home Assistant still starts would be lost: its
	// order is never repeated.
	if _, err = b.TargetCore.Observe(ctx); err == nil {
		err = b.restoredSupervisor().ready(ctx)
	}
	return err == nil, err
}

func (b *MigrationBinding) restore(ctx context.Context, input map[string]any) (map[string]any, error) {
	if err := b.authorize(input); err != nil {
		return nil, err
	}
	if err := b.separateTarget(ctx); err != nil {
		return nil, err
	}
	archives, err := b.Archives.Bind(ctx)
	if err != nil {
		return nil, err
	}
	isolated, err := b.Runtime.VerifyIsolation(ctx)
	if err != nil {
		return nil, err
	}
	if !isolated {
		return nil, errors.New("target isolated management path not verified")
	}
	evidence, _ := input["evidence"].(map[string]any)
	source, _ := evidence[workflows.ActHASourceArchive].(map[string]any)
	archive, err := retainedIn(archives, source)
	if err != nil {
		return nil, err
	}
	if err = archives.Verify(ctx, archive); err != nil {
		return nil, err
	}
	password, err := b.Custody.ReadRecoveryKey(ctx, str(source, "recovery_key_ref"))
	if err != nil {
		return nil, err
	}
	key := workflow.IdempotencyKeyFromContext(ctx)
	holder := targetHolder(ctx, input)
	if _, _, err = b.takeTarget(ctx, holder, map[string]any{"target_binding_ref": b.TargetBindingRef}); err != nil {
		return nil, err
	}
	// Everything that only reads and can fail comes before a claim: a claimed
	// order that was never sent looks like one whose answer was lost.
	var copied io.Reader
	var uploadSupervisor *Supervisor
	receipt, begun, err := b.Custody.Lookup(ctx, key+":upload")
	if err != nil {
		return nil, err
	}
	if !begun {
		if uploadSupervisor, err = b.readyTargetSupervisor(ctx); err != nil {
			return nil, err
		}
		reader, e := archives.Open(ctx, archive)
		if e != nil {
			return nil, e
		}
		defer reader.Close()
		copied = reader
	}
	slug := str(receipt, "slug")
	if !begun {
		sending, cancel, err := b.targetOrders().step(ctx, holder, targetStep, key+":upload")
		if err != nil {
			return nil, err
		}
		defer cancel()
		out, err := uploadSupervisor.UploadBackup(sending, copied)
		if err != nil {
			return nil, err
		}
		slug = out.Slug
		if err = b.Custody.Save(ctx, key+":upload", map[string]any{"slug": slug}); err != nil {
			return nil, err
		}
	}
	if slug == "" {
		supervisor, err := b.readyTargetSupervisor(ctx)
		if err != nil {
			return nil, err
		}
		info, err := supervisor.BackupInfo(ctx, str(source, "slug"))
		if errors.Is(err, ErrUnavailable) {
			return nil, err
		}
		if err != nil {
			return nil, errors.New("uncertain backup upload requires reconciliation")
		}
		slug = info.Slug
	}
	receipt, begun, err = b.Custody.Lookup(ctx, key+":restore")
	if err != nil {
		return nil, err
	}
	job := str(receipt, "job_id")
	if !begun {
		supervisor, err := b.readyTargetSupervisor(ctx)
		if err != nil {
			return nil, err
		}
		if _, err = supervisor.BackupInfo(ctx, slug); err != nil {
			return nil, err
		}
		sending, cancel, err := b.targetOrders().step(ctx, holder, orderSent, key+":restore", "sent")
		if err != nil {
			return nil, err
		}
		defer cancel()
		out, err := supervisor.SubmitRestore(sending, slug, password)
		if err != nil {
			return nil, err
		}
		job = out.JobID
		if err = b.Custody.Save(ctx, key+":restore", map[string]any{"job_id": job}); err != nil {
			return nil, err
		}
	}
	if job == "" {
		return nil, errors.New("uncertain native restore must be reconciled; it will not be resubmitted")
	}
	open := func(err error) bool { return errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnauthorized) }
	done, err := b.TargetSupervisor.ObserveJob(ctx, job)
	// The restore replaces the accounts, so a refused one says nothing about the
	// job. What the Supervisor said about it stands, whatever the other account gets.
	if open(err) && b.TargetSupervisor.viaCore {
		done, err = b.restoredSupervisor().ObserveJob(ctx, job)
	}
	if open(err) {
		return pending(), nil
	}
	if err != nil {
		return nil, err
	}
	if !done {
		return pending(), nil
	}
	if err = b.targetOrders().finish(ctx, holder); err != nil {
		return nil, err
	}
	return proof("restore_completed", "devices_isolated", "egress_isolated", "baseline_skipped"), nil
}

func (b *MigrationBinding) targetOrders() orders {
	return orders{b.Custody, func(n int) string { return "native-restore-order/" + encoded(b.TargetBindingRef, strconv.Itoa(n)) }}
}

// targetHolder names who holds the target: all steps of one move share its run, an
// isolated restore has only its own operation.
func targetHolder(ctx context.Context, input map[string]any) string {
	if run := str(input, "run_id"); run != "" {
		return "home-assistant-move/" + run
	}
	return workflow.IdempotencyKeyFromContext(ctx)
}

// takeTarget gives the target to one restore. An earlier one that never sent its
// restore cannot send it once it lost its place. Otherwise only the target can
// tell that it ended, a copy of the source says nothing about it.
func (b *MigrationBinding) takeTarget(ctx context.Context, key string, record map[string]any) (map[string]any, bool, error) {
	return b.targetOrders().admit(ctx, key, 0, record, func(last map[string]any) bool { return b.targetOver(ctx, last) })
}

func (b *MigrationBinding) targetOver(ctx context.Context, last map[string]any) bool {
	if last["cutover"] == true {
		// The household waits for this target or already uses it. Only an original
		// that runs again says that the cutover is over; a return ends that way too.
		stopped, err := b.Runtime.SourceStopped(ctx)
		return err == nil && !stopped
	}
	if last["sent"] != true {
		return true
	}
	if stopped, err := b.Runtime.TargetStopped(ctx); err == nil && stopped {
		return true
	}
	return b.TargetSupervisor.idle(ctx) || b.TargetSupervisor.viaCore && b.restoredSupervisor().idle(ctx)
}

// prepareTarget starts the target of the restore that holds it. Preparing can
// change its isolation and start it, so each time it needs the place again. Once
// the restore was sent, a running target is left alone and no later order waits.
func (b *MigrationBinding) prepareTarget(ctx context.Context, key string) (bool, error) {
	if _, sent, err := b.Custody.Lookup(ctx, key+":restore"); err != nil {
		return false, err
	} else if sent {
		if stopped, err := b.Runtime.TargetStopped(ctx); err != nil || !stopped {
			return err == nil, err
		}
	}
	return b.prepareHeld(ctx, key)
}

func (b *MigrationBinding) prepareHeld(ctx context.Context, holder string) (bool, error) {
	preparing, cancel, err := b.targetOrders().step(ctx, holder, targetStep, "")
	if err != nil {
		return false, err
	}
	defer cancel()
	return b.RuntimePrepare(preparing)
}

// Restoring HA also restores its native accounts/tokens. The retained source
// read credential is therefore the exact post-restore Core credential; the
// pre-restore target account is never recreated or written into the archive.
func (b *MigrationBinding) restoredSupervisor() *Supervisor {
	if !b.TargetSupervisor.viaCore {
		return b.TargetSupervisor
	}
	s := *b.TargetSupervisor
	c := *s.client
	c.token = b.TargetCore.token
	s.client = &c
	return &s
}

// readyTargetSupervisor returns the Supervisor client currently accepted by the
// target. After an earlier isolated restore on a viaCore target, the restored
// source accounts have replaced the initial target account. The original accepts
// those too, so only the reserved guest is answered for.
func (b *MigrationBinding) readyTargetSupervisor(ctx context.Context) (*Supervisor, error) {
	s := b.TargetSupervisor
	err := s.ready(ctx)
	if errors.Is(err, ErrUnauthorized) && s.viaCore {
		s = b.restoredSupervisor()
		err = s.ready(ctx)
	}
	if err == nil {
		err = b.reservedTarget(ctx, s)
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (b *MigrationBinding) verifyRestore(ctx context.Context, input map[string]any) (map[string]any, error) {
	if err := b.authorize(input); err != nil {
		return nil, err
	}
	archives, err := b.Archives.Bind(ctx)
	if err != nil {
		return nil, err
	}
	isolated, err := b.Runtime.VerifyIsolation(ctx)
	if err != nil {
		return nil, err
	}
	if !isolated {
		return nil, errors.New("target restore isolation unverified")
	}
	// The original would pass every comparison below.
	if err = b.reservedTarget(ctx, b.restoredSupervisor()); err != nil {
		return nil, err
	}
	target, err := b.TargetCore.Observe(ctx)
	if err != nil {
		return nil, err
	}
	evidence, _ := input["evidence"].(map[string]any)
	archive, _ := evidence[workflows.ActHASourceArchive].(map[string]any)
	// An isolated restore has to match its copy, also when the original is gone or
	// moved on. Its integrations are compared below with those retained with the
	// copy. A move goes on only while the running original still matches as well.
	info, _ := archive["backup_info"].(map[string]any)
	version, components := str(info, "homeassistant"), []string(nil)
	if str(input, "run_id") != "" {
		source, err := b.SourceCore.Observe(ctx)
		if err != nil {
			return nil, err
		}
		version, components = source.CoreVersion, source.Components
	}
	if version == "" || target.CoreVersion != version {
		return nil, errors.New("restored Core version differs from source")
	}
	if !containsComponents(target.Components, components) {
		return nil, errors.New("restored integration inventory differs from source")
	}
	raw, _ := json.Marshal(archive["entity_ids"])
	var originalIDs []string
	if json.Unmarshal(raw, &originalIDs) != nil || originalIDs == nil {
		return nil, errors.New("source entity identity inventory missing")
	}
	targetIDs, err := b.TargetCore.EntityIDs(ctx)
	if err != nil {
		return nil, err
	}
	if !containsComponents(targetIDs, originalIDs) {
		return nil, errors.New("restored entity identities differ from source backup")
	}
	retained, err := retainedIn(archives, archive)
	if err != nil {
		return nil, err
	}
	if err = archives.Verify(ctx, retained); err != nil {
		return nil, err
	}
	password, err := b.Custody.ReadRecoveryKey(ctx, str(archive, "recovery_key_ref"))
	if err != nil {
		return nil, err
	}
	// The same entities may hold older values: compare with the state retained
	// right before the backup, not with a source that moved on since.
	made, _, err := b.Custody.Lookup(ctx, str(archive, "recovery_key_ref"))
	if err != nil {
		return nil, err
	}
	identities, err := b.TargetCore.identities(ctx)
	if err != nil {
		return nil, err
	}
	states, err := b.TargetCore.states(ctx)
	if err != nil {
		return nil, err
	}
	if restored := recordIn(made).restored(sealer(password), identities, states); !restored.Current {
		return nil, restored.unproven()
	}
	key := "verified-recovery/" + retained.SHA256
	if _, _, err = b.Custody.Claim(ctx, key); err != nil {
		return nil, err
	}
	if err = b.Custody.Save(ctx, key, map[string]any{"verified": true, "values_verified": true, "archive_sha256": retained.SHA256, "core_version": target.CoreVersion}); err != nil {
		return nil, err
	}
	return proof("authenticated", "configuration_verified", "identities_preserved", "devices_isolated", "egress_isolated"), nil
}
func (b *MigrationBinding) verifyActive(source bool) workflow.ActivityFunc {
	return func(ctx context.Context, input map[string]any) (map[string]any, error) {
		if err := b.authorize(input); err != nil {
			return nil, err
		}
		c := b.TargetCore
		stopped, err := b.Runtime.SourceStopped(ctx)
		if source {
			c = b.SourceCore
			stopped, err = b.Runtime.TargetStopped(ctx)
		}
		if err != nil {
			return nil, err
		}
		if !stopped {
			return nil, errors.New("other Home Assistant instance is not proven stopped")
		}
		if _, err := c.Observe(ctx); err != nil {
			return nil, err
		}
		archives, err := b.Archives.Bind(ctx)
		if err != nil {
			return nil, err
		}
		evidence, _ := input["evidence"].(map[string]any)
		keys := []string{workflows.ActHASourceArchive}
		out := proof("authenticated", "healthy", "original_retained", "original_archive_retained")
		if source {
			keys = append(keys, workflows.ActHATargetArchive)
			if evidence[workflows.ActHATargetFinalArchive] != nil {
				keys = append(keys, workflows.ActHATargetFinalArchive)
			}
			out["target_archive_retained"] = true
		}
		for _, key := range keys {
			receipt, _ := evidence[key].(map[string]any)
			archive, err := retainedIn(archives, receipt)
			if err != nil {
				return nil, err
			}
			if err = archives.Verify(ctx, archive); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
}
func (b *MigrationBinding) runtimeStep(fn func(context.Context) (bool, error), keys []string) workflow.ActivityFunc {
	return func(ctx context.Context, input map[string]any) (map[string]any, error) {
		if err := b.authorize(input); err != nil {
			return nil, err
		}
		done, err := fn(ctx)
		if err != nil {
			return nil, err
		}
		if !done {
			return pending(), nil
		}
		return proof(keys...), nil
	}
}

// ProvenNoSourceShutdown only accepts the original order as evidence once a
// run reached stop-source. The cutover mark survives lost responses, a change
// of owner, and later orders taking the target.
func (b *MigrationBinding) ProvenNoSourceShutdown(ctx context.Context, run *workflow.Run) (bool, error) {
	return b.failedBeforeShutdown(ctx, run, false)
}

// SealFailedMove closes the check-to-dispatch race against an earlier worker.
// The original arrival deadline stays in force for any in-flight requests.
func (b *MigrationBinding) SealFailedMove(ctx context.Context, run *workflow.Run) (bool, error) {
	return b.failedBeforeShutdown(ctx, run, true)
}

func (b *MigrationBinding) failedBeforeShutdown(ctx context.Context, run *workflow.Run, seal bool) (bool, error) {
	if run == nil || run.Type != workflows.TypeHomeAssistantMigration ||
		(run.Status != workflow.RunFailed && run.Status != workflow.RunCancelled) ||
		workflows.HomeAssistantStopSourceCompleted(run) {
		return false, nil
	}
	if b == nil || b.Custody == nil || b.TargetBindingRef == "" || run.RunID == "" || run.Input["target_binding_ref"] != b.TargetBindingRef {
		return false, errors.New("home Assistant migration order unavailable")
	}
	orders := b.targetOrders()
	holder := "home-assistant-move/" + run.RunID
	for n := 0; ; n++ {
		key := orders.place(n)
		order, found, err := b.Custody.Lookup(ctx, key)
		if err != nil {
			return false, err
		}
		if !found {
			return !workflows.HomeAssistantStopSourceReached(run), nil
		}
		if str(order, "operation") != holder {
			continue
		}
		if _, cutover := order["cutover"]; cutover {
			return false, nil
		}
		if !seal || order["passed"] == true || order["sealed"] == true {
			return true, nil
		}
		next := maps.Clone(order)
		next["sealed"] = true
		won, err := b.Custody.Advance(ctx, key, order, next, nil)
		if err != nil || won {
			return won, err
		}
		// A concurrent retry may have sealed the same order. Only a
		// previously sealed or superseded order is safe to adopt.
		current, found, err := b.Custody.Lookup(ctx, key)
		_, cutover := current["cutover"]
		return found && !cutover && str(current, "operation") == holder &&
			(current["passed"] == true || current["sealed"] == true), err
	}
}

// Mark the existing target order after every read-only check, immediately
// before dispatch. The same compare-and-swap also rejects a sealed order.
func (b *MigrationBinding) stopSource(ctx context.Context, input map[string]any) (map[string]any, error) {
	if err := b.authorize(input); err != nil {
		return nil, err
	}
	if str(input, "run_id") == "" {
		return nil, errors.New("home Assistant migration run id required")
	}
	holder := targetHolder(ctx, input)
	if err := b.targetOrders().checkHeld(ctx, holder); err != nil {
		if !errors.Is(err, ErrOutcomeUncertain) {
			return nil, fmt.Errorf("%w: the reservation could not be read: %w", ErrUnavailable, err)
		}
		return nil, err
	}
	commitCutover := func(ctx context.Context) (context.Context, context.CancelFunc, error) {
		holding, cancel, err := b.targetOrders().step(ctx, holder, targetStep, "", "cutover")
		if err != nil && !errors.Is(err, ErrOutcomeUncertain) {
			err = fmt.Errorf("%w: the reservation could not be recorded: %w", ErrUnavailable, err)
		}
		return holding, cancel, err
	}
	var done bool
	var err error
	if p, ok := b.Runtime.(*ProxmoxMigrationRuntime); ok {
		done, err = p.stopSourceChecked(ctx, commitCutover)
	} else {
		var stopped bool
		stopped, err = b.Runtime.SourceStopped(ctx)
		if err == nil {
			holding, cancel, cerr := commitCutover(ctx)
			if cerr != nil {
				return nil, cerr
			}
			defer cancel()
			if stopped {
				done = true
			} else {
				done, err = b.Runtime.StopSource(holding)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if !done {
		return pending(), nil
	}
	return proof("stopped", "apps_stopped", "device_control_quiesced", "identity_verified"), nil
}

// cutoverStep goes on only while this run holds the target it restored and
// verified. A run that lost it ends at its first such step, with the original
// still running. From that step on nobody else can take the target, however long
// the run is held up. A return does not ask for the place.
func (b *MigrationBinding) cutoverStep(fn func(context.Context) (bool, error), keys []string) workflow.ActivityFunc {
	return func(ctx context.Context, input map[string]any) (map[string]any, error) {
		return b.runtimeStep(func(ctx context.Context) (bool, error) {
			holding, cancel, err := b.targetOrders().step(ctx, targetHolder(ctx, input), targetStep, "", "cutover")
			if err != nil && !errors.Is(err, ErrOutcomeUncertain) {
				// Nothing happened yet. A record that cannot be read for a moment must
				// not end a move whose original is already off.
				err = fmt.Errorf("%w: the reservation could not be recorded: %w", ErrUnavailable, err)
			}
			if err != nil {
				return false, err
			}
			defer cancel()
			return fn(holding)
		}, keys)(ctx, input)
	}
}

// provision starts no target before the source's copy was read from the store
// it was made in. The later steps and every way back stay independent of the
// store.
func (b *MigrationBinding) provision(keys []string) workflow.ActivityFunc {
	return func(ctx context.Context, input map[string]any) (map[string]any, error) {
		if err := b.authorize(input); err != nil {
			return nil, err
		}
		archives, err := b.Archives.Bind(ctx)
		if err != nil {
			return nil, err
		}
		evidence, _ := input["evidence"].(map[string]any)
		source, _ := evidence[workflows.ActHASourceArchive].(map[string]any)
		archive, err := retainedIn(archives, source)
		if err != nil {
			return nil, err
		}
		// The claim says the copy was read, so polls do not read it again.
		key := workflow.IdempotencyKeyFromContext(ctx) + ":copy-read"
		_, read, err := b.Custody.Lookup(ctx, key)
		if err != nil {
			return nil, err
		}
		if !read {
			if err = archives.Verify(ctx, archive); err != nil {
				return nil, err
			}
			if _, _, err = b.Custody.Claim(ctx, key); err != nil {
				return nil, err
			}
		}
		// Another run or an isolated restore may still use this target. This run
		// takes it before it prepares it and keeps it for its own restore.
		holder := targetHolder(ctx, input)
		if _, _, err = b.takeTarget(ctx, holder, map[string]any{"target_binding_ref": b.TargetBindingRef}); waits(err) {
			return map[string]any{"pending": true, "waiting_for_target": true}, nil
		} else if err != nil {
			return nil, err
		}
		return b.runtimeStep(func(ctx context.Context) (bool, error) { return b.prepareHeld(ctx, holder) }, keys)(ctx, input)
	}
}
func (b *MigrationBinding) RuntimePrepare(ctx context.Context) (bool, error) {
	return b.Runtime.PrepareIsolated(ctx)
}
func (b *MigrationBinding) RuntimeStopSource(ctx context.Context) (bool, error) {
	return b.Runtime.StopSource(ctx)
}
func (b *MigrationBinding) RuntimeStopTarget(ctx context.Context) (bool, error) {
	if err := b.Runtime.SourceReturnable(ctx); err != nil {
		return false, err
	}
	return b.Runtime.ShutdownTarget(ctx)
}

// RuntimeStopCopiedTarget switches off a target that is still as isolated as
// its final copy found it.
func (b *MigrationBinding) RuntimeStopCopiedTarget(ctx context.Context) (bool, error) {
	if _, err := b.Runtime.VerifyIsolation(ctx); err != nil {
		return false, err
	}
	return b.Runtime.StopTarget(ctx)
}
func (b *MigrationBinding) RuntimeStartSource(ctx context.Context) (bool, error) {
	ok, err := b.Runtime.TargetStopped(ctx)
	if err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("target must be stopped before original activation")
	}
	return b.Runtime.StartSource(ctx)
}
func (b *MigrationBinding) RuntimeStartTarget(ctx context.Context) (bool, error) {
	ok, err := b.Runtime.SourceStopped(ctx)
	if err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("source must be stopped before target activation")
	}
	return b.Runtime.StartTarget(ctx)
}
func (b *MigrationBinding) RuntimeTransferTarget(ctx context.Context) (bool, error) {
	ok, err := b.Runtime.SourceStopped(ctx)
	if err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("source must be stopped before attachment transfer")
	}
	return b.Runtime.TransferToTarget(ctx)
}
func (b *MigrationBinding) RuntimeTransferSource(ctx context.Context) (bool, error) {
	ok, err := b.Runtime.TargetStopped(ctx)
	if err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("target must be stopped before attachment return")
	}
	return b.Runtime.TransferToSource(ctx)
}

// observeAgain says that a step got no current answer: the system still starts,
// its host is busy or an answer was lost. Every step observes before it acts and
// never repeats a native order, so it may look again within its window.
func observeAgain(err error) bool {
	return errors.Is(err, ErrUnavailable) || substrateTransient(err)
}
func substrateTransient(err error) bool { return errors.Is(err, substrate.ErrTransient) }

func proof(keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		out[k] = true
	}
	return out
}
func pending() map[string]any                 { return map[string]any{"pending": true} }
func str(m map[string]any, key string) string { v, _ := m[key].(string); return v }
func operationName(key string) string {
	hash := sha256.Sum256([]byte(key))
	return "kombify-migration-" + hex.EncodeToString(hash[:])
}

// retainedIn reads the receipt of a copy that has to lie in this store.
func retainedIn(store ArchiveStore, receipt map[string]any) (backupstore.ArchiveReceipt, error) {
	if err := sameStore(store, receipt); err != nil {
		return backupstore.ArchiveReceipt{}, err
	}
	return archiveReceipt(receipt)
}
func archiveReceipt(m map[string]any) (backupstore.ArchiveReceipt, error) {
	var size int64
	switch v := m["archive_bytes"].(type) {
	case int64:
		size = v
	case float64:
		size = int64(v)
	}
	r := backupstore.ArchiveReceipt{ObjectKey: str(m, "archive_ref"), SHA256: str(m, "archive_sha256"), Bytes: size, ETag: str(m, "archive_etag")}
	if r.ObjectKey == "" || len(r.SHA256) != 64 || size <= 0 {
		return r, errors.New("retained source archive receipt missing")
	}
	return r, nil
}
func containsComponents(actual, required []string) bool {
	available := map[string]bool{}
	for _, value := range actual {
		available[value] = true
	}
	for _, value := range required {
		if !available[value] {
			return false
		}
	}
	return true
}
