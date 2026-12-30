import {
  isManagedDeployment,
  isModernDeployment,
  type KitDeployment,
  type ModernTeardownServer,
  type ModernTeardownStepState,
  type OfflineStackServer,
  type ServerDisposition,
} from "#lib/api/stacks.js";
import { tr } from "#lib/i18n.svelte.js";

// A home that is being removed ("stopping") is read again until it is gone:
// the page then says so and leads on instead of keeping the old state.
export const REMOVAL_STATES = ["stopping", "destroying", "deleting"] as const;
export const REMOVED_STATES = ["destroyed", "deleted"] as const;
export const REMOVAL_FOLLOW_MS = 4000;
export const REMOVAL_FOLLOW_LIMIT_MS = 20 * 60 * 1000;

export type ModernJobState = "running" | "completed" | "failed" | null;

export interface ModernTeardownStep {
  id: string;
  label: string;
  state: ModernTeardownStepState;
}

export function deploymentState(deployment: KitDeployment): string {
  return (deployment.state || deployment.status || "").trim().toLowerCase();
}

export function isBeingRemoved(deployment: KitDeployment): boolean {
  return (REMOVAL_STATES as readonly string[]).includes(
    deploymentState(deployment),
  );
}

export function isRemoved(deployment: KitDeployment): boolean {
  return (REMOVED_STATES as readonly string[]).includes(
    deploymentState(deployment),
  );
}

export const modernStateLabels: Record<ModernTeardownStepState, () => string> =
  {
    pending: () => tr("ui.settings.modernDelete.state.pending"),
    removed: () => tr("ui.settings.modernDelete.state.removed"),
    none: () => tr("ui.settings.modernDelete.state.none"),
    gone: () => tr("ui.settings.modernDelete.state.gone"),
    not_bound: () => tr("ui.settings.modernDelete.state.not_bound"),
    failed: () => tr("ui.settings.modernDelete.state.failed"),
  };

// Why a step failed, in plain words; a reason without one says nothing more.
export const modernReasonLabels: Record<string, () => string> = {
  workload_removal_failed: () =>
    tr("ui.settings.modernDelete.reason.workload_removal_failed"),
  link_step_failed: () =>
    tr("ui.settings.modernDelete.reason.link_step_failed"),
  link_custody_unavailable: () =>
    tr("ui.settings.modernDelete.reason.link_custody_unavailable"),
  member_revoke_incomplete: () =>
    tr("ui.settings.modernDelete.reason.member_revoke_incomplete"),
  modern_node_mismatch: () =>
    tr("ui.settings.modernDelete.reason.modern_node_mismatch"),
  modern_node_unavailable: () =>
    tr("ui.settings.modernDelete.reason.modern_node_unavailable"),
  modern_cloud_apply_unrecorded: () =>
    tr("ui.settings.modernDelete.reason.modern_cloud_apply_unrecorded"),
  stackkits_link_unavailable: () =>
    tr("ui.settings.modernDelete.reason.stackkits_link_unavailable"),
  // A server went silent, or came back, while the deletion waited: its
  // admission at the start refused it.
  server_absence_confirmation_required: () =>
    tr("ui.settings.modernDelete.reason.serverChanged"),
  offline_removal_unconfirmed_server: () =>
    tr("ui.settings.modernDelete.reason.serverChanged"),
  offline_removal_server_online: () =>
    tr("ui.settings.modernDelete.reason.serverChanged"),
  copies_warning_owner_person_only: () =>
    tr("ui.settings.deleteBody.homeAssistantCopiesPersonOnly"),
};

// A step nobody runs right now waits only while the job runs.
export function modernStepLabel(
  state: ModernTeardownStepState,
  modernJobState: ModernJobState,
): string {
  return state === "pending" && modernJobState !== "running"
    ? tr("ui.settings.modernDelete.state.notStarted")
    : modernStateLabels[state]();
}

// What the deletion does to the servers: a managed server is deleted with
// its data at the provider; the owner's own servers stay, with the apps'
// data on them (StackKits removes each app without its volumes).
// The page only reads the homelab; the backend decides and refuses a
// deletion whose dialog said the opposite (see confirmDelete).
export function resolveServerDisposition(
  deployment: KitDeployment,
  correctedDisposition: ServerDisposition | null,
): ServerDisposition {
  if (correctedDisposition) return correctedDisposition;
  if (isModernDeployment(deployment)) return "kept";
  return isManagedDeployment(deployment) ? "deleted" : "kept";
}

export function formatDeleteDescription(
  deployment: KitDeployment,
  options: {
    detachedHome: boolean;
    offlineServers: OfflineStackServer[];
    correctedDisposition: ServerDisposition | null;
  },
): string {
  if (options.detachedHome) {
    return tr("ui.settings.serverDetachedBody", {
      servers: options.offlineServers.map((server) => server.name).join(", "),
    });
  }
  if (
    resolveServerDisposition(deployment, options.correctedDisposition) ===
    "deleted"
  ) {
    return tr("ui.settings.thisDecommissionsTheManagedRuntime");
  }
  if (isModernDeployment(deployment)) {
    return tr("ui.settings.deleteBody.modern");
  }
  return tr("ui.settings.deleteBody.ownServer");
}

// A finished Modern deletion: the apps' data stays only on a server that
// was reached; a server confirmed gone or without its agent was not.
export function modernDoneBody(servers: ModernTeardownServer[]): string {
  const unreached = (server: ModernTeardownServer) =>
    server.link === "gone" || server.link === "not_bound";
  if (!servers.some(unreached)) return tr("ui.settings.modernDelete.doneBody");
  return servers
    .map((server) =>
      unreached(server)
        ? server.role === "home"
          ? tr("ui.settings.modernDelete.doneUnreached.home")
          : tr("ui.settings.modernDelete.doneUnreached.cloud")
        : server.role === "home"
          ? tr("ui.settings.modernDelete.doneKept.home")
          : tr("ui.settings.modernDelete.doneKept.cloud"),
    )
    .join(" ");
}

export function modernRoleLabel(role: ModernTeardownServer["role"]): string {
  return role === "home"
    ? tr("ui.settings.modernDelete.home")
    : tr("ui.settings.modernDelete.cloud");
}

export function modernTeardownSteps(
  server: ModernTeardownServer,
): ModernTeardownStep[] {
  const steps: ModernTeardownStep[] = [];
  if (server.access) {
    steps.push({
      id: "access",
      label: tr("ui.settings.modernDelete.access"),
      state: server.access,
    });
  }
  steps.push({
    id: "link",
    label: tr("ui.settings.modernDelete.link"),
    state: server.link,
  });
  steps.push({
    id: "apps",
    label: tr("ui.settings.modernDelete.apps"),
    state: server.workloads,
  });
  return steps;
}

// The finished or stopped Modern deletion's failure, per server and step.
// refused names the servers a refusal at the start of an attempt is about
// (the job's destroy_admission_refusal), when nothing ran on them.
export function modernFailureMessage(
  servers: ModernTeardownServer[],
  jobReason?: string,
  refused: string[] = [],
): string {
  const failed = servers.flatMap((server) =>
    modernTeardownSteps(server)
      .filter((step) => step.state === "failed")
      .map((step) => `${step.label} (${modernRoleLabel(server.role)})`),
  );
  const guardRoles = servers
    .filter((server) => server.reason === "guard_update_required")
    .map((server) => modernRoleLabel(server.role));
  const guard =
    guardRoles.length === 0 && jobReason === "guard_update_required"
      ? refused
      : guardRoles;
  const reasons = [
    ...new Set([...servers.map((server) => server.reason ?? ""), jobReason ?? ""]),
  ]
    .filter((reason) => reason in modernReasonLabels)
    .map((reason) => modernReasonLabels[reason]?.() ?? "");
  // The Guard text says what failed; the generic line is only for a
  // failure nothing else names.
  const summary =
    failed.length > 0
      ? [tr("ui.settings.modernDelete.failedItems", { items: failed.join(", ") })]
      : guard.length > 0
        ? []
        : [tr("ui.settings.deletionFailed")];
  return [
    ...summary,
    ...(guard.length > 0
      ? [tr("stack.link.failed.guard", { server: guard.join(", ") })]
      : []),
    ...reasons,
    tr("ui.settings.modernDelete.retrySafe"),
  ].join(" ");
}

export function admissionRefusalServers(result: unknown): string[] {
  const refusal = (
    result as { destroy_admission_refusal?: { servers?: unknown } } | null | undefined
  )?.destroy_admission_refusal;
  return Array.isArray(refusal?.servers)
    ? refusal.servers.filter(
        (server): server is string => typeof server === "string" && server !== "",
      )
    : [];
}
