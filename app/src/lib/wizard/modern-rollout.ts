/**
 * kombify-Homelab Modern Homelab rollout
 *
 * A Modern Homelab rolls out its home server and its cloud server as one job.
 * The job result records the phase that runs (`modern_rollout.current`) and,
 * when the rollout stopped, the closed reason (`modern_link`). This module
 * turns both into what the creation view shows: the running phase on the
 * apply task, and one sentence for the reasons a person can act on.
 */

import { tr } from "#lib/i18n.svelte.js";
import { APPLY_TASK_ID } from "./rollout-progress";
import type { Task } from "./task-status";

export interface ModernRollout {
  current: string;
  completed: string[];
  homeServerId: string;
  cloudServerId: string;
  /** The Cloud member's sign-in from Home as the last Verify saw it. */
  memberIdentity: string;
}

/**
 * What is left after a verified Modern rollout: the person's first passkey at
 * home (design 5.1 step 7), or nothing.
 */
export type ModernOutcome = "passkey" | "done";

export interface ModernLinkFailure {
  reason: string;
  nodeRef: string;
  serverIds: string[];
}

function record(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
}

function text(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

/** The Modern rollout record of a deploy job result, or null. */
export function extractModernRollout(
  result: Record<string, unknown> | null | undefined,
): ModernRollout | null {
  const rollout = record(result?.modern_rollout);
  if (!rollout) return null;
  const completed = Array.isArray(rollout.completed)
    ? rollout.completed.filter(
        (item): item is string => typeof item === "string",
      )
    : [];
  return {
    current: text(rollout.current),
    completed,
    homeServerId: text(rollout.home_server_id),
    cloudServerId: text(rollout.cloud_server_id),
    memberIdentity: text(rollout.member_identity),
  };
}

/**
 * The outcome of a Modern rollout whose Verify passed, or null while it runs,
 * after it failed, and for every other kit. The passkey is outstanding only
 * while Verify saw the cloud server waiting for the confirmation at home.
 */
export function modernOutcome(
  rollout: ModernRollout | null,
): ModernOutcome | null {
  if (!rollout?.completed.includes("verify")) return null;
  switch (rollout.memberIdentity) {
    case "waiting-for-home-confirmation":
      return "passkey";
    case "joined":
      return "done";
  }
  return null;
}

/** The closed reason a Modern rollout stopped with, or null. */
export function extractModernLinkFailure(
  result: Record<string, unknown> | null | undefined,
): ModernLinkFailure | null {
  const link = record(result?.modern_link);
  const reason = text(link?.reason);
  if (!link || !reason) return null;
  const servers = Array.isArray(link.servers)
    ? link.servers.map(text).filter(Boolean)
    : [];
  const serverId = text(link.server_id);
  return {
    reason,
    nodeRef: text(link.node_ref),
    serverIds: servers.length > 0 ? servers : serverId ? [serverId] : [],
  };
}

/**
 * What the person reads while a phase runs (design 5.1 steps 3 to 6). The
 * link keys and lease belong to setting up the cloud server; from the cloud
 * server's plan on, both servers are being connected.
 */
export function modernPhaseText(phase: string): string {
  switch (phase) {
    case "home":
      return tr("stack.link.settingUpHome");
    case "member":
    case "identity_renewal":
    case "link":
      return tr("stack.link.settingUpCloud");
    case "cloud_plan":
    case "home_apply":
    case "cloud_apply":
    case "verify":
      return tr("stack.link.connecting");
  }
  return "";
}

/** The apply task, while it runs, says which Modern phase is running. */
export function withModernPhase(
  tasks: Task[],
  rollout: ModernRollout | null,
): Task[] {
  const message = rollout ? modernPhaseText(rollout.current) : "";
  if (!message) return tasks;
  return tasks.map((task) =>
    task.id === APPLY_TASK_ID && task.status === "running"
      ? { ...task, message }
      : task,
  );
}

/** The kit's own name for the install step of a Modern rollout. */
export function modernInstallLabel(rollout: ModernRollout | null): string {
  return rollout ? tr("stack.link.install") : "";
}

/**
 * The servers a failure sentence names: the cloud server for an unreachable
 * link (Home cannot reach it), otherwise the servers the failure names.
 */
export function modernFailureServerIds(
  failure: ModernLinkFailure,
  rollout: ModernRollout | null,
): string[] {
  if (failure.reason === "link_handshake_timeout" && rollout?.cloudServerId) {
    return [rollout.cloudServerId];
  }
  return failure.serverIds;
}

/**
 * One sentence for the reasons a person can act on (design section 7), or ""
 * for every other reason: those keep the general failure help.
 */
export function modernFailureText(
  failure: ModernLinkFailure,
  serverNames: string[],
): string {
  const server = serverNames.join(", ");
  if (!server) return "";
  switch (failure.reason) {
    case "link_address_collision":
      return tr("stack.link.failed.collision", { server });
    case "link_vpn_policy_routing":
      return tr("stack.link.failed.vpn", { server });
    case "link_handshake_timeout":
      return tr("stack.link.failed.unreachable", { server });
    case "guard_update_required":
      return tr("stack.link.failed.guard", { server });
  }
  return "";
}

/**
 * The name of a Modern failure and the first thing to do about it, shown on
 * the failed step instead of the general help. Every closed link reason gets
 * a name; the reasons a person can act on get their own first step.
 */
export function modernFailureHelp(
  failure: ModernLinkFailure | null,
): { title: string; steps: string[] } | null {
  if (!failure) return null;
  const retry = tr("stack.link.help.retry");
  switch (failure.reason) {
    case "link_handshake_timeout":
      return {
        title: tr("stack.link.help.unreachable.title"),
        steps: [tr("stack.link.help.unreachable.step"), retry],
      };
    case "link_address_collision":
      return {
        title: tr("stack.link.help.collision.title"),
        steps: [tr("stack.link.help.collision.step"), retry],
      };
    case "link_vpn_policy_routing":
      return {
        title: tr("stack.link.help.vpn.title"),
        steps: [tr("stack.link.help.vpn.step"), retry],
      };
    case "guard_update_required":
      return {
        title: tr("stack.link.help.guard.title"),
        steps: [tr("stack.link.help.guard.step"), retry],
      };
  }
  return {
    title: tr("stack.link.help.other.title"),
    steps: [tr("stack.link.help.other.step"), retry],
  };
}

/** The failed step names the Modern failure and its first step. */
export function withModernFailure(
  tasks: Task[],
  help: { title: string; steps: string[] } | null,
): Task[] {
  if (!help) return tasks;
  return tasks.map((task) =>
    task.status === "failed"
      ? { ...task, errorMessage: help.title, troubleshooting: help.steps }
      : task,
  );
}
