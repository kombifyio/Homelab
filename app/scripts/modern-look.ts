// The throwaway self-hosted look for Modern Homelab founding (platform-zfxjx0.7):
// the self-hosted edition keeps modern_homelab_founding off and has no enrolled
// servers. Serve-only: the flag reads on and three synthetic free servers
// answer, one at home and two in the cloud, one of them without a public
// address. The two-host rollout (S6a1) answers three deploy jobs for the
// creation page, /stacks/creating?job_id=<job>&stack_id=look-modern-stack:
// look-modern-running (connecting the two servers), look-modern-failed (the
// home server cannot reach the cloud server), look-modern-done (verified, the
// passkey at home is left), look-modern-joined (verified, nothing is left)
// and look-modern-degraded (verified and joined, one component unfinished);
// look-modern-cloud is a verified standalone Cloud home with its first sign-in.
// The deletion (S6b) answers on /settings?look=modern-delete-<state>: the
// settings list holds one synthetic Modern Homelab whose destroy is answered
// here, never sent on: running (access and connection removed, apps still to
// go), gone (the Cloud server was confirmed gone first), failed (the Cloud
// server's apps were not removed) and guard (an older Guard refuses before
// anything changes); waiting (a deploy still holds the homelab, the deletion
// waits for it); unrecorded (the Cloud's last Apply never reported, refused
// before anything changes); failedgone (failed like failed, and its retry
// finds the Cloud server silent, so the button reads "Remove without this
// server"); guardjob (accepted while a deploy ran, then refused at its start
// because the Cloud server's Guard is too old); basement lists a Basement homelab on the owner's own
// server, to show its deletion dialog before anything runs; managed lists the
// same homelab, whose server the backend knows as managed (a lease only in its
// inventory), so a deletion told "kept" is refused and the dialog asks again.
// The connection line (S7) answers on /dashboard?look=modern-link-<state>: the homelab
// holds one synthetic Modern Homelab whose federation_link is connected,
// checking (no recent check), offline (the cloud server is offline), lapsed
// (the lease ran out), rollout (a node lost its kernel link after a reboot),
// guard (an older Guard on the cloud server) or revoked (the member's access
// was revoked). The Cloud server's confirmation at home (S6a2) answers on the
// same page: confirm, nopasskey, awaiting (the code to compare), notapproved,
// homeoffline, homeguard, finishing and joined.
// The delete dialog's name field is filled in once, as the look takes clicks
// only.
// Never part of a build; never proxies a write.
import type { Plugin } from "vite";

const FLAG = "modern_homelab_founding";

function lookServer(
  id: string,
  name: string,
  environment: "local" | "cloud",
  publicAddressReady: boolean,
) {
  const at = "2026-12-17T00:00:00Z";
  return {
    id,
    node_id: id,
    name,
    worker_id: `${id}-agent`,
    lifecycle: { state: "active", desired_state: "active" },
    connection: { state: "connected", changed_at: at, last_heartbeat_at: at },
    health: { state: "healthy", observed_at: at },
    channels: [],
    inventory_revision: 1,
    provider: {},
    environment_class: environment,
    offering: environment === "local" ? "self_owned_device" : "external_vps",
    target_evidence: { freshness: { state: "unknown" } },
    mutations_allowed: true,
    public_address_ready: publicAddressReady,
    allowed_actions: [],
    stack_actions: [],
    created_at: at,
    updated_at: at,
  };
}

const SERVERS = [
  lookServer("look-home", "Home server", "local", false),
  lookServer("look-cloud", "Cloud server", "cloud", true),
  lookServer(
    "look-cloud-private",
    "Cloud server without address",
    "cloud",
    false,
  ),
];

const ROLLOUT_STACK = "look-modern-stack";

function lookRollout(
  current: string,
  completed: string[],
  memberIdentity = "",
) {
  return {
    version: "homelab.modern-rollout/v1",
    job_id: "look-modern",
    release: "v0.67.18",
    home_server_id: "look-home",
    cloud_server_id: "look-cloud",
    cloud_address: "203.0.113.20",
    completed,
    current,
    ...(memberIdentity ? { member_identity: memberIdentity } : {}),
  };
}

function verifiedJob(memberIdentity: string): Record<string, unknown> {
  return {
    state: "completed",
    progress: 100,
    step: "verify_rollout",
    result: {
      stack_id: ROLLOUT_STACK,
      status: "deployed",
      runtime_phase: "verified",
      verification_status: "verified",
      e2e_proof: { rollout_result: "applied", verification_result: "verified" },
      modern_rollout: lookRollout(
        "",
        [...ROLLOUT_PHASES, "verify"],
        memberIdentity,
      ),
    },
  };
}

const ROLLOUT_PHASES = [
  "home",
  "member",
  "identity_renewal",
  "link",
  "cloud_plan",
  "home_apply",
  "cloud_apply",
];

// The deploy jobs of the two-host rollout, as GET /api/v1/jobs/{id} answers them.
const ROLLOUT_JOBS: Record<string, Record<string, unknown>> = {
  "look-modern-running": {
    state: "running",
    progress: 82,
    step: "stackkit_rollout",
    result: {
      stack_id: ROLLOUT_STACK,
      modern_rollout: lookRollout("cloud_plan", ROLLOUT_PHASES.slice(0, 4)),
    },
  },
  "look-modern-failed": {
    state: "failed",
    progress: 88,
    step: "verify_rollout",
    retryable: true,
    error:
      "rollout verification failed: link_handshake_timeout: no recent WireGuard handshake with the peer",
    result: {
      stack_id: ROLLOUT_STACK,
      modern_rollout: lookRollout("verify", ROLLOUT_PHASES),
      modern_link: {
        phase: "verify",
        step: "verify",
        reason: "link_handshake_timeout",
        node_ref: "home-main",
        server_id: "look-home",
        retryable: false,
      },
    },
  },
  "look-modern-done": verifiedJob("waiting-for-home-confirmation"),
  "look-modern-joined": verifiedJob("joined"),
  "look-modern-degraded": degradedJob(),
  "look-modern-cloud": cloudHomeJob(),
};

// A standalone Cloud home: the sign-in is known, recovery is not set up yet.
function cloudHomeJob(): Record<string, unknown> {
  return {
    state: "completed",
    progress: 100,
    step: "verify_rollout",
    result: {
      stack_id: ROLLOUT_STACK,
      status: "deployed",
      runtime_phase: "verified",
      verification_status: "verified",
      e2e_proof: { rollout_result: "applied", verification_result: "verified" },
      stackkit_outputs: {
        identity: { owner: { username: "alex", email: "alex@example.test" } },
        login_gateway: { url: "https://look-base.example.test/device/" },
      },
    },
  };
}

function degradedJob(): Record<string, unknown> {
  const job = verifiedJob("joined");
  const result = job.result as Record<string, unknown>;
  return {
    ...job,
    result: {
      ...result,
      runtime_lifecycle: { status: "completed_degraded" },
      degraded_components: [
        {
          component: "monitoring",
          stage: "monitoring_ready",
          retryable: false,
        },
      ],
    },
  };
}

function lookRolloutJob(id: string) {
  const job = ROLLOUT_JOBS[id];
  if (!job) return null;
  const at = "2026-12-22T00:00:00Z";
  return {
    id,
    type: "deploy",
    stack_id: ROLLOUT_STACK,
    kit_deployment_id: ROLLOUT_STACK,
    target_id: ROLLOUT_STACK,
    created_at: at,
    updated_at: at,
    started_at: at,
    ...job,
  };
}

const DELETE_NAME = "Modern Homelab";
const DELETE_STATES = [
  "running",
  "gone",
  "failed",
  "guard",
  "basement",
  "managed",
  "waiting",
  "unrecorded",
  "failedgone",
  "guardjob",
] as const;
type DeleteState = (typeof DELETE_STATES)[number];

function deleteScenario(referer: unknown): DeleteState | null {
  if (typeof referer !== "string") return null;
  const look = /[?&]look=modern-delete-([a-z]+)/.exec(referer)?.[1];
  return DELETE_STATES.find((state) => state === look) ?? null;
}

function deleteRow(
  role: "home" | "cloud",
  serverId: string,
  link: string,
  workloads: string,
  extra: Record<string, string> = {},
) {
  return { role, server_id: serverId, link, workloads, ...extra };
}

// The destroy jobs, as GET /api/v1/jobs/{id} answers them.
const DELETE_JOBS: Record<string, Record<string, unknown>> = {
  running: {
    state: "running",
    servers: [
      deleteRow("home", "look-home", "removed", "pending", {
        access: "removed",
      }),
      deleteRow("cloud", "look-cloud", "removed", "pending"),
    ],
  },
  gone: {
    state: "completed",
    servers: [
      deleteRow("home", "look-home", "removed", "removed", {
        access: "removed",
      }),
      deleteRow("cloud", "look-cloud", "gone", "gone"),
    ],
  },
  waiting: {
    state: "waiting",
    wait_reason: "waiting_stack_execution",
    servers: [],
  },
  failedgone: {
    state: "failed",
    error: "workload_removal_failed",
    servers: [
      deleteRow("home", "look-home", "removed", "pending", {
        access: "removed",
      }),
      deleteRow("cloud", "look-cloud", "removed", "failed", {
        reason: "workload_removal_failed",
      }),
    ],
  },
  guardjob: {
    state: "failed",
    reason_code: "guard_update_required",
    servers: [],
    refusal: { reason_code: "guard_update_required", servers: ["cloud-edge"] },
  },
  failed: {
    state: "failed",
    error: "workload_removal_failed",
    servers: [
      deleteRow("home", "look-home", "removed", "pending", {
        access: "removed",
      }),
      deleteRow("cloud", "look-cloud", "removed", "failed", {
        reason: "workload_removal_failed",
      }),
    ],
  },
};

function lookDeleteJob(state: string) {
  const job = DELETE_JOBS[state];
  if (!job) return null;
  const { servers, refusal, ...rest } = job;
  const at = "2026-12-22T00:00:00Z";
  const id = `look-modern-delete-${state}`;
  return {
    id,
    type: "destroy",
    progress: 50,
    kit_deployment_id: id,
    target_id: id,
    created_at: at,
    updated_at: at,
    started_at: at,
    ...rest,
    result: {
      modern_teardown: { version: "homelab.modern-teardown/v1", servers },
      ...(refusal ? { destroy_admission_refusal: refusal } : {}),
    },
  };
}

// Destroy requests per scenario: failedgone's retry finds the Cloud server
// silent and asks to confirm it gone.
const deletePosts = new Map<string, number>();

function refusal(reason: string, message: string) {
  return {
    success: false,
    error: {
      code: "conflict",
      message,
      details: {
        reason_code: reason,
        retryable: false,
        servers: [
          {
            id: "look-cloud",
            name: "Cloud server",
            heartbeat_age_seconds: 900,
          },
        ],
      },
    },
  };
}

// Fills the delete dialog's name field on a deletion look page: the look
// takes clicks only. Appended to the client's stacks module while serving.
const FILL_DELETE_NAME = `
if (typeof document !== "undefined" && /[?&]look=modern-delete-/.test(location.search)) {
  let filled = false;
  new MutationObserver(() => {
    const input = document.querySelector('[data-testid="settings-delete-deployment-input"]');
    if (filled || !input || input.value) return;
    const name = document.querySelector('label[for="settings-delete-deployment-name"] span')?.textContent;
    if (!name) return;
    filled = true;
    input.value = name;
    input.dispatchEvent(new Event("input", { bubbles: true }));
  }).observe(document.documentElement, { childList: true, subtree: true });
}
`;

type Flag = { key: string; enabled: boolean } & Record<string, unknown>;
type Features = Record<string, Flag[] | undefined>;

const LINK_STATES: Record<string, Record<string, unknown>> = {
  connected: { status: "connected", reason_code: "" },
  // The Cloud server's confirmation at home (S6a2): not started, no passkey
  // at home yet, the home server waiting with the code, not approved in
  // time, approved and finishing, and joined.
  confirm: {
    status: "connected",
    reason_code: "",
    member: { state: "waiting" },
  },
  nopasskey: {
    status: "connected",
    reason_code: "",
    member: { state: "waiting", reason_code: "member_confirmation_no_passkey" },
  },
  awaiting: {
    status: "connected",
    reason_code: "",
    member: { state: "awaiting_approval", code: "3f9a-1c07-b24e-8d51" },
  },
  notapproved: {
    status: "connected",
    reason_code: "",
    member: {
      state: "waiting",
      reason_code: "member_confirmation_not_approved",
    },
  },
  // The home server did not answer, and its Guard is too old: both named.
  homeoffline: {
    status: "connected",
    reason_code: "",
    member: {
      state: "waiting",
      reason_code: "member_confirmation_server_unreachable",
      server_name: "home-box",
    },
  },
  homeguard: {
    status: "connected",
    reason_code: "",
    member: {
      state: "waiting",
      reason_code: "guard_update_required",
      server_name: "home-box",
    },
  },
  finishing: {
    status: "connected",
    reason_code: "",
    member: { state: "installed" },
  },
  joined: {
    status: "connected",
    reason_code: "",
    member: { state: "joined" },
  },
  checking: { status: "checking", reason_code: "" },
  offline: {
    status: "disconnected",
    reason_code: "server_offline",
    server_id: "look-cloud",
    server_name: "cloud-edge",
  },
  // The server state could not be read: no server is named.
  unknown: { status: "disconnected", reason_code: "server_offline" },
  handshake: {
    status: "disconnected",
    reason_code: "link_handshake_timeout",
    server_id: "look-cloud",
    server_name: "cloud-edge",
  },
  lapsed: { status: "disconnected", reason_code: "lease_lapsed" },
  rollout: {
    status: "disconnected",
    reason_code: "link_apply_required",
    server_id: "look-cloud",
    server_name: "cloud-edge",
  },
  guard: {
    status: "needs_person",
    reason_code: "guard_update_required",
    server_id: "look-cloud",
    server_name: "cloud-edge",
  },
  revoked: {
    status: "needs_person",
    reason_code: "member_revoked",
    server_id: "look-cloud",
    server_name: "cloud-edge",
  },
};

function linkScenario(referer: unknown): string | null {
  if (typeof referer !== "string") return null;
  const look = /[?&]look=modern-link-([a-z]+)/.exec(referer)?.[1];
  return look && look in LINK_STATES ? look : null;
}

function lookLinkHomelab(state: string) {
  const at = "2026-12-22T00:00:00Z";
  const id = "look-modern-link";
  return {
    homelab: {
      id: "look-homelab",
      name: "Modern",
      named: true,
      intent: "",
      created: at,
      updated: at,
      identity_authority: null,
    },
    kit_deployments: [
      {
        id,
        kit_deployment_id: id,
        homelab_id: "look-homelab",
        stackkit_id: "modern-homelab",
        name: "Modern",
        provider: "self_hosted",
        state: "running",
        status: "running",
        services: [],
        federation_link: {
          server_id: "",
          server_name: "",
          observed_at: at,
          ...LINK_STATES[state],
        },
        created_at: at,
        updated_at: at,
      },
    ],
  };
}

export function modernLook(backend: string): Plugin {
  return {
    name: "homelab-modern-founding-look",
    apply: "serve",
    transform(code, id, options) {
      if (
        options?.ssr ||
        !id.split("?", 1)[0]?.endsWith("/src/lib/api/stacks.ts")
      )
        return null;
      return { code: code + FILL_DELETE_NAME, map: null };
    },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        const [path = ""] = (req.url ?? "").split("?", 1);
        const send = (code: number, body: unknown) => {
          res.writeHead(code, {
            "Content-Type": "application/json",
            "Cache-Control": "no-store",
          });
          res.end(JSON.stringify(body));
        };
        const destroy =
          /^\/api\/v1\/stacks\/look-modern-delete-([a-z]+)\/destroy$/.exec(
            path,
          )?.[1];
        if (req.method === "POST" && destroy) {
          let body = "";
          for await (const chunk of req) body += String(chunk);
          const attempt = (deletePosts.get(destroy) ?? 0) + 1;
          deletePosts.set(destroy, attempt);
          if (destroy === "unrecorded")
            return send(
              409,
              refusal(
                "modern_cloud_apply_unrecorded",
                "the cloud server's last rollout never reported what it installed",
              ),
            );
          if (
            destroy === "failedgone" &&
            attempt > 1 &&
            !body.includes('"confirm_server_ids":["')
          )
            return send(
              409,
              refusal(
                "server_absence_confirmation_required",
                "A server of this homelab does not answer.",
              ),
            );
          if (destroy === "guard")
            return send(
              409,
              refusal(
                "guard_update_required",
                "Update Guard on the server before deleting this homelab.",
              ),
            );
          if (
            destroy === "managed" &&
            !body.includes('"server_disposition":"deleted"')
          )
            return send(409, {
              success: false,
              error: {
                code: "conflict",
                message:
                  "what this deletion does to the servers differs from what was shown; confirm again",
                details: {
                  reason_code: "server_disposition_changed",
                  retryable: false,
                  server_disposition: "deleted",
                },
              },
            });
          if (destroy === "gone" && !body.includes("confirm_server_ids"))
            return send(
              409,
              refusal(
                "server_absence_confirmation_required",
                "A server of this homelab does not answer.",
              ),
            );
          return send(202, {
            success: true,
            data: {
              success: true,
              message: "",
              job_id: `look-modern-delete-${destroy}`,
            },
          });
        }
        // The retry of a stopped first setup: no server was rented, so the
        // retry carries no lease and starts the running rollout job.
        if (
          req.method === "POST" &&
          path === `/api/v1/stacks/${ROLLOUT_STACK}/retry-rollout`
        ) {
          let body = "";
          for await (const chunk of req) body += String(chunk);
          return send(202, {
            success: true,
            data: {
              job_id: "look-modern-running",
              kit_deployment_id: ROLLOUT_STACK,
              source_job_id: "look-modern-failed",
              lease_id: "",
              server_id: "look-home",
              idempotent_replay: false,
              provider_vm_create_requested: false,
            },
          });
        }
        if (req.method !== "GET") return next();
        const linkState = linkScenario(req.headers.referer);
        // Without a journey the first-run introduction never covers the page.
        if (path.startsWith("/api/v1/onboarding/")) return send(404, {});
        if (path === "/api/v1/homelab" && linkState)
          return send(200, { success: true, data: lookLinkHomelab(linkState) });
        const scenario = deleteScenario(req.headers.referer);
        if (path === "/api/v1/stacks" && scenario) {
          const id = `look-modern-delete-${scenario}`;
          // Each page load (one per viewport) starts the scenario over.
          deletePosts.delete(scenario);
          return send(200, {
            success: true,
            data: [
              {
                id,
                kit_deployment_id: id,
                stackkit_id:
                  scenario === "basement" || scenario === "managed"
                    ? "basement-kit"
                    : "modern-homelab",
                name:
                  scenario === "basement" || scenario === "managed"
                    ? "Basement"
                    : DELETE_NAME,
                provider: "self_hosted",
                state: "running",
                services: [],
              },
            ],
          });
        }
        const deleting =
          /^\/api\/v1\/jobs\/look-modern-delete-([a-z]+)(\/stream)?$/.exec(
            path,
          );
        if (deleting) {
          const found = lookDeleteJob(deleting[1] ?? "");
          if (!found || deleting[2]) return send(404, { data: null });
          return send(200, { data: found });
        }
        // A finished setup asks for the homelab's own server: its assistant
        // still waits for the owner.
        if (
          path === "/api/v1/servers" &&
          req.url?.includes(`kit_deployment_id=${ROLLOUT_STACK}`)
        )
          return send(200, {
            data: [
              {
                ...SERVERS[1],
                capabilities: { home_names: { domain: "example.test" } },
                reach: { agent_link: { state: "awaiting_confirmation" } },
              },
            ],
          });
        if (path === "/api/v1/servers") return send(200, { data: SERVERS });
        const job = /^\/api\/v1\/jobs\/(look-modern-[a-z]+)(\/stream)?$/.exec(
          path,
        );
        if (job) {
          const found = lookRolloutJob(job[1] ?? "");
          // No progress stream: the page polls the job.
          if (!found || job[2]) return send(404, { data: null });
          return send(200, { data: found });
        }
        const one = /^\/api\/v1\/servers\/(look-[a-z-]+)$/.exec(path)?.[1];
        if (one) {
          const found = SERVERS.find((item) => item.id === one);
          return found ? send(200, { data: found }) : send(404, { data: null });
        }
        if (path !== "/api/v1/features") return next();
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
          // The dev backend is restarting: answer like a proxy that cannot reach it.
          return send(502, null);
        }
        const body = (await upstream.json().catch(() => null)) as {
          data?: Features;
        } | null;
        if (!upstream.ok || !body?.data) return send(upstream.status, body);
        let found = false;
        for (const flags of Object.values(body.data)) {
          for (const flag of flags ?? []) {
            if (flag.key === FLAG) {
              flag.enabled = true;
              found = true;
            }
          }
        }
        if (!found)
          (body.data.beta ??= []).push({
            key: FLAG,
            name: "Modern Homelab founding",
            enabled: true,
            locked: true,
            requires_consent: false,
            has_consent: false,
            risk_level: "medium",
            description: "",
            category: "beta",
          });
        return send(200, body);
      });
    },
  };
}
