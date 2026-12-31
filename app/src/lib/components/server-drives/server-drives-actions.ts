import {
  changeServerDrive,
  setMediaFolder,
  type DrivePurpose,
  type MediaFolder,
  type ServerDrive,
  type ServerDriveAction,
  type ServerDriveCopy,
} from "#lib/api/server-drives.js";
import {
  failureText,
  onAnotherDrive,
  otherFolder,
  type PendingDriveAction,
} from "./server-drives-helpers.js";

export interface ServerDriveActionContext {
  getServerId: () => string;
  getStackId: () => string;
  getBusy: () => boolean;
  setBusy: (value: boolean) => void;
  getActionError: () => string;
  setActionError: (value: string) => void;
  setActionDrive: (value: string) => void;
  getPending: () => PendingDriveAction | null;
  setPending: (value: PendingDriveAction | null) => void;
  getMedia: () => MediaFolder | null;
  setMedia: (value: MediaFolder | null) => void;
  getDrives: () => readonly ServerDrive[];
  getCopy: () => ServerDriveCopy | undefined;
  getHasApps: () => boolean;
  markCopyAsked: (before: string) => void;
  setReleaseAfter: (driveId: string) => void;
  refresh: () => void;
}

export function createServerDriveActions(ctx: ServerDriveActionContext) {
  // Points the media apps at a drive folder, or back with an empty folder.
  async function switchApps(folder: string, replace: boolean) {
    const stackId = ctx.getStackId();
    if (!stackId) return;
    const server = ctx.getServerId();
    const next = await setMediaFolder(stackId, folder, replace);
    if (server === ctx.getServerId() && stackId === ctx.getStackId())
      ctx.setMedia(next);
  }

  async function runSwitch(driveId: string, folder: string, replace: boolean) {
    if (ctx.getBusy()) return;
    ctx.setBusy(true);
    ctx.setActionDrive(driveId);
    ctx.setActionError("");
    try {
      await switchApps(folder, replace);
      ctx.setPending(null);
    } catch (error) {
      ctx.setActionError(failureText(error));
    } finally {
      ctx.setBusy(false);
    }
  }

  // keepApps leaves the apps alone, for a drive they already point at.
  async function change(
    action: ServerDriveAction,
    replace = false,
    keepApps = false,
  ) {
    if (ctx.getBusy()) return;
    ctx.setBusy(true);
    ctx.setActionError("");
    const drives = ctx.getDrives();
    ctx.setActionDrive(
      action.action === "copy_now"
        ? ""
        : (action.drive_id ??
            drives.find((drive) => drive.use === action.purpose)?.id ??
            ""),
    );
    const server = ctx.getServerId();
    const stackId = ctx.getStackId();
    const startsCopy =
      action.action === "copy_now" ||
      (action.action === "use" && action.purpose === "backup");
    const before = ctx.getCopy()?.last_attempt_at ?? "";
    try {
      const result = await changeServerDrive(server, action);
      if (server !== ctx.getServerId() || stackId !== ctx.getStackId()) return;
      ctx.setPending(null);
      if (startsCopy) {
        ctx.markCopyAsked(before);
      }
      try {
        // Apps only move after their confirmation; without any, the choice
        // is remembered. While they are unknown the row offers it later.
        if (
          !keepApps &&
          action.action === "use" &&
          result.media_folder &&
          ctx.getMedia() &&
          (replace || !ctx.getHasApps())
        ) {
          await switchApps(result.media_folder, replace);
        }
      } finally {
        ctx.refresh();
      }
    } catch (error) {
      if (server !== ctx.getServerId() || stackId !== ctx.getStackId()) return;
      ctx.setActionError(failureText(error));
    } finally {
      ctx.setBusy(false);
    }
  }

  // Releases a media drive: the apps switch back first, also when an earlier
  // switch back did not work.
  async function stopMedia(drive: ServerDrive) {
    const media = ctx.getMedia();
    if (
      media &&
      (media.folder === drive.media_folder ||
        (media.change === "failed" &&
          !onAnotherDrive(drive, ctx.getDrives(), media)))
    ) {
      await runSwitch(drive.id, "", false);
      if (ctx.getActionError()) return;
      if (ctx.getMedia()?.change === "applying") {
        ctx.setReleaseAfter(drive.id);
        return;
      }
    }
    await change({ action: "stop", purpose: "media", drive_id: drive.id });
  }

  function choose(drive: ServerDrive, purpose: DrivePurpose) {
    ctx.setActionError("");
    if (drive.state === "blank") {
      ctx.setPending({
        kind: "erase",
        id: drive.id,
        purpose,
        name: drive.name,
        bytes: drive.size_bytes,
      });
      return;
    }
    if (
      purpose === "media" &&
      (ctx.getHasApps() || otherFolder(drive, ctx.getMedia()))
    ) {
      ctx.setPending({ kind: "apps", id: drive.id });
      return;
    }
    ctx.setPending(null);
    void change({ action: "use", drive_id: drive.id, purpose });
  }

  function confirmPending(drive: ServerDrive) {
    const pending = ctx.getPending();
    if (!pending || pending.id !== drive.id || ctx.getBusy()) return;
    if (pending.kind === "erase") {
      if (
        drive.state !== "blank" ||
        drive.use ||
        pending.name !== drive.name ||
        pending.bytes !== drive.size_bytes ||
        !(pending.bytes > 0)
      ) {
        ctx.setPending(null);
        ctx.refresh();
        return;
      }
      void change(
        {
          action: "use",
          drive_id: drive.id,
          purpose: pending.purpose,
          erase: true,
          confirm_name: pending.name,
          confirm_size_bytes: pending.bytes,
        },
        false,
        true, // Formatting never consents to switching an app's library.
      );
      return;
    }
    if (pending.kind === "apps") {
      if (drive.state !== "ready" || !ctx.getMedia() || ctx.getMedia()?.change)
        return;
      // A drive already set up only needs the apps switched.
      if (drive.use === "media" && drive.media_folder) {
        void runSwitch(drive.id, drive.media_folder, true);
      } else {
        void change(
          { action: "use", drive_id: drive.id, purpose: "media" },
          true,
        );
      }
      return;
    }
    if (pending.purpose === "media") {
      void stopMedia(drive);
    } else {
      void change({ action: "stop", purpose: "backup" });
    }
  }

  return {
    change,
    choose,
    confirmPending,
    runSwitch,
    stopMedia,
  };
}
