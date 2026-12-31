// The throwaway self-hosted look for the application terminal through kombify
// Guard (platform-zfxjx0.6, slice 4): the self-hosted edition keeps
// guard_terminal_relay off and has no Guard server. Serve-only: the flag reads
// on, and synthetic servers answer. "look-guard" runs an eligible
// application container and one its Guard refuses; "look-guard-off" has its
// terminal turned off on the server itself; "look-guard-switched" has it
// turned off by its owner; "look-leased" is a managed server whose SSH host
// key is not confirmed yet. A terminal opened on "look-guard" is refused the
// way a third session on a host is (terminal_busy). With flagOn false the
// flag reads off, as after a withdrawn flag: turning off answers 404, as the
// route does. The switch for changes by agents is answered as its route does:
// on everywhere, off on "look-guard-switched". The Guard panel of each server also answers its update setting.
// Three servers carry a homelab their owner installed there with the StackKits
// installer (platform-cqzjow): "look-own" can join the account, "look-own-old"
// is too old for it, and "look-own-two" holds two of them.
// Never part of a build; never proxies a write.
import { createHash } from "node:crypto";
import type { Plugin } from "vite";
import type { CanonicalServer } from "../src/lib/api/registry.js";
import { agentLinkLook, agentLinkTooSoon } from "./agent-link-look.js";
import { driveRefusals, drivesLook } from "./drives-look.js";
import { homeReachLook } from "./home-reach-look.js";
import { serverRecoveryLook } from "./server-recovery-look.js";
import { RECOVERY_COOKIE, identity, recoveryPost } from "./homelab-look.js";
import { cookieValues } from "./move-look.js";

const FLAG = "guard_terminal_relay";
const STREAM_PATH = "/__terminal-look/stream";
const AT = "2026-12-17T00:00:00Z";

type Fact = { available: boolean; reason: string };
const available: Fact = { available: true, reason: "" };
const refused = (reason: string): Fact => ({ available: false, reason });

function canonicalServer(id: string, name: string) {
  return {
    id,
    node_id: id,
    name,
    kit_deployment_id: "look-stack",
    worker_id: `${id}-guard`,
    lifecycle: { state: "active", desired_state: "active" },
    connection: { state: "connected", changed_at: AT, last_heartbeat_at: AT },
    health: { state: "healthy", observed_at: AT },
    channels: [],
    inventory_revision: 1,
    provider: {},
    environment_class: "local",
    offering: "self_owned_device",
    target_evidence: { freshness: { state: "fresh" } },
    mutations_allowed: true,
    allowed_actions: [],
    stack_actions: [],
    capabilities: { home_names: { domain: "lab.home" } },
    reach: agentLinkLook(id),
    created_at: AT,
    updated_at: AT,
  };
}

const agentCommand = (index: number, fields: Record<string, unknown>) => ({
  id: `look-command-${index}`,
  type: "agent-terminal.ssh",
  state: "completed",
  stack_id: "look-stack",
  created_at: AT,
  result: {
    server_id: "look-guard",
    agent_instance: "root.workbench-orchestrator",
    purpose: "repair",
    outcome: "succeeded",
    exit_code: 0,
    started_at: `2026-12-17T09:${String(50 - index * 7).padStart(2, "0")}:00Z`,
    ...fields,
  },
});
const agentCommands = [
  agentCommand(0, {
    command: "systemctl restart nginx.service && systemctl is-active nginx.service",
  }),
  agentCommand(1, {
    command:
      "mysql -uroot -p\"$(cat /root/.db)\" -e 'select count(*) from orders' shop⟦U+000A⟧df -h /var/lib/mysql",
  }),
  agentCommand(2, {
    agent_instance: "root.server-manager",
    purpose: "diagnose",
    command: "cat /host/loadavg; cat /host/meminfo | head -n 3",
  }),
  agentCommand(3, {
    agent_instance: "root.server-manager",
    outcome: "failed",
    exit_code: 1,
    command: "cp '/srv/files/תקציב 2026.xlsx' /srv/files/archive/",
  }),
];

const metric = { status: "unknown" };
const health = {
  state: "healthy",
  source: "guard",
  cpu_percent: metric,
  memory_percent: metric,
  disk_percent: metric,
  uptime_seconds: metric,
};

function serverDetails(id: string, name: string) {
  return {
    stack: {
      id: "look-stack",
      kit_deployment_id: "look-stack",
      name: "Home",
      provider: "local",
      state: "running",
      status: "running",
      services: [],
    },
    server: {
      id,
      server_id: id,
      hostname: name,
      role: "main",
      status: "online",
      assignment: "stack",
      kit_deployment_id: "look-stack",
      agent_id: `${id}-guard`,
      os: "ubuntu",
      os_version: "26.04",
      arch: "amd64",
      last_seen: AT,
      approved: true,
      precheck_state: "passed",
      source: "worker-registry",
      health,
      capabilities: {
        lifecycle_state: "active",
        connection_state: "connected",
        health_state: "healthy",
      },
    },
    services: [],
    checks: [],
    logs: [],
    health,
    monitoring: {
      status: "unknown",
      queryBackend: "none",
      ingestBackend: "none",
      collectorMode: "none",
      compatibilityMode: "none",
    },
  };
}

const SERVERS: Record<
  string,
  { name: string; application: Fact; host?: Fact }
> = {
  "look-guard": { name: "Home server", application: available },
  "look-guard-off": {
    name: "Garage server",
    application: refused("host_turned_off"),
  },
  "look-guard-switched": { name: "Attic server", application: available },
  "look-guard-read": { name: "Living room server", application: available },
  "look-guard-key": { name: "Study server", application: available },
  "look-guard-made": { name: "Basement server", application: available },
  "look-leased": {
    name: "Cloud server",
    application: refused("confirmed_host_key_required"),
    host: refused("confirmed_host_key_required"),
  },
};
type OwnHome = NonNullable<CanonicalServer["home"]>;
const ownHome = (home: Partial<OwnHome>): OwnHome => ({
  state: "found",
  name: "my-homelab",
  folder: "/home/anna/my-homelab",
  version: "v0.67.18",
  instance_id: "my-homelab",
  target_version: "v0.69.10",
  ...home,
});
// The homelab a person installed on the server, changed by its confirmation.
const HOMES: Record<string, { name: string; home: OwnHome }> = {
  "look-own": { name: "Living room server", home: ownHome({}) },
  "look-own-old": {
    name: "Office server",
    home: ownHome({
      state: "blocked",
      reason: "version_too_old",
      version: "v0.61.0",
    }),
  },
  "look-own-two": {
    name: "Basement server",
    home: { state: "blocked", reason: "several_homes" },
  },
};
// The owner's switch of each server, changed by the look's own switch.
const turnedOff = new Set<string>(["look-guard-switched"]);
// The owner's switch for changes by agents, changed by the look's own switch.
const agentsOff = new Set<string>(["look-guard-switched"]);
// The update setting of each server, changed by the look's own controls.
const updateSettings = new Map<string, Record<string, unknown>>();
const APPLICATIONS: Record<string, string> = {
  "look-app": "look-guard",
  "look-app-off": "look-guard-off",
  "look-app-leased": "look-leased",
};

function access(id: string) {
  const server = SERVERS[id];
  if (!server) return null;
  return {
    server_id: id,
    manual_command_available: false,
    connect_ready: false,
    owner_ssh_access: "disabled",
    host_terminal: turnedOff.has(id)
      ? refused("turned_off")
      : (server.host ?? refused("managed_servers_only")),
    application_terminal: turnedOff.has(id)
      ? refused("turned_off")
      : server.application,
  };
}

function component(
  id: string,
  serverId: string,
  service: string,
  container: string,
  terminal: Fact,
) {
  return {
    id,
    kit_deployment_id: "look-stack",
    server_id: serverId,
    name: service,
    service_key: service,
    service_instance: "default",
    application_key: "photos",
    application_display_name: "Immich",
    source: "stackkits-inventory",
    target_kind: "server",
    placement: { target_kind: "server" },
    desired_state: "running",
    observed_state: "running",
    health: { state: "healthy" },
    access: {},
    mutation_lock: { state: "unlocked" },
    allowed_actions: [],
    inventory_revision: 1,
    management_state: "managed",
    runtime_identity: {
      kind: "docker_compose_service",
      service,
      container_name: container,
    },
    provenance: {},
    terminal,
    created_at: AT,
    updated_at: AT,
  };
}

function application(id: string) {
  const serverId = APPLICATIONS[id];
  if (!serverId) return null;
  const server = turnedOff.has(serverId)
    ? refused("turned_off")
    : SERVERS[serverId]!.application;
  const own = (fact: Fact) => (server.available ? fact : server);
  return {
    application_id: id,
    kit_deployment_id: "look-stack",
    server_id: serverId,
    application_key: "photos",
    display_name: "Immich",
    status: "running",
    system: false,
    access: { kind: "internal" },
    provenance: {},
    allowed_actions: [],
    placement_class: "local",
    components: [
      component(
        `${id}-server`,
        serverId,
        "immich-server",
        "stackkit-photos-immich-server-1",
        own(available),
      ),
      component(
        `${id}-proxy`,
        serverId,
        "immich-proxy",
        "stackkit-photos-docker-proxy-1",
        own(refused("host_equivalent")),
      ),
    ],
  };
}

/** One server-to-browser WebSocket text frame (no mask). */
function textFrame(text: string): Buffer {
  const payload = Buffer.from(text);
  const header =
    payload.length < 126
      ? Buffer.from([0x81, payload.length])
      : Buffer.from([0x81, 126, payload.length >> 8, payload.length & 0xff]);
  return Buffer.concat([header, payload]);
}

export function terminalLook(backend: string, flagOn = true): Plugin {
  return {
    name: "homelab-terminal-look",
    apply: "serve",
    configureServer(server) {
      // The stream of a look session: the Guard answers that two terminals are
      // already open on the server, as a third open is refused.
      server.httpServer?.on("upgrade", (req, socket) => {
        if ((req.url ?? "").split("?", 1)[0] !== STREAM_PATH) return;
        const key = req.headers["sec-websocket-key"];
        if (typeof key !== "string") return socket.destroy();
        const accept = createHash("sha1")
          .update(`${key}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`)
          .digest("base64");
        socket.write(
          "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
            `Sec-WebSocket-Accept: ${accept}\r\n\r\n`,
        );
        socket.write(
          textFrame(JSON.stringify({ type: "error", reason: "terminal_busy" })),
        );
        socket.on("data", () => undefined);
        socket.on("error", () => undefined);
      });
      server.middlewares.use(async (req, res, next) => {
        const [path = ""] = (req.url ?? "").split("?", 1);
        const send = (
          code: number,
          body: unknown,
          headers: Record<string, string> = {},
        ) => {
          res.writeHead(code, {
            "Content-Type": "application/json",
            "Cache-Control": "no-store",
            ...headers,
          });
          res.end(JSON.stringify(body));
        };
        if (
          /^\/api\/v1\/(servers|stacks)\/look-[a-z-]+\/(drives|media-folder)$/.test(
            path,
          )
        ) {
          let raw = "";
          for await (const chunk of req) {
            raw += chunk;
            if (raw.length > 4096) return send(400, null);
          }
          const change =
            req.method === "POST" ? JSON.parse(raw || "{}") : undefined;
          const refusal = driveRefusals[change?.drive_id];
          if (refusal)
            return send(409, {
              error: {
                code: "CONFLICT",
                message: "The drive cannot be changed like this now",
                details: { reason_code: refusal },
              },
            });
          const data = drivesLook(path, change);
          return send(data ? 200 : 404, { data });
        }
        const reach = /^\/api\/v1\/servers\/(look-[a-z-]+)\/home-reach$/.exec(
          path,
        );
        if (reach?.[1] && (req.method === "GET" || req.method === "POST")) {
          let raw = "";
          for await (const chunk of req) {
            raw += chunk;
            if (raw.length > 4096) return send(400, null);
          }
          const answer = homeReachLook(
            reach[1],
            req.method === "POST" ? JSON.parse(raw || "{}") : undefined,
          );
          return send(answer.status, answer.body);
        }
        const assistant =
          /^\/api\/v1\/servers\/(look-[a-z-]+)\/reach\/agent-link\/confirmation$/.exec(
            path,
          )?.[1];
        if (assistant && req.method === "POST" && agentLinkTooSoon(assistant))
          return send(429, {
            error: {
              code: "RATE_LIMITED",
              message: "The last try failed a moment ago",
              details: { reason_code: "agent_link_too_soon" },
            },
          });
        if (assistant && req.method === "POST")
          return send(202, { data: agentLinkLook(assistant, true) });
        const looked =
          /^\/api\/v1\/servers\/(look-[a-z-]+)\/reach\/agent-link\/look$/.exec(
            path,
          )?.[1];
        if (looked && req.method === "POST")
          return send(200, { data: agentLinkLook(looked) });
        const settings = serverRecoveryLook(path, req, AT);
        if (settings)
          return send(settings.status, { data: settings.data }, settings.headers);
        // The key that opens a drive's copy is made with the homelab's recovery.
        const recovery =
          /^\/api\/v1\/stacks\/look-stack\/identity(?:\/recovery\/(setup|acknowledge|set))?$/.exec(
            path,
          );
        if (recovery?.[1] && req.method === "POST")
          return void recoveryPost(recovery[1], req, send);
        if (recovery && !recovery[1] && req.method === "GET")
          return send(200, {
            data: req.headers.referer?.includes("/look-guard-made")
              ? identity(new Set(["confirmed"]), "look-guard-made")
              : identity(cookieValues(req, RECOVERY_COOKIE), "look-guard-key"),
          });
        const own = /^\/api\/v1\/servers\/(look-own[a-z-]*)(\/home)?$/.exec(
          path,
        );
        const holder = HOMES[own?.[1] ?? ""];
        if (own && holder) {
          if (own[2] && req.method === "POST")
            holder.home = {
              ...holder.home,
              state: "joining",
              job_id: "look-own-job",
            };
          return send(200, {
            data: {
              ...canonicalServer(own[1]!, holder.name),
              kit_deployment_id: undefined,
              home: holder.home,
              allowed_actions:
                holder.home.state === "found" ? ["join_home"] : [],
            },
          });
        }
        if (path === "/api/v1/jobs/look-own-job" && req.method === "GET")
          return send(200, {
            data: { id: "look-own-job", state: "running", progress: 45 },
          });
        // What agents ran over SSH on "look-guard", as their receipts say it.
        if (
          path === "/api/v1/jobs" &&
          req.method === "GET" &&
          req.url?.includes("type=agent-terminal.ssh")
        )
          return send(200, { data: { items: agentCommands, page: 1 } });
        const serverRoute =
          /^\/api\/v1\/servers\/(look-[a-z-]+)(\/access|\/agent-actions|\/terminal-access|\/terminal-sessions)?$/.exec(
            path,
          );
        if (serverRoute && SERVERS[serverRoute[1] ?? ""]) {
          const [, id = "", suffix] = serverRoute;
          const server = SERVERS[id]!;
          if (!suffix && req.method === "GET")
            return send(200, { data: canonicalServer(id, server.name) });
          if (suffix === "/access" && req.method === "GET")
            return send(200, { data: access(id) });
          if (suffix === "/agent-actions" && req.method !== "POST") {
            if (req.method === "PUT") {
              let raw = "";
              for await (const chunk of req) {
                raw += chunk;
                if (raw.length > 256) return send(400, null);
              }
              const enabled = (JSON.parse(raw || "{}") as { enabled?: unknown })
                .enabled;
              if (typeof enabled !== "boolean") return send(400, null);
              if (enabled) agentsOff.delete(id);
              else agentsOff.add(id);
            }
            return send(200, {
              data: { server_id: id, enabled: !agentsOff.has(id) },
            });
          }
          if (suffix === "/terminal-access" && req.method === "PUT") {
            let raw = "";
            for await (const chunk of req) {
              raw += chunk;
              if (raw.length > 256) return send(400, null);
            }
            const enabled = (JSON.parse(raw || "{}") as { enabled?: unknown })
              .enabled;
            if (!flagOn && enabled !== true) return send(404, { data: null });
            if (typeof enabled !== "boolean") return send(400, null);
            if (enabled) turnedOff.delete(id);
            else turnedOff.add(id);
            return send(200, { data: access(id) });
          }
          if (suffix === "/terminal-sessions" && req.method === "POST") {
            const host = req.headers.host ?? "127.0.0.1";
            return send(201, {
              data: {
                session_id: "look-session",
                stream_url: `ws://${host}${STREAM_PATH}`,
                expires_at: AT,
                idle_limit_seconds: 600,
              },
            });
          }
          return send(404, { data: null });
        }
        const details =
          /^\/api\/v1\/stacks\/look-stack\/servers\/(look-[a-z-]+)$/.exec(
            path,
          )?.[1];
        if (details && SERVERS[details] && req.method === "GET")
          return send(200, {
            data: serverDetails(details, SERVERS[details]!.name),
          });
        const updates =
          /^\/api\/v1\/workers\/(look-[a-z-]+)-guard\/stackkits-update(\/behavior)?$/.exec(
            path,
          );
        if (updates && SERVERS[updates[1] ?? ""]) {
          const id = updates[1]!;
          if (updates[2]) {
            if (req.method !== "PUT") return send(404, { data: null });
            let raw = "";
            for await (const chunk of req) {
              raw += chunk;
              if (raw.length > 512) return send(400, null);
            }
            updateSettings.set(id, JSON.parse(raw || "{}"));
          }
          return send(200, {
            data: {
              worker_id: `${id}-guard`,
              stack_id: "look-stack",
              behavior: "ask",
              installed: "v0.67.18",
              ...updateSettings.get(id),
            },
          });
        }
        const app =
          /^\/api\/v1\/service-applications\/(look-app(?:-[a-z]+)?)$/.exec(
            path,
          )?.[1];
        if (app && req.method === "GET")
          return send(200, { data: application(app) });
        if (path !== "/api/v1/features" || req.method !== "GET") return next();
        // The other flags stay what the backend decides for this owner.
        let upstream: Response;
        try {
          upstream = await fetch(new URL(req.url ?? path, backend), {
            headers: Object.fromEntries(
              ["cookie", "authorization"].flatMap((name) => {
                const value = req.headers[name];
                return typeof value === "string" ? [[name, value]] : [];
              }),
            ),
          });
        } catch {
          return send(502, null);
        }
        const body = (await upstream.json().catch(() => null)) as {
          data?: Record<
            string,
            Array<{ key: string; enabled: boolean }> | undefined
          >;
        } | null;
        if (!upstream.ok || !body?.data) return send(upstream.status, body);
        let found = false;
        for (const flags of Object.values(body.data)) {
          for (const flag of flags ?? []) {
            if (flag.key === FLAG) {
              flag.enabled = flagOn;
              found = true;
            }
          }
        }
        if (!found)
          (body.data.beta ??= []).push({
            key: FLAG,
            name: "Application terminal through kombify Guard",
            enabled: flagOn,
            locked: true,
            requires_consent: false,
            has_consent: false,
            risk_level: "medium",
            description: "",
            category: "beta",
          } as { key: string; enabled: boolean });
        return send(200, body);
      });
    },
  };
}
