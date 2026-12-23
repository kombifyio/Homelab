// The throwaway self-hosted look for the managed server choice of the Creation
// Wizard: the self-hosted edition sells no managed server. Serve-only: the two
// managed-runtime flags read on, and the offerings and the create protection of
// each provider answer synthetic values. The page names the providers that are
// full (`/stacks/new?full=ionos,centron`, or a region: `?full=us/mci`), remembered in a cookie of that
// browser, so one capture never changes another. Never part of a build; never
// proxies a write.
import type { Plugin } from "vite";
import type {
  ManagedCreationPause,
  ManagedServerLocation,
  MonthlyRuntimeOffering,
} from "../src/lib/api/stacks.js";
import { cookieValues } from "./move-look.js";

const FULL_COOKIE = "homelab_look_full";

const FLAGS = ["monthly_runtime", "monthly_runtime_cloudkit"];

const pack = (vcpus: number, memory_mb: number, disk_gb: number, region: string) => ({
  vcpus,
  memory_mb,
  disk_gb,
  region,
});

const LOCATIONS: ManagedServerLocation[] = [
  {
    id: "europe",
    country_code: "DE",
    place: "Frankfurt",
    eu: true,
    default: true,
    provider_regions: { ionos: "de/fra/2", centron: "de-fra", gcp: "europe-west3" },
  },
  {
    id: "america",
    country_code: "US",
    place: "United States",
    eu: false,
    provider_regions: { ionos: "us/mci", gcp: "us-central1" },
  },
  { id: "asia", country_code: "SG", place: "Singapore", eu: false, provider_regions: { gcp: "asia-southeast1" } },
];

function offering(
  id: string,
  name: string,
  order: string[],
  vcpus: number,
  memory: number,
  disk: number,
): MonthlyRuntimeOffering {
  return {
    id,
    name,
    billing_cadence: "monthly",
    image: "ubuntu-26.04",
    provider_order: order,
    locations: LOCATIONS,
    provider_packages: {
      ionos: pack(vcpus, id === "monthly-runtime-standard" ? 4096 : memory, disk, "de/fra/2"),
      centron: pack(vcpus, memory, disk, "pool_aw3_ssd"),
      gcp: pack(vcpus, memory, disk, "europe-west3"),
    },
  } as MonthlyRuntimeOffering;
}

const OFFERINGS = [
  offering("monthly-runtime-standard", "Monthly Runtime Standard", ["ionos", "gcp", "centron"], 2, 8192, 120),
  offering("monthly-runtime-premium", "Monthly Runtime Premium", ["centron", "ionos", "gcp"], 4, 8192, 240),
  offering("monthly-runtime-large", "Monthly Runtime Large", ["ionos", "gcp", "centron"], 8, 16384, 480),
];

function pause(provider: string, region: string, full: boolean): ManagedCreationPause {
  return {
    provider_id: provider,
    region,
    state: "ready",
    reason_code: "ready",
    consecutive_failures: 0,
    recovery: "none",
    policy: { threshold: 3, window_seconds: 900, cooldown_seconds: 900 },
    provider_availability: {
      state: full ? "unavailable" : "available",
      reason_code: full ? "provider_capacity_exhausted" : undefined,
      checked_at: new Date().toISOString(),
    },
  };
}

type Flag = { key: string; enabled: boolean } & Record<string, unknown>;
type Features = Record<string, Flag[] | undefined>;

export function managedLook(backend: string): Plugin {
  return {
    name: "homelab-managed-look",
    apply: "serve",
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        if (req.method !== "GET") return next();
        const url = new URL(req.url ?? "/", "http://look.invalid");
        if (req.headers.accept?.includes("text/html")) {
          const names = (url.searchParams.get("full") ?? "").replace(/[^a-z0-9,/-]/g, "");
          res.setHeader("Set-Cookie", `${FULL_COOKIE}=${names}; Path=/; SameSite=Lax`);
          return next();
        }
        const send = (code: number, body: unknown) => {
          res.writeHead(code, {
            "Content-Type": "application/json",
            "Cache-Control": "no-store",
          });
          res.end(JSON.stringify(body));
        };
        if (url.pathname === "/api/v1/monthly-runtimes/offerings")
          return send(200, { data: OFFERINGS });
        if (url.pathname === "/api/v1/runtime/creation-pauses") {
          const provider = url.searchParams.get("provider_id") ?? "";
          const region = url.searchParams.get("region") ?? "";
          const full = cookieValues(req, FULL_COOKIE);
          return send(200, {
            data: pause(provider, region, full.has(provider) || full.has(region)),
          });
        }
        if (url.pathname !== "/api/v1/features") return next();
        // The other flags stay what the backend decides for this owner.
        let upstream: Response;
        try {
          upstream = await fetch(new URL(req.url ?? "/", backend), {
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
        const missing = new Set(FLAGS);
        for (const flags of Object.values(body.data)) {
          for (const flag of flags ?? []) {
            if (missing.delete(flag.key)) flag.enabled = true;
          }
        }
        for (const key of missing) {
          (body.data.beta ??= []).push({
            key,
            name: key,
            enabled: true,
            locked: true,
            requires_consent: false,
            has_consent: false,
            risk_level: "medium",
            description: "",
            category: "beta",
          });
        }
        return send(200, body);
      });
    },
  };
}
