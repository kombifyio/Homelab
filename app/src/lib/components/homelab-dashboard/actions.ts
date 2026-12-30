import {
  deployWithFirstSetupApproval,
  retryRolloutWithFirstSetupApproval,
} from "#lib/adoption/first-setup.svelte.js";
import { parseApiError } from "#lib/api/errors.js";
import {
  isModernDeployment,
  provisionStack,
  resumeRemoteEnrollment,
} from "#lib/api/stacks.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  getOrCreateStackActionIdempotency,
  settleStackActionIdempotency,
  type StackIdempotentAction,
} from "#lib/idempotency/managed-runtime.js";
import { retryDispatchFor } from "#lib/support/server-outcome.js";
import type { DashboardFailure, StackDashboardItem } from "./types.js";

export async function runKeyedStackAction<Result>(
  stackId: string,
  action: StackIdempotentAction,
  dispatch: (key: string) => Promise<Result>,
): Promise<Result> {
  const attempt = getOrCreateStackActionIdempotency(
    window.sessionStorage,
    stackId,
    action,
  );
  try {
    const result = await dispatch(attempt.key);
    settleStackActionIdempotency(window.sessionStorage, attempt, {
      status: 202,
    });
    return result;
  } catch (cause) {
    const parsed = parseApiError(cause);
    settleStackActionIdempotency(window.sessionStorage, attempt, parsed);
    throw cause;
  }
}

export function retryDispatchForFailure(
  failure: DashboardFailure,
  deployments: readonly StackDashboardItem[],
) {
  const deployment = deployments.find(
    (item) => item.id === failure.kit_deployment_id,
  );
  return retryDispatchFor(failure, {
    modern: deployment ? isModernDeployment(deployment) : false,
  });
}

export async function executeFailureRetry(params: {
  failure: DashboardFailure;
  deployments: readonly StackDashboardItem[];
  connectedServers: number;
}): Promise<string> {
  const targetDeployment = params.deployments.find(
    (deployment) => deployment.id === params.failure.kit_deployment_id,
  );
  if (!targetDeployment) {
    throw new Error(
      tr("ui.homelabDashboardPage.theFailedStackkitDeploymentIs"),
    );
  }
  // Same authority the guidance panel uses to decide whether to offer
  // the retry step at all, so a rendered button always has a call.
  const dispatch = retryDispatchForFailure(params.failure, params.deployments);
  const result =
    dispatch?.kind === "rollout"
      ? await retryRolloutWithFirstSetupApproval(targetDeployment.id, {
          source_job_id: dispatch.sourceJobId,
          ...(dispatch.leaseId ? { lease_id: dispatch.leaseId } : {}),
        })
      : dispatch?.kind === "provision"
        ? await runKeyedStackAction(targetDeployment.id, "provision", (key) =>
            provisionStack(targetDeployment.id, key),
          )
        : dispatch?.kind === "deploy"
          ? await runKeyedStackAction(targetDeployment.id, "deploy", (key) =>
              deployWithFirstSetupApproval(targetDeployment.id, key),
            )
          : dispatch?.kind === "remote_enrollment"
            ? await resumeRemoteEnrollment(targetDeployment.id, {
                pairing_job_id: params.failure.job_id,
              })
            : null;
  if (!result) {
    throw new Error(tr("ui.homelabDashboardPage.thisFailedRunCannotBe"));
  }
  const paramsQuery = new URLSearchParams();
  paramsQuery.set("name", targetDeployment.name);
  paramsQuery.set("stack_id", targetDeployment.id);
  if (dispatch?.kind === "remote_enrollment") {
    const pairingJobId =
      ("pairing_job_id" in result &&
        typeof result.pairing_job_id === "string" &&
        result.pairing_job_id.trim()) ||
      params.failure.job_id;
    if (pairingJobId) paramsQuery.set("pairing_job_id", pairingJobId);
  } else if ("job_id" in result && result.job_id) {
    paramsQuery.set("job_id", result.job_id);
  }
  // With a server already connected, the failed one was an addition.
  const addedServer =
    dispatch?.kind === "remote_enrollment" && params.connectedServers > 0;
  paramsQuery.set("operation", addedServer ? "add-server" : "stack");
  return `/stacks/creating?${paramsQuery.toString()}`;
}

export async function executeStartRollout(
  deployment: StackDashboardItem,
): Promise<string> {
  const result = await runKeyedStackAction(deployment.id, "deploy", (key) =>
    deployWithFirstSetupApproval(deployment.id, key),
  );
  return `/stacks/creating?name=${encodeURIComponent(deployment.name)}&stack_id=${encodeURIComponent(
    deployment.id,
  )}${result.job_id ? `&job_id=${encodeURIComponent(result.job_id)}` : ""}&phase=rollout`;
}
