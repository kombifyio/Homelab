export type JobObservationPhase = "preparation" | "rollout" | "verification";

export const MANAGED_RUNTIME_PROVIDER_IDS = ["ionos", "centron", "gcp"] as const;
export type ManagedRuntimeProviderID =
  (typeof MANAGED_RUNTIME_PROVIDER_IDS)[number];
export type ManagedRuntimeProviderSelection = ManagedRuntimeProviderID | "any";
export const MANAGED_RUNTIME_PROVIDER_SELECTIONS = [
  "any",
  ...MANAGED_RUNTIME_PROVIDER_IDS,
] as const;

export type ManagedPaidJourneyID = "B4" | "B5" | "B6" | "B7";

export function isManagedRuntimeProviderID(
  value: unknown,
): value is ManagedRuntimeProviderID {
  return (
    typeof value === "string" &&
    (MANAGED_RUNTIME_PROVIDER_IDS as readonly string[]).includes(value)
  );
}

export function isManagedRuntimeProviderSelection(
  value: unknown,
): value is ManagedRuntimeProviderSelection {
  return value === "any" || isManagedRuntimeProviderID(value);
}

export function managedJourneyIdForProvider(
  provider: ManagedRuntimeProviderSelection,
): ManagedPaidJourneyID {
  switch (provider) {
    case "ionos":
      return "B4";
    case "centron":
      return "B5";
    case "gcp":
      return "B6";
    case "any":
      return "B7";
  }
}

export function managedProvisionTimeoutMs(providerId?: string): number {
  const normalized = String(providerId ?? "").trim().toLowerCase();
  return normalized === "ionos" || normalized === "any" ? 900_000 : 540_000;
}

export interface ManagedProviderAvailabilityLike {
  state?: string;
  reason_code?: string;
}

export interface ManagedCreationPauseLike {
  state?: string;
  reason_code?: string;
  provider_availability?: ManagedProviderAvailabilityLike;
}

export interface ManagedOfferingOrderLike {
  id?: string;
  provider_order?: readonly string[];
  provider_packages?: Record<string, unknown>;
}

/**
 * Mirrors ManagedProviderChoice (app/src/lib/creation/managed-provider-choice.svelte.ts):
 * keeps providers the offering carries in provider_order, drops held or unavailable
 * ones, and ranks confirmed available providers ahead of unanswered/unknown ones.
 */
export function rankAvailableManagedProviders(
  offering: ManagedOfferingOrderLike | undefined,
  pauses: Partial<Record<ManagedRuntimeProviderID, ManagedCreationPauseLike | null>>,
): ManagedRuntimeProviderID[] {
  const packages = offering?.provider_packages ?? {};
  const order = Array.isArray(offering?.provider_order)
    ? offering.provider_order
    : [];
  const rank = (value: string) =>
    order.includes(value) ? order.indexOf(value) : order.length;
  const candidates = MANAGED_RUNTIME_PROVIDER_IDS.filter((id) =>
    Boolean(packages[id]),
  ).toSorted((left, right) => rank(left) - rank(right));
  const isHeld = (pause: ManagedCreationPauseLike | null | undefined) =>
    pause != null &&
    (pause.state !== "ready" ||
      pause.provider_availability?.state === "unavailable");
  const isAvailable = (pause: ManagedCreationPauseLike | null | undefined) =>
    pause?.provider_availability?.state === "available";
  const free = candidates.filter((id) => !isHeld(pauses[id]));
  return [
    ...free.filter((id) => isAvailable(pauses[id])),
    ...free.filter((id) => !isAvailable(pauses[id])),
  ];
}

export interface JobObservationSnapshot {
  phase: JobObservationPhase;
  deadline_ms: number;
  remaining_ms: number;
  expired: boolean;
  terminal_observed: boolean;
  last_job?: Record<string, unknown>;
  rollout_started_at_ms?: number;
  verification_started_at_ms?: number;
}

export interface JobObservation {
  observe(job: Record<string, unknown>, nowMs?: number): JobObservationSnapshot;
  remaining(nowMs?: number): number;
  snapshot(nowMs?: number): JobObservationSnapshot;
}

export interface ManagedRuntimeObservationBudgets {
  setupMs: number;
  createMs: number;
  preparationMs: number;
  rolloutMs: number;
  backendVerificationMs: number;
  verificationMs: number;
  day2Ms: number;
  kombifyMeMs: number;
  lifecycleMs: number;
  cleanupMs: number;
  deadlineMs?: number;
  totalMs: number;
}

const terminalStates = new Set([
  "canceled",
  "cancelled",
  "completed",
  "failed",
]);

function boundedPositiveInteger(
  value: string | undefined,
  fallback: number,
  max: number,
): number {
  const parsed = Number.parseInt(String(value ?? ""), 10);
  if (!Number.isFinite(parsed) || parsed <= 0) return fallback;
  return Math.min(parsed, max);
}

function requireFiniteTime(value: number | undefined, label: string): number {
  const resolved = value ?? Date.now();
  if (!Number.isFinite(resolved)) {
    throw new TypeError(`${label} must be a finite number`);
  }
  return resolved;
}

function requirePositiveTimeout(value: number, label: string): number {
  if (!Number.isFinite(value) || value <= 0) {
    throw new RangeError(`${label} must be greater than zero`);
  }
  return value;
}

function jobStep(job: Record<string, unknown>): string {
  return String(job.current_step ?? job.step ?? "")
    .trim()
    .toLowerCase();
}

function jobIsTerminal(job: Record<string, unknown>): boolean {
  return terminalStates.has(
    String(job.state ?? "")
      .trim()
      .toLowerCase(),
  );
}

export function createJobObservation(
  preparationTimeoutMs: number,
  rolloutTimeoutMs?: number,
  startedAtMs = Date.now(),
  verificationTimeoutMs?: number,
  hardDeadlineMs?: number,
): JobObservation {
  const preparationTimeout = requirePositiveTimeout(
    preparationTimeoutMs,
    "preparationTimeoutMs",
  );
  const rolloutTimeout =
    rolloutTimeoutMs === undefined
      ? undefined
      : requirePositiveTimeout(rolloutTimeoutMs, "rolloutTimeoutMs");
  const startedAt = requireFiniteTime(startedAtMs, "startedAtMs");
  const verificationTimeout =
    verificationTimeoutMs === undefined
      ? undefined
      : requirePositiveTimeout(verificationTimeoutMs, "verificationTimeoutMs");
  const hardDeadline =
    hardDeadlineMs === undefined
      ? undefined
      : requireFiniteTime(hardDeadlineMs, "hardDeadlineMs");
  const clampDeadline = (candidateMs: number) =>
    hardDeadline === undefined ? candidateMs : Math.min(candidateMs, hardDeadline);

  let phase: JobObservationPhase = "preparation";
  let deadlineMs = clampDeadline(startedAt + preparationTimeout);
  let expired = false;
  let terminalObserved = false;
  let lastJob: Record<string, unknown> | undefined;
  let rolloutStartedAtMs: number | undefined;
  let verificationStartedAtMs: number | undefined;

  function markExpired(nowMs: number) {
    if (nowMs >= deadlineMs) expired = true;
  }

  function remaining(nowMs = Date.now()): number {
    const now = requireFiniteTime(nowMs, "nowMs");
    markExpired(now);
    return expired ? 0 : Math.max(0, deadlineMs - now);
  }

  function snapshot(nowMs = Date.now()): JobObservationSnapshot {
    const now = requireFiniteTime(nowMs, "nowMs");
    markExpired(now);
    return {
      phase,
      deadline_ms: deadlineMs,
      remaining_ms: expired ? 0 : Math.max(0, deadlineMs - now),
      expired,
      terminal_observed: terminalObserved,
      ...(lastJob === undefined ? {} : { last_job: lastJob }),
      ...(rolloutStartedAtMs === undefined
        ? {}
        : { rollout_started_at_ms: rolloutStartedAtMs }),
      ...(verificationStartedAtMs === undefined
        ? {}
        : { verification_started_at_ms: verificationStartedAtMs }),
    };
  }

  function observe(
    job: Record<string, unknown>,
    nowMs = Date.now(),
  ): JobObservationSnapshot {
    if (job === null || typeof job !== "object" || Array.isArray(job)) {
      throw new TypeError("job must be an object");
    }
    const now = requireFiniteTime(nowMs, "nowMs");

    if (
      !expired &&
      phase !== "verification" &&
      verificationTimeout !== undefined &&
      (jobStep(job) === "verify_rollout" || jobStep(job) === "restore_drill") &&
      now < deadlineMs
    ) {
      // Polling may miss verify_rollout. Restore still proves Apply finished;
      // neither repeated steps nor a backstep may renew this deadline.
      phase = "verification";
      verificationStartedAtMs = now;
      deadlineMs = clampDeadline(now + verificationTimeout);
    } else if (
      !expired &&
      phase === "preparation" &&
      rolloutTimeout !== undefined &&
      jobStep(job) === "stackkit_rollout" &&
      now < deadlineMs
    ) {
      phase = "rollout";
      rolloutStartedAtMs = now;
      deadlineMs = clampDeadline(now + rolloutTimeout);
    } else {
      markExpired(now);
    }

    lastJob = job;
    terminalObserved ||= jobIsTerminal(job);
    return snapshot(now);
  }

  return { observe, remaining, snapshot };
}

export function managedRuntimeObservationBudgets(
  env: Record<string, string | undefined> = process.env,
): ManagedRuntimeObservationBudgets {
  // Routine paid B4-B7 budget: max 30 min end-to-end including admission and
  // cleanup. Stop new work once only the cleanup reserve remains.
  const setupMs = 120_000;
  const createMs = 180_000;
  const preparationMs = boundedPositiveInteger(
    env.HOMELAB_RUNTIME_E2E_MANAGED_PROVISION_TIMEOUT_MS,
    managedProvisionTimeoutMs(env.HOMELAB_RUNTIME_E2E_PROVIDER_ID),
    900_000,
  );
  const rolloutMs = 900_000;
  const backendVerificationMs = 600_000;
  const verificationMs = 120_000;
  const day2Ms = 0;
  const kombifyMeMs = 90_000;
  const lifecycleMs = 0;
  const cleanupMs = 360_000;
  const rawDeadline = env.HOMELAB_RUNTIME_E2E_MANAGED_DEADLINE_MS;
  const deadlineMs = rawDeadline === undefined ? undefined : Number(rawDeadline);
  if (deadlineMs !== undefined && (!Number.isSafeInteger(deadlineMs) || deadlineMs <= 0)) {
    throw new Error("Invalid managed runtime deadline");
  }
  const fullRunMs = 24 * 60_000;
  return {
    setupMs,
    createMs,
    preparationMs,
    rolloutMs,
    backendVerificationMs,
    verificationMs,
    day2Ms,
    kombifyMeMs,
    lifecycleMs,
    cleanupMs,
    deadlineMs,
    totalMs: deadlineMs === undefined ? fullRunMs : Math.max(0, Math.min(fullRunMs, deadlineMs - Date.now())),
  };
}
