import {
  list,
  type BlueprintGalleryEntry,
  type BlueprintReport,
} from "#lib/api/blueprintReport.js";
import type { BlueprintProfile } from "#lib/api/useCaseCatalog.js";
import { isLevel } from "#lib/wizard/blueprintRepairs.js";
import type { GoalConfigKey } from "#lib/wizard/standardBundle.js";
import {
  createDefaultConfig,
  type StackConfig,
  type WorkloadBootstrapLevel,
} from "#lib/wizard/types.js";

export const SUPPORTED_GALLERY_LICENSES = [
  "CC-BY-4.0",
  "CC-BY-SA-4.0",
  "CC0-1.0",
  "MIT",
  "Apache-2.0",
] as const;

export type GalleryLicense = (typeof SUPPORTED_GALLERY_LICENSES)[number];

export type BlueprintRefusalReason =
  | "revoked"
  | "withdrawn"
  | "stale"
  | "incompatible"
  | "unready";

const GOAL_KEY_BY_GROUP: Record<string, GoalConfigKey> = {
  files: "files",
  photos: "photos",
  media: "media",
  vault: "vault",
  ai: "ai",
  dev: "dev",
  "smart-home": "smart-home",
  mail: "mail",
  games: "game",
  game: "game",
  marketplace: "marketplace",
};

/**
 * Single guard deciding whether an inspected configuration may be explicitly
 * approved and handed off into the Homelab Creation Wizard.
 * Unsupported, incompatible, revoked, withdrawn or stale configurations are
 * never eligible.
 */
export function blueprintRefusalReason(
  report: BlueprintReport,
): BlueprintRefusalReason | null {
  if (report.publication) {
    if (report.publication.status === "revoked") return "revoked";
    if (report.publication.status === "withdrawn") return "withdrawn";
    if (report.publication.status === "stale" || !report.publication.fresh)
      return "stale";
    if (report.publication.status !== "listed") return "unready";
  }
  const issues = [
    ...list(report.issues),
    ...list(report.choices).flatMap((choice) => list(choice.issues)),
  ];
  for (const issue of issues) {
    if (issue.code === "publication_revoked") return "revoked";
    if (issue.code === "publication_withdrawn") return "withdrawn";
    if (issue.code === "publication_stale") return "stale";
  }
  if (report.fit?.support === "incompatible") return "incompatible";
  if (
    list(report.choices).some(
      (choice) =>
        choice.disposition !== "omitted" &&
        choice.fit?.support === "incompatible",
    )
  )
    return "incompatible";
  if (report.status !== "ready" || !report.approval?.digest) return "unready";
  return null;
}

export function canApplyBlueprintReport(report: BlueprintReport): boolean {
  return blueprintRefusalReason(report) === null;
}

/**
 * Mirror StackKits' fork license policy in the form so households see only
 * legal licenses before calling the pinned publisher.
 */
export function allowedForkLicenses(parentLicense?: string): GalleryLicense[] {
  if (parentLicense === "CC-BY-SA-4.0") return ["CC-BY-SA-4.0"];
  if (parentLicense && parentLicense !== "CC0-1.0") {
    return SUPPORTED_GALLERY_LICENSES.filter((item) => item !== "CC0-1.0");
  }
  return [...SUPPORTED_GALLERY_LICENSES];
}

export interface GalleryComparableItem {
  key: string;
  kind: "profile" | "publication";
  title: string;
  publisher: string;
  id: string;
  version: string;
  license: string;
  status: string;
  digest?: string;
  blueprintDigest?: string;
  forkOf?: string;
  ancestors: { publisher: string; id: string; version: string; license: string }[];
  goals: string[];
  optionalWorkloads: string[];
  setupLevels: WorkloadBootstrapLevel[];
}

export interface VersionComparisonDiff {
  sameContent: boolean;
  sameLicense: boolean;
  samePublisher: boolean;
  addedGoals: string[];
  removedGoals: string[];
  sharedGoals: string[];
  addedExtras: string[];
  removedExtras: string[];
  lineageRelated: boolean;
}

export function comparableFromProfile(
  profile: BlueprintProfile,
  releaseVersion: string,
): GalleryComparableItem {
  return {
    key: `profile:${profile.id}`,
    kind: "profile",
    title: profile.id,
    publisher: "kombify",
    id: profile.id,
    version: releaseVersion || "release",
    license: "Apache-2.0",
    status: "listed",
    ancestors: [],
    goals: [...(profile.blueprintGoals ?? profile.goals ?? [])],
    optionalWorkloads: [...(profile.optionalWorkloads ?? [])],
    setupLevels: ["clean", "identity", "tailored"],
  };
}

export function comparableFromEntry(
  entry: BlueprintGalleryEntry,
): GalleryComparableItem {
  const pub = entry.publication;
  return {
    key: `pub:${entry.digest}`,
    kind: "publication",
    title: `${pub.publisher}/${pub.id}`,
    publisher: pub.publisher,
    id: pub.id,
    version: pub.version,
    license: pub.license,
    status: entry.status,
    digest: entry.digest,
    blueprintDigest: pub.blueprintDigest,
    forkOf: pub.forkOf,
    ancestors: list(entry.ancestors).map((ancestor) => ({
      publisher: ancestor.publisher,
      id: ancestor.id,
      version: ancestor.version,
      license: ancestor.license,
    })),
    goals: [],
    optionalWorkloads: [],
    setupLevels: ["clean", "identity", "tailored"],
  };
}

export function compareGalleryVersions(
  left: GalleryComparableItem,
  right: GalleryComparableItem,
): VersionComparisonDiff {
  const leftGoals = new Set(left.goals);
  const rightGoals = new Set(right.goals);
  const leftExtras = new Set(left.optionalWorkloads);
  const rightExtras = new Set(right.optionalWorkloads);
  const sameContent = Boolean(
    left.blueprintDigest &&
      right.blueprintDigest &&
      left.blueprintDigest === right.blueprintDigest,
  );
  const lineageRelated =
    (Boolean(left.digest) && right.forkOf === left.digest) ||
    (Boolean(right.digest) && left.forkOf === right.digest) ||
    left.ancestors.some(
      (ancestor) =>
        ancestor.publisher === right.publisher &&
        ancestor.id === right.id &&
        ancestor.version === right.version,
    ) ||
    right.ancestors.some(
      (ancestor) =>
        ancestor.publisher === left.publisher &&
        ancestor.id === left.id &&
        ancestor.version === left.version,
    );
  return {
    sameContent,
    sameLicense: left.license === right.license,
    samePublisher: left.publisher === right.publisher,
    addedGoals: [...rightGoals].filter((goal) => !leftGoals.has(goal)),
    removedGoals: [...leftGoals].filter((goal) => !rightGoals.has(goal)),
    sharedGoals: [...leftGoals].filter((goal) => rightGoals.has(goal)),
    addedExtras: [...rightExtras].filter((extra) => !leftExtras.has(extra)),
    removedExtras: [...leftExtras].filter((extra) => !rightExtras.has(extra)),
    lineageRelated,
  };
}

export function filterGalleryEntries(
  entries: readonly BlueprintGalleryEntry[],
  query: string,
  statusFilter: "all" | "listed" | "unavailable",
): BlueprintGalleryEntry[] {
  const needle = query.trim().toLowerCase();
  return entries.filter((entry) => {
    if (statusFilter === "listed" && entry.status !== "listed") return false;
    if (statusFilter === "unavailable" && entry.status === "listed")
      return false;
    if (!needle) return true;
    const pub = entry.publication;
    const haystack = [
      pub.publisher,
      pub.id,
      pub.version,
      pub.license,
      entry.status,
      entry.digest,
      ...list(entry.ancestors).map((a) => `${a.publisher}/${a.id}@${a.version}`),
    ]
      .join(" ")
      .toLowerCase();
    return haystack.includes(needle);
  });
}

export interface ApprovedBlueprintHandoff {
  approvalDigest: string;
  sourceLabel: string;
  goals: Partial<Record<GoalConfigKey, boolean>>;
  useCaseSettings: Record<string, Record<string, string | boolean>>;
  workloadBootstrapLevels: Record<string, WorkloadBootstrapLevel>;
  bootstrapLevel?: WorkloadBootstrapLevel;
}

/**
 * Extract only the approved, non-omitted application choices and setup levels
 * for handoff to the Homelab Creation Wizard. No hardware inventory, server
 * addresses, credentials or private bindings leave the local fit report.
 */
export function handoffConfigFromReport(
  report: BlueprintReport,
  sourceLabel: string,
): ApprovedBlueprintHandoff | null {
  if (!canApplyBlueprintReport(report) || !report.approval?.digest) return null;
  const goals: Partial<Record<GoalConfigKey, boolean>> = {};
  const useCaseSettings: Record<string, Record<string, string | boolean>> = {};
  const workloadBootstrapLevels: Record<string, WorkloadBootstrapLevel> = {};
  for (const choice of list(report.choices)) {
    if (choice.disposition === "omitted") continue;
    const goalKey = GOAL_KEY_BY_GROUP[choice.group];
    if (goalKey) {
      goals[goalKey] = true;
      if (choice.workload === choice.group && choice.alternative) {
        useCaseSettings[choice.group] = {
          ...useCaseSettings[choice.group],
          backend: choice.alternative,
        };
      }
    }
    if (isLevel(choice.setupLevel)) {
      workloadBootstrapLevels[choice.group] = choice.setupLevel;
    }
  }
  const bootstrapLevel = isLevel(report.binding.setupLevel)
    ? report.binding.setupLevel
    : undefined;
  return {
    approvalDigest: report.approval.digest,
    sourceLabel,
    goals,
    useCaseSettings,
    workloadBootstrapLevels,
    ...(bootstrapLevel ? { bootstrapLevel } : {}),
  };
}

export function wizardConfigFromHandoff(
  handoff: ApprovedBlueprintHandoff,
): StackConfig {
  const config = createDefaultConfig();
  return {
    ...config,
    goals: {
      files: false,
      photos: false,
      media: false,
      vault: false,
      ai: false,
      dev: false,
      "smart-home": false,
      mail: false,
      game: false,
      marketplace: false,
      everything: false,
      ...handoff.goals,
    },
    useCaseSettings: handoff.useCaseSettings,
    workloadBootstrapLevels: handoff.workloadBootstrapLevels,
  };
}
