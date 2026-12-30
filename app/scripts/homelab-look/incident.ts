// The problem case of the Home Assistant that was taken over.
import type {
  AdoptedIncident,
  ServiceApplication,
} from "../../src/lib/api/services.js";
import { HOUR, MINUTE, ago } from "./shared.js";

const faulty = {
  class: "service_failure",
  reason_code: "service_unhealthy",
};
const base = {
  episode_id: "ep-1",
  opened_at: ago(20 * MINUTE),
  recurrence_count: 0,
};

const INCIDENTS: Record<string, AdoptedIncident> = {
  "incident-permission": {
    ...base,
    state: "open",
    causes: [
      faulty,
      { class: "permission_missing", reason_code: "adoption_consent_missing" },
    ],
    next_step: "review_consent",
  },
  "incident-restart": {
    ...base,
    state: "open",
    causes: [faulty],
    next_step: "restart",
  },
  "incident-recovered": {
    ...base,
    state: "open",
    causes: [],
    next_step: "check_again",
  },
  "incident-started": {
    ...base,
    state: "open",
    causes: [],
    next_step: "trigger_expected_effect",
    check_reason_code: "home_assistant_effect_start_recorded",
  },
  "incident-unnamed": {
    ...base,
    state: "open",
    causes: [],
    next_step: "name_expected_effect",
  },
  "incident-server": {
    ...base,
    state: "open",
    causes: [
      { class: "host_failure", reason_code: "server_connection_offline" },
    ],
    next_step: "reconnect_server",
  },
  "incident-unclear": {
    ...base,
    state: "awaiting_readback",
    causes: [
      { class: "unclear_reply", reason_code: "outcome_unknown" },
      faulty,
    ],
    next_step: "check_again",
  },
  "incident-again": {
    ...base,
    state: "open",
    episode_id: "ep-2",
    causes: [faulty],
    next_step: "await_escalation",
    escalation: "sent",
    recurrence_count: 1,
    history: [
      {
        episode_id: "ep-1",
        opened_at: ago(30 * HOUR),
        resolved_at: ago(29 * HOUR),
        cause_class: "service_failure",
        restart_attempted: true,
        functional_check_status: "passed",
      },
    ],
  },
  "incident-earlier": {
    ...base,
    state: "earlier_open",
    earlier_installation: true,
    causes: [{ class: "unclear_reply", reason_code: "outcome_unknown" }],
    next_step: "check_again",
  },
  "incident-resolved": {
    ...base,
    state: "resolved",
    resolved_at: ago(5 * MINUTE),
    functional_check_status: "passed",
    causes: [],
  },
  "incident-unreadable": {
    state: "unavailable",
    causes: [],
    recurrence_count: 0,
  },
};

export const INCIDENT_STATES = Object.keys(INCIDENTS);

export function withIncident(
  application: ServiceApplication,
  failures: Set<string>,
): ServiceApplication {
  const state = INCIDENT_STATES.find((item) => failures.has(item));
  if (!state || application.application_key !== "homeassistant")
    return application;
  return {
    ...application,
    components: application.components.map((component) => ({
      ...component,
      health: { ...component.health, repair_refusal: undefined },
      adopted_incident: INCIDENTS[state],
    })),
  };
}
