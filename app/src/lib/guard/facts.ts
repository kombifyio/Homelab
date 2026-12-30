/**
 * The seven kombify Guard facts and the pairing readiness ladder, rendered
 * directly from the backend's persisted `guard_readiness` assessment
 * (GUARD-RELIABILITY-SECURITY-TARGET.md §5.1).
 *
 * No fact state or overall `ready` verdict is derived client-side from raw
 * signals. This module only validates/normalizes the backend payload, provides
 * a fail-closed unknown placeholder when no server payload is present, exposes
 * pure expiry-display helpers, and projects the pairing ladder ordering over
 * the backend's facts.
 */

import type {
  CanonicalGuardReadiness,
  CanonicalServer,
} from "#lib/api/registry.js";
import type { MessageKey } from "#lib/i18n.js";

export type GuardFactKey =
  | "bound"
  | "connected"
  | "operations"
  | "configuration"
  | "updated"
  | "recoverable"
  | "reachable";

export const GUARD_FACT_KEYS: readonly GuardFactKey[] = [
  "bound",
  "connected",
  "operations",
  "configuration",
  "updated",
  "recoverable",
  "reachable",
];

/** `ok` is positively evidenced; `attention` is a known problem; `unknown` is neither. */
export type GuardFactState = "ok" | "attention" | "unknown";

export interface GuardMessage {
  id: MessageKey;
  params?: Record<string, string | number>;
}

export interface GuardFact {
  key: GuardFactKey;
  state: GuardFactState;
  /** Legacy credential, journal or privilege layout: reduced protection. */
  reduced: boolean;
  /** When the evidence behind this fact was observed, if it carries a time. */
  observedAt?: string;
  /** When the freshness bound of this fact expires, if applicable. */
  expiresAt?: string;
  /** Why the fact has this state. */
  reason: GuardMessage;
  /** What the owner can do next; absent when nothing is needed. */
  next?: GuardMessage;
  /** Additional evidenced details (baseline version, counts, address). */
  details: GuardMessage[];
}

export type GuardOverall = "ready" | "attention" | "unverified";

export interface GuardAssessment {
  evaluatedAt?: string;
  facts: GuardFact[];
  okCount: number;
  attentionCount: number;
  unknownCount: number;
  /** True only when every one of the seven facts is positively evidenced by the backend. */
  ready: boolean;
  overall: GuardOverall;
  /** Reduced-protection notices reported by the backend. */
  notices: GuardMessage[];
}

/** Reason codes the control plane records on a reach target, each with guidance. */
export const GUARD_REACH_REASON_CODES: ReadonlySet<string> = new Set([
  "guard_key_not_bound",
  "connect_tenant_unmappable",
  "host_proof_pending",
  "host_proof_rejected",
  "kombify_me_unavailable",
  "kombify_me_denied",
  "connect_unavailable",
  "connect_not_enabled",
  "connect_denied",
  "reach_layout_unsupported",
  "revocation_incomplete",
  "identity_unresolved",
]);

function asRecord(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
}

function asString(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  const trimmed = value.trim();
  return trimmed === "" ? undefined : trimmed;
}

function parseParams(
  value: unknown,
): Record<string, string | number> | undefined {
  const raw = asRecord(value);
  if (!raw) return undefined;
  const out: Record<string, string | number> = {};
  for (const [key, entry] of Object.entries(raw)) {
    if (typeof entry === "string" || typeof entry === "number") {
      out[key] = entry;
    }
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function parseMessage(value: unknown): GuardMessage | undefined {
  const raw = asRecord(value);
  const id = asString(raw?.id);
  if (!raw || !id) return undefined;
  const params = parseParams(raw.params);
  return params ? { id: id as MessageKey, params } : { id: id as MessageKey };
}

function parseState(value: unknown): GuardFactState {
  if (value === "ok" || value === "attention" || value === "unknown") {
    return value;
  }
  return "unknown";
}

function unknownFact(key: GuardFactKey): GuardFact {
  const defaults: Record<GuardFactKey, { reason: MessageKey; next: MessageKey }> =
    {
      bound: {
        reason: "guard.fact.bound.unknown",
        next: "guard.fact.bound.unknownNext",
      },
      connected: {
        reason: "guard.fact.connected.unknown",
        next: "guard.fact.connected.pendingNext",
      },
      operations: {
        reason: "guard.fact.operations.unknown",
        next: "guard.fact.operations.unknownNext",
      },
      configuration: {
        reason: "guard.fact.configuration.notReported",
        next: "guard.fact.configuration.notReportedNext",
      },
      updated: {
        reason: "guard.fact.updated.unknown",
        next: "guard.fact.updated.unknownNext",
      },
      recoverable: {
        reason: "guard.fact.recoverable.notReported",
        next: "guard.fact.recoverable.notReportedNext",
      },
      reachable: {
        reason: "guard.fact.reachable.notReported",
        next: "guard.fact.reachable.notReportedNext",
      },
    };
  const fallback = defaults[key];
  return {
    key,
    state: "unknown",
    reduced: false,
    reason: { id: fallback.reason },
    next: { id: fallback.next },
    details: [],
  };
}

/**
 * Fail-closed placeholder used only when no server record or backend
 * `guard_readiness` payload is available yet. Never marks any fact `ok`.
 */
export function unknownGuardAssessment(): GuardAssessment {
  const facts = GUARD_FACT_KEYS.map(unknownFact);
  return {
    facts,
    okCount: 0,
    attentionCount: 0,
    unknownCount: facts.length,
    ready: false,
    overall: "unverified",
    notices: [],
  };
}

function parseFact(value: unknown): GuardFact | null {
  const raw = asRecord(value);
  const key = asString(raw?.key) as GuardFactKey | undefined;
  if (!raw || !key || !GUARD_FACT_KEYS.includes(key)) return null;
  const reason = parseMessage(raw.reason);
  if (!reason) return null;
  const details = Array.isArray(raw.details)
    ? raw.details
        .map(parseMessage)
        .filter((entry): entry is GuardMessage => entry !== undefined)
    : [];
  const next = parseMessage(raw.next);
  return {
    key,
    state: parseState(raw.state),
    reduced: raw.reduced === true,
    observedAt: asString(raw.observed_at),
    expiresAt: asString(raw.expires_at),
    reason,
    ...(next ? { next } : {}),
    details,
  };
}

/**
 * Parse and validate the backend's persisted `guard_readiness` assessment.
 * Fails closed: any missing fact defaults to `unknown`, and `ready` is accepted
 * only when the backend reported `ready: true` and all seven facts are `ok`.
 */
export function parseGuardAssessment(
  raw: CanonicalGuardReadiness | unknown,
): GuardAssessment | null {
  const obj = asRecord(raw);
  if (!obj || !Array.isArray(obj.facts)) return null;
  const byKey = new Map<GuardFactKey, GuardFact>();
  for (const item of obj.facts) {
    const parsed = parseFact(item);
    if (parsed) byKey.set(parsed.key, parsed);
  }
  const facts = GUARD_FACT_KEYS.map((key) => byKey.get(key) ?? unknownFact(key));
  const okCount = facts.filter((entry) => entry.state === "ok").length;
  const attentionCount = facts.filter(
    (entry) => entry.state === "attention",
  ).length;
  const unknownCount = facts.length - okCount - attentionCount;
  const ready = obj.ready === true && okCount === GUARD_FACT_KEYS.length;
  const overall: GuardOverall = ready
    ? "ready"
    : obj.overall === "attention" || attentionCount > 0
      ? "attention"
      : "unverified";
  const notices = Array.isArray(obj.notices)
    ? obj.notices
        .map(parseMessage)
        .filter((entry): entry is GuardMessage => entry !== undefined)
    : [];
  return {
    evaluatedAt: asString(obj.evaluated_at),
    facts,
    okCount,
    attentionCount,
    unknownCount,
    ready,
    overall,
    notices,
  };
}

/**
 * Read the backend's canonical 7-fact Guard readiness assessment from a
 * `CanonicalServer`. Returns a fail-closed unknown placeholder when absent.
 */
export function readGuardAssessment(
  server: CanonicalServer | null | undefined,
): GuardAssessment {
  return parseGuardAssessment(server?.guard_readiness) ?? unknownGuardAssessment();
}

/**
 * Pure display helper: reports whether a fact's backend-supplied `expiresAt`
 * timestamp has passed at `now`. Does not derive or mutate fact state.
 */
export function isFactExpired(
  fact: Pick<GuardFact, "expiresAt">,
  now: number,
): boolean {
  if (!fact.expiresAt) return false;
  const expires = Date.parse(fact.expiresAt);
  return !Number.isNaN(expires) && expires <= now;
}

/** Return the backend-reported reduced-protection notices directly. */
export function protectionNotices(assessment: GuardAssessment): GuardMessage[] {
  return assessment.notices;
}

// ---------------------------------------------------------------------------
// Pairing readiness ladder (add-server flow)
// ---------------------------------------------------------------------------

export type LadderStepKey =
  | "bound"
  | "connected"
  | "configuration"
  | "reachable";
export const LADDER_STEP_KEYS: readonly LadderStepKey[] = [
  "bound",
  "connected",
  "configuration",
  "reachable",
];

/** `done` evidenced; `failed` known problem; `waiting` is the step in progress; `blocked` waits on an earlier step. */
export type LadderStepState = "done" | "failed" | "waiting" | "blocked";

export interface LadderStep {
  key: LadderStepKey;
  state: LadderStepState;
  fact: GuardFact;
}

export interface PairingLadder {
  steps: LadderStep[];
  /** All four steps evidenced. */
  complete: boolean;
}

/**
 * The ladder is a display projection over the backend's facts, in pairing
 * order. A step after an unfinished one is `blocked`, so the owner always sees
 * the first step that is not done.
 */
export function pairingLadder(assessment: GuardAssessment): PairingLadder {
  let frontier = false;
  const steps = LADDER_STEP_KEYS.map((key): LadderStep => {
    const source =
      assessment.facts.find((entry) => entry.key === key) ?? unknownFact(key);
    let state: LadderStepState;
    if (source.state === "ok") {
      state = "done";
    } else if (frontier) {
      state = "blocked";
    } else {
      state = source.state === "attention" ? "failed" : "waiting";
      frontier = true;
    }
    return { key, state, fact: source };
  });
  return { steps, complete: steps.every((step) => step.state === "done") };
}
