package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/pkg/backupstore"
)

// DestroyHandler creates a job handler for destroying stacks.
func DestroyHandler(cfg *ProvisionConfig) JobHandler {
	cfg = normalizeProvisionConfig(cfg)

	return func(ctx context.Context, job *Job, q *Queue) error {
		// An incomplete recovery row must not release addresses or revoke
		// backup access while its teardown authority is still unknown.
		managedRuntime, err := managedRuntimeDecommissionRequired(job)
		if err != nil {
			return wrapProvisionCause(StepCreateLease, err,
				"Could not verify whether provider-owned runtime teardown was required. Port claims were retained.")
		}
		if cfg.SupportReplacement != nil {
			snapshot := job.Snapshot()
			tenantID := payloadString(snapshot.Payload, tenantIDField)
			if checker, ok := cfg.SupportReplacement.Store.(SupportReplacementStackFenceChecker); ok && checker != nil {
				if fenceErr := checker.EnsureNoActiveSupportReplacementForStack(ctx, tenantID, snapshot.TargetID); fenceErr != nil {
					return wrapProvisionCause(StepCreateLease, fenceErr,
						"This stack is currently fenced by an active or conflicted Memory Cube S support replacement and cannot be destroyed until reconciled.")
				}
			}
			if checker, ok := cfg.SupportReplacement.Ops.(SupportReplacementStackFenceChecker); ok && checker != nil {
				if fenceErr := checker.EnsureNoActiveSupportReplacementForStack(ctx, tenantID, snapshot.TargetID); fenceErr != nil {
					return wrapProvisionCause(StepCreateLease, fenceErr,
						"This stack is currently fenced by an active or conflicted Memory Cube S support replacement and cannot be destroyed until reconciled.")
				}
			}
		}
		// The deletion is admitted again now that the job holds the stack:
		// whatever a deploy did while this job waited is torn down too.
		if !managedRuntime {
			if err := readmitDestroy(ctx, cfg, job, q); err != nil {
				if refusal, refused := destroyAdmissionRefusalOf(err); refused {
					return wrapProvisionCause(StepValidate, err, refusal.Message)
				}
				return err
			}
		}
		// Addresses go first: a kombify.me route must never outlive the server
		// it points at, because a released provider IP can be reassigned and
		// then pass ACME HTTP-01 for the stack's hostnames.
		if err := deregisterStackManagedAddresses(ctx, job, q); err != nil {
			return wrapProvisionCause(StepFinalize, err,
				"Could not remove this stack's kombify.me addresses. The decommission stays incomplete so no address keeps routing to a released server; retry the destroy.")
		}
		disconnectedHome, err := removesDisconnectedHome(job)
		if err != nil {
			return wrapProvisionCause(StepFinalize, fmt.Errorf("offline removal evidence invalid: %w", err),
				"The home's address was not given up because the offline removal confirmation could not be verified.")
		}
		if disconnectedHome && job.Snapshot().Payload[ReleaseAddressPayloadField] != true {
			if cfg.AddressKeep != nil {
				snapshot := job.Snapshot()
				kept, err := cfg.AddressKeep(ctx, managedRuntimeTenantIDFromSnapshot(snapshot, nil), managedRuntimeOwnerIDFromSnapshot(snapshot, nil), snapshot.TargetID)
				if err != nil {
					return wrapProvisionCause(StepFinalize, err,
						"Could not record the kombify.me address this home keeps. Nothing was removed; retry the removal.")
				}
				if kept {
					job.mutateResult(func(result map[string]interface{}) { result[HomeAddressKeptResultField] = true })
				}
			}
		} else if cfg.AddressRelease != nil {
			snapshot := job.Snapshot()
			if err := cfg.AddressRelease(ctx, managedRuntimeTenantIDFromSnapshot(snapshot, nil), managedRuntimeOwnerIDFromSnapshot(snapshot, nil), snapshot.TargetID); err != nil {
				return wrapProvisionCause(StepFinalize, err,
					"Could not release this home's kombify.me address. The decommission stays incomplete so the address does not outlive the home; retry the destroy.")
			}
		}
		// The backup token goes next, before the server: a decommissioned
		// stack must not keep a live credential to its off-site bucket.
		if cfg.BackupDecommissioner != nil {
			snapshot := job.Snapshot()
			if err := cfg.BackupDecommissioner(ctx, payloadString(snapshot.Payload, tenantIDField), snapshot.TargetID, payloadString(snapshot.Payload, "owner_id")); err != nil {
				if errors.Is(err, backupstore.ErrRetainedCopy) {
					return wrapProvisionCause(StepFinalize, err,
						"A backup store of this stack holds a Home Assistant copy or may still receive one. Its access is revoked and the store is kept, so the decommission stays incomplete.")
				}
				return wrapProvisionCause(StepFinalize, err,
					"Could not revoke this stack's off-site backup token. The decommission stays incomplete so no credential outlives the stack; retry the destroy.")
			}
		}
		// The origin certificate is revoked beside the backup token: no
		// certificate for a decommissioned stack's hostnames outlives it. A
		// failure is surfaced; an already revoked certificate is success.
		if cfg.OriginCertificates != nil {
			snapshot := job.Snapshot()
			if err := cfg.OriginCertificates.Decommission(ctx, payloadString(snapshot.Payload, tenantIDField), snapshot.TargetID); err != nil {
				return wrapProvisionCause(StepFinalize, err,
					"Could not revoke this stack's origin certificate. The decommission stays incomplete so no certificate outlives the stack; retry the destroy.")
			}
		}
		if _, err := destroyManagedRuntimeLeases(ctx, cfg, job, q); err != nil {
			if isJobWaitError(err) {
				return err
			}
			return wrapProvisionCause(StepCreateLease, err, managedServerDeletionDetails(err,
				"Could not decommission the managed runtime VPS. Provider resources were not marked destroyed."))
		}
		offlineRemoval := false
		noApplyRemoval := false
		var localSnapshot *portinventory.TeardownSnapshot
		if !managedRuntime && cfg.PortInventory != nil {
			snapshot, err := boundPortTeardownSnapshot(job)
			if err != nil {
				return wrapProvisionCause(StepFinalize, fmt.Errorf("local port teardown admission failed: %w", err),
					"Port claims were retained because the exact teardown snapshot could not be verified.")
			}
			localSnapshot = &snapshot
			// Servers the owner confirmed gone (admission proved them offline,
			// again at this attempt) end their custody first, before anything
			// else changes: a server that reported again fails the retirement
			// here, before the cloud server's access or apps are touched, and a
			// repeated attempt after the port claims were released still
			// retires them. They are never dispatched to.
			offline, offlineConfirmed, err := boundOfflineRemovalEvidence(job, snapshot)
			if err != nil {
				return wrapProvisionCause(StepFinalize, fmt.Errorf("offline removal evidence invalid: %w", err),
					"Port claims were retained because the offline removal confirmation could not be verified.")
			}
			if offlineConfirmed {
				offlineRemoval = true
				q.UpdateProgress(job.ID, 5, "Ending the custody of servers confirmed gone...")
				if err := retireOfflineRemovalServers(ctx, cfg, job, offline); err != nil {
					return wrapProvisionCause(StepFinalize, err,
						"Port claims were retained because the confirmed-gone servers' custody could not be ended; retry the removal.")
				}
			}
		}
		if !managedRuntime {
			// A Modern Homelab ends the cloud server's access to the home
			// network and removes the link and the cloud's apps first; Home's
			// apps follow below as for every local stack.
			if err := runModernTeardown(ctx, cfg, job, q); err != nil {
				return wrapProvisionCause(StepProvision, fmt.Errorf("Modern Homelab teardown failed: %w", err),
					"Port claims were retained because the link between home and cloud, the cloud server's access or its apps could not be removed; the deletion shows what is left.")
			}
		}
		if managedRuntime {
			if err := releasePortTeardownSnapshotForJob(ctx, cfg, job); err != nil {
				return wrapProvisionCause(StepFinalize, fmt.Errorf("port teardown release failed: %w", err),
					"Provider absence was verified, but port claims were retained because the exact teardown snapshot could not be released.")
			}
		} else if localSnapshot != nil {
			snapshot := *localSnapshot
			offline, offlineConfirmed, _ := boundOfflineRemovalEvidence(job, snapshot)
			if len(snapshot.Generations) == 0 {
				// No port claim is left (an earlier attempt released them after
				// removing the apps, or none was ever made): Home holds no app
				// of this stack to remove.
				if err := recordModernHomeWorkloads(ctx, job, q, ModernTeardownNone, ""); err != nil {
					return wrapProvisionCause(StepFinalize, err, "Port claims were retained because the deletion record could not be written.")
				}
			} else {
				// A stack the job history proves was never applied has no workload on any
				// node: its removal is the release of its claims and its control-plane state.
				_, noApplyConfirmed, err := boundNoApplyRemovalEvidence(job, snapshot)
				if err != nil {
					return wrapProvisionCause(StepFinalize, fmt.Errorf("no-Apply removal evidence invalid: %w", err),
						"Port claims were retained because the proof that nothing was applied could not be verified.")
				}
				noApplyRemoval = noApplyConfirmed
				if noApplyConfirmed {
					if err := recordModernHomeWorkloads(ctx, job, q, ModernTeardownNone, ""); err != nil {
						return wrapProvisionCause(StepFinalize, err, "Port claims were retained because the deletion record could not be written.")
					}
				}
				if !noApplyConfirmed && (!offlineConfirmed || !offline.CoversEveryGeneration(snapshot)) {
					if err := removeLocalStackKitWorkloads(ctx, cfg, job, q, snapshot); err != nil {
						if recordErr := recordModernHomeWorkloads(ctx, job, q, ModernTeardownFailed, "workload_removal_failed"); recordErr != nil {
							err = errors.Join(err, recordErr)
						}
						return wrapProvisionCause(StepProvision, fmt.Errorf("typed local StackKits removal failed: %w", err),
							"Port claims were retained because StackKits did not prove every applied workload absent.")
					}
					if err := recordModernHomeWorkloads(ctx, job, q, ModernTeardownRemoved, ""); err != nil {
						return wrapProvisionCause(StepFinalize, err, "Port claims were retained because the deletion record could not be written.")
					}
				}
			}
			if err := releasePortTeardownSnapshot(ctx, cfg, job, snapshot); err != nil {
				return wrapProvisionCause(StepFinalize, fmt.Errorf("local port teardown release failed: %w", err),
					"StackKits absence was verified, but port claims were retained because the exact teardown snapshot could not be released.")
			}
		}

		// Step 1: Locate work directory
		job.setStep(StepValidate)
		q.UpdateProgress(job.ID, 10, "Locating stack workspace...")

		workDir := filepath.Join(cfg.WorkDir, job.TargetID)
		_, workspaceErr := os.Stat(workDir)
		workspaceAbsent := os.IsNotExist(workspaceErr)
		if workspaceAbsent || offlineRemoval || noApplyRemoval {
			// No workspace found - it may have been cleaned up or never created.
			// A workspace that is there is not run against a server confirmed
			// gone, and is left as it is. Record that exact outcome before
			// reconciling the separately-owned control-plane projection.
			// Returning success without this handoff used to leave fresh failed
			// stacks visible indefinitely.
			workspaceState := DestroyWorkspaceStateAbsent
			if !workspaceAbsent {
				workspaceState = DestroyWorkspaceStateOfflineRemoval
				if noApplyRemoval && !offlineRemoval {
					workspaceState = DestroyWorkspaceStateNoApplyRemoval
				}
			}
			job.mutateResult(func(result map[string]interface{}) {
				result[DestroyWorkspaceStateResultField] = workspaceState
			})
			if err := reconcileDestroyedStack(ctx, cfg, job); err != nil {
				return err
			}
			doneMessage := "No workspace found, stack already destroyed"
			if offlineRemoval {
				doneMessage = "Stack removed; its server was confirmed gone"
			}
			if disconnectedHome {
				doneMessage = "Stack removed; what runs on its disconnected server was left alone"
			}
			if noApplyRemoval && !offlineRemoval {
				doneMessage = "Stack removed; nothing had been applied to its server"
			}
			q.UpdateProgress(job.ID, 100, doneMessage)
			return nil
		}

		q.UpdateProgress(job.ID, 20, "Workspace found")

		job.setStep(StepProvision)
		q.UpdateProgress(job.ID, 40, "Removing stack with StackKits...")
		workload := firstNonEmpty(job.TargetName, job.TargetID)
		_, typedLocalRemoval := job.Snapshot().Result[LocalStackKitRemovalEvidenceResultField]
		if !typedLocalRemoval {
			if err := destroyStackKitWorkspace(ctx, workDir, workload, StackKitLifecycleRequest{TenantID: payloadString(job.Payload, tenantIDField), StackID: job.TargetID}); err != nil {
				return wrapProvisionCause(StepProvision, err,
					"Could not remove the stack with the pinned StackKits CLI.")
			}
		}

		q.UpdateProgress(job.ID, 80, "Stack removed")

		// Step 3: Cleanup workspace (optional - keep state for audit)
		job.setStep(StepFinalize)
		q.UpdateProgress(job.ID, 90, "Cleaning up workspace...")

		// We keep the workspace for audit purposes, but mark as destroyed
		destroyedMarker := filepath.Join(workDir, ".destroyed")
		if err := os.WriteFile(destroyedMarker, []byte("destroyed"), 0644); err != nil {
			// Non-fatal: just log it
			q.UpdateProgress(job.ID, 95, "Warning: Could not mark workspace as destroyed")
		}

		job.mutateResult(func(result map[string]interface{}) {
			result[DestroyWorkspaceStateResultField] = DestroyWorkspaceStateRemoved
		})
		if err := reconcileDestroyedStack(ctx, cfg, job); err != nil {
			return err
		}
		q.UpdateProgress(job.ID, 100, "Destroy complete")

		return nil
	}
}

// reconcileDestroyedStack runs only after workload and provider teardown. A
// durable release failure must remain a failed/waiting destroy, never success.
func reconcileDestroyedStack(ctx context.Context, cfg *ProvisionConfig, job *Job) error {
	if cfg.NoWorkspaceDestroyReconciler == nil {
		return nil
	}
	snapshot := job.Snapshot()
	notice, _ := CopiesWarningFromPayload(snapshot.Payload)
	if err := cfg.NoWorkspaceDestroyReconciler(ctx, NoWorkspaceDestroyReconcileRequest{
		JobID:         snapshot.ID,
		CopiesWarning: notice,
		StackID:       snapshot.TargetID,
		TenantID:      payloadString(snapshot.Payload, tenantIDField),
		OwnerID:       payloadString(snapshot.Payload, "owner_id"),
	}); err != nil {
		if isJobWaitError(err) {
			return err
		}
		return wrapProvisionCause(StepFinalize, fmt.Errorf("destroy stack projection reconciliation failed: %w", err),
			"Workloads were removed, but the stack binding could not be released; retry removal.")
	}
	job.mutateResult(func(result map[string]interface{}) {
		result[DestroyProjectionReconciledResultField] = true
	})
	return nil
}

// deregisterStackManagedAddresses removes every managed kombify.me address of
// the stack being destroyed and records the absence evidence. It resolves the
// owner exactly as the rollout did when it registered the addresses.
func deregisterStackManagedAddresses(ctx context.Context, job *Job, q *Queue) error {
	snapshot := job.Snapshot()
	tenantID := managedRuntimeTenantIDFromSnapshot(snapshot, nil)
	ownerID := managedRuntimeOwnerIDFromSnapshot(snapshot, nil)
	if tenantID == "" || ownerID == "" || strings.TrimSpace(snapshot.TargetID) == "" {
		// Addresses are only registered for stacks with a complete identity.
		job.mutateResult(func(result map[string]interface{}) {
			result[ManagedAddressDeregistrationResultField] = map[string]any{"status": "not_bound"}
		})
		return nil
	}
	q.UpdateProgress(job.ID, 2, "Removing kombify.me addresses...")
	evidence, err := DeregisterManagedAddresses(ctx, ManagedAddressDeregistration{
		TenantID: tenantID,
		OwnerID:  ownerID,
		StackID:  snapshot.TargetID,
	})
	if err != nil {
		return err
	}
	job.mutateResult(func(result map[string]interface{}) {
		result[ManagedAddressDeregistrationResultField] = mergeManagedAddressEvidence(
			result[ManagedAddressDeregistrationResultField], evidence)
	})
	return nil
}

// mergeManagedAddressEvidence keeps what an earlier pass of the same destroy
// proved released. A destroy waiting on the provider resumes from the top, and
// each pass repeats the idempotent deregistration, whose later receipts list
// nothing. Overwriting lost the deleted routes and the install zone release
// proof (live 2026-09-23: five passes, the recorded last one empty).
func mergeManagedAddressEvidence(prior any, next map[string]any) map[string]any {
	previous, ok := prior.(map[string]any)
	if !ok || previous["status"] != "absent" || next["status"] != "absent" ||
		previous["owner_ref"] != next["owner_ref"] || previous["stack_ref"] != next["stack_ref"] ||
		previous["target_origin"] != next["target_origin"] {
		return next
	}
	merged := make(map[string]any, len(next))
	for key, value := range next {
		merged[key] = value
	}
	for _, key := range []string{"deleted", "origin_records", "zone_records"} {
		if combined := unionEvidenceItems(previous[key], next[key]); len(combined) > 0 {
			merged[key] = combined
		}
	}
	return merged
}

func unionEvidenceItems(values ...any) []any {
	out := []any{}
	seen := map[string]bool{}
	for _, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			continue
		}
		var items []any
		if json.Unmarshal(encoded, &items) != nil {
			continue
		}
		for _, item := range items {
			identity, _ := json.Marshal(item)
			if !seen[string(identity)] {
				seen[string(identity)] = true
				out = append(out, item)
			}
		}
	}
	return out
}
