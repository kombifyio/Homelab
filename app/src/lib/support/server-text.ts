/**
 * What the page says when the server answers with a sentence.
 *
 * The server writes its error messages and its guidance in English. An English
 * reader keeps them, because they name the exact case. In every other language
 * the page says what happened by the reason code or the HTTP status, in the
 * language of the page (design standard §11: clients resolve codes, never
 * backend prose). The original sentence stays on the error for support.
 */

import { getLocale, tr, type MessageKey } from "#lib/i18n.svelte.js";
import {
  ERROR_TROUBLESHOOTING,
  getTroubleshootingForError,
} from "#lib/wizard/provider-errors.js";

const TOPIC_CODES = {
  plan: ["entitlement_required", "missing_entitlement"],
  confirm: [
    "server_security_step_up_required",
    "server_reach_step_up_required",
    "tenant_handoff_step_up_required",
    "identity_upgrade_step_up_required",
    "outcome_resolution_step_up_required",
    "step_up_required",
  ],
  ownerDecides: [
    "owner_decides",
    "owner_approval_required",
    "owner_confirmation_required",
    "privileged_route_owner_decision_required",
  ],
  busy: [
    "maintenance_active",
    "node_operation_active",
    "package_manager_busy",
    "application_control_locked",
    "stack_operations_busy",
    "routing_rollout_in_progress",
    "inventory_projection_busy",
  ],
  locked: ["service_locked"],
  offline: [
    "agent_not_connected",
    "heartbeat_stale",
    "identity_server_offline",
    "rollout_retry_guard_not_connected",
    "observation_stale",
    "no_guard",
  ],
  changed: [
    "plan_stale",
    "impact_changed",
    "impact_confirmation_required",
    "inventory_revision_stale",
    "idempotency_conflict",
    "idempotency_key_reused",
    "layout_recommendation_changed",
    "restart_plan_changed",
    "routing_revision_conflict",
    "routing_revision_mismatch",
    "service_server_changed",
    "stack_identity_mutation_conflict",
    "stack_identity_revision_conflict",
  ],
  notHere: [
    "agent_capability_missing",
    "boot_id_unknown",
    "control_plane_host",
    "owner_ssh_access_disabled",
    "server_hardware_incompatible",
    "substrate_node",
    "unattended_reboot_unsupported",
    "unsupported_os",
    "unsupported_package_manager",
  ],
  demo: ["demo_account", "protected_demo_server"],
  creating: ["provider_provisioning"],
  connecting: ["awaiting_guard_heartbeat", "awaiting_pairing"],
  attention: ["worker_reported_degraded"],
  providerFailed: ["provider_failed"],
  dailyLimit: ["managed_runtime_daily_create_limit"],
  newAccount: ["managed_runtime_new_account_ramp"],
  paused: ["managed_runtime_create_disabled"],
  cancelled: ["owner_cancelled"],
  notBack: ["node_did_not_return"],
  notStarted: [
    "dispatch_interrupted",
    "reboot_abandoned",
    "stackkit_runtime_convergence_pending",
    "stackkits_target_cli_not_installed",
    "stackkits_updates_on_hold",
    "stackkits_upgrade_required",
    "stackkits_upgrade_source_too_old",
    "stale_operations_digest",
    "upgrade_kit_unsupported",
  ],
  tookLong: ["deadline_exceeded", "guard_heartbeat_timeout"],
  updateParts: ["apply_partial"],
  updateFailed: ["dpkg_broken", "install_failed"],
  removed: ["server_removed"],
  interrupted: ["rollout_interrupted"],
  certificate: ["acme_rate_limited", "stackkit_acme_rate_limited"],
  serviceStopped: [
    "service_stopped_by_owner",
    "stackkits_upgrade_service_stopped",
  ],
  updateUnfinished: ["stackkits_upgrade_unfinished"],
  newRollout: [
    "stored_plan_invalid",
    "stored_plan_regenerate_required",
    "stored_plan_upgrade_required",
  ],
  ownBackup: ["managed_backup_custody"],
  remoteCopyCapExceeded: ["remote_copy_cap_exceeded"],
  remoteCopyUsageUnavailable: ["remote_copy_usage_unavailable"],
  remoteCopyCapUnavailable: ["remote_copy_cap_unavailable"],
  portTaken: [
    "host_listener_occupied",
    "host_port_reserved",
    "port_allocation_conflict",
  ],
  name: ["homelab_name_invalid", "stack_identity_name_invalid"],
  invitation: ["household_invitation_invalid"],
  alreadyInstalled: ["wizard_extend_nothing_new"],
} as const satisfies Record<string, readonly string[]>;

type CodeTopic = keyof typeof TOPIC_CODES;
type Topic =
  | CodeTopic
  | "failed"
  | "invalid"
  | "signIn"
  | "forbidden"
  | "missing"
  | "conflict"
  | "tooLarge"
  | "tooMany"
  | "unavailable"
  | "pending";

const TOPIC_OF_CODE = new Map<string, CodeTopic>(
  Object.entries(TOPIC_CODES).flatMap(([topic, codes]) =>
    codes.map((code) => [code, topic as CodeTopic] as const),
  ),
);

function topicOfStatus(status: number): Topic {
  switch (status) {
    case 400:
    case 422:
      return "invalid";
    case 401:
      return "signIn";
    case 403:
      return "forbidden";
    case 404:
    case 410:
      return "missing";
    case 409:
    case 412:
    case 423:
      return "conflict";
    case 413:
      return "tooLarge";
    case 429:
      return "tooMany";
    case 502:
    case 503:
    case 504:
      return "unavailable";
    default:
      return "failed";
  }
}

function sentence(topic: Topic, part: "title" | "body"): string {
  return tr(`serverText.${topic}.${part}` as MessageKey);
}

/** Whether the server's own English sentence is in the reader's language. */
export function readsServerText(): boolean {
  return getLocale() === "en";
}

/** What an answer with this HTTP status means, in the language of the page. */
export function statusSentence(status: number): string {
  return sentence(topicOfStatus(status), "body");
}

type JsonRecord = Record<string, unknown>;

function isRecord(value: unknown): value is JsonRecord {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/** The codes an envelope carries, the most exact one first. */
function codesOf(...sources: unknown[]): string[] {
  return sources
    .filter(isRecord)
    .flatMap((source) => [
      source.reason_code,
      source.reasonCode,
      source.reason,
      source.error_code,
      source.errorCode,
      source.code,
    ])
    .filter((code): code is string => typeof code === "string" && code !== "");
}

/**
 * The sentence for a refused request: by its codes when one is known, otherwise
 * by its HTTP status.
 */
export function refusalSentence(
  status: number,
  code: string | undefined,
  details: unknown,
): string {
  for (const candidate of codesOf(details, { code })) {
    const topic = TOPIC_OF_CODE.get(candidate);
    if (topic) return sentence(topic, "body");
  }
  return statusSentence(status);
}

/** The words for a guidance, by code, by known cause or by its status. */
function guidanceWords(
  owner: JsonRecord,
  status: number,
): { title: string; body: string } {
  const codes = codesOf(owner, owner.result);
  for (const code of codes) {
    const topic = TOPIC_OF_CODE.get(code);
    if (topic) {
      return { title: sentence(topic, "title"), body: sentence(topic, "body") };
    }
  }
  for (const code of codes) {
    const known = getTroubleshootingForError(code);
    if (known !== ERROR_TROUBLESHOOTING.unknown_error) {
      return { title: known.message, body: known.details };
    }
  }
  const topic = owner.status === "pending" ? "pending" : topicOfStatus(status);
  return { title: sentence(topic, "title"), body: sentence(topic, "body") };
}

/**
 * The steps a page can act on keep their id and kind and get a label in the
 * language of the page. A step that is only an English sentence is left out;
 * the guidance itself already says what to do.
 */
function guidanceSteps(steps: unknown): JsonRecord[] {
  if (!Array.isArray(steps)) return [];
  return steps.filter(isRecord).flatMap((step) => {
    if (step.kind === "retry") {
      return [{ ...step, label: tr("common.retry"), description: undefined }];
    }
    if (step.kind === "handoff") {
      return [
        {
          ...step,
          label: tr("serverText.step.support"),
          description: undefined,
        },
      ];
    }
    return [];
  });
}

/**
 * Puts every `user_guidance` in a freshly read server answer into the language
 * of the page, wherever it sits (a refusal, a job, a server's last outcome).
 * Changes the answer in place; an English reader keeps the server's words.
 */
export function localizeServerGuidance(answer: unknown, status = 0): void {
  if (readsServerText()) return;
  if (Array.isArray(answer)) {
    for (const entry of answer) localizeServerGuidance(entry, status);
    return;
  }
  if (!isRecord(answer)) return;
  const guidance = answer.user_guidance;
  if (isRecord(guidance)) {
    answer.user_guidance = {
      ...guidanceWords(answer, status),
      next_steps: guidanceSteps(guidance.next_steps),
    };
  }
  for (const [key, value] of Object.entries(answer)) {
    if (key !== "user_guidance") localizeServerGuidance(value, status);
  }
}
