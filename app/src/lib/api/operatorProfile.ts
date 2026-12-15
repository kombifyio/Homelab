/**
 * Operator self-disclosure API (KOMBIFY-DESIGN-SYSTEM-STANDARD.md §9.4).
 *
 * The client sends raw voluntary answers only. The capability profile in the
 * response is derived by the Homelab Unifier; the browser never computes or
 * sends a score.
 */
import { fetchApi } from "./client";

/**
 * The retired one-axis answer. Release 1b servers still translate it to
 * `tech_affinity` and project it for draining old tabs; it is never stored.
 */
export type SelfDisclosureExperience =
  "hands-off" | "guided" | "curious" | "techie" | "expert";

/** How much guidance the person wants. Changes only guidance density. */
export type SelfDisclosureTechAffinity =
  "starter" | "everyday" | "builder" | "expert";

/**
 * How much the person wants set up for them. Proposes the setup depth of
 * their future new stacks; an existing stack keeps its own.
 */
export type SelfDisclosureSetupAutonomy = "manual" | "assisted" | "tailored";

/** The setup depth a new stack receives (`install.bootstrapLevel`). */
export type BootstrapLevel = "clean" | "identity" | "tailored";

export const TECH_AFFINITIES: readonly SelfDisclosureTechAffinity[] = [
  "starter",
  "everyday",
  "builder",
  "expert",
];

export const SETUP_AUTONOMIES: readonly SelfDisclosureSetupAutonomy[] = [
  "manual",
  "assisted",
  "tailored",
];

export interface OperatorSelfDisclosure {
  tech_affinity?: SelfDisclosureTechAffinity;
  setup_autonomy?: SelfDisclosureSetupAutonomy;
  /** Read-only projection for old tabs; never sent by this client. */
  experience?: SelfDisclosureExperience;
  /** Read-only transport marker of the server; never sent by this client. */
  schema_mode?: string;
  goals?: string[];
  placement?: string;
  hardware?: string[];
  household?: string;
  motivations?: string[];
  notes?: string;
}

/**
 * How the answers reached the store: `link` answers arrived as URL state and
 * were confirmed by the operator, `homelab` answers were typed in Homelab.
 */
export type SelfDisclosureWriteSource = "link" | "homelab";

export interface OperatorSelfDisclosureRecord {
  disclosure: OperatorSelfDisclosure;
  profile?: {
    score: number;
    band: string;
    confidence?: number;
    source?: string;
  };
  /** `cloud` marks rows stored from a link before confirmation was required. */
  source?: SelfDisclosureWriteSource | "cloud";
  updated_at?: string;
}

/** The legacy answer read as the tech-affinity axis (curious folds to everyday). */
export function techAffinityFromExperience(
  experience: SelfDisclosureExperience | undefined | null,
): SelfDisclosureTechAffinity | undefined {
  switch (experience) {
    case "hands-off":
      return "starter";
    case "guided":
    case "curious":
      return "everyday";
    case "techie":
      return "builder";
    case "expert":
      return "expert";
    default:
      return undefined;
  }
}

/**
 * The tech-affinity axis in the five-step vocabulary the shared use-case
 * setup still reads for how many questions it asks.
 */
export function experienceFromTechAffinity(
  affinity: SelfDisclosureTechAffinity | undefined | null,
): SelfDisclosureExperience | null {
  switch (affinity) {
    case "starter":
      return "hands-off";
    case "everyday":
      return "guided";
    case "builder":
      return "techie";
    case "expert":
      return "expert";
    default:
      return null;
  }
}

/**
 * The setup depth Homelab materializes into a new stack: manual is clean,
 * assisted is identity, tailored and unanswered are tailored.
 */
export function bootstrapLevelFromSetupAutonomy(
  autonomy: SelfDisclosureSetupAutonomy | undefined | null,
): BootstrapLevel {
  if (autonomy === "manual") return "clean";
  if (autonomy === "assisted") return "identity";
  return "tailored";
}

/** The setup autonomy whose new stacks start at this setup depth. */
export function setupAutonomyFromBootstrapLevel(
  level: BootstrapLevel,
): SelfDisclosureSetupAutonomy {
  if (level === "clean") return "manual";
  if (level === "identity") return "assisted";
  return "tailored";
}

/**
 * A stored disclosure as a two-axis write body: the legacy projection and
 * transport marker are dropped, because a server still honouring an echoed
 * `experience` would let it override the newly chosen `tech_affinity`.
 */
export function canonicalSelfDisclosure(
  disclosure: OperatorSelfDisclosure | undefined,
): OperatorSelfDisclosure {
  const {
    experience,
    schema_mode: _schemaMode,
    ...rest
  } = disclosure ?? {};
  const tech_affinity =
    rest.tech_affinity ?? techAffinityFromExperience(experience);
  return tech_affinity ? { ...rest, tech_affinity } : rest;
}

export async function getOperatorSelfDisclosure(): Promise<OperatorSelfDisclosureRecord> {
  const res = await fetchApi<OperatorSelfDisclosureRecord>(
    "/api/v1/operator/self-disclosure",
  );
  return res.data;
}

/** The stored value a replacement must still match (412 otherwise). */
export interface SelfDisclosureExpectation {
  source: string;
  disclosure: OperatorSelfDisclosure;
}

export async function putOperatorSelfDisclosure(
  disclosure: OperatorSelfDisclosure,
  source: SelfDisclosureWriteSource,
  ifUnchanged?: SelfDisclosureExpectation,
): Promise<OperatorSelfDisclosureRecord> {
  const res = await fetchApi<OperatorSelfDisclosureRecord>(
    "/api/v1/operator/self-disclosure",
    {
      method: "PUT",
      body: JSON.stringify({
        source,
        disclosure: canonicalSelfDisclosure(disclosure),
        ...(ifUnchanged ? { if_unchanged: ifUnchanged } : {}),
      }),
    },
  );
  return res.data;
}

/** The record as the expectation a conditional replacement sends back. */
export function selfDisclosureExpectation(
  record: OperatorSelfDisclosureRecord,
): SelfDisclosureExpectation | undefined {
  return record.source
    ? { source: record.source, disclosure: record.disclosure ?? {} }
    : undefined;
}
