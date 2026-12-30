// The move of Mealie's database.
import type { IncomingMessage } from "node:http";
import type { CanonicalService } from "../../src/lib/api/services.js";
import { STACK, cookieValues } from "../move-look.js";
import { managedService } from "./managed-service.js";
import { DATABASE_COOKIE, HOUR } from "./shared.js";

export const DATABASE_SERVICE = "look-svc-mealie-postgres";
const DATABASE_MOVE_MS = 8_000;
const DATABASE_OPERATION = "release.mealie.20261223T090000Z";
export const DATABASE_STATES = ["start", "failed", "running", "open", "stuck"];

/** The database move of one browser: how it ends, its last step and when. */
export interface LookDatabaseMove {
  mode: string;
  step: string;
  at: number;
}

export const databaseCookie = (move: LookDatabaseMove) =>
  `${DATABASE_COOKIE}=${move.mode}.${move.step}.${move.at}; Path=/; SameSite=Lax`;

export function lookDatabaseMove(req: IncomingMessage): LookDatabaseMove {
  const [mode = "start", step = "", at = "0"] = (
    [...cookieValues(req, DATABASE_COOKIE)][0] ?? ""
  ).split(".");
  return { mode: mode || "start", step, at: Number(at) };
}

/** A move that was started before the page opened, or none yet. */
export function openedDatabaseMove(mode: string): LookDatabaseMove {
  const earlier = mode === "open" || mode === "stuck";
  return {
    mode,
    step: earlier || mode === "running" ? "update" : "",
    at: earlier ? Date.now() - HOUR : Date.now(),
  };
}

const databaseStepEnded = ({ mode, step, at }: LookDatabaseMove) =>
  step !== "" &&
  !(mode === "running" && step === "update") &&
  Date.now() - at >= DATABASE_MOVE_MS;

/** The recorded jobs of that move, newest first. */
export function databaseJobs(move: LookDatabaseMove) {
  if (!move.step) return [];
  const job = (step: string, at: number, ended: boolean) => {
    const failed = step === "update" && ["failed", "stuck"].includes(move.mode);
    const outcome = {
      operation_id: DATABASE_OPERATION,
      component_ref: "mealie-postgres",
      database_product: "postgresql",
      prior: { version: "17.6" },
      target: { version: "18.7" },
      ...(step === "accept_update"
        ? { result: "finalized", operation_state: "finalized" }
        : step === "rollback_update"
          ? { result: "rolled_back", operation_state: "finalized" }
          : move.mode === "failed"
            ? {
                result: "rolled_back",
                reason_code: "database_verify_mismatch",
                operation_state: "finalized",
              }
            : move.mode === "stuck"
              ? {
                  result: "rollback_failed",
                  operation_state: "rolling_back",
                  next_actions: ["rollback_update"],
                }
              : {
                  result: "updated",
                  operation_state: "checkpointed",
                  next_actions: ["accept_update", "rollback_update"],
                  database_verification: {
                    databases: 1,
                    tables: 61,
                    rows: 48213,
                    summary:
                      "1 databases, 61 tables and 48213 rows are equal to the export",
                  },
                }),
    };
    return {
      id: `look-database-${step}`,
      type: "stackkit_lifecycle",
      state: ended ? (failed ? "failed" : "completed") : "running",
      progress: ended ? 100 : 40,
      stack_id: STACK,
      kit_deployment_id: STACK,
      created_at: new Date(at).toISOString(),
      updated_at: new Date(at + DATABASE_MOVE_MS).toISOString(),
      result: {
        service_action_receipt: {
          service_id: DATABASE_SERVICE,
          action: "application_update",
          ...(step === "update"
            ? { version: "18.7", digest: `sha256:${"d".repeat(64)}` }
            : {
                release_step:
                  step === "accept_update" ? "finalize" : "rollback",
                release_operation_id: DATABASE_OPERATION,
              }),
        },
        ...(ended ? { application_update_outcome: outcome } : {}),
      },
    };
  };
  const last = job(move.step, move.at, databaseStepEnded(move));
  return move.step === "update"
    ? [last]
    : [last, job("update", move.at - HOUR, true)];
}

/** Mealie's PostgreSQL: a newer major is recommended, the newest is too new. */
export function mealieDatabase(
  move: LookDatabaseMove,
  moved: Set<string>,
): CanonicalService {
  const { mode, step } = move;
  const ended = databaseStepEnded(move);
  const onNew =
    mode !== "failed" &&
    mode !== "stuck" &&
    (step === "accept_update" ||
      (step === "update" && ended) ||
      (step === "rollback_update" && !ended));
  const newer = [
    {
      version: "19.0",
      digest: `sha256:${"c".repeat(64)}`,
      tested: false,
      recommendation: {
        verdict: "wait",
        reason: "too_new",
        step: "major",
        available_since: "2026-11-19T00:00:00Z",
        settled_at: "2027-05-19T00:00:00Z",
      },
    },
    {
      version: "18.7",
      digest: `sha256:${"d".repeat(64)}`,
      tested: false,
      recommendation: {
        verdict: "recommended",
        reason: "settled",
        step: "major",
        available_since: "2025-09-25T00:00:00Z",
      },
    },
    {
      version: "17.12",
      digest: `sha256:${"e".repeat(64)}`,
      tested: false,
      recommendation: {
        verdict: "recommended",
        reason: "settled",
        step: "patch",
        available_since: "2026-11-09T00:00:00Z",
      },
    },
  ].slice(0, onNew ? 1 : 3);
  const best = newer.find((o) => o.recommendation.verdict === "recommended");
  return {
    ...managedService("mealie", moved),
    id: DATABASE_SERVICE,
    service_key: "mealie-postgres",
    service_instance: "mealie-postgres",
    name: "mealie-postgres",
    role: "database",
    access: {},
    allowed_actions: ["restart", "logs", "update", "freeze"],
    inventory_revision: step ? (ended ? 3 : 2) : 1,
    version: {
      current: onNew ? "18.7" : "17.6",
      source: "image_tag",
      image: `docker.io/library/postgres:${onNew ? "18.7" : "17.6"}`,
      latest: (best ?? newer[0]!).version,
      latest_digest: (best ?? newer[0]!).digest,
      update_available: true,
      update_mode: "database_upgrade",
      recommendation: (best ?? newer[0]!).recommendation,
      newer_versions: newer,
      database: {
        name: "PostgreSQL",
        product: "postgresql",
        guided_move: true,
        current: onNew ? "18.7" : "17.6",
        supported_until: onNew
          ? "2030-11-14T00:00:00Z"
          : "2029-11-08T00:00:00Z",
        newer_versions: newer,
      },
    },
  };
}
