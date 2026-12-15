import { expect, test, type Page } from "@playwright/test";
import { execFile, spawn } from "node:child_process";
import { createReadStream } from "node:fs";
import { createHash, randomUUID } from "node:crypto";
import type { MonthlyRuntimeCleanupReadback } from "../../src/lib/api/stacks";
import type {
  DocumentsMediaWorkloadEnvelope,
  WizardRecommendationRequest,
  WizardRecommendationResult,
} from "../../src/lib/api/unifier";
import type {
  ConfigureInstalledWorkloadRequest,
  UseCaseConfigurationView,
} from "../../src/lib/api/useCaseConfiguration";
import {
  chmod,
  mkdir,
  mkdtemp,
  readFile,
  rm,
  writeFile,
} from "node:fs/promises";
import { tmpdir } from "node:os";
import {
  runManagedDay2Evidence,
  type ManagedDay2Evidence,
} from "./managed-day2-evidence";
import {
  kombifyMeRegistrationEvidence,
  kombifyMeReleaseEvidence,
  type ManagedKombifyMeEvidence,
} from "./managed-kombify-me-evidence";
import {
  managedLifecycleReceipt,
  type ManagedLifecycleEvidence,
  type ManagedUpgradePolicy,
} from "./managed-lifecycle-receipt";
import { observeRuntimeLocales } from "./runtime-locale-evidence";
import {
  assertExistingTargetExtension,
  type SubmittedExtendRun,
} from "./existing-target-assertion";
import { assertConfigureInstalledWorkload } from "./configure-usecase-assertion";
import { runConnectedFreeJourney } from "./connected-free-journey";
import { runGuardReinstallJourney } from "./guard-reinstall-journey";
import { runStackKitsUpdateJourney } from "./stackkits-update-journey";
import { assertRemoveInstalledUseCase, assertRemoveSupersededCheckpointRetry, decodeSupersededRemovalFixture } from "./remove-usecase-assertion";
import { removalDataSentinelsFromEnv } from "./removal-data-sentinel";
import path from "node:path";
import { promisify } from "node:util";
import {
  createJobObservation,
  managedRuntimeObservationBudgets,
} from "./runtime-job-observation";
import {
  sanitizeSensitiveText,
  scrubSensitiveValue,
} from "../../src/lib/security/sensitive-data";
import {
  approveWorkerViaApi,
  createPairingTokenViaApi,
  leaveGoalsStep,
  listWorkersViaApi,
  selectUseCase,
} from "../helpers/test-utils";
import {
  authenticateRuntimeUser,
  authorizedFetch,
  bearerToken,
  captureGatewayApiSession,
  createGatewaySessionKeeper,
  type GatewaySessionKeeper,
  type RuntimeBearer,
  type RuntimeGatewaySession,
} from "./runtime-auth";


const EXISTING_STACK_ID = String(
  process.env.HOMELAB_RUNTIME_E2E_EXISTING_STACK_ID ?? "",
).trim();
if (
  process.env.HOMELAB_RUNTIME_E2E_EXISTING_STACK_ID !== undefined &&
  !EXISTING_STACK_ID
) {
  throw new Error("existing_target_stack_id_required");
}
const EXISTING_TARGET_SCENARIO =
  "stack-lifecycle deploys a stack on an owner server, then monitors, backs up, updates and removes it";
const REQUIRE_NATIVE_HOST_PREP =
  process.env.HOMELAB_RUNTIME_E2E_REQUIRE_NATIVE_HOST_PREP === "1";
if (REQUIRE_NATIVE_HOST_PREP && (
  EXISTING_STACK_ID ||
  String(process.env.HOMELAB_RUNTIME_E2E_RECOVERY_STACK_ID ?? "").trim() ||
  !/^[a-f0-9]{40}$/.test(process.env.HOMELAB_E2E_EXPECTED_REVISION ?? "")
)) {
  throw new Error("native_host_preparation_journey_requires_exact_production_source_and_fresh_foundation");
}


const execFileAsync = promisify(execFile);

async function testSourceCommit(): Promise<string> {
  const { stdout } = await execFileAsync("git", ["rev-parse", "HEAD"]);
  return stdout.trim();
}
const PRODUCT_BASE = requireLiveProductURL(
  "Homelab Runtime product",
  firstProductURL(
    process.env.HOMELAB_RUNTIME_E2E_PRODUCT_URL,
    process.env.HOMELAB_E2E_PRODUCT_URL,
    EXISTING_STACK_ID ? "" : process.env.PLAYWRIGHT_BASE_URL,
  ) ||
    "https://homelab.kombify.io",
);
const API_BASE = requireLiveProductURL(
  "Homelab Runtime API",
  firstProductURL(
    process.env.HOMELAB_RUNTIME_E2E_API_URL,
    process.env.HOMELAB_API_URL,
    PRODUCT_BASE,
  ) || PRODUCT_BASE,
);
if (
  EXISTING_STACK_ID &&
  (PRODUCT_BASE !== "https://homelab.kombify.io" ||
    API_BASE !== "https://api.kombify.io/v1/homelab")
) {
  throw new Error(
    "existing_target_requires_canonical_production_product_and_gateway",
  );
}
// Agents talk to the stable control plane: on the Early Access channel the owner
// server enrolls against the stable origin.
const AGENT_ORIGIN =
  normalizeURL(process.env.HOMELAB_RUNTIME_E2E_AGENT_ORIGIN) || API_BASE;
const ARTIFACTS_DIR =
  process.env.RUNTIME_E2E_ARTIFACTS_DIR ?? "../artifacts/runtime-e2e";
const DO_TAG = process.env.HOMELAB_E2E_DO_TAG ?? "homelab-e2e";
const DO_REGION = process.env.HOMELAB_E2E_DO_REGION ?? "fra1";
const DO_IMAGE = process.env.HOMELAB_E2E_DO_IMAGE ?? "ubuntu-24-04-x64";
const DO_SIZE = process.env.HOMELAB_E2E_DO_SIZE ?? "s-2vcpu-4gb";
// Includes the visible Wizard's bounded pipeline preview before the create
// request. The preview itself is capped at 60 seconds, so the response watcher
// must not expire at the same instant.
const CREATE_STACK_REQUEST_TIMEOUT_MS = 120_000;
const SESSION_COOKIE_NAME =
  process.env.HOMELAB_E2E_SESSION_COOKIE_NAME ?? "homelab_session";
const USER_OWNED_RUNTIME_STACKKIT = "basement-kit";
const MANAGED_RUNTIME_STACKKIT = "cloud-kit";
const SSH_USER_KNOWN_HOSTS = process.platform === "win32" ? "NUL" : "/dev/null";
const MANAGED_RUNTIME_BUDGETS = managedRuntimeObservationBudgets(process.env);
const MANAGED_RUNTIME_PROVISION_TIMEOUT_MS =
  MANAGED_RUNTIME_BUDGETS.preparationMs;
const MANAGED_RUNTIME_RECOVERY_STACK_ID = String(
  process.env.HOMELAB_RUNTIME_E2E_RECOVERY_STACK_ID ?? "",
).trim();
const MANAGED_RUNTIME_RECOVERY_CONFIRM = String(
  process.env.HOMELAB_RUNTIME_E2E_RECOVERY_CONFIRM ?? "",
).trim();
// A persistent test environment (for example the long-lived TEST_RIL_PRO_USER
// managed server) is created by the same product path but must survive the
// run. Only this exact acknowledgement skips the teardown of the stack the run
// created; every other value keeps the default destroy-to-absence cleanup.
const MANAGED_RUNTIME_RETAIN_CONFIRMATION =
  "retain-persistent-test-environment";
const MANAGED_RUNTIME_RETAIN =
  String(process.env.HOMELAB_RUNTIME_E2E_RETAIN_MANAGED ?? "").trim() ===
  MANAGED_RUNTIME_RETAIN_CONFIRMATION;
const MANAGED_DOCUMENTS_MEDIA =
  process.env.HOMELAB_RUNTIME_E2E_MANAGED_PROFILE === "documents-media";
const STANDARD_PROFILE_GOALS = {
  family: ["files", "photos", "media", "vault"],
  "documents-media": ["files", "photos", "media"],
  "self-employed": ["files", "vault", "mail", "automation"],
  infinity: ["files", "vault", "mail", "dev"],
} as const;
// Pinned catalog alternatives and their registry aliases; Mail is an existing
// provider binding, not an application the starter installs.
const STANDARD_PROFILE_APPLICATIONS: Record<string, { alternative: string; registryKeys: string[] }> = {
  files: { alternative: "cloudreve", registryKeys: ["files", "cloudreve"] },
  vault: { alternative: "vaultwarden", registryKeys: ["vault", "vaultwarden"] },
  photos: { alternative: "immich", registryKeys: ["photos", "immich"] },
  media: { alternative: "jellyfin", registryKeys: ["media", "jellyfin"] },
  automation: { alternative: "workpaths", registryKeys: ["automation", "workpaths"] },
  "smart-home": { alternative: "home-assistant", registryKeys: ["smart-home", "home-assistant"] },
  dev: { alternative: "gitea", registryKeys: ["dev", "gitea"] },
};
function standardProfileApplication(goal: string) {
  const application = STANDARD_PROFILE_APPLICATIONS[goal];
  if (!application) throw new Error(`No pinned starter application for ${goal}`);
  return application;
}
const standardSelection = (process.env.HOMELAB_RUNTIME_E2E_MANAGED_PROFILE ?? "");
const STANDARD_PROFILE = standardSelection.startsWith("standard-")
  ? Object.keys(STANDARD_PROFILE_GOALS).find((id): id is keyof typeof STANDARD_PROFILE_GOALS => id === standardSelection.slice(9))
  : undefined;
if (standardSelection.startsWith("standard-") && !STANDARD_PROFILE) throw new Error("Unknown Standard Creation profile");
const PROFILE_WINDOW = MANAGED_DOCUMENTS_MEDIA || Boolean(STANDARD_PROFILE);
const MANAGED_DOCUMENTS_MEDIA_SCENARIO =
  "kombify-cloud creates a monthly runtime lease via ionos and exposes runtime actions";
const DOCUMENTS_MEDIA_FIXTURE = "TEST_PRO_DOCUMENTS_MEDIA_USER";
const DOCUMENTS_MEDIA_GOALS = ["files", "media", "photos"];
const DOCUMENTS_MEDIA_ALTERNATIVES = { files: "cloudreve", media: "jellyfin", photos: "immich" };
const DOCUMENTS_MEDIA_OFFERING = "monthly-runtime-standard";
const DOCUMENTS_MEDIA_PACKAGE = {
  provider_id: "ionos",
  offering_id: DOCUMENTS_MEDIA_OFFERING,
  template: "Memory Cube S",
  location: "de/fra/2",
  specs: { cpu_cores: 2, memory_mb: 8192, disk_gb: 120 },
};
const RUNTIME_AUTH_OPTIONS = {
  productBase: PRODUCT_BASE,
  apiBase: API_BASE,
  sessionCookieName: SESSION_COOKIE_NAME,
};

type RuntimeScenario =
  "install-command" | "connect-remote" | "kombify-cloud" | "stack-lifecycle";

interface RuntimeWorkerRecord {
  id: string;
  hostname: string;
  ip?: string;
  os?: string;
  arch?: string;
  status?: string;
  approved?: boolean;
  last_seen?: string;
  source?: string;
  stack_id?: string;
  lease_id?: string;
  runtime_lane?: string;
  runtime_offering_id?: string;
  desired_state?: string;
  enrollment_status?: string;
  assignable?: boolean;
}

interface RuntimeStackOperationServer {
  id: string;
  server_id?: string;
  hostname: string;
  role?: string;
  status?: string;
  assignment?: string;
  stack_id?: string;
  stackId?: string;
  source?: string;
  lease_id?: string;
  runtime_lane?: string;
  runtime_offering_id?: string;
  desired_state?: string;
  enrollment_status?: string;
  approved?: boolean;
  assignable?: boolean;
  capabilities?: Record<string, unknown>;
}

interface RuntimeStackOperationService {
  id?: string;
  name?: string;
  display_name?: string;
  application_name?: string;
  application_key?: string;
  management_state?: string;
  kit_deployment_id?: string;
  stack_id?: string;
  stack_name?: string;
  server_id?: string;
  server_name?: string;
  status?: string;
  url?: string;
  desired_state?: string;
  observed_state?: string;
  health_state?: string;
  observed_at?: string;
  allowed_actions?: string[];
  inventory_revision?: number;
}

interface ManagedServiceActionResponse {
  job_id?: string;
  action_card_id?: string;
  service_id?: string;
  action?: string;
  status?: string;
}

interface ManagedServiceLogsResponse {
  service_id?: string;
  job_id?: string;
  status?: string;
  entries?: Array<{ timestamp?: string; message?: string }>;
  next_cursor?: string;
}

interface RuntimeStackOperationsPayload {
  readiness?: Record<string, unknown>;
  kpis?: Record<string, unknown>;
  servers?: RuntimeStackOperationServer[];
  services?: RuntimeStackOperationService[];
  currentJob?: {
    id?: string;
    type?: string;
    state?: string;
  };
}

interface RuntimeJobListPayload {
  items?: Array<{
    id?: string;
    type?: string;
    state?: string;
  }>;
}

interface RuntimeRegistryServicePayload {
  services?: RuntimeStackOperationService[];
}

type ProvisionedDropletResource = Awaited<ReturnType<typeof provisionDroplet>>;

interface DigitalOceanDroplet {
  id: number;
  name: string;
  status: string;
  created_at: string;
  networks?: {
    v4?: Array<{ type: string; ip_address: string }>;
  };
}

interface DigitalOceanSSHKey {
  id: number;
  fingerprint: string;
  name: string;
}

class DigitalOceanRuntimeClient {
  constructor(private readonly token: string) {}

  async request<T>(
    endpoint: string,
    init: RequestInit = {},
  ): Promise<T | null> {
    const response = await fetch(`https://api.digitalocean.com/v2${endpoint}`, {
      ...init,
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${this.token}`,
        ...(init.headers ?? {}),
      },
    });
    if (response.status === 204) return null;
    const text = await response.text();
    const body = text ? JSON.parse(text) : null;
    if (!response.ok) {
      throw new Error(
        `DigitalOcean API ${endpoint} failed with HTTP ${response.status}: ${text}`,
      );
    }
    return body as T;
  }

  async ensureTag(name: string) {
    const existing = await this.request(
      `/tags/${encodeURIComponent(name)}`,
    ).catch((err) => {
      if (String(err?.message ?? "").includes("HTTP 404")) return null;
      throw err;
    });
    if (existing) return;
    await this.request("/tags", {
      method: "POST",
      body: JSON.stringify({ name }),
    });
  }

  async createSSHKey(
    name: string,
    publicKey: string,
  ): Promise<DigitalOceanSSHKey> {
    const body = await this.request<{ ssh_key: DigitalOceanSSHKey }>(
      "/account/keys",
      {
        method: "POST",
        body: JSON.stringify({ name, public_key: publicKey }),
      },
    );
    return body!.ssh_key;
  }

  async deleteSSHKey(idOrFingerprint?: string | number) {
    if (!idOrFingerprint) return;
    await this.request(
      `/account/keys/${encodeURIComponent(String(idOrFingerprint))}`,
      {
        method: "DELETE",
      },
    ).catch((err) => {
      if (!String(err?.message ?? "").includes("HTTP 404")) throw err;
    });
  }

  async createDroplet(args: {
    name: string;
    scenario: RuntimeScenario;
    sshKeyId: number;
  }): Promise<DigitalOceanDroplet> {
    const tags = [DO_TAG, `scenario:${args.scenario}`, `run:${runtimeRunId()}`];
    const body = await this.request<{ droplet: DigitalOceanDroplet }>(
      "/droplets",
      {
        method: "POST",
        body: JSON.stringify({
          name: args.name,
          region: DO_REGION,
          size: DO_SIZE,
          image: DO_IMAGE,
          ssh_keys: [args.sshKeyId],
          tags,
          backups: false,
          ipv6: false,
          monitoring: false,
          user_data:
            "#cloud-config\npackage_update: true\npackages:\n  - curl\n  - ca-certificates\n",
        }),
      },
    );
    return body!.droplet;
  }

  async getDroplet(id: number): Promise<DigitalOceanDroplet> {
    const body = await this.request<{ droplet: DigitalOceanDroplet }>(
      `/droplets/${id}`,
    );
    return body!.droplet;
  }

  async waitForPublicIPv4(id: number, timeoutMs = 180_000) {
    const deadline = Date.now() + timeoutMs;
    let last: DigitalOceanDroplet | null = null;
    while (Date.now() < deadline) {
      last = await this.getDroplet(id);
      const ip = publicIPv4(last);
      if (last.status === "active" && ip) return { droplet: last, ip };
      await delay(5_000);
    }
    throw new Error(
      `Timed out waiting for droplet ${id} public IPv4; last status=${last?.status ?? "unknown"}`,
    );
  }

  async deleteDroplet(id?: number) {
    if (!id) return;
    await this.request(`/droplets/${id}`, { method: "DELETE" }).catch((err) => {
      if (!String(err?.message ?? "").includes("HTTP 404")) throw err;
    });
  }
}

async function attachJson(name: string, data: unknown) {
  await test.info().attach(name, {
    body: Buffer.from(`${JSON.stringify(data, null, 2)}\n`, "utf8"),
    contentType: "application/json",
  });
}

async function attachText(name: string, data: string) {
  await test.info().attach(name, {
    body: Buffer.from(data, "utf8"),
    contentType: "text/plain",
  });
}

async function attachScreenshot(page: Page, name: string) {
  const screenshot = await page.screenshot({ fullPage: true });
  await test
    .info()
    .attach(name, { body: screenshot, contentType: "image/png" });
}

interface RuntimeHTTPResponse {
  ok: boolean;
  status: number;
  text(): Promise<string>;
}

async function postJsonWithCurl(
  url: string,
  token: string,
  payload: unknown,
  timeoutMs: number,
  label: string,
): Promise<RuntimeHTTPResponse> {
  const dir = await mkdtemp(path.join(tmpdir(), "homelab-runtime-post-"));
  const bodyPath = path.join(dir, "body.json");
  try {
    logRuntimeE2E("runtime api post start", { label, url });
    await writeFile(bodyPath, JSON.stringify(payload), "utf8");
    const { stdout } = await execFileAsync(
      process.platform === "win32" ? "curl.exe" : "curl",
      [
        "--silent",
        "--show-error",
        "--max-time",
        String(Math.ceil(timeoutMs / 1000)),
        "--connect-timeout",
        "10",
        "--request",
        "POST",
        "--header",
        "Content-Type: application/json",
        "--header",
        `Authorization: Bearer ${token}`,
        "--data-binary",
        `@${bodyPath}`,
        "--write-out",
        "\n%{http_code}",
        url,
      ],
      { timeout: timeoutMs + 5_000, maxBuffer: 8 * 1024 * 1024 },
    );
    const lines = stdout.split("\n");
    const status = Number(lines.pop() ?? 0);
    const text = lines.join("\n");
    logRuntimeE2E("runtime api post completed", { label, status });
    return {
      ok: status >= 200 && status < 300,
      status,
      async text() {
        return text;
      },
    };
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err);
    logRuntimeE2E("runtime api post failed", { label, message });
    throw new Error(
      `${label} timed out or failed after ${timeoutMs}ms: ${message}`,
    );
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

async function abandonExactStaleManagedRuntimeJob(
  token: RuntimeBearer,
  apiBase: string,
  stackId: string,
  jobs: RuntimeJobListPayload,
) {
  const candidates = (jobs.items ?? []).filter((job) => {
    const state = String(job.state ?? "")
      .trim()
      .toLowerCase();
    const type = String(job.type ?? "")
      .trim()
      .toLowerCase();
    return state === "running" && (type === "provision" || type === "deploy");
  });
  if (candidates.length === 0) return undefined;
  if (candidates.length !== 1) {
    throw new Error(
      `Managed runtime recovery refuses ${candidates.length} concurrent running provision/deploy jobs`,
    );
  }

  const [candidate] = candidates;
  if (!candidate) return undefined;
  const jobId = String(candidate.id ?? "").trim();
  const jobType = String(candidate.type ?? "")
    .trim()
    .toLowerCase();
  if (!jobId) throw new Error("Managed runtime recovery job id is missing");

  const response = await postJsonWithCurl(
    runtimeApiUrl(
      apiBase,
      `/api/v1/stacks/${encodeURIComponent(stackId)}/jobs/${encodeURIComponent(jobId)}/abandon`,
    ),
    await bearerToken(token),
    {},
    30_000,
    "Abandon exact stale managed runtime job",
  );
  const text = await response.text();
  const body = text ? JSON.parse(text) : {};
  if (!response.ok) {
    throw new Error(
      `Abandon exact stale managed runtime job failed with HTTP ${response.status}: ${text}`,
    );
  }
  return {
    job_id: jobId,
    job_type: jobType,
    response: body,
  };
}

async function createRuntimeStack(
  token: string,
  name: string,
  scenario: RuntimeScenario,
  metadata: Record<string, string>,
  extraSpec: Record<string, unknown> = {},
) {
  logRuntimeE2E("create runtime stack request preparing", {
    scenario,
    stack_name: name,
  });
  const stackkit =
    scenario === "kombify-cloud"
      ? MANAGED_RUNTIME_STACKKIT
      : USER_OWNED_RUNTIME_STACKKIT;
  const stackSpec = {
    name,
    stackkit,
    mode: "simple",
    runtime: "docker",
    context: scenario === "kombify-cloud" ? "cloud" : "local",
    network: { mode: scenario === "kombify-cloud" ? "public" : "local" },
    compute: { tier: "standard" },
    services: {
      include: ["pocket-id", "traefik", "otel-collector"],
    },
    metadata: {
      spec_format: "stack-spec",
      spec_version: "2.0",
      created_by: "wizard",
      created_by_detail: "runtime-e2e",
      scenario,
      stackkit_catalog_ref: stackkit,
      verification_status: "pending",
      desired_state: "running",
      ...metadata,
    },
    ...extraSpec,
  };

  const response = await postJsonWithCurl(
    `${API_BASE}/api/v1/stacks`,
    token,
    {
      name,
      mode: "easy",
      stack_spec: stackSpec,
    },
    CREATE_STACK_REQUEST_TIMEOUT_MS,
    "Create runtime stack request",
  );
  const text = await response.text();
  logRuntimeE2E("create runtime stack response body received", {
    status: response.status,
    body_chars: text.length,
  });
  const json = text ? JSON.parse(text) : {};
  if (!response.ok) {
    logRuntimeE2E("create runtime stack request rejected", {
      status: response.status,
      body_preview: text.slice(0, 500),
    });
    console.error(
      `Create runtime stack failed (HTTP ${response.status}): ${text}`,
    );
    process.exit(1);
  }
  const data = json.data ?? json;
  await attachJson(`${scenario}-stack-create.json`, redactObject(data));
  return data as { stack_id: string; job_id?: string };
}

async function createManagedRuntimeStackViaWizard(
  page: Page,
  providerId: "centron" | "ionos",
  onCreated: (stack: { stack_id: string; lease_id?: string; refused_before_lease?: boolean }) => void,
): Promise<{
  stack: { stack_id: string; job_id?: string };
  stackName: string;
  api: { token: string; apiBase: string };
}> {
  // A new managed server: the creation wizard without the choice of targets.
  await page.goto("/stacks/new?target=new", { waitUntil: "domcontentloaded" });
  await expect(page.getByTestId("easy-wizard")).toBeVisible({
    timeout: 30_000,
  });

  if (STANDARD_PROFILE) {
    await page.getByTestId(`creation-template-${STANDARD_PROFILE}`).click();
    await expect(page.getByTestId(`creation-template-start-${STANDARD_PROFILE}`)).toBeVisible();
  } else if (MANAGED_DOCUMENTS_MEDIA) {
    await page.getByTestId("creation-template-documents-media").click();
    await page.getByTestId("wizard-next").click();
    const photos = page.getByTestId("creation-goal-card-photos");
    await expect(photos).toBeVisible();
    const fullImmich = photos.getByRole("button").filter({
      has: page.getByText("Immich", { exact: true }),
    });
    await fullImmich.click();
    await expect(fullImmich).toHaveAttribute("aria-pressed", "true");
  } else {
    await page.getByTestId("easy-feature-storage").click();
  }
  await leaveGoalsStep(page);
  await expect(page.getByTestId("easy-step-2")).toBeVisible();
  await page.getByTestId("server-branch-new").click();
  await page.getByTestId("server-mode-kombify-cloud").click();
  await expect(page.getByTestId("managed-provider-selector")).toBeVisible();
  await page.getByTestId(`managed-provider-${providerId}`).click();
  await expect(
    page
      .getByTestId(`managed-provider-${providerId}`)
      .locator('input[type="radio"]'),
  ).toBeChecked();
  await attachScreenshot(
    page,
    `runtime-kombify-cloud-${providerId}-wizard.png`,
  );

  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("easy-step-3")).toBeVisible();
  await page.getByTestId("easy-access-anywhere").click();
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("easy-step-4")).toBeVisible();
  await page.getByTestId("easy-users-solo").click();
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("easy-step-5")).toBeVisible();
  await expect(page.getByTestId("wizard-create")).toBeVisible();

  const createResponsePromise = page.waitForResponse(
    (response) => {
      const url = new URL(response.url());
      return (
        response.request().method() === "POST" &&
        (url.pathname === "/v1/homelab/wizard/runs" ||
          url.pathname === "/api/v1/wizard/runs")
      );
    },
    { timeout: CREATE_STACK_REQUEST_TIMEOUT_MS },
  );
  await page.getByTestId("wizard-create").click();
  const response = await createResponsePromise;
  const request = response.request();
  const responseText = await response.text();
  const responseJson = responseText ? JSON.parse(responseText) : {};
  if (!response.ok()) {
    // A refused admission can still have persisted the stack; its id in the
    // error details puts it under the same cleanup custody as a created one.
    const refusedStackId = String(responseJson.error?.details?.stack_id ?? "").trim();
    // Only a preflight refusal precedes any lease (admitManagedCreate).
    if (refusedStackId) onCreated({ stack_id: refusedStackId,
      refused_before_lease: responseJson.error?.details?.admission_phase === "preflight" });
    throw new Error(
      `Managed Wizard create failed with HTTP ${response.status()}: ${responseText}`,
    );
  }

  const data = responseJson.data ?? responseJson;
  const stackId = String(data.stack_id ?? "").trim();
  if (!stackId) {
    throw new Error("Managed Wizard create response omitted stack_id");
  }
  // Custody must survive any subsequent contract or artifact failure. The
  // caller already captured its owner-bound Gateway session before creating.
  onCreated({
    stack_id: stackId,
    lease_id: String(data.lease_id ?? "").trim() || undefined,
  });

  const requestUrl = new URL(request.url());
  if (requestUrl.pathname !== "/v1/homelab/wizard/runs") {
    throw new Error(
      `Managed Wizard create bypassed the signed Gateway path: ${requestUrl.origin}${requestUrl.pathname}`,
    );
  }
  const authorization = request.headers()["authorization"] ?? "";
  const gatewayToken = authorization.replace(/^Bearer\s+/i, "").trim();
  if (!gatewayToken) {
    throw new Error(
      "Managed Wizard create omitted the Auth0 Gateway bearer token",
    );
  }

  const requestBody = request.postDataJSON() as Record<string, any>;
  const intent = requestBody?.intent ?? {};
  const managed = requestBody?.managed ?? {};
  if (
    intent.schema !== "homelab.wizard-intent/v1" ||
    intent.run_kind !== "first-run" ||
    intent.server?.transport !== "kombify-cloud" ||
    intent.kit_assignment?.mode !== "found" ||
    managed.provider_id !== providerId ||
    managed.runtime_offering_id !== "monthly-runtime-standard"
  ) {
    throw new Error(
      `Managed Wizard payload did not bind provider ${providerId}: ${JSON.stringify(redactObject(requestBody))}`,
    );
  }
  if (STANDARD_PROFILE) {
    expect(intent.goals.slice().sort()).toEqual([...STANDARD_PROFILE_GOALS[STANDARD_PROFILE]].sort());
    if (STANDARD_PROFILE === "infinity") {
      expect(intent.profile_expansions).toEqual(expect.arrayContaining([
        expect.objectContaining({ profile: "infinity", deferred_goals: expect.arrayContaining(["automation", "ai"]) }),
      ]));
    }
    if (STANDARD_PROFILE === "self-employed") {
      expect(intent.profile_expansions).toEqual(expect.arrayContaining([
        expect.objectContaining({ profile: "self-employed", deferred_goals: expect.arrayContaining(["ai"]) }),
      ]));
    }
    if (STANDARD_PROFILE === "family") {
      expect(intent.profile_expansions).toEqual(expect.arrayContaining([
        expect.objectContaining({ profile: "family", deferred_goals: expect.arrayContaining(["smart-home"]) }),
      ]));
    }
    if (intent.goals.includes("photos")) expect(intent.use_case_settings?.photos?.backend).toBe("immich");
    if (intent.goals.includes("mail")) expect(intent.use_case_settings?.mail?.hosting).toBe("existing");
  }
  if (MANAGED_DOCUMENTS_MEDIA) {
    expect(intent.goals, "Documents & media selects all three use cases").toEqual(
      expect.arrayContaining(DOCUMENTS_MEDIA_GOALS),
    );
    expect(intent.goals).toHaveLength(DOCUMENTS_MEDIA_GOALS.length);
    expect(intent.use_case_settings?.photos?.backend).toBe("immich");
  }

  const stackName = String(
    data.name ?? requestBody.intent?.name ?? stackId,
  ).trim();
  const gatewayBase = `${requestUrl.origin}/v1/homelab`;
  await attachJson(`kombify-cloud-${providerId}-wizard-create.json`, {
    provider_id: providerId,
    request_url: `${requestUrl.origin}${requestUrl.pathname}`,
    gateway_base: gatewayBase,
    request: redactObject(requestBody),
    response: redactObject(data),
    visible_wizard: true,
    signed_gateway_path: true,
  });

  return {
    stack: data as { stack_id: string; job_id?: string },
    stackName,
    api: { token: gatewayToken, apiBase: gatewayBase },
  };
}

function runtimeApiUrl(apiBase: string, apiPath: string) {
  const base = apiBase.replace(/\/+$/, "");
  const path = apiPath.startsWith("/") ? apiPath : `/${apiPath}`;
  if (base.endsWith("/v1/homelab")) {
    if (path === "/api/v1") return base;
    if (path.startsWith("/api/v1/")) return `${base}${path.slice(7)}`;
  }
  return `${base}${path}`;
}

function managedRuntimeE2ECleanupCandidates(
  stacks: Array<Record<string, unknown>>,
  providerId: "centron" | "ionos",
) {
  const namePattern = new RegExp(`^runtime-cloud-${providerId}-`);
  return stacks.filter((stack) => {
    const name = String(stack.name ?? "").trim();
    const provider = String(stack.provider_id ?? "")
      .trim()
      .toLowerCase();
    const runtimeLane = String(stack.runtime_lane ?? "")
      .trim()
      .toLowerCase();
    const serverMode = String(stack.server_mode ?? "")
      .trim()
      .toLowerCase();
    const leaseId = String(stack.lease_id ?? "").trim();
    return (
      namePattern.test(name) &&
      provider === providerId &&
      (runtimeLane === "monthly-runtime" || serverMode === "monthly-runtime") &&
      leaseId.length > 0
    );
  });
}

// The owner's managed footprint of one provider: monthly-runtime stacks (any
// name, with or without a lease) and servers that have not ended. A failed
// create proves it left nothing only when this footprint did not grow.
async function managedOwnerFootprint(
  token: RuntimeBearer,
  apiBase: string,
  providerId: "centron" | "ionos",
  // Optional creation bounds (epoch ms) of one earlier run; a row without a
  // readable creation time stays in the footprint.
  bounds: { since?: number; until?: number } = {},
) {
  const lower = (value: unknown) => String(value ?? "").trim().toLowerCase();
  // A zero time.Time arrives as year 1; it is as unknown as an empty string.
  const parsed = (created: unknown) => {
    const at = Date.parse(String(created ?? ""));
    return Number.isFinite(at) && at >= Date.UTC(2000, 0, 1) ? at : undefined;
  };
  const inBounds = (created: unknown) => {
    const at = parsed(created);
    if (at === undefined) return true;
    return (bounds.since === undefined || at >= bounds.since) && (bounds.until === undefined || at <= bounds.until);
  };
  const stacks = await retryTransient("stack list", () => getStackList(token, apiBase));
  const serverData = await retryTransient("server list", () =>
    fetchRuntimeApi<LifecycleRecord[] | { servers?: LifecycleRecord[] }>(token, "/api/v1/servers", apiBase),
  );
  const servers = Array.isArray(serverData) ? serverData : (serverData.servers ?? []);
  const ids = (rows: Array<Record<string, any>>) =>
    rows.map((row) => String(row.id ?? "").trim()).filter(Boolean).sort();
  const managedStacks = stacks.filter((stack: Record<string, any>) =>
    lower(stack.provider_id) === providerId &&
    (lower(stack.runtime_lane) === "monthly-runtime" || lower(stack.server_mode) === "monthly-runtime") &&
    inBounds(stack.created));
  const liveServers = servers.filter((server: Record<string, any>) =>
    // provider_id appears only once a provider VM ref exists; a planned,
    // provisioning or failed managed row names its provider in provider.ref.
    [lower(server.provider_id), lower(server.provider?.ref)].some((value) =>
      value === providerId || value.startsWith(`${providerId}:`) || value.startsWith(`${providerId}/`)) &&
    !server.lifecycle?.ended_at &&
    !["decommissioned", "ended", "removed", "deleted"].includes(lower(server.lifecycle?.state)) &&
    inBounds(server.created_at));
  return {
    stack_ids: ids(managedStacks),
    server_ids: ids(liveServers),
    details: {
      stacks: managedStacks.map((stack: Record<string, any>) => ({ id: stack.id, status: stack.status, created: stack.created,
        created_known: parsed(stack.created) !== undefined, lease_id: stack.lease_id || null })),
      servers: liveServers.map((server: Record<string, any>) => ({ id: server.id, state: server.lifecycle?.state, created_at: server.created_at, lease_id: server.provider?.lease_id || null })),
    },
  };
}

// The structured cleanup record a failed window run is released with
// (paid-journey-receipts.yml cleanup_for_run): what this attempt created and
// whether its removal or absence was read back through the product.
async function writeManagedCleanupLedger(
  providerId: "centron" | "ionos",
  ledger: Record<string, unknown>,
) {
  const document = {
    schema: "homelab.managed-cleanup-ledger/v1",
    provider_id: providerId,
    recorded_at: new Date().toISOString(),
    ...ledger,
  };
  await mkdir(ARTIFACTS_DIR, { recursive: true });
  await writeFile(
    path.join(ARTIFACTS_DIR, `managed-cleanup-ledger-${providerId}.json`),
    `${JSON.stringify(document, null, 2)}\n`,
  );
  await attachJson(`managed-cleanup-ledger-${providerId}.json`, document);
}

function exactManagedRecoveryLeaseId(
  stack: Record<string, unknown>,
  operations: RuntimeStackOperationsPayload,
) {
  const projected = String(stack.lease_id ?? "").trim();
  if (projected) return projected;

  const stackId = String(stack.id ?? "").trim();
  const foundationLeases = new Set(
    (operations.servers ?? [])
      .filter((server) => {
        const serverStackId = String(server.stack_id ?? "").trim();
        const role = String(server.role ?? "")
          .trim()
          .toLowerCase();
        return (
          (!serverStackId || serverStackId === stackId) &&
          (role === "primary" || role === "foundation")
        );
      })
      .map((server) => String(server.lease_id ?? "").trim())
      .filter(Boolean),
  );
  return foundationLeases.size === 1 ? [...foundationLeases][0] : "";
}

async function getStackList(token: RuntimeBearer, apiBase = API_BASE) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(apiBase, "/api/v1/stacks"),
  );
  if (!response.ok) {
    throw new Error(`List stacks failed with HTTP ${response.status}`);
  }
  const json = await response.json();
  return (json.data ?? json) as Array<Record<string, unknown>>;
}

async function waitForStack(
  token: RuntimeBearer,
  stackId: string,
  predicate: (stack: Record<string, unknown>) => boolean,
  timeoutMs = 240_000,
  apiBase = API_BASE,
) {
  const deadline = Date.now() + timeoutMs;
  let last: Record<string, unknown> | undefined;
  while (Date.now() < deadline) {
    const stacks = await getStackList(token, apiBase);
    last = stacks.find((stack) => stack.id === stackId);
    if (last && predicate(last)) return last;
    await delay(2_000);
  }
  throw new Error(
    `Timed out waiting for stack ${stackId}; last=${JSON.stringify(last)}`,
  );
}

async function waitForJobTerminal(
  token: RuntimeBearer,
  jobId: string,
  timeoutMs = 600_000,
  apiBase = API_BASE,
  managedObservation?: {
    onJob: (job: Record<string, unknown>) => void;
  },
) {
  const observation = createJobObservation(
    timeoutMs,
    managedObservation ? MANAGED_RUNTIME_BUDGETS.rolloutMs : undefined,
    Date.now(),
    managedObservation
      ? MANAGED_RUNTIME_BUDGETS.backendVerificationMs
      : undefined,
  );
  let last: Record<string, unknown> | undefined;
  let lastProgressSignature = "";
  let lastProgressLoggedAt = 0;
  let phase = "preparation";
  try {
    while (observation.remaining() > 0) {
      last = await getJob(
        token,
        jobId,
        apiBase,
        observation.snapshot().deadline_ms,
      );
      const observed = observation.observe(last);
      managedObservation?.onJob(last);
      if (managedObservation && observed.phase !== phase) {
        phase = observed.phase;
        managedObservationPhase(
          phase === "verification" ? "backend verification" : "rollout",
          (phase === "verification"
            ? MANAGED_RUNTIME_BUDGETS.backendVerificationMs
            : MANAGED_RUNTIME_BUDGETS.rolloutMs) + 30_000,
        );
      }
      const state = String(last.state ?? "");
      const progressSignature = [
        state,
        last.current_step ?? last.step,
        last.message,
        last.error,
        last.error_message,
      ]
        .map((value) => String(value ?? ""))
        .join("|");
      if (
        progressSignature !== lastProgressSignature ||
        Date.now() - lastProgressLoggedAt > 30_000
      ) {
        logRuntimeE2E("provision job progress", {
          job_id: jobId,
          state,
          current_step: last.current_step ?? last.step,
          phase: observed.phase,
          deadline: new Date(observed.deadline_ms).toISOString(),
          message: last.message,
          error: last.error,
          error_message: last.error_message,
        });
        lastProgressSignature = progressSignature;
        lastProgressLoggedAt = Date.now();
      }
      if (observed.terminal_observed && !observed.expired) return last;
      await delay(Math.min(3_000, observation.remaining()));
    }
    throw new Error(
      `Timed out waiting for job ${jobId} (${observation.snapshot().phase} observation); ${runtimeJobFailureSummary(last ?? {}).slice(0, 2400)}`,
    );
  } finally {
    let finalReadError: string | undefined;
    // One bounded read closes the poll/deadline race for custody evidence.
    // Expiry stays latched: a late terminal snapshot never turns timeout into PASS.
    if (managedObservation && observation.snapshot().expired) {
      try {
        const finalJob = await getJob(
          token,
          jobId,
          apiBase,
          Date.now() + 15_000,
        );
        observation.observe(finalJob);
        managedObservation.onJob(finalJob);
      } catch (error) {
        finalReadError = redactText(String(error)).slice(0, 2400);
      }
    }
    const observed = observation.snapshot();
    await attachJson(
      `job-${jobId}-observation.json`,
      redactObject({
        job_id: jobId,
        phase: observed.phase,
        deadline: new Date(observed.deadline_ms).toISOString(),
        expired: observed.expired,
        terminal_observed: observed.terminal_observed,
        last_job: observed.last_job,
        final_read_error: finalReadError,
      }),
    );
  }
}

async function getJob(
  token: RuntimeBearer,
  jobId: string,
  apiBase = API_BASE,
  deadline = Date.now() + 120_000,
) {
  // A control-plane restart or edge hiccup answers with a network error, a
  // 5xx, or an HTML error page. That is not a job outcome: keep polling
  // within the caller's deadline instead of ending the observation early.
  let transientFailures = 0;
  for (let attempt = 0; attempt < 4; attempt += 1) {
    let response: Response;
    let text: string;
    let json: Record<string, any> | undefined;
    try {
      response = await authorizedFetch(
        token,
        runtimeApiUrl(apiBase, `/api/v1/jobs/${encodeURIComponent(jobId)}`),
        {
          signal: AbortSignal.timeout(
            Math.max(1, Math.min(30_000, deadline - Date.now())),
          ),
        },
      );
      text = await response.text();
      json = text ? JSON.parse(text) : {};
    } catch (error) {
      response = new Response(null, { status: 599 });
      text = error instanceof Error ? error.message : String(error);
    }
    const transient = json === undefined || response.status >= 500;
    if (transient && deadline - Date.now() > 5_000) {
      transientFailures += 1;
      attempt -= 1; // transient reads do not use up the rate-limit retries
      logRuntimeE2E("transient job read, retrying", {
        job_id: jobId,
        status: response.status,
        transient_failures: transientFailures,
      });
      await delay(
        Math.min(
          5_000 * Math.min(transientFailures, 6),
          deadline - Date.now() - 1_000,
        ),
      );
      continue;
    }
    if (response.ok && json) {
      return (json.data ?? json) as Record<string, unknown>;
    }
    if (response.status === 429 && attempt < 3) {
      const retryAfterSeconds = Number(response.headers.get("retry-after"));
      await delay(
        Number.isFinite(retryAfterSeconds) && retryAfterSeconds > 0
          ? Math.max(
              0,
              Math.min(
                retryAfterSeconds * 1_000,
                30_000,
                deadline - Date.now(),
              ),
            )
          : Math.max(0, Math.min(5_000 * (attempt + 1), deadline - Date.now())),
      );
      continue;
    }
    throw new Error(
      `Read job ${jobId} failed with HTTP ${response.status}: ${text}`,
    );
  }
  throw new Error(`Read job ${jobId} exhausted rate-limit retries`);
}

async function fetchRuntimeApi<T>(
  token: RuntimeBearer,
  path: string,
  apiBase = API_BASE,
  deadline = Date.now() + 30_000,
): Promise<T> {
  const response = await authorizedFetch(token, runtimeApiUrl(apiBase, path), {
    signal: AbortSignal.timeout(
      Math.max(1, Math.min(30_000, deadline - Date.now())),
    ),
  });
  const text = await response.text();
  const json = text ? JSON.parse(text) : {};
  if (!response.ok) {
    throw new Error(
      `Runtime API GET ${path} failed with HTTP ${response.status}: ${text}`,
    );
  }
  return (json.data ?? json) as T;
}

// The worker list is paginated (20 per page by default, ordered by worker id)
// and keeps a row for every lease the owner decommissioned, so a fresh managed
// node can be on a later page.
async function listRuntimeWorkers(
  bearer: RuntimeBearer,
  apiBase = API_BASE,
): Promise<RuntimeWorkerRecord[]> {
  const workers: RuntimeWorkerRecord[] = [];
  for (let page = 1; page <= 50; page += 1) {
    const path = `/api/v1/workers?per_page=100&page=${page}`;
    const response = await authorizedFetch(
      bearer,
      runtimeApiUrl(apiBase, path),
      { signal: AbortSignal.timeout(30_000) },
    );
    const text = await response.text();
    if (!response.ok) {
      throw new Error(
        `Runtime API GET ${path} failed with HTTP ${response.status}: ${text}`,
      );
    }
    const json = text ? JSON.parse(text) : {};
    const rows = json.data ?? json;
    if (!Array.isArray(rows)) break;
    workers.push(...rows);
    const total = Number(json.meta?.total ?? 0);
    if (rows.length === 0 || !(total > workers.length)) break;
  }
  return workers;
}

// Read the owner-bound native receipt. Terminal server aggregates remain for
// audit, so their presence is not a cleanup failure or a substitute for proof.
class ManagedRuntimeCleanupReadbackError extends Error {
  readonly lastReadback: MonthlyRuntimeCleanupReadback | undefined;

  constructor(
    cause: unknown,
    lastReadback: MonthlyRuntimeCleanupReadback | undefined,
  ) {
    super(cause instanceof Error ? cause.message : String(cause), { cause });
    this.name = "ManagedRuntimeCleanupReadbackError";
    this.lastReadback = lastReadback;
  }
}

async function waitForManagedRuntimeCleanupReadback(args: {
  token: RuntimeBearer;
  apiBase: string;
  stackId: string;
  leaseId: string;
  timeoutMs?: number;
}): Promise<MonthlyRuntimeCleanupReadback> {
  const deadline = Date.now() + (args.timeoutMs ?? 120_000);
  let last: MonthlyRuntimeCleanupReadback | undefined;
  try {
    while (Date.now() < deadline) {
      last = await fetchRuntimeApi<MonthlyRuntimeCleanupReadback>(
        args.token,
        `/api/v1/monthly-runtimes/${encodeURIComponent(args.leaseId)}/cleanup-readback`,
        args.apiBase,
        deadline,
      );
      if (
        last?.lease_id === args.leaseId &&
        last.lease?.desired_terminal &&
        last.lease.observed_terminal &&
        last.server?.bound &&
        last.server.terminal &&
        last.provider_operation?.found &&
        last.provider_operation.terminal &&
        last.provider_operation.absence_evidence_ref?.trim() &&
        last.provider_operation.capacity_released
      ) {
        return last;
      }
      await delay(2_000);
    }
    throw new Error(
      `Timed out waiting for native managed cleanup stack=${args.stackId} lease=${args.leaseId}; last=${JSON.stringify(redactObject(last))}`,
    );
  } catch (error) {
    throw new ManagedRuntimeCleanupReadbackError(error, last);
  }
}

async function waitForManagedRuntimeInventoryEvidence(args: {
  token: RuntimeBearer;
  apiBase: string;
  stackId: string;
  stackName: string;
  leaseId: string;
  timeoutMs?: number;
}) {
  const deadline = Date.now() + (args.timeoutMs ?? 120_000);
  let lastWorkers: RuntimeWorkerRecord[] = [];
  let lastOperations: RuntimeStackOperationsPayload | undefined;
  let lastRegistry: RuntimeRegistryServicePayload | undefined;

  while (Date.now() < deadline) {
    lastWorkers = await listRuntimeWorkers(args.token, args.apiBase);
    // The lease binds the node; which projection produced the row
    // (worker registry, canonical server) is not part of the contract.
    const worker = lastWorkers.find((item) => item.lease_id === args.leaseId);
    lastOperations = await fetchRuntimeApi<RuntimeStackOperationsPayload>(
      args.token,
      `/api/v1/stacks/${encodeURIComponent(args.stackId)}/operations`,
      args.apiBase,
    );
    lastRegistry = await fetchRuntimeApi<RuntimeRegistryServicePayload>(
      args.token,
      "/api/v1/registry/services",
      args.apiBase,
    );
    const server = (lastOperations.servers ?? []).find(
      (item) => item.lease_id === args.leaseId,
    );
    const operationServices = lastOperations.services ?? [];
    const services = lastRegistry.services ?? [];
    const registryServices = MANAGED_DOCUMENTS_MEDIA
      ? services.filter((service) =>
        Boolean(server?.server_id) &&
        service.kit_deployment_id === args.stackId &&
        service.server_id === server?.server_id,
      )
      : servicesForStack(services, args.stackId, args.stackName);
    const runningServices = numericRuntimeKpi(
      lastOperations.kpis,
      "running_services",
    );
    const serviceUrls = uniqueRuntimeServiceUrls([
      ...operationServices,
      ...registryServices,
    ]);
    const documentsMediaReady = !MANAGED_DOCUMENTS_MEDIA || (
      Number(server?.capabilities?.memory_total_bytes) > 0 &&
      Number(server?.capabilities?.disk_total_bytes) > 0 &&
      DOCUMENTS_MEDIA_GOALS.every((goal) =>
        registryServices.some((service) => service.application_key === goal),
      )
    );
    if (
      worker &&
      server &&
      operationServices.length > 0 &&
      registryServices.length > 0 &&
      runningServices > 0 &&
      serviceUrls.length > 0 &&
      documentsMediaReady
    ) {
      // Enrollment is proven earlier by the monthly-runtime status. Here the
      // node must be approved, connected and bound to this stack.
      expect(worker.approved).toBe(true);
      expect(worker.status).toBe("connected");
      expect(worker.runtime_lane).toBe("monthly-runtime");
      expect(server.assignment).toBe("stack");
      expect(server.approved).toBe(true);
      expect(server.status).toBe("connected");
      expect(operationServices.length).toBeGreaterThan(0);
      expect(registryServices.length).toBeGreaterThan(0);
      expect(runningServices).toBeGreaterThan(0);
      expect(serviceUrls.length).toBeGreaterThan(0);
      const evidence = {
        workers: {
          matched: worker,
          managed_runtime_rows: lastWorkers.filter(
            (item) => item.runtime_lane === "monthly-runtime",
          ),
        },
        stack_operations: {
          matched_server: server,
          readiness: lastOperations.readiness,
          kpis: lastOperations.kpis,
          services: operationServices,
        },
        service_registry: {
          services: registryServices,
        },
        service_urls: serviceUrls,
        release_contract: {
          stackkit: MANAGED_RUNTIME_STACKKIT,
          operation_services: operationServices.length,
          registry_services: registryServices.length,
          running_services: runningServices,
        },
      };
      await attachJson(
        "kombify-cloud-managed-runtime-inventory.json",
        redactObject(evidence),
      );
      return evidence;
    }
    await delay(2_000);
  }

  throw new Error(
    `Timed out waiting for managed-runtime inventory lease=${args.leaseId}; workers=${JSON.stringify(lastWorkers)} operations=${JSON.stringify(lastOperations)} registry=${JSON.stringify(lastRegistry)}`,
  );
}

async function assertProStandardDocumentsMediaRollout(args: {
  session: GatewaySessionKeeper;
  server: RuntimeStackOperationServer;
  stackId: string;
  release: string;
  services: RuntimeStackOperationService[];
  workloadEnvelope?: DocumentsMediaWorkloadEnvelope;
}) {
  const capabilities = args.server.capabilities;
  expect(capabilities?.provider).toBe("ionos");
  expect(capabilities?.cpu_cores).toBe(2);
  expect(capabilities?.runtime_offering_id).toBe(DOCUMENTS_MEDIA_OFFERING);
  const gibibyte = 1024 ** 3;
  const memoryBytes = Number(capabilities?.memory_total_bytes);
  const diskBytes = Number(capabilities?.disk_total_bytes);
  // Guard observes usable guest memory and filesystem size after OS overhead.
  expect(memoryBytes).toBeGreaterThanOrEqual(7.5 * gibibyte);
  expect(memoryBytes).toBeLessThanOrEqual(8 * gibibyte);
  expect(diskBytes).toBeGreaterThanOrEqual(100 * gibibyte);
  expect(diskBytes).toBeLessThanOrEqual(120 * gibibyte);

  const read = () => fetchRuntimeApi<UseCaseConfigurationView>(
    args.session,
    `/api/v1/stacks/${encodeURIComponent(args.stackId)}/use-cases/configuration`,
    args.session.apiBase,
  );
  await expect.poll(async () => (await read()).expected_spec_hash, {
    timeout: 60_000,
  }).toMatch(/^sha256:[0-9a-f]{64}$/);
  const inspected = await read();
  expect(inspected.kit_deployment_id).toBe(args.stackId);
  expect(args.release).toMatch(/^v\d+\.\d+\.\d+$/);
  expect(inspected.release_version.replace(/^v/, "")).toBe(args.release.slice(1));
  for (const [useCase, want] of Object.entries(DOCUMENTS_MEDIA_ALTERNATIVES)) {
    const installed = inspected.use_cases.find((entry) => entry.id === useCase);
    expect(installed?.workloads.map((workload) => workload.alternative)).toContain(want);
  }
  const registeredKeys = args.services.map((service) => service.application_key);
  expect(registeredKeys).toEqual(expect.arrayContaining(DOCUMENTS_MEDIA_GOALS));

  // Verify live endpoint readiness for Cloudreve (files), full Immich (photos),
  // and Jellyfin (media) on the real provisioned Pro Standard package.
  const serviceByGoal = new Map<string, RuntimeStackOperationService>();
  for (const goal of DOCUMENTS_MEDIA_GOALS) {
    const match = args.services.find(
      (svc) => svc.application_key === goal || svc.application_key === DOCUMENTS_MEDIA_ALTERNATIVES[goal as keyof typeof DOCUMENTS_MEDIA_ALTERNATIVES],
    );
    if (match) serviceByGoal.set(goal, match);
  }
  const probeUrl = async (
    svc: RuntimeStackOperationService | undefined,
    pathSuffix: string,
    expectedBody?: string,
  ) => {
    const base = String(svc?.url ?? "").trim().replace(/\/+$/, "");
    if (!base) return null;
    const response = await fetch(`${base}${pathSuffix}`, {
      redirect: "manual",
      signal: AbortSignal.timeout(15_000),
    });
    const body = await response.text();
    const isDirect200 = response.status === 200;
    const bodyMatched = expectedBody
      ? body.toLowerCase().includes(expectedBody.toLowerCase())
      : body.trim().length > 0;
    return {
      url: `${base}${pathSuffix}`,
      status: response.status,
      ok: isDirect200 && bodyMatched,
    };
  };
  const [filesProbe, photosProbe, mediaProbe] = await Promise.all([
    probeUrl(serviceByGoal.get("files"), "/api/v3/site/ping"),
    probeUrl(serviceByGoal.get("photos"), "/api/server/ping", "pong"),
    probeUrl(serviceByGoal.get("media"), "/health"),
  ]);
  for (const [goal, probe] of [["files", filesProbe], ["photos", photosProbe], ["media", mediaProbe]] as const) {
    expect(probe, `${goal} live service endpoint URL must be present and reachable`).not.toBeNull();
    expect(probe!.status, `${goal} probe ${probe!.url} must return HTTP 200 without redirect`).toBe(200);
    expect(probe!.ok, `${goal} live service endpoint ${probe!.url} responded with unexpected status/body (${probe!.status})`).toBe(true);
  }
  const photosConfig = inspected.use_cases.find((entry) => entry.id === "photos");
  expect(photosConfig?.workloads.some((w) => w.alternative === "immich")).toBe(true);

  let envelope = args.workloadEnvelope;
  if (!envelope) {
    const recRes = await authorizedFetch(
      args.session,
      runtimeApiUrl(args.session.apiBase, "/api/v1/unifier/recommendations"),
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          surface: "easy",
          deployment_lane: "saas",
          goals: DOCUMENTS_MEDIA_GOALS,
          services: [],
          use_case_settings: { photos: { backend: "immich" } },
          server_fit: { provider_id: "ionos", offering_id: DOCUMENTS_MEDIA_OFFERING },
        }),
        signal: AbortSignal.timeout(30_000),
      },
    );
    expect(recRes.status, "Documents & Media workload envelope readback").toBe(200);
    const recData = (await recRes.json()) as { data: WizardRecommendationResult };
    envelope = recData.data?.pro_starters?.["documents-media"]?.workload_envelope;
  }
  expect(envelope, "pro_starters['documents-media'].workload_envelope must be defined").toBeDefined();

  await attachJson("pro-standard-documents-media-rollout.json", {
    provider: "ionos",
    runtime_offering: DOCUMENTS_MEDIA_OFFERING,
    release: inspected.release_version,
    applied_spec_hash: inspected.expected_spec_hash,
    observed_guest: { cpu_cores: 2, memory_bytes: memoryBytes, disk_bytes: diskBytes },
    installed_alternatives: DOCUMENTS_MEDIA_ALTERNATIVES,
    registered_application_keys: DOCUMENTS_MEDIA_GOALS,
    workload_probes: { files: filesProbe, photos: photosProbe, media: mediaProbe },
    supported_playback_modes: envelope!.supported_playback_modes,
    max_concurrent_workloads: envelope!.max_concurrent_workloads,
    scope: "package_application_and_endpoint_rollout",
  });
}

async function assertProStandardDocumentsMediaAuthority(session: GatewaySessionKeeper) {
  const [, claims] = (await session.token()).split(".");
  const identity = claims
    ? lifecycleRecord(Buffer.from(claims, "base64url").toString("utf8"))
    : {};
  const fixtureSubject = process.env.TEST_PRO_DOCUMENTS_MEDIA_USER_ID?.trim();
  if (!fixtureSubject || identity.sub !== fixtureSubject) {
    throw new Error("The Gateway session is not the exact isolated Documents & media Pro fixture");
  }
  expect(identity["https://kombify.io/tier"], "the test owner is on real Pro").toBe("pro");
  const featuresClaim =
    identity["https://kombify.io/features"] ??
    identity.features ??
    identity.entitlements;
  const hasAllYouNeed = Array.isArray(featuresClaim)
    ? featuresClaim.includes("cloud.runtime.credits.ayn")
    : Boolean(
        featuresClaim &&
          typeof featuresClaim === "object" &&
          (featuresClaim as Record<string, unknown>)["cloud.runtime.credits.ayn"],
      );
  expect(hasAllYouNeed, "the Pro fixture must not hold cloud.runtime.credits.ayn").toBe(false);
  const admitted = await fetchRuntimeApi<{
    provider_id?: string;
    request_bound?: boolean;
    admission_preflight?: boolean;
  }>(
    session,
    "/api/v1/managed-runtimes/authority?provider_id=ionos",
    session.apiBase,
  );
  expect(admitted).toMatchObject({
    provider_id: "ionos",
    request_bound: true,
    admission_preflight: true,
  });
  const premiumProbeRes = await authorizedFetch(
    session,
    runtimeApiUrl(session.apiBase, "/api/v1/unifier/recommendations"),
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        surface: "easy",
        deployment_lane: "saas",
        goals: DOCUMENTS_MEDIA_GOALS,
        services: [],
        server_fit: { provider_id: "ionos", offering_id: "monthly-runtime-premium" },
      }),
      signal: AbortSignal.timeout(30_000),
    },
  );
  expect(premiumProbeRes.status, "monthly-runtime-premium behavioral entitlement probe").toBe(200);
  const premiumProbeBody = (await premiumProbeRes.json()) as { data: WizardRecommendationResult };
  expect(premiumProbeBody.data?.server_fit?.status).toBe("does_not_fit");
  expect(premiumProbeBody.data?.server_fit?.refusal_class).toBe("entitlement");
}

async function assertProStandardDocumentsMediaPackage(
  session: GatewaySessionKeeper,
): Promise<DocumentsMediaWorkloadEnvelope | undefined> {
  const selection: WizardRecommendationRequest = {
    surface: "easy",
    deployment_lane: "saas",
    goals: DOCUMENTS_MEDIA_GOALS,
    services: [],
    use_case_settings: { photos: { backend: "immich" } },
    server_fit: { provider_id: "ionos", offering_id: DOCUMENTS_MEDIA_OFFERING },
  };
  const response = await authorizedFetch(
    session,
    runtimeApiUrl(session.apiBase, "/api/v1/unifier/recommendations"),
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(selection),
      signal: AbortSignal.timeout(30_000),
    },
  );
  expect(response.status, "Memory Cube S authority readback").toBe(200);
  const { data } = (await response.json()) as { data: WizardRecommendationResult };
  expect(data?.server_fit, "the fixture must have the Memory Cube S flag before ordering").toMatchObject(
    DOCUMENTS_MEDIA_PACKAGE,
  );
  expect(data?.pro_starters?.["documents-media"]?.recommended_full).toBe(true);
  expect(data?.pro_starters?.family?.deferred_goals).toContain("smart-home");
  expect(data?.pro_starters?.["self-employed"]?.deferred_goals).toContain("ai");

  // Verify Infinity without AYN names limiting workload and never offers an unentitled paid upgrade.
  const infinityRes = await authorizedFetch(
    session,
    runtimeApiUrl(session.apiBase, "/api/v1/unifier/recommendations"),
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        surface: "easy",
        deployment_lane: "saas",
        goals: ["files", "photos", "media", "vault", "smart-home", "ai", "dev"],
        services: [],
        server_fit: { provider_id: "ionos", offering_id: "monthly-runtime-standard" },
      }),
      signal: AbortSignal.timeout(30_000),
    },
  );
  expect(infinityRes.ok, `Infinity recommendation without AYN failed with HTTP ${infinityRes.status}`).toBe(true);
  const infBody = (await infinityRes.json()) as { data: WizardRecommendationResult };
  expect(infBody.data?.server_fit?.status).toBe("does_not_fit");
  const recovery = infBody.data?.server_fit?.recovery;
  expect(recovery, "Infinity refusal without AYN must return a concrete recovery").toBeDefined();
  expect(recovery!.action).not.toBe("switch_offering");
  await attachJson("pro-standard-documents-media-package.json", DOCUMENTS_MEDIA_PACKAGE);
  return data?.pro_starters?.["documents-media"]?.workload_envelope;
}

async function runManagedServiceActionEvidence(args: {
  token: RuntimeBearer;
  apiBase: string;
  stackId: string;
  stackName: string;
  services: RuntimeStackOperationService[];
}) {
  const service = args.services.find(
    (candidate) =>
      Boolean(candidate.id) &&
      Number(candidate.inventory_revision ?? 0) > 0 &&
      candidate.allowed_actions?.includes("restart") &&
      candidate.allowed_actions.includes("logs"),
  );
  if (!service?.id || !service.inventory_revision) {
    // Decision (kombify-Techstack-j7fd.5, reversible): Homelab only mirrors
    // the capabilities StackKits declares in the inventory, so a Guard-managed
    // Cloud Kit that declares none cannot prove service Day-2. The lane records
    // that explicitly as not proven instead of failing every managed run; once
    // StackKits declares restart+logs the branch below proves them again.
    const notDeclared = {
      status: "not_declared" as const,
      reason:
        "no managed service declared both restart and logs; service Day-2 is not proven for this kit",
      services: args.services.map((candidate) => ({
        service_key: candidate.name,
        declared_actions: candidate.allowed_actions ?? [],
      })),
    };
    await attachJson("kombify-cloud-managed-service-actions.json", notDeclared);
    return notDeclared;
  }

  const invoke = async (
    action: "restart" | "logs",
    inventoryRevision: number,
    idempotencyKey: string,
  ) => {
    const response = await authorizedFetch(
      args.token,
      runtimeApiUrl(
        args.apiBase,
        // A log read is its own read operation, never a service action.
        `/api/v1/registry/services/${encodeURIComponent(service.id!)}/${action === "logs" ? "logs" : "actions"}`,
      ),
      {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "Idempotency-Key": idempotencyKey,
        },
        body: JSON.stringify(
          action === "logs"
            ? { expected_inventory_revision: inventoryRevision, limit: 100 }
            : { action, expected_inventory_revision: inventoryRevision },
        ),
      },
    );
    const text = await response.text();
    const json = text ? JSON.parse(text) : {};
    if (response.status !== 202) {
      throw new Error(
        `Managed service ${action} failed with HTTP ${response.status}: ${text}`,
      );
    }
    return (json.data ?? json) as ManagedServiceActionResponse;
  };

  const restartKey = `runtime-e2e-${args.stackId}-${service.id}-restart`;
  const restart = await invoke(
    "restart",
    service.inventory_revision,
    restartKey,
  );
  const replay = await invoke(
    "restart",
    service.inventory_revision,
    restartKey,
  );
  // A restart is one governed action card (its only write path): the
  // response names the card and its execution, and the card is read back.
  expect(restart.job_id).toBeTruthy();
  expect(restart.action_card_id).toBeTruthy();
  expect(replay.job_id).toBe(restart.job_id);
  expect(replay.action_card_id).toBe(restart.action_card_id);
  const cardDeadline = Date.now() + 180_000;
  type RestartCard = { status?: string; completed_at?: string };
  let restartCard: RestartCard = {};
  while (Date.now() < cardDeadline) {
    restartCard = await fetchRuntimeApi<RestartCard>(
      args.token,
      `/v1/ril/action-cards/${encodeURIComponent(String(restart.action_card_id))}`,
      args.apiBase,
    );
    if (["completed", "failed", "denied"].includes(String(restartCard.status))) {
      break;
    }
    await delay(2_000);
  }
  expect(restartCard.status).toBe("completed");
  // The card stamps completed_at when it turns terminal (same write that sets
  // updated_at); it is the time this restart finished.
  expect(typeof restartCard.completed_at).toBe("string");

  // The inventory revision moves only when the reported inventory materially
  // changes (platform-s00qn), and a restart can leave the service exactly as
  // it was reported; every accepted inventory still refreshes its observation
  // time, which the Guard stamps on its own clock. So the service is read once
  // the card is terminal, and a later observation at the same or a newer
  // revision proves the inventory saw it again after the restart.
  const initialRevision = service.inventory_revision;
  const readRestartedService = async () => {
    const registry = await fetchRuntimeApi<RuntimeRegistryServicePayload>(
      args.token,
      "/api/v1/registry/services",
      args.apiBase,
    );
    return servicesForStack(
      registry.services ?? [],
      args.stackId,
      args.stackName,
    ).find((candidate) => candidate.id === service.id);
  };
  const baselineService = await readRestartedService();
  expect(
    baselineService,
    "the restarted service is still in the registry",
  ).toBeTruthy();
  const baselineObservedAt = Date.parse(baselineService?.observed_at ?? "");
  expect(
    Number.isFinite(baselineObservedAt),
    "the service reports when the inventory last observed it",
  ).toBe(true);
  const observedAfterRestart = (candidate?: RuntimeStackOperationService) =>
    Number(candidate?.inventory_revision ?? 0) >= initialRevision &&
    Date.parse(candidate?.observed_at ?? "") > baselineObservedAt;
  const deadline = Date.now() + 120_000;
  let convergedService: RuntimeStackOperationService | undefined;
  while (Date.now() < deadline) {
    convergedService = await readRestartedService();
    if (observedAfterRestart(convergedService)) {
      break;
    }
    await delay(2_000);
  }
  if (
    !convergedService?.inventory_revision ||
    !observedAfterRestart(convergedService)
  ) {
    throw new Error(
      `Managed service restart completed without a newer inventory observation for ${service.id}`,
    );
  }

  const logsKey = `runtime-e2e-${args.stackId}-${service.id}-logs`;
  const logsAction = await invoke(
    "logs",
    convergedService.inventory_revision,
    logsKey,
  );
  expect(logsAction.job_id).toBeTruthy();
  const logsJob = await waitForJobTerminal(
    args.token,
    String(logsAction.job_id),
    180_000,
    args.apiBase,
  );
  expect(logsJob.state).toBe("completed");
  const logs = await fetchRuntimeApi<ManagedServiceLogsResponse>(
    args.token,
    `/api/v1/registry/services/${encodeURIComponent(service.id)}/logs?limit=100`,
    args.apiBase,
  );
  expect(logs.status).toBe("completed");
  expect(Array.isArray(logs.entries)).toBe(true);
  expect((logs.entries ?? []).length).toBeLessThanOrEqual(100);

  const evidence = {
    service_id: service.id,
    service_key: service.name,
    declared_actions: service.allowed_actions,
    initial_inventory_revision: service.inventory_revision,
    converged_inventory_revision: convergedService.inventory_revision,
    restart_finished_at: restartCard.completed_at,
    baseline_observed_at: baselineService?.observed_at,
    converged_observed_at: convergedService.observed_at,
    restart_job_id: restart.job_id,
    replay_job_id: replay.job_id,
    logs_job_id: logsAction.job_id,
    logs_status: logs.status,
    log_entry_count: logs.entries?.length ?? 0,
    next_cursor_present: Boolean(logs.next_cursor),
  };
  await attachJson("kombify-cloud-managed-service-actions.json", evidence);
  return evidence;
}

function servicesForStack(
  services: RuntimeStackOperationService[],
  stackId: string,
  stackName: string,
) {
  return services.filter(
    (service) =>
      service.stack_id === stackId ||
      service.stack_name === stackName ||
      service.stack_name === stackId,
  );
}

function numericRuntimeKpi(
  kpis: Record<string, unknown> | undefined,
  key: string,
) {
  const value = Number(kpis?.[key] ?? 0);
  return Number.isFinite(value) ? value : 0;
}

function runtimeServiceLabel(service: RuntimeStackOperationService) {
  return (
    service.display_name ||
    service.application_name ||
    service.name ||
    service.id ||
    "service"
  );
}

function uniqueRuntimeServiceUrls(services: RuntimeStackOperationService[]) {
  return Array.from(
    new Set(
      services
        .map((service) => String(service.url ?? "").trim())
        .filter((url) => url.length > 0),
    ),
  );
}

async function waitForProvisionJob(
  token: RuntimeBearer,
  scenario: RuntimeScenario,
  stack: { stack_id: string; job_id?: string },
  timeoutMs = 600_000,
  apiBase = API_BASE,
  onJob?: (job: Record<string, unknown>) => void,
) {
  if (!stack.job_id) {
    throw new Error(`${scenario} stack creation did not return a job_id`);
  }
  const job = await waitForJobTerminal(
    token,
    stack.job_id,
    timeoutMs,
    apiBase,
    onJob ? { onJob } : undefined,
  );
  await attachJson(`${scenario}-provision-job.json`, redactObject(job));
  if (job.state !== "completed") {
    throw new Error(
      `${scenario} provision job ${stack.job_id} ended with ${String(job.state)}: ${runtimeJobFailureSummary(job)}`,
    );
  }
  return job;
}

function isTerminalJobState(state: unknown) {
  return ["completed", "failed", "canceled", "cancelled"].includes(
    String(state ?? "")
      .trim()
      .toLowerCase(),
  );
}

function runtimeJobFailureSummary(job: Record<string, unknown>) {
  const fields = [
    ["current_step", job.current_step ?? job.step],
    ["message", job.message],
    ["error", job.error],
    ["error_message", job.error_message],
    ["error_details", job.error_details],
    // A refused node-side removal records what PLAN resolves now (uoe2).
    ["removal_current_plan", removalCurrentPlan(job)],
  ]
    .filter(([, value]) => String(value ?? "").trim() !== "")
    .map(([key, value]) => `${key}=${JSON.stringify(String(value))}`);
  if (fields.length === 0) return JSON.stringify(redactObject(job));
  return redactText(fields.join("; "));
}

function removalCurrentPlan(job: Record<string, unknown>) {
  const result = job.result as Record<string, unknown> | undefined;
  const failure = result?.local_stackkit_removal_failure as
    | Record<string, unknown>
    | undefined;
  return failure?.current_plan ? JSON.stringify(failure.current_plan) : "";
}

async function waitForWorkerByHostname(
  token: string,
  hostname: string,
  timeoutMs = 90_000,
): Promise<RuntimeWorkerRecord> {
  const deadline = Date.now() + timeoutMs;
  let lastWorkers: RuntimeWorkerRecord[] = [];
  while (Date.now() < deadline) {
    lastWorkers = (await listWorkersViaApi(
      token,
      API_BASE,
    )) as RuntimeWorkerRecord[];
    // A host that was connected and detached before keeps its revoked row.
    const worker = lastWorkers.find((item) => item.hostname === hostname && item.status !== "revoked");
    if (worker?.id) return worker;
    await delay(2_000);
  }
  throw new Error(
    `Timed out waiting for worker hostname=${hostname}; last=${JSON.stringify(lastWorkers)}`,
  );
}

async function waitForApprovedWorker(
  token: string,
  workerId: string,
  timeoutMs = 60_000,
): Promise<RuntimeWorkerRecord> {
  const deadline = Date.now() + timeoutMs;
  let last: RuntimeWorkerRecord | undefined;
  while (Date.now() < deadline) {
    const workers = (await listWorkersViaApi(
      token,
      API_BASE,
    )) as RuntimeWorkerRecord[];
    last = workers.find((item) => item.id === workerId);
    if (last?.approved === true) return last;
    await delay(2_000);
  }
  throw new Error(
    `Timed out waiting for approved worker ${workerId}; last=${JSON.stringify(last)}`,
  );
}

async function registerWorkerThroughInstallScript(
  token: string,
  scenario: Extract<RuntimeScenario, "install-command" | "connect-remote">,
  resource: ProvisionedDropletResource,
) {
  const expectedHostname = (
    await runSSH(
      resource.ip,
      resource.keyPair.privateKeyPath,
      "hostname",
      30_000,
    )
  ).stdout.trim();
  const pairing = await createPairingTokenViaApi(
    token,
    API_BASE,
    `runtime-e2e-${scenario}-${resource.droplet.id}`,
    60,
  );
  // The dashboard command pins the served Guard binary (threat model F4);
  // the journey runs the same pinned command.
  const pinsResponse = await fetch(`${API_BASE}/api/v1/workers/install-pins`, {
    headers: { Authorization: `Bearer ${token}` },
  });
  expect(pinsResponse.ok).toBe(true);
  const pins = ((await pinsResponse.json()) as any)?.data?.pins ?? {};
  const binaryPin = Object.keys(pins)
    .sort()
    .map((arch) => `${arch}=${pins[arch]}`)
    .join(",");
  expect(pins.amd64).toMatch(/^[a-f0-9]{64}$/);
  const installCommand = [
    `curl -fsSL ${shellQuote(`${API_BASE}/install.sh`)} |`,
    `KOMBI_SERVER=${shellQuote(API_BASE)}`,
    `KOMBI_TOKEN=${shellQuote(pairing.token)}`,
    `HOMELAB_BINARY_SHA256=${shellQuote(binaryPin)}`,
    "sh",
  ].join(" ");
  const result = await runSSH(
    resource.ip,
    resource.keyPair.privateKeyPath,
    installCommand,
    180_000,
  );
  await attachText(
    `${scenario}-install-command.log`,
    redactText(`${result.stdout}\n${result.stderr}`),
  );
  const worker = await waitForWorkerByHostname(token, expectedHostname);
  await approveWorkerViaApi(token, worker.id, API_BASE);
  const approved = await waitForApprovedWorker(token, worker.id);
  expect(approved.hostname).toBe(expectedHostname);
  expect(approved.approved).toBe(true);
  return {
    worker: approved,
    install_command_redacted: redactText(installCommand),
  };
}

// Hosted Homelab never serves fleet-wide diagnostics to a customer: the
// status and health reads answer one documented tenant-isolation refusal
// (security: isolate hosted monitoring metrics by tenant, #2213). A customer
// reads their nodes through the stack operations, the server aggregate and the
// monitoring pages instead.
async function expectHostedMonitorDiagnosticsRefused(
  token: RuntimeBearer,
  read: "status" | "health",
  apiBase = API_BASE,
) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(apiBase, `/api/v1/monitor/${read}`),
  );
  const text = await response.text();
  const json = text ? JSON.parse(text) : {};
  expect(response.status, text).toBe(403);
  expect(json.error?.details?.error_code).toBe(
    "tenant_diagnostics_unavailable",
  );
  return {
    http_status: response.status,
    error_code: json.error.details.error_code,
    reason_code: json.error.details.reason_code,
  };
}

async function getMonitorAlertRulesViaApi(
  token: RuntimeBearer,
  apiBase = API_BASE,
) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(apiBase, "/api/v1/monitor/alerts/rules"),
  );
  const text = await response.text();
  const json = text ? JSON.parse(text) : {};
  if (!response.ok) {
    throw new Error(
      `Read monitor alert rules failed with HTTP ${response.status}: ${text}`,
    );
  }
  return (json.data ?? json) as Record<string, unknown>[];
}

async function validateMonitoringUi(
  page: Page,
  token: RuntimeBearer,
  scenario: RuntimeScenario,
  opts: { minConnectedAgents?: number; apiBase?: string } = {},
) {
  const apiBase = opts.apiBase ?? API_BASE;
  const status = await expectHostedMonitorDiagnosticsRefused(
    token,
    "status",
    apiBase,
  );
  await attachJson(`${scenario}-monitor-status.json`, redactObject(status));
  const health = await expectHostedMonitorDiagnosticsRefused(
    token,
    "health",
    apiBase,
  );
  await attachJson(`${scenario}-monitor-health.json`, redactObject(health));
  const alertRules = await getMonitorAlertRulesViaApi(token, apiBase);
  await attachJson(
    `${scenario}-monitor-alert-rules.json`,
    redactObject(alertRules),
  );

  await page.goto("/monitoring", { waitUntil: "domcontentloaded" });
  await expect(page.getByTestId("monitoring-page")).toBeVisible();

  // The start page is the availability surface: current state per node, then
  // the history derived from the transition timeline. It deliberately depends
  // on no metrics backend, so it must render even when the TSDB is empty.
  await expect(page.getByTestId("monitoring-section-right-now")).toBeVisible();
  await expect(page.getByTestId("monitoring-node-summary").first()).toBeVisible(
    {
      timeout: 60_000,
    },
  );
  // All three axes are read together and never collapsed.
  await expect(
    page
      .getByTestId("monitoring-node-summary")
      .first()
      .getByTestId("monitoring-node-axis"),
  ).toHaveCount(3);
  await expect(
    page.getByTestId("monitoring-section-availability"),
  ).toBeVisible();
  await expect(page.getByTestId("monitoring-availability-ratio")).toBeVisible();
  await expect(page.getByTestId("monitoring-section-ribbons")).toBeVisible();
  await expect(page.getByTestId("monitoring-section-episodes")).toBeVisible();

  // The metrics pipeline proof moved to the per-server detail, where the
  // panels are driven by the same range-query endpoint the OTLP baseline used
  // to report on. Asserting the rendered panels proves the query path
  // end-to-end rather than a summary string about it.
  // Navigate from the inventory card rather than a ribbon row: the ribbon
  // comes from the availability projection, which legitimately omits a node
  // with no recorded transition in the window.
  const firstNode = page.getByTestId("monitoring-node-summary").first();
  await expect(firstNode).toBeVisible({ timeout: 60_000 });
  const firstServerId = await firstNode.getAttribute("data-server-id");
  expect(firstServerId, "the first node card names its server").toBeTruthy();
  await firstNode.click();
  // The card opens the server detail; its "History & metrics" link opens the
  // per-server monitoring page (navigation pass, #3521).
  await page.locator(`a[href="/monitoring/${firstServerId}"]`).first().click();
  await expect(page.getByTestId("server-monitoring-page")).toBeVisible({
    timeout: 60_000,
  });
  await expect(page.getByTestId("server-monitoring-axis")).toHaveCount(3);
  await expect(
    page.getByTestId("server-monitoring-panel").first(),
  ).toBeVisible();
  // A node whose window carries no recorded transition legitimately has no
  // ratio; the page must then say so rather than render neither.
  await expect(page.getByTestId("server-monitoring-history")).toBeVisible();
  // Every alert rule the API reports is in scope for at least one node, so the
  // detail page must render the same population the API returned.
  if (alertRules.length > 0) {
    await expect(page.getByTestId("server-monitoring-alerts")).toBeVisible();
  }
  await attachScreenshot(page, `runtime-${scenario}-server-monitoring.png`);
  await page.goto("/monitoring", { waitUntil: "domcontentloaded" });

  if ((opts.minConnectedAgents ?? 0) > 0) {
    await expect
      .poll(
        () =>
          page
            .locator(
              '[data-testid="monitoring-node-summary"][data-connection="connected"]',
            )
            .count(),
        {
          message:
            "fresh canonical Guard connections must be reflected in the monitoring UI",
          timeout: 60_000,
        },
      )
      .toBeGreaterThanOrEqual(opts.minConnectedAgents ?? 0);
  }

  await attachScreenshot(page, `runtime-${scenario}-monitoring.png`);
}

async function numericMetricValue(page: Page, testId: string) {
  const raw =
    (await page
      .getByTestId(testId)
      .getByTestId("metric-card-value")
      .textContent()) ?? "";
  const numeric = Number(raw.replace(/[^0-9.-]/g, ""));
  return Number.isFinite(numeric) ? numeric : 0;
}

async function validateUserOwnedPostSetupUi(args: {
  page: Page;
  token: string;
  scenario: Extract<RuntimeScenario, "install-command" | "connect-remote">;
  stackName: string;
  worker: RuntimeWorkerRecord;
}) {
  await args.page.goto("/stacks", { waitUntil: "domcontentloaded" });
  await expect(args.page.getByTestId("stacks-dashboard")).toBeVisible();
  await expect(
    args.page.getByText(args.stackName, { exact: false }),
  ).toBeVisible();
  await expect(args.page.getByTestId("worker-management-card")).toBeVisible({
    timeout: 60_000,
  });
  await expect(args.page.getByTestId("worker-connected-count")).toContainText(
    /[1-9]/,
    { timeout: 60_000 },
  );
  await expect(
    args.page
      .getByTestId("approved-worker-row")
      .filter({ hasText: args.worker.hostname }),
  ).toBeVisible({ timeout: 60_000 });
  await expect(args.page.getByTestId("deploy-homelab-button")).toBeEnabled({
    timeout: 60_000,
  });
  await attachScreenshot(args.page, `runtime-${args.scenario}-stacks.png`);
  await validateMonitoringUi(args.page, args.token, args.scenario, {
    minConnectedAgents: 1,
  });
}

async function validateManagedRuntimePostSetupUi(args: {
  page: Page;
  token: RuntimeBearer;
  apiBase: string;
  stackId: string;
  stackName: string;
  leaseId: string;
  inventory: Awaited<ReturnType<typeof waitForManagedRuntimeInventoryEvidence>>;
}) {
  // The services page shows applications as cards and lists the host's
  // observed units (systemd, unclassified rows) apart, so the primary service
  // is the first one that belongs to an application of this stack.
  const primaryService = args.inventory.service_registry.services.find(
    (service) =>
      service.application_key !== "system" &&
      service.management_state !== "observed",
  );
  expect(
    primaryService,
    "the managed stack reports an application service",
  ).toBeTruthy();
  const primaryServiceLabel =
    primaryService?.application_name ||
    (primaryService ? runtimeServiceLabel(primaryService) : "");

  // `/stacks` lands on the owner's one Homelab dashboard: it lists the stack
  // and carries the operations section with the running-services count. The
  // lease's own controls are on its server's page.
  await args.page.goto("/stacks", { waitUntil: "domcontentloaded" });
  await expect(args.page.getByTestId("stacks-dashboard")).toBeVisible();
  await expect(
    args.page.getByText(args.stackName, { exact: false }),
  ).toBeVisible();
  try {
    await expect(
      args.page.getByTestId("stack-operations-dashboard"),
    ).toBeVisible({ timeout: 60_000 });
    await expect
      .poll(() => numericMetricValue(args.page, "stack-running-services-kpi"), {
        message: "stack operations must expose running services",
        timeout: 60_000,
      })
      .toBeGreaterThan(0);
  } finally {
    // Runtime runs keep no trace or failure screenshot, so the dashboard is
    // captured whether or not the section appeared.
    await attachScreenshot(args.page, "runtime-kombify-cloud-stacks.png");
  }

  await args.page.goto(
    `/services?kit_deployment_id=${encodeURIComponent(args.stackId)}`,
    {
      waitUntil: "domcontentloaded",
    },
  );
  await expect(args.page.getByTestId("services-page")).toBeVisible({
    timeout: 60_000,
  });
  await expect(
    args.page.getByTestId("runtime-service-card").first(),
  ).toBeVisible({ timeout: 60_000 });
  // The page lists every application of the homelab, grouped by server, so
  // the primary application is looked up on this stack's server.
  await expect(
    args.page
      .locator(
        `[data-testid="runtime-service-group"][data-runtime-target-id="${primaryService?.server_id ?? ""}"]`,
      )
      .getByTestId("runtime-service-card")
      .filter({ hasText: primaryServiceLabel })
      .first(),
  ).toBeVisible({ timeout: 60_000 });
  await attachScreenshot(args.page, "runtime-kombify-cloud-services.png");
  await validateMonitoringUi(args.page, args.token, "kombify-cloud", {
    apiBase: args.apiBase,
  });
}

async function destroyRuntimeStackViaApi(
  token: RuntimeBearer,
  stackId?: string,
  apiBase = API_BASE,
) {
  if (!stackId) return;
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(
      apiBase,
      `/api/v1/stacks/${encodeURIComponent(stackId)}/destroy`,
    ),
    {
      method: "POST",
      signal: AbortSignal.timeout(15_000),
    },
  );
  if (response.status === 404) return;
  const text = await response.text();
  if (!response.ok) {
    throw new Error(
      `Destroy runtime stack ${stackId} failed with HTTP ${response.status}: ${text}`,
    );
  }
  const json = text ? JSON.parse(text) : {};
  const data = json.data ?? json;
  const jobId = String(data.job_id ?? "").trim();
  if (!jobId) {
    throw new Error(
      `Destroy runtime stack ${stackId} was accepted without a job_id`,
    );
  }
  const job = await waitForJobTerminal(token, jobId, 300_000, apiBase);
  await attachJson(
    `destroy-${stackId}-job.json`,
    redactObject({
      ...job,
      stack_id: stackId,
      terminal_provider_readback_required: true,
    }),
  );
  if (job.state !== "completed") {
    throw new Error(
      `Destroy runtime stack ${stackId} job ${jobId} ended with ${String(job.state)}: ${runtimeJobFailureSummary(job)}`,
    );
  }
  return job;
}

async function createSSHKeyPair(label: string) {
  const dir = await mkdtemp(path.join(tmpdir(), "homelab-runtime-e2e-"));
  const privateKeyPath = path.join(dir, "id_ed25519");
  await execFileAsync("ssh-keygen", [
    "-t",
    "ed25519",
    "-N",
    "",
    "-C",
    label,
    "-f",
    privateKeyPath,
  ]);
  await chmod(privateKeyPath, 0o600).catch(() => undefined);
  return {
    dir,
    privateKeyPath,
    publicKey: await readFile(`${privateKeyPath}.pub`, "utf8"),
  };
}

async function provisionDroplet(
  client: DigitalOceanRuntimeClient,
  scenario: RuntimeScenario,
) {
  const runId = runtimeRunId();
  const keyPair = await createSSHKeyPair(`homelab-e2e-${scenario}-${runId}`);
  let sshKey: DigitalOceanSSHKey | undefined;
  let droplet: DigitalOceanDroplet | undefined;
  try {
    await client.ensureTag(DO_TAG);
    sshKey = await client.createSSHKey(
      `homelab-e2e-${scenario}-${runId}`,
      keyPair.publicKey,
    );
    droplet = await client.createDroplet({
      name: `homelab-e2e-${scenario}-${runId}`.slice(0, 63),
      scenario,
      sshKeyId: sshKey.id,
    });
    const ready = await client.waitForPublicIPv4(droplet.id);
    await waitForSSH(ready.ip, keyPair.privateKeyPath);
    await runSSH(
      ready.ip,
      keyPair.privateKeyPath,
      [
        "cloud-init status --wait >/dev/null 2>&1 || true",
        "command -v curl >/dev/null 2>&1 || (apt-get update && apt-get install -y curl ca-certificates)",
        "echo ready",
      ].join(" && "),
    );
    return {
      droplet: ready.droplet,
      ip: ready.ip,
      sshKey,
      keyPair,
    };
  } catch (err) {
    await client.deleteDroplet(droplet?.id).catch(() => undefined);
    await client.deleteSSHKey(sshKey?.id).catch(() => undefined);
    await rm(keyPair.dir, { recursive: true, force: true }).catch(
      () => undefined,
    );
    throw err;
  }
}

// A disposable server is reached as root with any host key. A declared
// existing server (PinnedSSHTarget) is reached as its own user, only through
// its pinned host key.
interface PinnedSSHTarget {
  user: string;
  knownHostsPath: string;
}

function sshArgs(
  host: string,
  privateKeyPath: string,
  remoteCommand?: string,
  pinned?: PinnedSSHTarget,
) {
  const args = [
    "-i",
    privateKeyPath,
    "-o",
    "BatchMode=yes",
    "-o",
    pinned ? "StrictHostKeyChecking=yes" : "StrictHostKeyChecking=no",
    "-o",
    `UserKnownHostsFile=${pinned ? pinned.knownHostsPath : SSH_USER_KNOWN_HOSTS}`,
    ...(pinned ? ["-o", "IdentitiesOnly=yes", "-F", "/dev/null"] : []),
    "-o",
    "ConnectTimeout=10",
    `${pinned ? pinned.user : "root"}@${host}`,
  ];
  if (remoteCommand) args.push(remoteCommand);
  return args;
}

async function waitForSSH(
  host: string,
  privateKeyPath: string,
  timeoutMs = 180_000,
) {
  const deadline = Date.now() + timeoutMs;
  let last = "";
  while (Date.now() < deadline) {
    try {
      const result = await execFileAsync(
        "ssh",
        sshArgs(host, privateKeyPath, "echo ssh-ready"),
        {
          timeout: 15_000,
        },
      );
      if (result.stdout.includes("ssh-ready")) return;
    } catch (err) {
      last = String(
        (err as { stderr?: string; message?: string }).stderr ??
          (err as Error).message,
      );
    }
    await delay(5_000);
  }
  throw new Error(`Timed out waiting for SSH on ${host}: ${last}`);
}

async function runSSH(
  host: string,
  privateKeyPath: string,
  command: string,
  timeout = 120_000,
  pinned?: PinnedSSHTarget,
) {
  try {
    return await execFileAsync("ssh", sshArgs(host, privateKeyPath, command, pinned), {
      timeout,
      maxBuffer: 1024 * 1024,
    });
  } catch (err) {
    const detail = err as {
      stdout?: string;
      stderr?: string;
      message?: string;
    };
    throw new Error(
      `SSH command failed: ${detail.message ?? ""}\n${detail.stdout ?? ""}\n${detail.stderr ?? ""}`,
    );
  }
}

async function cleanupDropletResource(
  client: DigitalOceanRuntimeClient,
  resource?: Awaited<ReturnType<typeof provisionDroplet>>,
) {
  if (!resource) return;
  await client.deleteDroplet(resource.droplet.id).catch(() => undefined);
  await client.deleteSSHKey(resource.sshKey.id).catch(() => undefined);
  await rm(resource.keyPair.dir, { recursive: true, force: true }).catch(
    () => undefined,
  );
}

// The layout journey's owner servers come from one supplier per run
// (HOMELAB_E2E_OWNER_SERVER_PROVIDER): DigitalOcean droplets or centron
// ccloud VPS. Either way the test plays the owner bringing their own machine;
// Homelab meets it only through the install command.
interface OwnerServer {
  ip: string;
  keyPair: Awaited<ReturnType<typeof createSSHKeyPair>>;
  // A declared existing server: its own user and pinned host key.
  ssh?: PinnedSSHTarget;
  release: () => Promise<void>;
  // Reads the supplier: true once no machine of this server remains.
  isAbsent?: () => Promise<boolean>;
}

// B3: one declared protected local server, reached through its governed SSH
// custody (the workflow resolves it from the lab device inventory). The host
// key is pinned before the first login; the run never deletes the server.
const LOCAL_ANCHOR_TARGET_ID = String(process.env.HOMELAB_E2E_LOCAL_TARGET_ID ?? "").trim();

interface LocalAnchorIdentity {
  hostname: string;
  machine_id_sha256: string;
  boot_id: string;
}

interface LocalLifecycleReceipt {
  schemaVersion: "homelab.local-lifecycle-receipt/v1";
  targetId: string;
  kit: string;
  testSourceCommit: string;
  startedAt: string;
  finishedAt: string;
  custody: {
    hostKeyPinned: boolean;
    hostKeyFingerprint: string;
    before: LocalAnchorIdentity | null;
    after: LocalAnchorIdentity | null;
  };
  steps: Record<string, Record<string, unknown>>;
}

async function localAnchorFromEnv() {
  const host = String(process.env.HOMELAB_E2E_LOCAL_TARGET_HOST ?? "").trim();
  const user = String(process.env.HOMELAB_E2E_LOCAL_TARGET_SSH_USER ?? "").trim();
  const keyFile = String(process.env.HOMELAB_E2E_LOCAL_TARGET_SSH_KEY_FILE ?? "").trim();
  const rawPin = String(process.env.HOMELAB_E2E_LOCAL_TARGET_HOSTKEY_SHA256 ?? "").trim().replace(/=+$/, "");
  const pin = rawPin.startsWith("SHA256:") ? rawPin : `SHA256:${rawPin}`;
  if (!host || !user || !keyFile || !/^SHA256:[A-Za-z0-9+/]{43}$/.test(pin)) {
    throw new Error(
      "local_anchor_custody_missing: HOMELAB_E2E_LOCAL_TARGET_HOST, _SSH_USER, _SSH_KEY_FILE and _HOSTKEY_SHA256 are required",
    );
  }
  const dir = await mkdtemp(path.join(tmpdir(), "homelab-local-anchor-"));
  const knownHostsPath = path.join(dir, "known_hosts");
  const scanned = (await execFileAsync("ssh-keyscan", ["-T", "10", "-t", "ed25519", host], { timeout: 30_000 })).stdout
    .split("\n")
    .find((line) => line && !line.startsWith("#"));
  if (!scanned) throw new Error("local_anchor_unreachable");
  await writeFile(knownHostsPath, `${scanned}\n`, { mode: 0o600 });
  const fingerprint = (await execFileAsync("ssh-keygen", ["-lf", knownHostsPath])).stdout.split(/\s+/)[1] ?? "";
  if (fingerprint !== pin) throw new Error("local_anchor_host_key_mismatch");
  const ssh: PinnedSSHTarget = { user, knownHostsPath };
  const server: OwnerServer = {
    ip: host,
    keyPair: { dir, privateKeyPath: keyFile, publicKey: "" },
    ssh,
    // The declared server is never deleted: releasing it drops only the
    // run's own known_hosts copy.
    release: async () => undefined,
  };
  const identity = async (): Promise<LocalAnchorIdentity> => {
    const out = (
      await runSSH(
        host,
        keyFile,
        "hostname; sha256sum /etc/machine-id | cut -d' ' -f1; cat /proc/sys/kernel/random/boot_id",
        30_000,
        ssh,
      )
    ).stdout.trim().split("\n");
    return { hostname: out[0] ?? "", machine_id_sha256: out[1] ?? "", boot_id: out[2] ?? "" };
  };
  return {
    server,
    fingerprint,
    identity,
    release: () => rm(dir, { recursive: true, force: true }).catch(() => undefined),
  };
}

function ownerServerSupplierFromEnv(): {
  provider: string;
  provision: (index: number) => Promise<OwnerServer>;
} {
  const provider = (
    process.env.HOMELAB_E2E_OWNER_SERVER_PROVIDER ?? "digitalocean"
  )
    .trim()
    .toLowerCase();
  if (provider === "centron") {
    const client = centronClientFromEnv();
    return {
      provider,
      provision: (index) => provisionCentronServer(client, index),
    };
  }
  if (provider !== "digitalocean") {
    throw new Error(`Unknown owner server provider: ${provider}`);
  }
  const client = digitalOceanClientFromEnv();
  return {
    provider,
    provision: async () => {
      const resource = await provisionDroplet(client, "install-command");
      return {
        ip: resource.ip,
        keyPair: resource.keyPair,
        release: () => cleanupDropletResource(client, resource),
      };
    },
  };
}

// centron ccloud, as Homelab's verified adapter uses it
// (internal/provideradapters/centron): ccloud ignores the requested hostname,
// so a server is found again only by its unique tag (at most 20 characters),
// and it is deleted by the hostname ccloud assigned.
const CENTRON_API = "https://ccenter.centron.de/api/v1";
const CENTRON_TAG = "homelab-e2e";
// 4 vCPU / 8 GB per node: the 4 GB host floor plus the use cases.
const CENTRON_SIZE = { cores: 4, memoryGB: 8, diskGB: 80 };

interface CentronServer {
  hostname: string;
  building: boolean;
  deleting: boolean;
  ip: string;
}

class CentronRuntimeClient {
  private token = "";
  private tokenTill = 0;

  constructor(
    private readonly clientId: string,
    private readonly clientSecret: string,
    readonly pool: string,
    readonly image: string,
  ) {}

  private async bearer() {
    if (this.token && Date.now() < this.tokenTill - 60_000) return this.token;
    const response = await fetch(`${CENTRON_API}/oauth/token`, {
      method: "POST",
      headers: {
        accept: "application/json",
        "content-type": "application/x-www-form-urlencoded",
      },
      body: new URLSearchParams({
        grant_type: "client_credentials",
        client_id: this.clientId,
        client_secret: this.clientSecret,
      }),
    });
    const body = (await response.json().catch(() => ({}))) as {
      access_token?: string;
      expires_in?: number;
    };
    if (!response.ok || !body.access_token) {
      throw new Error(
        `centron token request failed with HTTP ${response.status}`,
      );
    }
    this.token = body.access_token;
    this.tokenTill = Date.now() + Math.max(120, body.expires_in ?? 600) * 1000;
    return this.token;
  }

  private async request(method: string, endpoint: string, body?: unknown) {
    const response = await fetch(`${CENTRON_API}${endpoint}`, {
      method,
      headers: {
        Authorization: `Bearer ${await this.bearer()}`,
        accept: "application/json",
        ...(body === undefined ? {} : { "content-type": "application/json" }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await response.text();
    let json: any = {};
    try {
      json = text ? JSON.parse(text) : {};
    } catch {
      json = {};
    }
    return { status: response.status, json };
  }

  async createServer(tag: string, publicKey: string) {
    const { status } = await this.request("POST", "/ccloud/servers", {
      pool: this.pool,
      hostname: tag,
      cores: CENTRON_SIZE.cores,
      memory: CENTRON_SIZE.memoryGB,
      disks: [CENTRON_SIZE.diskGB],
      image: this.image,
      sshkey: publicKey.trim(),
      type: "unmanaged",
      tags: [CENTRON_TAG, tag],
    });
    if (status < 200 || status >= 300) {
      throw new Error(`centron create for ${tag} failed with HTTP ${status}`);
    }
  }

  async serversByTag(tag: string): Promise<CentronServer[]> {
    const { status, json } = await this.request(
      "GET",
      `/ccloud/servers?tag=${encodeURIComponent(tag)}`,
    );
    if (status === 404) return [];
    if (status < 200 || status >= 300) {
      throw new Error(
        `centron server read for ${tag} failed with HTTP ${status}`,
      );
    }
    return ((json.data ?? []) as Array<Record<string, any>>)
      .filter((server) => (server.tags ?? []).includes(tag))
      .map((server) => ({
        hostname: String(server.hostname ?? "").trim(),
        building: Boolean(server.build_in_progress),
        deleting: Boolean(server.deletion_in_progress),
        ip: centronPublicIPv4(server),
      }));
  }

  async deleteServer(hostname: string) {
    const { status } = await this.request(
      "DELETE",
      `/ccloud/servers/${encodeURIComponent(hostname)}`,
      { hostname },
    );
    if (status !== 404 && (status < 200 || status >= 300)) {
      throw new Error(
        `centron delete of ${hostname} failed with HTTP ${status}`,
      );
    }
  }
}

function centronPublicIPv4(server: Record<string, any>) {
  for (const adapter of server.network_adapters ?? []) {
    for (const address of adapter.ip_addresses ?? []) {
      const ip = String(address.ip ?? "").trim();
      const octets = ip.split(".").map(Number);
      if (
        octets.length !== 4 ||
        octets.some((octet) => !(octet >= 0 && octet <= 255))
      )
        continue;
      const [a = -1, b = -1] = octets;
      const privateRange =
        a === 10 ||
        a === 127 ||
        (a === 172 && b >= 16 && b <= 31) ||
        (a === 192 && b === 168) ||
        (a === 100 && b >= 64 && b <= 127) ||
        (a === 169 && b === 254);
      if (!privateRange) return ip;
    }
  }
  return "";
}

function centronClientFromEnv() {
  const clientId = (process.env.KOMBISIM_CENTRON_CLIENT_ID ?? "").trim();
  const clientSecret = (
    process.env.KOMBISIM_CENTRON_CLIENT_SECRET ?? ""
  ).trim();
  const pool = (process.env.KOMBISIM_CENTRON_POOL ?? "").trim();
  if (!clientId || !clientSecret || !pool) {
    throw new Error(
      "Missing centron credentials. Configure KOMBISIM_CENTRON_CLIENT_ID, KOMBISIM_CENTRON_CLIENT_SECRET and KOMBISIM_CENTRON_POOL.",
    );
  }
  return new CentronRuntimeClient(
    clientId,
    clientSecret,
    pool,
    (process.env.HOMELAB_E2E_CENTRON_IMAGE ?? "ubuntu-24").trim(),
  );
}

// The lane passes its run tag (kte2e-<run id>); each server adds -<index>.
function centronServerTag(index: number) {
  if (
    process.env.GITHUB_ACTIONS === "true" &&
    !process.env.HOMELAB_E2E_CENTRON_RUN_TAG
  ) {
    throw new Error(
      "HOMELAB_E2E_CENTRON_RUN_TAG is required in CI so the lane's cleanup finds these servers",
    );
  }
  const prefix = (
    process.env.HOMELAB_E2E_CENTRON_RUN_TAG ??
    `kte2e-${Date.now().toString(36)}`
  ).trim();
  const tag = `${prefix}-${index}`;
  if (!/^[a-z0-9][a-z0-9-]{3,19}$/.test(tag)) {
    throw new Error(
      `centron tag ${tag} is not a ccloud tag of at most 20 characters`,
    );
  }
  return tag;
}

async function deleteCentronServers(client: CentronRuntimeClient, tag: string) {
  // ccloud creates asynchronously, so absence counts after two empty reads;
  // the window lane's cleanup step is the authoritative readback.
  const deadline = Date.now() + 180_000;
  let empty = 0;
  for (;;) {
    let servers: CentronServer[] | undefined;
    try {
      servers = await client.serversByTag(tag);
    } catch {
      servers = undefined;
    }
    if (servers?.length === 0) {
      empty += 1;
      if (empty >= 2) return;
    } else {
      empty = 0;
      for (const server of (servers ?? []).filter(
        (item) => item.hostname && !item.deleting,
      )) {
        await client.deleteServer(server.hostname).catch(() => undefined);
      }
    }
    if (Date.now() > deadline) {
      throw new Error(`centron servers tagged ${tag} remain after 3 minutes`);
    }
    await delay(20_000);
  }
}

async function provisionCentronServer(
  client: CentronRuntimeClient,
  index: number,
): Promise<OwnerServer> {
  const tag = centronServerTag(index);
  const keyPair = await createSSHKeyPair(`homelab-e2e-${tag}`);
  const release = async () => {
    await deleteCentronServers(client, tag).catch(() => undefined);
    await rm(keyPair.dir, { recursive: true, force: true }).catch(
      () => undefined,
    );
  };
  try {
    await client.createServer(tag, keyPair.publicKey);
    const deadline = Date.now() + 1_200_000;
    let server: CentronServer | undefined;
    while (!server) {
      const found = await client.serversByTag(tag);
      if (found.length > 1) {
        throw new Error(`centron created ${found.length} servers for ${tag}`);
      }
      const candidate = found[0];
      if (found.length === 1 && candidate && !candidate.building && candidate.ip) {
        server = candidate;
        break;
      }
      if (Date.now() > deadline) {
        throw new Error(`centron server ${tag} was not ready after 20 minutes`);
      }
      await delay(15_000);
    }
    logRuntimeE2E("centron owner server ready", {
      tag,
      hostname: server.hostname,
    });
    await waitForSSH(server.ip, keyPair.privateKeyPath, 600_000);
    await runSSH(
      server.ip,
      keyPair.privateKeyPath,
      [
        "cloud-init status --wait >/dev/null 2>&1 || true",
        "command -v curl >/dev/null 2>&1 || (apt-get update && apt-get install -y curl ca-certificates)",
        "echo ready",
      ].join(" && "),
    );
    return {
      ip: server.ip,
      keyPair,
      release,
      isAbsent: async () => (await client.serversByTag(tag)).length === 0,
    };
  } catch (err) {
    await release();
    throw err;
  }
}

function digitalOceanClientFromEnv() {
  const token =
    process.env.DIGITALOCEAN_TOKEN ??
    process.env.DO_TOKEN ??
    process.env.KOMBISIM_DIGITALOCEAN_API_TOKEN;
  if (!token) {
    throw new Error(
      "Missing DigitalOcean token. Configure DIGITALOCEAN_TOKEN, DO_TOKEN, or KOMBISIM_DIGITALOCEAN_API_TOKEN before running runtime E2E.",
    );
  }
  return new DigitalOceanRuntimeClient(token);
}

function publicIPv4(droplet: DigitalOceanDroplet) {
  return droplet.networks?.v4?.find((network) => network.type === "public")
    ?.ip_address;
}

function runtimeRunId() {
  return new Date()
    .toISOString()
    .replace(/[^0-9]/g, "")
    .slice(0, 14);
}

function boundedPositiveInteger(
  value: string | undefined,
  fallback: number,
  max: number,
) {
  const parsed = Number.parseInt(String(value ?? ""), 10);
  if (!Number.isFinite(parsed) || parsed <= 0) return fallback;
  return Math.min(parsed, max);
}

function delay(ms: number) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function shellQuote(value: string) {
  return `'${value.replace(/'/g, "'\"'\"'")}'`;
}

function firstProductURL(...values: Array<string | undefined>) {
  for (const value of values) {
    const normalized = normalizeURL(value);
    if (normalized && isLiveHTTPSURL(normalized)) return normalized;
  }
  return "";
}

function normalizeURL(value: string | undefined) {
  const raw = value?.trim();
  if (!raw) return "";
  try {
    const parsed = new URL(raw);
    parsed.hash = "";
    parsed.search = "";
    return parsed.toString().replace(/\/+$/g, "");
  } catch {
    return "";
  }
}

function requireLiveProductURL(label: string, value: string) {
  const normalized = normalizeURL(value);
  if (!normalized) {
    throw new Error(`${label} URL is required for SaaS Runtime E2E.`);
  }
  const parsed = new URL(normalized);
  if (parsed.protocol !== "https:" || isLoopbackURL(normalized)) {
    throw new Error(
      `${label} URL must be a real HTTPS product origin, got ${normalized}. Runtime E2E does not run against localhost/self-hosted targets.`,
    );
  }
  return normalized;
}

function isLiveHTTPSURL(value: string) {
  const parsed = new URL(value);
  return parsed.protocol === "https:" && !isLoopbackURL(value);
}

function isLoopbackURL(value: string) {
  const host = new URL(value).hostname.toLowerCase();
  return host === "localhost" || host === "127.0.0.1" || host === "::1";
}

function redactObject(value: unknown) {
  return scrubSensitiveValue(value);
}

function redactText(value: string) {
  return sanitizeSensitiveText(value);
}

function logRuntimeE2E(message: string, details: Record<string, unknown>) {
  console.log(
    `[runtime-e2e] ${message}: ${redactText(JSON.stringify(details))}`,
  );
}

// Playwright measures test timeouts from the test start. Each transition sets
// an absolute deadline for the current bounded phase; afterEach owns a fresh
// cleanup window even when the test itself times out.
const managedPhaseOrigins = new WeakMap<object, number>();
function managedObservationPhase(phase: string, budgetMs: number) {
  const info = test.info();
  const now = performance.now();
  const origin = managedPhaseOrigins.get(info) ?? now;
  managedPhaseOrigins.set(info, origin);
  const elapsed = now - origin;
  test.setTimeout(elapsed + budgetMs);
  logRuntimeE2E("phase started", {
    phase,
    budget_ms: budgetMs,
    deadline: new Date(Date.now() + budgetMs).toISOString(),
  });
}

function assertNoProviderSecrets(record: unknown) {
  const text = JSON.stringify(record).toLowerCase();
  for (const forbidden of [
    "digitalocean_token",
    "do_token",
    "provider_api_key",
    "client_secret",
    "private_key",
  ]) {
    expect(text).not.toContain(forbidden);
  }
}

const monthlyRuntimeLeaseProviders = [
  { id: "centron", label: "centron" },
  { id: "ionos", label: "ionos" },
] as const;

function selectedMonthlyRuntimeLeaseProviders() {
  const requested = (
    process.env.HOMELAB_RUNTIME_E2E_PROVIDER_ID ?? "all"
  ).trim();
  if (!requested || requested === "all") return monthlyRuntimeLeaseProviders;
  const selected = monthlyRuntimeLeaseProviders.filter(
    (provider) => provider.id === requested || provider.label === requested,
  );
  if (selected.length === 0) {
    throw new Error(
      `Unsupported HOMELAB_RUNTIME_E2E_PROVIDER_ID=${requested}. Expected all, centron, or ionos.`,
    );
  }
  return selected;
}

test.describe.serial("Runtime E2E scenarios", () => {
  test.use({ baseURL: PRODUCT_BASE });
  test.beforeEach(() => {
    if (PROFILE_WINDOW) {
      expect(test.info().title).toBe(MANAGED_DOCUMENTS_MEDIA_SCENARIO);
      expect(process.env.HOMELAB_RUNTIME_E2E_PROVIDER_ID).toBe("ionos");
      expect(process.env.GITHUB_ACTIONS, "provider acceptance belongs to a governed test window").toBe("true");
      expect(process.env.HOMELAB_PRO_DOCUMENTS_MEDIA_WINDOW_ID).toMatch(/^[a-z0-9][a-z0-9-]{0,79}$/);
      expect(process.env.GITHUB_SHA).toMatch(/^[a-f0-9]{40}$/);
      expect(process.env.HOMELAB_PRO_DOCUMENTS_MEDIA_CANDIDATE_SHA).toBe(process.env.GITHUB_SHA);
      if (STANDARD_PROFILE) expect(process.env.HOMELAB_E2E_EXPECTED_REVISION).toBe(process.env.GITHUB_SHA);
      expect(MANAGED_RUNTIME_RETAIN).toBe(false);
      expect(MANAGED_RUNTIME_RECOVERY_STACK_ID).toBe("");
    }
    if (EXISTING_STACK_ID && test.info().title !== EXISTING_TARGET_SCENARIO) {
      throw new Error(
        "existing_target_select_only_stack_lifecycle_add_scenario",
      );
    }
    if (REQUIRE_NATIVE_HOST_PREP && !/^kombify-cloud creates a monthly runtime lease via (?:ionos|centron) and exposes runtime actions$/.test(test.info().title)) {
      throw new Error("native_host_preparation_select_fresh_managed_runtime_scenario");
    }
  });
  test("managed-capacity-cleanup releases stale Runtime E2E leases", async ({
    page,
  }) => {
    test.skip(
      process.env.HOMELAB_RUNTIME_E2E_MANAGED_CLEANUP_CONFIRM !==
        "managed-e2e-stacks",
      "Explicit managed Runtime E2E cleanup confirmation is required",
    );
    const providerId = process.env.HOMELAB_RUNTIME_E2E_PROVIDER_ID;
    if (providerId !== "centron" && providerId !== "ionos") {
      throw new Error(
        "Managed Runtime E2E cleanup requires an exact centron or ionos provider ID",
      );
    }
    await authenticateRuntimeUser("cloud", page, RUNTIME_AUTH_OPTIONS);
    const api = await captureGatewayApiSession(page);
    const stacks = await getStackList(api.token, api.apiBase);
    const candidates = managedRuntimeE2ECleanupCandidates(stacks, providerId);
    const batchSize = boundedPositiveInteger(
      process.env.HOMELAB_RUNTIME_E2E_MANAGED_CLEANUP_BATCH_SIZE,
      5,
      10,
    );
    const selected = candidates.slice(0, batchSize);
    logRuntimeE2E("managed capacity cleanup inventory", {
      provider_id: providerId,
      total_stack_count: stacks.length,
      exact_e2e_candidate_count: candidates.length,
      selected_count: selected.length,
    });
    await attachJson(`managed-capacity-cleanup-${providerId}-inventory.json`, {
      provider_id: providerId,
      total_stack_count: stacks.length,
      exact_e2e_candidate_count: candidates.length,
      selected_count: selected.length,
      candidates: candidates.map((stack) => ({
        id: stack.id,
        name: stack.name,
        status: stack.status,
        lease_id: stack.lease_id,
        provider_id: stack.provider_id,
      })),
    });
    const terminalReadbacks: Array<{
      stack_id: string;
      lease_id: string;
      destroy_job_id?: string;
      destroy_job_state?: string;
      native_cleanup_readback: MonthlyRuntimeCleanupReadback;
    }> = [];
    for (const stack of selected) {
      const stackId = String(stack.id ?? "").trim();
      if (!stackId)
        throw new Error("Managed cleanup candidate omitted stack id");
      const leaseId = String(stack.lease_id ?? "").trim();
      if (!leaseId) {
        throw new Error(
          `Managed cleanup candidate ${stackId} omitted its lease id; refusing an unbound cleanup readback`,
        );
      }
      const cleanupJob = await destroyRuntimeStackViaApi(
        api.token,
        stackId,
        api.apiBase,
      );
      const cleanupReadback = await waitForManagedRuntimeCleanupReadback({
        token: api.token,
        apiBase: api.apiBase,
        stackId,
        leaseId,
      });
      terminalReadbacks.push({
        stack_id: stackId,
        lease_id: leaseId,
        destroy_job_id: String(cleanupJob?.id ?? "") || undefined,
        destroy_job_state: String(cleanupJob?.state ?? "") || undefined,
        native_cleanup_readback: cleanupReadback,
      });
    }
    logRuntimeE2E("managed capacity cleanup batch completed", {
      provider_id: providerId,
      decommissioned_stack_count: selected.length,
      remaining_exact_e2e_candidates: Math.max(
        0,
        candidates.length - selected.length,
      ),
    });
    await attachJson(`managed-capacity-cleanup-${providerId}-result.json`, {
      provider_id: providerId,
      result: "PASS",
      decommissioned_stack_count: selected.length,
      remaining_exact_e2e_candidates: Math.max(
        0,
        candidates.length - selected.length,
      ),
      native_cleanup_readbacks: terminalReadbacks,
    });
  });

  test("managed owner stack removal removes named stacks and reads back their absence", async ({
    page,
  }) => {
    const raw = process.env.HOMELAB_RUNTIME_E2E_REMOVE_STACK_IDS ?? "";
    test.skip(!raw, "Owner stack removal runs only for named leftover stacks");
    test.setTimeout(20 * 60_000);
    const stackIds = raw.split(",").map((id) => id.trim()).filter(Boolean);
    if (stackIds.length > 10 || stackIds.some((id) => !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(id))) {
      throw new Error("HOMELAB_RUNTIME_E2E_REMOVE_STACK_IDS takes up to ten stack UUIDs");
    }
    await authenticateRuntimeUser("cloud", page, RUNTIME_AUTH_OPTIONS);
    const api = await captureGatewayApiSession(page);
    const lower = (value: unknown) => String(value ?? "").trim().toLowerCase();
    // A named stack is gone when the owner's list no longer holds it and no
    // server of it is still live (a soft-deleted stack can outlive its lease).
    const remaining = async () => {
      const stacks = await retryTransient("stack list", () => getStackList(api.token, api.apiBase));
      const serverData = await retryTransient("server list", () =>
        fetchRuntimeApi<LifecycleRecord[] | { servers?: LifecycleRecord[] }>(api.token, "/api/v1/servers", api.apiBase),
      );
      const servers = Array.isArray(serverData) ? serverData : (serverData.servers ?? []);
      return {
        stack_ids: stackIds.filter((id) => stacks.some((row: Record<string, any>) => String(row.id ?? "") === id)),
        server_ids: servers.filter((server: Record<string, any>) =>
          stackIds.includes(String(server.kit_deployment_id ?? "")) && !server.lifecycle?.ended_at &&
          !["decommissioned", "ended", "removed", "deleted"].includes(lower(server.lifecycle?.state)))
          .map((server: Record<string, any>) => String(server.id ?? "")),
      };
    };
    const before = await remaining();
    const removals: Array<Record<string, unknown>> = [];
    let after = before;
    try {
      for (const stackId of before.stack_ids) {
        const job = await destroyRuntimeStackViaApi(api.token, stackId, api.apiBase);
        removals.push({ stack_id: stackId, destroy_job_id: job?.id ?? null, destroy_job_state: job?.state ?? null });
      }
      for (const deadline = Date.now() + 600_000; Date.now() < deadline;) {
        after = await remaining();
        if (after.stack_ids.length === 0 && after.server_ids.length === 0) break;
        await delay(15_000);
      }
    } finally {
      await attachJson("managed-owner-stack-removal.json", {
        requested: stackIds, found: before, removals, remaining: after,
        outcome: after.stack_ids.length === 0 && after.server_ids.length === 0 ? "removed_and_absent" : "unproven",
      });
    }
    expect(after).toEqual({ stack_ids: [], server_ids: [] });
  });

  test("managed absence readback lists the owner's managed footprint", async ({
    page,
  }) => {
    test.skip(
      process.env.HOMELAB_RUNTIME_E2E_ABSENCE_READBACK !== "1",
      "The absence readback runs only for a cleanup proof",
    );
    test.setTimeout(25 * 60_000);
    const providerId = process.env.HOMELAB_RUNTIME_E2E_PROVIDER_ID;
    if (providerId !== "centron" && providerId !== "ionos") {
      throw new Error("The absence readback requires an exact centron or ionos provider ID");
    }
    // The earlier run's own span: rows created before it (a retained persistent
    // environment) or after it (another lane) are not its effects.
    const bound = (name: string) => {
      const value = process.env[name];
      if (!value) return undefined;
      const at = Date.parse(value);
      if (!Number.isFinite(at)) throw new Error(`${name} is not a timestamp`);
      return at;
    };
    const bounds = { since: bound("HOMELAB_RUNTIME_E2E_ABSENCE_SINCE"), until: bound("HOMELAB_RUNTIME_E2E_ABSENCE_UNTIL") };
    await authenticateRuntimeUser("cloud", page, RUNTIME_AUTH_OPTIONS);
    const api = await captureGatewayApiSession(page);
    const found = await managedOwnerFootprint(api.token, api.apiBase, providerId, bounds);
    // With explicit bounds, the run's own leftover stacks are removed through
    // the product's destroy path and, with a lease, its native cleanup readback.
    const removals: Array<Record<string, unknown>> = [];
    let footprint = found;
    try {
      if (process.env.HOMELAB_RUNTIME_E2E_ABSENCE_REMOVE === "run-leftovers" && bounds.since !== undefined && bounds.until !== undefined) {
        // Only a stack whose creation time is known to lie inside the span is destroyed.
        for (const stack of found.details.stacks.filter((row) => row.created_known)) {
          const stackId = String(stack.id ?? "").trim();
          const leaseId = String(stack.lease_id ?? "").trim();
          const job = await destroyRuntimeStackViaApi(api.token, stackId, api.apiBase);
          const readback = leaseId
            ? await waitForManagedRuntimeCleanupReadback({ token: api.token, apiBase: api.apiBase, stackId, leaseId })
            : undefined;
          removals.push({ stack_id: stackId, lease_id: leaseId || null, destroy_job_id: job?.id ?? null,
            destroy_job_state: job?.state ?? null, absence_evidence_ref: readback?.provider_operation?.absence_evidence_ref ?? null });
        }
      }
      // Destroy jobs finish asynchronously; read back until the span is empty or five minutes pass.
      for (const deadline = Date.now() + 300_000; removals.length && Date.now() < deadline;) {
        await delay(15_000);
        footprint = await managedOwnerFootprint(api.token, api.apiBase, providerId, bounds);
        if (footprint.stack_ids.length === 0 && footprint.server_ids.length === 0) break;
      }
    } finally {
      const empty = footprint.stack_ids.length === 0 && footprint.server_ids.length === 0;
      await writeManagedCleanupLedger(providerId, {
        outcome: empty ? "nothing_remaining" : "unproven",
        reason: "owner_footprint_readback",
        bounds: { since: bounds.since ? new Date(bounds.since).toISOString() : null, until: bounds.until ? new Date(bounds.until).toISOString() : null },
        found,
        removals,
        remaining: { stack_ids: footprint.stack_ids, server_ids: footprint.server_ids },
        remaining_details: footprint.details,
      });
    }
    expect({ stack_ids: footprint.stack_ids, server_ids: footprint.server_ids }).toEqual({ stack_ids: [], server_ids: [] });
  });

  test("install-command registers a real worker and validates post-setup UI", async ({
    page,
  }) => {
    const client = digitalOceanClientFromEnv();
    const auth = await authenticateRuntimeUser(
      "oneliner",
      page,
      RUNTIME_AUTH_OPTIONS,
    );
    let resource: Awaited<ReturnType<typeof provisionDroplet>> | undefined;
    let stackId = "";

    try {
      const stackName = `runtime-oneliner-${runtimeRunId()}`;
      const stack = await createRuntimeStack(
        auth.token,
        stackName,
        "install-command",
        {
          server_provisioning_mode: "install-command",
          server_connection_mode: "agent-oneliner",
          server_install_command_required: "true",
          server_mode: "user-owned",
          billing_mode: "local",
        },
        {
          nodes: [
            {
              id: "main",
              name: "main",
              role: "main",
              provider: "local",
              runtime: "docker",
            },
          ],
        },
      );
      stackId = stack.stack_id;
      await waitForProvisionJob(auth.token, "install-command", stack);
      resource = await provisionDroplet(client, "install-command");
      const registration = await registerWorkerThroughInstallScript(
        auth.token,
        "install-command",
        resource,
      );
      await validateUserOwnedPostSetupUi({
        page,
        token: auth.token,
        scenario: "install-command",
        stackName,
        worker: registration.worker,
      });
      await attachJson("install-command-artifacts.json", {
        stack_id: stack.stack_id,
        droplet_id: resource.droplet.id,
        worker_id: registration.worker.id,
        worker_hostname: registration.worker.hostname,
        install_command_redacted: registration.install_command_redacted,
        post_setup_validated: [
          "worker registry",
          "stack dashboard worker management",
          "deploy readiness",
          "monitoring dashboard",
        ],
      });
    } finally {
      await cleanupDropletResource(client, resource);
      if (stackId) {
        await destroyRuntimeStackViaApi(auth.token, stackId).catch(
          () => undefined,
        );
      }
    }
  });

  test("connect-remote persists SSH handoff, registers the server, and validates UI management", async ({
    page,
  }) => {
    const client = digitalOceanClientFromEnv();
    const auth = await authenticateRuntimeUser(
      "remote",
      page,
      RUNTIME_AUTH_OPTIONS,
    );
    let resource: Awaited<ReturnType<typeof provisionDroplet>> | undefined;
    let stackId = "";

    try {
      resource = await provisionDroplet(client, "connect-remote");
      const keyRef = `do-key-${resource.sshKey.fingerprint}`;
      const stackName = `runtime-remote-${runtimeRunId()}`;
      const stack = await createRuntimeStack(
        auth.token,
        stackName,
        "connect-remote",
        {
          server_provisioning_mode: "connect-remote",
          server_connection_mode: "remote-ssh",
          server_remote_host_present: "true",
          server_remote_user_present: "true",
          server_remote_auth_method: "ssh-key",
          server_remote_ssh_key_label: keyRef,
          server_remote_use_sudo: "true",
          server_mode: "user-owned",
          billing_mode: "local",
        },
        {
          ssh: {
            host: resource.ip,
            port: 22,
            user: "root",
            authMethod: "ssh-key",
            keyRef,
          },
          nodes: [
            {
              id: "main",
              name: "main",
              role: "main",
              provider: "local",
              runtime: "docker",
              ssh: {
                host: resource.ip,
                port: 22,
                user: "root",
                authMethod: "ssh-key",
                keyRef,
              },
            },
          ],
        },
      );
      stackId = stack.stack_id;
      await waitForProvisionJob(auth.token, "connect-remote", stack);
      const persisted = await waitForStack(
        auth.token,
        stack.stack_id,
        (item) => item.server_provisioning_mode === "connect-remote",
      );
      expect(persisted.server_connection_mode).toBe("remote-ssh");
      expect(persisted.server_remote_host_present).toBe(true);
      expect(persisted.server_remote_user_present).toBe(true);
      expect(persisted.server_remote_auth_method).toBe("ssh-key");
      expect(persisted.server_remote_credential_ref).toBe(keyRef);
      const probe = await runSSH(
        resource.ip,
        resource.keyPair.privateKeyPath,
        "printf '%s' \"$(hostname):$(id -u):$(command -v curl)\"",
      );
      expect(probe.stdout).toContain(":0:");
      const registration = await registerWorkerThroughInstallScript(
        auth.token,
        "connect-remote",
        resource,
      );
      await validateUserOwnedPostSetupUi({
        page,
        token: auth.token,
        scenario: "connect-remote",
        stackName,
        worker: registration.worker,
      });
      assertNoProviderSecrets(persisted);
      await attachJson("connect-remote-artifacts.json", {
        stack_id: stack.stack_id,
        droplet_id: resource.droplet.id,
        worker_id: registration.worker.id,
        worker_hostname: registration.worker.hostname,
        install_command_redacted: registration.install_command_redacted,
        ssh_probe: probe.stdout.trim(),
        runtime_fields: persisted,
        post_setup_validated: [
          "remote SSH handoff",
          "worker registry",
          "stack dashboard worker management",
          "deploy readiness",
          "monitoring dashboard",
        ],
      });
    } finally {
      await cleanupDropletResource(client, resource);
      if (stackId) {
        await destroyRuntimeStackViaApi(auth.token, stackId).catch(
          () => undefined,
        );
      }
    }
  });

  for (const leaseProvider of selectedMonthlyRuntimeLeaseProviders()) {
    test.describe(`managed ${leaseProvider.id}`, () => {
      // One keeper per lane: every managed owner request, including the
      // destroy in afterEach, reads a current Gateway bearer from it.
      let managedApi: GatewaySessionKeeper | undefined;
      let stackId = "";
      let stackName = "";
      let leaseId = "";
      let provisionJob: Record<string, unknown> | undefined;
      let advertisedStackkitsRelease = "";
      let laneStartedAt = "";
      let day2Evidence: ManagedDay2Evidence | undefined;
      let lifecycleEvidence: ManagedLifecycleEvidence | undefined;
      let kombifyMeEvidence: ManagedKombifyMeEvidence | undefined;
      // The owner's managed footprint before the create; the cleanup ledger
      // compares against it when the create returned no stack.
      let baselineFootprint: { stack_ids: string[]; server_ids: string[] } | undefined;
      // The create was refused at its preflight, before any lease could exist.
      let createRefusedBeforeLease = false;
      const attemptId = randomUUID();
      test.afterEach(async () => {
        test.setTimeout(MANAGED_RUNTIME_BUDGETS.cleanupMs);
        const cleanupStartedAt = Date.now();
        logRuntimeE2E("phase started", {
          phase: "cleanup",
          budget_ms: MANAGED_RUNTIME_BUDGETS.cleanupMs,
          stack_id: stackId,
          lease_id: leaseId,
        });

        if (!stackId) {
          // No stack id reached this attempt: read the owner's footprint back
          // (again after a pause, for a create still persisting) so a failed
          // create proves it left nothing, or names what it left.
          let ledger: Record<string, unknown>;
          if (!managedApi) {
            ledger = { attempt_id: attemptId, outcome: "nothing_created", reason: "create_not_attempted" };
          } else if (!baselineFootprint) {
            ledger = { attempt_id: attemptId, outcome: "unproven", reason: "baseline_unavailable" };
          } else {
            try {
              await delay(20_000);
              const after = await managedOwnerFootprint(managedApi, managedApi.apiBase, leaseProvider.id);
              const before = baselineFootprint;
              const created = {
                stack_ids: after.stack_ids.filter((id) => !before.stack_ids.includes(id)),
                server_ids: after.server_ids.filter((id) => !before.server_ids.includes(id)),
              };
              ledger = {
                attempt_id: attemptId,
                outcome: created.stack_ids.length === 0 && created.server_ids.length === 0 ? "nothing_created" : "unproven",
                reason: "owner_footprint_readback",
                baseline: before,
                created,
              };
            } catch (error) {
              ledger = { attempt_id: attemptId, outcome: "unproven", reason: "owner_footprint_unreadable", error: String(error).slice(0, 300) };
            }
          }
          await writeManagedCleanupLedger(leaseProvider.id, ledger);
          return;
        }

        if (stackId && managedApi && MANAGED_RUNTIME_RETAIN) {
          await writeManagedCleanupLedger(leaseProvider.id, {
            attempt_id: attemptId, outcome: "retained", stack_id: stackId, lease_id: leaseId,
          });
          await attachJson("kombify-cloud-retained.json", {
            provider_id: leaseProvider.id,
            stack_id: stackId,
            stack_name: stackName,
            lease_id: leaseId,
            cleanup_proof_status: "retained_persistent_test_environment",
          });
          return;
        }
        if (stackId && managedApi) {
          let cleanupJob: Record<string, unknown> | undefined;
          let cleanupReadback: MonthlyRuntimeCleanupReadback | undefined;
          let cleanupReadbackVerified = false;
          try {
            cleanupJob = await destroyRuntimeStackViaApi(
              managedApi,
              stackId,
              managedApi.apiBase,
            );
            cleanupReadback = leaseId
              ? await waitForManagedRuntimeCleanupReadback({
                  token: managedApi,
                  apiBase: managedApi.apiBase,
                  stackId,
                  leaseId,
                })
              : undefined;
            cleanupReadbackVerified = Boolean(cleanupReadback);
            await attachJson("kombify-cloud-cleanup.json", {
              provider_id: leaseProvider.id,
              stack_id: stackId,
              stack_name: stackName,
              lease_id: leaseId,
              destroy_job_id: cleanupJob?.id,
              destroy_job_state: cleanupJob?.state,
              native_cleanup_readback: cleanupReadback,
              cleanup_proof_status: cleanupReadback
                ? "native_cleanup_verified"
                : "lease_identity_unavailable_after_failed_setup",
            });
          } catch (error) {
            if (error instanceof ManagedRuntimeCleanupReadbackError) {
              cleanupReadback = error.lastReadback;
            }
            throw error;
          } finally {
            // A failed destroy or readback still produces an honest failed
            // receipt for the same attempt. Never lose cleanup evidence by
            // throwing before the artifact is written.
            // After the completed destroy, the owner's scoped kombify.me read
            // shows whether any of the stack's addresses remain (no orphan).
            const api = managedApi;
            if (kombifyMeEvidence?.registered && cleanupJob) {
              kombifyMeEvidence.released = await kombifyMeReleaseEvidence({
                bearer: api,
                apiUrl: (apiPath) => runtimeApiUrl(api.apiBase, apiPath),
                stackId,
                destroyJob: cleanupJob,
                // Leave a minute of the cleanup budget for the receipt and ledger.
                deadline: cleanupStartedAt + MANAGED_RUNTIME_BUDGETS.cleanupMs - 60_000,
              });
            }
            const receipt = managedLifecycleReceipt({
              attemptId,
              stackId,
              leaseId,
              providerId: leaseProvider.id,
              advertisedStackkitsRelease,
              testSourceCommit:
                process.env.GITHUB_SHA ??
                (await testSourceCommit().catch(() => "")),
              startedAt: laneStartedAt,
              finishedAt: new Date().toISOString(),
              job: provisionJob,
              destroyJobId:
                typeof cleanupJob?.id === "string" ? cleanupJob.id : undefined,
              day2: day2Evidence,
              lifecycle: lifecycleEvidence,
              kombifyMe: kombifyMeEvidence,
              cleanupReadback: cleanupReadback as
                Record<string, unknown> | undefined,
              cleanupReadbackVerified,
            });
            await mkdir(ARTIFACTS_DIR, { recursive: true });
            await writeFile(
              path.join(
                ARTIFACTS_DIR,
                `managed-lifecycle-receipt-${leaseProvider.id}.json`,
              ),
              `${JSON.stringify(receipt, null, 2)}\n`,
            );
            await attachJson(
              `managed-lifecycle-receipt-${leaseProvider.id}.json`,
              receipt,
            );
            const absenceRef = String(cleanupReadback?.provider_operation?.absence_evidence_ref ?? "").trim();
            // A stack that never got a lease is proven removed when it is gone from
            // the owner's list and no managed server appeared since the baseline.
            let removedWithoutLease = false;
            if (createRefusedBeforeLease && !leaseId && cleanupJob && baselineFootprint) {
              const before = baselineFootprint;
              for (const deadline = Date.now() + 90_000; Date.now() < deadline;) {
                const stacks = await getStackList(managedApi!, managedApi!.apiBase).catch(() => undefined);
                const after = await managedOwnerFootprint(managedApi!, managedApi!.apiBase, leaseProvider.id).catch(() => undefined);
                if (stacks && after && !stacks.some((row: Record<string, any>) => String(row.id ?? "") === stackId) &&
                    after.server_ids.every((id) => before.server_ids.includes(id))) {
                  removedWithoutLease = true;
                  break;
                }
                await delay(15_000);
              }
            }
            await writeManagedCleanupLedger(leaseProvider.id, {
              attempt_id: attemptId,
              outcome: cleanupReadbackVerified && leaseId && cleanupReadback?.lease_id === leaseId && absenceRef
                ? "native_cleanup_verified"
                : removedWithoutLease ? "removed_without_lease" : "unproven",
              stack_id: stackId,
              lease_id: leaseId,
              destroy_job_id: typeof cleanupJob?.id === "string" ? cleanupJob.id : null,
              absence_evidence_ref: absenceRef || null,
            });
          }
          if (leaseId) {
            expect(cleanupReadback?.lease_id).toBe(leaseId);
          }
        }
      });
      test(`kombify-cloud creates a monthly runtime lease via ${leaseProvider.id} and exposes runtime actions`, async ({
        page,
      }) => {
        managedObservationPhase("setup", MANAGED_RUNTIME_BUDGETS.setupMs);
        await authenticateRuntimeUser("cloud", page, PROFILE_WINDOW ? {
          ...RUNTIME_AUTH_OPTIONS,
          fixturePrefix: DOCUMENTS_MEDIA_FIXTURE,
        } : RUNTIME_AUTH_OPTIONS);
        // Rendered en/de UI-locale observation in a separate context; the
        // receipt composer binds it to this candidate or rejects it.
        const localeBrowser = page.context().browser();
        if (localeBrowser) {
          await observeRuntimeLocales({
            browser: localeBrowser,
            authenticatedPage: page,
            journey: leaseProvider.id === "centron" ? "B5" : "B4",
            baseUrl: PRODUCT_BASE,
            artifactsDir: ARTIFACTS_DIR,
          });
        }

        if (MANAGED_RUNTIME_RECOVERY_STACK_ID) {
          managedObservationPhase(
            "recovery cleanup",
            MANAGED_RUNTIME_BUDGETS.cleanupMs,
          );
          const requiredConfirmation = `destroy-managed-stack:${MANAGED_RUNTIME_RECOVERY_STACK_ID}`;
          if (MANAGED_RUNTIME_RECOVERY_CONFIRM !== requiredConfirmation) {
            throw new Error(
              `Managed runtime recovery requires HOMELAB_RUNTIME_E2E_RECOVERY_CONFIRM=${requiredConfirmation}`,
            );
          }
          const recoveryApi = createGatewaySessionKeeper(
            page,
            await captureGatewayApiSession(page),
          );
          const recoveryStack = (
            await getStackList(recoveryApi, recoveryApi.apiBase)
          ).find(
            (stack) =>
              String(stack.id ?? "").trim() ===
              MANAGED_RUNTIME_RECOVERY_STACK_ID,
          );
          if (!recoveryStack) {
            await attachJson("kombify-cloud-recovery-cleanup.json", {
              provider_id: leaseProvider.id,
              stack_id: MANAGED_RUNTIME_RECOVERY_STACK_ID,
              recovery_status: "already_hidden_or_not_owner_visible",
              cleanup_claim: "not_made_without_the_original_lease_identity",
            });
            return;
          }
          const recoveryProviderId = String(
            recoveryStack.provider_id ?? recoveryStack.lease_provider ?? "",
          )
            .trim()
            .toLowerCase();
          if (!recoveryProviderId) {
            throw new Error(
              `Managed runtime recovery target ${MANAGED_RUNTIME_RECOVERY_STACK_ID} has no owner-visible provider id; refusing an unbound cleanup claim`,
            );
          }
          if (recoveryProviderId !== leaseProvider.id) {
            const requestedProvider = (
              process.env.HOMELAB_RUNTIME_E2E_PROVIDER_ID ?? "all"
            ).trim();
            if (requestedProvider !== "all") {
              throw new Error(
                `Managed runtime recovery target ${MANAGED_RUNTIME_RECOVERY_STACK_ID} belongs to ${recoveryProviderId}, not requested provider ${leaseProvider.id}`,
              );
            }
            await attachJson("kombify-cloud-recovery-cleanup.json", {
              provider_id: leaseProvider.id,
              stack_id: MANAGED_RUNTIME_RECOVERY_STACK_ID,
              recovery_status: "skipped_provider_mismatch",
              recovery_target_provider_id: recoveryProviderId,
            });
            return;
          }
          const recoveryOperations =
            await fetchRuntimeApi<RuntimeStackOperationsPayload>(
              recoveryApi,
              `/api/v1/stacks/${encodeURIComponent(MANAGED_RUNTIME_RECOVERY_STACK_ID)}/operations`,
              recoveryApi.apiBase,
            );
          const recoveryJobs = await fetchRuntimeApi<RuntimeJobListPayload>(
            recoveryApi,
            `/api/v1/jobs?stack_id=${encodeURIComponent(MANAGED_RUNTIME_RECOVERY_STACK_ID)}&per_page=100`,
            recoveryApi.apiBase,
          );
          const recoveryLeaseId = exactManagedRecoveryLeaseId(
            recoveryStack,
            recoveryOperations,
          );
          if (!recoveryLeaseId) {
            throw new Error(
              `Managed runtime recovery target ${MANAGED_RUNTIME_RECOVERY_STACK_ID} has no single owner-visible foundation lease; refusing an unbound or ambiguous cleanup claim`,
            );
          }
          const abandonedJob = await abandonExactStaleManagedRuntimeJob(
            recoveryApi,
            recoveryApi.apiBase,
            MANAGED_RUNTIME_RECOVERY_STACK_ID,
            recoveryJobs,
          );
          const existingDestroy = (recoveryJobs.items ?? []).find((job) => {
            const type = String(job.type ?? "")
              .trim()
              .toLowerCase();
            const state = String(job.state ?? "")
              .trim()
              .toLowerCase();
            return (
              type === "destroy" &&
              ["pending", "running", "waiting"].includes(state)
            );
          });
          const cleanupJob = existingDestroy?.id
            ? await waitForJobTerminal(
                recoveryApi,
                existingDestroy.id,
                300_000,
                recoveryApi.apiBase,
              )
            : await destroyRuntimeStackViaApi(
                recoveryApi,
                MANAGED_RUNTIME_RECOVERY_STACK_ID,
                recoveryApi.apiBase,
              );
          if (cleanupJob?.state !== "completed") {
            throw new Error(
              `Managed runtime recovery destroy ended with ${String(cleanupJob?.state)}: ${runtimeJobFailureSummary(cleanupJob ?? {})}`,
            );
          }
          const cleanupReadback = await waitForManagedRuntimeCleanupReadback({
            token: recoveryApi,
            apiBase: recoveryApi.apiBase,
            stackId: MANAGED_RUNTIME_RECOVERY_STACK_ID,
            leaseId: recoveryLeaseId,
          });
          await attachJson("kombify-cloud-recovery-cleanup.json", {
            provider_id: leaseProvider.id,
            stack_id: MANAGED_RUNTIME_RECOVERY_STACK_ID,
            lease_id: recoveryLeaseId,
            abandoned_job: abandonedJob,
            destroy_job_id: cleanupJob?.id,
            destroy_job_state: cleanupJob?.state,
            exact_stack_confirmation: true,
            native_cleanup_readback: cleanupReadback,
          });
          return;
        }

        const session = createGatewaySessionKeeper(
          page,
          await captureGatewayApiSession(page),
        );
        if (!PROFILE_WINDOW) managedApi = session;
        laneStartedAt = new Date().toISOString();
        let documentsMediaEnvelope: DocumentsMediaWorkloadEnvelope | undefined;
        if (PROFILE_WINDOW) {
          const health = await fetchRuntimeApi<{ revision?: string; release_channel?: string }>(
            session, "/api/v1/health", session.apiBase,
          );
          expect(health, "the live target must serve the window's exact revision").toMatchObject({
            revision: process.env.HOMELAB_PRO_DOCUMENTS_MEDIA_CANDIDATE_SHA,
            release_channel: "stable",
          });
          await assertProStandardDocumentsMediaAuthority(session);
          if (MANAGED_DOCUMENTS_MEDIA) {
            documentsMediaEnvelope = await assertProStandardDocumentsMediaPackage(session);
          }
        }
        advertisedStackkitsRelease = String(
          (
            await fetchRuntimeApi<{ release?: { tag?: string } }>(
              session,
              "/api/v1/stackkits/use-cases",
              session.apiBase,
            ).catch(() => ({}) as { release?: { tag?: string } })
          ).release?.tag ?? "",
        ).trim();
        baselineFootprint = await managedOwnerFootprint(session, session.apiBase, leaseProvider.id);
        if (PROFILE_WINDOW) {
          const centronFootprint = await managedOwnerFootprint(session, session.apiBase, "centron");
          for (const footprint of [baselineFootprint, centronFootprint]) {
            expect(footprint.stack_ids, "the fixture cannot own another managed stack").toEqual([]);
            expect(footprint.server_ids, "the fixture cannot own another managed server").toEqual([]);
          }
        }
        managedApi = session;
        logRuntimeE2E("creating managed lease stack through visible Wizard", {
          provider_id: leaseProvider.id,
        });
        const wizardCreate = await createManagedRuntimeStackViaWizard(
          page,
          leaseProvider.id,
          (created) => {
            stackId = created.stack_id;
            leaseId = created.lease_id ?? "";
            createRefusedBeforeLease = created.refused_before_lease === true;
          },
        );
        const stack = wizardCreate.stack;
        session.adopt(wizardCreate.api);
        stackName = wizardCreate.stackName;
        logRuntimeE2E("managed lease Gateway token ready", {
          provider_id: leaseProvider.id,
          has_token: Boolean(wizardCreate.api.token),
          gateway_base: session.apiBase,
        });
        stackId = stack.stack_id;
        logRuntimeE2E("managed lease stack created", {
          provider_id: leaseProvider.id,
          stack_id: stack.stack_id,
          job_id: stack.job_id,
        });
        managedObservationPhase(
          "preparation",
          MANAGED_RUNTIME_BUDGETS.preparationMs + 30_000,
        );
        let provisionFailure: unknown;
        const nativePreparationTimes = new Map<string, string>();
        const job = await waitForProvisionJob(
          session,
          "kombify-cloud",
          stack,
          MANAGED_RUNTIME_PROVISION_TIMEOUT_MS,
          session.apiBase,
          (observed) => {
            // A terminal job (completed or failed) feeds the lifecycle
            // receipt even when a later Day-2 or verification step throws.
            if (isTerminalJobState(observed.state)) provisionJob = observed;
            const result = observed.result as
              Record<string, unknown> | undefined;
            if (REQUIRE_NATIVE_HOST_PREP && result) {
              for (const key of ["auto_deploy_guard_verified_at", "managed_runtime_target_verified_at", "managed_runtime_host_preparation_started_at"]) {
                const value = String(result[key] ?? "");
                if (!value) continue;
                const first = nativePreparationTimes.get(key);
                if (first !== undefined) {
                  expect(value, `resuming host preparation preserves ${key}`).toBe(first);
                } else {
                  nativePreparationTimes.set(key, value);
                }
              }
            }
            const guardStarted = Date.parse(
              String(result?.auto_deploy_guard_wait_started_at ?? ""),
            );
            if (Number.isFinite(guardStarted)) {
              const admittedAt = Date.parse(
                String(result?.auto_deploy_guard_verified_at ?? ""),
              );
              const targetVerifiedAt = Date.parse(
                String(result?.managed_runtime_target_verified_at ?? ""),
              );
              const guardEnded =
                Number.isFinite(admittedAt) && Number.isFinite(targetVerifiedAt)
                  ? Math.max(admittedAt, targetVerifiedAt)
                  : isTerminalJobState(observed.state)
                    ? Date.parse(String(observed.completed_at ?? ""))
                    : Date.now();
              expect(
                guardEnded - guardStarted,
                "Guard admission and target custody must finish within 60s of provider-ready, including RPCs and backoff",
              ).toBeLessThanOrEqual(60_000);
              if (
                Number.isFinite(admittedAt) ||
                isTerminalJobState(observed.state)
              ) {
                expect(
                  result?.guard_admission_reason,
                  "A finished Guard phase must state its exact outcome",
                ).toBeTruthy();
              }
            }
            const observedLease = String(result?.lease_id ?? "").trim();
            if (observedLease) {
              if (leaseId && leaseId !== observedLease)
                throw new Error("Managed job changed its lease identity");
              leaseId = observedLease;
            }
          },
        ).catch((error: unknown) => {
          provisionFailure = error;
          return undefined;
        });
        if (job) provisionJob = job;
        // Day-2 runs once the provision job is terminal, before the remaining
        // validations: an enrolled node proves stop, start, reconnect and the
        // SSH grant whatever the rollout outcome, and every later check then
        // also proves the node and its services survived the power cycle.
        const enrolledLease = leaseId
          ? await waitForManagedDay2Enrollment(session, leaseId)
          : undefined;
        let day2Recorded = false;
        if (enrolledLease?.enrollment_status === "enrolled") {
          managedObservationPhase("day2", MANAGED_DAY2_BUDGET_MS);
          day2Evidence = await managedDay2Evidence(
            session,
            leaseId,
            stack.stack_id,
          );
          await attachJson("kombify-cloud-day2.json", day2Evidence);
          day2Recorded = true;
        }
        if (provisionFailure !== undefined || !job) {
          throw (
            provisionFailure ??
            new Error("Managed provision job ended without a result")
          );
        }
        // The rollout registered the stack's kombify.me addresses: the owner's
        // scoped read shows them bound to this stack and one answers HTTPS
        // 200. Recorded for the receipt, never thrown.
        if (lifecycleRecord(job.result).address_mode === "kombify-me") {
          managedObservationPhase("kombify-me", MANAGED_KOMBIFY_ME_BUDGET_MS);
          kombifyMeEvidence = await kombifyMeRegistrationEvidence({
            bearer: session,
            apiUrl: (apiPath) => runtimeApiUrl(session.apiBase, apiPath),
            stackId: stack.stack_id,
          });
          await attachJson("kombify-cloud-kombify-me.json", kombifyMeEvidence);
        }
        if (REQUIRE_NATIVE_HOST_PREP) {
          await test.step("native host preparation is observed for the fresh Foundation", async () => {
            const result = lifecycleRecord(job.result);
            const proof = lifecycleRecord(result.target_bootstrap);
            expect(proof.status, "Guard connectivity alone is not host readiness").toBe("ready");
            expect(proof.reason_code).toBe("target_bootstrap_ready");
            const output = String(proof.output_snippet ?? "");
            for (const line of [
              "host_prep_record=/var/lib/kombify/host-prep/v2.status",
              "host_prep_status=ready",
              "baseline=verified",
              "execution_channel=pinned",
            ]) {
              expect(output.split("\n")).toContain(line);
            }
            const observedAt = Date.parse(String(proof.observed_at ?? ""));
            expect(Number.isFinite(observedAt), "the real readiness observation has a timestamp").toBe(true);
            expect(observedAt).toBeLessThanOrEqual(Date.now() + 60_000);
            expect(observedAt, "host preparation belongs to this fresh managed run").toBeGreaterThanOrEqual(Date.parse(laneStartedAt));
            expect(result.managed_runtime_host_preparation_started_at).toBeUndefined();
            for (const key of ["auto_deploy_guard_verified_at", "managed_runtime_target_verified_at"]) {
              const first = nativePreparationTimes.get(key);
              if (first !== undefined) expect(String(result[key] ?? "")).toBe(first);
            }
          });
        }
        managedObservationPhase(
          "verification",
          MANAGED_RUNTIME_BUDGETS.verificationMs,
        );
        const managed = await waitForStack(
          session,
          stack.stack_id,
          (item) =>
            typeof item.lease_id === "string" && item.lease_id.length > 0,
          MANAGED_RUNTIME_PROVISION_TIMEOUT_MS,
          session.apiBase,
        );
        if (leaseId) {
          expect(managed.lease_id).toBe(leaseId);
        } else {
          leaseId = String(managed.lease_id);
        }
        expect(managed.server_provisioning_mode).toBe("kombify-cloud");
        expect(managed.runtime_lane).toBe("monthly-runtime");
        expect(managed.runtime_offering_id).toBe("monthly-runtime-standard");
        expect(managed.provider_id).toBe(leaseProvider.id);
        const status = await monthlyRuntimeRequest(
          session,
          leaseId,
          "",
          session.apiBase,
        );
        expect(status.enrollment_status).toBe("enrolled");
        const provisionResult = job.result as
          Record<string, unknown> | undefined;
        expect(
          Number.isFinite(
            Date.parse(
              String(provisionResult?.auto_deploy_guard_wait_started_at ?? ""),
            ),
          ),
          "Managed enrollment must retain the original provider-ready timestamp",
        ).toBe(true);
        expect(
          Number.isFinite(
            Date.parse(
              String(provisionResult?.auto_deploy_guard_verified_at ?? ""),
            ),
          ),
          "Enrolled provision must retain its successful canonical Guard admission",
        ).toBe(true);
        if (!day2Recorded) {
          managedObservationPhase("day2", MANAGED_DAY2_BUDGET_MS);
          day2Evidence = await managedDay2Evidence(
            session,
            leaseId,
            stack.stack_id,
          );
          await attachJson("kombify-cloud-day2.json", day2Evidence);
          managedObservationPhase(
            "verification",
            MANAGED_RUNTIME_BUDGETS.verificationMs,
          );
        }
        const ssh = await monthlyRuntimeRequest(
          session,
          leaseId,
          "/ssh",
          session.apiBase,
        );
        expect(ssh.lease_id).toBe(leaseId);
        const inventoryEvidence = await waitForManagedRuntimeInventoryEvidence({
          token: session,
          apiBase: session.apiBase,
          stackId: stack.stack_id,
          stackName,
          leaseId,
        });
        if (MANAGED_DOCUMENTS_MEDIA) {
          await assertProStandardDocumentsMediaRollout({
            session,
            server: inventoryEvidence.stack_operations.matched_server,
            stackId: stack.stack_id,
            release: advertisedStackkitsRelease,
            services: inventoryEvidence.service_registry.services,
            workloadEnvelope: documentsMediaEnvelope,
          });
        }
        if (STANDARD_PROFILE) {
          const profile = STANDARD_PROFILE;
          const server = inventoryEvidence.stack_operations.matched_server;
          expect(server.capabilities?.cpu_cores).toBe(2);
          const memory = Number(server.capabilities?.memory_total_bytes);
          expect(memory).toBeGreaterThanOrEqual(3.5 * 1024 ** 3);
          expect(memory).toBeLessThanOrEqual(4 * 1024 ** 3);
          const configuration = await fetchRuntimeApi<UseCaseConfigurationView>(
            session, `/api/v1/stacks/${encodeURIComponent(stack.stack_id)}/use-cases/configuration`, session.apiBase,
          );
          const applications = STANDARD_PROFILE_GOALS[profile].filter((goal) => goal !== "mail");
          for (const goal of applications) {
            const installed = configuration.use_cases.find((item) => item.id === goal);
            expect(installed?.workloads.map((workload) => workload.alternative), `installed ${goal}`)
              .toContain(standardProfileApplication(goal).alternative);
          }
          let savedMail: unknown;
          if (STANDARD_PROFILE_GOALS[profile].some((goal) => goal === "mail")) {
            const home = await fetchRuntimeApi<{ homelab?: { intent?: { wizard?: { use_case_settings?: { mail?: { hosting?: string } } } } } }>(
              session, "/api/v1/homelab", session.apiBase,
            );
            savedMail = home.homelab?.intent?.wizard?.use_case_settings?.mail;
            expect(savedMail, "the existing mail provider choice is saved").toMatchObject({ hosting: "existing" });
          }
          let observedServices: RuntimeStackOperationService[] = [];
          await expect.poll(async () => {
            const registry = await fetchRuntimeApi<RuntimeRegistryServicePayload>(session, "/api/v1/registry/services", session.apiBase);
            observedServices = (registry.services ?? []).filter((service) =>
              service.server_id === server.server_id && service.kit_deployment_id === stack.stack_id,
            );
            return applications.every((goal) => {
              const aliases = standardProfileApplication(goal).registryKeys;
              const services = observedServices.filter((service) => aliases.includes(service.application_key ?? ""));
              return services.length > 0 && services.every((service) => service.health_state === "healthy");
            });
          }, { timeout: 180_000, message: "every starter application is registered and healthy on its server" }).toBe(true);
          await attachJson(`standard-${profile}-starter.json`, {
            profile, stack_id: stack.stack_id, lease_id: leaseId, server_id: server.server_id,
            observed_guest: server.capabilities, use_cases: configuration.use_cases,
            saved_mail: savedMail, services: observedServices,
          });
        }
        const managedServiceEvidence = await runManagedServiceActionEvidence({
          token: session,
          apiBase: session.apiBase,
          stackId: stack.stack_id,
          stackName,
          services: inventoryEvidence.service_registry.services,
        });
        await validateManagedRuntimePostSetupUi({
          page,
          token: session,
          apiBase: session.apiBase,
          stackId: stack.stack_id,
          stackName,
          leaseId,
          inventory: inventoryEvidence,
        });
        // Upgrade, bounded retry and the port-claim readback run last on the
        // converged node: the upgrade changes the inventory revision the
        // service actions above bind to. Each part is recorded even when a
        // later one fails.
        managedObservationPhase("lifecycle", MANAGED_LIFECYCLE_BUDGET_MS);
        lifecycleEvidence = {};
        await runManagedLifecycleEvidence({
          session,
          stackId: stack.stack_id,
          leaseId,
          provisionJobId: String(job.id ?? ""),
          server: inventoryEvidence.stack_operations.matched_server,
          evidence: lifecycleEvidence,
        });
        await attachJson("kombify-cloud-lifecycle.json", lifecycleEvidence);
        assertNoProviderSecrets(managed);
        await attachJson("kombify-cloud-artifacts.json", {
          stack_id: stack.stack_id,
          job_id: stack.job_id,
          job_state: job.state,
          lease_id: leaseId,
          runtime_status: status,
          ssh: ssh,
          inventory: inventoryEvidence,
          managed_service_actions: managedServiceEvidence,
          post_setup_validated: [
            "managed lease enrollment",
            "managed-runtime workers inventory projection",
            "managed-runtime stack operations projection",
            "monthly runtime management actions",
            ...("status" in managedServiceEvidence
              ? []
              : [
                  "declared service restart with idempotent replay",
                  "post-action inventory convergence",
                  "bounded redacted service logs",
                ]),
            "stack dashboard",
            "monitoring dashboard",
            "managed Day-2 stop, start, reconnect and SSH grant",
            "StackKit upgrade with verification",
            "exact rollout retry bounded to failed rollouts",
            "active port-claim generation readback",
          ],
        });
      });
    });
  }

  // L0 Unifier layout journey (Beads kombify-Techstack-1cej, epic
  // platform-wig6t.1). Two real user-owned servers enroll into one homelab;
  // adding use cases shows one distribution checked against their exact
  // inventory, with plain reasons; finishing the flow accepts it, the run
  // revalidates on a fresh snapshot and the record reads back accepted.
  // Needs two hosts at or above the 4 GB host floor (HOMELAB_E2E_DO_SIZE
  // s-2vcpu-8gb): a nominal 4 GB droplet reports less than 4 GB.
  test("layout-two-node recommends a verified distribution across two owner servers and accepts it", async ({
    page,
  }) => {
    // Two sequential provisions and enrollments plus the settle wait exceed
    // the 15-minute default; the window lane's cleanup step covers a timeout.
    test.setTimeout(60 * 60_000);
    const supplier = ownerServerSupplierFromEnv();
    const auth = await authenticateRuntimeUser(
      "oneliner",
      page,
      RUNTIME_AUTH_OPTIONS,
    );
    // Sign-in ends on the dashboard, which polls every homelab of the shared
    // persona; park the page while the servers provision.
    await page.goto("about:blank");
    const resources: OwnerServer[] = [];
    let stackId = "";
    try {
      const name = `layout-two-node-${runtimeRunId()}`;
      const found = await createLayoutWizardRun(auth.token, {
        intent: {
          schema: "homelab.wizard-intent/v1",
          run_kind: "first-run",
          name,
          // Only the foundation: vault and media come through the layout
          // flow below, even when an earlier run saved them as goals.
          goals: [],
          server: { transport: "install-command" },
          kit_assignment: { mode: "found", kit_slug: "basement-kit" },
        },
      });
      stackId = String(found.kit_deployment_id ?? found.stack_id ?? "");
      expect(stackId).not.toBe("");
      const first = await supplier.provision(1);
      resources.push(first);
      await enrollWithRunToken(auth.token, first, found);

      const join = await createLayoutWizardRun(auth.token, {
        intent: {
          schema: "homelab.wizard-intent/v1",
          run_kind: "expansion",
          name,
          goals: [],
          server: { transport: "install-command", roles: ["worker"] },
          kit_assignment: {
            mode: "join",
            kit_deployment_id: stackId,
            kit_slug: "basement-kit",
          },
        },
      });
      const second = await supplier.provision(2);
      resources.push(second);
      await enrollWithRunToken(auth.token, second, join);
      await waitForConnectedStackServers(auth.token, stackId, 2);
      await waitForStackSettled(auth.token, stackId);

      // The background preview response carries the StackKits reasons when
      // the check does not verify.
      let preview: unknown = null;
      page.on("response", (response) => {
        if (
          response.request().method() === "POST" &&
          /\/(?:api\/v1|v1\/homelab)\/unifier\/layout\/recommendations$/.test(
            new URL(response.url()).pathname,
          )
        ) {
          void response
            .json()
            .then((body) => (preview = body))
            .catch(() => undefined);
        }
      });
      await page.goto(`/stacks/${encodeURIComponent(stackId)}/use-cases/new`, {
        waitUntil: "domcontentloaded",
      });
      await expect(page.getByTestId("add-use-cases-page")).toBeVisible({
        timeout: 60_000,
      });
      await selectUseCase(page, "vault");
      await selectUseCase(page, "media");
      // The distribution is worked out in the background, not shown; the
      // wizard marks when the run will carry a verified recommendation.
      const wizard = page.getByTestId("easy-wizard");
      try {
        await expect(wizard).toHaveAttribute("data-layout-accepted", "true", {
          timeout: 180_000,
        });
      } finally {
        await attachJson("layout-two-node-preview.json", redactObject(preview));
      }
      await attachScreenshot(page, "layout-two-node-selection.png");

      // A node that just joined can still report high observed usage when the
      // distribution is shown; once it settles the confirmation re-plans and
      // answers with the replacement (layout_recommendation_superseded). The
      // page adopts it, and the owner confirms again.
      let status = 0;
      let runText = "";
      for (let attempt = 1; attempt <= 3; attempt += 1) {
        const runResponse = page.waitForResponse(
          (response) =>
            response.request().method() === "POST" &&
            /\/(?:api\/v1|v1\/homelab)\/wizard\/runs$/.test(
              new URL(response.url()).pathname,
            ),
          { timeout: CREATE_STACK_REQUEST_TIMEOUT_MS },
        );
        await page.getByTestId("wizard-create").click();
        const response = await runResponse;
        status = response.status();
        runText = await response.text();
        if (status !== 409 || !runText.includes("layout_recommendation_superseded")) break;
        await attachJson(`layout-two-node-superseded-${attempt}.json`, redactObject(JSON.parse(runText)));
        await expect(wizard).toHaveAttribute("data-layout-accepted", "true", { timeout: 180_000 });
        await expect(page.getByTestId("wizard-create")).toBeEnabled({ timeout: 60_000 });
      }
      expect(status, runText).toBe(202);
      const run = (JSON.parse(runText).data ?? {}) as Record<string, unknown>;
      const recordId = String(run.layout_recommendation_id ?? "");
      expect(recordId).not.toBe("");
      await expect(page.getByTestId("add-use-cases-result")).toBeVisible({
        timeout: 60_000,
      });
      await attachScreenshot(page, "layout-two-node-accepted.png");

      const recordResponse = await authorizedFetch(
        auth.token,
        runtimeApiUrl(
          API_BASE,
          `/api/v1/unifier/layout/recommendations/${encodeURIComponent(recordId)}`,
        ),
      );
      const record = ((await recordResponse.json()).data ?? {}) as {
        state?: string;
        acceptance?: { revalidated_snapshot_digest?: string };
        assignments?: Array<{
          workload: string;
          node_id: string;
          reasons: Array<{ text: string }>;
        }>;
        verification?: { status?: string; cli_version?: string };
      };
      expect(["accepted", "executing", "done"]).toContain(record.state);
      expect(record.verification?.status).toBe("verified");
      const nodes = new Set(
        (record.assignments ?? []).map((assignment) => assignment.node_id),
      );
      expect(nodes.size).toBeGreaterThan(1);
      for (const assignment of record.assignments ?? []) {
        expect(assignment.reasons[0]?.text ?? "").not.toBe("");
      }
      await attachJson("layout-two-node-evidence.json", {
        owner_server_provider: supplier.provider,
        stack_id: stackId,
        recommendation_id: recordId,
        state: record.state,
        verification: record.verification,
        assignments: (record.assignments ?? []).map((assignment) => ({
          workload: assignment.workload,
          node_id: assignment.node_id,
          reason: assignment.reasons[0]?.text,
        })),
        run_state: run.state,
        job_id: run.job_id,
      });
    } finally {
      for (const resource of resources) {
        await resource.release();
      }
      if (stackId) {
        await destroyRuntimeStackViaApi(auth.token, stackId).catch(
          () => undefined,
        );
      }
    }
  });

  // Guard disconnect and UI demotion (kombify-Techstack-c4kv): one disposable
  // owner server enrolls its Guard; then the host itself drops its HTTPS
  // traffic, so the Guard loses the control plane while the server and its
  // workload keep running. The read model must turn stale within 90 s and
  // offline within 5 min of the last accepted heartbeat (pkg/runtimehealth
  // windows, qualification finding Q-8), the server page must show that state
  // after a reload, and after the rule is removed the same Guard (same server, same
  // worker, no second enrollment) must be connected again within 60 s.
  // Connected needs an answered command, never heartbeats alone
  // (kombify-Techstack-b57.5.1): before the cut the owner runs the read-only
  // OS update check, the operation that confirms the connection, and after
  // the reconnect that round trip still holds under the same credential, so
  // the server page shows Connected without a further operation.
  test("guard-disconnect demotes an unreachable Guard and reconnects it without a second enrollment", async ({
    page,
  }) => {
    test.setTimeout(45 * 60_000);
    const supplier = ownerServerSupplierFromEnv();
    const auth = await authenticateRuntimeUser(
      "oneliner",
      page,
      RUNTIME_AUTH_OPTIONS,
    );
    await page.goto("about:blank");
    let resource: OwnerServer | undefined;
    let stackId = "";
    const cutRule =
      "nft add table inet guard_disconnect && nft add chain inet guard_disconnect out '{ type filter hook output priority 0; policy accept; }' && nft add rule inet guard_disconnect out tcp dport 443 drop";
    try {
      const created = await createLifecycleWizardRun(
        auth.token,
        {
          intent: {
            schema: "homelab.wizard-intent/v1",
            run_kind: "first-run",
            name: `guard-disconnect-${runtimeRunId()}`,
            goals: [],
            server: { transport: "install-command", environment_class: "cloud" },
            kit_assignment: { mode: "found", kit_slug: "basement-kit" },
          },
        },
        (id) => {
          stackId = id;
        },
      );
      stackId = String(created.run.stack_id ?? created.run.kit_deployment_id);
      expect(stackId).not.toBe("");
      const registrationToken = await mintRegistrationToken(
        auth.token,
        stackId,
        String(created.run.pairing_job_id ?? ""),
      );
      resource = await supplier.provision(1);
      await enrollOwnerServer(auth.token, resource, registrationToken);
      const before = await waitForConnectedOwnerServer(auth.token, stackId);
      const serverId = String(before.id);
      const ssh = (command: string, timeout = 60_000) =>
        runSSH(resource!.ip, resource!.keyPair.privateKeyPath, command, timeout);
      await ssh("command -v nft >/dev/null || (apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nftables)", 300_000);
      await ssh("systemd-run --unit=guard-disconnect-workload sleep infinity");
      const invocation = async (unit: string) =>
        (await ssh(`systemctl show -p InvocationID --value ${unit}`)).stdout.trim();
      const workload = await invocation("guard-disconnect-workload");
      const guardBefore = await invocation("homelab-agent.service");

      const servers = async () => {
        const data = await retryTransient("server list", () =>
          fetchRuntimeApi<LifecycleRecord[] | { servers?: LifecycleRecord[] }>(
            auth.token,
            "/api/v1/servers",
          ),
        );
        return (Array.isArray(data) ? data : (data.servers ?? [])).filter(
          (server) => server.kit_deployment_id === stackId,
        );
      };
      const serverRow = async () =>
        (await servers()).find((server) => String(server.id) === serverId);
      const statePollMs = 2_000;
      const waitForState = async (
        want: string,
        from: number,
        limitMs: number,
      ) => {
        let last = "";
        while (Date.now() - from < limitMs) {
          last = String((await serverRow())?.connection?.state ?? "");
          // Counted when the answer arrives, so a slow or retried read never
          // shortens the measurement.
          if (last === want) return (Date.now() - from) / 1000;
          await delay(statePollMs);
        }
        throw new Error(`The server did not reach ${want} within ${limitMs / 1000}s; last=${last}`);
      };
      // The heartbeat windows count from the last accepted heartbeat on the
      // control plane's clock: each answer carries its own heartbeat silence
      // (connection.staleness_seconds) beside the state, so neither the
      // runner's clock nor the poll's round trip enters the measurement.
      const waitForSilence = async (want: string, limitSeconds: number) => {
        let last = "";
        const runnerCap = Date.now() + (limitSeconds + 120) * 1000;
        while (Date.now() < runnerCap) {
          const connection = (await serverRow())?.connection ?? {};
          last = String(connection.state ?? "");
          const silence = Number(connection.staleness_seconds);
          expect(Number.isFinite(silence), `the server reports its heartbeat silence: ${JSON.stringify(connection)}`).toBe(true);
          if (last === want) return silence;
          if (silence > limitSeconds) {
            throw new Error(`The server did not reach ${want} within ${limitSeconds}s of heartbeat silence; last=${last} after ${silence}s`);
          }
          await delay(statePollMs);
        }
        throw new Error(`The server did not reach ${want}: its heartbeat silence never passed ${limitSeconds}s; last=${last}`);
      };
      const guardFact = () =>
        page.locator('[data-testid="guard-fact"][data-fact="connected"]');
      const serverPage = `/stacks/${encodeURIComponent(stackId)}/servers/${encodeURIComponent(serverId)}`;
      const roundTrip = async (): Promise<LifecycleRecord> =>
        (await readServerAggregate(auth.token, serverId)).capabilities?.command_round_trip ?? {};

      // Enrolled and idle, the Guard has only reported: API and UI agree on
      // whether an answered command exists yet.
      const heartbeatOnly = await roundTrip();
      const heartbeatOnlyUi = heartbeatOnly.state === "verified" ? "ok" : "unknown";
      await page.goto(serverPage, { waitUntil: "domcontentloaded" });
      // The page has read the server aggregate, not only rendered its shell.
      await expect(page.getByTestId("server-details-page")).toHaveAttribute("aria-busy", "false", { timeout: 60_000 });
      await expect(guardFact(), "API and UI agree on the heartbeat-only Connected fact")
        .toHaveAttribute("data-state", heartbeatOnlyUi, { timeout: 60_000 });
      // The answered command is the check's (or a later one), never an
      // earlier round trip: both acknowledgements are the control plane's time.
      const earlierAck = Date.parse(String(heartbeatOnly.acknowledged_at ?? "")) || 0;
      // The maintenance action is Gateway-signed only: the owner's session
      // token against the product origin carries no signed entitlement, so the
      // check goes through the Gateway bearer the dashboard itself uses.
      const gatewayProbe = await page.context().newPage();
      const gateway = await captureGatewayApiSession(gatewayProbe).finally(() => gatewayProbe.close());
      const updateCheck = await runOwnerUpdateCheck(auth.token, gateway, serverId);
      const answeredAfterCheck = (trip: LifecycleRecord) =>
        trip.state === "verified" && Date.parse(String(trip.acknowledged_at ?? "")) > earlierAck;
      const confirmedDeadline = Date.now() + 60_000;
      let confirmed = await roundTrip();
      while (!answeredAfterCheck(confirmed) && Date.now() < confirmedDeadline) {
        await delay(5_000);
        confirmed = await roundTrip();
      }
      expect(answeredAfterCheck(confirmed), `the update check ${updateCheck.jobId} (${updateCheck.state}) is the Guard's round trip: ${JSON.stringify(confirmed)}`)
        .toBe(true);
      expect(typeof confirmed.generation, "an HTTPS round trip names its credential generation").toBe("number");
      expect(Number(confirmed.generation), "a key-bound Guard answers at generation 0 until its first rotation").toBeGreaterThanOrEqual(0);
      await page.reload({ waitUntil: "domcontentloaded" });
      await expect(guardFact()).toHaveAttribute("data-state", "ok", { timeout: 60_000 });

      await ssh(cutRule);
      // The Guard reports right up to the cut (window gw3: inventory 2.5 s
      // before it), so a bound counted from the cut is the contract's worst
      // case with no room for the poll. The resolution covers one poll
      // interval plus the whole-second staleness; it stays far below the 30 s
      // sweep lag Q-8 guards against.
      const windowResolutionSeconds = statePollMs / 1000 + 3;
      const staleSeconds = await waitForSilence("stale", 90 + windowResolutionSeconds);
      const offlineSeconds = await waitForSilence("offline", 300 + windowResolutionSeconds);
      await page.goto(serverPage, { waitUntil: "domcontentloaded" });
      await expect(guardFact()).toHaveAttribute("data-state", "attention", { timeout: 60_000 });
      await attachScreenshot(page, "guard-disconnect-offline.png");

      await ssh("nft delete table inet guard_disconnect");
      const restored = Date.now();
      const reconnectSeconds = await waitForState("connected", restored, 60_000);
      await page.reload({ waitUntil: "domcontentloaded" });
      // The round trip from before the outage still proves the channel: same
      // Guard, same credential generation, no further operation.
      await expect(guardFact()).toHaveAttribute("data-state", "ok", { timeout: 120_000 });
      await attachScreenshot(page, "guard-disconnect-reconnected.png");
      const reconnectedTrip = await roundTrip();
      expect(reconnectedTrip.state, "the reconnected Guard keeps its round trip").toBe("verified");
      expect(reconnectedTrip.generation, "under the same credential generation").toBe(confirmed.generation);

      const after = await servers();
      const row = after.find((server) => String(server.id) === serverId);
      expect(after, "no second server or enrollment for the stack").toHaveLength(1);
      expect(String(before.worker_id ?? ""), "the enrolled server names its Guard").not.toBe("");
      expect(row?.worker_id, "the same Guard identity").toBe(before.worker_id);
      expect(await invocation("guard-disconnect-workload"), "the workload ran through the outage").toBe(workload);
      expect(await invocation("homelab-agent.service"), "the Guard reconnected without a restart").toBe(guardBefore);

      const receipt = {
        schemaVersion: "homelab.guard-disconnect/v1",
        stackId,
        serverId,
        workerId: String(before.worker_id),
        testSourceCommit: process.env.GITHUB_SHA ?? (await testSourceCommit().catch(() => "")),
        cut: "host nftables drop of outbound tcp/443 (the Guard's HTTPS transport)",
        // stale and offline count from the last heartbeat, reconnect from the restore.
        measured: { staleSeconds, offlineSeconds, reconnectSeconds },
        bounds: {
          staleSeconds: 90, offlineSeconds: 300, reconnectSeconds: 60,
          resolutionSeconds: windowResolutionSeconds,
        },
        ui: { offline: "attention", reconnected: "ok", source: "server page after reload" },
        roundTrip: {
          heartbeatOnly: { api: String(heartbeatOnly.state ?? "absent"), ui: heartbeatOnlyUi },
          operation: { action: "os_update_plan", jobId: updateCheck.jobId, state: updateCheck.state },
          confirmed: { state: confirmed.state, generation: confirmed.generation, acknowledgedAt: confirmed.acknowledged_at },
          reconnected: { state: reconnectedTrip.state, generation: reconnectedTrip.generation },
        },
        workloadUnchanged: true,
        guardRestarted: false,
        servers: after.length,
        status: "passed",
      };
      await mkdir(ARTIFACTS_DIR, { recursive: true });
      await writeFile(
        path.join(ARTIFACTS_DIR, "guard-disconnect-receipt.json"),
        `${JSON.stringify(receipt, null, 2)}\n`,
      );
      await attachJson("guard-disconnect-receipt.json", receipt);
    } finally {
      if (resource) {
        await runSSH(resource.ip, resource.keyPair.privateKeyPath, "nft delete table inet guard_disconnect", 30_000).catch(() => undefined);
      }
      if (stackId) {
        await destroyRuntimeStackViaApi(auth.token, stackId).catch(() => undefined);
      }
      await resource?.release();
    }
  });

  // Connected free (kombify-StackKits-qqec, Journey C): one owner centron
  // server runs StackKits local-only from the public Basement installer, then
  // connects as the shared Free test user, is monitored through the product
  // API and is detached back to local-only (connected-free-journey.ts).
  test("connected-free connects a local-only StackKits node as the Free user, monitors it and rolls it back to local-only", async ({
    page,
  }) => {
    test.setTimeout(100 * 60_000);
    const supplier = ownerServerSupplierFromEnv();
    const ownerEmail = String(process.env.TEST_FREE_USER_EMAIL ?? "").trim();
    expect(ownerEmail, "the shared Free test user is configured (TEST_FREE_USER_EMAIL)").not.toBe("");
    const auth = await authenticateRuntimeUser("oneliner", page, {
      ...RUNTIME_AUTH_OPTIONS,
      fixturePrefix: "TEST_FREE_USER",
    });
    await page.goto("about:blank");
    let resource: OwnerServer | undefined;
    let stackId = "";
    let serverId = "";
    let detached = false;
    let destroyed = false;
    try {
      resource = await supplier.provision(1);
      const host = resource;
      const receipt = await runConnectedFreeJourney({
        root: async (command, timeout = 120_000) =>
          (await runSSH(host.ip, host.keyPair.privateKeyPath, `sh -c ${shellQuote(command)}`, timeout, host.ssh)).stdout.trim(),
        ownerEmail,
        connect: async () => {
          const created = await createLifecycleWizardRun(
            auth.token,
            {
              intent: {
                schema: "homelab.wizard-intent/v1",
                run_kind: "first-run",
                name: `connected-free-${runtimeRunId()}`,
                goals: [],
                server: { transport: "install-command", environment_class: "cloud" },
                kit_assignment: { mode: "found", kit_slug: "basement-kit" },
              },
            },
            (id) => {
              stackId = id;
            },
          );
          stackId = String(created.run.stack_id ?? created.run.kit_deployment_id);
          expect(stackId).not.toBe("");
          const registrationToken = await mintRegistrationToken(
            auth.token,
            stackId,
            String(created.run.pairing_job_id ?? ""),
          );
          await enrollOwnerServer(auth.token, host, registrationToken);
          const connected = await waitForConnectedOwnerServer(auth.token, stackId);
          serverId = String(connected.id);
          return { stackId, serverId, workerId: String(connected.worker_id ?? "") };
        },
        readServer: async (id) => {
          const response = await retryTransient("server aggregate", async () => {
            const answer = await authorizedFetch(
              auth.token,
              runtimeApiUrl(API_BASE, `/api/v1/servers/${encodeURIComponent(id)}`),
              { signal: AbortSignal.timeout(30_000) },
            );
            if (answer.status >= 500) throw new Error(`Runtime API GET server HTTP ${answer.status}`);
            return answer;
          });
          if (response.status === 404) return null;
          const text = await response.text();
          if (!response.ok) throw new Error(`Runtime API GET server failed with HTTP ${response.status}: ${redactText(text)}`);
          const json = lifecycleRecord(text);
          return lifecycleRecord(json.data ?? json);
        },
        listServers: async () => {
          const data = await retryTransient("server list", () =>
            fetchRuntimeApi<LifecycleRecord[] | { servers?: LifecycleRecord[] }>(auth.token, "/api/v1/servers"),
          );
          return Array.isArray(data) ? data : (data.servers ?? []);
        },
        get: (apiPath) => retryTransient(apiPath, () => fetchRuntimeApi<LifecycleRecord>(auth.token, apiPath)),
        detach: async (id) => {
          const response = await authorizedFetch(
            auth.token,
            runtimeApiUrl(API_BASE, `/api/v1/servers/${encodeURIComponent(id)}/detach`),
            {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ confirm_server_id: id }),
              signal: AbortSignal.timeout(30_000),
            },
          );
          const text = await response.text();
          expect(response.status, `the owner's detach is accepted: ${redactText(text)}`).toBe(200);
          detached = true;
          const json = lifecycleRecord(text);
          return lifecycleRecord(json.data ?? json);
        },
        destroyStack: async (id) => {
          const job = await destroyRuntimeStackViaApi(auth.token, id);
          // A 404 (no job) means the record is already gone.
          if (job) expect(job.state, "the Cloud stack record is removed").toBe("completed");
          await waitForStackAbsent(auth.token, id);
          destroyed = true;
        },
        shellQuote,
        delay,
      });
      const evidence = {
        ...receipt,
        testSourceCommit: process.env.GITHUB_SHA ?? (await testSourceCommit().catch(() => "")),
      };
      await mkdir(ARTIFACTS_DIR, { recursive: true });
      await writeFile(path.join(ARTIFACTS_DIR, "connected-free-receipt.json"), `${JSON.stringify(evidence, null, 2)}\n`);
      await attachJson("connected-free-receipt.json", evidence);
    } finally {
      const cleanupFailed = (step: string) => (error: unknown) =>
        logRuntimeE2E(`connected-free cleanup ${step} failed`, {
          message: redactText(String(error)).slice(0, 600),
        });
      // Detach before removing the stack, so no Guard ever receives a removal
      // for the node's own StackKits workload.
      if (serverId && !detached) {
        await detachOwnerServer(auth.token, serverId).catch(cleanupFailed("detach"));
      }
      if (stackId && !destroyed) {
        await destroyRuntimeStackViaApi(auth.token, stackId).catch(cleanupFailed("destroy"));
      }
      await resource?.release();
    }
  });

  // Guard reinstall (platform-wkig2): a Guard below the signer move shows
  // reinstall_required, the owner's copied command brings it forward in place,
  // and the same enrollment and identity key serve the current Guard.
  test("guard-reinstall brings a Guard below the signer move forward without re-enrollment", async ({
    page,
  }) => {
    const oldGuard = process.env.HOMELAB_E2E_OLD_GUARD_BINARY ?? "";
    test.skip(!oldGuard, "HOMELAB_E2E_OLD_GUARD_BINARY names the archived guard-v0.45.6 homelab-linux-amd64");
    test.setTimeout(45 * 60_000);
    const supplier = ownerServerSupplierFromEnv();
    const auth = await authenticateRuntimeUser("oneliner", page, RUNTIME_AUTH_OPTIONS);
    await page.goto("about:blank");
    let resource: OwnerServer | undefined;
    let stackId = "";
    try {
      const created = await createLifecycleWizardRun(
        auth.token,
        {
          intent: {
            schema: "homelab.wizard-intent/v1",
            run_kind: "first-run",
            name: `guard-reinstall-${runtimeRunId()}`,
            goals: [],
            server: { transport: "install-command", environment_class: "cloud" },
            kit_assignment: { mode: "found", kit_slug: "basement-kit" },
          },
        },
        (id) => {
          stackId = id;
        },
      );
      stackId = String(created.run.stack_id ?? created.run.kit_deployment_id);
      const registrationToken = await mintRegistrationToken(auth.token, stackId, String(created.run.pairing_job_id ?? ""));
      resource = await supplier.provision(1);
      await enrollOwnerServer(auth.token, resource, registrationToken);
      const before = await waitForConnectedOwnerServer(auth.token, stackId);
      const serverId = String(before.id);
      const host = resource;
      const asRoot = host.ssh && host.ssh.user !== "root" ? "sudo -n sh -c " : "sh -c ";
      const receipt = await runGuardReinstallJourney(
        {
          page,
          serverPage: `/stacks/${encodeURIComponent(stackId)}/servers/${encodeURIComponent(serverId)}`,
          root: async (command, timeout = 120_000) =>
            (await runSSH(host.ip, host.keyPair.privateKeyPath, asRoot + shellQuote(command), timeout, host.ssh)).stdout.trim(),
          upload: (localPath, remotePath) =>
            new Promise<void>((resolve, reject) => {
              const child = spawn("ssh", sshArgs(host.ip, host.keyPair.privateKeyPath, `cat > ${shellQuote(remotePath)}`, host.ssh));
              child.on("error", reject);
              child.on("exit", (code) => (code === 0 ? resolve() : reject(new Error(`upload to ${remotePath} exited ${code}`))));
              createReadStream(localPath).pipe(child.stdin);
            }),
          readServer: () => readServerAggregate(auth.token, serverId),
          api: async (method, apiPath, body) => {
            const response = await authorizedFetch(auth.token, runtimeApiUrl(API_BASE, apiPath), {
              method,
              ...(body === undefined ? {} : { body: JSON.stringify(body), headers: { "Content-Type": "application/json" } }),
              signal: AbortSignal.timeout(60_000),
            });
            const text = await response.text();
            if (!response.ok) throw new Error(`Runtime API ${method} ${apiPath} failed with HTTP ${response.status}`);
            const json = text ? JSON.parse(text) : {};
            return json.data ?? json;
          },
          delay,
        },
        oldGuard,
      );
      const servers = (await fetchRuntimeApi<LifecycleRecord[]>(auth.token, "/api/v1/servers")).filter(
        (server) => server.kit_deployment_id === stackId,
      );
      expect(servers, "no second server or enrollment for the stack").toHaveLength(1);
      expect(servers[0]?.worker_id, "the same Guard identity").toBe(before.worker_id);
      const evidence = {
        ...receipt,
        stackId,
        serverId,
        workerId: String(before.worker_id),
        testSourceCommit: process.env.GITHUB_SHA ?? (await testSourceCommit().catch(() => "")),
      };
      await mkdir(ARTIFACTS_DIR, { recursive: true });
      await writeFile(path.join(ARTIFACTS_DIR, "guard-reinstall-receipt.json"), `${JSON.stringify(evidence, null, 2)}\n`);
      await attachJson("guard-reinstall-receipt.json", evidence);
    } finally {
      if (stackId) {
        await destroyRuntimeStackViaApi(auth.token, stackId).catch(() => undefined);
      }
      await resource?.release();
    }
  });

  // Stack lifecycle on one owner server (Beads platform-37px0.1): the journey
  // that stands in for the retired unit tests of the stack, job and
  // StackKits-lifecycle control plane. One owner server enrolls through the
  // install command, the stack is deployed through the product, then the
  // owner monitors it, backs it up, updates it and destroys it. Every step is
  // observed through the owner-scoped API (jobs, receipts, read-backs).
  test("stack-lifecycle deploys a stack on an owner server, then monitors, backs up, updates and removes it", async ({
    page,
  }) => {
    // Provision, rollout, backup, upgrade and destroy exceed the 15-minute
    // default; the window lane's cleanup step covers a timeout.
    test.setTimeout(90 * 60_000);
    if (EXISTING_STACK_ID) {
      test.setTimeout(30 * 60_000);
      await authenticateRuntimeUser("cloud", page, RUNTIME_AUTH_OPTIONS);
      const session = await captureGatewayApiSession(page);
      expect(
        session.apiBase,
        "existing_target_gateway_session_origin_mismatch",
      ).toBe(API_BASE);
      const token = createGatewaySessionKeeper(page, session);
      const supersededFixture = process.env.HOMELAB_RUNTIME_E2E_REMOVE_SUPERSEDED_CHECKPOINT_JSON;
      if (supersededFixture) {
        await test.step("Reject the original removal checkpoint after a later product change", () =>
          assertRemoveSupersededCheckpointRetry({
            token, stackId: EXISTING_STACK_ID, ...decodeSupersededRemovalFixture(supersededFixture),
            url: (path) => runtimeApiUrl(API_BASE, path),
          }));
        return;
      }
      const evidence =
        await test.step("Add use case to the qualified existing foundation; retain server and lease custody", () =>
          assertExistingTargetExtension({
            token,
            stackId: EXISTING_STACK_ID,
            expectedRevision: String(
              process.env.HOMELAB_E2E_EXPECTED_REVISION ?? "",
            ).trim(),
            url: (path) => runtimeApiUrl(API_BASE, path),
            waitForJob: (id) => waitForJobTerminal(token, id, 1_200_000),
          }));
      await attachJson(
        "stack-lifecycle-existing-foundation-add.json",
        evidence,
      );
      const configurationWorkload = String(
        process.env.HOMELAB_RUNTIME_E2E_CONFIGURE_WORKLOAD ?? "",
      ).trim();
      const configurationChanges = String(
        process.env.HOMELAB_RUNTIME_E2E_CONFIGURE_CHANGES_JSON ?? "",
      ).trim();
      if (configurationWorkload || configurationChanges) {
        expect(configurationWorkload, "Configure needs an actual installed workload fixture").not.toBe("");
        expect(configurationChanges, "Configure needs explicit typed fixture changes").not.toBe("");
        await test.step("Configure the selected installed workload and preserve the foundation", () =>
          assertConfigureInstalledWorkload({
            page,
            token,
            stackId: EXISTING_STACK_ID,
            workloadRef: configurationWorkload,
            changes: JSON.parse(configurationChanges),
            url: (path) => runtimeApiUrl(API_BASE, path),
            waitForJob: (id) => waitForJobTerminal(token, id, 1_200_000),
          }));
      }

      const removalKind = String(process.env.HOMELAB_RUNTIME_E2E_REMOVE_KIND ?? "").trim();
      const removalRef = String(process.env.HOMELAB_RUNTIME_E2E_REMOVE_REF ?? "").trim();
      if (removalKind || removalRef) {
        if (removalKind !== "workload" && removalKind !== "use_case") throw new Error("Remove needs an explicit workload or use_case fixture scope");
        expect(removalRef, "Remove needs an actual installed catalog selection").not.toBe("");
        await test.step("Remove selected installed applications and retain the Foundation and servers", () =>
          assertRemoveInstalledUseCase({
            page, token, stackId: EXISTING_STACK_ID,
            selection: { selector_kind: removalKind, selector_ref: removalRef },
            verifyRetainedData: removalDataSentinelsFromEnv(),
            url: (path) => runtimeApiUrl(API_BASE, path),
            waitForJob: (id) => waitForJobTerminal(token, id, 1_200_000),
          }));
      }
      return;
    }
    const supplier = ownerServerSupplierFromEnv();
    const auth = await authenticateRuntimeUser(
      "oneliner",
      page,
      RUNTIME_AUTH_OPTIONS,
    );
    let resource: OwnerServer | undefined;
    let stackId = "";
    let serverId = "";
    let destroyed = false;
    try {
      const enrolled = await enrollAndDeployLifecycleStack(
        page,
        auth.token,
        supplier,
        {
          onStack: (id) => {
            stackId = id;
          },
          onResource: (server) => {
            resource = server;
          },
          onServer: (id) => {
            serverId = id;
          },
        },
      );
      const deploy = enrolled.deploy;

      // Monitor: the deployed node and its services read back healthy through
      // the stack operations API, the server aggregate and the monitoring UI.
      const deployed = await waitForDeployedStack(auth.token, stackId);
      expect(deployed.server.status).toBe("connected");
      expect(deployed.server.assignment).toBe("stack");
      expect(deployed.runningServices).toBeGreaterThan(0);
      const agentId = String(deployed.server.agent_id ?? "");
      expect(agentId, "the deployed node names its agent").not.toBe("");
      const aggregate = await readServerAggregate(auth.token, serverId);
      expect(aggregate.connection?.state).toBe("connected");
      expect(aggregate.lifecycle?.state).toBe("active");
      // Connected rests on an answered command, never on the heartbeat alone:
      // the rollout the Guard just ran is that round trip, accepted under its
      // current credential generation.
      expect(
        aggregate.capabilities?.command_round_trip?.state,
        "the deployed Guard's command/result round trip must be verified",
      ).toBe("verified");
      // A private server is never read as exposed, and keeping it private
      // never satisfies the governed route: while Connect applies, "not
      // enabled" is reported only once Connect lists the server.
      if (aggregate.reach) {
        expect(aggregate.reach.kombify_me?.applicability).toBe(
          aggregate.reach.public?.enabled ? "applicable" : "not_applicable",
        );
        if (
          aggregate.reach.state === "not_enabled" &&
          aggregate.reach.connect?.applicability === "applicable"
        ) {
          expect(aggregate.reach.connect?.state).toBe("registered");
        }
      }
      await validateMonitoringUi(page, auth.token, "stack-lifecycle", {
        minConnectedAgents: 1,
      });
      await attachJson("stack-lifecycle-monitor.json", {
        stack_id: stackId,
        server_id: serverId,
        agent_id: agentId,
        stack_status: deployed.stackStatus,
        server_status: deployed.server.status,
        health: deployed.server.health,
        running_services: deployed.runningServices,
        service_count: deployed.serviceCount,
        stackkit: deployed.server.stackkit,
        connection: aggregate.connection,
        command_round_trip: aggregate.capabilities?.command_round_trip,
        lifecycle: aggregate.lifecycle,
      });

      const extensionRevision =
        String(process.env.HOMELAB_E2E_EXPECTED_REVISION ?? "").trim() ||
        (await testSourceCommit());
      await test.step("Add use case before full lifecycle backup, update and removal", () =>
        assertExistingTargetExtension({
          token: auth.token,
          stackId,
          serverId,
          expectedRevision: extensionRevision,
          url: (path) => runtimeApiUrl(API_BASE, path),
          waitForJob: (id) => waitForJobTerminal(auth.token, id, 1_200_000),
        }));

      // Back up: the node admits the backup operations once it has converged
      // on the pinned StackKits release; configure, run, then read the
      // recovery point back through the status operation.
      const admitted = await waitForServerStackActions(auth.token, serverId, [
        "backup_configure",
        "backup_run",
        "backup_status",
        "upgrade",
        "verify",
      ]);
      const configure = await runStackKitLifecycleOperation(
        auth.token,
        stackId,
        agentId,
        "backup_configure",
        { owner_approved: true },
      );
      expect(configure.result.backup?.status).toBe("configured");
      const backup = await runStackKitLifecycleOperation(
        auth.token,
        stackId,
        agentId,
        "backup_run",
        { owner_approved: true },
      );
      const snapshotAnchor = String(backup.result.backup?.snapshot_anchor_id);
      expect(snapshotAnchor).toMatch(/^sha256:[a-f0-9]{64}$/);
      const status = await runStackKitLifecycleOperation(
        auth.token,
        stackId,
        agentId,
        "backup_status",
      );
      const recoveryPoints = recoveryPointsOf(status.result);
      expect(recoveryPoints.length).toBeGreaterThan(0);
      expect(recoveryPoints.every((point) => point.state === "recorded")).toBe(
        true,
      );

      // Update: the owner upgrades the deployed StackKit and the stack still
      // verifies on the node afterwards.
      const before = releaseOf(status.result);
      const upgrade = await runStackKitLifecycleOperation(
        auth.token,
        stackId,
        agentId,
        "upgrade",
        { owner_approved: true, target_release: "latest" },
      );
      const verify = await runStackKitLifecycleOperation(
        auth.token,
        stackId,
        agentId,
        "verify",
      );
      const after = await waitForDeployedStack(auth.token, stackId);
      expect(after.server.status).toBe("connected");
      expect(after.runningServices).toBeGreaterThan(0);
      await attachJson("stack-lifecycle-evidence.json", {
        owner_server_provider: supplier.provider,
        stack_id: stackId,
        server_id: serverId,
        agent_id: agentId,
        deploy_job_id: deploy.job_id,
        admitted_stack_actions: admitted,
        backup: {
          configure_job_id: configure.job.id,
          run_job_id: backup.job.id,
          snapshot_anchor_id: snapshotAnchor,
          status_job_id: status.job.id,
          recovery_points: recoveryPoints,
        },
        update: {
          release_before: before,
          upgrade_job_id: upgrade.job.id,
          upgrade_release: releaseOf(upgrade.result),
          upgrade_status: upgrade.result.status,
          verify_job_id: verify.job.id,
          verify_status: verify.result.status,
          running_services_after: after.runningServices,
        },
      });

      // Remove: destroy through the product; the stack is gone for the owner.
      const destroy = await destroyRuntimeStackViaApi(auth.token, stackId);
      expect(destroy?.state).toBe("completed");
      await waitForStackAbsent(auth.token, stackId);
      destroyed = true;
      await attachJson("stack-lifecycle-removed.json", {
        stack_id: stackId,
        destroy_job_id: destroy?.id,
        destroy_state: destroy?.state,
        stack_absent_for_owner: true,
      });
    } finally {
      const cleanupFailed = (step: string) => (error: unknown) =>
        logRuntimeE2E(`stack-lifecycle cleanup ${step} failed`, {
          message: redactText(String(error)).slice(0, 600),
        });
      if (stackId && !destroyed) {
        await destroyRuntimeStackViaApi(auth.token, stackId).catch(
          cleanupFailed("destroy"),
        );
      }
      if (serverId) {
        await detachOwnerServer(auth.token, serverId).catch(
          cleanupFailed("detach"),
        );
      }
      await resource?.release();
    }
  });

  // Day-2 changes to an existing installation (AP04.4; Beads
  // kombify-Techstack-6q9a, -qx9a and -i3p2). One owner server runs a
  // deployed Basement homelab with the vault and media its first run selected,
  // and the owner changes it without creating it again: files comes in
  // through Cloud's use-case handoff (the deployed server is the target, so
  // no server is created and Access, Users and Login stay); a typed native
  // setting of vault is changed; then the vault application and the whole
  // media use case are removed with their data retained. Each change is an
  // Advanced change set on the same server that a replay of its idempotency
  // key repeats without a second effect, and the foundation, the server
  // binding and the services installed before it stay. A second owner server
  // of the same supplier, deployed at the same time as its own homelab, then
  // receives the remaining files use case with its data through a native move
  // (kombify-StackKits-t8jh). Both stacks are destroyed, both servers
  // detached and deleted, and their absence read back from the supplier.
  test("existing-target-day2 adds, configures and removes use cases on a deployed homelab without creating it again", async ({
    page,
  }) => {
    // Two concurrent provisions and rollouts, an addition, a configuration,
    // two removals, a move and two concurrent destroys; the window lane's
    // cleanup step covers a timeout.
    test.setTimeout(120 * 60_000);
    const supplier = ownerServerSupplierFromEnv();
    const auth = await authenticateRuntimeUser(
      "oneliner",
      page,
      RUNTIME_AUTH_OPTIONS,
    );
    const runId = runtimeRunId();
    let resource: OwnerServer | undefined;
    let stackId = "";
    let serverId = "";
    let destroyed = false;
    let detached = false;
    let released = false;
    // The move destination: its own stack, server and supplier resource.
    let destinationResource: OwnerServer | undefined;
    let destinationStackId = "";
    let destinationServerId = "";
    let destinationDestroyed = false;
    let destinationDetached = false;
    let destinationReleased = false;
    let destinationTeardown: Promise<unknown> | undefined;
    try {
      // Both rollouts save credentials in the Wallet: the owner allows that
      // once, then both servers enroll and deploy at the same time.
      const walletConsent = await allowHomelabWalletCreate(page);
      await attachJson("stack-lifecycle-wallet-consent.json", walletConsent);
      const deployments = await Promise.allSettled([
        enrollAndDeployLifecycleStack(
          page,
          auth.token,
          supplier,
          {
            onStack: (id) => {
              stackId = id;
            },
            onResource: (server) => {
              resource = server;
            },
            onServer: (id) => {
              serverId = id;
            },
          },
          {
            name: `existing-target-day2-${runId}`,
            goals: ["media", "vault"],
            walletConsentGranted: true,
          },
        ),
        enrollAndDeployLifecycleStack(
          page,
          auth.token,
          supplier,
          {
            onStack: (id) => {
              destinationStackId = id;
            },
            onResource: (server) => {
              destinationResource = server;
            },
            onServer: (id) => {
              destinationServerId = id;
            },
          },
          {
            name: `existing-target-day2-move-${runId}`,
            goals: ["media", "vault"],
            serverIndex: 2,
            walletConsentGranted: true,
          },
        ),
      ]);
      // Both settle before a failure is raised, so cleanup never races a
      // provision that is still running.
      for (const deployment of deployments)
        if (deployment.status === "rejected") throw deployment.reason;
      const owned = resource!;
      const destinationOwned = destinationResource!;
      const expectedRevision =
        String(process.env.HOMELAB_E2E_EXPECTED_REVISION ?? "").trim() ||
        (await testSourceCommit());
      const url = (apiPath: string) => runtimeApiUrl(API_BASE, apiPath);
      const waitForJob = (id: string) =>
        waitForJobTerminal(auth.token, id, 1_200_000);

      // The first run selected vault and media and installed them. The read
      // inspects them natively on the node right after the rollout (uoe2: the
      // inspection reached the node without its workspace and answered 503).
      const inspected = await test.step("Inspect the installed native configuration after the rollout (uoe2)", async () => {
        let view = await readUseCaseConfiguration(auth.token, stackId);
        // The stack turns running moments after its rollout job completes;
        // until then the read answers without inspecting (configuration_busy).
        for (let attempt = 0; attempt < 12 && !view.expected_spec_hash; attempt++) {
          await delay(5_000);
          view = await readUseCaseConfiguration(auth.token, stackId);
        }
        expect(
          view.expected_spec_hash,
          "the node's native inspection names the installed spec hash",
        ).toMatch(/^sha256:[0-9a-f]{64}$/);
        return view;
      });
      const installed = inspected.use_cases.map((entry) => entry.id);
      expect(installed, "the first run's use cases are installed").toEqual(
        expect.arrayContaining(["media", "vault"]),
      );
      expect(installed, "files is not installed yet").not.toContain("files");

      const files = await test.step("Add files from Cloud's use-case handoff to the deployed server (6q9a)", () =>
        assertExistingTargetExtension({
          token: auth.token,
          stackId,
          serverId,
          expectedRevision,
          goal: "files",
          serviceKey: "cloudreve",
          submit: () =>
            submitCloudUseCaseHandoff(page, {
              stackId,
              serverId,
              useCase: "files",
            }),
          url,
          waitForJob,
        }));
      await attachJson("existing-target-day2-add-files.json", files);

      const configured = await test.step("Configure a typed native setting of the installed vault (qx9a)", async () => {
        // The inspection after the Day-2 add answers 200 as well (uoe2).
        const change = await typedConfigurationChange(
          auth.token,
          stackId,
          "vault",
        );
        await assertConfigureInstalledWorkload({
          page,
          token: auth.token,
          stackId,
          workloadRef: change.workloadRef,
          changes: change.changes,
          url,
          waitForJob,
        });
        return change;
      });
      await attachJson("existing-target-day2-configure.json", configured);

      // The removals below plan and apply after it, on the release the node
      // then runs (9r4e acceptance: plan, apply and a change set still work).
      const update = await test.step("StackKits update: setting, proposal with highlights and changelog, Approve or security patch (9r4e, l38u)", async () => {
        const server = await readServerAggregate(auth.token, serverId);
        return runStackKitsUpdateJourney({
          page,
          serverPage: `/stacks/${encodeURIComponent(stackId)}/servers/${encodeURIComponent(serverId)}`,
          workerId: String(server.worker_id),
          api: async (method, apiPath, body) => {
            const response = await authorizedFetch(auth.token, url(apiPath), {
              method,
              ...(body === undefined ? {} : { body: JSON.stringify(body), headers: { "Content-Type": "application/json" } }),
              signal: AbortSignal.timeout(60_000),
            });
            const text = await response.text();
            if (!response.ok) throw new Error(`Runtime API ${method} ${apiPath} failed with HTTP ${response.status}`);
            const json = text ? JSON.parse(text) : {};
            return json.data ?? json;
          },
          waitForJob,
          delay,
        });
      });
      await attachJson("existing-target-day2-stackkits-update.json", update);

      const retained = retainedDataSentinels(owned, runId, {
        [configured.workloadRef]: ["vaultwarden"],
      });
      await test.step("Remove the vault application; media, files, its data, the foundation and the server stay (i3p2)", () =>
        assertRemoveInstalledUseCase({
          page,
          token: auth.token,
          stackId,
          selection: {
            selector_kind: "workload",
            selector_ref: configured.workloadRef,
          },
          verifyRetainedData: retained.verify,
          url,
          waitForJob,
        }));
      await test.step("Remove the whole media use case; files, its data, the foundation and the server stay (i3p2)", async () => {
        const view = await readUseCaseConfiguration(auth.token, stackId);
        const group = view.use_cases.find((entry) => entry.id === "media");
        expect(group, "media is still installed after vault left").toBeTruthy();
        for (const member of group!.workloads) retained.hint(member.workload_ref, ["jellyfin"]);
        await assertRemoveInstalledUseCase({
          page,
          token: auth.token,
          stackId,
          selection: { selector_kind: "use_case", selector_ref: "media" },
          verifyRetainedData: retained.verify,
          url,
          waitForJob,
        });
      });
      const after = await readStackOperations(auth.token, stackId);
      expect(
        (after.servers ?? []).map((server: LifecycleRecord) => String(server.id)),
        "the server still runs the homelab after both removals",
      ).toContain(serverId);
      await attachJson("existing-target-day2-removed.json", {
        stack_id: stackId,
        server_id: serverId,
        retained_data: retained.evidence(),
      });

      // The moved application is files, not vault: a move adds the use case
      // freshly to the destination, and the destination is a Basement first
      // run like the source, so it already runs the media and vault that run
      // selected. files is the one use case only the source has (the Cloud
      // handoff above added it). Moving it after both removals keeps the
      // vault and media removals on the source exactly as they were, and
      // files has stayed through both of them as their steps state.
      const moved = await test.step("Move the files use case with its data to the owner's second server; the source keeps its data (t8jh)", async () => {
        const useCase = "files";
        const [sourceView, destinationView] = await Promise.all([
          readUseCaseConfiguration(auth.token, stackId),
          readUseCaseConfiguration(auth.token, destinationStackId),
        ]);
        const group = sourceView.use_cases.find((entry) => entry.id === useCase);
        expect(group, "files is installed on the source after both removals").toBeTruthy();
        expect(
          destinationView.use_cases.map((entry) => entry.id),
          "the destination does not run files before the move",
        ).not.toContain(useCase);
        const workloadRefs = group!.workloads.map((member) => member.workload_ref).sort();
        // Containers of files: its workload refs or the cloudreve service;
        // the bare use-case id is too generic a name to match on.
        const names = [...workloadRefs, "cloudreve"].map((name) => name.toLowerCase());
        const [sourceRoot, destinationRoot, sourceAgentId, destinationAgentId] =
          await Promise.all([
            stackDataRoot(auth.token, stackId),
            stackDataRoot(auth.token, destinationStackId),
            stackServerAgentId(auth.token, stackId, serverId),
            stackServerAgentId(auth.token, destinationStackId, destinationServerId),
          ]);
        expect(destinationAgentId).not.toBe(sourceAgentId);
        // The source application carries a non-default typed configuration; a
        // move must carry it to the destination with the data.
        const change = await typedConfigurationChange(
          auth.token,
          stackId,
          useCase,
        );
        await assertConfigureInstalledWorkload({
          page,
          token: auth.token,
          stackId,
          workloadRef: change.workloadRef,
          changes: change.changes,
          url,
          waitForJob,
        });
        const configuredMember = (
          await readUseCaseConfiguration(auth.token, stackId)
        ).use_cases
          .find((entry) => entry.id === useCase)
          ?.workloads.find(
            (member) => member.workload_ref === change.workloadRef,
          );
        expect(
          configuredMember,
          "the source reads back its configured application",
        ).toBeTruthy();
        const settingKey = Object.keys(change.changes.settings ?? {})[0];
        const profileKey = (
          ["compute", "storage", "accelerator"] as const
        ).find((profile) => change.changes[`${profile}_profile`] !== undefined);
        const expectedSetting = settingKey
          ? configuredMember!.settings.find(
              (setting) => setting.key === settingKey,
            )?.current
          : undefined;
        const expectedProfile = profileKey
          ? configuredMember!.profiles[profileKey].current
          : undefined;
        const sentinel = await placeMovedDataSentinel(
          owned,
          sourceRoot,
          names,
          runId,
        );

        const request = {
          engine: "native",
          source_agent_id: sourceAgentId,
          destination_stack_id: destinationStackId,
          destination_agent_id: destinationAgentId,
          use_case: useCase,
        };
        const key = `e2e-move-${runId}-${randomUUID()}`;
        const relocationsPath = `/api/v1/stacks/${encodeURIComponent(stackId)}/relocations`;
        const start = async () => {
          const response = await authorizedFetch(auth.token, url(relocationsPath), {
            method: "POST",
            headers: { "Content-Type": "application/json", "Idempotency-Key": key },
            body: JSON.stringify(request),
            signal: AbortSignal.timeout(60_000),
          });
          const text = await response.text();
          expect(response.status, `move HTTP ${response.status}: ${redactText(text)}`).toBe(202);
          const json = lifecycleRecord(text);
          return lifecycleRecord(json.data ?? json);
        };
        const accepted = await start();
        expect(accepted).toMatchObject({
          kit_deployment_id: stackId,
          operation: "workload_relocation",
          engine: "native",
          source_retained: true,
        });
        const jobId = String(accepted.job_id ?? "");
        expect(jobId).toMatch(/^relocation-[0-9a-f]+$/);
        // A replay of the same key answers the same move without a second one.
        expect((await start()).job_id, "the replay names the same move").toBe(jobId);

        const job = await waitForJob(jobId);
        const outcome = lifecycleRecord(lifecycleRecord(job.result).workload_relocation);
        // Until the pinned StackKits release lists application-transfer.receive
        // and this installation issues its grant, the move refuses before it
        // touches either node. That is recorded, not failed; every other
        // outcome is asserted in full below.
        if (
          outcome.state === "preflight_failed" &&
          ["stackkits_release_too_old", "advanced_prerequisite_missing"].includes(String(outcome.reason_code))
        ) {
          test.info().annotations.push({
            type: "pending-prerequisite",
            description: `native move refused before any node change: ${String(outcome.reason_code)}`,
          });
          const untouched = await readUseCaseConfiguration(auth.token, destinationStackId);
          expect(
            untouched.use_cases.map((entry) => entry.id),
            "a refused move leaves the destination unchanged",
          ).not.toContain(useCase);
          return { job_id: jobId, pending_prerequisite: String(outcome.reason_code) };
        }
        expect(job.state, runtimeJobFailureSummary(job)).toBe("completed");
        expect(outcome.engine).toBe("native");
        expect(outcome.use_case).toBe(useCase);
        expect(outcome.state, "the move reads back moved").toBe("moved");
        expect(outcome.source_retained).toBe(true);
        expect(outcome.source_state).toBe("retired-stopped-data-retained");
        expect(String(outcome.transfer_id ?? "")).toMatch(/^sha256:[0-9a-f]{64}$/);
        expect(
          String(lifecycleRecord(outcome.destination_readback).readback_digest ?? ""),
          "the destination's readback digest",
        ).toMatch(/^sha256:[0-9a-f]{64}$/);
        expect(
          String(lifecycleRecord(outcome.destination_readback).portable_configuration_digest ?? ""),
          "the destination's verified portable configuration digest",
        ).toMatch(/^sha256:[0-9a-f]{64}$/);
        const arrivedConfiguration = (
          await readUseCaseConfiguration(auth.token, destinationStackId)
        ).use_cases
          .find((entry) => entry.id === useCase)
          ?.workloads.find(
            (member) => member.workload_ref === change.workloadRef,
          );
        expect(
          arrivedConfiguration,
          "the destination selects the moved application",
        ).toBeTruthy();
        if (settingKey) {
          expect(
            arrivedConfiguration!.settings.find(
              (setting) => setting.key === settingKey,
            )?.current,
            "the moved application keeps its public setting",
          ).toEqual(expectedSetting);
        }
        if (profileKey) {
          expect(
            arrivedConfiguration!.profiles[profileKey].current,
            "the moved application keeps its module profile",
          ).toBe(expectedProfile);
        }
        const inspected = await retryTransient("relocation readback", () =>
          fetchRuntimeApi<LifecycleRecord>(
            auth.token,
            `${relocationsPath}/${encodeURIComponent(jobId)}`,
          ),
        );
        expect(inspected.job_id).toBe(jobId);
        expect(inspected.source_retained).toBe(true);

        // On the destination the application runs, healthy where its image
        // declares a health check (otherwise the readback's verify above is
        // the health proof), and its data holds the owner's file.
        const arrived = await readMovedDataSentinel(
          destinationOwned,
          destinationRoot,
          names,
          sentinel.file,
        );
        expect(arrived.sha256, "the moved data on the destination").toBe(sentinel.sha256);
        let destinationState = await ownerServerContainerState(destinationOwned, arrived.container);
        for (
          const deadline = Date.now() + 300_000;
          !(destinationState.running && ["healthy", "none"].includes(destinationState.health)) &&
          Date.now() < deadline;
        ) {
          await delay(10_000);
          destinationState = await ownerServerContainerState(destinationOwned, arrived.container);
        }
        expect(destinationState.running, `${arrived.container} runs on the destination`).toBe(true);
        expect(["healthy", "none"], `${arrived.container} health on the destination`).toContain(
          destinationState.health,
        );
        // The source application is stopped and its data retained.
        const sourceState = await ownerServerContainerState(owned, sentinel.container);
        expect(sourceState.running, `${sentinel.container} no longer runs on the source`).toBe(false);
        const { stdout: retainedSum } = await ownerServerSSH(owned)(
          `sha256sum -- ${shellQuote(sentinel.path)}`,
        );
        expect(retainedSum.trim().split(/\s+/)[0], "the source's retained data").toBe(
          sentinel.sha256,
        );

        const [sourceAfter, destinationAfter] = await Promise.all([
          readUseCaseConfiguration(auth.token, stackId),
          readUseCaseConfiguration(auth.token, destinationStackId),
        ]);
        const received = destinationAfter.use_cases.find((entry) => entry.id === useCase);
        expect(received, "the destination lists files as installed").toBeTruthy();
        expect(received!.workloads.map((member) => member.workload_ref).sort()).toEqual(
          workloadRefs,
        );
        expect(
          sourceAfter.use_cases.map((entry) => entry.id),
          "the source's intent no longer holds files",
        ).not.toContain(useCase);
        return {
          source_stack_id: stackId,
          destination_stack_id: destinationStackId,
          request,
          job_id: jobId,
          job: redactObject({ id: job.id, state: job.state, result: { workload_relocation: outcome } }),
          readback: redactObject(inspected),
          sentinel: {
            sha256: sentinel.sha256,
            source: { container: sentinel.container, path: sentinel.path, running: sourceState.running, retained: true },
            destination: { container: arrived.container, path: arrived.path, running: destinationState.running, health: destinationState.health },
          },
        };
      });
      await attachJson("existing-target-day2-move.json", moved);

      // The destination is removed at the same time as the source below.
      const teardownDestination = async () => {
        const destinationDestroy = await destroyRuntimeStackViaApi(auth.token, destinationStackId);
        expect(destinationDestroy?.state).toBe("completed");
        await waitForStackAbsent(auth.token, destinationStackId);
        destinationDestroyed = true;
        await detachOwnerServer(auth.token, destinationServerId);
        destinationDetached = true;
        await destinationOwned.release();
        destinationReleased = true;
        await expect
          .poll(() => destinationOwned.isAbsent?.() ?? Promise.resolve(true), {
            message: "the destination server is still listed by its supplier",
            timeout: 600_000,
            intervals: [15_000],
          })
          .toBe(true);
        await attachJson("existing-target-day2-destination-cleanup.json", {
          stack_id: destinationStackId,
          destroy_job_id: destinationDestroy?.id,
          stack_absent_for_owner: true,
          server_detached: true,
          provider_absent: true,
        });
      };
      // Settles without rejecting; the error is raised after the source's
      // own removal below.
      destinationTeardown = teardownDestination().then(
        () => undefined,
        (error: unknown) => error ?? new Error("destination teardown failed"),
      );

      // Remove: destroy through the product, detach the server and delete it
      // at its supplier; the stack and the machine read back absent. The
      // owner's own VPS, enrolled through the install command, carries no
      // hosting classification and is still the owner's to detach.
      expect(
        (await readServerAggregate(auth.token, serverId)).allowed_actions,
        "the owner may detach the server they enrolled",
      ).toContain("detach");
      // The node removes every applied workload one after the other (each
      // application, then the core), each against the bound StackSpec and the
      // plan the rollout applied, never the unbound init spec. A removal that
      // retired its desired selection on the node made the next one refuse
      // (uoe2: binding_mismatch at resolvedPlan; a refusal carries the node's
      // current PLAN binding, which the failure summary prints as
      // removal_current_plan).
      const destroy = await test.step("Destroy removes every applied workload from the plan the rollout applied (uoe2)", async () => {
        const job = await destroyRuntimeStackViaApi(auth.token, stackId);
        expect(
          job?.state,
          `destroy ${job?.id ?? ""}: ${redactText(JSON.stringify((job as { error?: unknown } | undefined)?.error ?? ""))}`,
        ).toBe("completed");
        return job;
      });
      await waitForStackAbsent(auth.token, stackId);
      destroyed = true;
      await detachOwnerServer(auth.token, serverId);
      detached = true;
      await owned.release();
      released = true;
      await expect
        .poll(() => owned.isAbsent?.() ?? Promise.resolve(true), {
          message: "the owner server is still listed by its supplier",
          timeout: 600_000,
          intervals: [15_000],
        })
        .toBe(true);
      await attachJson("existing-target-day2-cleanup.json", {
        stack_id: stackId,
        destroy_job_id: destroy?.id,
        stack_absent_for_owner: true,
        server_detached: true,
        owner_server_provider: supplier.provider,
        provider_absent: true,
      });
      const destinationTeardownError = await destinationTeardown;
      if (destinationTeardownError) throw destinationTeardownError;
    } finally {
      const cleanupFailed = (step: string) => (error: unknown) =>
        logRuntimeE2E(`existing-target-day2 cleanup ${step} failed`, {
          message: redactText(String(error)).slice(0, 600),
        });
      // A destination teardown already running finishes first.
      await destinationTeardown;
      if (destinationStackId && !destinationDestroyed) {
        destinationDestroyed = await destroyRuntimeStackViaApi(
          auth.token,
          destinationStackId,
        ).then(
          () => true,
          (error) => (cleanupFailed("destination destroy")(error), false),
        );
      }
      if (destinationServerId && !destinationDetached) {
        destinationDetached = await detachOwnerServer(
          auth.token,
          destinationServerId,
        ).then(
          () => true,
          (error) => (cleanupFailed("destination detach")(error), false),
        );
      }
      if (destinationStackId && !destinationDestroyed && destinationDetached) {
        await removeLifecycleStackWithOwnerWord(auth.token, destinationStackId)
          .then(() => waitForStackAbsent(auth.token, destinationStackId))
          .catch(cleanupFailed("destination destroy after detach"));
      }
      if (!destinationReleased) await destinationResource?.release();
      if (stackId && !destroyed) {
        destroyed = await destroyRuntimeStackViaApi(auth.token, stackId).then(
          () => true,
          (error) => (cleanupFailed("destroy")(error), false),
        );
      }
      if (serverId && !detached) {
        detached = await detachOwnerServer(auth.token, serverId).then(
          () => true,
          (error) => (cleanupFailed("detach")(error), false),
        );
      }
      // A first rollout that failed after Apply ran leaves no applied
      // workload to tear down on the node, so the plain destroy is refused;
      // once the server is detached, the owner removes the stack without it.
      if (stackId && !destroyed && detached) {
        await removeLifecycleStackWithOwnerWord(auth.token, stackId)
          .then(() => waitForStackAbsent(auth.token, stackId))
          .catch(cleanupFailed("destroy after detach"));
      }
      if (!released) await resource?.release();
    }
  });

  // B3 (paid-beta journey, PUBLIC-BETA-PLAN "Existing local server"): the
  // owner connects one declared protected local server through the regular
  // Creation Wizard local-server path (the install command, run over the
  // owner's own SSH), and the stack-lifecycle coverage runs on it: Basement
  // apply and verify, backup, the restore drill read-back, upgrade and
  // verify, then removal of the product state. The server stays intact: it is
  // reached only through its pinned host key, never reinstalled, rebooted on
  // purpose or deleted, and its identity is read back at the end. Every step
  // lands in local-lifecycle-receipt.json, which
  // scripts/paid-journey-receipt.mjs maps onto the journey contract.
  test("local-anchor connects the declared local server through the Wizard and runs its lifecycle with the server intact", async ({
    page,
  }) => {
    test.skip(!LOCAL_ANCHOR_TARGET_ID, "HOMELAB_E2E_LOCAL_TARGET_ID names the declared local server");
    test.setTimeout(150 * 60_000);
    const anchor = await localAnchorFromEnv();
    const receipt: LocalLifecycleReceipt = {
      schemaVersion: "homelab.local-lifecycle-receipt/v1",
      targetId: LOCAL_ANCHOR_TARGET_ID,
      kit: "basement-kit",
      testSourceCommit: process.env.GITHUB_SHA ?? (await testSourceCommit().catch(() => "")),
      startedAt: new Date().toISOString(),
      finishedAt: "",
      custody: { hostKeyPinned: true, hostKeyFingerprint: anchor.fingerprint, before: null, after: null },
      steps: {},
    };
    const auth = await authenticateRuntimeUser("cloud", page, RUNTIME_AUTH_OPTIONS);
    // Rendered en/de UI-locale observation in a separate context, before any
    // local-server step; the receipt composer binds or rejects it.
    const localeBrowser = page.context().browser();
    if (localeBrowser) {
      await observeRuntimeLocales({
        browser: localeBrowser,
        authenticatedPage: page,
        journey: "B3",
        baseUrl: PRODUCT_BASE,
        artifactsDir: ARTIFACTS_DIR,
      });
    }
    let stackId = "";
    let serverId = "";
    let destroyed = false;
    let detached = false;
    try {
      receipt.custody.before = await anchor.identity();
      let pairingJobId = "";
      const enrolled = await enrollAndDeployLifecycleStack(
        page,
        auth.token,
        { provider: "local-anchor", provision: async () => anchor.server },
        {
          onStack: (id) => {
            stackId = id;
          },
          onResource: () => undefined,
          onServer: (id) => {
            serverId = id;
          },
          onPairingJob: (id) => {
            pairingJobId = id;
          },
        },
        { name: `b3-local-anchor-${runtimeRunId()}`, environmentClass: "local" },
      );
      const deployed = await waitForDeployedStack(auth.token, stackId);
      const agentId = String(deployed.server.agent_id ?? "");
      expect(agentId, "the connected server names its agent").not.toBe("");
      const aggregate = await readServerAggregate(auth.token, serverId);
      expect(aggregate.connection?.state).toBe("connected");
      receipt.steps.connect = {
        status: "passed",
        stack_id: stackId,
        server_id: serverId,
        agent_id: agentId,
        pairing_job_id: pairingJobId,
        hostname: receipt.custody.before.hostname,
        connection: String(aggregate.connection?.state ?? ""),
      };
      receipt.steps.apply = {
        status: "passed",
        job_id: String(enrolled.deploy.job_id ?? ""),
        stackkit: deployed.server.stackkit ?? null,
        running_services: deployed.runningServices,
        service_count: deployed.serviceCount,
      };

      await waitForServerStackActions(auth.token, serverId, [
        "backup_configure",
        "backup_run",
        "backup_status",
        "restore_drill",
        "upgrade",
        "verify",
      ]);
      const verify = await runStackKitLifecycleOperation(auth.token, stackId, agentId, "verify");
      receipt.steps.verify = { status: "passed", job_id: String(verify.job.id ?? ""), success: verify.result.success === true };

      const configure = await runStackKitLifecycleOperation(auth.token, stackId, agentId, "backup_configure", { owner_approved: true });
      const backup = await runStackKitLifecycleOperation(auth.token, stackId, agentId, "backup_run", { owner_approved: true });
      const snapshotAnchor = String(backup.result.backup?.snapshot_anchor_id ?? "");
      expect(snapshotAnchor).toMatch(/^sha256:[a-f0-9]{64}$/);
      const backupStatus = await runStackKitLifecycleOperation(auth.token, stackId, agentId, "backup_status");
      const recoveryPoints = recoveryPointsOf(backupStatus.result);
      expect(recoveryPoints.length).toBeGreaterThan(0);
      expect(recoveryPoints.every((point) => point.state === "recorded")).toBe(true);
      receipt.steps.backup = {
        status: "passed",
        configure_job_id: String(configure.job.id ?? ""),
        job_id: String(backup.job.id ?? ""),
        snapshot_anchor_id: snapshotAnchor,
        status_job_id: String(backupStatus.job.id ?? ""),
        recovery_points: recoveryPoints.length,
      };

      // Read-back: the restore drill restores that snapshot apart from the
      // running stack and verifies it; the live services are not replaced.
      const drill = await runStackKitLifecycleOperation(auth.token, stackId, agentId, "restore_drill", {
        owner_approved: true,
        snapshot_anchor_id: snapshotAnchor,
      });
      const restoredAnchor = String(
        drill.result.advanced_result?.report?.anchorId ?? drill.result.snapshot_anchor_id ?? "",
      );
      receipt.steps.restore = {
        status: "passed",
        job_id: String(drill.job.id ?? ""),
        requested_anchor_id: snapshotAnchor,
        restored_anchor_id: restoredAnchor,
        drill_id: String(drill.result.advanced_result?.report?.drillId ?? ""),
        success: drill.result.success === true,
      };
      expect(restoredAnchor, "the drill restored the backup's own snapshot").toBe(snapshotAnchor);

      const upgrade = await runStackKitLifecycleOperation(auth.token, stackId, agentId, "upgrade", {
        owner_approved: true,
        target_release: MANAGED_UPGRADE_TARGET_RELEASE,
      });
      const afterUpgrade = await runStackKitLifecycleOperation(auth.token, stackId, agentId, "verify");
      receipt.steps.upgrade = {
        status: "passed",
        job_id: String(upgrade.job.id ?? ""),
        release: releaseOf(upgrade.result),
        verify_job_id: String(afterUpgrade.job.id ?? ""),
        verify_success: afterUpgrade.result.success === true,
      };

      // Remove the product state: the stack, then the server binding.
      const destroy = await destroyRuntimeStackViaApi(auth.token, stackId);
      expect(destroy?.state).toBe("completed");
      await waitForStackAbsent(auth.token, stackId);
      destroyed = true;
      await detachOwnerServer(auth.token, serverId);
      detached = true;
      receipt.steps.remove = {
        status: "passed",
        destroy_job_id: String(destroy?.id ?? ""),
        stack_absent_for_owner: true,
        server_detached: true,
        // Detach revokes the server's credentials without touching the host:
        // the Guard service (now revoked), Docker and StackKits stay installed.
        node_software_left: true,
      };

      const after = await anchor.identity();
      receipt.custody.after = after;
      const before = receipt.custody.before;
      expect(after.hostname, "the server keeps its hostname").toBe(before.hostname);
      expect(after.machine_id_sha256, "the server keeps its installation").toBe(before.machine_id_sha256);
      receipt.steps.preserved = { status: "passed", same_host_key: true, same_hostname: true, same_installation: true, rebooted: after.boot_id !== before.boot_id };
    } finally {
      const cleanupFailed = (step: string) => (error: unknown) =>
        logRuntimeE2E(`local-anchor cleanup ${step} failed`, {
          message: redactText(String(error)).slice(0, 600),
        });
      // Product state only; the server itself is never touched here.
      if (stackId && !destroyed) {
        await destroyRuntimeStackViaApi(auth.token, stackId).catch(cleanupFailed("destroy"));
      }
      if (serverId && !detached) {
        await detachOwnerServer(auth.token, serverId).catch(cleanupFailed("detach"));
      }
      receipt.finishedAt = new Date().toISOString();
      await mkdir(ARTIFACTS_DIR, { recursive: true });
      await writeFile(path.join(ARTIFACTS_DIR, "local-lifecycle-receipt.json"), `${JSON.stringify(receipt, null, 2)}\n`);
      await attachJson("local-lifecycle-receipt.json", receipt);
      await anchor.release();
    }
  });

  // The owner deletes the server a stack runs on, then removes the stack. The
  // node can never answer a removal, so the product proves the server gone
  // itself (silent beyond the stale window, no lease, owner-operated) and takes
  // the owner's confirmation as the evidence for a host only its owner can
  // vouch for: the first request is refused with the servers to confirm, a
  // confirmation naming another server is refused, and the exact confirmation
  // removes the stack and ends the server's custody without a node. Backup and
  // update are covered by the scenario above and not repeated here.
  test("stack-lifecycle-offline removes a stack after its owner server is deleted", async ({
    page,
  }) => {
    test.setTimeout(90 * 60_000);
    const supplier = ownerServerSupplierFromEnv();
    const auth = await authenticateRuntimeUser(
      "oneliner",
      page,
      RUNTIME_AUTH_OPTIONS,
    );
    let resource: OwnerServer | undefined;
    let stackId = "";
    let serverId = "";
    let removed = false;
    try {
      await enrollAndDeployLifecycleStack(page, auth.token, supplier, {
        onStack: (id) => {
          stackId = id;
        },
        onResource: (server) => {
          resource = server;
        },
        onServer: (id) => {
          serverId = id;
        },
      });
      const deployed = await waitForDeployedStack(auth.token, stackId);
      expect(deployed.server.status).toBe("connected");
      expect(deployed.runningServices).toBeGreaterThan(0);

      // The owner deletes the server at its supplier; the supplier reads it
      // back absent, and the product sees the node go silent.
      const gone = resource!;
      await gone.release();
      if (gone.isAbsent) {
        expect(
          await gone.isAbsent(),
          "the supplier no longer lists the server",
        ).toBe(true);
      }
      const offline = await waitForServerOffline(auth.token, serverId);
      expect(offline.connection?.state).toBe("offline");

      // Without the owner's word the product refuses and names the server.
      const refused = await requestStackDestroy(auth.token, stackId);
      expect(refused.status, refused.text).toBe(409);
      const refusal = lifecycleRecord(
        lifecycleRecord(refused.json.error).details,
      );
      expect(refusal.reason_code).toBe("server_absence_confirmation_required");
      const refusedServers = (refusal.servers ?? []) as LifecycleRecord[];
      expect(refusedServers.map((server) => server.id)).toEqual([serverId]);

      // A confirmation of a server this stack does not hold is refused: the
      // confirmation names exactly the offline servers.
      const wrong = await requestStackDestroy(auth.token, stackId, [
        "server_000000000000000000000000",
      ]);
      expect(wrong.status, wrong.text).toBe(422);
      expect(
        lifecycleRecord(lifecycleRecord(wrong.json.error).details).reason_code,
      ).toBe("offline_removal_confirmation_invalid");

      // The exact confirmation removes the stack without its node, and the
      // control-plane process stays up through it.
      const uptimeBefore = await controlPlaneUptimeSeconds();
      const removalStartedAt = Date.now();
      const accepted = await requestStackDestroy(auth.token, stackId, [
        serverId,
      ]);
      expect(accepted.status, accepted.text).toBe(202);
      const jobId = String(lifecycleRecord(accepted.json.data).job_id ?? "");
      expect(jobId, "the removal is accepted as a job").not.toBe("");
      const job = await waitForJobTerminal(auth.token, jobId, 300_000);
      await attachJson(
        "stack-lifecycle-offline-removal-job.json",
        redactObject(job),
      );
      expect(job.state, runtimeJobFailureSummary(job)).toBe("completed");
      const uptimeAfter = await controlPlaneUptimeSeconds();
      expect(
        uptimeAfter - uptimeBefore,
        "the control-plane process ran through the whole removal",
      ).toBeGreaterThan((Date.now() - removalStartedAt) / 1_000 - 5);
      const result = lifecycleRecord(job.result);
      const evidence = lifecycleRecord(result.offline_removal_evidence);
      expect(evidence.basis).toBe("owner_confirmation");
      expect(
        ((evidence.servers ?? []) as LifecycleRecord[]).map(
          (server) => server.server_id,
        ),
      ).toEqual([serverId]);
      expect(result.offline_removal_retired).toEqual([serverId]);
      await waitForStackAbsent(auth.token, stackId);
      removed = true;

      // Read back: the stack is gone for the owner and so is the server's
      // custody (the aggregate is a tombstone, not in the inventory).
      const retired = await waitForServerRetired(auth.token, serverId);
      await attachJson("stack-lifecycle-offline-removed.json", {
        stack_id: stackId,
        server_id: serverId,
        removal_job_id: jobId,
        removal_job_state: job.state,
        evidence_basis: evidence.basis,
        server_lifecycle: retired,
        stack_absent_for_owner: true,
      });
    } finally {
      const cleanupFailed = (step: string) => (error: unknown) =>
        logRuntimeE2E(`stack-lifecycle-offline cleanup ${step} failed`, {
          message: redactText(String(error)).slice(0, 600),
        });
      if (stackId && !removed) {
        await removeLifecycleStackWithOwnerWord(auth.token, stackId).catch(
          cleanupFailed("removal"),
        );
      }
      await resource?.release();
    }
  });
});

// Guard may still be completing its session when a rollout fails early, so
// the Day-2 gate observes enrollment for a bounded window and always logs
// why it proceeds or skips.
async function waitForManagedDay2Enrollment(
  api: GatewaySessionKeeper,
  leaseId: string,
  timeoutMs = 180_000,
) {
  const deadline = Date.now() + timeoutMs;
  let last: Record<string, any> | undefined;
  let lastError = "";
  while (Date.now() < deadline) {
    try {
      last = await monthlyRuntimeRequest(api, leaseId, "", api.apiBase);
      lastError = "";
      if (last?.enrollment_status === "enrolled") break;
    } catch (error) {
      lastError = error instanceof Error ? error.message : String(error);
    }
    await delay(15_000);
  }
  logRuntimeE2E("managed Day-2 enrollment probe", {
    lease_id: leaseId,
    enrollment_status: last?.enrollment_status,
    observed_state: last?.observed_state,
    lease_state: last?.lease_state,
    desired_state: last?.desired_state,
    status_state: last?.status?.state,
    error: lastError.slice(0, 300),
  });
  if (last?.enrollment_status !== "enrolled") {
    // The managed installer reports the phase it failed in to the lease's
    // runtime log (internal/routes/workers_bootstrap_logs.go); without it a
    // Guard that never connects reads only as installer_failed.
    const entries = await fetchRuntimeApi<Array<Record<string, any>>>(
      api,
      `/api/v1/runtime/logs?lease_id=${encodeURIComponent(leaseId)}&limit=50`,
      api.apiBase,
    ).catch((error): Array<Record<string, any>> => [
      { message: `runtime log read failed: ${error}` },
    ]);
    logRuntimeE2E("managed bootstrap runtime log", {
      lease_id: leaseId,
      entries: (Array.isArray(entries) ? entries : []).slice(-20).map((entry) => ({
        timestamp: entry.timestamp,
        source: entry.source,
        level: entry.level,
        message: redactText(String(entry.message ?? "")).slice(0, 400),
      })),
    });
  }
  return last;
}

// Stop and start each wait up to 12 minutes for provider convergence; the
// reconnect and SSH steps are bounded by the product's own timeouts.
const MANAGED_DAY2_BUDGET_MS = 1_800_000;

// The scoped address read plus up to three minutes for a fresh host to answer.
const MANAGED_KOMBIFY_ME_BUDGET_MS = 5 * 60_000;

// Upgrade, bounded retry and port claims on the converged managed node
// (paid-beta B4/B5, scripts/paid-journey-receipt.mjs). Each part is written
// into `evidence` as soon as it is observed, so the lifecycle receipt keeps
// what passed when a later part throws.
//   upgrade        the owner upgrades the deployed StackKit to the release
//                  the control plane pins (HOMELAB_RUNTIME_E2E_UPGRADE_TARGET_RELEASE,
//                  as the product's own upgrade action does), then verification passes
//   bounded_retry  the exact rollout retry is bounded to a failed rollout on
//                  its active lease: on the converged stack it is refused
//                  because the stack is not a failed rollout (409
//                  rollout_retry_conflict), creates no job and leaves the
//                  lease in place
//   port_claims    the server's current port-claim generation holds active
//                  claims of this stack with complete listener evidence
//                  (polled: the Guard reports listeners after the rollout)
// Action wait 15, upgrade 31, verify 20 and ports 5 minutes, plus headroom.
const MANAGED_LIFECYCLE_BUDGET_MS = 75 * 60_000;
const MANAGED_UPGRADE_TARGET_RELEASE =
  String(process.env.HOMELAB_RUNTIME_E2E_UPGRADE_TARGET_RELEASE ?? "").trim() || "latest";

// The kit's upgrade policy as the StackKits release the product runs declares
// it (`upgradePolicy.support` in the kit's CUE definition). The product names
// that release and its public source commit; the definition is read there.
async function stackKitUpgradePolicy(
  session: GatewaySessionKeeper,
  kit: string,
): Promise<ManagedUpgradePolicy> {
  const catalog = await fetchRuntimeApi<{ release?: LifecycleRecord }>(
    session,
    "/api/v1/stackkits/use-cases",
    session.apiBase,
  );
  const release = lifecycleRecord(catalog.release);
  const tag = String(release.tag ?? "");
  const sourceRef = String(release.publicSourceSha ?? "");
  const repository =
    /^https:\/\/github\.com\/([\w.-]+\/[\w.-]+)\/releases\/tag\//.exec(
      String(release.releaseUrl ?? ""),
    )?.[1] ?? "";
  expect(tag, "the product names its StackKits release").toMatch(
    /^v\d+\.\d+\.\d+$/,
  );
  expect(sourceRef, "the release names its public source commit").toMatch(
    /^[0-9a-f]{40}$/,
  );
  expect(repository, "the release names its public repository").not.toBe("");
  const sourceUrl = `https://raw.githubusercontent.com/${repository}/${sourceRef}/${kit}/stackfile.cue`;
  const definition = await retryTransient(`${kit} definition`, async () => {
    const response = await fetch(sourceUrl, {
      signal: AbortSignal.timeout(30_000),
    });
    const text = await response.text();
    if (!response.ok) {
      throw new Error(
        `${kit} definition at ${sourceRef}: HTTP ${response.status}`,
      );
    }
    return text;
  });
  const support =
    /upgradePolicy:\s*\{[^}]*?\bsupport:\s*"([a-z]+)"/.exec(definition)?.[1] ??
    "";
  expect(
    ["unsupported", "preview", "supported"],
    `${kit} declares an upgrade policy`,
  ).toContain(support);
  return {
    kit,
    support,
    release: tag,
    source_ref: sourceRef,
    source_url: sourceUrl,
  };
}

// What an upgrade request must leave alone: the node's inventory revision and
// the stack's services with their desired state and version. observed_at is
// the latest inventory that observed the stack's services (Guard clock).
async function managedNodeSnapshot(
  session: GatewaySessionKeeper,
  serverId: string,
  stackId: string,
) {
  // The registry is read first, so the revision read after it is at least as
  // new as the observation it reports.
  const registry = await fetchRuntimeApi<{ services?: LifecycleRecord[] }>(
    session,
    "/api/v1/registry/services",
    session.apiBase,
  );
  const server = await fetchRuntimeApi<LifecycleRecord>(
    session,
    `/api/v1/servers/${encodeURIComponent(serverId)}`,
    session.apiBase,
  );
  const rows = (registry.services ?? []).filter(
    (service) => service.kit_deployment_id === stackId,
  );
  const services = rows
    .map((service) =>
      [
        String(service.id ?? ""),
        String(service.name ?? ""),
        String(service.desired_state ?? ""),
        JSON.stringify(service.version ?? null),
      ].join("|"),
    )
    .sort();
  return {
    inventory_revision: Number(server.inventory_revision ?? 0),
    services,
    observed_at: Math.max(
      0,
      ...rows
        .map((service) => Date.parse(String(service.observed_at ?? "")))
        .filter(Number.isFinite),
    ),
  };
}

async function runManagedLifecycleEvidence(args: {
  session: GatewaySessionKeeper;
  stackId: string;
  leaseId: string;
  provisionJobId: string;
  server: RuntimeStackOperationServer;
  evidence: ManagedLifecycleEvidence;
}) {
  const { session, stackId, leaseId, evidence } = args;
  const apiBase = session.apiBase;
  const serverRow = args.server as unknown as Record<string, unknown>;
  // Canonical rows carry server_id; id is the legacy projection's key.
  const serverId = String(serverRow.server_id ?? args.server.id ?? "").trim();
  const agentId = String(serverRow.agent_id ?? "").trim();
  expect(serverId, "the managed stack names its server").not.toBe("");
  expect(agentId, "the managed server names its agent").not.toBe("");

  await test.step("Managed upgrade: the kit's upgrade policy is followed and verified", async () => {
    const deadline = Date.now() + 900_000;
    let actions: string[] = [];
    while (Date.now() < deadline) {
      const aggregate = await fetchRuntimeApi<LifecycleRecord>(
        session,
        `/api/v1/servers/${encodeURIComponent(serverId)}`,
        apiBase,
      );
      actions = ((aggregate.stack_actions ?? []) as unknown[]).map(String);
      if (actions.includes("upgrade") && actions.includes("verify")) break;
      await delay(10_000);
    }
    expect(actions, "the managed server admits upgrade and verify").toEqual(
      expect.arrayContaining(["upgrade", "verify"]),
    );
    const policy = await stackKitUpgradePolicy(
      session,
      MANAGED_RUNTIME_STACKKIT,
    );
    await attachJson("stack-upgrade-policy.json", policy);
    if (policy.support === "unsupported") {
      // StackKits refuses a fresh upgrade of such a kit before it resolves a
      // release or touches the node. The owner gets that refusal with its
      // reason, and the node keeps its inventory and services.
      const before = await managedNodeSnapshot(session, serverId, stackId);
      const refused = await submitStackKitLifecycleOperation(
        session,
        stackId,
        agentId,
        "upgrade",
        {
          owner_approved: true,
          target_release: MANAGED_UPGRADE_TARGET_RELEASE,
        },
        1_200_000,
        apiBase,
      );
      // Compare only once an inventory observed the node after the refusal,
      // so an unchanged node is a read-back, not an early read.
      const settled = await managedNodeSnapshot(session, serverId, stackId);
      let after = settled;
      const observedDeadline = Date.now() + 120_000;
      while (
        !(after.observed_at > settled.observed_at) &&
        Date.now() < observedDeadline
      ) {
        await delay(2_000);
        after = await managedNodeSnapshot(session, serverId, stackId);
      }
      const command = lifecycleRecord(
        lifecycleRecord(refused.result.command_result).data,
      );
      const outcome = lifecycleRecord(refused.result.last_outcome);
      const guidance = lifecycleRecord(refused.result.user_guidance);
      evidence.upgrade = {
        policy,
        outcome: "refused_by_policy",
        job_id: String(refused.job.id ?? ""),
        status: String(refused.job.state ?? ""),
        success: refused.result.success === true,
        stackkit_reason_code: String(command.reasonCode ?? ""),
        reason_code: String(refused.result.reason_code ?? ""),
        outcome_reason_code: String(outcome.reason_code ?? ""),
        guidance_title: String(guidance.title ?? ""),
        inventory_revision_before: before.inventory_revision,
        inventory_revision_after: after.inventory_revision,
        inventory_observed_after_refusal:
          after.observed_at > settled.observed_at
            ? new Date(after.observed_at).toISOString()
            : "",
        services: before.services.length,
        services_unchanged:
          JSON.stringify(after.services) === JSON.stringify(before.services),
        release: { version: "", archive_sha256: "" },
        verify_job_id: "",
        verify_success: false,
      };
      expect(refused.job.state, runtimeJobFailureSummary(refused.job)).toBe(
        "failed",
      );
      expect(refused.result.operation).toBe("upgrade");
      expect(refused.result.success).toBe(false);
      expect(evidence.upgrade.stackkit_reason_code).toBe(
        "upgrade_kit_unsupported",
      );
      expect(evidence.upgrade.reason_code, "the job keeps the refusal").toBe(
        "upgrade_kit_unsupported",
      );
      expect(evidence.upgrade.outcome_reason_code).toBe(
        "upgrade_kit_unsupported",
      );
      expect(evidence.upgrade.guidance_title, "the owner is told why").not.toBe(
        "",
      );
      expect(String(guidance.body ?? "")).not.toBe("");
      expect(before.inventory_revision).toBeGreaterThan(0);
      expect(
        evidence.upgrade.inventory_observed_after_refusal,
        "an inventory observed the node after the refusal",
      ).not.toBe("");
      expect(after.inventory_revision, "the node inventory is unchanged").toBe(
        before.inventory_revision,
      );
      expect(before.services.length).toBeGreaterThan(0);
      expect(after.services, "the stack's services are unchanged").toEqual(
        before.services,
      );
      // A refusal before any change leaves the stack running, so it stays in
      // the drift schedule, which checks only running stacks (platform-j0ap6).
      const stackAfterRefusal = (await getStackList(session, apiBase)).find(
        (stack) => stack.id === stackId,
      );
      expect(
        String(stackAfterRefusal?.status ?? ""),
        "the refused upgrade leaves the stack running",
      ).toBe("running");
      const verify = await runStackKitLifecycleOperation(
        session,
        stackId,
        agentId,
        "verify",
        {},
        1_200_000,
        apiBase,
      );
      evidence.upgrade.release = releaseOf(verify.result);
      evidence.upgrade.verify_job_id = String(verify.job.id ?? "");
      evidence.upgrade.verify_success = verify.result.success === true;
      return;
    }
    const upgrade = await runStackKitLifecycleOperation(
      session,
      stackId,
      agentId,
      "upgrade",
      { owner_approved: true, target_release: MANAGED_UPGRADE_TARGET_RELEASE },
      STACKKIT_UPGRADE_OBSERVATION_MS,
      apiBase,
    );
    const verify = await runStackKitLifecycleOperation(
      session,
      stackId,
      agentId,
      "verify",
      {},
      1_200_000,
      apiBase,
    );
    // The preview transaction names its pre-upgrade Kopia snapshot anchor
    // and executor-state rollback anchor, and commits only after Verify.
    const upgraded = lifecycleRecord(
      lifecycleRecord(upgrade.result.command_result).data,
    );
    const checkpoint = lifecycleRecord(upgraded.checkpoint);
    const transaction = lifecycleRecord(upgraded.transaction);
    evidence.upgrade = {
      policy,
      outcome: "upgraded",
      job_id: String(upgrade.job.id ?? ""),
      status: String(upgrade.result.status ?? ""),
      success: upgrade.result.success === true,
      release: releaseOf(upgrade.result),
      verify_job_id: String(verify.job.id ?? ""),
      verify_success: verify.result.success === true,
      stackkit_support: String(lifecycleRecord(upgraded.upgradePolicy).support ?? ""),
      operation_id: String(checkpoint.operationId ?? ""),
      kopia_anchor_id: String(checkpoint.kopiaAnchorId ?? ""),
      executor_state_snapshot_id: String(checkpoint.executorStateSnapshotId ?? ""),
      transaction_status: String(transaction.status ?? ""),
    };
    expect(upgrade.result.success, "the upgrade succeeds").toBe(true);
    expect(evidence.upgrade.stackkit_support, "StackKits admitted the kit's policy").toBe(policy.support);
    expect(evidence.upgrade.kopia_anchor_id, "the pre-upgrade snapshot anchor").toMatch(/^sha256:[0-9a-f]{64}$/);
    expect(evidence.upgrade.executor_state_snapshot_id, "the rollback anchor").toMatch(/^sha256:[0-9a-f]{64}$/);
    expect(evidence.upgrade.transaction_status, "the transaction committed").toBe("succeeded");
    expect(verify.result.success, "the upgraded stack verifies").toBe(true);
  });

  await test.step("Managed bounded retry: a converged rollout is not retried", async () => {
    expect(args.provisionJobId, "the provision job is known").not.toBe("");
    const jobsPath = `/api/v1/jobs?stack_id=${encodeURIComponent(stackId)}&per_page=100`;
    const before = await fetchRuntimeApi<RuntimeJobListPayload>(session, jobsPath, apiBase);
    const response = await authorizedFetch(
      session,
      runtimeApiUrl(apiBase, `/api/v1/stacks/${encodeURIComponent(stackId)}/retry-rollout`),
      {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-Idempotency-Key": `managed-bounded-retry-${randomUUID()}`,
        },
        body: JSON.stringify({ source_job_id: args.provisionJobId, lease_id: leaseId }),
      },
    );
    const text = await response.text();
    const body = lifecycleRecord(text);
    const details = lifecycleRecord(lifecycleRecord(body.error).details ?? body.details);
    const reasonCode = String(details.reason_code ?? "");
    const after = await fetchRuntimeApi<RuntimeJobListPayload>(session, jobsPath, apiBase);
    const ids = (payload: RuntimeJobListPayload) =>
      (payload.items ?? []).map((item) => String(item.id ?? "")).sort();
    const status = await monthlyRuntimeRequest(session, leaseId, "", apiBase);
    // The retry names the stack's own rollout; reading it back tells a
    // converged rollout apart from a wrong job or lease.
    const source = await retryTransient("rollout source job", () =>
      fetchRuntimeApi<LifecycleRecord>(
        session,
        `/api/v1/jobs/${encodeURIComponent(args.provisionJobId)}`,
        apiBase,
      ),
    );
    const sourceJob = {
      id: String(source.id ?? ""),
      type: String(source.type ?? ""),
      state: String(source.state ?? ""),
      stack_id: String(source.stack_id ?? ""),
      lease_id: String(lifecycleRecord(source.result).lease_id ?? ""),
    };
    evidence.bounded_retry = {
      http_status: response.status,
      reason_code: reasonCode,
      detail: redactText(String(details.detail ?? "")).slice(0, 200),
      jobs_before: ids(before).length,
      jobs_after: ids(after).length,
      new_jobs: ids(after).filter((id) => !ids(before).includes(id)),
      lease_id: String(status.lease_id ?? leaseId),
      enrollment_status: String(status.enrollment_status ?? ""),
      source_job: sourceJob,
    };
    expect(response.status, redactText(text)).toBe(409);
    expect(reasonCode).toBe("rollout_retry_conflict");
    // Every invariant refuses with the same code. The retry is bounded by the
    // converged rollout when the stack is not a failed rollout, or when its
    // source -- this stack's own deploy on this lease -- completed: the
    // product checks the source job before the stack state.
    const convergedSource =
      /source job is not a failed deploy for this stack/.test(
        evidence.bounded_retry.detail,
      ) &&
      sourceJob.id === args.provisionJobId &&
      sourceJob.type === "deploy" &&
      sourceJob.state === "completed" &&
      sourceJob.stack_id === stackId &&
      sourceJob.lease_id === leaseId;
    expect(
      /not a failed rollout/.test(evidence.bounded_retry.detail) ||
        convergedSource,
      `the refusal is bounded by the converged rollout: ${evidence.bounded_retry.detail}`,
    ).toBe(true);
    expect(evidence.bounded_retry.new_jobs, "a refused retry creates no job").toEqual([]);
    expect(evidence.bounded_retry.enrollment_status).toBe("enrolled");
  });

  await test.step("Managed port claims: the active generation is read back", async () => {
    const deadline = Date.now() + 300_000;
    let ports: LifecycleRecord = {};
    let allocations: LifecycleRecord[] = [];
    let ownActive: LifecycleRecord[] = [];
    for (;;) {
      ports = await fetchRuntimeApi<LifecycleRecord>(
        session,
        `/api/v1/servers/${encodeURIComponent(serverId)}/ports`,
        apiBase,
      );
      allocations = (Array.isArray(ports.allocations) ? ports.allocations : []) as LifecycleRecord[];
      ownActive = allocations.filter(
        (item) => item.kit_deployment_id === stackId && item.claim_state === "active" && item.desired === true,
      );
      if ((ports.listeners_complete === true && ownActive.length > 0) || Date.now() > deadline) break;
      await delay(15_000);
    }
    evidence.port_claims = {
      server_id: String(ports.server_id ?? ""),
      server_generation: Number(ports.server_generation ?? 0),
      inventory_revision: Number(ports.inventory_revision ?? 0),
      listeners_complete: ports.listeners_complete === true,
      allocations: allocations.length,
      active_stack_claims: ownActive.length,
      claim_states: [...new Set(allocations.map((item) => String(item.claim_state ?? "")))].sort(),
    };
    expect(evidence.port_claims.server_id).toBe(serverId);
    expect(evidence.port_claims.server_generation).toBeGreaterThan(0);
    expect(evidence.port_claims.listeners_complete, "listener evidence is complete").toBe(true);
    expect(ownActive.length, "the stack holds active port claims").toBeGreaterThan(0);
  });
}

async function managedDay2Evidence(
  api: GatewaySessionKeeper,
  leaseId: string,
  stackId: string,
) {
  return runManagedDay2Evidence({
    bearer: api,
    apiUrl: (apiPath) => runtimeApiUrl(api.apiBase, apiPath),
    leaseId,
    stackId,
    log: logRuntimeE2E,
  });
}

async function monthlyRuntimeRequest(
  token: RuntimeBearer,
  leaseId: string,
  suffix: string,
  apiBase = API_BASE,
) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(apiBase, `/api/v1/monthly-runtimes/${leaseId}${suffix}`),
  );
  const text = await response.text();
  const json = text ? JSON.parse(text) : {};
  if (!response.ok) {
    throw new Error(
      `Monthly Runtime request ${suffix || "status"} failed (HTTP ${response.status}): ${text}`,
    );
  }
  return json.data ?? json;
}

async function createLayoutWizardRun(
  token: string,
  request: Record<string, unknown>,
): Promise<Record<string, unknown>> {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(API_BASE, "/api/v1/wizard/runs"),
    {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "X-Idempotency-Key": `layout-e2e-${randomUUID()}`,
      },
      body: JSON.stringify(request),
    },
  );
  const text = await response.text();
  // The first request must be accepted (kombify-Techstack-57kp): on stable
  // 0.42.8 every first request of a keyed install-command run answered 500
  // `wizard_pairing_failed` and only the replay with the same key passed. The
  // journey no longer replays, so that failure fails here instead of hiding.
  if (!response.ok) {
    throw new Error(
      `Wizard run failed (HTTP ${response.status}): ${redactText(text)}`,
    );
  }
  expect(response.status).toBe(202);
  const data = (JSON.parse(text).data ?? {}) as Record<string, unknown>;
  await attachJson(
    `layout-run-${String(data.kit_assignment_mode ?? "run")}.json`,
    redactObject(data),
  );
  return data;
}

async function enrollWithRunToken(
  token: string,
  resource: { ip: string; keyPair: { privateKeyPath: string } },
  run: Record<string, unknown>,
) {
  // Job projections stay secret-free, so the wizard run returns only its
  // pairing job. Like the dashboard's connect action (renewNodePairing), the
  // owner mints the connection token from that job's registration fields.
  let pairing = String(run.bootstrap_token ?? "");
  const pairingJobId = String(run.pairing_job_id ?? "");
  if (!pairing && pairingJobId) {
    const job = (await getJob(token, pairingJobId)) as Record<string, any>;
    const registration = (job?.result ?? {}) as Record<string, unknown>;
    const response = await authorizedFetch(
      token,
      runtimeApiUrl(API_BASE, "/api/v1/trust/pairing-tokens"),
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          stack_id: String(run.kit_deployment_id ?? run.stack_id ?? ""),
          name: "layout-two-node",
          server_provisioning_mode:
            registration.server_provisioning_mode ?? "install-command",
          node_role: registration.server_node_role,
          stackkit: registration.stackkit_foundation,
          services: Array.isArray(registration.requested_services)
            ? registration.requested_services
            : [],
          ...(typeof registration.spec_node_id === "string" &&
          registration.spec_node_id
            ? { spec_node_id: registration.spec_node_id }
            : {}),
        }),
      },
    );
    if (!response.ok) {
      throw new Error(`Connection token mint failed (HTTP ${response.status})`);
    }
    const minted = (await response.json()) as { data?: { token?: string } };
    pairing = String(minted.data?.token ?? "");
  }
  if (!pairing) throw new Error("The wizard run returned no pairing token");
  const hostname = (
    await runSSH(
      resource.ip,
      resource.keyPair.privateKeyPath,
      "hostname",
      30_000,
    )
  ).stdout.trim();
  const installCommand = [
    `curl -fsSL ${shellQuote(`${API_BASE}/install.sh`)} |`,
    `KOMBI_SERVER=${shellQuote(API_BASE)}`,
    `KOMBI_TOKEN=${shellQuote(pairing)}`,
    "HOMELAB_AS_SERVICE=1 sh",
  ].join(" ");
  let result: Awaited<ReturnType<typeof runSSH>>;
  try {
    result = await runSSH(
      resource.ip,
      resource.keyPair.privateKeyPath,
      installCommand,
      300_000,
    );
  } catch (err) {
    // The ssh command line carries the pairing token; never surface it.
    throw new Error(
      redactText(
        (err instanceof Error ? err.message : String(err))
          .split(pairing)
          .join("<pairing>"),
      ),
    );
  }
  await attachText(
    `layout-install-${hostname}.log`,
    redactText(`${result.stdout}\n${result.stderr}`),
  );
  const worker = await waitForWorkerByHostname(token, hostname, 180_000);
  if (worker.approved !== true) {
    await approveWorkerViaApi(token, worker.id, API_BASE);
    await waitForApprovedWorker(token, worker.id);
  }
}

// Use cases can be added once no rollout runs: the extend run refuses only a
// deployment that is still provisioning. A found Stack whose servers enroll
// through the install command stays pending until its first use case deploys.
async function waitForStackSettled(
  token: string,
  stackId: string,
  timeoutMs = 1_800_000,
) {
  const deadline = Date.now() + timeoutMs;
  let status = "";
  while (Date.now() < deadline) {
    const response = await authorizedFetch(
      token,
      runtimeApiUrl(API_BASE, `/api/v1/stacks/${encodeURIComponent(stackId)}`),
    );
    const body = (await response.json()) as { data?: Record<string, unknown> };
    status = String(body.data?.status ?? "").toLowerCase();
    if (status && status !== "provisioning") return status;
    await delay(15_000);
  }
  throw new Error(
    `Timed out waiting for stack ${stackId} to settle; last status=${status}`,
  );
}

async function waitForConnectedStackServers(
  token: string,
  stackId: string,
  count: number,
  timeoutMs = 600_000,
) {
  const deadline = Date.now() + timeoutMs;
  let last: unknown;
  while (Date.now() < deadline) {
    const response = await authorizedFetch(
      token,
      runtimeApiUrl(API_BASE, "/api/v1/servers"),
    );
    const body = (await response.json()) as { data?: unknown };
    const data = body.data as
      | Array<Record<string, any>>
      | { servers?: Array<Record<string, any>> }
      | undefined;
    const servers = Array.isArray(data) ? data : (data?.servers ?? []);
    const connected = servers.filter(
      (server) =>
        server.kit_deployment_id === stackId &&
        server.connection?.state === "connected",
    );
    last = servers.map((server) => ({
      id: server.id,
      stack: server.kit_deployment_id,
      connection: server.connection?.state,
    }));
    if (connected.length >= count) return connected;
    await delay(10_000);
  }
  throw new Error(
    `Timed out waiting for ${count} connected servers on ${stackId}; last=${JSON.stringify(last)}`,
  );
}

// ---- stack-lifecycle journey helpers ------------------------------------

interface LifecycleHooks {
  onStack: (stackId: string) => void;
  onResource: (resource: OwnerServer) => void;
  onServer: (serverId: string) => void;
  onPairingJob?: (pairingJobId: string) => void;
}

// The owner brings one server, runs the install command with the registration
// token a first-run wizard prepared, allows Homelab to save in the Wallet and
// starts the rollout; the rollout is started again (twice at most) when the
// platform itself answered it with an error. What the run created is reported
// through the hooks as soon as it exists, so the caller's cleanup sees it even
// when a later step fails. A caller that deploys several stacks at once gives
// each its own supplier index and grants the Wallet consent once itself, so
// the concurrent runs never navigate the one page.
async function enrollAndDeployLifecycleStack(
  page: Page,
  token: string,
  supplier: ReturnType<typeof ownerServerSupplierFromEnv>,
  hooks: LifecycleHooks,
  run: {
    name?: string;
    // The use cases the first run selects; by default only the foundation.
    goals?: string[];
    environmentClass?: "cloud" | "local";
    serverIndex?: number;
    walletConsentGranted?: boolean;
  } = {},
) {
  const name = run.name ?? `stack-lifecycle-${runtimeRunId()}`;
  const created = await createLifecycleWizardRun(
    token,
    {
      intent: {
        schema: "homelab.wizard-intent/v1",
        run_kind: "first-run",
        name,
        // A run gets only the goals it selects plus the saved goals no release
        // has realized yet (wizard_goal_reconciliation.go), never the use
        // cases an earlier run of the shared persona installed.
        goals: run.goals ?? [],
        // Explicit placement evidence lets the product classify the owner
        // server: a rented VPS is cloud, a server at home is local.
        server: {
          transport: "install-command",
          environment_class: run.environmentClass ?? "cloud",
        },
        // A first run inherits the access mode the person's homelab recorded
        // (wizard_goal_reconciliation.go). A server at home that serves only
        // its LAN chooses local access, as the owner does in the wizard;
        // otherwise a remote mode asks for a domain first.
        ...(run.environmentClass === "local" ? { access: { mode: "local" } } : {}),
        kit_assignment: { mode: "found", kit_slug: "basement-kit" },
      },
    },
    hooks.onStack,
  );
  const stackId = String(created.run.stack_id ?? created.run.kit_deployment_id);
  hooks.onStack(stackId);
  expect(stackId).not.toBe("");
  const pairingJobId = String(created.run.pairing_job_id ?? "");
  expect(pairingJobId, "the run names its registration job").not.toBe("");

  // Enroll: the owner brings one server and runs the install command with
  // the registration token the run prepared.
  const registrationToken = await mintRegistrationToken(
    token,
    stackId,
    pairingJobId,
  );
  hooks.onPairingJob?.(pairingJobId);
  const resource = await supplier.provision(run.serverIndex ?? 1);
  hooks.onResource(resource);
  await enrollOwnerServer(token, resource, registrationToken);
  const connected = await waitForConnectedOwnerServer(token, stackId);
  const serverId = String(connected.id);
  hooks.onServer(serverId);

  // Deploy: a rollout saves its credentials in the owner's kombify Wallet,
  // so the owner first allows Homelab to do that (the consent the
  // product asks for once), then starts the rollout once the product says
  // it can.
  if (!run.walletConsentGranted) {
    const walletConsent = await allowHomelabWalletCreate(page);
    await attachJson("stack-lifecycle-wallet-consent.json", walletConsent);
  }
  await waitForRolloutReadiness(token, stackId);
  let deploy = await startStackRollout(token, stackId);
  let deployJob = await waitForJobTerminal(token, deploy.job_id, 40 * 60_000);
  // A rollout that failed on an answer of the platform itself (the node
  // downloads its StackKits release from the control plane, which a
  // Delivery redeploys now and then) is started again by its owner, as the
  // product offers for a failed rollout; any other failure ends the journey.
  for (
    let restart = 1;
    restart <= 2 &&
    deployJob.state === "failed" &&
    /HTTP 5\d\d|timed out|temporarily unavailable|Orphaned by process restart/i.test(
      runtimeJobFailureSummary(deployJob),
    );
    restart += 1
  ) {
    logRuntimeE2E("rollout failed on a platform answer, restarting", {
      restart,
      summary: runtimeJobFailureSummary(deployJob).slice(0, 300),
    });
    await waitForRolloutReadiness(token, stackId);
    deploy = await startStackRollout(token, stackId);
    deployJob = await waitForJobTerminal(token, deploy.job_id, 40 * 60_000);
  }
  await attachJson("stack-lifecycle-deploy-job.json", redactObject(deployJob));
  expect(deployJob.state, runtimeJobFailureSummary(deployJob)).toBe(
    "completed",
  );

  return { stackId, serverId, deploy };
}

type LifecycleRecord = Record<string, any>;

// Stable redeploys under a running journey (a Delivery answers with an edge
// 502 page for a short while): a read of the owner API retries on those
// answers within its own deadline and fails on anything else.
function isTransientRuntimeError(error: unknown) {
  return /SyntaxError|Unexpected token|HTTP (?:429|5\d\d)|fetch failed|ECONN|ETIMEDOUT|ENOTFOUND|UND_ERR|aborted|timed out|timeout/i.test(
    String(error),
  );
}

async function retryTransient<T>(
  label: string,
  read: () => Promise<T>,
  timeoutMs = 180_000,
): Promise<T> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    try {
      return await read();
    } catch (error) {
      if (!isTransientRuntimeError(error) || Date.now() > deadline) throw error;
      logRuntimeE2E("transient read, retrying", {
        label,
        message: redactText(String(error)).slice(0, 160),
      });
      await delay(5_000);
    }
  }
}

function lifecycleRecord(value: unknown): LifecycleRecord {
  if (typeof value === "string") {
    try {
      return lifecycleRecord(JSON.parse(value));
    } catch {
      return {};
    }
  }
  return value !== null && typeof value === "object" && !Array.isArray(value)
    ? (value as LifecycleRecord)
    : {};
}

// The first request of an install-command run must be accepted: a refused run
// still persisted its stack, which the cleanup of the caller removes.
async function createLifecycleWizardRun(
  token: string,
  request: Record<string, unknown>,
  onStack: (stackId: string) => void,
) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(API_BASE, "/api/v1/wizard/runs"),
    {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "X-Idempotency-Key": `lifecycle-e2e-${randomUUID()}`,
      },
      body: JSON.stringify(request),
    },
  );
  const text = await response.text();
  const json = lifecycleRecord(text);
  if (!response.ok) {
    const details = lifecycleRecord(lifecycleRecord(json.error).details);
    if (typeof details.stack_id === "string" && details.stack_id) {
      onStack(details.stack_id);
    }
    throw new Error(
      `Wizard run failed (HTTP ${response.status}): ${redactText(text)}`,
    );
  }
  expect(response.status).toBe(202);
  const run = lifecycleRecord(json.data);
  await attachJson("stack-lifecycle-run.json", redactObject(run));
  return { run };
}

// Job projections are secret-free, so the owner asks for the connection
// command explicitly: the same pairing-token request the creation page makes
// from the node configuration the run recorded on its registration job.
async function mintRegistrationToken(
  token: string,
  stackId: string,
  pairingJobId: string,
) {
  const job = await getJob(token, pairingJobId);
  expect(job.state, runtimeJobFailureSummary(job)).toBe("completed");
  const metadata = lifecycleRecord(job.result);
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(API_BASE, "/api/v1/trust/pairing-tokens"),
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        stack_id: stackId,
        name: "stack-lifecycle node connection",
        server_provisioning_mode: metadata.server_provisioning_mode,
        node_role: metadata.server_node_role,
        stackkit: metadata.stackkit_foundation,
        services: metadata.requested_services ?? [],
        ...(typeof metadata.environment_class === "string"
          ? { environment_class: metadata.environment_class }
          : {}),
      }),
    },
  );
  const text = await response.text();
  expect(response.status, redactText(text)).toBeLessThan(300);
  const registration = String(
    lifecycleRecord(lifecycleRecord(text).data).token ?? "",
  );
  expect(registration, "the product minted a registration token").not.toBe("");
  return registration;
}

async function enrollOwnerServer(
  token: string,
  resource: { ip: string; keyPair: { privateKeyPath: string }; ssh?: PinnedSSHTarget },
  registrationToken: string,
) {
  const hostname = (
    await runSSH(
      resource.ip,
      resource.keyPair.privateKeyPath,
      "hostname",
      30_000,
      resource.ssh,
    )
  ).stdout.trim();
  // An owner who is not root runs the same command through sudo.
  const asRoot = resource.ssh && resource.ssh.user !== "root" ? "sudo -n env " : "";
  const installCommand = [
    `curl -fsSL ${shellQuote(`${AGENT_ORIGIN}/install.sh`)} |`,
    `${asRoot}KOMBI_SERVER=${shellQuote(AGENT_ORIGIN)}`,
    `KOMBI_TOKEN=${shellQuote(registrationToken)}`,
    "HOMELAB_AS_SERVICE=1 sh",
  ].join(" ");
  let result: Awaited<ReturnType<typeof runSSH>>;
  try {
    result = await runSSH(
      resource.ip,
      resource.keyPair.privateKeyPath,
      installCommand,
      300_000,
      resource.ssh,
    );
  } catch (err) {
    // The ssh command line carries the registration token; never surface it.
    throw new Error(
      redactText(
        (err instanceof Error ? err.message : String(err))
          .split(registrationToken)
          .join("<registration>"),
      ),
    );
  }
  await attachText(
    `stack-lifecycle-install-${hostname}.log`,
    redactText(`${result.stdout}\n${result.stderr}`),
  );
  const worker = await retryTransient("worker lookup", () =>
    waitForWorkerByHostname(token, hostname, 180_000),
  );
  if (worker.approved !== true) {
    await approveWorkerViaApi(token, worker.id, API_BASE);
    await retryTransient("worker approval", () =>
      waitForApprovedWorker(token, worker.id),
    );
  }
  return worker;
}

interface LifecycleOperations {
  readiness?: { can_start?: boolean; message?: string };
  kpis?: Record<string, unknown>;
  servers?: LifecycleRecord[];
  services?: unknown[];
}

async function readStackOperations(token: string, stackId: string) {
  return retryTransient("stack operations", () =>
    fetchRuntimeApi<LifecycleOperations>(
      token,
      `/api/v1/stacks/${encodeURIComponent(stackId)}/operations`,
    ),
  );
}

async function waitForRolloutReadiness(
  token: string,
  stackId: string,
  timeoutMs = 300_000,
) {
  const deadline = Date.now() + timeoutMs;
  let last: LifecycleOperations | undefined;
  while (Date.now() < deadline) {
    last = await readStackOperations(token, stackId);
    if (last.readiness?.can_start === true) return last;
    await delay(5_000);
  }
  throw new Error(
    `The product never reported ${stackId} ready to start; readiness=${JSON.stringify(last?.readiness)}`,
  );
}

// The Wallet owner API sits at the public Gateway and takes the same Auth0
// bearer every Homelab gateway call carries (src/lib/kombify-wallet/
// wallet-api.ts). The grant is the call the creation page's Wallet prompt
// makes when its owner presses Allow.
async function allowHomelabWalletCreate(page: Page) {
  const session = await captureGatewayApiSession(page);
  const walletApi = `${new URL(session.apiBase).origin}/v1/wallet/services/creators`;
  const call = async (init: RequestInit = {}) => {
    const response = await fetch(walletApi, {
      ...init,
      headers: {
        accept: "application/json",
        authorization: `Bearer ${session.token}`,
        ...(init.body === undefined
          ? {}
          : { "content-type": "application/json" }),
      },
      signal: AbortSignal.timeout(30_000),
    });
    const text = await response.text();
    return { status: response.status, body: lifecycleRecord(text), text };
  };
  const before = await call();
  expect(before.status, redactText(before.text)).toBe(200);
  const alreadyAllowed = ((before.body.services ?? []) as string[]).includes(
    "homelab",
  );
  if (!alreadyAllowed) {
    const granted = await call({
      method: "POST",
      body: JSON.stringify({ action: "grant", serviceId: "homelab" }),
    });
    expect(granted.status, redactText(granted.text)).toBe(200);
    expect(granted.body.granted).toBe(true);
  }
  const after = await call();
  expect(((after.body.services ?? []) as string[]).includes("homelab")).toBe(
    true,
  );
  return { already_allowed: alreadyAllowed, allowed: true };
}

// Cloud hands a use case over as /stacks/new?use-case=<id>.
// The owner keeps the deployed server chosen on the Server step, so the
// creation adds to its StackKit (Access, Users and Login stay inactive, no
// new server step) with the distribution the Unifier verified, and presses
// "Add use cases". Returns what the page sent and what the product accepted.
async function submitCloudUseCaseHandoff(
  page: Page,
  target: { stackId: string; serverId: string; useCase: string },
): Promise<SubmittedExtendRun> {
  let verifiedPlan = false;
  const observe = async (response: import("@playwright/test").Response) => {
    if (
      response.request().method() !== "POST" ||
      !/\/(?:api\/v1|v1\/homelab)\/unifier\/layout\/recommendations$/.test(
        new URL(response.url()).pathname,
      ) ||
      !response.ok()
    )
      return;
    const request = response.request().postDataJSON() ?? {};
    const body = await response.json().catch(() => ({}));
    const plan = body.data ?? body;
    if (
      request.stack_id === target.stackId &&
      JSON.stringify(request.goals) === JSON.stringify([target.useCase]) &&
      plan.verification?.status === "verified"
    )
      verifiedPlan = true;
  };
  page.on("response", observe);
  try {
    const query = new URLSearchParams({
      "use-case": target.useCase,
    });
    await page.goto(`/stacks/new?${query}`, { waitUntil: "domcontentloaded" });
    await expect(page.getByTestId("easy-step-1")).toBeVisible({
      timeout: 180_000,
    });
    await expect(
      page
        .getByTestId("creation-goals")
        .locator('[aria-pressed="true"]')
        .first(),
    ).toBeVisible();
    await leaveGoalsStep(page);
    const server = page.locator(
      `[data-testid="homelab-server"][data-server-id="${target.serverId}"]`,
    );
    await expect(server).toHaveAttribute("data-state", "ready", {
      timeout: 180_000,
    });
    await expect(server).toHaveAttribute("data-has-stackkit", "true");
    if (!(await server.locator("input").isChecked())) await server.click();
    await expect(server.locator("input")).toBeChecked();
    await expect(page).toHaveURL(
      new RegExp(`[?&]target=server(?:%3A|:)${target.serverId}(?:[&#]|$)`),
    );
    await expect(page.getByTestId("server-provisioning-step")).toHaveCount(0);
    for (const id of [3, 4, 5])
      await expect(page.getByTestId(`wizard-step-${id}`)).toHaveAttribute(
        "data-state",
        "inactive",
      );
    await expect
      .poll(() => verifiedPlan, {
        message: `no verified ${target.useCase} distribution for ${target.stackId}`,
        timeout: 180_000,
      })
      .toBe(true);
    await attachScreenshot(page, `cloud-handoff-${target.useCase}.png`);
    // With Access, Users and Login inactive, the Server step is the last one.
    const create = page.getByTestId("wizard-create");
    await expect(create).toBeEnabled({ timeout: 180_000 });
    const submitted = page.waitForResponse(
      (response) =>
        response.request().method() === "POST" &&
        /\/(?:api\/v1|v1\/homelab)\/wizard\/runs$/.test(
          new URL(response.url()).pathname,
        ),
      { timeout: CREATE_STACK_REQUEST_TIMEOUT_MS },
    );
    await create.click();
    const response = await submitted;
    const text = await response.text();
    expect(response.status(), redactText(text)).toBe(202);
    const key = response.request().headers()["x-idempotency-key"] ?? "";
    expect(key, "the handoff run carries its idempotency key").not.toBe("");
    const body = response.request().postDataJSON();
    await expect(page.getByTestId("add-use-cases-result")).toBeVisible({
      timeout: 60_000,
    });
    await attachScreenshot(page, `cloud-handoff-${target.useCase}-added.png`);
    return {
      body,
      key,
      run: (JSON.parse(text).data ?? {}) as SubmittedExtendRun["run"],
    };
  } finally {
    page.off("response", observe);
  }
}

async function readUseCaseConfiguration(
  token: string,
  stackId: string,
): Promise<UseCaseConfigurationView> {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(
      API_BASE,
      `/api/v1/stacks/${encodeURIComponent(stackId)}/use-cases/configuration`,
    ),
    { headers: { Accept: "application/json" } },
  );
  const text = await response.text();
  expect(response.ok, `configuration HTTP ${response.status}: ${redactText(text)}`).toBe(true);
  const parsed = JSON.parse(text);
  return parsed.data ?? parsed;
}

// The change the owner makes to an installed workload of the use case: only
// what the pinned native catalog describes for it. A public toggle is
// flipped, a choice takes another of its options, else a storage or compute
// profile moves to another executable option.
async function typedConfigurationChange(
  token: string,
  stackId: string,
  useCase: string,
): Promise<{
  workloadRef: string;
  changes: Omit<ConfigureInstalledWorkloadRequest, "expected_spec_hash">;
}> {
  const view = await readUseCaseConfiguration(token, stackId);
  const member = view.use_cases
    .find((entry) => entry.id === useCase)
    ?.workloads.find((entry) => entry.eligible);
  expect(
    member,
    `the installed ${useCase} has no workload the pinned catalog lets the owner configure`,
  ).toBeTruthy();
  const workloadRef = member!.workload_ref;
  for (const setting of member!.settings) {
    if (setting.type === "boolean" && !setting.options?.length)
      return {
        workloadRef,
        changes: { settings: { [setting.key]: setting.current !== true } },
      };
    const other = setting.options?.find(
      (option) => !Object.is(option, setting.current),
    );
    if (other !== undefined)
      return { workloadRef, changes: { settings: { [setting.key]: other } } };
  }
  for (const profile of ["storage", "compute"] as const) {
    const { current, options } = member!.profiles[profile];
    const other = options.find((option) => option !== current);
    if (other) return { workloadRef, changes: { [`${profile}_profile`]: other } };
  }
  throw new Error(
    `the pinned catalog describes no typed setting or profile of ${workloadRef} to change`,
  );
}

// The owner's own files in a removed application's data: before the first
// removal of a workload, one file goes into a directory its container binds
// from the native data root; it must read back byte for byte after the
// removal (data disposition retain). Containers are matched by the workload
// ref or a service name hint.
function ownerServerSSH(server: OwnerServer) {
  return (command: string) =>
    runSSH(server.ip, server.keyPair.privateKeyPath, command, 60_000, server.ssh);
}

// The directories under the native data root that the containers of one
// workload bind, sorted by path; a container belongs to the workload when its
// name or compose labels carry the workload ref or a service name hint.
async function workloadDataBinds(
  ssh: ReturnType<typeof ownerServerSSH>,
  root: string,
  names: string[],
) {
  const { stdout } = await ssh(
    "docker ps -aq | xargs -r docker inspect --format '{{json .Name}}\t{{json .Config.Labels}}\t{{json .Mounts}}'",
  );
  const candidates: Array<{ container: string; dir: string }> = [];
  const observed: string[] = [];
  for (const line of stdout.split("\n").filter(Boolean)) {
    const [name, labels, mounts] = line.split("\t").map((field) => JSON.parse(field));
    const identity = [
      String(name),
      String(labels?.["com.docker.compose.project"] ?? ""),
      String(labels?.["com.docker.compose.service"] ?? ""),
    ]
      .join(" ")
      .toLowerCase();
    for (const mount of (mounts ?? []) as Array<{ Type: string; Source: string }>) {
      observed.push(`${String(name)} ${mount.Type} ${mount.Source}`);
      if (
        mount.Type === "bind" &&
        mount.Source.startsWith(`${root}/`) &&
        /^\/[A-Za-z0-9_./-]+$/.test(mount.Source) &&
        names.some((hint) => identity.includes(hint))
      )
        candidates.push({ container: String(name), dir: mount.Source });
    }
  }
  candidates.sort((a, b) => a.dir.localeCompare(b.dir));
  return { candidates, observed };
}

function retainedDataSentinels(
  server: OwnerServer,
  runId: string,
  hints: Record<string, string[]>,
) {
  const placed = new Map<string, { path: string; sha256: string; container: string }>();
  const ssh = ownerServerSSH(server);
  async function place(workloadRef: string, root: string) {
    const names = [workloadRef, ...(hints[workloadRef] ?? [])].map((name) =>
      name.toLowerCase(),
    );
    const { candidates, observed } = await workloadDataBinds(ssh, root, names);
    let target: (typeof candidates)[number] | undefined;
    for (const candidate of candidates) {
      const kind = (await ssh(`test -d ${shellQuote(candidate.dir)} && echo dir || echo other`)).stdout.trim();
      if (kind === "dir") {
        target = candidate;
        break;
      }
    }
    if (!target)
      throw new Error(
        `no data directory under ${root} is bound by a container of ${workloadRef}; observed mounts: ${observed.join("; ").slice(0, 2_000)}`,
      );
    const content = `kombify retained-data sentinel ${workloadRef} ${runId} ${randomUUID()}\n`;
    // One file per workload, so members that share a directory keep their own.
    const sentinelPath = `${target.dir.replace(/\/+$/, "")}/.kombify-e2e-retained-${runId}-${workloadRef.replace(/[^A-Za-z0-9_-]/g, "_")}`;
    await ssh(`printf '%s' ${shellQuote(content)} > ${shellQuote(sentinelPath)}`);
    const sentinel = {
      path: sentinelPath,
      sha256: createHash("sha256").update(content).digest("hex"),
      container: target.container,
    };
    placed.set(workloadRef, sentinel);
    return sentinel;
  }
  return {
    hint(workloadRef: string, names: string[]) {
      hints[workloadRef] = [...(hints[workloadRef] ?? []), ...names];
    },
    async verify(workloadRefs: readonly string[], dataRoot: string) {
      expect(dataRoot).toMatch(/^\/[A-Za-z0-9_./-]+$/);
      const root = dataRoot.replace(/\/+$/, "");
      for (const workloadRef of workloadRefs) {
        const sentinel = placed.get(workloadRef) ?? (await place(workloadRef, root));
        expect(sentinel.path.startsWith(`${root}/`)).toBe(true);
        const { stdout } = await ssh(`sha256sum -- ${shellQuote(sentinel.path)}`);
        expect(
          stdout.trim().split(/\s+/)[0],
          `retained data for ${workloadRef}`,
        ).toBe(sentinel.sha256);
      }
    },
    evidence() {
      return [...placed.entries()].map(([workload_ref, sentinel]) => ({
        workload_ref,
        container: sentinel.container,
        path: sentinel.path,
        sha256: sentinel.sha256,
        retained: true,
      }));
    },
  };
}

// The owner's own file in a moved application's data (kombify-StackKits-t8jh):
// before the move one file goes into a directory a source container of the
// application binds from the native data root. After the move it must read
// back byte for byte in the data the same application binds on the
// destination (the transfer) and still in the source's retained data.
async function placeMovedDataSentinel(
  server: OwnerServer,
  root: string,
  names: string[],
  runId: string,
) {
  const ssh = ownerServerSSH(server);
  const { candidates, observed } = await workloadDataBinds(ssh, root, names);
  for (const candidate of candidates) {
    const kind = (await ssh(`test -d ${shellQuote(candidate.dir)} && echo dir || echo other`)).stdout.trim();
    if (kind !== "dir") continue;
    const file = `.kombify-e2e-moved-${runId}`;
    const content = `kombify moved-data sentinel ${names.join(",")} ${runId} ${randomUUID()}\n`;
    const sentinelPath = `${candidate.dir.replace(/\/+$/, "")}/${file}`;
    await ssh(`printf '%s' ${shellQuote(content)} > ${shellQuote(sentinelPath)}`);
    return {
      file,
      path: sentinelPath,
      container: candidate.container.replace(/^\//, ""),
      sha256: createHash("sha256").update(content).digest("hex"),
    };
  }
  throw new Error(
    `no data directory under ${root} is bound by a container of ${names.join(", ")}; observed mounts: ${observed.join("; ").slice(0, 2_000)}`,
  );
}

// Finds the sentinel by its file name in the directories the application's
// containers bind on this server; the destination binds its own paths.
async function readMovedDataSentinel(
  server: OwnerServer,
  root: string,
  names: string[],
  file: string,
) {
  const ssh = ownerServerSSH(server);
  const { candidates, observed } = await workloadDataBinds(ssh, root, names);
  for (const candidate of candidates) {
    const sentinelPath = `${candidate.dir.replace(/\/+$/, "")}/${file}`;
    const { stdout } = await ssh(
      `test -f ${shellQuote(sentinelPath)} && sha256sum -- ${shellQuote(sentinelPath)} || true`,
    );
    const sha256 = stdout.trim().split(/\s+/)[0] ?? "";
    if (sha256)
      return { container: candidate.container.replace(/^\//, ""), path: sentinelPath, sha256 };
  }
  throw new Error(
    `${file} is in no data directory a container of ${names.join(", ")} binds under ${root}; observed mounts: ${observed.join("; ").slice(0, 2_000)}`,
  );
}

async function ownerServerContainerState(server: OwnerServer, container: string) {
  const { stdout } = await ownerServerSSH(server)(
    `docker inspect --format '{{.State.Running}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' ${shellQuote(container)} 2>/dev/null || echo absent`,
  );
  const [running = "absent", health = "none"] = stdout.trim().split(/\s+/);
  return { present: running !== "absent", running: running === "true", health };
}

async function stackDataRoot(token: string, stackId: string) {
  const exported = await retryTransient("stack export", () =>
    fetchRuntimeApi<LifecycleRecord>(
      token,
      `/api/v1/stacks/${encodeURIComponent(stackId)}/export`,
    ),
  );
  const spec = lifecycleRecord(exported.stack_spec ?? exported.kombination);
  const root = String(lifecycleRecord(spec.storage).dataRoot ?? "");
  expect(root, `the StackSpec of ${stackId} names its native data root`).toMatch(
    /^\/[A-Za-z0-9_./-]+$/,
  );
  return root.replace(/\/+$/, "");
}

async function stackServerAgentId(token: string, stackId: string, serverId: string) {
  const operations = await readStackOperations(token, stackId);
  const server = (operations.servers ?? []).find(
    (row: LifecycleRecord) =>
      String(row.server_id ?? row.id) === serverId || String(row.id) === serverId,
  );
  const agentId = String(server?.agent_id ?? "").trim();
  expect(agentId, `the server ${serverId} of ${stackId} names its agent`).not.toBe("");
  return agentId;
}

async function startStackRollout(token: string, stackId: string) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(
      API_BASE,
      `/api/v1/stacks/${encodeURIComponent(stackId)}/deploy`,
    ),
    { method: "POST", headers: { "Idempotency-Key": randomUUID() } },
  );
  const text = await response.text();
  expect(response.status, redactText(text)).toBe(202);
  const data = lifecycleRecord(lifecycleRecord(text).data);
  const jobId = String(data.job_id ?? "");
  expect(jobId, "the rollout is accepted as a job").not.toBe("");
  return { job_id: jobId };
}

async function waitForDeployedStack(
  token: string,
  stackId: string,
  timeoutMs = 300_000,
) {
  const deadline = Date.now() + timeoutMs;
  let last: LifecycleOperations | undefined;
  while (Date.now() < deadline) {
    last = await readStackOperations(token, stackId);
    const servers = last.servers ?? [];
    const server =
      servers.find((item) => String(item.assignment) === "stack") ?? servers[0];
    const runningServices = numericRuntimeKpi(last.kpis, "running_services");
    if (
      server &&
      server.status === "connected" &&
      runningServices > 0 &&
      (last.services ?? []).length > 0
    ) {
      const stack = lifecycleRecord(
        await retryTransient("stack read", () =>
          fetchRuntimeApi<LifecycleRecord>(
            token,
            `/api/v1/stacks/${encodeURIComponent(stackId)}`,
          ),
        ),
      );
      return {
        server,
        runningServices,
        serviceCount: (last.services ?? []).length,
        stackStatus: String(stack.status ?? ""),
      };
    }
    await delay(5_000);
  }
  throw new Error(
    `Stack ${stackId} never read back as deployed; servers=${JSON.stringify(
      (last?.servers ?? []).map((item) => ({
        status: item.status,
        assignment: item.assignment,
      })),
    )} kpis=${JSON.stringify(last?.kpis)}`,
  );
}

async function readServerAggregate(token: string, serverId: string) {
  return retryTransient("server aggregate", () =>
    fetchRuntimeApi<LifecycleRecord>(
      token,
      `/api/v1/servers/${encodeURIComponent(serverId)}`,
    ),
  );
}

// A freshly paired Guard reads Connected from its first heartbeat, but it
// offers maintenance only once runtime convergence has installed its pinned
// StackKits runtime: the executor derives the capability from that pin, and
// until then the action is refused with agent_capability_missing. The server
// aggregate advertises the action exactly when it would be admitted, so the
// check waits for that, bounded, as the server page enables its button only
// then.
async function waitForMaintenanceAction(token: string, serverId: string, action: string) {
  const deadline = Date.now() + 10 * 60_000;
  let allowed: string[] = [];
  while (Date.now() < deadline) {
    const server = await readServerAggregate(token, serverId);
    allowed = Array.isArray(server.allowed_actions) ? server.allowed_actions.map(String) : [];
    if (allowed.includes(action)) return;
    await delay(10_000);
  }
  throw new Error(
    `The Guard did not offer ${action} within 10 min of pairing (its StackKits runtime never converged); allowed_actions=${JSON.stringify(allowed)}`,
  );
}

// The owner's read-only OS update check (os_update_plan): the Guard runs the
// typed host update plan and its accepted result is a command round trip,
// whatever the plan says. A moved inventory revision is retried with a fresh
// read, as the server page does.
async function runOwnerUpdateCheck(token: string, gateway: RuntimeGatewaySession, serverId: string) {
  const actions = `/api/v1/servers/${encodeURIComponent(serverId)}/actions`;
  await waitForMaintenanceAction(token, serverId, "os_update_plan");
  let jobId = "";
  for (let attempt = 1; !jobId; attempt++) {
    const server = await readServerAggregate(token, serverId);
    const response = await authorizedFetch(gateway.token, runtimeApiUrl(gateway.apiBase, actions), {
      method: "POST",
      headers: { "Content-Type": "application/json", "Idempotency-Key": `guard-disconnect-${randomUUID()}` },
      body: JSON.stringify({
        action: "os_update_plan",
        expected_inventory_revision: Number(server.inventory_revision),
        owner_approved: false,
      }),
    });
    const text = await response.text();
    if (response.status === 409 && text.includes("inventory_revision_stale") && attempt < 3) continue;
    expect(response.status, `the owner's update check is accepted: ${redactText(text)}`).toBe(202);
    jobId = String(lifecycleRecord(lifecycleRecord(text).data).job_id ?? "");
    expect(jobId, "the update check is accepted as a job").not.toBe("");
  }
  // A plan's command budget is about 6 min; the bound leaves room for the queue
  // (servermaintenance.QueueTimeout) inside the journey's own timeout.
  const deadline = Date.now() + 15 * 60_000;
  let job: LifecycleRecord = {};
  while (Date.now() < deadline) {
    // The job read needs the same Edge-signed maintenance entitlement as the
    // POST, so it goes through the Gateway too; a direct read answers 403.
    job = await retryTransient("update check", () =>
      fetchRuntimeApi<LifecycleRecord>(gateway.token, `${actions}/${encodeURIComponent(jobId)}`, gateway.apiBase),
    );
    if (["completed", "failed", "cancelled"].includes(String(job.state))) {
      return { jobId, state: String(job.state), failure: String(job.failure?.code ?? "") };
    }
    await delay(5_000);
  }
  throw new Error(`The update check ${jobId} did not finish within 15 min; last=${String(job.state)}`);
}

async function waitForConnectedOwnerServer(
  token: string,
  stackId: string,
  timeoutMs = 600_000,
) {
  const deadline = Date.now() + timeoutMs;
  let last: unknown;
  while (Date.now() < deadline) {
    const data = await retryTransient("server list", () =>
      fetchRuntimeApi<LifecycleRecord[] | { servers?: LifecycleRecord[] }>(
        token,
        "/api/v1/servers",
      ),
    );
    const servers = Array.isArray(data) ? data : (data.servers ?? []);
    const connected = servers.filter(
      (server) =>
        server.kit_deployment_id === stackId &&
        server.connection?.state === "connected",
    );
    last = servers
      .filter((server) => server.kit_deployment_id === stackId)
      .map((server) => ({
        id: server.id,
        connection: server.connection?.state,
      }));
    const [first] = connected;
    if (first) return first;
    await delay(10_000);
  }
  throw new Error(
    `Timed out waiting for a connected server on ${stackId}; last=${JSON.stringify(last)}`,
  );
}

// The backend decides which kit operations a node admits; a node admits the
// Day-2 operations only once it converged on the pinned StackKits release.
async function waitForServerStackActions(
  token: string,
  serverId: string,
  required: string[],
  timeoutMs = 900_000,
) {
  const deadline = Date.now() + timeoutMs;
  let actions: string[] = [];
  while (Date.now() < deadline) {
    const server = await readServerAggregate(token, serverId);
    actions = ((server.stack_actions ?? []) as string[]).map(String);
    if (required.every((action) => actions.includes(action))) return actions;
    await delay(10_000);
  }
  throw new Error(
    `Server ${serverId} never admitted ${required.join(", ")}; admitted: [${actions.join(", ")}]`,
  );
}

// The product gives `stackkit upgrade` 30 minutes on the node plus a
// 30-second result grace (pkg/jobs/stackkit_lifecycle.go); a 20-minute watch
// gave up on an upgrade the product still ran.
const STACKKIT_UPGRADE_OBSERVATION_MS = (1_800 + 30 + 30) * 1_000;

// Requests one StackKit lifecycle operation and returns its terminal job,
// whatever its outcome.
async function submitStackKitLifecycleOperation(
  token: RuntimeBearer,
  stackId: string,
  agentId: string,
  operation: string,
  extra: Record<string, unknown> = {},
  timeoutMs = operation === "upgrade" ? STACKKIT_UPGRADE_OBSERVATION_MS : 1_200_000,
  apiBase = API_BASE,
) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(
      apiBase,
      `/api/v1/stacks/${encodeURIComponent(stackId)}/stackkit/operations`,
    ),
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ operation, agent_id: agentId, ...extra }),
    },
  );
  const text = await response.text();
  expect(response.status, `${operation}: ${redactText(text)}`).toBe(202);
  const accepted = lifecycleRecord(lifecycleRecord(text).data);
  expect(accepted.operation).toBe(operation);
  expect(accepted.kit_deployment_id).toBe(stackId);
  const jobId = String(accepted.job_id ?? "");
  expect(jobId, `${operation} is accepted as a job`).not.toBe("");
  const job = await waitForJobTerminal(token, jobId, timeoutMs, apiBase);
  const result = lifecycleRecord(job.result);
  await attachJson(
    `stack-lifecycle-${operation}.json`,
    redactObject({ job_id: jobId, state: job.state, result }),
  );
  return { job: job as LifecycleRecord, result };
}

async function runStackKitLifecycleOperation(
  token: RuntimeBearer,
  stackId: string,
  agentId: string,
  operation: string,
  extra: Record<string, unknown> = {},
  timeoutMs = operation === "upgrade" ? STACKKIT_UPGRADE_OBSERVATION_MS : 1_200_000,
  apiBase = API_BASE,
) {
  const { job, result } = await submitStackKitLifecycleOperation(
    token,
    stackId,
    agentId,
    operation,
    extra,
    timeoutMs,
    apiBase,
  );
  expect(job.state, runtimeJobFailureSummary(job)).toBe("completed");
  expect(result.schema_version).toBe("homelab.stackkit-lifecycle-result/v1");
  expect(result.kit_deployment_id).toBe(stackId);
  expect(result.agent_id).toBe(agentId);
  expect(result.operation).toBe(operation);
  expect(result.success, runtimeJobFailureSummary(job)).toBe(true);
  return { job: job as LifecycleRecord, result };
}

function recoveryPointsOf(result: LifecycleRecord) {
  const history = lifecycleRecord(
    lifecycleRecord(lifecycleRecord(result.command_result).data).history,
  );
  return (
    Array.isArray(history.recoveryPoints) ? history.recoveryPoints : []
  ).map((point: LifecycleRecord) => ({
    evidence_id: String(point.evidenceId ?? ""),
    recorded_at: String(point.recordedAt ?? ""),
    current_plan: point.currentPlan === true,
    state: String(point.state ?? ""),
  }));
}

function releaseOf(result: LifecycleRecord) {
  const release = lifecycleRecord(result.release);
  return {
    version: String(release.version ?? ""),
    archive_sha256: String(release.archive_sha256 ?? ""),
  };
}

async function waitForStackAbsent(
  token: string,
  stackId: string,
  timeoutMs = 180_000,
) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const stacks = await retryTransient("stack list", () =>
      getStackList(token),
    );
    if (!stacks.some((stack) => stack.id === stackId)) return;
    await delay(5_000);
  }
  throw new Error(`Destroyed stack ${stackId} is still listed for its owner`);
}

// Removing the server's agent registration keeps the persona's inventory clean
// for the next run; the machine itself is deleted by its supplier.
async function detachOwnerServer(token: string, serverId: string) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(
      API_BASE,
      `/api/v1/servers/${encodeURIComponent(serverId)}/detach`,
    ),
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ confirm_server_id: serverId }),
      signal: AbortSignal.timeout(30_000),
    },
  );
  const text = await response.text();
  if (!response.ok) {
    throw new Error(`Detach HTTP ${response.status}: ${redactText(text)}`);
  }
}

// The product's answer to a destroy request, as the API sends it. The owner's
// confirmation that servers are gone goes in the optional body.
async function requestStackDestroy(
  token: string,
  stackId: string,
  confirmServerIds?: string[],
) {
  const response = await authorizedFetch(
    token,
    runtimeApiUrl(
      API_BASE,
      `/api/v1/stacks/${encodeURIComponent(stackId)}/destroy`,
    ),
    {
      method: "POST",
      ...(confirmServerIds
        ? {
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              offline_removal: { confirm_server_ids: confirmServerIds },
            }),
          }
        : {}),
      signal: AbortSignal.timeout(30_000),
    },
  );
  const raw = await response.text();
  return {
    status: response.status,
    json: lifecycleRecord(raw),
    text: redactText(raw),
  };
}

// The control-plane process's uptime: it only grows while the process runs, so a
// restart during a step shows as a smaller uptime than the step took.
async function controlPlaneUptimeSeconds() {
  return retryTransient("control-plane info", async () => {
    const response = await fetch(runtimeApiUrl(API_BASE, "/api/v1/info"), {
      signal: AbortSignal.timeout(10_000),
    });
    const uptime = Number(
      lifecycleRecord(await response.json()).data?.uptime_secs,
    );
    if (!Number.isFinite(uptime)) {
      throw new Error(`Info answered without uptime (HTTP ${response.status})`);
    }
    return uptime;
  });
}

// A server whose supplier deleted it stops heartbeating; the product shows it
// offline once the heartbeat is older than its stale window.
async function waitForServerOffline(
  token: string,
  serverId: string,
  timeoutMs = 20 * 60_000,
) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const aggregate = await readServerAggregate(token, serverId);
    if (aggregate.connection?.state === "offline") return aggregate;
    if (Date.now() > deadline) {
      throw new Error(
        `Server ${serverId} still reads ${String(aggregate.connection?.state)} after its supplier deleted it`,
      );
    }
    await delay(15_000);
  }
}

// The server's custody ended: its aggregate is the decommissioned tombstone
// and the owner's inventory no longer lists it.
async function waitForServerRetired(
  token: string,
  serverId: string,
  timeoutMs = 120_000,
) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const aggregate = await readServerAggregate(token, serverId).catch(
      (error) => {
        if (/HTTP 404/.test(String(error))) return undefined;
        throw error;
      },
    );
    const listed = (
      await retryTransient("server list", () =>
        fetchRuntimeApi<LifecycleRecord[]>(token, "/api/v1/servers"),
      )
    ).some((server) => server.id === serverId);
    if (
      !listed &&
      (aggregate === undefined ||
        aggregate.lifecycle?.state === "decommissioned")
    ) {
      return aggregate?.lifecycle ?? { state: "absent" };
    }
    if (Date.now() > deadline) {
      throw new Error(
        `Server ${serverId} was not retired: listed=${listed}, lifecycle=${String(aggregate?.lifecycle?.state)}`,
      );
    }
    await delay(5_000);
  }
}

// Best-effort removal for a run that stopped half way: the plain destroy, and
// when the product asks which servers are gone, the owner's confirmation of
// exactly those.
async function removeLifecycleStackWithOwnerWord(
  token: string,
  stackId: string,
) {
  const first = await requestStackDestroy(token, stackId);
  if (first.status === 404 || first.status === 202) return;
  const details = lifecycleRecord(lifecycleRecord(first.json.error).details);
  if (
    first.status === 409 &&
    details.reason_code === "server_absence_confirmation_required"
  ) {
    const ids = ((details.servers ?? []) as LifecycleRecord[]).map((server) =>
      String(server.id),
    );
    const second = await requestStackDestroy(token, stackId, ids);
    if (second.status === 202) return;
    throw new Error(
      `Removal with confirmation: HTTP ${second.status}: ${second.text}`,
    );
  }
  throw new Error(`Removal: HTTP ${first.status}: ${first.text}`);
}

test.afterAll(async () => {
  await mkdirForArtifactSentinel();
});

async function mkdirForArtifactSentinel() {
  const sentinelPath = path.resolve(ARTIFACTS_DIR, "runtime-e2e-scenarios.txt");
  await mkdir(path.dirname(sentinelPath), { recursive: true }).catch(
    () => undefined,
  );
  await writeFile(
    sentinelPath,
    `Runtime E2E completed at ${new Date().toISOString()}\n`,
  ).catch(() => undefined);
}
