// The throwaway self-hosted look for the Placement Board's move states
// (homelab/docs/APPLICATION-MOVE-UNWIND.md, section 10; platform-zfxjx0.8,
// part 8): the self-hosted edition carries no native move, so the registry
// read answers two synthetic servers whose applications show every display
// row with values the design allows. Each application also carries the move
// offer the backend makes, so only those without a shown move can be dragged.
// "Start it here again" answers 202 and remembers the started unwind in a
// cookie of that browser only, so one capture never changes another.
// With channelFenced false it answers what the registry reports on a command
// channel without the execution fence (section 5.3): no move has run, no
// server is offered, and every other server carries the refusal code.
// Serve-only; never part of a build; never proxies a write.
import type { IncomingMessage } from "node:http";
import type { Plugin } from "vite";

export const AT = "2026-12-17T00:00:00Z";
export const STACK = "look-stack";
const COOKIE = "homelab_move_look_unwound";

export type MoveStatus = {
  job_id: string;
  job_state: string;
  outcome_state?: string;
  unwind_protocol: number;
  unwind_state?: string;
  unwind_reason_code?: string;
  unwind_job_id?: string;
  unwind_job_state?: string;
  can_unwind: boolean;
};

const ended = (
  key: string,
  outcome: string,
  more: Partial<MoveStatus> = {},
): MoveStatus => ({
  job_id: `relocation-${key}`,
  job_state: "failed",
  outcome_state: outcome,
  unwind_protocol: 1,
  can_unwind: false,
  ...more,
});

export type Application = {
  name: string;
  server: "look-home" | "look-cloud";
  move?: MoveStatus;
  /** Address the application opens at, when a look gives it one. */
  url?: string;
  port?: number;
};

// One application per display row (section 10), plus one without a move on
// each server.
const APPLICATIONS: Record<string, Application> = {
  // Row 1: the move job runs; no outcome yet.
  photos: {
    name: "Immich",
    server: "look-home",
    move: {
      job_id: "relocation-photos",
      job_state: "running",
      unwind_protocol: 1,
      can_unwind: false,
    },
  },
  // Row 6: interrupted after the transfer began.
  paperless: {
    name: "Paperless-ngx",
    server: "look-home",
    move: ended("paperless", "transferring", { can_unwind: true }),
  },
  // Row 4: the destination activated; the move is not confirmed.
  jellyfin: {
    name: "Jellyfin",
    server: "look-home",
    move: ended("jellyfin", "destination_activated_unconfirmed", {
      unwind_state: "activated",
      unwind_reason_code: "destination_activated",
    }),
  },
  // Row 2: an owner's unwind runs.
  vaultwarden: {
    name: "Vaultwarden",
    server: "look-home",
    move: ended("vaultwarden", "transferring", {
      unwind_state: "stopping_destination",
      unwind_job_id: "relocation-vaultwarden-unwind-1",
      unwind_job_state: "running",
    }),
  },
  homeassistant: { name: "Home Assistant", server: "look-home" },
  // Row 6: the destination's stop is not confirmed.
  mealie: {
    name: "Mealie",
    server: "look-cloud",
    move: ended("mealie", "destination_verification_required", {
      can_unwind: true,
    }),
  },
  // Row 6: the destination stopped; the source was not resumed.
  nextcloud: {
    name: "Nextcloud",
    server: "look-cloud",
    move: ended("nextcloud", "source_resume_required", {
      unwind_state: "resuming_source",
      can_unwind: true,
    }),
  },
  // Row 5: the unwind waits for a newer StackKits release.
  audiobookshelf: {
    name: "Audiobookshelf",
    server: "look-cloud",
    move: ended("audiobookshelf", "transferring", {
      unwind_state: "retryable",
      unwind_reason_code: "stackkits_release_too_old",
      can_unwind: true,
    }),
  },
  // Row 7: the unwind was refused.
  freshrss: {
    name: "FreshRSS",
    server: "look-cloud",
    move: ended("freshrss", "destination_verification_required", {
      unwind_state: "refused",
      unwind_reason_code: "destination_journal_open",
    }),
  },
  gitea: { name: "Gitea", server: "look-cloud" },
};

export const SERVERS = {
  "look-home": { name: "Home server", role: "main", agent: "look-home-guard" },
  "look-cloud": {
    name: "Cloud server",
    role: "worker",
    agent: "look-cloud-guard",
  },
} as const;

/** The comma-separated values one cookie of this browser carries. */
export function cookieValues(req: IncomingMessage, name: string): Set<string> {
  const cookie = req.headers.cookie ?? "";
  const value = cookie
    .split(";")
    .map((part) => part.trim())
    .find((part) => part.startsWith(`${name}=`))
    ?.slice(name.length + 1);
  return new Set(
    decodeURIComponent(value ?? "")
      .split(",")
      .filter(Boolean),
  );
}

function unwoundJobs(req: IncomingMessage): Set<string> {
  return cookieValues(req, COOKIE);
}

export function shownMove(
  move: MoveStatus | undefined,
  unwound: Set<string>,
): MoveStatus | undefined {
  if (!move || !unwound.has(move.job_id)) return move;
  // As the claim leaves it: the attempt's job pending, no further offer.
  return {
    ...move,
    unwind_job_id: `${move.job_id}-unwind-1`,
    unwind_job_state: "pending",
    can_unwind: false,
  };
}

function registry(unwound: Set<string>, channelFenced: boolean) {
  return buildRegistry(APPLICATIONS, unwound, channelFenced);
}

export function buildRegistry(
  applications: Record<string, Application>,
  unwound: Set<string>,
  channelFenced = true,
) {
  const otherServer = (id: keyof typeof SERVERS) =>
    id === "look-home" ? "look-cloud" : "look-home";
  return {
    catalog: [],
    kit_deployments: [
      {
        id: STACK,
        name: "Home",
        status: "running",
        stackkit_foundation: "modern-homelab",
      },
    ],
    servers: Object.entries(SERVERS).map(([id, server]) => ({
      id,
      kit_deployment_id: STACK,
      name: server.name,
      hostname: id,
      role: server.role,
      role_label: server.role === "main" ? "Main server" : "Worker",
      worker_id: server.agent,
      status: "healthy",
      health_state: "healthy",
      last_seen: AT,
      rollout_ready: true,
    })),
    services: Object.entries(applications).map(([key, application]) => {
      const move = channelFenced
        ? shownMove(application.move, unwound)
        : undefined;
      const destination = otherServer(application.server);
      return {
        id: `look-svc-${key}`,
        name: key,
        display_name: application.name,
        application_key: key,
        type: "application",
        ...(application.port ? { port: application.port } : {}),
        ...(application.url ? { url: application.url } : {}),
        status: move ? "stopped" : "running",
        management_state: "managed",
        kit_deployment_id: STACK,
        stack_name: "Home",
        server_id: application.server,
        server_name: SERVERS[application.server].name,
        // The backend's move offer: a destination on the other server, or
        // its refusal for that server.
        move: {
          workload_ref: key,
          source_agent_id: SERVERS[application.server].agent,
          destinations: channelFenced
            ? [
                {
                  kit_deployment_id: STACK,
                  server_id: destination,
                  agent_id: SERVERS[destination].agent,
                },
              ]
            : [],
          ...(channelFenced
            ? {}
            : {
                ineligible_destinations: [
                  {
                    kit_deployment_id: STACK,
                    server_id: destination,
                    code: "command_channel_unfenced",
                    reason:
                      "This installation's StackKits command channel does not enforce the execution fence a native move needs; no application can move yet.",
                  },
                ],
              }),
        },
        ...(move ? { move_status: move } : {}),
      };
    }),
  };
}

const UNWIND_PATH =
  /^\/api\/v1\/stacks\/look-stack\/relocations\/(relocation-[a-z]+)\/unwind$/;

export function moveLook(channelFenced = true): Plugin {
  return {
    name: "homelab-move-look",
    apply: "serve",
    configureServer(server) {
      server.middlewares.use((req, res, next) => {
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
        const unwound = unwoundJobs(req);
        if (path === "/api/v1/registry/services" && req.method === "GET") {
          return send(200, { data: registry(unwound, channelFenced) });
        }
        const jobId = UNWIND_PATH.exec(path)?.[1];
        if (!jobId || req.method !== "POST") return next();
        const move = shownMove(
          Object.values(APPLICATIONS).find(
            (application) => application.move?.job_id === jobId,
          )?.move,
          unwound,
        );
        if (!move) return send(404, { error: { code: "not_found" } });
        if (!move.can_unwind) {
          return send(409, {
            error: {
              code: "conflict",
              message:
                "The application is already being started on its source again",
              details: { reason_code: "unwind_running" },
            },
          });
        }
        unwound.add(jobId);
        return send(
          202,
          { data: { unwind_job_id: `${jobId}-unwind-1`, epoch: 1 } },
          {
            "Set-Cookie": `${COOKIE}=${encodeURIComponent([...unwound].join(","))}; Path=/; SameSite=Lax`,
          },
        );
      });
    },
  };
}
