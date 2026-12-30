// One managed application as the Services page reads it.
import type { CanonicalService } from "../../src/lib/api/services.js";
import { AT, STACK } from "../move-look.js";
import { APPLICATIONS, type Look } from "./applications.js";
import { HOME, HOUR, MINUTE, ago } from "./shared.js";

// ---------------------------------------------------------------------------
// Services
// ---------------------------------------------------------------------------

export const catalogOf = (key: string, name: string, category: string) => ({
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

export function managedService(
  key: string,
  moved: Set<string>,
): CanonicalService {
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
