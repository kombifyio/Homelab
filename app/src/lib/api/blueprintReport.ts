/**
 * Wire shape of `stackkit blueprint preview --json` (`stackkit.blueprint-preview/v1`)
 * as Homelab passes it on. Go encodes an empty slice or map as `null` when it was
 * never filled, so every collection is nullable.
 */
type List<T> = T[] | null;
export const list = <T>(value: T[] | null | undefined): T[] => value ?? [];

type Dictionary<T> = Record<string, T> | null;

export type BlueprintStatus = "ready" | "decisions-needed" | "cannot-deploy";
export type BlueprintSeverity = "decision" | "evidence" | "blocked";
export type BlueprintSupport =
  | "supported"
  | "compatible-by-composition"
  | "unverified"
  | "incompatible";

/** One RFC 6902 operation on the binding the preview returned. */
export interface BlueprintPatchOperation {
  op: string;
  path: string;
  value?: unknown;
}

/** A repair carries a patch, or names the input that is missing. */
export interface BlueprintRepair {
  kind: string;
  input?: string;
  patch?: List<BlueprintPatchOperation>;
}

export interface BlueprintIssue {
  code: string;
  severity: BlueprintSeverity;
  message: string;
  nodeRef?: string;
  axis?: string;
  repairs: List<BlueprintRepair>;
}

export interface BlueprintBinding {
  apiVersion: string;
  kind: string;
  kit: string;
  name?: string;
  domain?: string;
  timezone?: string;
  locale?: string;
  setupLevel?: string;
  workloadSetupLevels?: Record<string, string>;
  nodes: Dictionary<{ site?: string; roles: List<string> }>;
  placements: Dictionary<string>;
  storage: Dictionary<string>;
  capabilities: List<string>;
  credentialSlots: Dictionary<Record<string, string>>;
  coLocations: List<{ node: string; roles: List<string>; confirmed: boolean }>;
  omit: {
    roles: List<string>;
    groups: List<string>;
    workloads: List<string>;
    preferences: List<string>;
  };
  consents: List<string>;
}

export interface BlueprintGap {
  id: string;
  code: string;
  message: string;
  acceptance: "not-allowed" | "allowed" | "accepted";
  repairs: List<BlueprintRepair>;
}

export interface BlueprintChoiceFit {
  support: BlueprintSupport;
  architecture?: string;
  setupLevel?: string;
  modules: List<{
    id: string;
    version: string;
    computeProfile?: string;
    acceleratorProfile?: string;
    peaks: List<Record<string, unknown>>;
  }>;
  evidence: List<{
    source: string;
    release: string;
    current: boolean;
    phases: List<string>;
    unrecorded: List<string>;
  }>;
  interactions: List<{ workload: string; kind: string; proven: boolean }>;
  gaps: List<BlueprintGap>;
}

export interface BlueprintChoice {
  group: string;
  workload: string;
  alternative: string;
  required: boolean;
  disposition: string;
  status: BlueprintStatus;
  nodeRef?: string;
  setupLevel?: string;
  issues: List<BlueprintIssue>;
  because?: List<string>;
  fit?: BlueprintChoiceFit;
}

export interface BlueprintEffect {
  id: string;
  kind: string;
  workload?: string;
  detail: string;
  origin: "base" | "blueprint";
  consent: "not-required" | "required" | "given";
}

export interface BlueprintChange {
  op: string;
  path: string;
  before?: unknown;
  after?: unknown;
}

export interface BlueprintMergedField {
  path: string;
  from?: List<string>;
  accepted?: unknown;
  home?: unknown;
  incoming?: unknown;
  result?: unknown;
  owner: "blueprint" | "home";
  outcome: "unchanged" | "updated" | "kept-local" | "released" | "conflict";
}

export interface BlueprintSourceRef {
  version: string;
  digest: string;
  catalogDigest: string;
}

export interface BlueprintUpdate {
  source: BlueprintSourceRef;
  previous?: BlueprintSourceRef;
  migrations: List<{
    document: string;
    kind: string;
    from: string;
    to: List<string>;
  }>;
  fields: List<BlueprintMergedField>;
}

export interface BlueprintResources {
  cpuCores?: number;
  ramGB?: number;
  storageGB?: number;
}

/**
 * While `unmeasured` is not empty, the peaks are lower bounds and the headroom
 * is an upper one.
 */
export interface BlueprintNodeLoad {
  nodeRef: string;
  observedUsage?: BlueprintResources;
  observed: BlueprintResources;
  reservation: BlueprintResources;
  recommended: BlueprintResources;
  phases: List<{
    phase: string;
    ramGB: number;
    cpuCores: number;
    modules: List<string>;
  }>;
  peakRamGB: number;
  peakCpuCores: number;
  historical: List<string>;
  headroomStorageGB?: number;
  headroomRamGB?: number;
  headroomCpuCores?: number;
  unmeasured: List<string>;
  gaps: List<BlueprintGap>;
}

export interface BlueprintFit {
  support: BlueprintSupport;
  release: string;
  evidenceRelease: string;
  configuration?: Record<string, unknown>;
  receiptSha256?: string;
  platforms: List<{
    nodeRef: string;
    zone: string;
    architecture?: string;
    system?: string;
    testedSystems: List<string>;
    testedRelease: string;
    proven: boolean;
    gaps: List<BlueprintGap>;
  }>;
  load: List<BlueprintNodeLoad>;
}

export interface BlueprintPublication {
  apiVersion: string;
  publisher: string;
  id: string;
  version: string;
  license: string;
  blueprintDigest: string;
  forkOf?: string;
}

export interface BlueprintProvenance {
  policy: string;
  curator: string;
  digest: string;
  publication: BlueprintPublication;
}

export interface BlueprintGalleryTrust {
  sequence: number;
  issuedAt: string;
  expiresAt: string;
  ageSeconds: number;
  fresh: boolean;
  clockAhead?: boolean;
}

export type BlueprintPublicationStatus =
  | "listed"
  | "withdrawn"
  | "revoked"
  | "stale";

export interface BlueprintGalleryListing extends BlueprintProvenance {
  state: string;
  status: string;
}

export interface BlueprintGalleryEntry extends BlueprintGalleryListing {
  ancestors?: List<BlueprintPublication>;
}

export interface BlueprintPublicationReview
  extends BlueprintGalleryTrust, BlueprintGalleryListing {
  ancestors?: List<BlueprintPublication>;
}

export interface BlueprintPublicationNotice {
  digest: string;
  status: string;
  workloads: List<string>;
}

/** The answer to "what would this blueprint change here". It changed nothing. */
export interface BlueprintReport {
  apiVersion: "stackkit.blueprint-preview/v1";
  kind: string;
  cliVersion: string;
  status: BlueprintStatus;
  kit: string;
  newHome: boolean;
  execution: { mode: string; dispatch: string };
  choices: List<BlueprintChoice>;
  issues: List<BlueprintIssue>;
  effects: List<BlueprintEffect>;
  changes: List<BlueprintChange>;
  update?: BlueprintUpdate;
  binding: BlueprintBinding;
  candidate?: Record<string, unknown>;
  baseSpecHash?: string;
  candidateSpecHash?: string;
  normalizedIntentHash?: string;
  planHash?: string;
  /** The compiler's own report. Its findings arrive as issues. */
  feasibility?: Record<string, unknown>;
  fit?: BlueprintFit;
  publication?: BlueprintPublicationReview;
  retainedPublication?: BlueprintProvenance;
  approval?: { digest: string; binds: Record<string, string> };
}
