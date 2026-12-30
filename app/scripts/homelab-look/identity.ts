// People, devices and the owner's recovery.
import type { IncomingMessage } from "node:http";
import type {
  HomelabIdentityStatus,
  HomelabOwnerActivation,
} from "../../src/lib/api/homelabIdentity.js";
import { cookieValues } from "../move-look.js";
import { RECOVERY_COOKIE, readBody, type Send } from "./shared.js";

// ---------------------------------------------------------------------------
// People and devices
// ---------------------------------------------------------------------------

/**
 * The household as the homelab's sign-in reports it. The model carries no
 * owner/admin/member role beyond the owner row, so "all apps" stands for the
 * admin; "suspended" is a status the model shows as reported.
 */
function recoveryState(
  state: Set<string>,
  serverId?: string,
): Pick<HomelabOwnerActivation, "recovery_ready" | "recovery"> {
  const confirmed = state.has("confirmed");
  const earlier = state.has("acknowledge");
  const write = state.has("write");
  return {
    recovery_ready: confirmed || earlier,
    recovery: {
      action: confirmed
        ? undefined
        : earlier
          ? "acknowledge"
          : write
            ? "write"
            : "setup",
      acknowledged: confirmed || write,
      verified: confirmed || write,
      off_server_copy: false,
      copies_need_former_key: state.has("former-key"),
      server_id: serverId,
    },
  };
}

/** Seals an invented key and code the way StackKits does on the server. */
async function sealRecovery(envelopeKey: string) {
  const { subtle } = globalThis.crypto;
  const curve = { name: "ECDH", namedCurve: "P-256" };
  const recipient = Buffer.from(envelopeKey, "base64url");
  const pair = await subtle.generateKey(curve, true, ["deriveBits"]);
  const sender = Buffer.from(await subtle.exportKey("raw", pair.publicKey));
  const shared = await subtle.deriveBits(
    {
      name: "ECDH",
      public: await subtle.importKey("raw", recipient, curve, false, []),
    },
    pair.privateKey,
    256,
  );
  const schema = "stackkit.recovery-envelope/v1";
  const setupId = `sha256:${"0".repeat(64)}`;
  const nonce = globalThis.crypto.getRandomValues(new Uint8Array(12));
  const sealed = await subtle.encrypt(
    {
      name: "AES-GCM",
      iv: nonce,
      additionalData: Buffer.from(`${schema}\n${setupId}`),
    },
    await subtle.deriveKey(
      {
        name: "HKDF",
        hash: "SHA-256",
        salt: Buffer.concat([sender, recipient]),
        info: Buffer.from(schema),
      },
      await subtle.importKey("raw", shared, "HKDF", false, ["deriveKey"]),
      { name: "AES-GCM", length: 256 },
      false,
      ["encrypt"],
    ),
    Buffer.from(
      JSON.stringify({
        recoveryKey: `EXAMPLE-KEY-${"LOOKONLY".repeat(8)}`,
        recoveryCode: "LOOK-ONLY-CODE-NOTR-EALX-ABCD",
        confirmation: "look".repeat(10) + "abc",
      }),
    ),
  );
  return {
    schema,
    algorithm: "ECDH-P256+HKDF-SHA256+A256GCM",
    setup_id: setupId,
    ephemeral_key: sender.toString("base64url"),
    nonce: Buffer.from(nonce).toString("base64url"),
    ciphertext: Buffer.from(sealed).toString("base64url"),
  };
}

export async function recoveryPost(
  step: string,
  req: IncomingMessage,
  send: Send,
) {
  const body = (await readBody(req)) as Record<string, unknown> | null;
  if (cookieValues(req, RECOVERY_COOKIE).has("step-up")) {
    return send(403, {
      error: {
        code: "FORBIDDEN",
        message: "Recovery needs a fresh multi-factor sign-in",
        details: { reason_code: "recovery_step_up_required" },
      },
    });
  }
  // As on the server: a setup names its attempt, and only the page that opened
  // the envelope can send back the confirmation.
  const sealed = Boolean(body?.setup_id ?? body?.confirmation);
  if (
    (step === "setup" && !/^[\w-]{22,64}$/.test(String(body?.attempt_id))) ||
    (step === "acknowledge" &&
      !cookieValues(req, RECOVERY_COOKIE).has("acknowledge") &&
      !(sealed && body?.confirmation === "look".repeat(10) + "abc"))
  ) {
    return send(409, {
      error: { code: "CONFLICT", message: "Recovery was refused" },
    });
  }
  if (step === "setup") {
    return send(200, {
      data: { envelope: await sealRecovery(String(body?.envelope_key)) },
    });
  }
  return send(
    200,
    { data: {} },
    { "Set-Cookie": `${RECOVERY_COOKIE}=confirmed; Path=/; SameSite=Lax` },
  );
}

export function identity(
  recovery: Set<string>,
  serverId?: string,
): HomelabIdentityStatus {
  return {
    owner: {
      status: "active",
      origin: "https://id.home.example.com",
      owner_device_ready: true,
      ...recoveryState(recovery, serverId),
      remote_reach: "connected",
    },
    household: {
      members: [
        {
          username: "alex",
          display_name: "Alex Example",
          email: "alex@example.com",
          status: "active",
          apps: null,
          all_apps: true,
        },
        {
          username: "sam",
          display_name: "Sam Example",
          email: "sam@example.com",
          status: "active",
          apps: ["photos", "files", "media"],
        },
        {
          username: "robin",
          display_name: "Robin Example",
          email: "robin@example.com",
          status: "pending",
          apps: ["photos"],
        },
        {
          username: "kai",
          display_name: "Kai Example",
          email: "kai@example.com",
          status: "suspended",
          apps: [],
        },
      ],
    },
  };
}
