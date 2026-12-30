// A managed homelab whose server is gone.
import type { HomeRestore } from "../../src/lib/api/homeRestore.js";
import type { CanonicalServer } from "../../src/lib/api/registry.js";
import type {
  KitDeployment,
  StackOperationsPayload,
} from "../../src/lib/api/stacks.js";
import { STACK } from "../move-look.js";
import { operations } from "./operations.js";
import { canonicalServer, kitDeployment, operationServer } from "./servers.js";
import { CLOUD, HOUR, MINUTE, ago } from "./shared.js";

// ---------------------------------------------------------------------------
// A managed homelab whose server is gone. The state is `offer` (the server is
// silent), `offer_gone` (the provider removed it), a refusal code, a phase of
// the restore, or a phase with `-stopped` or `-plan` (the plan has no room),
// `starting_server-stopped` (its set-up failed for good and it can be started),
// `-off` and `-silent` (the same, but it cannot be started now),
// or a refusal code with `-gone` (the provider removed the server).
// ---------------------------------------------------------------------------

const SET_UP_FAILED = "The set-up of the new server failed.";

export const HOME_STATES =
  /^[a-z_]+(-stopped|-plan|-limit|-gone|-off|-silent)?$/;

export function homeRestore(asked: string): HomeRestore {
  const stopped = asked.endsWith("-stopped");
  const noRoom = asked.endsWith("-plan");
  const state = asked.replace(/-(stopped|plan|limit|gone|off|silent)$/, "");
  const phases = [
    "closing_old_server",
    "removing_old_server",
    "server_needed",
    "starting_server",
    "ready_to_restore",
    "restoring",
    "restored",
  ] as const;
  const phase =
    phases.find(
      (item) => item === (state === "data_back" ? "restoring" : state),
    ) ?? "none";
  const copyAt = "2026-12-22T02:14:00Z";
  const lease = "look-lease";
  const result = {
    copy_at: copyAt,
    missing: [],
    people_suspended: 2,
    deliver_again: 1,
  };
  const again: HomeRestore["next"] = {
    action: "continue",
    method: "POST",
    path: `/api/v1/stacks/${STACK}/home-restore`,
    body: { confirmed: true, copy_at: copyAt },
  };
  const setUp: HomeRestore["next"] = {
    action: "restore",
    method: "POST",
    path: `/api/v1/stacks/${STACK}/deploy`,
    body: {},
  };
  const startServer: HomeRestore["next"] = {
    action: "start_server",
    method: "POST",
    path: `/api/v1/monthly-runtimes/${lease}/start`,
    body: {},
  };
  const next: Partial<Record<typeof phase, HomeRestore["next"]>> = {
    closing_old_server: again,
    ...(stopped || noRoom
      ? {
          removing_old_server: again,
          server_needed: again,
          starting_server: again,
        }
      : {}),
    ...(stopped
      ? {
          starting_server: startServer,
          ready_to_restore: setUp,
        }
      : {}),
  };
  const offered = ["offer", "offer_gone"].includes(state);
  const refused = phase === "none" && !offered;
  const answers = phase === "restored" || state === "old_server_answers";
  const gone =
    phase === "none"
      ? state === "offer_gone" || asked.endsWith("-gone")
      : !answers;
  return {
    available: offered,
    reason_code: refused
      ? state
      : noRoom
        ? "plan_too_small"
        : asked.endsWith("-limit")
          ? "server_limit"
          : asked.endsWith("-off")
            ? "server_switched_off"
            : asked.endsWith("-silent") || asked === "starting_server-stopped"
              ? "server_recently_seen"
              : undefined,
    phase,
    copy: state === "no_copy" ? undefined : { at: copyAt },
    server: {
      server_id: CLOUD,
      lease_id: lease,
      answers,
      gone,
      switched_off: state === "server_switched_off",
      last_seen_at: ago(
        phase === "restored"
          ? MINUTE
          : state === "server_recently_seen"
            ? 25 * MINUTE
            : 3 * HOUR,
      ),
    },
    restart:
      gone || answers || state === "server_starting" ? undefined : startServer,
    comes_back: ["app_data", "settings", "accounts_and_passkeys", "addresses"],
    does_not_come_back: [
      "changes_since_copy",
      "device_connections",
      "member_access",
      "recovery_code",
      "own_changes_on_server",
    ],
    photos: [{ app: "immich", comes_back: false, reason: "not_in_plan" }],
    restore:
      phase === "none"
        ? undefined
        : {
            id: "look-restore",
            started_at: ago(4 * MINUTE),
            attempts: 1,
            last_error: stopped
              ? phase === "server_needed"
                ? "No provider can deliver this server right now."
                : ["starting_server", "ready_to_restore"].includes(phase)
                  ? SET_UP_FAILED
                  : "The old server did not confirm in time."
              : /-(off|silent)$/.test(asked)
                ? SET_UP_FAILED
                : undefined,
            restored_at: phase === "restored" ? ago(5 * MINUTE) : undefined,
            result:
              state === "data_back" || phase === "restored"
                ? result
                : undefined,
          },
    next: next[phase],
  };
}

export const managedDeployment = (): KitDeployment => ({
  ...kitDeployment(),
  server_provisioning_mode: "kombify-cloud",
  server_mode: "monthly-runtime",
});

/** The one managed server: silent, removed once the restore began, or new. */
export function lostServer(state: string): CanonicalServer[] {
  const restore = homeRestore(state);
  if (restore.server?.answers) return [canonicalServer(CLOUD)];
  if (restore.phase !== "none") return [];
  const seen = restore.server!.last_seen_at!;
  return [
    {
      ...canonicalServer(CLOUD),
      connection: {
        state: "disconnected",
        changed_at: seen,
        last_heartbeat_at: seen,
      },
      health: { state: "unknown", observed_at: seen },
    },
  ];
}

export function lostOperations(
  moved: Set<string>,
  state: string,
): StackOperationsPayload {
  const payload = operations(moved);
  const answers = homeRestore(state).server?.answers === true;
  const servers = lostServer(state).map(() => ({
    ...operationServer(CLOUD),
    ...(answers
      ? {}
      : {
          status: "offline",
          last_seen: ago(3 * HOUR),
          health: {
            ...operationServer(CLOUD).health,
            state: "offline",
            cpu_percent: { status: "unavailable" },
            memory_percent: { status: "unavailable" },
            disk_percent: { status: "unavailable" },
            updated_at: ago(3 * HOUR),
          },
        }),
  }));
  const services = payload.services.filter(
    (item) => servers.length > 0 && item.target_server_id === CLOUD,
  );
  return {
    ...payload,
    stack: { ...managedDeployment(), status: "running", state: "running" },
    readiness: {
      ...payload.readiness,
      required_servers: 1,
      approved_servers: servers.length,
      connected_servers: answers ? 1 : 0,
      assigned_servers: servers.length,
    },
    kpis: {
      ...payload.kpis,
      registered_servers: servers.length,
      healthy_servers: answers ? 1 : 0,
      running_services: answers ? services.length : 0,
    },
    servers,
    services,
  };
}
