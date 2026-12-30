// Changes: recovery, actions, updates, database move, restart and rollouts.
import { STACK, cookieValues } from "../move-look.js";
import {
  DATABASE_SERVICE,
  databaseCookie,
  databaseJobs,
  lookDatabaseMove,
} from "./database.js";
import {
  BUSY_JOB,
  CONFIGURE,
  PLAN_CHANGED_CARD,
  busyJob,
  configureWhileBusy,
  planChangedCard,
  readBackupStatus,
  retryRollout,
  startMove,
  unfinishedLook,
  unfinishedRefusal,
  useCaseConfigurationView,
} from "./flows.js";
import { recoveryPost } from "./identity.js";
import { RESTART_CARD, RESTART_SERVICE } from "./restart.js";
import { HOME, HOUR, RESTART_COOKIE, ago, readBody } from "./shared.js";
import { APP_UPDATES, RELEASE_JOBS } from "./updates.js";
import { PASS, type LookContext } from "./context.js";

export function actionRoutes(context: LookContext) {
  const { req, next, path, send, moved, failures, updateState } = context;
  const recovery = new RegExp(
    `^/api/v1/stacks/${STACK}/identity/recovery/(setup|acknowledge|set)$`,
  ).exec(path)?.[1];
  if (req.method === "POST" && recovery) {
    return void recoveryPost(recovery, req, send);
  }
  const stayedBusy = failures.has("server-stayed-busy");
  if (stayedBusy || failures.has("server-busy")) {
    if (path === `/api/v1/stacks/${STACK}/use-cases/configuration`)
      return send(200, { data: useCaseConfigurationView() });
    if (req.method === "POST" && CONFIGURE.test(path))
      return void configureWhileBusy(req, send);
    if (path === `/api/v1/jobs/${BUSY_JOB}`)
      return send(200, { data: busyJob(stayedBusy) });
  }
  const restarted = /^\/api\/v1\/registry\/services\/([^/]+)\/actions$/.exec(
    path,
  )?.[1];
  if (req.method === "POST" && restarted && failures.has("plan-changed")) {
    return send(202, {
      data: {
        job_id: PLAN_CHANGED_CARD,
        action_card_id: PLAN_CHANGED_CARD,
        service_id: restarted,
        action: "restart",
        status: "queued",
      },
    });
  }
  if (
    req.method === "GET" &&
    path === `/v1/ril/action-cards/${PLAN_CHANGED_CARD}`
  ) {
    return send(200, { data: planChangedCard() });
  }
  if (
    req.method === "POST" &&
    /^\/api\/v1\/registry\/services\/look-svc-homeassistant(-db)?\/actions$/.test(
      path,
    )
  ) {
    return send(500, {
      error: {
        code: "INTERNAL_ERROR",
        message: "Governed action unavailable",
        details: { reason_code: "governed_action_unavailable" },
      },
    });
  }

  const appUpdate = APP_UPDATES[updateState];
  if (
    updateState in RELEASE_JOBS &&
    path === "/api/v1/jobs/look-started-update"
  ) {
    return send(200, {
      data: {
        id: "look-started-update",
        type: "stackkit_lifecycle",
        state: "failed",
        progress: 100,
        reason_code: RELEASE_JOBS[updateState],
      },
    });
  }
  if (appUpdate && req.method === "GET" && path === "/api/v1/jobs") {
    return send(200, {
      data: {
        items: [
          {
            id: "look-app-update",
            type: "stackkit_lifecycle",
            state: "failed",
            progress: 100,
            step: "stackkit_result",
            stack_id: STACK,
            kit_deployment_id: STACK,
            created_at: ago(HOUR),
            updated_at: ago(HOUR),
            error: `StackKits application_update failed with exit code 1 (${appUpdate.reason_code})`,
            result: {
              service_action_receipt: {
                service_id: "look-svc-vaultwarden",
                action: "application_update",
                version: "1.38.0",
                digest: `sha256:${"c".repeat(64)}`,
              },
              application_update_outcome: {
                ...appUpdate,
                prior: { version: "1.37.5" },
                target: { version: "1.38.0" },
              },
            },
          },
        ],
        total_items: 1,
      },
    });
  }
  const database = lookDatabaseMove(req);
  if (
    req.method === "POST" &&
    path === `/api/v1/registry/services/${DATABASE_SERVICE}/actions`
  ) {
    return void readBody(req).then((body) => {
      const step = (body as { action?: string } | null)?.action ?? "";
      send(
        202,
        {
          data: {
            job_id: `look-database-${step}`,
            service_id: DATABASE_SERVICE,
            action: step,
            status: "queued",
          },
        },
        {
          "Set-Cookie": databaseCookie({
            ...database,
            step,
            at: Date.now(),
          }),
        },
      );
    });
  }
  if (req.method === "GET" && path.startsWith("/api/v1/jobs")) {
    const jobs = databaseJobs(database);
    const job = jobs.find((item) => path === `/api/v1/jobs/${item.id}`);
    if (job) return send(200, { data: job });
    const asked = new URL(req.url ?? "/", "http://look.invalid");
    if (asked.searchParams.get("service_id") === DATABASE_SERVICE)
      return send(200, {
        data: { items: jobs, total_items: jobs.length },
      });
  }
  const [restartAsked = ""] = cookieValues(req, RESTART_COOKIE);
  if (
    restartAsked &&
    req.method === "POST" &&
    path === `/api/v1/registry/services/${RESTART_SERVICE}/actions`
  ) {
    return send(
      202,
      {
        data: {
          job_id: RESTART_CARD,
          action_card_id: RESTART_CARD,
          service_id: RESTART_SERVICE,
          action: "restart",
          status: "running",
        },
      },
      {
        "Set-Cookie": `${RESTART_COOKIE}=${restartAsked.split(".")[0]}.${Date.now()}; Path=/; SameSite=Lax`,
      },
    );
  }
  if (
    req.method === "POST" &&
    path === `/api/v1/stacks/${STACK}/stackkit/operations`
  ) {
    return void readBackupStatus(req, send);
  }
  if (
    req.method === "POST" &&
    path === `/api/v1/stacks/${STACK}/retry-rollout`
  ) {
    return void retryRollout(req, send);
  }
  if (
    req.method === "POST" &&
    path === `/api/v1/stacks/${STACK}/saved-setup/confirm`
  ) {
    return send(409, {
      error: {
        code: "CONFLICT",
        message: "The saved setup changed since you looked at it",
        details: { reason_code: "saved_setup_changed" },
      },
    });
  }
  if (
    req.method === "POST" &&
    unfinishedLook(req) &&
    (path === `/api/v1/stacks/${STACK}/use-cases/remove` ||
      path === "/api/v1/wizard/runs" ||
      new RegExp(`^/api/v1/stacks/${STACK}/use-cases/[^/]+/configure$`).test(
        path,
      ))
  ) {
    return unfinishedRefusal(send);
  }
  if (req.method === "POST") {
    if (path === `/api/v1/servers/${HOME}/home-address`) {
      return send(200, {
        data: {
          server_id: HOME,
          support: "available",
          state: "none",
        },
      });
    }
    return path === `/api/v1/stacks/${STACK}/relocations`
      ? void startMove(req, moved, send)
      : next();
  }
  return PASS;
}
