// The throwaway self-hosted look for a populated Modern Homelab: one StackKit
// deployment with two servers, one at home and one in the cloud. The self-
// hosted edition has no such data, so the reads of the Dashboard, People &
// devices (/actors) and the Services page's Placement Board answer synthetic
// values, all consistent with the registry of the move look (same deployment,
// same servers, same applications).
//
// kombify Connect and the Gateway's edge devices are read cross-origin with an
// Auth0 token a local build never has. This plugin therefore also rewrites two
// client modules while they are served (never on disk): the token stub and the
// two Gateway URLs of connectDevices.ts and edgeDevices.ts, so the reads reach
// this server instead. A missing anchor warns; the devices then read as
// unavailable, as they do without this look.
//
// The only POSTs answered are the start of a move, the owner's recovery setup,
// the read of a server's backups, a rollout retry and — on a page opened with
// `?look=modern-unfinished` — the refusal of a new change while the last one
// is unfinished (`?look=no-plan` shows a page to an account without a kombify
// plan, as the hosted service does); the first two are remembered in a cookie of that browser, so one capture never
// changes another. The recovery envelope is sealed for real, with an invented
// key and code. Set the cookie `homelab_look_recovery` to `write`,
// `acknowledge`, `confirmed` or `step-up` for the other states. Open a page
// with `?failure=deletion` to see a managed server the provider has not deleted
// yet, with `?failure=backup-copy` to see a nightly backup whose copy to the
// other location failed, with `?failure=repair` to see an application Homelab could not repair
// and whose restart is refused by a fault on kombify's side, with
// `?failure=plan-changed` to see a restart the server refuses because the
// homelab was changed after the approval, or with
// `?failure=stopped-change` to see the dashboard of a Modern Homelab whose
// last change stopped on the home server (no rented server to retry on), with
// `?failure=server-elsewhere` or `?failure=server-unassigned` to see it while
// no server is assigned to the homelab, or the
// page that configures an app (`/stacks/look-stack/use-cases/configure`) with
// `?failure=server-busy` or `?failure=server-stayed-busy` to see its change
// wait for the server's backup, or not start because that took too long. The
// cloud server's
// page (`/stacks/look-stack/servers/look-cloud`) shows saved settings its
// release no longer accepts, as a self-hosted Homelab answers: with
// `?failure=settings` and a correction only the server itself can take, with
// `?failure=settings-choice` and one the owner can accept here for two pages,
// with `?failure=settings-running` and one the server is working on, with
// `?failure=settings-failed` and one the server did not take over, with
// `?failure=settings-not-applied` and a set-up Homelab has no applied StackSpec
// of (the stack is not running, so "Repeat the set-up" is offered), with
// `?failure=settings-unsupported` and one the release does not take,
// with `?failure=settings-unverified` and one the release could not be asked
// about, before the server sent its first recovery report, with
// `?failure=settings-reported` reported by the server alone.
// Open the Dashboard with `?home=<state>` (see homeRestore below) to see a
// homelab whose managed server is gone, on its way back or back. Open a server with
// `?copykey=` and `kombify`, `recovery`, `old`, `to-owner`, `failed`, `owner`,
// `to-kombify`, `step-up` or `step-up-file` to see who holds the key to the
// backup in another location. Open `/services/look-app-vaultwarden` with
// `?restart=running`, `starting`, `broken` or `silent` and restart the
// application to see it come up, keep starting, fail, or its server send no
// report after the restart. Open `/services/look-app-mealie` or
// `/services?service=look-svc-mealie` with `?dbmove=start` and switch its
// database to see the move run and succeed, with `?dbmove=failed` to see it
// return by itself, and with `?dbmove=running`, `open` or `stuck` to see a move
// that was started earlier: it still runs, waits for the owner, or did not get
// back to the old version. Without the parameter the page keeps its state, as
// after a reload. Open the Security page of the home server or the page of
// Vaultwarden (`?tab=activity`) with `?update=` and `offered`, `returned`,
// `returned-data`, `unfinished`, `unconfirmed`, `unchanged`, `job-lost` or `job-refused` to see how the
// update of the home's software is described, or `app-not-started`,
// `app-returned` and `app-returned-only` for the update of the app.
// Serve-only; never part of a build; never proxies a write.
import type { IncomingMessage, ServerResponse } from "node:http";
import type { Plugin } from "vite";
import type { HomelabView } from "../src/lib/api/homelab.js";
import type {
  HomelabIdentityStatus,
  HomelabOwnerActivation,
} from "../src/lib/api/homelabIdentity.js";
import type { CopyKey } from "../src/lib/api/copyKey.js";
import type { ConnectDevice } from "../src/lib/api/connectDevices.js";
import type { EdgeDevice } from "../src/lib/api/edgeDevices.js";
import type { HomeRestore } from "../src/lib/api/homeRestore.js";
import type { CanonicalServer } from "../src/lib/api/registry.js";
import type {
  CanonicalService,
  ServiceApplication,
} from "../src/lib/api/services.js";
import type {
  KitDeployment,
  PrivilegedRouteDecision,
  StackOperationServer,
  StackOperationService,
  StackOperationsPayload,
} from "../src/lib/api/stacks.js";
import {
  AT,
  SERVERS,
  STACK,
  buildRegistry,
  cookieValues,
  type Application,
} from "./move-look.js";

const MOVED_COOKIE = "homelab_look_moved";
export const RECOVERY_COOKIE = "homelab_look_recovery";
const FAILURE_COOKIE = "homelab_look_failure";
const HOME_COOKIE = "homelab_look_home";
const COPY_KEY_COOKIE = "homelab_look_copy_key";
const RESTART_COOKIE = "homelab_look_restart";
const UPDATE_COOKIE = "homelab_look_update";
const RELEASE_UPDATES: Record<string, string | undefined> = {
  returned: "returned",
  "returned-data": "returned_with_data",
  unfinished: "unfinished",
  unconfirmed: undefined,
  unchanged: "unchanged",
};
// An update Homelab started whose job ended without a recorded outcome.
const RELEASE_JOBS: Record<string, string> = {
  "job-lost": "stackkits_upgrade_unfinished",
  "job-refused": "stackkits_upgrade_service_stopped",
};
const APP_UPDATES: Record<string, Record<string, string>> = {
  "app-busy": { result: "refused", reason_code: "server_busy" },
  "app-not-reached": { result: "refused", reason_code: "update_not_dispatched" },
  "app-not-started": {
    result: "refused",
    reason_code: "checkpoint_failed",
    operation_state: "abandoned",
  },
  "app-returned": {
    result: "rolled_back",
    reason_code: "verify_failed",
    operation_state: "finalized",
  },
  "app-returned-only": { result: "rolled_back", reason_code: "verify_failed" },
};
const DATABASE_COOKIE = "homelab_look_database";
const COPY_KEY_STATES = [
  "kombify",
  "recovery",
  "old",
  "to-owner",
  "failed",
  "owner",
  "owner-access",
  "former-key",
  "earlier",
  "first-copy",
  "to-kombify",
  "step-up",
  "step-up-file",
];
const HOME = "look-home";
const CLOUD = "look-cloud";

type ServerId = typeof HOME | typeof CLOUD;

const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;

// ---------------------------------------------------------------------------
// Applications: four at home, three in the cloud. Every one carries the move
// offer of the registry builder, so each can be dragged to the other server.
// ---------------------------------------------------------------------------

// Saved settings the current release refuses, and their correction, for the
// cloud server.
const storedSpec = {
  apiVersion: "stackkit/v2alpha2",
  kind: "StackSpec",
  metadata: { name: "look" },
  kit: { slug: "cloud-kit" },
  access: {
    "cloud-public-admin": {
      authentication: "human+device",
      enrolledDeviceRequired: true,
      exposure: "public",
      ownerStepUpRequired: true,
      privilege: "admin",
    },
  },
  routes: {
    "cloud-hub-public": {
      accessPolicyRef: "cloud-public-admin",
      host: "base.example.com",
    },
  },
};

// The same with a choice, as a server at home has it.
const storedChoiceSpec = {
  ...storedSpec,
  kit: { slug: "basement-kit" },
  access: {
    ...storedSpec.access,
    "public-vault": {
      ...storedSpec.access["cloud-public-admin"],
      privilege: "vault",
    },
  },
  routes: {
    ...storedSpec.routes,
    vault: { accessPolicyRef: "public-vault", host: "vault.example.com" },
  },
};

function choiceOption(
  choice: "local-only" | "keep-remote",
): PrivilegedRouteDecision["options"][number] {
  const { access, routes } = storedChoiceSpec;
  const settled =
    choice === "local-only"
      ? { exposure: "local-only" }
      : { ownerRemoteOptIn: true };
  return {
    choice,
    candidate_spec: {
      ...storedChoiceSpec,
      access: Object.fromEntries(
        Object.entries(access).map(([ref, policy]) => [
          ref,
          { ...policy, ...settled },
        ]),
      ),
    },
    notices: Object.keys(access).map((ref) => ({
      access_policy_ref: ref,
      choice,
      routes: Object.entries(routes)
        .filter(([, route]) => route.accessPolicyRef === ref)
        .map(([route_ref, route]) => ({ route_ref, host: route.host })),
      ends_outside_reach: choice === "local-only",
      summary: "",
    })),
    fresh_second_factor: choice === "keep-remote",
    changes: [],
    correction: choice === "keep-remote" ? "on_server" : "ready",
  };
}

function refusedSettings(failure: Set<string>) {
  if (failure.has("settings-reported")) return { stack_spec: storedSpec };
  const attempt = failure.has("settings-running")
    ? "running"
    : failure.has("settings-failed")
      ? "failed"
      : undefined;
  if (attempt || failure.has("settings-choice")) {
    return {
      privileged_route_decision: {
        access_policy_refs: Object.keys(storedChoiceSpec.access),
        refused_fields: Object.keys(storedChoiceSpec.access).map(
          (ref) => `access.${ref}.exposure`,
        ),
        options: [choiceOption("local-only"), choiceOption("keep-remote")],
        ...(attempt ? { attempt } : {}),
      } satisfies PrivilegedRouteDecision,
      stack_spec: storedChoiceSpec,
    };
  }
  const correction = failure.has("settings")
    ? "on_server"
    : failure.has("settings-not-applied")
      ? "not_applied"
      : failure.has("settings-unsupported")
        ? "not_supported"
        : failure.has("settings-unverified")
          ? "unverified"
          : undefined;
  if (!correction) return {};
  const admin = storedSpec.access["cloud-public-admin"];
  const decision: PrivilegedRouteDecision = {
    access_policy_refs: ["cloud-public-admin"],
    refused_fields: ["access.cloud-public-admin.exposure"],
    options: [
      {
        choice: "keep-remote",
        candidate_spec: {
          ...storedSpec,
          access: {
            "cloud-public-admin": { ...admin, ownerRemoteOptIn: true },
          },
        },
        notices: [
          {
            access_policy_ref: "cloud-public-admin",
            choice: "keep-remote",
            routes: [
              { route_ref: "cloud-hub-public", host: "base.example.com" },
            ],
            ends_outside_reach: false,
            summary: "",
          },
        ],
        fresh_second_factor: true,
        changes: [
          {
            field: "access.cloud-public-admin.ownerRemoteOptIn",
            proposed: true,
          },
        ],
        correction,
      },
    ],
  };
  if (failure.has("settings-unsupported")) {
    decision.refused_fields?.push(
      "install.platform.setupPolicy.applicationDefault",
    );
    decision.options[0]?.changes?.push(
      { field: "install.bootstrapLevel", proposed: "identity" },
      {
        field: "install.platform.setupPolicy.applicationDefault",
        stored: "on-demand",
      },
    );
  }
  return { privileged_route_decision: decision, stack_spec: storedSpec };
}

type Look = Application & { category: string; version: string };

const APPLICATIONS: Record<string, Look> = {
  immich: {
    name: "Immich",
    server: HOME,
    port: 2283,
    url: "https://photos.home.example.com",
    category: "media",
    version: "v1.131.0",
  },
  jellyfin: {
    name: "Jellyfin",
    server: HOME,
    port: 8096,
    url: "https://media.home.example.com",
    category: "media",
    version: "10.10.7",
  },
  homeassistant: {
    name: "Home Assistant",
    server: HOME,
    port: 8123,
    url: "https://home.home.example.com",
    category: "home-automation",
    version: "2026.12.1",
  },
  vaultwarden: {
    name: "Vaultwarden",
    server: HOME,
    port: 8080,
    url: "https://vault.home.example.com",
    category: "security",
    version: "1.33.2",
  },
  nextcloud: {
    name: "Nextcloud",
    server: CLOUD,
    port: 8081,
    url: "https://files.cloud.example.com",
    category: "productivity",
    version: "31.0.4",
  },
  mealie: {
    name: "Mealie",
    server: CLOUD,
    port: 9925,
    url: "https://recipes.cloud.example.com",
    category: "productivity",
    version: "2.4.1",
  },
  gitea: {
    name: "Gitea",
    server: CLOUD,
    port: 3000,
    url: "https://git.cloud.example.com",
    category: "development",
    version: "1.23.3",
  },
};

/** The applications as the registry shows them: a started move is running. */
function shownApplications(moved: Set<string>): Record<string, Application> {
  return Object.fromEntries(
    Object.entries(APPLICATIONS).map(([key, application]) => [
      key,
      moved.has(key)
        ? {
            ...application,
            move: {
              job_id: `relocation-${key}`,
              job_state: "running",
              unwind_protocol: 1,
              can_unwind: false,
            },
          }
        : application,
    ]),
  );
}

// ---------------------------------------------------------------------------
// Servers and the deployment
// ---------------------------------------------------------------------------

const FACTS = {
  [HOME]: {
    ip: "192.168.178.20",
    cpu: 31,
    memory: 44,
    disk: 58,
    ramMb: 16384,
    diskGb: 1000,
    cores: 8,
    environment: "local" as const,
    region: undefined,
  },
  [CLOUD]: {
    ip: "203.0.113.20",
    cpu: 18,
    memory: 52,
    disk: 36,
    ramMb: 8192,
    diskGb: 160,
    cores: 4,
    environment: "cloud" as const,
    region: "eu-central",
  },
};

const metric = (value: number) => ({
  status: "ok" as const,
  value,
  unit: "percent",
});

/** The product's rule: a server with an application that is down is not healthy. */
const shownHealth = (id: ServerId) =>
  APPLICATIONS.homeassistant!.server === id ? "degraded" : "healthy";

function canonicalServer(id: ServerId): CanonicalServer {
  const facts = FACTS[id];
  return {
    id,
    node_id: id,
    kit_deployment_id: STACK,
    node_role: SERVERS[id].role,
    name: SERVERS[id].name,
    worker_id: SERVERS[id].agent,
    lifecycle: { state: "active", desired_state: "active" },
    connection: {
      state: "connected",
      changed_at: AT,
      last_heartbeat_at: ago(MINUTE),
    },
    health: {
      state: shownHealth(id),
      observed_at: ago(MINUTE),
      ...(shownHealth(id) === "degraded"
        ? { reason_code: "application_down" }
        : {}),
    },
    channels: [],
    inventory_revision: 1,
    provider: {},
    environment_class: facts.environment,
    offering:
      facts.environment === "local" ? "self_owned_device" : "external_vps",
    target_evidence: { freshness: { state: "unknown" } },
    mutations_allowed: true,
    public_address_ready: facts.environment === "cloud",
    allowed_actions: ["connect"],
    stack_actions: ["backup_status"],
    // The home is used only at home, and this device was not set up for it.
    ...(id === HOME
      ? {
          capabilities: {
            home_names: {
              domain: "lab.home",
              address: facts.ip,
              sign_in_host: "h0123456789abcdef01234567.kombifyid.com",
              ca_sha256: "5a".repeat(32),
            },
          } as CanonicalServer["capabilities"],
        }
      : {}),
    created_at: AT,
    updated_at: AT,
  };
}

function operationServer(id: ServerId): StackOperationServer {
  const facts = FACTS[id];
  return {
    id,
    server_id: id,
    hostname: id,
    role: SERVERS[id].role,
    status: "healthy",
    assignment: "stack",
    kit_deployment_id: STACK,
    agent_id: SERVERS[id].agent,
    ip: facts.ip,
    os: "Ubuntu",
    os_version: "26.04",
    arch: "amd64",
    stackkit: {
      name: "Modern Homelab",
      catalog_ref: "modern-homelab",
      mode: "advanced",
      state: "applied",
      sources: ["manifest"],
    },
    last_seen: ago(MINUTE),
    approved: true,
    approved_at: AT,
    precheck_state: "passed",
    source: "worker-registry",
    capabilities: {
      cpu_cores: facts.cores,
      ram_mb: facts.ramMb,
      disk_gb: facts.diskGb,
      docker_version: "28.0.4",
      agent_version: "0.9.0",
      stackkit_manifest_observed: true,
      service_discovery_observed: true,
      ...(facts.region ? { region: facts.region } : {}),
    },
    health: {
      state: shownHealth(id),
      source: "agent",
      cpu_percent: metric(facts.cpu),
      memory_percent: metric(facts.memory),
      disk_percent: metric(facts.disk),
      uptime_seconds: { status: "ok", value: 9 * DAY, unit: "seconds" },
      updated_at: ago(MINUTE),
    },
  };
}

function kitDeployment(): KitDeployment {
  return {
    id: STACK,
    kit_deployment_id: STACK,
    homelab_id: "look-homelab",
    stackkit_id: "modern-homelab",
    name: "Home",
    provider: "self-hosted",
    state: "running",
    status: "running",
    home_runs: true,
    services: Object.keys(APPLICATIONS),
    desired_workloads: Object.keys(APPLICATIONS).map((id) => ({ id })),
    server_mode: "multi",
    server_provisioning_mode: "self-owned",
    created_at: AT,
    updated_at: AT,
  };
}

function homelabView(): HomelabView {
  return {
    homelab: {
      id: "look-homelab",
      name: "Alex and Sam's homelab",
      named: true,
      intent: {},
      created: AT,
      updated: AT,
      identity_authority: {
        state: "current",
        server_id: HOME,
        kit_deployment_id: STACK,
        identity_origin: {
          name: "home",
          host: "id.home.example.com",
          source: "own-domain",
          certificates: "publicly-trusted",
        },
        observed_at: ago(HOUR),
      },
    },
    kit_deployments: [kitDeployment()],
  };
}

// ---------------------------------------------------------------------------
// Services
// ---------------------------------------------------------------------------

const catalogOf = (key: string, name: string, category: string) => ({
  id: key,
  display_name: name,
  category,
});

/**
 * What each application shows in its detail sheet: the actions the control
 * plane grants, an update, a fault, a missing address, a locked one, the
 * guide and vendor links, and a last backup.
 */
const SHEET_STATES: Record<string, Partial<CanonicalService>> = {
  // Everything granted, an update, links, downloads, a last backup, a terminal.
  immich: {
    allowed_actions: [
      "stop",
      "restart",
      "logs",
      "update",
      "backup",
      "restore",
      "freeze",
    ],
    version: {
      current: "v1.131.0",
      latest: "v1.132.0",
      update_available: true,
      update_mode: "stackkit_upgrade",
      tested: true,
      release_notes_url: "https://github.com/immich-app/immich/releases",
    },
    catalog: {
      id: "immich",
      display_name: "Immich",
      category: "media",
      guide_url: "https://docs.kombify.io/guides/immich",
      vendor: {
        name: "Immich",
        website: "https://immich.app",
        docs: "https://immich.app/docs",
        support: [],
      },
      clients: [
        {
          platform: "android",
          kind: "store",
          url: "https://play.google.com/store/apps/details?id=app.alextran.immich",
        },
        {
          platform: "ios",
          kind: "store",
          url: "https://apps.apple.com/app/immich/id1613945652",
        },
      ],
    } as CanonicalService["catalog"],
    provenance: {
      last_backup_at: new Date(Date.now() - 5 * HOUR).toISOString(),
    },
  },
  // An application update with kombify's recommendation: the newest version is
  // too new, an older one has settled, and a major version is announced.
  mealie: {
    allowed_actions: ["stop", "restart", "logs", "update", "backup", "freeze"],
    version: {
      current: "3.1.3",
      source: "image_tag",
      image: "ghcr.io/mealie-recipes/mealie:3.1.3",
      latest: "3.5.1",
      latest_digest: `sha256:${"b".repeat(64)}`,
      update_available: true,
      update_mode: "application_update",
      update_setting: "ask",
      evidence_status: "verified",
      observed_at: new Date(Date.now() - 6 * HOUR).toISOString(),
      tested: false,
      release_notes_url:
        "https://github.com/mealie-recipes/mealie/releases/tag/v3.5.1",
      recommendation: {
        verdict: "recommended",
        reason: "settled",
        step: "minor",
        available_since: new Date(Date.now() - 34 * 24 * HOUR).toISOString(),
      },
      newer_versions: [
        {
          version: "4.0.0",
          tested: false,
          release_notes_url:
            "https://github.com/mealie-recipes/mealie/releases/tag/v4.0.0",
          recommendation: {
            verdict: "wait",
            reason: "major",
            step: "major",
            available_since: new Date(Date.now() - 9 * 24 * HOUR).toISOString(),
          },
        },
        {
          version: "3.6.3",
          digest: `sha256:${"a".repeat(64)}`,
          tested: false,
          release_notes_url:
            "https://github.com/mealie-recipes/mealie/releases/tag/v3.6.3",
          recommendation: {
            verdict: "wait",
            reason: "too_new",
            step: "minor",
            available_since: new Date(Date.now() - 24 * HOUR).toISOString(),
            settled_at: new Date(Date.now() + 13 * 24 * HOUR).toISOString(),
          },
        },
        {
          version: "3.5.1",
          digest: `sha256:${"b".repeat(64)}`,
          tested: false,
          release_notes_url:
            "https://github.com/mealie-recipes/mealie/releases/tag/v3.5.1",
          recommendation: {
            verdict: "recommended",
            reason: "settled",
            step: "minor",
            available_since: new Date(
              Date.now() - 34 * 24 * HOUR,
            ).toISOString(),
          },
        },
      ],
    },
  },
  // Stopped on purpose: Start is granted, Stop and the terminal say why not.
  jellyfin: {
    desired_state: "stopped",
    observed_state: "stopped",
    health: { state: "unknown", observed_at: ago(MINUTE) },
    allowed_actions: ["start", "logs", "backup", "freeze"],
  },
  // Faulted: restore and restart are the fitting fixes. Automatic repair was
  // refused, and the service page says why.
  homeassistant: {
    observed_state: "error",
    health: {
      state: "unhealthy",
      observed_at: ago(MINUTE),
      repair_refusal: "permission",
    },
    allowed_actions: ["stop", "restart", "logs", "backup", "restore", "freeze"],
    provenance: {
      last_backup_at: new Date(Date.now() - 26 * HOUR).toISOString(),
    },
  },
  // A newer version its home cannot install before its own update.
  vaultwarden: {
    allowed_actions: ["stop", "restart", "logs", "backup", "freeze"],
    version: {
      current: "1.33.2",
      source: "image_tag",
      image: "ghcr.io/dani-garcia/vaultwarden:1.33.2",
      latest: "1.34.3",
      update_available: false,
      update_mode: "unavailable",
      reason_code: "stackkits_release_too_old",
      evidence_status: "verified",
      observed_at: new Date(Date.now() - 6 * HOUR).toISOString(),
    },
  },
  // No address recorded.
  nextcloud: {
    access: {},
    allowed_actions: ["stop", "restart", "logs", "freeze"],
  },
  // Locked by the owner: everything that changes it says so.
  gitea: {
    mutation_lock: {
      state: "locked",
      actor: "alex",
      changed_at: new Date(Date.now() - 2 * HOUR).toISOString(),
    },
    allowed_actions: ["unfreeze", "logs"],
  },
};

function managedService(key: string, moved: Set<string>): CanonicalService {
  const application = APPLICATIONS[key]!;
  const running = !moved.has(key);
  return {
    ...baseManagedService(key, application, running),
    ...SHEET_STATES[key],
  };
}

function baseManagedService(
  key: string,
  application: Look,
  running: boolean,
): CanonicalService {
  return {
    id: `look-svc-${key}`,
    kit_deployment_id: STACK,
    server_id: application.server,
    target_kind: "server",
    placement: {
      observed_at: ago(MINUTE),
      freshness: { state: "recorded", age_seconds: 60 },
    },
    service_key: key,
    service_instance: key,
    name: key,
    application_key: key,
    application_display_name: application.name,
    role: "application",
    lifecycle: "running",
    internal_address: `http://${key}:${application.port}`,
    management_state: "managed",
    desired_state: "running",
    observed_state: running ? "running" : "stopped",
    health: {
      state: running ? "healthy" : "unknown",
      observed_at: ago(MINUTE),
    },
    catalog: catalogOf(key, application.name, application.category),
    // What a home answers whose StackKits release Homelab cannot compare.
    version: {
      current: application.version,
      source: "image_tag",
      update_available: false,
      update_mode: "unavailable",
      reason_code: "compiler_release_unknown",
    },
    placement_class: application.server === HOME ? "local" : "cloud",
    access: { url: application.url, mode: "direct" },
    runtime_identity: { container_name: key },
    terminal:
      application.server === HOME
        ? { available: true, reason: "" }
        : { available: false, reason: "turned_off" },
    allowed_actions: ["stop", "restart", "logs", "backup", "freeze"],
    inventory_revision: 1,
    source: "stackkit",
    provenance: {},
    created_at: AT,
    updated_at: AT,
  };
}

/**
 * Containers outside the homelab ("Add to my homelab"): the first can be added,
 * the second names why it cannot yet.
 */
function observedServices(): CanonicalService[] {
  const observed = (
    key: string,
    name: string,
    server: ServerId,
    adoptable: boolean,
  ): CanonicalService => ({
    id: `look-svc-${key}`,
    kit_deployment_id: STACK,
    server_id: server,
    target_kind: "server",
    placement: {
      observed_at: ago(MINUTE),
      freshness: { state: "recorded", age_seconds: 60 },
    },
    service_key: key,
    service_instance: key,
    name: key,
    application_key: key,
    application_display_name: name,
    role: "application",
    management_state: "observed",
    desired_state: "running",
    observed_state: "running",
    health: { state: "healthy", observed_at: ago(MINUTE) },
    catalog: catalogOf(key, name, "network"),
    placement_class: server === HOME ? "local" : "cloud",
    access: {},
    allowed_actions: adoptable ? ["adopt"] : [],
    adoption: adoptable
      ? {
          preview_available: true,
          execution_available: true,
          release_available: false,
          stack_it: {
            available: true,
            restore_available: false,
            release_original_available: false,
          },
        }
      : {
          preview_available: false,
          execution_available: false,
          release_available: false,
          reason_code: "profile_not_supported",
        },
    inventory_revision: 1,
    source: "discovery",
    provenance: {},
    created_at: AT,
    updated_at: AT,
  });
  return [
    observed("pihole", "Pi-hole", HOME, true),
    observed("uptime-kuma", "Uptime Kuma", CLOUD, false),
  ];
}

const DATABASE_SERVICE = "look-svc-mealie-postgres";
const DATABASE_MOVE_MS = 8_000;
const DATABASE_OPERATION = "release.mealie.20261223T090000Z";
const DATABASE_STATES = ["start", "failed", "running", "open", "stuck"];

/** The database move of one browser: how it ends, its last step and when. */
interface LookDatabaseMove {
  mode: string;
  step: string;
  at: number;
}

const databaseCookie = (move: LookDatabaseMove) =>
  `${DATABASE_COOKIE}=${move.mode}.${move.step}.${move.at}; Path=/; SameSite=Lax`;

function lookDatabaseMove(req: IncomingMessage): LookDatabaseMove {
  const [mode = "start", step = "", at = "0"] = (
    [...cookieValues(req, DATABASE_COOKIE)][0] ?? ""
  ).split(".");
  return { mode: mode || "start", step, at: Number(at) };
}

/** A move that was started before the page opened, or none yet. */
function openedDatabaseMove(mode: string): LookDatabaseMove {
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
function databaseJobs(move: LookDatabaseMove) {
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
function mealieDatabase(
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

function canonicalServices(
  moved: Set<string>,
  database = openedDatabaseMove("start"),
): CanonicalService[] {
  return [
    ...Object.keys(APPLICATIONS).map((key) => managedService(key, moved)),
    mealieDatabase(database, moved),
    ...observedServices(),
    ...hostUnits(),
  ];
}

/** Units of the home server's operating system; one of them failed. */
function hostUnits(): CanonicalService[] {
  return [
    "containerd",
    "cron",
    "docker",
    "fail2ban",
    "homelab-agent",
    "networkd-dispatcher",
    "ssh",
    "systemd-journald",
    "systemd-networkd",
    "systemd-resolved",
    "systemd-timesyncd",
    "unattended-upgrades",
  ].map((unit) => {
    const failed = unit === "fail2ban";
    return {
      ...observedServices()[0]!,
      id: `look-unit-${unit}`,
      service_key: `systemd/${unit}`,
      service_instance: "default",
      name: unit,
      application_key: "system",
      application_display_name: "System Services",
      role: "component",
      observed_state: failed ? "error" : "running",
      health: { state: "unknown", observed_at: ago(MINUTE) },
      catalog: undefined,
      allowed_actions: [],
      adoption: undefined,
    };
  });
}

/**
 * The registry lists every row of a home: the applications, the database that
 * belongs to one of them, and the units of the operating system.
 */
function registryView(moved: Set<string>) {
  const registry = buildRegistry(shownApplications(moved), new Set());
  const mealie = registry.services.find(
    (item) => item.id === "look-svc-mealie",
  );
  return {
    ...registry,
    services: [
      ...registry.services,
      ...(mealie
        ? [
            {
              ...mealie,
              id: DATABASE_SERVICE,
              name: "mealie-postgres",
              display_name: "Mealie",
              url: undefined,
              port: undefined,
            },
          ]
        : []),
      ...hostUnits().map((unit) => ({
        id: unit.id,
        name: unit.name,
        display_name: unit.name,
        application_key: unit.application_key,
        type: "system",
        status: unit.observed_state,
        management_state: unit.management_state,
        kit_deployment_id: STACK,
        stack_name: "Home",
        server_id: HOME,
        server_name: SERVERS[HOME].name,
      })),
    ],
  };
}

/** Home Assistant and its database after every automatic repair failed. */
function unrepaired(component: CanonicalService): CanonicalService[] {
  const failed: CanonicalService = {
    ...component,
    health: { ...component.health, repair_refusal: "failed" },
  };
  return [
    failed,
    {
      ...failed,
      id: `${component.id}-db`,
      name: `${component.name}-db`,
      service_key: `${component.service_key}-db`,
      role: "database",
    },
  ];
}

const RESTART_SERVICE = "look-svc-vaultwarden";
const RESTART_CARD = "look-restart";
const RESTART_RUNS_MS = 4_000;
const RESTART_SETTLES_MS = 14_000;

/** The restart of one browser: how it ends and when it was asked for. */
function lookRestart(req: IncomingMessage) {
  const [mode = "", at = "0"] = (
    [...cookieValues(req, RESTART_COOKIE)][0] ?? ""
  ).split(".");
  return Number(at) > 0 ? { mode, at: Number(at) } : undefined;
}

const restartCard = ({ mode, at }: { mode: string; at: number }) => ({
  id: RESTART_CARD,
  status: Date.now() - at < RESTART_RUNS_MS ? "executing" : "completed",
  created_at: new Date(at).toISOString(),
  updated_at: new Date(at + RESTART_RUNS_MS).toISOString(),
  ...(mode !== "silent" && Date.now() - at >= RESTART_RUNS_MS
    ? { server_reported: true }
    : {}),
});

/**
 * Vaultwarden as the server reports it around a restart: its address and its
 * container are two components, and the router serves the address only once the
 * container is healthy.
 */
function restartedApplication(
  application: ServiceApplication,
  restart: { mode: string; at: number },
): ServiceApplication {
  const silent = restart.mode === "silent";
  const elapsed = Date.now() - restart.at;
  const state =
    silent || elapsed < RESTART_RUNS_MS
      ? "healthy"
      : elapsed < RESTART_SETTLES_MS || restart.mode === "starting"
        ? "starting"
        : restart.mode === "broken"
          ? "unhealthy"
          : "healthy";
  const address = application.components[0]!;
  const health = {
    state,
    observed_at: new Date(silent ? restart.at : Date.now()).toISOString(),
  };
  const internal = address.internal_address ?? "";
  return {
    ...application,
    status: state === "unhealthy" ? "degraded" : state,
    access:
      state === "unhealthy"
        ? {
            kind: "internal",
            address: internal,
            reason: "internal_address_only",
          }
        : application.access,
    components: [
      { ...address, health, inventory_revision: 2 },
      {
        ...address,
        id: `${RESTART_SERVICE}-container`,
        service_key: "vaultwarden-container",
        health,
        access: {},
        allowed_actions: [],
        inventory_revision: 2,
      },
    ],
    observed_at: health.observed_at,
  };
}

function serviceApplications(
  moved: Set<string>,
  repairFailed = false,
  database = openedDatabaseMove("start"),
): ServiceApplication[] {
  return Object.keys(APPLICATIONS).map((key) => {
    const component = managedService(key, moved);
    const application = APPLICATIONS[key]!;
    return {
      application_id: `look-app-${key}`,
      kit_deployment_id: STACK,
      server_id: application.server,
      application_key: key,
      display_name: application.name,
      status: component.observed_state,
      access: {
        kind: "public",
        address: application.url,
        open_url: application.url,
      },
      components:
        repairFailed && key === "homeassistant"
          ? unrepaired(component)
          : key === "mealie"
            ? [component, mealieDatabase(database, moved)]
            : [component],
      observed_at: ago(MINUTE),
      system: false,
      provenance: {},
      allowed_actions: component.allowed_actions,
      catalog: component.catalog,
      version: component.version,
      placement_class: component.placement_class,
    };
  });
}

function operationServices(moved: Set<string>): StackOperationService[] {
  return Object.entries(APPLICATIONS).map(([key, application]) => ({
    id: `look-svc-${key}`,
    name: key,
    display_name: application.name,
    type: "application",
    status: moved.has(key) ? "stopped" : "running",
    url: application.url,
    port: application.port,
    target_server: SERVERS[application.server].name,
    target_server_id: application.server,
    desired_state: "running",
    observed_state: moved.has(key) ? "stopped" : "running",
    allowed_actions: ["stop", "restart"],
  }));
}

/** A managed server whose provider has not carried out the deletion yet. */
const DELETION_PENDING = {
  job_id: "job-look-deletion",
  lease_id: "lease-look",
  type: "destroy",
  state: "failed",
  error:
    "provider-control decommission attempts are exhausted: lease lease-look exhausted 4 decommission attempts within 24h0m0s without proving provider absence; last reason: provider.timeout; Homelab sends the deletion again by itself",
  diagnostics_available: false,
};

/**
 * A change of the Modern Homelab that stopped on the home server: a failed
 * deploy, no rented server (no lease), so the retry is "Restart rollout".
 */
const STOPPED_CHANGE = {
  job_id: "job-look-stopped-change",
  kit_deployment_id: STACK,
  kit_deployment_name: "Home",
  type: "deploy",
  state: "failed",
  step: "cloud_apply",
  message:
    "StackKits rollout failed: the setup stopped responding and was ended.",
  error:
    "stackkit_apply_stalled: StackKits rollout failed before both servers had the change",
  server_id: HOME,
  agent_id: SERVERS[HOME].agent,
  retryable: true,
  diagnostics_available: false,
  created_at: ago(2 * HOUR),
  updated_at: ago(2 * HOUR),
};

/** The nightly backup finished on the server, its copy to the other place not. */
const BACKUP_COPY = {
  job_id: "job-look-backup-copy",
  kit_deployment_id: STACK,
  kit_deployment_name: "Home",
  type: "backup",
  state: "failed",
  message: "",
  reason:
    "non-retryable error (unknown): stackkit backup run failed with exit code 1: backup_offsite_copy_failed",
  error:
    "non-retryable error (unknown): stackkit backup run failed with exit code 1: backup_offsite_copy_failed",
  diagnostics_available: false,
  created_at: ago(6 * HOUR),
  updated_at: ago(6 * HOUR),
};

function operations(
  moved: Set<string>,
  failure: "deletion" | "backup-copy" | "stopped-change" | null = null,
): StackOperationsPayload {
  const services = operationServices(moved);
  return {
    stack: { ...kitDeployment(), status: "running", state: "running" },
    readiness: {
      status: "ready",
      can_start: false,
      required_servers: 2,
      approved_servers: 2,
      connected_servers: 2,
      pending_servers: 0,
      assigned_servers: 2,
      available_servers: 0,
      unassigned_servers: 0,
      message: "",
      review_required: false,
    },
    nextSteps: [],
    kpis: {
      registered_servers: 2,
      healthy_servers: 1,
      running_services: services.filter((item) => item.status === "running")
        .length,
      active_alerts: 0,
    },
    servers: [operationServer(HOME), operationServer(CLOUD)],
    services,
    monitoring: {
      status: "ok",
      queryBackend: "tsdb",
      ingestBackend: "tsdb",
      collectorMode: "agent",
      compatibilityMode: "none",
    },
    alerts: [],
    currentJob: null,
    runtimeLifecycle: null,
    latestFailure:
      failure === "deletion"
        ? DELETION_PENDING
        : failure === "backup-copy"
          ? BACKUP_COPY
          : failure === "stopped-change"
            ? STOPPED_CHANGE
            : null,
    custodyLeases:
      failure === "deletion"
        ? [
            {
              lease_id: DELETION_PENDING.lease_id,
              label: "Kombify Cloud",
              provider: "centron",
              reason: "enrollment_failed",
              allowed_actions: ["decommission"],
            },
          ]
        : [],
  };
}

// ---------------------------------------------------------------------------
// A managed homelab whose server is gone. The state is `offer` (the server is
// silent), `offer_gone` (the provider removed it), a refusal code, a phase of
// the restore, or a phase with `-stopped` or `-plan` (the plan has no room),
// `starting_server-stopped` (its set-up failed for good and it can be started),
// `-off` and `-silent` (the same, but it cannot be started now),
// or a refusal code with `-gone` (the provider removed the server).
// ---------------------------------------------------------------------------

const SET_UP_FAILED = "The set-up of the new server failed.";

const HOME_STATES = /^[a-z_]+(-stopped|-plan|-limit|-gone|-off|-silent)?$/;

function homeRestore(asked: string): HomeRestore {
  const stopped = asked.endsWith("-stopped");
  const noRoom = asked.endsWith("-plan");
  const state = asked.replace(/-(stopped|plan|limit|gone|off|silent)$/, "");
  const phases = [
    "closing_old_server",
    "removing_old_server",
    "server_needed",
    "starting_server",
    "ready_to_restore",
    "restoring",
    "restored",
  ] as const;
  const phase =
    phases.find(
      (item) => item === (state === "data_back" ? "restoring" : state),
    ) ?? "none";
  const copyAt = "2026-12-22T02:14:00Z";
  const lease = "look-lease";
  const result = {
    copy_at: copyAt,
    missing: [],
    people_suspended: 2,
    deliver_again: 1,
  };
  const again: HomeRestore["next"] = {
    action: "continue",
    method: "POST",
    path: `/api/v1/stacks/${STACK}/home-restore`,
    body: { confirmed: true, copy_at: copyAt },
  };
  const setUp: HomeRestore["next"] = {
    action: "restore",
    method: "POST",
    path: `/api/v1/stacks/${STACK}/deploy`,
    body: {},
  };
  const startServer: HomeRestore["next"] = {
    action: "start_server",
    method: "POST",
    path: `/api/v1/monthly-runtimes/${lease}/start`,
    body: {},
  };
  const next: Partial<Record<typeof phase, HomeRestore["next"]>> = {
    closing_old_server: again,
    ...(stopped || noRoom
      ? {
          removing_old_server: again,
          server_needed: again,
          starting_server: again,
        }
      : {}),
    ...(stopped
      ? {
          starting_server: startServer,
          ready_to_restore: setUp,
        }
      : {}),
  };
  const offered = ["offer", "offer_gone"].includes(state);
  const refused = phase === "none" && !offered;
  const answers = phase === "restored" || state === "old_server_answers";
  const gone =
    phase === "none"
      ? state === "offer_gone" || asked.endsWith("-gone")
      : !answers;
  return {
    available: offered,
    reason_code: refused
      ? state
      : noRoom
        ? "plan_too_small"
        : asked.endsWith("-limit")
          ? "server_limit"
          : asked.endsWith("-off")
            ? "server_switched_off"
            : asked.endsWith("-silent") || asked === "starting_server-stopped"
              ? "server_recently_seen"
              : undefined,
    phase,
    copy: state === "no_copy" ? undefined : { at: copyAt },
    server: {
      server_id: CLOUD,
      lease_id: lease,
      answers,
      gone,
      switched_off: state === "server_switched_off",
      last_seen_at: ago(
        phase === "restored"
          ? MINUTE
          : state === "server_recently_seen"
            ? 25 * MINUTE
            : 3 * HOUR,
      ),
    },
    restart:
      gone || answers || state === "server_starting"
        ? undefined
        : startServer,
    comes_back: ["app_data", "settings", "accounts_and_passkeys", "addresses"],
    does_not_come_back: [
      "changes_since_copy",
      "device_connections",
      "member_access",
      "recovery_code",
      "own_changes_on_server",
    ],
    photos: [{ app: "immich", comes_back: false, reason: "not_in_plan" }],
    restore:
      phase === "none"
        ? undefined
        : {
            id: "look-restore",
            started_at: ago(4 * MINUTE),
            attempts: 1,
            last_error: stopped
              ? phase === "server_needed"
                ? "No provider can deliver this server right now."
                : ["starting_server", "ready_to_restore"].includes(phase)
                  ? SET_UP_FAILED
                  : "The old server did not confirm in time."
              : /-(off|silent)$/.test(asked)
                ? SET_UP_FAILED
                : undefined,
            restored_at: phase === "restored" ? ago(5 * MINUTE) : undefined,
            result:
              state === "data_back" || phase === "restored"
                ? result
                : undefined,
          },
    next: next[phase],
  };
}

const managedDeployment = (): KitDeployment => ({
  ...kitDeployment(),
  server_provisioning_mode: "kombify-cloud",
  server_mode: "monthly-runtime",
});

/** The one managed server: silent, removed once the restore began, or new. */
function lostServer(state: string): CanonicalServer[] {
  const restore = homeRestore(state);
  if (restore.server?.answers) return [canonicalServer(CLOUD)];
  if (restore.phase !== "none") return [];
  const seen = restore.server!.last_seen_at!;
  return [
    {
      ...canonicalServer(CLOUD),
      connection: {
        state: "disconnected",
        changed_at: seen,
        last_heartbeat_at: seen,
      },
      health: { state: "unknown", observed_at: seen },
    },
  ];
}

function lostOperations(
  moved: Set<string>,
  state: string,
): StackOperationsPayload {
  const payload = operations(moved);
  const answers = homeRestore(state).server?.answers === true;
  const servers = lostServer(state).map(() => ({
    ...operationServer(CLOUD),
    ...(answers
      ? {}
      : {
          status: "offline",
          last_seen: ago(3 * HOUR),
          health: {
            ...operationServer(CLOUD).health,
            state: "offline",
            cpu_percent: { status: "unavailable" },
            memory_percent: { status: "unavailable" },
            disk_percent: { status: "unavailable" },
            updated_at: ago(3 * HOUR),
          },
        }),
  }));
  const services = payload.services.filter(
    (item) => servers.length > 0 && item.target_server_id === CLOUD,
  );
  return {
    ...payload,
    stack: { ...managedDeployment(), status: "running", state: "running" },
    readiness: {
      ...payload.readiness,
      required_servers: 1,
      approved_servers: servers.length,
      connected_servers: answers ? 1 : 0,
      assigned_servers: servers.length,
    },
    kpis: {
      ...payload.kpis,
      registered_servers: servers.length,
      healthy_servers: answers ? 1 : 0,
      running_services: answers ? services.length : 0,
    },
    servers,
    services,
  };
}

/** The API's own words while a connected server is not assigned here. */
function withoutServer(
  payload: StackOperationsPayload,
  failures: Set<string>,
): StackOperationsPayload {
  const readiness = failures.has("server-elsewhere")
    ? {
        status: "waiting_for_server",
        message:
          "No server is currently connected. Add a local server, connect your own server or VPS, or create a Managed VPS to continue.",
      }
    : failures.has("server-unassigned")
      ? {
          status: "waiting_for_assignment",
          message: "Assign available confirmed servers before rollout.",
        }
      : {};
  return { ...payload, readiness: { ...payload.readiness, ...readiness } };
}

function cockpit(moved: Set<string>) {
  const payload = operations(moved);
  return {
    kit_deployment_id: STACK,
    kit_deployment_count: 1,
    connected_server_count: 2,
    nextSteps: [],
    kpis: payload.kpis,
    servers: payload.servers,
    services: payload.services,
    monitoring: payload.monitoring,
    alerts: [],
    jobs: [],
  };
}

// ---------------------------------------------------------------------------
// People and devices
// ---------------------------------------------------------------------------

/**
 * The household as the homelab's sign-in reports it. The model carries no
 * owner/admin/member role beyond the owner row, so "all apps" stands for the
 * admin; "suspended" is a status the model shows as reported.
 */
function recoveryState(
  state: Set<string>,
  serverId?: string,
): Pick<HomelabOwnerActivation, "recovery_ready" | "recovery"> {
  const confirmed = state.has("confirmed");
  const earlier = state.has("acknowledge");
  const write = state.has("write");
  return {
    recovery_ready: confirmed || earlier,
    recovery: {
      action: confirmed
        ? undefined
        : earlier
          ? "acknowledge"
          : write
            ? "write"
            : "setup",
      acknowledged: confirmed || write,
      verified: confirmed || write,
      off_server_copy: false,
      copies_need_former_key: state.has("former-key"),
      server_id: serverId,
    },
  };
}

/** Seals an invented key and code the way StackKits does on the server. */
async function sealRecovery(envelopeKey: string) {
  const { subtle } = globalThis.crypto;
  const curve = { name: "ECDH", namedCurve: "P-256" };
  const recipient = Buffer.from(envelopeKey, "base64url");
  const pair = await subtle.generateKey(curve, true, ["deriveBits"]);
  const sender = Buffer.from(await subtle.exportKey("raw", pair.publicKey));
  const shared = await subtle.deriveBits(
    {
      name: "ECDH",
      public: await subtle.importKey("raw", recipient, curve, false, []),
    },
    pair.privateKey,
    256,
  );
  const schema = "stackkit.recovery-envelope/v1";
  const setupId = `sha256:${"0".repeat(64)}`;
  const nonce = globalThis.crypto.getRandomValues(new Uint8Array(12));
  const sealed = await subtle.encrypt(
    {
      name: "AES-GCM",
      iv: nonce,
      additionalData: Buffer.from(`${schema}\n${setupId}`),
    },
    await subtle.deriveKey(
      {
        name: "HKDF",
        hash: "SHA-256",
        salt: Buffer.concat([sender, recipient]),
        info: Buffer.from(schema),
      },
      await subtle.importKey("raw", shared, "HKDF", false, ["deriveKey"]),
      { name: "AES-GCM", length: 256 },
      false,
      ["encrypt"],
    ),
    Buffer.from(
      JSON.stringify({
        recoveryKey: `EXAMPLE-KEY-${"LOOKONLY".repeat(8)}`,
        recoveryCode: "LOOK-ONLY-CODE-NOTR-EALX-ABCD",
        confirmation: "look".repeat(10) + "abc",
      }),
    ),
  );
  return {
    schema,
    algorithm: "ECDH-P256+HKDF-SHA256+A256GCM",
    setup_id: setupId,
    ephemeral_key: sender.toString("base64url"),
    nonce: Buffer.from(nonce).toString("base64url"),
    ciphertext: Buffer.from(sealed).toString("base64url"),
  };
}

export async function recoveryPost(
  step: string,
  req: IncomingMessage,
  send: Send,
) {
  const body = (await readBody(req)) as Record<string, unknown> | null;
  if (cookieValues(req, RECOVERY_COOKIE).has("step-up")) {
    return send(403, {
      error: {
        code: "FORBIDDEN",
        message: "Recovery needs a fresh multi-factor sign-in",
        details: { reason_code: "recovery_step_up_required" },
      },
    });
  }
  // As on the server: a setup names its attempt, and only the page that opened
  // the envelope can send back the confirmation.
  const sealed = Boolean(body?.setup_id ?? body?.confirmation);
  if (
    (step === "setup" && !/^[\w-]{22,64}$/.test(String(body?.attempt_id))) ||
    (step === "acknowledge" &&
      !cookieValues(req, RECOVERY_COOKIE).has("acknowledge") &&
      !(sealed && body?.confirmation === "look".repeat(10) + "abc"))
  ) {
    return send(409, {
      error: { code: "CONFLICT", message: "Recovery was refused" },
    });
  }
  if (step === "setup") {
    return send(200, {
      data: { envelope: await sealRecovery(String(body?.envelope_key)) },
    });
  }
  return send(
    200,
    { data: {} },
    { "Set-Cookie": `${RECOVERY_COOKIE}=confirmed; Path=/; SameSite=Lax` },
  );
}

export function identity(
  recovery: Set<string>,
  serverId?: string,
): HomelabIdentityStatus {
  return {
    owner: {
      status: "active",
      origin: "https://id.home.example.com",
      owner_device_ready: true,
      ...recoveryState(recovery, serverId),
      remote_reach: "connected",
    },
    household: {
      members: [
        {
          username: "alex",
          display_name: "Alex Example",
          email: "alex@example.com",
          status: "active",
          apps: null,
          all_apps: true,
        },
        {
          username: "sam",
          display_name: "Sam Example",
          email: "sam@example.com",
          status: "active",
          apps: ["photos", "files", "media"],
        },
        {
          username: "robin",
          display_name: "Robin Example",
          email: "robin@example.com",
          status: "pending",
          apps: ["photos"],
        },
        {
          username: "kai",
          display_name: "Kai Example",
          email: "kai@example.com",
          status: "suspended",
          apps: [],
        },
      ],
    },
  };
}

function modernCopyKey(serverId: string): CopyKey | null {
  if (serverId && serverId !== HOME && serverId !== CLOUD) return null;
  const cloud = serverId === CLOUD;
  return {
    holder: "owner",
    can_change: false,
    reason_code: "own_hardware",
    former_copies_remain: false,
    copy_at: ago((cloud ? 7 : 5) * HOUR),
    own_access: true,
  };
}

function copyKey(state: string): CopyKey {
  const holder = [
    "owner",
    "owner-access",
    "former-key",
    "earlier",
    "to-kombify",
    "step-up-file",
  ].includes(state)
    ? "owner"
    : "kombify";
  const next = holder === "owner" ? "kombify" : "owner";
  const night = new Date(Date.now() + DAY);
  night.setUTCHours(2, 10, 0, 0);
  const refused: Record<string, string> = {
    old: "stackkits_too_old",
    "first-copy": "first_copy_pending",
    earlier: "first_copy_pending",
  };
  return {
    holder,
    can_change: !refused[state],
    ...(refused[state] ? { reason_code: refused[state] } : {}),
    ...(["to-owner", "failed", "to-kombify"].includes(state)
      ? {
          change: {
            holder: next,
            since: ago(2 * HOUR),
            running: false,
            next_copy_at: night.toISOString(),
            ...(state === "failed" ? { problem_code: "copy_failed" } : {}),
          },
        }
      : {}),
    former_copies_remain: state === "owner",
    ...(refused[state] && state !== "old" ? {} : { copy_at: ago(9 * HOUR) }),
    own_access: holder === "owner" && state !== "earlier",
    ...(state === "owner-access" ? { own_access_until: ago(-6 * DAY) } : {}),
    ...(state === "earlier"
      ? {
          earlier: { copy_at: ago(2 * DAY), kept_until: ago(-29 * DAY) },
        }
      : {}),
  };
}

async function copyKeyPost(
  access: boolean,
  state: string,
  req: IncomingMessage,
  send: Send,
) {
  const body = (await readBody(req)) as { holder?: unknown } | null;
  if (state.startsWith("step-up")) {
    return send(403, {
      error: {
        code: "FORBIDDEN",
        message: "The key of the copies needs a fresh multi-factor sign-in",
        details: { reason_code: "copy_key_step_up_required" },
      },
    });
  }
  if (access) {
    return send(201, {
      data: {
        target: {
          endpoint: "https://look.invalid",
          bucket: "look",
          prefix: "",
          region: "auto",
          accessKeyId: "look",
          secretAccessKey: "look",
          passphrase: "",
        },
        expires_at: ago(-7 * DAY),
      },
    });
  }
  const { holder, change } = copyKey(state);
  const next = change ? holder : `to-${String(body?.holder)}`;
  return send(
    202,
    { data: copyKey(next) },
    { "Set-Cookie": `${COPY_KEY_COOKIE}=${next}; Path=/; SameSite=Lax` },
  );
}

function connectDevices(): { devices: ConnectDevice[] } {
  const installation = (
    id: string,
    app: string,
    platform: string,
    name: string,
    version: string,
    seenAgo: number,
  ) => ({
    installation_id: id,
    app_id: app,
    platform,
    display_name: name,
    app_version: version,
    status: "active",
    created_at: ago(40 * DAY),
    last_seen_at: ago(seenAgo),
    environments: [
      {
        environment_id: "look-environment",
        label: "Home",
        role: "owner" as const,
        status: "linked" as const,
      },
    ],
  });
  return {
    devices: [
      {
        device_id: "look-phone",
        grouping: "device_ref",
        display_name: "Alex's phone",
        platform: "android",
        last_seen_at: ago(2 * MINUTE),
        installations: [
          installation(
            "inst-phone-workbench",
            "workbench-mobile",
            "android",
            "Alex's phone",
            "0.8.2",
            2 * MINUTE,
          ),
          installation(
            "inst-phone-companion",
            "companion",
            "android",
            "Alex's phone",
            "0.5.0",
            5 * MINUTE,
          ),
        ],
      },
      {
        device_id: "look-laptop",
        grouping: "device_ref",
        display_name: "Work laptop",
        platform: "windows",
        last_seen_at: ago(4 * MINUTE),
        installations: [
          installation(
            "inst-laptop-homelab",
            "homelab-windows",
            "windows",
            "Work laptop",
            "0.3.12",
            4 * MINUTE,
          ),
          installation(
            "inst-laptop-workbench",
            "workbench-desktop",
            "windows",
            "Work laptop",
            "0.3.12",
            4 * MINUTE,
          ),
        ],
      },
      {
        device_id: "look-macbook",
        grouping: "device_ref",
        display_name: "Sam's MacBook",
        platform: "macos",
        last_seen_at: ago(3 * DAY),
        installations: [
          installation(
            "inst-macbook-workbench",
            "workbench-desktop",
            "macos",
            "Sam's MacBook",
            "0.3.10",
            3 * DAY,
          ),
        ],
      },
    ],
  };
}

const BOX_SETTINGS = { schema: "speechkit.box_settings.v1" as const };

function edgeDevices(): { scope: "subject"; edge_devices: EdgeDevice[] } {
  return {
    scope: "subject",
    edge_devices: [
      {
        device_id: "dev_lookbox0001",
        kind: "kombify-box",
        board: "ESP32-S3 AMOLED",
        firmware_version: "1.4.2",
        display_name: "Kitchen Box",
        local_ip: "192.168.178.41",
        created_at: ago(60 * DAY),
        last_seen_at: ago(MINUTE),
        reported: {},
        settings: { ...BOX_SETTINGS, revision: 3 },
        sync: { applied_revision: 3 },
        firmware_update: { state: "current", version: "1.4.2" },
      },
      {
        device_id: "dev_lookwatch001",
        kind: "kombify-watch",
        board: "Watch S3",
        firmware_version: "0.6.1",
        display_name: "Sam's Watch",
        created_at: ago(20 * DAY),
        last_seen_at: ago(2 * DAY),
        reported: {},
        settings: { ...BOX_SETTINGS, revision: 1 },
        sync: { applied_revision: 1 },
        firmware_update: { state: "idle" },
      },
    ],
  };
}

// ---------------------------------------------------------------------------
// The two client modules that read the Gateway
// ---------------------------------------------------------------------------

const TOKEN_IMPORT =
  'import { getGatewayToken } from "#lib/auth/gateway-auth.js";';
const TOKEN_STUB = 'const getGatewayToken = async () => "look-token";';

/**
 * A dashboard page opened with `?look=strata` shows the Strata view. The
 * preset store keys the owner's choice by the signed-in owner, which sign-in
 * resolves after the first moments, so the choice repeats while the look runs.
 */
const SET_STRATA_PRESET_IN_STORE = `
try {
  const setStrataPreset = () => {
    try {
      if (
        location.pathname.startsWith("/dashboard") &&
        /[?&]look=strata(?:&|$)/.test(location.search)
      )
        dashboardPreset.set("strata");
    } catch {}
  };
  setStrataPreset();
  const timer = setInterval(setStrataPreset, 250);
  setTimeout(() => clearInterval(timer), 120_000);
} catch {}
`;

const REWRITES: Record<string, Array<[string, string]>> = {
  "/src/lib/api/connectDevices.ts": [
    [TOKEN_IMPORT, TOKEN_STUB],
    ["`${connectGatewayOrigin()}/v1/connect/devices`", '"/v1/connect/devices"'],
  ],
  "/src/lib/api/edgeDevices.ts": [
    [TOKEN_IMPORT, TOKEN_STUB],
    [
      "`${connectGatewayOrigin()}/v1/connect/edge-devices${path}`",
      "`/v1/connect/edge-devices${path}`",
    ],
  ],
};

// ---------------------------------------------------------------------------
// The plugin
// ---------------------------------------------------------------------------

const EDGE_SETTINGS =
  /^\/v1\/connect\/edge-devices\/(dev_[a-z0-9]+)\/settings$/;
const JOB = /^\/api\/v1\/jobs\/relocation-([a-z]+)$/;

type Send = (
  code: number,
  body: unknown,
  headers?: Record<string, string>,
) => void;

function readBody(req: IncomingMessage): Promise<unknown> {
  return new Promise((resolve) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => chunks.push(chunk));
    req.on("end", () => {
      try {
        resolve(JSON.parse(Buffer.concat(chunks).toString("utf8")));
      } catch {
        resolve(null);
      }
    });
    req.on("error", () => resolve(null));
  });
}

async function startMove(req: IncomingMessage, moved: Set<string>, send: Send) {
  const body = (await readBody(req)) as { workloads?: unknown } | null;
  const ref = Array.isArray(body?.workloads) ? body.workloads[0] : undefined;
  if (typeof ref !== "string" || !(ref in APPLICATIONS)) {
    return send(404, { error: { code: "not_found" } });
  }
  moved.add(ref);
  return send(
    202,
    {
      data: {
        job_id: `relocation-${ref}`,
        kit_deployment_id: STACK,
        operation: "workload_relocation",
        engine: "native",
        source_retained: true,
      },
    },
    {
      "Set-Cookie": `${MOVED_COOKIE}=${encodeURIComponent([...moved].join(","))}; Path=/; SameSite=Lax`,
    },
  );
}

/** Each server answers for its own copies: home has one, the cloud's failed. */
async function readBackupStatus(req: IncomingMessage, send: Send) {
  const body = (await readBody(req)) as {
    operation?: unknown;
    agent_id?: unknown;
  } | null;
  const id = ([HOME, CLOUD] as const).find(
    (server) => SERVERS[server].agent === body?.agent_id,
  );
  if (!id || body?.operation !== "backup_status") {
    return send(404, { error: { code: "not_found" } });
  }
  return send(202, {
    data: {
      job_id: `backup-${id}`,
      kit_deployment_id: STACK,
      agent_id: SERVERS[id].agent,
      operation: "backup_status",
    },
  });
}

const backupStatusJob = (id: ServerId) => ({
  id: `backup-${id}`,
  type: "stackkit_lifecycle",
  state: "completed",
  stack_id: STACK,
  created_at: ago(MINUTE),
  updated_at: ago(MINUTE),
  result: {
    schema_version: "homelab.stackkit-lifecycle-result/v1",
    kit_deployment_id: STACK,
    agent_id: SERVERS[id].agent,
    operation: "backup_status",
    success: true,
    command_result: {
      schemaVersion: "stackkit.command-result/v1",
      command: "stackkit backup status",
      status: "success",
      data: {
        history: {
          recoveryPoints: [
            {
              evidenceId: `sha256:${(id === HOME ? "a" : "b").repeat(64)}`,
              recordedAt: ago(5 * HOUR),
              currentPlan: true,
              state: "recorded",
            },
          ],
        },
        offsite:
          id === HOME
            ? { state: "succeeded", time: ago(5 * HOUR) }
            : { state: "failed" },
      },
    },
  },
});

const PLAN_CHANGED_CARD = "look-card-plan-changed";

/** The approved restart the server refused: the homelab changed in between. */
const planChangedCard = () => ({
  id: PLAN_CHANGED_CARD,
  status: "failed",
  execution_id: PLAN_CHANGED_CARD,
  created_at: ago(MINUTE),
  updated_at: ago(0),
  evidence: {
    status: "failed",
    summary_codes: ["service-restart-failed", "stackkit-restart-plan-changed"],
  },
});

/** A page opened with `?look=no-plan`: a signed-in account without a kombify plan. */
function withoutPlan(req: IncomingMessage): boolean {
  return /[?&]look=no-plan(?:&|$)/.test(req.headers.referer ?? "");
}

/** A page opened with `?look=modern-unfinished`: its last change is unfinished. */
function unfinishedLook(req: IncomingMessage): boolean {
  return /[?&]look=modern-unfinished(?:&|$)/.test(req.headers.referer ?? "");
}

/** The server's refusal of a new change while the last one is unfinished. */
function unfinishedRefusal(send: Send) {
  return send(409, {
    success: false,
    error: {
      code: "conflict",
      message: "A change of this homelab is unfinished.",
      details: { reason_code: "modern_change_unfinished", retryable: false },
    },
  });
}

/**
 * The installed applications the remove and configure flows start from: one
 * workload that can be removed and whose public-registration switch can be
 * turned off, so both flows reach their submit.
 */
function useCaseConfigurationView() {
  return {
    kit_deployment_id: STACK,
    expected_spec_hash: `sha256:${"a".repeat(64)}`,
    retained_removal_available: true,
    release_version: "look",
    use_cases: [
      {
        id: "photos",
        name: "Photos",
        workloads: [
          {
            workload_ref: "immich",
            alternative: "Immich",
            module_ref: "immich",
            profiles: {
              compute: { current: "auto", options: ["auto", "fast"] },
              storage: { current: "auto", options: ["auto"] },
              accelerator: { current: "none", options: ["none"] },
            },
            settings: [
              {
                key: "publicRegistration",
                type: "boolean",
                label: "Allow public registration",
                current: true,
              },
            ],
            secret_refs: [],
            eligible: true,
            removal_eligible: true,
          },
        ],
      },
    ],
  };
}

/** The retry of the stopped change starts a running rollout on the recorded servers. */
async function retryRollout(req: IncomingMessage, send: Send) {
  await readBody(req);
  return send(202, {
    data: {
      job_id: "look-retry-running",
      kit_deployment_id: STACK,
      source_job_id: STOPPED_CHANGE.job_id,
      lease_id: "",
      server_id: HOME,
      idempotent_replay: false,
      provider_vm_create_requested: false,
    },
  });
}

const BUSY_JOB = "look-server-busy";
const CONFIGURE = new RegExp(
  `^/api/v1/stacks/${STACK}/use-cases/[^/]+/configure$`,
);

/** A changed setting whose first step finds the server at work on its backup. */
async function configureWhileBusy(req: IncomingMessage, send: Send) {
  const body = (await readBody(req)) as { expected_spec_hash?: string } | null;
  return send(202, {
    data: {
      kit_deployment_id: STACK,
      run_id: BUSY_JOB,
      previous_spec_hash: body?.expected_spec_hash ?? "",
      spec_hash: "f".repeat(64),
      job_id: BUSY_JOB,
      job_ids: [BUSY_JOB],
      state: "provisioning",
    },
  });
}

const busyJob = (stayedBusy: boolean) => ({
  id: BUSY_JOB,
  type: "stackkit_lifecycle",
  state: stayedBusy ? "failed" : "running",
  progress: 40,
  step: stayedBusy ? "server_stayed_busy" : "server_busy",
  message: stayedBusy
    ? "The server stayed busy, usually with its backup. The change did not start."
    : "The server is busy, usually with its backup. The change starts when that is done.",
  ...(stayedBusy
    ? {
        error:
          "the change did not start, try again later: the server is busy with other work, usually its backup",
      }
    : {}),
  stack_id: STACK,
  kit_deployment_id: STACK,
  created_at: ago(MINUTE),
  updated_at: ago(MINUTE),
});

export function homelabLook(backend: string): Plugin {
  return {
    name: "homelab-populated-look",
    apply: "serve",
    enforce: "pre",
    transform(code, id) {
      const file = id.split("?", 1)[0]!.replace(/\\/g, "/");
      if (file.endsWith("/src/lib/stores/dashboardPreset.svelte.ts"))
        return { code: code + SET_STRATA_PRESET_IN_STORE, map: null };
      const key = Object.keys(REWRITES).find((suffix) => file.endsWith(suffix));
      if (!key) return null;
      let result = code;
      for (const [from, to] of REWRITES[key]!) {
        if (!result.includes(from)) {
          this.warn(
            `homelab look: anchor not found in ${key}; devices read as unavailable`,
          );
          return null;
        }
        result = result.replace(from, to);
      }
      return { code: result, map: null };
    },
    configureServer(server) {
      server.middlewares.use(
        (req: IncomingMessage, res: ServerResponse, next) => {
          const [path = ""] = (req.url ?? "").split("?", 1);
          const send: Send = (code, body, headers = {}) => {
            res.writeHead(code, {
              "Content-Type": "application/json",
              "Cache-Control": "no-store",
              ...headers,
            });
            res.end(JSON.stringify(body));
          };
          const moved = cookieValues(req, MOVED_COOKIE);
          const failures = cookieValues(req, FAILURE_COOKIE);
          const repairFailed = failures.has("repair");
          const settingsRefused = [...failures].some((item) =>
            item.startsWith("settings"),
          );
          const failureKind:
            | "deletion"
            | "backup-copy"
            | "stopped-change"
            | null = failures.has("deletion")
            ? "deletion"
            : failures.has("backup-copy")
              ? "backup-copy"
              : failures.has("stopped-change")
                ? "stopped-change"
                : null;
          if (
            req.method === "GET" &&
            req.headers.accept?.includes("text/html")
          ) {
            const query = new URL(req.url ?? "/", "http://look.invalid")
              .searchParams;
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
            ].includes(asked)
              ? asked
              : "";
            const home = query.get("home") ?? "";
            const copyKeyAsked = query.get("copykey") ?? "";
            const restart = query.get("restart") ?? "";
            const dbmove = query.get("dbmove") ?? "";
            const update = query.get("update") ?? "";
            res.setHeader("Set-Cookie", [
              `${FAILURE_COOKIE}=${failure}; Path=/; SameSite=Lax`,
              `${HOME_COOKIE}=${HOME_STATES.test(home) ? home : ""}; Path=/; SameSite=Lax`,
              ...(COPY_KEY_STATES.includes(copyKeyAsked)
                ? [`${COPY_KEY_COOKIE}=${copyKeyAsked}; Path=/; SameSite=Lax`]
                : []),
              `${UPDATE_COOKIE}=${/^[a-z-]{1,32}$/.test(update) ? update : ""}; Path=/; SameSite=Lax`,
              ...(DATABASE_STATES.includes(dbmove)
                ? [databaseCookie(openedDatabaseMove(dbmove))]
                : []),
              `${RESTART_COOKIE}=${["running", "starting", "broken", "silent"].includes(restart) ? `${restart}.0` : ""}; Path=/; SameSite=Lax`,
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
          const [home = ""] = cookieValues(req, HOME_COOKIE);
          if (path === `/api/v1/stacks/${STACK}/home-restore`) {
            if (!home) {
              return send(409, {
                error: {
                  code: "CONFLICT",
                  message:
                    "This Homelab does not offer to restore a home from its copy",
                  details: { reason_code: "restore_unavailable" },
                },
              });
            }
            return req.method === "GET"
              ? send(200, { data: homeRestore(home) })
              : send(409, {
                  error: {
                    code: "conflict",
                    message: "This copy is no longer the newest",
                    details: { reason_code: "copy_changed" },
                  },
                });
          }
          if (home && req.method === "POST" && /\/(start|deploy)$/.test(path)) {
            return home.endsWith("-stopped")
              ? send(502, {
                  error: {
                    code: "PROVIDER_UNAVAILABLE",
                    message: "No server available",
                  },
                })
              : send(202, { data: {} });
          }

          const [copyKeyState = ""] = cookieValues(req, COPY_KEY_COOKIE);
          const copyKeyPath = `/api/v1/stacks/${STACK}/copy-key`;
          const copyKeyAccess = path === `${copyKeyPath}/access`;
          const copyKeyServer =
            new URL(req.url ?? "/", "http://look.invalid").searchParams
              .get("server_id")
              ?.trim() ?? "";
          if (req.method === "GET" && path === copyKeyPath) {
            if (copyKeyState) return send(200, { data: copyKey(copyKeyState) });
            const modern = modernCopyKey(copyKeyServer);
            return modern
              ? send(200, { data: modern })
              : send(404, {
                  error: {
                    code: "NOT_FOUND",
                    message: "Server not found in this homelab",
                    details: { reason_code: "server_not_found" },
                  },
                });
          }
          if (
            req.method === "POST" &&
            (path === copyKeyPath || copyKeyAccess)
          ) {
            if (copyKeyState)
              return void copyKeyPost(copyKeyAccess, copyKeyState, req, send);
            if (!copyKeyAccess) {
              return send(409, {
                error: {
                  code: "CONFLICT",
                  message: "The key of the copies cannot be handled now",
                  details: { reason_code: "own_hardware" },
                },
              });
            }
            if (!modernCopyKey(copyKeyServer)) {
              return send(404, {
                error: {
                  code: "NOT_FOUND",
                  message: "Server not found in this homelab",
                  details: { reason_code: "server_not_found" },
                },
              });
            }
            return send(201, {
              data: {
                target: {
                  endpoint: "https://look.invalid",
                  bucket: copyKeyServer === CLOUD ? "look-cloud" : "look-home",
                  prefix: "",
                  region: "auto",
                  accessKeyId: "look",
                  secretAccessKey: "look",
                  passphrase: "",
                },
                expires_at: ago(-7 * DAY),
              },
            });
          }
          if (req.method === "DELETE" && copyKeyAccess) {
            if (copyKeyState) {
              return send(
                200,
                { data: copyKey("owner") },
                {
                  "Set-Cookie": `${COPY_KEY_COOKIE}=owner; Path=/; SameSite=Lax`,
                },
              );
            }
            const modern = modernCopyKey(copyKeyServer);
            return modern
              ? send(200, { data: modern })
              : send(404, {
                  error: {
                    code: "NOT_FOUND",
                    message: "Server not found in this homelab",
                    details: { reason_code: "server_not_found" },
                  },
                });
          }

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
          const restarted =
            /^\/api\/v1\/registry\/services\/([^/]+)\/actions$/.exec(path)?.[1];
          if (
            req.method === "POST" &&
            restarted &&
            failures.has("plan-changed")
          ) {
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
          const [updateState = ""] = cookieValues(req, UPDATE_COOKIE);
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
            unfinishedLook(req) &&
            (path === `/api/v1/stacks/${STACK}/use-cases/remove` ||
              path === "/api/v1/wizard/runs" ||
              new RegExp(
                `^/api/v1/stacks/${STACK}/use-cases/[^/]+/configure$`,
              ).test(path))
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
          if (req.method !== "GET") return next();
          // Without a journey the first-run introduction never covers the page.
          if (path.startsWith("/api/v1/onboarding/")) return send(404, {});

          if (home) {
            const running = lostServer(home);
            switch (path) {
              case "/api/v1/homelab":
                return send(200, {
                  data: {
                    ...homelabView(),
                    kit_deployments: [managedDeployment()],
                  },
                });
              case `/api/v1/stacks/${STACK}/operations`:
                return send(200, { data: lostOperations(moved, home) });
              case "/api/v1/servers":
                return send(200, { data: running });
              case "/api/v1/services":
                return send(200, {
                  data: canonicalServices(moved)
                    .filter(
                      (item) => running.length > 0 && item.server_id === CLOUD,
                    )
                    .map((item) =>
                      running[0]!.connection.state === "connected"
                        ? item
                        : {
                            ...item,
                            observed_state: "unknown",
                            health: {
                              state: "unknown",
                              observed_at: ago(3 * HOUR),
                            },
                          },
                    ),
                });
            }
          }

          if (unfinishedLook(req)) {
            if (path === "/api/v1/stacks")
              return send(200, { data: [kitDeployment()] });
            if (path === `/api/v1/stacks/${STACK}`)
              return send(200, { data: kitDeployment() });
            if (path === `/api/v1/stacks/${STACK}/use-cases/configuration`)
              return send(200, { data: useCaseConfigurationView() });
          }

          switch (path) {
            case "/api/v1/homelab":
              return send(200, { data: homelabView() });
            case `/api/v1/stacks/${STACK}/operations`:
              return send(200, {
                data: withoutServer(operations(moved, failureKind), failures),
              });
            case `/api/v1/stacks/${STACK}/identity`:
              return send(200, {
                data: identity(
                  copyKeyState && copyKeyState !== "recovery"
                    ? new Set(["confirmed", copyKeyState])
                    : cookieValues(req, RECOVERY_COOKIE),
                ),
              });
            case "/api/v1/wizard/runs/active":
              return send(200, { data: { run: null } });
            case "/api/v1/servers":
              return send(200, {
                data: [canonicalServer(HOME), canonicalServer(CLOUD)],
              });
            case "/api/v1/services":
              return send(200, { data: canonicalServices(moved, database) });
            case "/api/v1/service-applications":
              return send(200, {
                data: serviceApplications(moved, repairFailed, database),
              });
            case "/api/v1/registry/services":
              return send(200, { data: registryView(moved) });
            case "/api/v1/monitor/cockpit":
              return send(200, { data: cockpit(moved) });
            case "/api/v1/monitor/alerts":
              return send(200, { data: [] });
            case "/v1/connect/devices":
              return send(200, connectDevices());
            case "/v1/connect/edge-devices":
              return send(200, edgeDevices());
          }

          const access = /^\/api\/v1\/servers\/(look-[a-z]+)\/access$/.exec(
            path,
          )?.[1];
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
          if (
            /^\/api\/v1\/services\/[^/]+\/automatic-update-holds$/.test(path)
          ) {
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
          const applicationId =
            /^\/api\/v1\/service-applications\/([^/]+)$/.exec(path)?.[1];
          if (applicationId) {
            const found = serviceApplications(
              moved,
              repairFailed,
              database,
            ).find(
              (item) =>
                item.application_id === decodeURIComponent(applicationId),
            );
            return found
              ? send(200, {
                  data:
                    restart && found.application_key === "vaultwarden"
                      ? restartedApplication(found, restart)
                      : found,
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
            const { stack: operationsStack, services, monitoring } =
              operations(moved);
            // A stack Homelab holds no applied StackSpec of is not running.
            const stack = failures.has("settings-not-applied")
              ? { ...operationsStack, status: "error", state: "error" }
              : operationsStack;
            const server = operationServer(detailed);
            const refused = detailed === CLOUD ? refusedSettings(failures) : {};
            if (settingsRefused && detailed === CLOUD)
              server.lease_id = "look-lease";
            return send(200, {
              data: {
                ...refused,
                stack,
                server,
                services: services.filter(
                  (item) => item.target_server_id === detailed,
                ),
                checks: [],
                logs: [],
                health: server.health,
                monitoring,
              },
            });
          }
          const backup = /^\/api\/v1\/jobs\/backup-(look-[a-z]+)$/.exec(
            path,
          )?.[1];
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
        },
      );
    },
  };
}
