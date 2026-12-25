import { fetchApi } from "./client";
import type { DatedAnswer } from "./current-answer";

export type DrivePurpose = "backup" | "media";
export type DriveSupport =
  | "available"
  | "update_required"
  | "offline"
  | "not_applicable";

export interface ServerDrive {
  id: string;
  state: "ready" | "blank" | "unusable" | "unplugged" | "closed";
  reason_code?: string;
  name: string;
  size_bytes: number;
  use?: DrivePurpose;
  media_folder?: string;
}

export interface ServerDriveCopy {
  state:
    | "not-selected"
    | "waiting-for-first-copy"
    | "current"
    | "not-connected"
    | "outdated"
    | "failed";
  connected: boolean;
  drive_name?: string;
  last_copy_at?: string;
  last_attempt_at?: string;
  free_bytes?: number;
  recoverable?: boolean;
  failure_code?: string;
  running?: boolean;
}

export interface ServerDrivePhotos {
  app: string;
  state: "safe" | "older" | "waiting" | "needs_drive" | "failed";
  place?: "drive" | "server";
  completed_at?: string;
}

export interface MediaFolder {
  folder: string;
  apps: string[];
  change?: "applying" | "failed";
}

export interface ServerDrives extends DatedAnswer {
  server_id: string;
  support: DriveSupport;
  drives: ServerDrive[];
  copy?: ServerDriveCopy;
  photos?: ServerDrivePhotos[];
}

export type ServerDriveAction =
  | {
      action: "use";
      drive_id: string;
      purpose: DrivePurpose;
      erase?: boolean;
      confirm_name?: string;
      confirm_size_bytes?: number;
    }
  | { action: "copy_now" }
  | { action: "stop"; purpose: DrivePurpose; drive_id?: string };

function path(serverId: string): string {
  return `/api/v1/servers/${encodeURIComponent(serverId)}/drives`;
}

// The server itself is asked, so both calls wait longer than a stored read.
export async function getServerDrives(serverId: string): Promise<ServerDrives> {
  const report = (
    await fetchApi<ServerDrives>(path(serverId), { timeoutMs: 150_000 })
  ).data;
  if (!report || !Array.isArray(report.drives)) {
    throw new Error("Invalid drive report");
  }
  return report;
}

export async function changeServerDrive(
  serverId: string,
  change: ServerDriveAction,
): Promise<{ media_folder?: string }> {
  const result = await fetchApi<{ media_folder?: string }>(path(serverId), {
    method: "POST",
    body: JSON.stringify({ ...change, owner_approved: true }),
    timeoutMs: 720_000,
  });
  return result.data ?? {};
}

function mediaPath(stackId: string): string {
  return `/api/v1/stacks/${encodeURIComponent(stackId)}/media-folder`;
}

export async function getMediaFolder(stackId: string): Promise<MediaFolder> {
  const state = (await fetchApi<MediaFolder>(mediaPath(stackId))).data;
  if (!state || !Array.isArray(state.apps)) {
    throw new Error("Invalid media folder");
  }
  return state;
}

// An empty folder stops the use of the drive. The server is asked to plan the
// change before it is accepted, so this waits as long as a drive change.
export async function setMediaFolder(
  stackId: string,
  folder: string,
  replaceFolder: boolean,
): Promise<MediaFolder> {
  const state = (
    await fetchApi<MediaFolder>(mediaPath(stackId), {
      method: "POST",
      body: JSON.stringify({
        folder,
        replace_folder: replaceFolder,
        owner_approved: true,
      }),
      timeoutMs: 720_000,
    })
  ).data;
  if (!state || !Array.isArray(state.apps)) {
    throw new Error("Invalid media folder");
  }
  return state;
}
