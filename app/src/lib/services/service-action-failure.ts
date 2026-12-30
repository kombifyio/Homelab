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
  | "unresolved"
  | "checking"
  | "notApplied"
  | "restartStopped"
  | "unverified"
  | "offline"
  | "locked"
  | "maintenance"
  | "changed"
  | "planChanged"
  | "gettingReady"
  | "unavailable"
  | "managedBackup"
  | "homeTooOld"
  | "channelUnsupported"
  | "denied"
  | "unreachable"
  | "ours"
  | "failed";

const BY_REASON: Record<string, ServiceActionFailure> = {
  service_action_active: "running",
  execution_in_progress: "running",
  service_action_unresolved: "unresolved",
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
  command_channel_unsupported: "channelUnsupported",
  service_update_unavailable: "unavailable",
  service_backup_unavailable: "unavailable",
  adoption_consent_missing: "unavailable",
  adoption_consent_superseded: "changed",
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
  action?: { primitive?: { id?: string } };
  guard_outcome?: { state: string; reason?: string };
}): ServiceActionFailure {
  switch (card.guard_outcome?.state) {
    case "not_applied":
      return card.guard_outcome.reason === "service_observed_stopped" &&
        card.action?.primitive?.id?.startsWith("restart-")
        ? "restartStopped"
        : "notApplied";
    case "unverified":
      return "unverified";
    case "failed":
      return "failed";
  }
  if (!card.evidence) return "ours";
  if (card.evidence.summary_codes?.includes("stackkit-restart-plan-changed")) {
    return "planChanged";
  }
  if (
    card.evidence.summary_codes?.includes(
      "stackkit-adoption-consent-superseded",
    )
  ) {
    return "changed";
  }
  if (
    card.evidence.summary_codes?.includes("stackkit-adoption-consent-missing")
  ) {
    return "unavailable";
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

/** This installation cannot send governed actions to the server. */
export function commandChannelUnsupported(service: {
  action_guard?: { reason_code?: string };
}): boolean {
  return service.action_guard?.reason_code === "command_channel_unsupported";
}

/** The sentence a person reads for a service action that did not work. */
export function serviceActionFailureText(kind: ServiceActionFailure): string {
  return tr(`ui.services.actionFailure.${kind}`);
}
