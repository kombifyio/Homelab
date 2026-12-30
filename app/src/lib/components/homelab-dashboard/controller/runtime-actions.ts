import { goto } from "$app/navigation";
import { parseApiError } from "#lib/api/errors.js";
import {
  assignStackWorker,
  confirmCloudServerAtHome,
  decommissionMonthlyRuntime,
  reconnectMonthlyRuntime,
  resolveMonthlyRuntimeCustody,
  type StackCustodyLease,
} from "#lib/api/stacks.js";
import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
import { tr } from "#lib/i18n.svelte.js";
import { executeFailureRetry, executeStartRollout } from "../actions.js";
import { describeReconnectResult } from "../operations.js";
import type { DashboardActionHost } from "./host.js";

export async function retryOperationsAction(
  host: DashboardActionHost,
  reloadOperations: () => Promise<void>,
): Promise<void> {
  if (host.retryingOperations) return;
  host.retryingOperations = true;
  host.error = null;
  try {
    const failure = host.operations?.latestFailure;
    if (failure) {
      const href = await executeFailureRetry({
        failure,
        deployments: host.deployments,
        connectedServers: host.operations?.readiness?.connected_servers ?? 0,
      });
      await goto(href);
      return;
    }
    await reloadOperations();
  } catch (err) {
    const parsed = parseApiError(err);
    host.error = tr("ui.homelab.retryFailed", { message: parsed.message });
  } finally {
    host.retryingOperations = false;
  }
}

export async function assignWorkerToDeploymentAction(
  host: DashboardActionHost,
  kitDeploymentId: string | undefined,
  workerId: string,
): Promise<void> {
  if (!kitDeploymentId || !host.operationsEvidenceFresh) return;
  host.assigningWorkerId = workerId;
  host.error = null;
  try {
    await assignStackWorker(kitDeploymentId, workerId);
    await host.load();
  } catch (err) {
    const parsed = parseApiError(err);
    host.error = parsed.message;
  } finally {
    host.assigningWorkerId = null;
  }
}

export async function startRolloutAction(
  host: DashboardActionHost,
  deploymentId: string | undefined,
): Promise<void> {
  const deployment = host.deployments.find((item) => item.id === deploymentId);
  if (!deployment) return;
  if (!host.canRollout && deployment.id !== host.reviewStartDeployment?.id) {
    host.error =
      host.operationsError ||
      host.operations?.readiness?.message ||
      tr("ui.homelabDashboardPage.rolloutReadinessIsUnavailableRefresh");
    return;
  }

  host.rolloutLoading = true;
  host.error = null;

  try {
    const href = await executeStartRollout(deployment);
    // Success - navigate to rollout status page
    void goto(href);
  } catch (err) {
    const parsed = parseApiError(err);
    host.error = tr("ui.homelab.rolloutFailed", { message: parsed.message });
  } finally {
    host.rolloutLoading = false;
  }
}

// Reconnect re-runs the provider enrollment probe for a managed runtime. It
// cannot restart the Guard agent on the machine, so a probe that succeeds
// while the server stays offline is a normal — and previously invisible —
// result: the button spun, the page reloaded, and the card looked identical.
// Every path below therefore ends in a stated outcome.
export async function reconnectManagedRuntimeAction(
  host: DashboardActionHost,
  leaseId: string | undefined,
): Promise<void> {
  const normalizedLeaseId = leaseId?.trim();
  if (!normalizedLeaseId) return;

  host.reconnectingLeaseId = normalizedLeaseId;
  host.reconnectOutcome = null;
  host.decommissionError = null;
  host.error = null;
  try {
    const status = await reconnectMonthlyRuntime(normalizedLeaseId);
    await host.load();
    host.reconnectOutcome = describeReconnectResult(
      normalizedLeaseId,
      status,
      host.operations?.servers ?? [],
    );
  } catch (err) {
    const parsed = parseApiError(err);
    host.reconnectOutcome = {
      leaseId: normalizedLeaseId,
      tone: "error",
      title: tr("ui.homelabDashboardPage.reconnectFailed"),
      body:
        parsed.message ||
        tr("ui.homelabDashboardPage.theRuntimeProbeReturnedNo"),
    };
  } finally {
    host.reconnectingLeaseId = null;
  }
}

export async function decommissionLeaseAction(
  host: DashboardActionHost,
  leaseId: string | undefined,
): Promise<void> {
  const normalizedLeaseId = leaseId?.trim();
  if (!normalizedLeaseId) return;

  host.cleaningCustodyLeaseId = normalizedLeaseId;
  host.decommissionError = null;
  host.error = null;
  try {
    await decommissionMonthlyRuntime(normalizedLeaseId);
    await host.load();
  } catch (err) {
    const parsed = parseApiError(err);
    host.decommissionError =
      parsed.message || tr("ui.homelabDashboardPage.decommissionFailed");
  } finally {
    host.cleaningCustodyLeaseId = null;
  }
}

export async function resolveLeaseAction(
  host: DashboardActionHost,
  lease: StackCustodyLease,
): Promise<void> {
  if (host.resolvingCustodyLeaseId) return;
  const confirmed = await confirmInApp({
    title: tr("ui.homelabDashboardPage.resolveStaleCustodyRecord"),
    message: tr("ui.homelabDashboardPage.confirmThatTheProviderResource"),
    confirmText: tr("ui.homelabDashboardPage.resolveRecord"),
    tone: "warning",
  });
  if (!confirmed) return;

  host.resolvingCustodyLeaseId = lease.lease_id;
  host.decommissionError = null;
  host.error = null;
  try {
    await resolveMonthlyRuntimeCustody(lease.lease_id);
    await host.load();
  } catch (err) {
    const parsed = parseApiError(err);
    host.decommissionError =
      parsed.code === "upstream_unavailable"
        ? tr("ui.homelabDashboardPage.custodyRecordUnchangedTheHomelab")
        : parsed.message ||
          tr("ui.homelabDashboardPage.custodyResolutionFailed");
  } finally {
    host.resolvingCustodyLeaseId = null;
  }
}

export async function retryDestroyCleanupAction(
  host: DashboardActionHost,
): Promise<void> {
  const selection = host.failedCleanupAction;
  if (!selection) {
    host.decommissionError = tr(
      "ui.homelabDashboardPage.theFailedCleanupIsNot",
    );
    return;
  }
  if (selection.action === "resolve_custody") {
    await host.resolveCustodyLease(selection.lease);
    return;
  }
  await host.decommissionCustodyLease(selection.lease.lease_id);
}

export async function startConfirmAtHomeAction(
  host: DashboardActionHost,
  deploymentId: string,
  refreshDeployments: () => Promise<void>,
): Promise<void> {
  if (host.confirmStarting) return;
  host.confirmStarting = deploymentId;
  host.confirmError = null;
  try {
    await confirmCloudServerAtHome(deploymentId);
    await refreshDeployments();
  } catch {
    // Another tab or a running deploy may already be asking at home.
    await refreshDeployments();
    if (!host.memberConfirmationOpen) {
      host.confirmError = tr("stack.link.confirm.failed");
    }
  } finally {
    host.confirmStarting = null;
  }
}
