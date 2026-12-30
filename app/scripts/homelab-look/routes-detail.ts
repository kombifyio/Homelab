// The reads of one server, application, update, job or device.
import { STACK } from "../move-look.js";
import { lookDatabaseMove } from "./database.js";
import { edgeDevices } from "./devices.js";
import { backupStatusJob, withoutPlan } from "./flows.js";
import { withIncident } from "./incident.js";
import { operations } from "./operations.js";
import {
  RESTART_CARD,
  lookRestart,
  restartCard,
  restartedApplication,
} from "./restart.js";
import { canonicalServer, operationServer } from "./servers.js";
import { serviceApplications } from "./services.js";
import { refusedSettings } from "./settings.js";
import { CLOUD, DAY, HOME, HOUR, MINUTE, ago } from "./shared.js";
import { RELEASE_JOBS, RELEASE_UPDATES } from "./updates.js";
import { type LookContext } from "./context.js";

const EDGE_SETTINGS =
  /^\/v1\/connect\/edge-devices\/(dev_[a-z0-9]+)\/settings$/;
const JOB = /^\/api\/v1\/jobs\/relocation-([a-z]+)$/;

export function detailRoutes(context: LookContext) {
  const {
    req,
    next,
    path,
    send,
    moved,
    repairFailed,
    failures,
    settingsRefused,
    updateState,
  } = context;
  const database = lookDatabaseMove(req);

  const access = /^\/api\/v1\/servers\/(look-[a-z]+)\/access$/.exec(path)?.[1];
  if (access === HOME || access === CLOUD) {
    return send(200, {
      data: {
        server_id: access,
        manual_command_available: false,
        connect_ready: true,
        host_terminal: {
          available: false,
          reason: "managed_servers_only",
        },
        application_terminal:
          access === HOME
            ? { available: true, reason: "" }
            : { available: false, reason: "turned_off" },
      },
    });
  }
  if (/^\/api\/v1\/services\/[^/]+\/automatic-update-holds$/.test(path)) {
    return send(200, {
      data:
        updateState === "app-not-started"
          ? [
              {
                claim_id: "look-claim",
                version: "1.38.0",
                digest: `sha256:${"c".repeat(64)}`,
                status: "not_started",
              },
            ]
          : [],
    });
  }
  const restart = lookRestart(req);
  if (restart && path === `/v1/ril/action-cards/${RESTART_CARD}`) {
    return send(200, { data: restartCard(restart) });
  }
  const applicationId = /^\/api\/v1\/service-applications\/([^/]+)$/.exec(
    path,
  )?.[1];
  if (applicationId) {
    const found = serviceApplications(moved, repairFailed, database).find(
      (item) => item.application_id === decodeURIComponent(applicationId),
    );
    return found
      ? send(200, {
          data:
            restart && found.application_key === "vaultwarden"
              ? restartedApplication(found, restart)
              : withIncident(found, failures),
        })
      : send(404, {
          error: {
            code: "not_found",
            message: "Application not found",
          },
        });
  }
  // The home server is behind the newest release while updates are held;
  // the Cloud server runs one this Homelab cannot place.
  const updates =
    /^\/api\/v1\/workers\/(look-[a-z]+)-guard\/stackkits-update$/.exec(
      path,
    )?.[1];
  if (updates === HOME || updates === CLOUD) {
    return send(200, {
      data: {
        worker_id: `${updates}-guard`,
        stack_id: STACK,
        behavior: "ask",
        installed: updates === HOME ? "v0.69.10" : "v0.70.0",
        ...(updates === HOME ? { newest: "v0.69.17" } : {}),
        ...(updates === HOME && withoutPlan(req)
          ? {
              installed: "v0.70.6",
              newest: "v0.70.7",
              available: "v0.70.7",
              proposal: {
                installed: "v0.70.6",
                available: "v0.70.7",
                changelog_url: "",
                highlights: [],
                other_changes: [],
                other_changes_total: 0,
              },
            }
          : {}),
        ...(updates === HOME &&
        (updateState === "offered" ||
          updateState in RELEASE_UPDATES ||
          updateState in RELEASE_JOBS)
          ? {
              available: "v0.69.17",
              changelog_url: "https://stackkit.cc/changelog",
              proposal: {
                installed: "v0.69.10",
                available: "v0.69.17",
                changelog_url: "https://stackkit.cc/changelog",
                highlights: [],
                other_changes: [],
                other_changes_total: 0,
              },
            }
          : {}),
        ...(updates === HOME && updateState in RELEASE_JOBS
          ? {
              started: {
                version: "v0.69.17",
                trigger: "automatic",
                job_id: "look-started-update",
                started_at: ago(HOUR),
              },
            }
          : {}),
        ...(updates === HOME && updateState in RELEASE_UPDATES
          ? {
              last_upgrade: {
                version: "v0.69.17",
                outcome: "failed",
                job_id: "look-release-update",
                recorded_at: ago(HOUR),
                home: RELEASE_UPDATES[updateState],
              },
            }
          : {}),
      },
    });
  }
  const server = /^\/api\/v1\/servers\/(look-[a-z]+)$/.exec(path)?.[1];
  if (server === HOME || server === CLOUD) {
    const canonical = canonicalServer(server);
    if (settingsRefused && server === CLOUD) {
      canonical.stack_actions = ["advanced_change_set", "backup_run"];
    }
    if (
      settingsRefused &&
      !failures.has("settings-unverified") &&
      server === CLOUD
    ) {
      canonical.recovery = {
        backup: {
          state: "stale",
          reason_code: "privileged_route_owner_decision_required",
          last_snapshot_at: ago(30 * DAY),
          policy_max_age: "PT36H",
        },
        restore_drill: { state: "unknown", policy_max_age: "P35D" },
      };
    }
    return send(200, { data: canonical });
  }
  const detailed = new RegExp(
    `^/api/v1/stacks/${STACK}/servers/(look-[a-z]+)$`,
  ).exec(path)?.[1];
  if (detailed === HOME || detailed === CLOUD) {
    const { stack: operationsStack, services, monitoring } = operations(moved);
    // A stack Homelab holds no applied StackSpec of is not running.
    const stack = failures.has("settings-not-applied")
      ? { ...operationsStack, status: "error", state: "error" }
      : operationsStack;
    const server = operationServer(detailed);
    const refused = detailed === CLOUD ? refusedSettings(failures) : {};
    if (settingsRefused && detailed === CLOUD) server.lease_id = "look-lease";
    return send(200, {
      data: {
        ...refused,
        stack,
        server,
        services: services.filter((item) => item.target_server_id === detailed),
        checks: [],
        logs: [],
        health: server.health,
        monitoring,
      },
    });
  }
  const backup = /^\/api\/v1\/jobs\/backup-(look-[a-z]+)$/.exec(path)?.[1];
  if (backup === HOME || backup === CLOUD) {
    return send(200, { data: backupStatusJob(backup) });
  }
  if (path === "/api/v1/jobs/look-retry-running") {
    return send(200, {
      data: {
        id: "look-retry-running",
        type: "deploy",
        state: "running",
        progress: 40,
        step: "stackkit_rollout",
        stack_id: STACK,
        kit_deployment_id: STACK,
        created_at: ago(MINUTE),
        updated_at: ago(MINUTE),
        result: { stack_id: STACK },
      },
    });
  }
  if (path === "/api/v1/jobs/look-awaiting-home-address") {
    return send(200, {
      data: {
        id: "look-awaiting-home-address",
        type: "provision",
        state: "waiting",
        progress: 86,
        step: "prepare_rollout",
        message: "Waiting for kombify.me address confirmation...",
        wait_reason: "waiting_home_address",
        stack_id: STACK,
        kit_deployment_id: STACK,
        created_at: ago(MINUTE),
        updated_at: ago(MINUTE),
        result: {
          stack_id: STACK,
          runtime_phase: "awaiting_home_address",
          runtime_server_id: HOME,
          home_address_email: "hanna@example.com",
          home_address_state: "waiting",
        },
      },
    });
  }
  if (path === `/api/v1/servers/${HOME}/home-address`) {
    return send(200, {
      data: {
        server_id: HOME,
        support: "available",
        state: "waiting",
        email: "hanna@example.com",
        key_label: "78867171c7a8",
      },
    });
  }
  const ref = JOB.exec(path)?.[1];
  if (ref && moved.has(ref)) {
    return send(200, {
      data: {
        id: `relocation-${ref}`,
        type: "workload_relocation",
        state: "running",
        progress: 40,
        step: "transferring",
        stack_id: STACK,
        created_at: ago(MINUTE),
        updated_at: ago(MINUTE),
      },
    });
  }
  const edge = EDGE_SETTINGS.exec(path)?.[1];
  const device = edgeDevices().edge_devices.find(
    (item) => item.device_id === edge,
  );
  if (device) {
    return send(200, device.settings, {
      ETag: `"v${device.settings.revision}"`,
    });
  }
  return next();
}
