/**
 * What Guard says about the backup of one server, from what the server and
 * Homelab reported. Every judgement here can only take protection away: what is
 * missing, old or unknown never reads as covered.
 */
import {
  type RecoveryKind,
  type RecoveryKindReceipt,
  type RecoveryReceipts,
  type RemoteCopyCapSummary,
  type ServerBackupRemoteCopySummary,
} from "#lib/api/stacks.js";
import {
  formatNumber,
  getLocale,
  tr,
  type MessageKey,
} from "#lib/i18n.svelte.js";
import { formatTime } from "./guard-panel-format.js";

/** What Pro stores in the included copy (D-2026-12-25-02), in decimal GB. */
export const INCLUDED_LIMIT_GB = { beta: 200, regular: 500 } as const;

const KIND_LABEL: Record<RecoveryKind, MessageKey> = {
  configuration: "guard.backup.kind.configuration",
  credentials: "guard.backup.kind.credentials",
  apps: "guard.backup.kind.apps",
  files: "guard.backup.kind.files",
  photos: "guard.backup.kind.photos",
  videos: "guard.backup.kind.videos",
  media: "guard.backup.kind.media",
};
export const kindLabel = (kind: RecoveryKind): string => tr(KIND_LABEL[kind]);

const listed = (names: readonly string[]): string =>
  new Intl.ListFormat(getLocale(), { type: "conjunction" }).format(names);
export const kindList = (entries: readonly RecoveryKindReceipt[]): string =>
  listed(entries.map(({ kind }) => kindLabel(kind)));

/** The moment and how long ago it was, so that an old one is seen as old. */
export function momentLabel(iso: string, now: number): string {
  const minutes = Math.round((Date.parse(iso) - now) / 60_000);
  if (minutes > 0) return formatTime(iso);
  const [value, unit] =
    minutes > -60
      ? ([minutes, "minute"] as const)
      : minutes > -48 * 60
        ? ([Math.round(minutes / 60), "hour"] as const)
        : ([Math.round(minutes / 1440), "day"] as const);
  const age = new Intl.RelativeTimeFormat(getLocale(), {
    numeric: "auto",
  }).format(value, unit);
  return `${formatTime(iso)} (${age})`;
}

const passed = (iso: string | undefined, now: number): boolean =>
  iso !== undefined && Date.parse(iso) <= now;

/** Whether the newest backup of the kind is whole and in time. */
function backupHolds(entry: RecoveryKindReceipt, now: number): boolean {
  return (
    entry.coverage === "included" &&
    (entry.backup.state === "unscheduled" ||
      (entry.backup.state === "current" && !passed(entry.backup.dueBy, now)))
  );
}
const isBackedUp = ({ coverage }: RecoveryKindReceipt): boolean =>
  coverage === "included" || coverage === "partial" || coverage === "waiting";

export type CoverageTone = "ok" | "attention" | "unknown" | "none";

export interface KindRow {
  kind: RecoveryKind;
  label: string;
  tone: CoverageTone;
  state: string;
  facts: string[];
}

function coverageWords(entry: RecoveryKindReceipt): string {
  switch (entry.coverage) {
    case "included":
      return tr("guard.backup.coverage.included");
    case "partial":
      return tr("guard.backup.coverage.partial");
    case "waiting":
      return entry.kind === "credentials"
        ? tr("guard.backup.coverage.onlyHere")
        : tr("guard.backup.coverage.waiting");
    case "excluded":
      return tr("guard.backup.coverage.excluded");
    case "not-present":
      return entry.kind === "media"
        ? tr("guard.backup.coverage.mediaNone")
        : tr("guard.backup.coverage.notPresent");
    case "unknown":
      return tr("guard.backup.coverage.unknown");
  }
}

function backupWords({ backup }: RecoveryKindReceipt, now: number): string {
  if (backup.state === "clock-skew") return tr("guard.backup.latest.clock");
  if (!backup.at) return tr("guard.backup.latest.missing");
  const when = momentLabel(backup.at, now);
  if (backup.state === "missing")
    return tr("guard.backup.latest.incomplete", { when });
  if (backup.state === "overdue" || passed(backup.dueBy, now))
    return tr("guard.backup.latest.overdue", { when });
  return backup.state === "unscheduled"
    ? tr("guard.backup.latest.unscheduled", { when })
    : tr("guard.backup.latest.current", { when });
}

function testWords({ test }: RecoveryKindReceipt, now: number): string {
  if (!test.verifiedAt || !test.pointAt) return tr("guard.backup.test.never");
  const when = momentLabel(test.verifiedAt, now);
  const point = formatTime(test.pointAt);
  if (test.state === "source-changed")
    return tr("guard.backup.test.changed", { when, point });
  if (test.state === "expired" || passed(test.expiresAt, now))
    return tr("guard.backup.test.expired", { when, point });
  if (test.state === "verified")
    return tr("guard.backup.test.verified", { when, point });
  return test.state === "partial"
    ? tr("guard.backup.test.partial", { when, point })
    : tr("guard.backup.test.never");
}

function versionWords(entry: RecoveryKindReceipt): string | null {
  const { versions, planned } = entry;
  if (!versions) return planned ? tr("guard.backup.versions.unknown") : null;
  if (!planned)
    return tr("guard.backup.versions.total", { count: versions.total });
  const pair = (held: number, plan: number) =>
    `${formatNumber(held)}/${formatNumber(plan)}`;
  return tr("guard.backup.versions.planned", {
    count: versions.total,
    daily: pair(versions.daily, planned.daily),
    weekly: pair(versions.weekly, planned.weekly),
    monthly: pair(versions.monthly, planned.monthly),
    yearly: pair(versions.yearly, planned.yearly),
  });
}

/**
 * Places outside this server, on other hardware, that hold every backed-up
 * source of the kind. Versions in one place are never counted as copies.
 */
function independentCopies(entry: RecoveryKindReceipt): number {
  const wanted = entry.sources
    .filter(({ excluded }) => !excluded)
    .map(({ id }) => id);
  return (["drive", "off-site"] as const).filter((place) => {
    const held = new Set(
      entry.destinations
        .filter(
          (copy) =>
            copy.place === place &&
            copy.independence === "confirmed" &&
            copy.backupAt !== undefined,
        )
        .flatMap(({ sources }) => sources),
    );
    return wanted.length > 0 && wanted.every((id) => held.has(id));
  }).length;
}

function placeWords(
  copy: RecoveryKindReceipt["destinations"][number],
  now: number,
): string {
  const place =
    copy.place === "this-server"
      ? tr("guard.backup.place.server")
      : copy.place === "drive"
        ? tr("guard.backup.place.drive")
        : copy.place === "off-site"
          ? tr("guard.backup.place.offsite")
          : tr("guard.backup.place.unknown");
  const facts = [
    copy.backupAt
      ? momentLabel(copy.backupAt, now)
      : tr("guard.backup.place.empty"),
  ];
  if (copy.state === "failed") facts.push(tr("guard.backup.place.failed"));
  if (copy.state === "overdue") facts.push(tr("guard.backup.place.overdue"));
  if (copy.state === "running") facts.push(tr("guard.backup.place.running"));
  if (copy.independence === "same-disk")
    facts.push(tr("guard.backup.place.sameDisk"));
  else if (copy.independence === "unknown")
    facts.push(tr("guard.backup.place.diskUnknown"));
  if (copy.backupAt) {
    if (copy.opener === "owner-only")
      facts.push(tr("guard.backup.opener.owner"));
    else if (copy.opener === "delivered-with-target")
      facts.push(tr("guard.backup.opener.target"));
    else if (copy.opener === "this-server")
      facts.push(tr("guard.backup.opener.server"));
    else facts.push(tr("guard.backup.opener.unknown"));
  }
  return `${place}: ${facts.join(" · ")}`;
}

export function kindRow(entry: RecoveryKindReceipt, now: number): KindRow {
  const facts: string[] = [];
  if (isBackedUp(entry)) {
    facts.push(backupWords(entry, now), testWords(entry, now));
    const versions = versionWords(entry);
    if (versions) facts.push(versions);
    const copies = independentCopies(entry);
    facts.push(
      copies === 0
        ? tr("guard.backup.copies.none")
        : tr("guard.backup.copies.count", { count: copies }),
    );
    facts.push(...entry.destinations.map((copy) => placeWords(copy, now)));
  }
  // The recovery key is left out on purpose; the part about the key says so.
  const left = entry.sources.filter(
    ({ kind, excluded }) => excluded && kind !== "owner-recovery-key",
  );
  if (left.length > 0)
    facts.push(
      tr("guard.backup.coverage.left", {
        names: listed([...new Set(left.map(({ name }) => name))]),
      }),
    );
  const folders = entry.sources
    .filter(({ excluded }) => !excluded)
    .flatMap(({ excludedPaths }) => excludedPaths);
  if (folders.length > 0)
    facts.push(
      tr("guard.backup.coverage.leftFolders", { names: listed(folders) }),
    );
  return {
    kind: entry.kind,
    label: kindLabel(entry.kind),
    tone:
      entry.coverage === "unknown"
        ? "unknown"
        : entry.coverage === "not-present"
          ? "none"
          : backupHolds(entry, now)
            ? "ok"
            : "attention",
    state: coverageWords(entry),
    facts,
  };
}

/** The kinds a person has to know are not covered, before anything else. */
export function uncovered(receipts: RecoveryReceipts): {
  missing: RecoveryKindReceipt[];
  unknown: RecoveryKindReceipt[];
} {
  return {
    missing: receipts.kinds.filter(({ coverage }) => coverage === "excluded"),
    unknown: receipts.kinds.filter(({ coverage }) => coverage === "unknown"),
  };
}

/** What is left when this server is gone: never the same as a whole local copy. */
export function hostLoss(
  receipts: RecoveryReceipts,
  now: number,
): { ready: boolean; title: string; text: string | null } {
  const backedUp = receipts.kinds.filter(isBackedUp);
  // The sealed keys only ever lie in copies elsewhere, not in the local backup.
  const local = backedUp.filter(({ kind }) => kind !== "credentials");
  const open = local.filter((entry) => !backupHolds(entry, now));
  const outside = backedUp.some(({ destinations }) =>
    destinations.some(
      ({ place, backupAt }) =>
        (place === "drive" || place === "off-site") && backupAt !== undefined,
    ),
  );
  const noCopy = outside ? null : tr("guard.backup.loss.noCopy");
  if (local.length === 0)
    return {
      ready: false,
      title: tr("guard.backup.loss.unknown"),
      text: noCopy,
    };
  if (open.length > 0)
    return {
      ready: false,
      title: tr("guard.backup.loss.localOpen", { kinds: kindList(open) }),
      text: noCopy,
    };
  if (receipts.key.state !== "verified")
    return {
      ready: false,
      title: tr("guard.backup.loss.keyUnverified"),
      text: noCopy ?? tr("guard.backup.loss.keyUnverifiedHint"),
    };
  const unsafe = backedUp.filter(
    (entry) =>
      !entry.hostLossProtected ||
      (entry.kind !== "credentials" && !backupHolds(entry, now)),
  );
  if (unsafe.length > 0)
    return {
      ready: false,
      title: tr("guard.backup.loss.notReady"),
      text:
        noCopy ?? tr("guard.backup.loss.notAll", { kinds: kindList(unsafe) }),
    };
  return {
    ready: true,
    title: tr("guard.backup.loss.ready"),
    text: tr("guard.backup.loss.readyHint"),
  };
}

export function keyWords(receipts: RecoveryReceipts, now: number): string {
  const { state, verifiedAt } = receipts.key;
  switch (state) {
    case "verified":
      return verifiedAt
        ? tr("guard.backup.key.verifiedAt", {
            when: momentLabel(verifiedAt, now),
          })
        : tr("guard.backup.key.verified");
    case "not-verified":
      return tr("guard.backup.key.unverified");
    case "replaced":
      return tr("guard.backup.key.replaced");
    case "not-configured":
      return tr("guard.backup.key.missing");
    case "unknown":
      return tr("guard.backup.key.unknown");
  }
}

/** Points a restore test read; the choice of a restore point names them. */
export function testedPoints(receipts: RecoveryReceipts | null): Set<string> {
  return new Set(
    (receipts?.kinds ?? []).flatMap(({ test }) =>
      (test.state === "verified" || test.state === "partial") && test.anchorId
        ? [test.anchorId]
        : [],
    ),
  );
}

/**
 * Whether the full included copy can go on by itself. What the last copy
 * returned in a restore is the data in use, without the older versions; it is a
 * lower bound while a photo library has no copy yet. No saving is assumed.
 */
export function capOutlook(
  cap: RemoteCopyCapSummary,
  copy: ServerBackupRemoteCopySummary | undefined,
):
  | { kind: "persistent"; active: number; short: number; drive: number }
  | { kind: "temporary" | "open"; drive: number | undefined } {
  const photos = copy?.photos_included ? (copy.photos ?? []) : [];
  const known =
    copy?.last_copy_at !== undefined && copy.size_bytes !== undefined;
  const active =
    (copy?.size_bytes ?? 0) +
    photos.reduce((sum, { size_bytes }) => sum + (size_bytes ?? 0), 0);
  const drive = Math.max(active, cap.storedBytes ?? 0) || undefined;
  if (cap.maxBytes !== undefined && active > cap.maxBytes)
    return {
      kind: "persistent",
      active,
      short: active - cap.maxBytes,
      drive: Math.max(active, cap.storedBytes ?? 0),
    };
  const whole =
    known && photos.every((library) => library.last_copy_at !== undefined);
  return {
    kind: cap.maxBytes !== undefined && whole ? "temporary" : "open",
    drive,
  };
}

/** The copy the plan includes, in one sentence. */
export function includedCopyWords(
  copy: ServerBackupRemoteCopySummary | undefined,
  now: number,
): string {
  const last = copy?.last_copy_at ? momentLabel(copy.last_copy_at, now) : null;
  switch (copy?.state) {
    case "not_included":
      return tr("guard.backup.included.none");
    case "pending":
      return tr("guard.backup.included.pending");
    case "running":
      return tr("guard.backup.included.running");
    case "present":
      return last
        ? tr("guard.backup.included.present", { when: last })
        : tr("guard.backup.included.unknown");
    case "paused":
      return last
        ? tr("guard.backup.included.pausedKept", { when: last })
        : tr("guard.backup.included.paused");
    case "ending":
      return copy.kept_until
        ? tr("guard.backup.included.ending", {
            when: formatTime(copy.kept_until),
          })
        : tr("guard.backup.included.endingUnknown");
    default:
      return tr("guard.backup.included.unknown");
  }
}
