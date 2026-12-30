// What every request stage of the Modern Homelab look reads.
import type { IncomingMessage, ServerResponse } from "node:http";
import { cookieValues } from "../move-look.js";
import {
  COPY_KEY_COOKIE,
  FAILURE_COOKIE,
  HOME_COOKIE,
  MOVED_COOKIE,
  UPDATE_COOKIE,
  type Send,
} from "./shared.js";

/** A stage returns this to hand the request to the following stage. */
export const PASS = Symbol("pass");

export function lookContext(
  backend: string,
  req: IncomingMessage,
  res: ServerResponse,
  next: () => void,
) {
  const [path = ""] = (req.url ?? "").split("?", 1);
  const send: Send = (code, body, headers = {}) => {
    res.writeHead(code, {
      "Content-Type": "application/json",
      "Cache-Control": "no-store",
      ...headers,
    });
    res.end(JSON.stringify(body));
  };
  const moved = cookieValues(req, MOVED_COOKIE);
  const failures = cookieValues(req, FAILURE_COOKIE);
  const repairFailed = failures.has("repair");
  const settingsRefused = [...failures].some((item) =>
    item.startsWith("settings"),
  );
  const failureKind: "deletion" | "backup-copy" | "stopped-change" | null =
    failures.has("deletion")
      ? "deletion"
      : failures.has("backup-copy")
        ? "backup-copy"
        : failures.has("stopped-change")
          ? "stopped-change"
          : null;
  const [home = ""] = cookieValues(req, HOME_COOKIE);
  const [copyKeyState = ""] = cookieValues(req, COPY_KEY_COOKIE);
  const [updateState = ""] = cookieValues(req, UPDATE_COOKIE);
  return {
    backend,
    req,
    res,
    next,
    path,
    send,
    moved,
    failures,
    repairFailed,
    settingsRefused,
    failureKind,
    home,
    copyKeyState,
    updateState,
  };
}

export type LookContext = ReturnType<typeof lookContext>;
