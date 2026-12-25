/**
 * Wizard-run facade client (POST /api/v1/wizard/runs, ADR-0036 phase 3/4).
 *
 * One endpoint executes a wizard run end to end: found a new kit deployment
 * or join an existing one under the homelab umbrella. Requests are gated by
 * the independent runtime admission checks server-side
 * and fail closed without the Postgres control plane (503).
 */
import { fetchApi, ApiRequestError } from "./client";
import {
  addressConfirmationOf,
  addressRefusalOf,
  confirmHomelabAddress,
  type AddressEnrollment,
} from "./homelabAddress";
import type { LayoutRecommendationAcceptance } from "./layout";

import { tr } from "#lib/i18n.svelte.js";
/** Wire schema literal the backend's closed intent contract requires. */
export const WIZARD_INTENT_SCHEMA = "homelab.wizard-intent/v1";

export interface WizardIntent {
  schema: typeof WIZARD_INTENT_SCHEMA;
  run_kind: "first-run" | "expansion";
  name: string;
  domain_base?: string;
  goals?: string[];
  /** Saved wishes; these never install workloads or order a server. */
  profile_expansions?: { profile: "infinity" | "self-employed" | "family" | "documents-media"; deferred_goals: string[] }[];
  server: {
    /** Existing enrolled canonical server; the backend revalidates ownership and readiness. */
    existing_server_id?: string;
    /** Enrolled Cloud VPS edge server (`cloud-edge`) bound alongside existing_server_id (`home-main`) when founding `modern-homelab`. */
    cloud_server_id?: string;
    roles?: string[];
    purpose?: string;
    transport?:
      "install-command" | "connect-remote" | "kombify-cloud" | "hypervisor";
  };
  kit_assignment: {
    /** "extend" adds use cases to an existing deployment without a new server. */
    mode: "found" | "join" | "extend";
    kit_slug?: string;
    kit_deployment_id?: string;
  };
  platform_services?: Record<string, string>;
  /** Decisions per selected use case (slug -> setting id -> value). */
  use_case_settings?: Record<string, Record<string, string | boolean>>;
  /** Capability selections per use case: an option id or "off". */
  use_case_capabilities?: Record<string, Record<string, string>>;
  /** Desired setup answers, including pending/off; never executable authority. */
  use_case_setup_answers?: Record<string, Record<string, string[]>>;
  /**
   * First steps to offer once the use case is ready (catalog firstSteps ids).
   * An empty list chooses none; an absent use case takes the catalog default.
   */
  use_case_first_steps?: Record<string, string[]>;
  /** Desired decisions; the backend saves and blocks until node enforcement is supported. */
  use_case_access?: Record<
    string,
    | { mode: "inherit"; audience?: never; person_refs?: never }
    | ({ mode: "local" | "remote-private" } & (
        | { audience: "owner" | "household"; person_refs?: [] }
        | { audience: "selected"; person_refs: [string, ...string[]] }
      ))
  >;
  access?: {
    mode: "local" | "remote-private";
    publications?: { service_id: string; exposure: "public" }[];
  };
  household?: {
    profile: "solo" | "shared";
    planned_people?: { client_ref: string; name?: string; email?: string }[];
  };
  /**
   * Where the owner manages the homelab day to day. Only kombify-native needs
   * kombify Cloud; omitted keeps the recorded choice (older clients).
   */
  dashboard_surface?: "tool-native" | "self-hosted-homepage" | "kombify-native";
  /**
   * Setup depth per selected use case. A use case without an entry inherits
   * the stack's level; a bare install clamps every override to clean.
   */
  workload_bootstrap_levels?: Record<string, "clean" | "identity" | "tailored">;
  /**
   * The recommended distribution the owner was shown. The run revalidates it
   * against a fresh snapshot before it applies anything; sent only for a
   * recorded, verified recommendation.
   */
  layout_recommendation?: LayoutRecommendationAcceptance;
  /**
   * Workloads whose data the person consents to keep on the Cloud site the
   * accepted recommendation places them on; only beside layout_recommendation.
   */
  cloud_data_consent?: string[];
}

export interface WizardRunManagedParams {
  provider_id: string;
  runtime_offering_id?: string;
  provider_region?: string;
  ionos_datacenter?: string;
}

export interface WizardRunRemoteParams {
  host?: string;
  port?: number;
  user?: string;
  auth_method?: string;
  ssh_key_label?: string;
  /** Hosted: the Wallet item with the SSH credential; replaces label and password. */
  ssh_wallet_item_id?: string;
  use_sudo?: boolean;
  /** Enrollment-only SSH password; never persisted server-side beyond the run. */
  password?: string;
}

export interface WizardRunRequest {
  intent: WizardIntent;
  /**
   * Owner-bootstrap options, copied verbatim into the create core — keys must
   * be the backend option spellings (owner_bootstrap_mode, owner_source,
   * owner_email, owner_username, owner_display_name,
   * recovery_passphrase_hash). First-run only; expansions omit it.
   */
  owner?: Record<string, unknown>;
  /** Who confirmed the home's own kombify.me address; the server must name the same. */
  home_address_email?: string;
  managed?: WizardRunManagedParams;
  remote?: WizardRunRemoteParams;
  substrate?: WizardRunSubstrateParams;
  services?: string[];
}

import type { SubstrateAccelerator } from "./substrates";

export interface WizardRunSubstrateParams {
  appliance?: {
    profile_id: "haos";
    storage: string;
    bridge: string;
    cpu: number;
    memory_mib: number;
    disk_gib: number;
  };
  server_id: string;
  profile_id: "ubuntu-26.04" | "ubuntu-24.04";
  storage: string;
  bridge: string;
  cpu: number;
  memory_mib: number;
  disk_gib: number;
  /** The node's own proposal, from its Guard inventory; never typed in. */
  accelerator?: SubstrateAccelerator;
}

export interface WizardRunResponse {
  appliance?: WizardApplianceReceipt;
  run_id: string;
  run_kind: "first-run" | "expansion";
  requested_run_kind?: string;
  coerced?: boolean;
  homelab_id: string;
  kit_assignment_mode: "found" | "join" | "extend";
  kit_slug?: string;
  kit_deployment_id: string;
  server_id?: string;
  cloud_server_id?: string;
  node_id: string;
  name?: string;
  job_id?: string;
  /** Every per-node lifecycle job; completion requires all of them. */
  job_ids?: string[];
  pairing_job_id?: string;
  planned_server_id?: string;
  existing_server_ids?: string[];
  /**
   * "accepted": an extend run saved the desired setup (and recorded the
   * layout recommendation) without starting a rollout.
   */
  state: "provisioning" | "awaiting_pairing" | "accepted";
  auto_deploy?: boolean;
  operations_url?: string;
  idempotent_replay?: boolean;
  unmapped_goals?: string[];
  unmapped_purpose?: string;
  release_version?: string;
  /** The layout recommendation an extend or join run accepted. */
  layout_recommendation_id?: string;
  bootstrap_token?: string;
  bootstrap_token_expires_at?: string;
  owner_spec_endpoint?: string;
  owner_spec_scopes?: string[];
}

export interface WizardApplianceReceipt {
  lease_id: string;
  server_id: string;
  operation_id: string;
}

type WizardRunResponseWire = Omit<WizardRunResponse, "kit_deployment_id"> & {
  stack_id: string;
  kit_deployment_id?: string;
};

export interface ActiveWizardRunJob {
  id: string;
  state: string;
  progress?: number;
  step?: string;
  message?: string;
  type?: string;
  updated_at?: string;
}

export interface ActiveWizardRun {
  run_id: string;
  status: "completed" | "failed";
  run_kind: string;
  requested_run_kind?: string;
  homelab_id?: string;
  kit_deployment_id?: string;
  node_id?: string;
  /** The one server this run's rollout belongs to; its notice renders there. */
  target_server_id?: string;
  job_id?: string;
  pairing_job_id?: string;
  error_reason?: string;
  created_at?: string;
  updated_at?: string;
  result?: Record<string, unknown>;
  job?: ActiveWizardRunJob | null;
}

type ActiveWizardRunWire = Omit<ActiveWizardRun, "kit_deployment_id"> & {
  stack_id?: string;
  kit_deployment_id?: string;
};

function wizardRunResponseFromWire({
  stack_id,
  kit_deployment_id,
  ...run
}: WizardRunResponseWire): WizardRunResponse {
  return { ...run, kit_deployment_id: kit_deployment_id || stack_id };
}

function activeWizardRunFromWire({
  stack_id,
  kit_deployment_id,
  ...run
}: ActiveWizardRunWire): ActiveWizardRun {
  return { ...run, kit_deployment_id: kit_deployment_id || stack_id };
}

async function apiRequest<T>(
  method: string,
  path: string,
  body?: BodyInit,
  headers?: HeadersInit,
  timeoutMs?: number,
): Promise<T> {
  const res = await fetchApi<T>(
    path,
    body === undefined
      ? { method, headers, timeoutMs }
      : { method, body, headers, timeoutMs },
  );
  return res.data;
}

/** Confirmations one submit goes through; each earlier failed try uses one. */
const MAX_ADDRESS_ROUNDS = 5;

/**
 * Execute a wizard run. Pass a stable idempotency key per semantic attempt:
 * the backend replays completed runs and resumes failed ones on the same key
 * (a different payload on a used key is a 409).
 */
export async function createWizardRun(
  req: WizardRunRequest,
  idempotencyKey?: string,
): Promise<WizardRunResponse> {
  // The run validates through the pinned CLI: up to two calls with a
  // 2-minute timeout each, and the server extends its 60s write deadline to
  // a bounded 5-minute projection budget. The client abort budget must stay
  // above that server budget so a slow but successful run is not orphaned
  // behind a fake timeout error (the idempotency key still replays it).
  const send = (address_enrollment?: AddressEnrollment) =>
    apiRequest<WizardRunResponseWire>(
      "POST",
      "/api/v1/wizard/runs",
      JSON.stringify({ ...req, address_enrollment }),
      idempotencyKey ? { "X-Idempotency-Key": idempotencyKey } : undefined,
      330_000,
    );
  // A homelab on a server of one's own gets its kombify.me address under the
  // person's account: confirm it with their session and send the run again. An
  // earlier try may have given its enrollment up; the run then names the next.
  let enrollment: AddressEnrollment | undefined;
  for (let round = 0; ; round += 1) {
    try {
      return wizardRunResponseFromWire(await send(enrollment));
    } catch (error) {
      const confirmation = addressConfirmationOf(error);
      if (!confirmation || round === MAX_ADDRESS_ROUNDS)
        throw addressRefusalOf(error);
      enrollment = await confirmHomelabAddress(confirmation);
    }
  }
}

/**
 * The caller's latest wizard run with a live provision-job snapshot, or null
 * when none exists. Ledger reads require the authenticated owner's scope.
 */
export async function getActiveWizardRun(): Promise<ActiveWizardRun | null> {
  try {
    const res = await fetchApi<{ run: ActiveWizardRunWire | null }>(
      "/api/v1/wizard/runs/active",
      { method: "GET" },
    );
    return res.data?.run ? activeWizardRunFromWire(res.data.run) : null;
  } catch (error) {
    if (error instanceof ApiRequestError && error.status === 404) {
      return null;
    }
    throw error;
  }
}

/** Hide one run's dashboard notice for this owner on every device. */
export async function dismissWizardRun(runId: string): Promise<void> {
  await apiRequest<unknown>(
    "POST",
    `/api/v1/wizard/runs/${encodeURIComponent(runId)}/dismiss`,
  );
}

/**
 * Cancel the run's rollout through the stale-job abandon route. The job is
 * failed on purpose and the deployment becomes retryable.
 */
export async function cancelWizardRunRollout(
  run: ActiveWizardRun,
): Promise<void> {
  const jobId = run.job?.id || run.job_id;
  if (!run.kit_deployment_id || !jobId) {
    throw new Error(tr("ui.wizardRuns.thisRunHasNoRollout"));
  }
  await apiRequest<unknown>(
    "POST",
    `/api/v1/stacks/${encodeURIComponent(run.kit_deployment_id)}/jobs/${encodeURIComponent(jobId)}/abandon`,
  );
}

/**
 * Mirrors the server's bound (wizardRunNoticeStaleAfter): a job that wrote
 * nothing for this long has nothing driving it.
 */
const JOB_SILENT_MS = 30 * 60 * 1000;

/** Failed runs stay resumable, but an abandoned one must not nag forever. */
const FAILED_RUN_ATTENTION_MS = 24 * 60 * 60 * 1000;
/** Pairing tokens live at most 30 minutes; after that a resume mints anew. */
const PAIRING_ATTENTION_MS = 35 * 60 * 1000;

function runAgeMs(run: ActiveWizardRun): number {
  const updated = Date.parse(run.updated_at ?? "");
  if (Number.isNaN(updated)) return Number.POSITIVE_INFINITY;
  return Math.max(0, Date.now() - updated);
}

/**
 * True when an active run should surface a resume affordance: its provision
 * job is still moving, a join still awaits pairing (within the pairing
 * token's lifetime), or the run recently failed with a resumable partial
 * state. Terminal completed runs, silent jobs and stale leftovers stay quiet;
 * the server already withholds dismissed and superseded runs.
 */
export function wizardRunNeedsAttention(run: ActiveWizardRun | null): boolean {
  if (!run) return false;
  if (run.status === "failed") {
    return runAgeMs(run) < FAILED_RUN_ATTENTION_MS;
  }
  const jobState = run.job?.state ?? "";
  if (["pending", "running", "waiting", "in_progress"].includes(jobState)) {
    const jobUpdated = Date.parse(run.job?.updated_at ?? "");
    return Number.isNaN(jobUpdated) || Date.now() - jobUpdated < JOB_SILENT_MS;
  }
  const resultState =
    typeof run.result?.state === "string" ? run.result.state : "";
  if (resultState === "awaiting_pairing" && !run.job) {
    return runAgeMs(run) < PAIRING_ATTENTION_MS;
  }
  return false;
}
