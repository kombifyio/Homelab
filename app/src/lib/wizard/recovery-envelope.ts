import type { RecoveryEnvelope } from "#lib/api/homelabIdentity.js";

/**
 * The homelab's recovery key and code reach this browser sealed
 * (`stackkit.recovery-envelope/v1`). The private half of the key pair is not
 * extractable and lives only in the page that asked, so a reload ends it.
 */
const SCHEMA = "stackkit.recovery-envelope/v1";
const ALGORITHM = "ECDH-P256+HKDF-SHA256+A256GCM";
const CURVE = { name: "ECDH", namedCurve: "P-256" };

export interface RecoverySecrets {
  recoveryKey: string;
  recoveryCode: string;
  /** Proves to the server that this page could read the two above. */
  confirmation: string;
}
export interface RecoveryEnvelopeKey {
  publicKey: string;
  /** Names this one setup; the server takes it once. */
  attemptId: string;
  open(envelope: RecoveryEnvelope): Promise<RecoverySecrets>;
}

/** WebCrypto exists only on https and on this computer itself. */
export function canOpenRecoveryEnvelope(): boolean {
  return Boolean(globalThis.crypto?.subtle);
}

const encode = (bytes: Uint8Array) =>
  btoa(String.fromCharCode(...bytes))
    .replaceAll("+", "-")
    .replaceAll("/", "_")
    .replaceAll("=", "");
const decode = (value: string) =>
  Uint8Array.from(
    atob(value.replaceAll("-", "+").replaceAll("_", "/")),
    (char) => char.charCodeAt(0),
  );

export async function createRecoveryEnvelopeKey(): Promise<RecoveryEnvelopeKey> {
  const pair = await crypto.subtle.generateKey(CURVE, false, ["deriveBits"]);
  const own = new Uint8Array(
    await crypto.subtle.exportKey("raw", pair.publicKey),
  );
  return {
    publicKey: encode(own),
    attemptId: encode(crypto.getRandomValues(new Uint8Array(24))),
    async open(envelope) {
      if (envelope.schema !== SCHEMA || envelope.algorithm !== ALGORITHM)
        throw new Error("unsupported recovery envelope");
      const sender = decode(envelope.ephemeral_key);
      const shared = await crypto.subtle.deriveBits(
        {
          name: "ECDH",
          public: await crypto.subtle.importKey("raw", sender, CURVE, false, []),
        },
        pair.privateKey,
        256,
      );
      const text = new TextEncoder();
      const key = await crypto.subtle.deriveKey(
        {
          name: "HKDF",
          hash: "SHA-256",
          salt: new Uint8Array([...sender, ...own]),
          info: text.encode(SCHEMA),
        },
        await crypto.subtle.importKey("raw", shared, "HKDF", false, [
          "deriveKey",
        ]),
        { name: "AES-GCM", length: 256 },
        false,
        ["decrypt"],
      );
      const plain = await crypto.subtle.decrypt(
        {
          name: "AES-GCM",
          iv: decode(envelope.nonce),
          additionalData: text.encode(`${SCHEMA}\n${envelope.setup_id}`),
        },
        key,
        decode(envelope.ciphertext),
      );
      const secrets = JSON.parse(new TextDecoder().decode(plain));
      if (!secrets.recoveryKey || !secrets.recoveryCode || !secrets.confirmation)
        throw new Error("incomplete recovery envelope");
      return secrets;
    },
  };
}
