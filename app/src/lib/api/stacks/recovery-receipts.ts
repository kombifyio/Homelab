/**
 * `recoveryReceipts` of `stackkit backup status` (stackkit.recovery-receipts/v1):
 * for each kind of data what a restore brings back. A server on an earlier
 * StackKits release does not send them, and then nothing is known per kind.
 *
 * Every value is closed: what this app does not know reads as `unknown`, never
 * as protection.
 */
import { stackKitBackupStatusData } from "./backups";

/** Every kind a person is told about, in the order they read it. */
export const RECOVERY_KINDS = [
  "configuration",
  "credentials",
  "apps",
  "files",
  "photos",
  "videos",
  "media",
] as const;
export type RecoveryKind = (typeof RECOVERY_KINDS)[number];

const COVERAGE = [
  "included",
  "partial",
  "waiting",
  "excluded",
  "not-present",
] as const;
const BACKUP = [
  "current",
  "overdue",
  "missing",
  "unscheduled",
  "clock-skew",
  "not-applicable",
] as const;
const TEST = [
  "verified",
  "partial",
  "expired",
  "source-changed",
  "never",
  "not-applicable",
] as const;
const PLACE = ["this-server", "drive", "off-site"] as const;
const COPY = [
  "current",
  "overdue",
  "failed",
  "running",
  "missing",
  "unscheduled",
] as const;
const INDEPENDENCE = ["confirmed", "same-disk"] as const;
const OPENER = ["owner-only", "delivered-with-target", "this-server"] as const;
const KEY = ["verified", "not-verified", "replaced", "not-configured"] as const;

type Known<T extends readonly string[]> = T[number] | "unknown";

export interface RecoveryVersions {
  daily: number;
  weekly: number;
  monthly: number;
  yearly: number;
}

export interface RecoverySource {
  /** What `RecoveryDestination.sources` calls it. */
  id: string;
  name: string;
  /** The recovery key and a media library are told apart from backed-up data. */
  kind: string;
  excluded: boolean;
  excludedPaths: string[];
}

export interface RecoveryDestination {
  place: Known<typeof PLACE>;
  sources: string[];
  state: Known<typeof COPY>;
  backupAt?: string;
  independence: Known<typeof INDEPENDENCE>;
  opener: Known<typeof OPENER>;
}

export interface RecoveryKindReceipt {
  kind: RecoveryKind;
  coverage: Known<typeof COVERAGE>;
  sources: RecoverySource[];
  backup: { state: Known<typeof BACKUP>; at?: string; dueBy?: string };
  test: {
    state: Known<typeof TEST>;
    anchorId?: string;
    pointAt?: string;
    verifiedAt?: string;
    expiresAt?: string;
  };
  planned?: RecoveryVersions;
  /** The versions this server's repository really holds. */
  versions?: RecoveryVersions & { total: number };
  destinations: RecoveryDestination[];
  hostLossProtected: boolean;
}

export interface RecoveryReceipts {
  observedAt: string;
  /** A part of the report could not be read on the server. */
  incomplete: boolean;
  /** The newest backup does not hold all data of one moment. */
  mixedMoments: boolean;
  key: { state: Known<typeof KEY>; verifiedAt?: string };
  /** One entry for each of RECOVERY_KINDS. */
  kinds: RecoveryKindReceipt[];
}

const record = (value: unknown): Record<string, unknown> =>
  value !== null && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
const list = (value: unknown): unknown[] =>
  Array.isArray(value) ? value.slice(0, 256) : [];
const text = (value: unknown): string =>
  typeof value === "string" ? value.slice(0, 256) : "";
const time = (value: unknown): string | undefined =>
  typeof value === "string" && Number.isFinite(Date.parse(value))
    ? value
    : undefined;
const word = <T extends readonly string[]>(
  value: unknown,
  words: T,
): Known<T> => (words.includes(text(value)) ? (value as T[number]) : "unknown");
const whole = (value: unknown): number | undefined =>
  Number.isInteger(value) && (value as number) >= 0
    ? (value as number)
    : undefined;

function versions(
  value: unknown,
  keys: readonly [string, string, string, string],
): RecoveryVersions | undefined {
  const raw = record(value);
  const [daily, weekly, monthly, yearly] = keys.map((key) => whole(raw[key]));
  return daily === undefined ||
    weekly === undefined ||
    monthly === undefined ||
    yearly === undefined
    ? undefined
    : { daily, weekly, monthly, yearly };
}

function kindOf(name: string): RecoveryKind | undefined {
  switch (name) {
    case "configuration":
    case "files":
    case "photos":
    case "videos":
      return name;
    case "apps-and-databases":
      return "apps";
    case "owner-media":
      return "media";
    default:
      return name.includes("credential") ? "credentials" : undefined;
  }
}

function kindReceipt(
  kind: RecoveryKind,
  raw: Record<string, unknown>,
): RecoveryKindReceipt {
  const sources = list(raw.sources).map((value): RecoverySource => {
    const source = record(value);
    return {
      id: text(source.name),
      name: text(source.app) || text(source.name),
      kind: text(source.kind),
      excluded: !["snapshot", "separate-copy"].includes(text(source.coverage)),
      excludedPaths: list(source.excludedPaths).map(text).filter(Boolean),
    };
  });
  let coverage = word(raw.coverage, COVERAGE);
  // A media library counts only by a backup of its own files, never by the
  // backup of the app that plays them.
  if (
    kind === "media" &&
    ["included", "partial", "waiting"].includes(coverage) &&
    !sources.some((source) => source.kind === "owner-media" && !source.excluded)
  )
    coverage = "unknown";
  const backup = record(raw.latestBackup);
  const test = record(raw.lastTested);
  const held = versions(raw.points, ["daily", "weekly", "monthly", "yearly"]);
  const total = whole(record(raw.points).total);
  return {
    kind,
    coverage,
    sources,
    backup: {
      state: word(backup.state, BACKUP),
      at: time(backup.at),
      dueBy: time(backup.dueBy),
    },
    test: {
      state: word(test.state, TEST),
      anchorId: text(test.anchorId) || undefined,
      pointAt: time(test.pointAt),
      verifiedAt: time(test.verifiedAt),
      expiresAt: time(test.expiresAt),
    },
    planned: versions(raw.retention, [
      "keepDaily",
      "keepWeekly",
      "keepMonthly",
      "keepYearly",
    ]),
    versions: held && total !== undefined ? { ...held, total } : undefined,
    destinations: list(raw.destinations).map((value): RecoveryDestination => {
      const place = record(value);
      return {
        place: word(place.place, PLACE),
        sources: list(place.sources).map(text),
        state: word(place.state, COPY),
        backupAt: time(place.backupAt),
        independence: word(place.independence, INDEPENDENCE),
        opener: word(place.keyAuthority, OPENER),
      };
    }),
    hostLossProtected:
      coverage === "included" && record(raw.hostLoss).protected === true,
  };
}

/** Null on a server that does not report them yet. */
export function stackKitRecoveryReceipts(
  jobResult: unknown,
  agentId: string,
  stackId: string,
): RecoveryReceipts | null {
  const raw = record(
    stackKitBackupStatusData(jobResult, agentId, stackId)?.recoveryReceipts,
  );
  const observedAt = time(raw.observedAt);
  if (
    raw.apiVersion !== "stackkit.recovery-receipts/v1" ||
    !observedAt ||
    !Array.isArray(raw.classes)
  )
    return null;
  const reported = new Map(
    list(raw.classes).flatMap((value) => {
      const entry = record(value);
      const kind = kindOf(text(entry.class));
      return kind ? [[kind, entry] as const] : [];
    }),
  );
  const key = record(raw.ownerKey);
  return {
    observedAt,
    incomplete: list(raw.issues).length > 0,
    mixedMoments: record(raw.checkpoint).state === "partial",
    key: { state: word(key.state, KEY), verifiedAt: time(key.verifiedAt) },
    kinds: RECOVERY_KINDS.map((kind) =>
      kindReceipt(kind, reported.get(kind) ?? {}),
    ),
  };
}
