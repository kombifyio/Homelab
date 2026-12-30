// Server Settings on the throwaway Guard servers. Each browser can undo a change
// and repeat a failed drill. The garage server has a busy change and a deferred drill.
import type { IncomingMessage } from "node:http";
import { cookieValues } from "./move-look.js";

interface Answer {
  status: number;
  data: unknown;
  headers?: Record<string, string>;
}

function availability(reason?: string) {
  return reason
    ? { available: false, reason_code: reason }
    : { available: true };
}

export function serverRecoveryLook(
  path: string,
  req: IncomingMessage,
  at: string,
): Answer | undefined {
  if (path === "/api/v1/jobs/look-undo" && req.method === "GET") {
    return {
      status: 200,
      data: {
        id: "look-undo",
        state: "completed",
        result: {
          success: true,
          saved_setup: {
            status: "kept",
            reason_code: "setup_changed_meanwhile",
          },
        },
      },
    };
  }

  const match =
    /^\/api\/v1\/servers\/(look-guard(?:-off)?)\/(last-change(?:\/undo)?|restore-drill)$/.exec(
      path,
    );
  if (!match) return;
  const [, id, row] = match;
  const busy = id === "look-guard-off";
  const drill = row === "restore-drill";
  if (req.method === "GET" && row === "last-change") {
    const undone = cookieValues(req, "look_undo").has("done");
    const undo = availability(
      busy ? "change_running" : undone ? "no_verified_change" : undefined,
    );
    const change = undo.available
      ? { change_id: "look-app-update", applied_at: at }
      : undefined;
    return { status: 200, data: { server_id: id, change, undo } };
  }
  if (req.method === "GET" && drill) {
    const tested = !busy && cookieValues(req, "look_drill").has("done");
    const last = busy
      ? { job_id: "look-deferred", status: "waiting", reason_code: "no_room" }
      : tested
        ? { job_id: "look-drill", status: "passed", ended_at: at }
        : {
            job_id: "look-failed",
            status: "failed",
            reason_code: "apps_not_ready",
            ended_at: at,
          };
    const run = availability(
      busy ? "server_busy" : tested ? "backup_already_proven" : undefined,
    );
    return {
      status: 200,
      data: {
        server_id: id,
        newest_backup_at: at,
        proven_at: tested ? at : undefined,
        last,
        run,
      },
    };
  }
  if (req.method !== "POST" || busy || (!drill && row !== "last-change/undo"))
    return { status: 409, data: null };
  return {
    status: 202,
    data: {
      server_id: id,
      job_id: drill ? "look-drill" : "look-undo",
      change_id: drill ? undefined : "look-app-update",
      status: drill ? "queued" : "pending",
    },
    headers: {
      "Set-Cookie": drill
        ? "look_drill=done; Path=/; SameSite=Lax"
        : "look_undo=done; Path=/; SameSite=Lax",
    },
  };
}
