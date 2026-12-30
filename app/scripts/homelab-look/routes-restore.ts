// The restore of a home and the key of the copies.
import { STACK } from "../move-look.js";
import { copyKey, copyKeyPost, modernCopyKey } from "./copy-key.js";
import { homeRestore } from "./home-restore.js";
import { CLOUD, COPY_KEY_COOKIE, DAY, ago } from "./shared.js";
import { PASS, type LookContext } from "./context.js";

export function restoreRoutes(context: LookContext) {
  const { req, path, send, home, copyKeyState } = context;
  if (path === `/api/v1/stacks/${STACK}/home-restore`) {
    if (!home) {
      return send(409, {
        error: {
          code: "CONFLICT",
          message:
            "This Homelab does not offer to restore a home from its copy",
          details: { reason_code: "restore_unavailable" },
        },
      });
    }
    return req.method === "GET"
      ? send(200, { data: homeRestore(home) })
      : send(409, {
          error: {
            code: "conflict",
            message: "This copy is no longer the newest",
            details: { reason_code: "copy_changed" },
          },
        });
  }
  if (home && req.method === "POST" && /\/(start|deploy)$/.test(path)) {
    return home.endsWith("-stopped")
      ? send(502, {
          error: {
            code: "PROVIDER_UNAVAILABLE",
            message: "No server available",
          },
        })
      : send(202, { data: {} });
  }

  const copyKeyPath = `/api/v1/stacks/${STACK}/copy-key`;
  const copyKeyAccess = path === `${copyKeyPath}/access`;
  const copyKeyServer =
    new URL(req.url ?? "/", "http://look.invalid").searchParams
      .get("server_id")
      ?.trim() ?? "";
  if (req.method === "GET" && path === copyKeyPath) {
    if (copyKeyState) return send(200, { data: copyKey(copyKeyState) });
    const modern = modernCopyKey(copyKeyServer);
    return modern
      ? send(200, { data: modern })
      : send(404, {
          error: {
            code: "NOT_FOUND",
            message: "Server not found in this homelab",
            details: { reason_code: "server_not_found" },
          },
        });
  }
  if (req.method === "POST" && (path === copyKeyPath || copyKeyAccess)) {
    if (copyKeyState)
      return void copyKeyPost(copyKeyAccess, copyKeyState, req, send);
    if (!copyKeyAccess) {
      return send(409, {
        error: {
          code: "CONFLICT",
          message: "The key of the copies cannot be handled now",
          details: { reason_code: "own_hardware" },
        },
      });
    }
    if (!modernCopyKey(copyKeyServer)) {
      return send(404, {
        error: {
          code: "NOT_FOUND",
          message: "Server not found in this homelab",
          details: { reason_code: "server_not_found" },
        },
      });
    }
    return send(201, {
      data: {
        target: {
          endpoint: "https://look.invalid",
          bucket: copyKeyServer === CLOUD ? "look-cloud" : "look-home",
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
  if (req.method === "DELETE" && copyKeyAccess) {
    if (copyKeyState) {
      return send(
        200,
        { data: copyKey("owner") },
        {
          "Set-Cookie": `${COPY_KEY_COOKIE}=owner; Path=/; SameSite=Lax`,
        },
      );
    }
    const modern = modernCopyKey(copyKeyServer);
    return modern
      ? send(200, { data: modern })
      : send(404, {
          error: {
            code: "NOT_FOUND",
            message: "Server not found in this homelab",
            details: { reason_code: "server_not_found" },
          },
        });
  }
  return PASS;
}
