// Connected drives of the look's servers (terminal-look.ts). "look-guard" keeps
// its second copy on one drive, with an empty drive and one with files beside
// it, and its media apps read their own folder; "look-guard-off" has its backup
// drive unplugged; "look-guard-switched" has only drives it cannot use;
// "look-guard-read" can only read its media drive; "look-guard-key" has a copy
// that no recovery key opens yet; the owner of "look-guard-made" has the key,
// but its copy is older, and its other two drives are refused. What the page
// does changes the answer until the loop stops. Never part of a build.
import type { MediaFolder, ServerDrives } from "../src/lib/api/server-drives";

const COPIED = "2026-12-16T03:12:00Z";
const mediaRoot = "/srv/kombify/drives/";

const servers: Record<string, ServerDrives> = {
  "look-guard": {
    server_id: "look-guard",
    support: "available",
    drives: [
      {
        id: "5f0c-look-backup",
        state: "ready",
        name: "Samsung T7",
        size_bytes: 1_000_204_886_016,
        use: "backup",
      },
      {
        id: "/dev/sdc",
        state: "blank",
        name: "WD Elements",
        size_bytes: 4_000_752_599_040,
      },
      {
        id: "81b2-look-files",
        state: "ready",
        name: "SanDisk Extreme",
        size_bytes: 2_000_398_934_016,
      },
    ],
    copy: {
      state: "current",
      connected: true,
      drive_name: "Samsung T7",
      last_copy_at: COPIED,
      last_attempt_at: COPIED,
      recoverable: true,
    },
    photos: [{ app: "immich", state: "safe", place: "drive" }],
  },
  "look-guard-off": {
    server_id: "look-guard-off",
    support: "available",
    drives: [],
    copy: {
      state: "not-connected",
      connected: false,
      drive_name: "Samsung T7",
      last_copy_at: COPIED,
      last_attempt_at: COPIED,
      recoverable: true,
    },
  },
  "look-guard-switched": {
    server_id: "look-guard-switched",
    support: "available",
    drives: [
      {
        id: "/dev/sdb1",
        state: "unusable",
        name: "Samsung T7",
        size_bytes: 1_000_204_886_016,
        reason_code: "duplicate",
      },
      {
        id: "7A3C-look-driver",
        state: "unusable",
        name: "SanDisk Extreme",
        size_bytes: 2_000_398_934_016,
        reason_code: "missing_driver",
      },
      {
        id: "/dev/sdd",
        state: "unusable",
        name: "Kingston DataTraveler",
        size_bytes: 2_004_877_312,
        reason_code: "too_small",
      },
    ],
    copy: { state: "not-selected", connected: false },
  },
  "look-guard-read": {
    server_id: "look-guard-read",
    support: "available",
    drives: [
      {
        id: "3B1D-look-windows",
        state: "unusable",
        name: "Seagate Expansion",
        size_bytes: 4_000_752_599_040,
        reason_code: "not_closed",
        use: "media",
        media_folder: `${mediaRoot}3b1d-look-windows`,
      },
    ],
    copy: { state: "not-selected", connected: false },
  },
  "look-guard-key": {
    server_id: "look-guard-key",
    support: "available",
    drives: [
      {
        id: "7e1d-look-key",
        state: "ready",
        name: "Samsung T7",
        size_bytes: 1_000_204_886_016,
        use: "backup",
      },
    ],
    copy: {
      state: "current",
      connected: true,
      drive_name: "Samsung T7",
      last_copy_at: COPIED,
      last_attempt_at: COPIED,
      recoverable: false,
    },
  },
  "look-guard-made": {
    server_id: "look-guard-made",
    support: "available",
    drives: [
      {
        id: "44D1-look-open",
        state: "ready",
        name: "Seagate Expansion",
        size_bytes: 5_000_981_078_016,
      },
      {
        id: "9C2E-look-driver",
        state: "ready",
        name: "SanDisk Extreme",
        size_bytes: 2_000_398_934_016,
      },
      {
        id: "3b9a-look-made",
        state: "ready",
        name: "Samsung T7",
        size_bytes: 1_000_204_886_016,
        use: "backup",
      },
    ],
    copy: {
      state: "current",
      connected: true,
      drive_name: "Samsung T7",
      last_copy_at: COPIED,
      last_attempt_at: COPIED,
      recoverable: false,
    },
  },
  "look-leased": {
    server_id: "look-leased",
    support: "not_applicable",
    drives: [],
  },
};
/** Why the server refuses to use a drive, by drive. */
export const driveRefusals: Record<string, string> = {
  "44D1-look-open": "drive_not_closed",
  "9C2E-look-driver": "drive_driver_missing",
};
const media: MediaFolder = { folder: "", apps: ["jellyfin", "navidrome"] };

/** The answer to a drives or media folder request, or null. */
export function drivesLook(
  path: string,
  request?: Record<string, unknown>,
): unknown {
  if (path === "/api/v1/stacks/look-stack/media-folder") {
    if (request) media.folder = String(request.folder ?? "");
    return media;
  }
  const id = /^\/api\/v1\/servers\/(look-[a-z-]+)\/drives$/.exec(path)?.[1];
  const server = servers[id ?? ""];
  if (!server || !request) return server ?? null;
  const drive = server.drives.find(
    (one) =>
      one.id === request.drive_id ||
      (!request.drive_id && one.use === request.purpose),
  );
  if (request.action === "stop") {
    if (request.purpose === "backup") {
      server.copy = { state: "not-selected", connected: false };
    }
    delete drive?.use;
    delete drive?.media_folder;
  } else if (request.action === "use" && drive) {
    drive.state = "ready";
    drive.use = request.purpose === "media" ? "media" : "backup";
    if (drive.use === "media") {
      drive.media_folder = mediaRoot + drive.id.replace("/dev/", "");
    } else {
      server.copy = {
        state: "waiting-for-first-copy",
        connected: true,
        drive_name: drive.name,
        running: true,
      };
    }
  } else if (server.copy) {
    server.copy.running = true;
  }
  return {
    server_id: server.server_id,
    action: request.action,
    media_folder: drive?.media_folder,
  };
}
