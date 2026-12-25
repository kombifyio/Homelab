// Where the homes on the look's servers (terminal-look.ts) are reached.
// "look-guard" is used only at home: a switch runs through a few questions and
// is done. "look-guard-off" is reached on the go; "look-guard-switched" has a
// switch that did not finish; "look-guard-key" one that left the home as it
// was; "look-guard-read" waits for its next update; "look-guard-made" is
// refused, because the account has all its homelabs. The other servers cannot
// be switched. What the page does changes the answer until the loop stops.
// Never part of a build.
import type {
  HomeReachTarget,
  ServerHomeReach,
} from "../src/lib/api/server-home-reach.js";

const AWAY = "home-1a2b3c4d.kombify.me";
const QUESTIONS = 3;
const at = (
  server_id: string,
  reach: HomeReachTarget,
  rest: Partial<ServerHomeReach> = {},
): ServerHomeReach => ({
  server_id,
  support: "available",
  reach,
  address: reach === "away" ? AWAY : "lab.home",
  confirmed_by: "account",
  ...rest,
});

const homes: Record<string, ServerHomeReach> = {
  "look-guard": at("look-guard", "home"),
  "look-guard-off": at("look-guard-off", "away"),
  "look-guard-switched": at("look-guard-switched", "away", {
    change: {
      job_id: "look-reach-1",
      target: "away",
      state: "unfinished",
      reason_code: "server_no_answer",
    },
  }),
  "look-guard-key": at("look-guard-key", "home", {
    change: {
      job_id: "look-reach-2",
      target: "away",
      state: "not_changed",
      reason_code: "home_not_running",
    },
  }),
  "look-guard-read": at("look-guard-read", "home", { support: "update_required" }),
  "look-guard-made": at("look-guard-made", "home"),
};
const asked: Record<string, number> = {};

export function homeReachLook(
  id: string,
  request?: { target?: HomeReachTarget },
): { status: number; body: unknown } {
  const home = homes[id];
  if (!home)
    return {
      status: 200,
      body: { data: { server_id: id, support: "not_applicable" } },
    };
  if (request) {
    if (id === "look-guard-made")
      return {
        status: 409,
        body: {
          error: {
            code: "CONFLICT",
            message: "The kombify.me address could not be registered",
            details: {
              reason_code: "wizard_install_zone_refused",
              home_address_reason: "address_limit_reached",
            },
          },
        },
      };
    asked[id] = 0;
    const open = home.change?.state === "unfinished" ? home.change : undefined;
    const target = request.target === "home" ? "home" : "away";
    home.change = {
      job_id: "look-reach-3",
      target,
      state: "running",
      gives_up: open !== undefined && target !== open.target,
    };
    return { status: 202, body: { data: home } };
  }
  if (home.change?.state === "running") {
    asked[id] = (asked[id] ?? 0) + 1;
    if (asked[id] >= QUESTIONS) {
      home.reach = home.change.target;
      home.address = home.reach === "away" ? AWAY : "lab.home";
      home.change.state = "done";
    }
  }
  return { status: 200, body: { data: home } };
}
