// Who holds the key to the backup in another location.
import type { IncomingMessage } from "node:http";
import type { CopyKey } from "../../src/lib/api/copyKey.js";
import {
  CLOUD,
  COPY_KEY_COOKIE,
  DAY,
  HOME,
  HOUR,
  ago,
  readBody,
  type Send,
} from "./shared.js";

export const COPY_KEY_STATES = [
  "kombify",
  "recovery",
  "old",
  "to-owner",
  "failed",
  "owner",
  "owner-access",
  "former-key",
  "earlier",
  "first-copy",
  "to-kombify",
  "step-up",
  "step-up-file",
];

export function modernCopyKey(serverId: string): CopyKey | null {
  if (serverId && serverId !== HOME && serverId !== CLOUD) return null;
  const cloud = serverId === CLOUD;
  return {
    holder: "owner",
    can_change: false,
    reason_code: "own_hardware",
    former_copies_remain: false,
    copy_at: ago((cloud ? 7 : 5) * HOUR),
    own_access: true,
  };
}

export function copyKey(state: string): CopyKey {
  const holder = [
    "owner",
    "owner-access",
    "former-key",
    "earlier",
    "to-kombify",
    "step-up-file",
  ].includes(state)
    ? "owner"
    : "kombify";
  const next = holder === "owner" ? "kombify" : "owner";
  const night = new Date(Date.now() + DAY);
  night.setUTCHours(2, 10, 0, 0);
  const refused: Record<string, string> = {
    old: "stackkits_too_old",
    "first-copy": "first_copy_pending",
    earlier: "first_copy_pending",
  };
  return {
    holder,
    can_change: !refused[state],
    ...(refused[state] ? { reason_code: refused[state] } : {}),
    ...(["to-owner", "failed", "to-kombify"].includes(state)
      ? {
          change: {
            holder: next,
            since: ago(2 * HOUR),
            running: false,
            next_copy_at: night.toISOString(),
            ...(state === "failed" ? { problem_code: "copy_failed" } : {}),
          },
        }
      : {}),
    former_copies_remain: state === "owner",
    ...(refused[state] && state !== "old" ? {} : { copy_at: ago(9 * HOUR) }),
    own_access: holder === "owner" && state !== "earlier",
    ...(state === "owner-access" ? { own_access_until: ago(-6 * DAY) } : {}),
    ...(state === "earlier"
      ? {
          earlier: { copy_at: ago(2 * DAY), kept_until: ago(-29 * DAY) },
        }
      : {}),
  };
}

export async function copyKeyPost(
  access: boolean,
  state: string,
  req: IncomingMessage,
  send: Send,
) {
  const body = (await readBody(req)) as { holder?: unknown } | null;
  if (state.startsWith("step-up")) {
    return send(403, {
      error: {
        code: "FORBIDDEN",
        message: "The key of the copies needs a fresh multi-factor sign-in",
        details: { reason_code: "copy_key_step_up_required" },
      },
    });
  }
  if (access) {
    return send(201, {
      data: {
        target: {
          endpoint: "https://look.invalid",
          bucket: "look",
          prefix: "",
          region: "auto",
          accessKeyId: "look",
          secretAccessKey: "look",
          passphrase: "",
        },
        expires_at: ago(-7 * DAY),
      },
    });
  }
  const { holder, change } = copyKey(state);
  const next = change ? holder : `to-${String(body?.holder)}`;
  return send(
    202,
    { data: copyKey(next) },
    { "Set-Cookie": `${COPY_KEY_COOKIE}=${next}; Path=/; SameSite=Lax` },
  );
}
