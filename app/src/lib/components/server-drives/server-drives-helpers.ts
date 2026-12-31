import { homeChangeRefusalText, parseApiError } from "#lib/api/errors.js";
import type {
  DrivePurpose,
  MediaFolder,
  ServerDrive,
  ServerDrivePhotos,
} from "#lib/api/server-drives.js";
import {
  formatDateTime,
  formatNumber,
  isMessageKey,
  tr,
} from "#lib/i18n.svelte.js";

export type PendingDriveAction =
  // Name and size as the owner saw them when asked.
  | {
      kind: "erase";
      id: string;
      purpose: DrivePurpose;
      name: string;
      bytes: number;
    }
  | { kind: "stop"; id: string; purpose: DrivePurpose }
  | { kind: "apps"; id: string };

export type RecoveryKeyState = "" | "missing" | "created";

// How often a running switch of the media apps is looked at again.
export const SWITCH_CHECK_MS = 10_000;
// How often the drives are looked at again while a copy is running.
export const COPY_CHECK_MS = 30_000;
// How long a copy asked for may take to show up as running.
export const COPY_START_MS = 5 * 60_000;
// An earlier state is shown while the server is asked again, which takes it
// up to two minutes; its answer is collected this often.
export const REFRESH_CHECKS = { everyMs: 3_000, rereads: 40 };

// Only choose a drive that can be used without erasing it. Preserve an
// existing library first. Size is not a measurement of free space.
export function preferredDrive(
  drives: readonly ServerDrive[],
  media: MediaFolder | null,
) {
  if (media?.change) return;
  const ready = drives.filter((drive) => drive.state === "ready");
  return (
    ready.find(
      (drive) =>
        drive.use === "media" &&
        !!media?.folder &&
        media.folder === drive.media_folder,
    ) ?? (!media?.folder ? ready.find((drive) => !drive.use) : undefined)
  );
}

export function formatDriveSize(bytes: number): string {
  const [unit, divisor] =
    bytes >= 1e12
      ? (["terabyte", 1e12] as const)
      : bytes >= 1e9
        ? (["gigabyte", 1e9] as const)
        : (["megabyte", 1e6] as const);
  return formatNumber(bytes / divisor, {
    style: "unit",
    unit,
    maximumFractionDigits: unit === "terabyte" ? 1 : 0,
  });
}

export function formatCopyWhen(value?: string): string {
  return value && Number.isFinite(Date.parse(value))
    ? formatDateTime(value)
    : "";
}

export function productName(app: string): string {
  return app.charAt(0).toUpperCase() + app.slice(1);
}

export function photoLine(photos: ServerDrivePhotos): string {
  const app = productName(photos.app);
  // Photos inside the backup itself have no place of their own.
  const place =
    photos.place === "drive"
      ? "Drive"
      : photos.place === "server"
        ? "Server"
        : "Backup";
  switch (photos.state) {
    case "safe":
      return tr(`drives.photos.safe${place}`, { app });
    case "older":
      return tr(
        `drives.photos.older${place === "Drive" ? "Drive" : "Server"}`,
        { app },
      );
    case "needs_drive":
      return tr("drives.photos.needsDrive", { app });
    case "failed":
      return tr("drives.photos.failed", { app });
    default:
      return tr("drives.photos.waiting", { app });
  }
}

// The media folder is another drive listed here.
export function onAnotherDrive(
  drive: ServerDrive,
  drives: readonly ServerDrive[],
  media: MediaFolder | null,
): boolean {
  return drives.some(
    (other) =>
      other.id !== drive.id &&
      !!other.media_folder &&
      other.media_folder === media?.folder,
  );
}

// The apps read another folder than this drive's.
export function otherFolder(
  drive: ServerDrive,
  media: MediaFolder | null,
): boolean {
  return !!media?.folder && media.folder !== drive.media_folder;
}

// Which sentence about the apps belongs under a media drive.
export function appsState(
  drive: ServerDrive,
  drives: readonly ServerDrive[],
  media: MediaFolder | null,
  stackId: string,
  hasApps: boolean,
) {
  if (!media) return stackId ? "" : "noHomelab";
  const onDrive = !!drive.media_folder && media.folder === drive.media_folder;
  if (!hasApps) return onDrive ? "later" : "laterNotYet";
  if (!onDrive && onAnotherDrive(drive, drives, media)) return "notYet";
  if (media.change === "applying")
    return onDrive ? "switching" : "switchingBack";
  if (media.change === "failed") return onDrive ? "failed" : "failedBack";
  if (drive.state !== "ready") return "";
  return onDrive ? "reading" : "notYet";
}

// Installed media apps change with the drive, and that changes the homelab.
// A drive for the backup never does, and finishing or taking back a change
// that failed half-way needs no plan.
export function appsRefused(
  asking: PendingDriveAction,
  drive: ServerDrive,
  media: MediaFolder | null,
  hasApps: boolean,
  refused: string | null | undefined,
): boolean {
  if (!refused || !hasApps) return false;
  if (asking.kind === "apps") return true;
  if (asking.purpose !== "media") return false;
  if (asking.kind === "erase") return true;
  if (media?.change === "failed") return refused === "owner_decides";
  return media?.folder === drive.media_folder;
}

export function reasonCode(error: unknown): string | undefined {
  const details = parseApiError(error).details as
    { reason_code?: string } | undefined;
  return details?.reason_code;
}

export function driveName(name: string): string {
  return name.trim() || tr("drives.unnamed");
}

export function driveProblemText(code: string): string {
  const key = `drives.problem.${code}`;
  return isMessageKey(key) ? tr(key) : tr("drives.problem.other");
}

export function driveUnusableReason(code?: string): string {
  const key = `drives.unusable.${code ?? "other"}`;
  return isMessageKey(key) ? tr(key) : tr("drives.unusable.other");
}

export function failureText(error: unknown): string {
  const refused = homeChangeRefusalText(error);
  if (refused) return refused;
  return driveProblemText(reasonCode(error) ?? "other");
}

export function confirmText(
  asking: PendingDriveAction,
  drive: ServerDrive,
  media: MediaFolder | null,
  hasApps: boolean,
  apps: string,
): string {
  if (asking.kind === "erase") {
    return tr("drives.confirmErase", {
      name: driveName(asking.name),
      size: formatDriveSize(asking.bytes),
    });
  }
  const values = { name: driveName(drive.name), apps };
  if (asking.kind === "apps") {
    return tr("drives.confirmApps", {
      ...values,
      size: formatDriveSize(drive.size_bytes),
    });
  }
  return asking.purpose === "media" &&
    hasApps &&
    media?.folder === drive.media_folder
    ? tr("drives.confirmStopApps", values)
    : tr("drives.confirmStop", values);
}
