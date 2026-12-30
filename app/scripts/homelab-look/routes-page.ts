// A page load sets the look cookies; the features read of an account without a plan.

import { ADOPTION_STATES } from "./adoption.js";
import { COPY_KEY_STATES } from "./copy-key.js";
import {
  DATABASE_STATES,
  databaseCookie,
  openedDatabaseMove,
} from "./database.js";
import { withoutPlan } from "./flows.js";
import { HOME_STATES } from "./home-restore.js";
import {
  ADOPTION_COOKIE,
  COPY_KEY_COOKIE,
  FAILURE_COOKIE,
  HOME_COOKIE,
  RESTART_COOKIE,
  UPDATE_COOKIE,
} from "./shared.js";
import { INCIDENT_STATES } from "./incident.js";
import { PASS, type LookContext } from "./context.js";

export function pageRoutes(context: LookContext) {
  const { backend, req, res, path, send } = context;
  if (req.method === "GET" && req.headers.accept?.includes("text/html")) {
    const query = new URL(req.url ?? "/", "http://look.invalid").searchParams;
    const asked = query.get("failure") ?? "";
    const failure = [
      "deletion",
      "backup-copy",
      "repair",
      "plan-changed",
      "stopped-change",
      "server-elsewhere",
      "server-unassigned",
      "server-busy",
      "server-stayed-busy",
      "settings",
      "settings-choice",
      "settings-running",
      "settings-failed",
      "settings-not-applied",
      "settings-unsupported",
      "settings-unverified",
      "settings-reported",
      "undone-change",
      ...INCIDENT_STATES,
    ].includes(asked)
      ? asked
      : "";
    const home = query.get("home") ?? "";
    const copyKeyAsked = query.get("copykey") ?? "";
    const restart = query.get("restart") ?? "";
    const dbmove = query.get("dbmove") ?? "";
    const update = query.get("update") ?? "";
    const adoption = query.get("adoption") ?? "";
    res.setHeader("Set-Cookie", [
      `${FAILURE_COOKIE}=${failure}; Path=/; SameSite=Lax`,
      `${HOME_COOKIE}=${HOME_STATES.test(home) ? home : ""}; Path=/; SameSite=Lax`,
      ...(COPY_KEY_STATES.includes(copyKeyAsked)
        ? [`${COPY_KEY_COOKIE}=${copyKeyAsked}; Path=/; SameSite=Lax`]
        : []),
      `${ADOPTION_COOKIE}=${ADOPTION_STATES.includes(adoption) ? adoption : ""}; Path=/; SameSite=Lax`,
      `${UPDATE_COOKIE}=${/^[a-z-]{1,32}$/.test(update) ? update : ""}; Path=/; SameSite=Lax`,
      ...(DATABASE_STATES.includes(dbmove)
        ? [databaseCookie(openedDatabaseMove(dbmove))]
        : []),
      `${RESTART_COOKIE}=${["running", "starting", "broken", "silent", "lost", "lost-undone"].includes(restart) ? `${restart}.0` : ""}; Path=/; SameSite=Lax`,
    ]);
  }
  if (path === "/api/v1/features" && withoutPlan(req)) {
    // Everything else stays what the backend decides for this owner.
    void fetch(new URL(path, backend), {
      headers: { cookie: req.headers.cookie ?? "" },
    })
      .then(async (answer) => {
        const body = (await answer.json()) as { data?: object };
        send(answer.status, {
          ...body,
          data: { ...body.data, home_changes: "plan_required" },
        });
      })
      .catch(() => send(502, null));
    return;
  }
  return PASS;
}
