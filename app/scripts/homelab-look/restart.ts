// The restart of Vaultwarden.
import type { IncomingMessage } from "node:http";
import type { ServiceApplication } from "../../src/lib/api/services.js";
import { cookieValues } from "../move-look.js";
import { RESTART_COOKIE } from "./shared.js";

export const RESTART_SERVICE = "look-svc-vaultwarden";
export const RESTART_CARD = "look-restart";
const RESTART_RUNS_MS = 4_000;
const RESTART_SETTLES_MS = 14_000;
/** A server that lost the answer first waits for the change to end, then looks. */
const LOST_SETTLES_MS = 40_000;

/** The restart of one browser: how it ends and when it was asked for. */
export function lookRestart(req: IncomingMessage) {
  const [mode = "", at = "0"] = (
    [...cookieValues(req, RESTART_COOKIE)][0] ?? ""
  ).split(".");
  return Number(at) > 0 ? { mode, at: Number(at) } : undefined;
}

/** Restarts whose answer got lost: the server finds out later what came of it. */
const LOST: Record<string, object> = {
  lost: {
    state: "applied",
    reason: "service_observed_started_again",
    settled_by: "server",
  },
  "lost-undone": {
    state: "not_applied",
    reason: "service_observed_not_restarted",
    settled_by: "server",
  },
};

const lostCard = ({ mode, at }: { mode: string; at: number }) => {
  const settled = Date.now() - at >= LOST_SETTLES_MS;
  return {
    id: RESTART_CARD,
    status: "failed",
    created_at: new Date(at).toISOString(),
    updated_at: new Date(at + RESTART_RUNS_MS).toISOString(),
    evidence: { status: "failed", summary_codes: ["service-restart-failed"] },
    guard_outcome: settled ? LOST[mode] : { state: "open" },
  };
};

export const restartCard = (restart: { mode: string; at: number }) =>
  restart.mode in LOST && Date.now() - restart.at >= RESTART_RUNS_MS
    ? lostCard(restart)
    : answeredCard(restart);

const answeredCard = ({ mode, at }: { mode: string; at: number }) => ({
  id: RESTART_CARD,
  status: Date.now() - at < RESTART_RUNS_MS ? "executing" : "completed",
  created_at: new Date(at).toISOString(),
  updated_at: new Date(at + RESTART_RUNS_MS).toISOString(),
  ...(mode !== "silent" && Date.now() - at >= RESTART_RUNS_MS
    ? { server_reported: true }
    : {}),
});

/**
 * Vaultwarden as the server reports it around a restart: its address and its
 * container are two components, and the router serves the address only once the
 * container is healthy.
 */
export function restartedApplication(
  application: ServiceApplication,
  restart: { mode: string; at: number },
): ServiceApplication {
  const silent = restart.mode === "silent";
  const elapsed = Date.now() - restart.at;
  const state =
    silent || restart.mode in LOST || elapsed < RESTART_RUNS_MS
      ? "healthy"
      : elapsed < RESTART_SETTLES_MS || restart.mode === "starting"
        ? "starting"
        : restart.mode === "broken"
          ? "unhealthy"
          : "healthy";
  const address = application.components[0]!;
  const health = {
    state,
    observed_at: new Date(silent ? restart.at : Date.now()).toISOString(),
  };
  const internal = address.internal_address ?? "";
  return {
    ...application,
    status: state === "unhealthy" ? "degraded" : state,
    access:
      state === "unhealthy"
        ? {
            kind: "internal",
            address: internal,
            reason: "internal_address_only",
          }
        : application.access,
    components: [
      { ...address, health, inventory_revision: 2 },
      {
        ...address,
        id: `${RESTART_SERVICE}-container`,
        service_key: "vaultwarden-container",
        health,
        access: {},
        allowed_actions: [],
        inventory_revision: 2,
      },
    ],
    observed_at: health.observed_at,
  };
}
