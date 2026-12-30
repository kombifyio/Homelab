// Finding a Home Assistant that already runs, and coming back to it later.
import { createHash } from "node:crypto";
import type { ExistingInstallation } from "../../src/lib/adoption/existing-home-assistant.js";
import { STACK, cookieValues } from "../move-look.js";
import { unmanaged } from "./adoption.js";
import { useCaseConfigurationView } from "./flows.js";
import { serviceApplications } from "./services.js";
import { ADOPTION_COOKIE, MINUTE, ago, readBody } from "./shared.js";
import { PASS, type LookContext } from "./context.js";

const DRAFT = "/api/v1/creation/drafts/adopt-existing";

const installation = (
  ref: string,
  server_name: string,
  profile: "container" | "haos",
  next_step: ExistingInstallation["next_step"],
  kit_deployment_id?: string,
): ExistingInstallation => ({
  kit_deployment_id,
  service_id: "look-svc-homeassistant",
  app_id: "home-assistant",
  display_name: "Home Assistant",
  spectrum_tier: "first_class",
  adoption_mode: "adopt_in_place",
  server_name,
  next_step,
  source: {
    ref,
    server_id: `look-server-${ref}`,
    binding: `sha256:${ref}`,
    profile,
    version: "2026.12.1",
    provenance: "guard_inventory",
    inventory_revision: 1,
    observed_at: ago(MINUTE),
    state: "current",
  },
});

const ITEMS = [
  installation("home", "Home server", "container", "review", STACK),
  installation("attic", "Attic", "haos", "create_homelab"),
  installation("cabin", "Cabin", "container", "review", "look-other-stack"),
];

const chosen = {
  ref: "home",
  server_id: "look-server-home",
  binding: "sha256:home",
  service_id: "look-svc-homeassistant",
};
/** What `?adoption=resume` finds kept from an earlier visit. */
const EARLIER = {
  installation: chosen,
  reviews: [
    {
      service_id: "look-svc-homeassistant",
      plan_id: "look-adoption-plan",
      digest: "sha256:look-read",
      choices: {
        other_installations: "use_exact_container",
        custom_components: "keep_unchanged",
        broker: "keep_unchanged",
        external_services: "keep_unchanged",
        contents: "keep_unchanged",
      },
    },
  ],
};
const kept = new Map<string, unknown>([
  ["resume", EARLIER],
  // Decisions kept for what turned out to be a Supervisor installation.
  [
    "haos",
    {
      ...EARLIER,
      reviews: [{ ...EARLIER.reviews[0], digest: "sha256:look-read-haos" }],
    },
  ],
  ["replaced", { ...EARLIER, installation: { ...chosen, binding: "old" } }],
]);

// Read-only connections. The operator file entry shows both of its states.
let connections = [
  {
    source: "stored",
    stack_id: "look-stack",
    stack_name: "Home",
    binding_ref: "ha-owner-look",
    address: "http://192.168.1.20:8123",
    detached: false,
  },
  {
    source: "operator_file",
    stack_id: "look-stack",
    stack_name: "Home",
    binding_ref: "holiday-flat",
    address: "https://ha.holiday.lan",
    detached: false,
  },
  {
    source: "link",
    stack_id: "look-stack",
    stack_name: "Home",
    server_id: "look-server-attic",
    address: "http://192.168.1.31:8123",
    detached: false,
  },
];

/** Servers, connected and completely searched ones per `?adoption=` state. */
const SEARCHED: Record<string, [number, number, number]> = {
  none: [0, 0, 0],
  searched: [2, 2, 2],
  partial: [2, 2, 1],
  unfinished: [2, 2, 1],
  disconnected: [2, 0, 0],
};

function smartHomeConfigurationView() {
  const view = useCaseConfigurationView();
  const [photos] = view.use_cases;
  return {
    ...view,
    // Smart Home is not the first one, as in most homelabs that added it later.
    use_cases: [
      photos!,
      {
        ...photos!,
        id: "smart-home",
        name: "Smart Home",
        workloads: photos!.workloads.map((item) => ({
          ...item,
          workload_ref: "home-assistant",
          alternative: "Home Assistant",
          module_ref: "home-assistant",
          settings: [],
        })),
      },
    ],
  };
}

/** What `?adoption=backup-*` offers for the operator file entry. */
let backupDecisions = 0;
let backupLook = "";
let backupStatus: "file_grant" | "required" | "given" | undefined;
let backupReason = "";
let backupApproval: Record<string, unknown> = {};
function backupOffer(state: string) {
  backupDecisions += 1;
  return {
    stack_id: STACK,
    binding_ref: "holiday-flat",
    address: "https://ha.holiday.lan",
    ...(state === "backup-unnamed"
      ? {}
      : { container_id: "a1b2c3d4e5f6".padEnd(64, "0") }),
    management:
      state === "backup-unclear"
        ? "unclear"
        : state === "backup-observed"
          ? "observed"
          : "adopted",
    service_id: "look-svc-homeassistant",
    adoption_id: "look-adoption-plan",
    backup_agent: "backup.local",
    store: "assigned",
    store_target: `sha256:${"5".repeat(64)}`,
    restore_target: {
      binding_ref: "holiday-lab",
      container_id: "f6e5d4c3b2a1".padEnd(64, "0"),
    },
    rights: ["backup", "isolated_restore"],
    decided_by: "look-owner",
    revision: 0,
    approve_by: new Date(Date.now() + 30 * MINUTE).toISOString(),
    digest: `sha256:${String(backupDecisions).padStart(64, "0")}`,
  };
}

function backupApprovalRoute(context: LookContext, state: string) {
  const { req, path, send } = context;
  const refuse = (status: number, code: string) =>
    send(status, { error: { code, message: "Refused in the look" } });
  if (!state.startsWith("backup")) return refuse(404, "NOT_FOUND");
  if (backupLook !== state) {
    backupLook = state;
    backupStatus = undefined;
    backupReason = "";
  }
  backupStatus ??= state === "backup-observed" ? "file_grant" : "required";
  backupReason ||=
    state === "backup-unclear" || state === "backup-unnamed"
      ? "backup_source_unclear"
      : "backup_approval_missing";
  if (path.endsWith("/withdraw")) {
    backupStatus = "required";
    backupReason = "backup_approval_withdrawn";
    return send(200, {
      data: { binding_ref: "holiday-flat", status: "withdrawn" },
    });
  }
  if (state === "backup-no-store") return refuse(409, "backup_store_missing");
  if (req.method === "POST") {
    void readBody(req).then((body) => {
      if ((body as { digest?: string }).digest !== backupApproval.digest)
        return refuse(409, "backup_approval_changed");
      backupStatus = "given";
      backupApproval.decided_at = new Date().toISOString();
      send(200, { data: { status: "given", approval: backupApproval } });
    });
    return;
  }
  if (backupStatus !== "given") backupApproval = backupOffer(state);
  return send(200, {
    data: {
      status: backupStatus,
      ...(backupStatus === "required" ? { reason_code: backupReason } : {}),
      approval: backupApproval,
    },
  });
}

/** `?adoption=backup-copies`: one copy whose content is exactly "look copy". */
function ownCopiesRoute({ path, send }: LookContext, state: string) {
  if (!state.startsWith("backup-copies"))
    return send(200, { data: { store: "stack", offer: state, copies: [] } });
  if (path.endsWith("/download"))
    return send(409, {
      error: { code: "backup_copy_missing", message: "Refused in the look" },
    });
  return send(200, {
    data: {
      store: state === "backup-copies-own" ? "assigned" : "stack",
      offer: state,
      copies: [
        {
          backup_operation_id: "look-large",
          taken_at: ago(2 * 60 * MINUTE),
          size_bytes: 3 * 2 ** 30,
          sha256: "0".repeat(64),
          core_version: "2026.12.4",
        },
        {
          backup_operation_id: "look-small",
          taken_at: ago(26 * 60 * MINUTE),
          size_bytes: 9,
          sha256: createHash("sha256").update("look copy").digest("hex"),
          core_version: "2026.12.3",
        },
      ],
    },
  });
}

export function existingInstallationRoutes(context: LookContext) {
  const { req, path, send, moved } = context;
  const [state = ""] = cookieValues(req, ADOPTION_COOKIE);
  if (!state) return PASS;
  const draft = () => {
    const answers = kept.get(state);
    send(200, { data: { draft: answers ? { answers } : null } });
  };
  if (path === DRAFT) {
    if (req.method === "GET") return draft();
    if (req.method === "DELETE") {
      kept.delete(state);
      return draft();
    }
    void readBody(req).then((body) => {
      kept.set(state, (body as { answers: unknown }).answers);
      draft();
    });
    return;
  }
  if (path.includes("/holiday-flat/backup/"))
    return ownCopiesRoute(context, state);
  if (path.includes("/holiday-flat/backup-approval"))
    return backupApprovalRoute(context, state);
  if (req.method === "POST" && /\/(detach|reattach)$/.test(path)) {
    if (path.endsWith("/detach") && backupStatus === "given") {
      backupStatus = "required";
      backupReason = "backup_approval_withdrawn";
    }
    void readBody(req).then((body) => {
      const named = body as { binding_ref?: string; server_id?: string };
      connections = connections.flatMap((item) => {
        if (
          item.binding_ref !== named.binding_ref ||
          item.server_id !== named.server_id
        )
          return [item];
        return item.source === "operator_file"
          ? [{ ...item, detached: path.endsWith("/detach") }]
          : [];
      });
      send(200, { data: {} });
    });
    return;
  }
  if (req.method !== "GET") return PASS;
  if (path === "/api/v1/home-assistant/connections")
    return send(200, {
      data: {
        connections:
          state === "none" || state === "backup-copies-ended"
            ? []
            : connections,
        retained_copies:
          state === "backup-copies-ended"
            ? [
                {
                  stack_id: "look-removed",
                  stack_name: "Holiday home",
                  binding_ref: "holiday-flat",
                  copies_until: new Date(
                    Date.now() + 12 * 24 * 60 * MINUTE,
                  ).toISOString(),
                },
              ]
            : [],
      },
    });
  if (path === "/api/v1/services")
    return send(200, { data: unmanaged(moved).components });
  if (path === "/api/v1/service-applications") {
    const own = unmanaged(moved);
    return send(200, {
      data: serviceApplications(moved).map((item) =>
        item.application_id === own.application_id ? own : item,
      ),
    });
  }
  if (path === "/api/v1/existing-home-assistant") {
    if (state === "refused")
      return send(403, {
        error: { code: "FORBIDDEN", message: "Not your homelab" },
      });
    if (state === "unread")
      return send(503, {
        error: { code: "UNAVAILABLE", message: "Inventory is unavailable" },
      });
    const [servers, connected_servers, searched_servers] = SEARCHED[state] ?? [
      2, 2, 2,
    ];
    return send(200, {
      data: {
        items: state in SEARCHED && state !== "partial" ? [] : ITEMS,
        servers,
        connected_servers,
        searched_servers,
      },
    });
  }
  if (path === `/api/v1/stacks/${STACK}/use-cases/configuration`)
    return send(200, { data: smartHomeConfigurationView() });
  if (path === "/api/v1/wallet")
    return send(200, {
      data: {
        items: [
          {
            id: "look-ha-token",
            name: "Home Assistant",
            kind: "api_key",
            url: "http://192.168.1.40:8123",
          },
        ],
      },
    });
  return PASS;
}
