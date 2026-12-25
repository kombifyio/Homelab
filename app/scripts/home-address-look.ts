// The throwaway self-hosted look has no server, so nobody reaches the page that
// waits for the click in the kombify.me mail. With
// HOMELAB_LOOK_SCENARIO=address and opened with
// `/stacks/new?address=<state>` the wizard finds one connected server without a
// homelab, and that server answers the home address steps with invented data:
// `waiting` (the mail is out), `confirmed-soon` (the click arrives after a few
// questions), `expired`, `limit`, `unreachable`, `update` (its Guard is too old)
// and `offline`. With `connect` and `connect-refused` there is no server yet:
// connecting one over SSH, or a command whose server never comes, is answered
// with invented data too, and after it the mail is out. A resend, another e-mail address and giving the request back
// are remembered until the loop stops. No mail is sent and nothing is
// registered. Serve-only; never part of a build.
import type { IncomingMessage, ServerResponse } from "node:http";
import type { Plugin } from "vite";
import type { CanonicalServer } from "../src/lib/api/registry.js";
import type { HomeAddress } from "../src/lib/api/server-home-address.js";
import { cookieValues } from "./move-look.js";

const COOKIE = "homelab_look_address";
const STATES = [
  "waiting",
  "confirmed-soon",
  "expired",
  "limit",
  "unreachable",
  "update",
  "offline",
  "connect",
  "connect-refused",
];
const SERVER = "look-address-server";
const AT = "2026-12-24T18:00:00Z";
const LABEL = "78867171c7a8";

const server = {
  id: SERVER,
  node_id: SERVER,
  name: "homeserver",
  worker_id: "look-address-worker",
  lifecycle: { state: "active", since: AT },
  connection: { state: "connected", since: AT },
  health: { state: "healthy", since: AT },
  channels: [],
  inventory_revision: 1,
  provider: {},
  environment_class: "local",
  offering: "self_owned_device",
  mutations_allowed: true,
  created_at: AT,
  updated_at: AT,
} as unknown as CanonicalServer;

function answerFor(state: string, email: string, questions: number): HomeAddress {
  const answer: HomeAddress = { server_id: SERVER, support: "available" };
  if (state === "update") return { ...answer, support: "update_required" };
  if (state === "offline") return { ...answer, support: "offline" };
  if (state === "expired")
    return { ...answer, state: "none", reason_code: "confirmation_expired" };
  if (state === "limit")
    return { ...answer, state: "none", reason_code: "address_limit_reached" };
  const waiting: HomeAddress = {
    ...answer,
    state: "waiting",
    email,
    key_label: LABEL,
  };
  if (state === "unreachable")
    return { ...waiting, reason_code: "kombify_me_unreachable" };
  if (state === "confirmed-soon" && questions > 3)
    return {
      ...answer,
      state: "confirmed",
      email,
      address: `sh-home-${LABEL}.kombify.me`,
    };
  return waiting;
}

export function homeAddressLook(): Plugin {
  return {
    name: "homelab-home-address-look",
    apply: "serve",
    configureServer(vite) {
      let email = "hanna@example.com";
      let questions = 0;
      vite.middlewares.use(
        async (req: IncomingMessage, res: ServerResponse, next) => {
          const url = new URL(req.url ?? "/", "http://look");
          const asked = url.searchParams.get("address") ?? "";
          if (url.pathname === "/stacks/new") {
            const state = STATES.includes(asked) ? asked : "";
            res.appendHeader(
              "Set-Cookie",
              `${COOKIE}=${state}; Path=/; SameSite=Lax${state ? "" : "; Max-Age=0"}`,
            );
            questions = 0;
            return next();
          }
          const [state = ""] = cookieValues(req, COOKIE);
          if (!STATES.includes(state)) return next();
          const send = (data: unknown) => {
            res.writeHead(200, {
              "Content-Type": "application/json",
              "Cache-Control": "no-store",
            });
            res.end(JSON.stringify({ data }));
          };
          const connects = state.startsWith("connect");
          if (url.pathname === "/api/v1/servers" && req.method === "GET")
            return send(connects ? [] : [server]);
          if (connects && url.pathname === "/api/v1/wizard/remote/connect") {
            // Long enough to see the page that waits for it.
            await new Promise((done) => setTimeout(done, 20_000));
            return send(
              state === "connect"
                ? { success: true, server_id: SERVER }
                : { success: false, reason_code: "remote_ssh_auth_failed" },
            );
          }
          if (url.pathname !== `/api/v1/servers/${SERVER}/home-address`)
            return next();
          if (req.method === "GET") {
            questions += 1;
            return send(answerFor(state, email, questions));
          }
          let body = "";
          for await (const chunk of req) body += String(chunk);
          const change = JSON.parse(body || "{}") as {
            action?: string;
            email?: string;
          };
          if (change.action === "withdraw")
            return send({ server_id: SERVER, support: "available", state: "none" });
          if (change.email) email = change.email;
          return send(answerFor(state, email, 0));
        },
      );
    },
  };
}
