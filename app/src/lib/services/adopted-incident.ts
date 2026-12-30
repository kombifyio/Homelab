/**
 * The words for the problem case of one adopted Home Assistant installation.
 * The server decides state, causes and next step; nothing is concluded here,
 * and an unknown code never reads as good news.
 */
import type {
  AdoptedIncident,
  AdoptedIncidentCause,
  AdoptedIncidentEpisode,
} from "#lib/api/services.js";
import { formatDateTime, tr } from "#lib/i18n.svelte.js";

/** Nothing on record and nothing wrong now needs no card. */
export function incidentShown(incident?: AdoptedIncident): boolean {
  return Boolean(
    incident && (incident.state !== "none" || incident.causes.length > 0),
  );
}

export function incidentStateText(incident: AdoptedIncident): string {
  const time = incident.opened_at ? formatDateTime(incident.opened_at) : "";
  switch (incident.state) {
    case "none":
      return tr("ui.adoptedIncident.state.none");
    case "earlier_open":
      return tr("ui.adoptedIncident.state.earlierOpen");
    case "unavailable":
      return tr("ui.adoptedIncident.state.unavailable");
    case "resolved":
      return tr("ui.adoptedIncident.state.resolved", {
        time: incident.resolved_at ? formatDateTime(incident.resolved_at) : "",
      });
    case "awaiting_readback":
      return tr("ui.adoptedIncident.state.awaitingReadback");
    case "awaiting_functional_check":
      return incident.functional_check_status === "failed"
        ? tr("ui.adoptedIncident.state.checkFailed")
        : tr("ui.adoptedIncident.state.awaitingCheck");
    case "open":
      return tr("ui.adoptedIncident.state.open", { time });
    default:
      return tr("ui.adoptedIncident.state.unconfirmed");
  }
}

export function incidentCauseText(cause: AdoptedIncidentCause): string {
  switch (cause.class) {
    case "permission_missing":
      return tr("ui.adoptedIncident.cause.permission");
    case "unclear_reply":
      return tr("ui.adoptedIncident.cause.unclearReply");
    case "host_failure":
      return [
        "server_connection_offline",
        "server_connection_disconnected",
      ].includes(cause.reason_code)
        ? tr("ui.adoptedIncident.cause.serverOffline")
        : tr("ui.adoptedIncident.cause.serverSilent");
    default:
      return cause.reason_code === "functional_check_failed"
        ? tr("ui.adoptedIncident.cause.checkFailed")
        : tr("ui.adoptedIncident.cause.service");
  }
}

export function incidentStepText(
  incident: AdoptedIncident,
): string | undefined {
  switch (incident.next_step) {
    case "restart":
      return tr("ui.adoptedIncident.step.restart");
    case "review_consent":
      return tr("ui.adoptedIncident.step.reviewConsent");
    case "reconnect_server":
      return tr("ui.adoptedIncident.step.reconnectServer");
    case "name_expected_effect":
      return tr("ui.adoptedIncident.step.nameEffect");
    case "check_again":
      // Without a restart only the named effect is missing.
      return incident.state === "open"
        ? tr("ui.adoptedIncident.step.checkFirst")
        : tr("ui.adoptedIncident.step.checkAgain");
    case "trigger_expected_effect":
      return tr("ui.adoptedIncident.step.triggerThenCheck");
    case "repair_prepared":
      return tr("ui.adoptedIncident.step.repairPrepared");
    case "await_escalation":
      return incident.escalation === "sent"
        ? tr("ui.adoptedIncident.step.escalationSent")
        : tr("ui.adoptedIncident.step.escalationPending");
    default:
      return undefined;
  }
}

const EPISODE_CAUSES: Record<string, () => string> = {
  service_failure: () => tr("ui.adoptedIncident.history.service"),
  host_failure: () => tr("ui.adoptedIncident.history.server"),
  permission_missing: () => tr("ui.adoptedIncident.history.permission"),
  unclear_reply: () => tr("ui.adoptedIncident.history.unclearReply"),
};

export function incidentEpisodeText(episode: AdoptedIncidentEpisode): string {
  return [
    EPISODE_CAUSES[episode.cause_class ?? ""]?.() ?? tr("ui.common.unknown"),
    ...(episode.restart_attempted
      ? [tr("ui.adoptedIncident.history.restarted")]
      : []),
    episode.functional_check_status === "passed" && episode.resolved_at
      ? tr("ui.adoptedIncident.history.resolved")
      : tr("ui.adoptedIncident.history.unconfirmed"),
  ].join(" · ");
}
