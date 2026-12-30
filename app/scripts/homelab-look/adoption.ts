// Taking over a Home Assistant that already runs on the home server.
import type {
  AdoptionDraft,
  AdoptionDraftValue,
  ApplicationAdoptionConsent,
  CanonicalService,
  ServiceApplication,
} from "../../src/lib/api/services.js";
import { cookieValues } from "../move-look.js";
import { managedService } from "./managed-service.js";
import { ADOPTION_COOKIE, MINUTE, ago, readBody } from "./shared.js";
import { serviceApplications } from "./services.js";
import { PASS, type LookContext } from "./context.js";

/** `review` is `container` under a second name, for a look that decides the points. */
export const ADOPTION_STATES = [
  "container",
  "review",
  "haos",
  "resume",
  "replaced",
  "none",
  "expired",
  "consent",
  "searched",
  "partial",
  "unfinished",
  "disconnected",
  "unread",
  "refused",
  "given",
  "backup",
  "backup-observed",
  "backup-unclear",
  "backup-unnamed",
  "backup-no-store",
  "backup-copies",
  "backup-copies-own",
  "backup-copies-ended",
];

const APPLICATION = "look-app-homeassistant";
const SERVICE = "look-svc-homeassistant";
const PLAN = "look-adoption-plan";
const CONTAINER = "a1b2c3d4e5f6".padEnd(64, "0");
const OTHER_CONTAINER = "d".repeat(64);

const observed = (
  source: AdoptionDraftValue["source"],
  id: string,
  value: AdoptionDraftValue["value"],
): AdoptionDraftValue => ({
  id,
  status: "observed",
  value,
  source,
  observed_at: ago(MINUTE),
  validity:
    source === "guard_inventory" ? "until_next_report" : "until_source_changes",
});

const CONTENTS = [
  "data_path",
  "installation_identity",
  "network",
  "devices",
  "custom_components",
  "external_recorder",
  "broker",
  "integrations",
  "automations",
  "addons",
  "community_packages",
  "storage",
  "external_services",
  "supported_settings",
];

const ADDONS: AdoptionDraftValue = {
  ...observed("installation", "addons", 3),
  items: [
    {
      kind: "addon",
      id: "core_mosquitto",
      name: "Mosquitto broker",
      version: "6.5.1",
      origin: "official",
      location: "supervisor",
      unknown: { devices: "addons_not_read" },
    },
    {
      kind: "addon",
      id: "a0d7b954_ssh",
      name: "Advanced SSH & Web Terminal",
      version: "21.0.1",
      origin: "community",
      location: "supervisor",
      unknown: { devices: "addons_not_read" },
    },
    {
      kind: "addon",
      origin: "local",
      location: "supervisor",
      unknown: {
        name: "name_withheld",
        version: "not_conclusive",
        devices: "addons_not_read",
      },
    },
  ],
};

const STORAGE: AdoptionDraftValue = {
  ...observed("installation", "storage", 2),
  items: [
    {
      kind: "database",
      detail: "sqlite",
      location: "installation",
    },
    {
      kind: "network_storage",
      detail: "backup/cifs",
      location: "network",
      unknown: { name: "name_withheld" },
    },
  ],
};

const CUSTOM: AdoptionDraftValue = {
  ...observed("installation", "custom_components", true),
  items: [
    {
      kind: "custom_integration",
      id: "hacs",
      name: "HACS",
      version: "2.0.5",
      origin: "hacs",
      location: "installation",
      devices: 0,
    },
    {
      kind: "custom_integration",
      id: "solar_meter",
      origin: "manual",
      location: "installation",
      devices: 4,
      unknown: { name: "not_conclusive", version: "not_conclusive" },
    },
  ],
};

const PACKAGES: AdoptionDraftValue = {
  ...observed("installation", "community_packages", 1),
  reason_code: "manual_not_listed",
  items: [
    {
      kind: "community_package",
      name: "mushroom",
      version: "v4.1.0",
      origin: "hacs",
      location: "installation",
      detail: "plugin",
    },
  ],
};

const SERVICES: AdoptionDraftValue = {
  ...observed("installation", "external_services", 3),
  items: [
    { kind: "external_service", id: "influxdb", location: "other_host" },
    { kind: "external_service", id: "met", location: "internet" },
    { kind: "external_service", id: "mqtt", location: "other_host" },
  ],
};

const setting = (
  id: string,
  detail: string | undefined,
  rest: Partial<NonNullable<AdoptionDraftValue["items"]>[number]> = {},
) => ({ kind: "setting" as const, id, detail, version: "2026.12.1", ...rest });

const SETTINGS: AdoptionDraftValue = {
  ...observed("installation", "supported_settings", 5),
  reason_code: "basic_settings_only",
  items: [
    setting("currency", undefined, { unknown: { type: "not_conclusive" } }),
    setting("elevation", "integer"),
    setting("language", "choice", {
      allowed: Array.from({ length: 65 }, (_, index) => `l${index}`),
    }),
    setting("time_zone", "text", { unknown: { allowed: "not_conclusive" } }),
    setting("unit_system", "choice", {
      allowed: ["imperial", "metric", "us_customary"],
    }),
  ],
};

/** What the server inventory proves before anybody asked the server to read. */
function inventoryDraft(type: "container" | "haos"): AdoptionDraft {
  return {
    schema: "homelab.adoption-draft/v1",
    digest: `sha256:look-${type}`,
    state: "current",
    inventory_revision: 1,
    observed_at: ago(MINUTE),
    readable: true,
    adoptable: type === "container",
    consents: {
      read_configuration: "required",
      operate: "required",
      install_guard: "not_needed",
    },
    values: [
      observed("guard_inventory", "installation_type", type),
      observed("guard_inventory", "container", CONTAINER),
      observed("guard_inventory", "version", "2026.12.1"),
      ...CONTENTS.map((id): AdoptionDraftValue => ({
        id,
        status: "unknown",
        reason_code: "not_analyzed",
        source: "installation",
      })),
    ],
    decisions: [],
  };
}

/** Home Assistant OS after its configuration was read: shown, never operated. */
function readSupervisorDraft(): AdoptionDraft {
  const draft = readDraft();
  return {
    ...draft,
    digest: "sha256:look-read-haos",
    adoptable: false,
    values: draft.values.map((row) => {
      if (row.id === "installation_type") return { ...row, value: "haos" };
      if (row.id === "data_path")
        return { ...row, value: "bind:/mnt/data/supervisor/homeassistant" };
      if (row.id === "broker") return { ...row, value: "same_host" };
      if (row.id === "addons") return ADDONS;
      if (row.id === "storage") return STORAGE;
      if (row.id === "devices")
        return { ...row, reason_code: "addons_not_read" };
      return row;
    }),
    decisions: [],
  };
}

/** The same installation after its configuration was read. */
function readDraft(): AdoptionDraft {
  const draft = inventoryDraft("container");
  const keep = ["keep_unchanged", "leave_unmanaged"];
  return {
    ...draft,
    digest: "sha256:look-read",
    consents: { ...draft.consents, read_configuration: "given" },
    values: [
      observed("guard_inventory", "installation_type", "container"),
      observed("installation", "container", CONTAINER),
      observed("installation", "data_path", "bind:/srv/homeassistant"),
      observed(
        "installation",
        "installation_identity",
        "home-assistant-0f3c9a1be27d4c5588aa01b2c3d4e5f6",
      ),
      observed("installation", "version", "2026.12.1"),
      observed("installation", "network", "host"),
      observed("installation", "devices", [
        "/dev/serial/by-id/usb-ITead_Sonoff_Zigbee",
      ]),
      CUSTOM,
      observed("installation", "external_recorder", false),
      observed("installation", "broker", "other_host"),
      observed("installation", "integrations", ["hue", "mqtt", "zha"]),
      {
        id: "automations",
        status: "unknown",
        reason_code: "not_conclusive",
        source: "installation",
        observed_at: ago(MINUTE),
        validity: "until_source_changes",
      },
      observed("installation", "addons", 0),
      PACKAGES,
      { ...STORAGE, value: 1, items: STORAGE.items?.slice(0, 1) },
      SERVICES,
      SETTINGS,
    ],
    decisions: [
      {
        id: "other_installations",
        kind: "collision",
        reason_code: "several_on_this_server",
        subject: [OTHER_CONTAINER],
        choices: ["use_exact_container", "leave_unmanaged"],
      },
      {
        id: "custom_components",
        kind: "preserve",
        reason_code: "kept_as_found",
        choices: keep,
      },
      {
        id: "broker",
        kind: "preserve",
        reason_code: "kept_as_found",
        subject: ["other_host"],
        choices: keep,
      },
      {
        id: "external_services",
        kind: "preserve",
        reason_code: "outside_installation",
        subject: ["influxdb", "met"],
        choices: keep,
      },
      {
        id: "contents",
        kind: "unknown",
        reason_code: "not_proven",
        subject: ["automations"],
        choices: keep,
      },
    ],
  };
}

/** What the owner is asked to agree to; `minutes` until approving ends. */
function offeredConsent(minutes: number): ApplicationAdoptionConsent {
  return {
    schema: "homelab.adoption-consent/v1",
    household_id: "look-household",
    decided_by: "look-owner",
    service_id: SERVICE,
    server_id: "look-server",
    container_id: CONTAINER,
    plan_id: PLAN,
    plan_digest: "sha256:look-plan",
    source_revision: "sha256:look-source",
    draft_digest: "sha256:look-read",
    rights: ["verify", "start", "stop", "restart", "release"],
    rights_end: "release",
    host_changes: [
      { id: "lifecycle_record", return: "release" },
      { id: "power_control", return: "release" },
    ],
    unchanged: [
      "accounts",
      "configuration",
      "container",
      "network",
      "packages",
      "persistent_data",
    ],
    approve_by: new Date(Date.now() + minutes * MINUTE).toISOString(),
    digest: `sha256:look-consent-${minutes}`,
  };
}

/** What the owner of `?adoption=given` still allows, until the server ends. */
let allowed = ["start", "stop", "restart"];

/** The approval in force, and the offer that gives taken rights again. */
function givenConsent() {
  const full = offeredConsent(30);
  const less = allowed.length < 3;
  return {
    service_id: SERVICE,
    status: "given",
    consent: {
      ...full,
      rights: ["verify", ...allowed, "release"],
      host_changes: full.host_changes.filter(
        ({ id }) => id !== "power_control" || allowed.length > 0,
      ),
      decided_at: ago(60 * MINUTE),
      ...(less ? { narrowed_at: ago(MINUTE) } : {}),
    },
    ...(less ? { offer: full } : {}),
  };
}

/** Taken over earlier, without an approval on record or with `rights` of it. */
function takenOver(moved: Set<string>, rights?: string[]): ServiceApplication {
  const application = unmanaged(moved);
  return {
    ...application,
    allowed_actions: ["logs", ...(rights ?? [])],
    components: application.components.map((component) => ({
      ...component,
      management_state: "managed",
      allowed_actions: ["logs", ...(rights ?? [])],
      adoption: {
        preview_available: false,
        execution_available: false,
        release_available: true,
        consent_required: !rights,
        consent_given: !!rights,
      },
    })),
  };
}

export function unmanaged(moved: Set<string>): ServiceApplication {
  const application = serviceApplications(moved).find(
    (item) => item.application_id === APPLICATION,
  )!;
  const component: CanonicalService = {
    ...managedService("homeassistant", moved),
    id: SERVICE,
    management_state: "observed",
    mutation_lock: undefined,
    health: { state: "healthy", observed_at: ago(MINUTE) },
    observed_state: "running",
    allowed_actions: ["adopt"],
    adoption: {
      preview_available: true,
      execution_available: true,
      release_available: false,
    },
    inventory_revision: 1,
    source: "discovery",
  };
  return {
    ...application,
    status: "running",
    components: [component],
    allowed_actions: ["adopt"],
  };
}

export function adoptionRoutes(context: LookContext) {
  const { req, path, send, moved } = context;
  const [state = ""] = cookieValues(req, ADOPTION_COOKIE);
  if (!state) return PASS;
  const plans = `/api/v1/services/${SERVICE}/adoption-plans`;
  if (req.method === "POST" && path === plans)
    return send(202, {
      data: { job_id: PLAN, service_id: SERVICE, status: "queued" },
    });
  const consent = `/api/v1/services/${SERVICE}/adoption-consent`;
  if (state === "given" && req.method === "POST" && path.startsWith(consent))
    return void readBody(req).then((body) => {
      const keep = (body as { rights?: string[] } | null)?.rights;
      allowed = ["start", "stop", "restart"].filter(
        (right) => !keep || (keep.includes(right) && allowed.includes(right)),
      );
      send(200, { data: givenConsent() });
    });
  if (req.method !== "GET") return PASS;
  switch (path) {
    case `/api/v1/service-applications/${APPLICATION}`:
      return send(200, {
        data:
          state === "consent"
            ? takenOver(moved)
            : state === "given"
              ? takenOver(moved, allowed)
              : unmanaged(moved),
      });
    case consent:
      if (state === "given") return send(200, { data: givenConsent() });
      return send(200, {
        data: {
          service_id: SERVICE,
          status: "required",
          consent: offeredConsent(30),
        },
      });
    case `/api/v1/services/${SERVICE}/adoption-draft`:
      return send(200, {
        data: inventoryDraft(state === "haos" ? "haos" : "container"),
      });
    case `/api/v1/jobs/${PLAN}`:
      return send(200, {
        data: { id: PLAN, state: "completed", progress: 100 },
      });
    case `${plans}/${PLAN}`:
      return send(200, {
        data: {
          plan_id: PLAN,
          service_id: SERVICE,
          status: "completed",
          mode: "adopt_in_place",
          draft: state === "haos" ? readSupervisorDraft() : readDraft(),
          consent:
            state === "haos"
              ? undefined
              : offeredConsent(state === "expired" ? -1 : 30),
          assessment: {
            planDigest: "sha256:look-plan",
            profileRef:
              state === "haos"
                ? "home-assistant-supervisor-read/v1"
                : "home-assistant-container-in-place/v1",
            mode: state === "haos" ? "observe" : "adopt_in_place",
            source: {},
            preservedFields: [],
            admittedOperations: [],
          },
        },
      });
  }
  return PASS;
}
