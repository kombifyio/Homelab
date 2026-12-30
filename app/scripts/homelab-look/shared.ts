// Cookies, server ids, time and request helpers of the Modern Homelab look.
import type { IncomingMessage } from "node:http";

export const MOVED_COOKIE = "homelab_look_moved";
export const RECOVERY_COOKIE = "homelab_look_recovery";
export const FAILURE_COOKIE = "homelab_look_failure";
export const HOME_COOKIE = "homelab_look_home";
export const COPY_KEY_COOKIE = "homelab_look_copy_key";
export const RESTART_COOKIE = "homelab_look_restart";
export const ADOPTION_COOKIE = "homelab_look_adoption";
export const UPDATE_COOKIE = "homelab_look_update";

export const DATABASE_COOKIE = "homelab_look_database";

export const HOME = "look-home";
export const CLOUD = "look-cloud";

export type ServerId = typeof HOME | typeof CLOUD;

export const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
export const MINUTE = 60_000;
export const HOUR = 60 * MINUTE;
export const DAY = 24 * HOUR;

export type Send = (
  code: number,
  body: unknown,
  headers?: Record<string, string>,
) => void;

export function readBody(req: IncomingMessage): Promise<unknown> {
  return new Promise((resolve) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => chunks.push(chunk));
    req.on("end", () => {
      try {
        resolve(JSON.parse(Buffer.concat(chunks).toString("utf8")));
      } catch {
        resolve(null);
      }
    });
    req.on("error", () => resolve(null));
  });
}
