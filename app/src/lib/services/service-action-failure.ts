/**
 * Why a governed service action did not work, as one plain sentence with the
 * next step.
 *
 * The control plane answers with stable codes for the log and for agents. A
 * person never reads those: every refusal maps to one of the sentences below,
 * and a code this file does not know is a cause on kombify's side, which the
 * control plane has already reported.
 */
import { ApiRequestError } from "../api/client";
import { tr } from "../i18n.svelte";

export type ServiceActionFailure =
  | "running"
  | "offline"
  | "locked"
  | "maintenance"
  | "changed"
  | "planChanged"
  | "gettingReady"
  | "unavailable"
  | "managedBackup"
  | "homeTooOld"
  | "denied"
  | "unreachable"
  | "ours"
  | "failed";

const BY_REASON: Record<string, ServiceActionFailure> = {
  service_action_active: "running",
  execution_in_progress: "running",
  service_server_offline: "offline",
  service_locked: "locked",
  application_control_locked: "locked",
  maintenance_active: "maintenance",
  inventory_revision_stale: "changed",
  service_server_changed: "changed",
  card_revision_mismatch: "changed",
  state_conflict: "changed",
  application_version_not_offered: "changed",
  application_digest_mismatch: "changed",
  managed_backup_custody: "managedBackup",
  stackkits_release_too_old: "homeTooOld",
  service_update_unavailable: "unavailable",
  service_backup_unavailable: "unavailable",
  approval_required: "ours",
  grant_required: "ours",
  connector_binding_required: "ours",
  connector_grant_insufficient: "ours",
  execution_admission_rejected: "ours",
  service_action_target_unavailable: "ours",
  governed_action_unavailable: "ours",
};

function reasonOf(error: ApiRequestError): string {
  const details = error.details;
  if (details && typeof details === "object") {
    const { reason_code, reason } = details as Record<string, unknown>;
    if (typeof reason_code === "string") return reason_code;
    if (typeof reason === "string") return reason;
  }
  return error.code ?? "";
}

export function serviceActionFailureKind(error: unknown): ServiceActionFailure {
  // No answer at all: a dropped connection or a request that ran out of time.
  if (!(error instanceof ApiRequestError)) return "unreachable";
  const known = BY_REASON[reasonOf(error)];
  if (known) return known;
  switch (error.status) {
    case 403:
    case 404:
      return "denied";
    case 400:
    case 409:
      return "unavailable";
    case 500:
      return "ours";
    default:
      return "unreachable";
  }
}

/** Why a finished governed action card did not work. */
export function serviceActionFailureKindForCard(card: {
  evidence?: { summary_codes?: string[] };
}): ServiceActionFailure {
  if (!card.evidence) return "ours";
  if (card.evidence.summary_codes?.includes("stackkit-restart-plan-changed")) {
    return "planChanged";
  }
  if (
    card.evidence.summary_codes?.includes(
      "stackkit-stackkit-runtime-convergence-pending",
    )
  ) {
    return "gettingReady";
  }
  return "failed";
}

/** The sentence a person reads for a service action that did not work. */
export function serviceActionFailureText(kind: ServiceActionFailure): string {
  return tr(`ui.services.actionFailure.${kind}`);
}
