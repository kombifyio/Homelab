import { describe, expect, it } from "vite-plus/test";
import {
  WalletTransportClientError,
  encryptCapture,
  verifyCaptureKey,
  type CaptureKey,
} from "./transport";
import { concatKdf, base64urlEncode } from "./jwe";
import { createStoreSimulator } from "../testing/wallet-store-simulator";

const OWNER = "auth0|wallet-owner-fixture";

const refusal = (promise: Promise<unknown>) =>
  promise.then(
    () => undefined,
    (error: unknown) =>
      error instanceof WalletTransportClientError ? error.code : String(error),
  );

describe("wallet transport (browser side)", () => {
  it("seals a captured value only the store can open, bound to the owner, version and operation", async () => {
    const store = createStoreSimulator({ kid: "wallet-capture-2026" });
    const captureKey = await verifyCaptureKey(store.captureKey);
    const value = JSON.stringify({ username: "ada", password: "s3cr3t-✓" });
    const envelope = await encryptCapture({
      captureKey,
      ownerSubject: OWNER,
      itemVersion: "4",
      value,
    });
    const expected = {
      custodyNamespace: captureKey.custodyNamespace,
      ownerSubject: OWNER,
      vaultRef: captureKey.vaultRef,
      itemVersion: "4",
      keyGeneration: captureKey.keyGeneration,
      operation: "capture",
      operationId: envelope.operationId,
      audience: captureKey.audience,
      recipientKeyThumbprint: captureKey.thumbprint,
      expiresAt: envelope.expiresAt,
    };
    expect(store.openCapture(envelope.jwe, expected)).toBe(value);
    for (const change of [
      { ownerSubject: "auth0|someone-else" },
      { itemVersion: "5" },
      { operationId: crypto.randomUUID() },
    ])
      expect(() =>
        store.openCapture(envelope.jwe, { ...expected, ...change }),
      ).toThrow();
    expect(envelope.jwe.includes("s3cr3t")).toBe(false);
  });

  it("refuses to encrypt to a capture key whose thumbprint is not its own", async () => {
    const real = createStoreSimulator().captureKey as unknown as CaptureKey;
    const other = createStoreSimulator().captureKey as unknown as CaptureKey;
    const outcome = await refusal(
      encryptCapture({
        captureKey: { ...real, thumbprint: other.thumbprint },
        ownerSubject: OWNER,
        itemVersion: "1",
        value: "token-value",
      }),
    );
    expect(outcome).toBe("capture_key_untrusted");
  });

  it("pins the RFC 7517 appendix A thumbprint and the RFC 7518 appendix C key derivation", async () => {
    const key = await verifyCaptureKey({
      format: "kombify.wallet-capture-key.v1",
      kid: "rfc7517-a",
      keyGeneration: "1",
      publicKey: {
        kty: "EC",
        crv: "P-256",
        x: "MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4",
        y: "4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM",
      },
      thumbprint: "cn-I_WNMClehiVp51i_0VpOENW1upEerA8sEam5hn-s",
      audience: "urn:kombify:wallet-store",
      custodyNamespace: "personal",
      vaultRef: "personal",
    });
    expect(key.thumbprint).toBe("cn-I_WNMClehiVp51i_0VpOENW1upEerA8sEam5hn-s");

    // RFC 7518 appendix C: ECDH-ES with A128GCM, apu "Alice", apv "Bob".
    const shared = Uint8Array.from([
      158, 86, 217, 29, 129, 113, 53, 211, 114, 131, 66, 131, 191, 132, 38, 156,
      251, 49, 110, 163, 218, 128, 106, 72, 246, 218, 167, 121, 140, 254, 144,
      196,
    ]);
    const derived = await concatKdf(
      shared,
      "A128GCM",
      128,
      new TextEncoder().encode("Alice"),
      new TextEncoder().encode("Bob"),
    );
    expect(base64urlEncode(derived)).toBe("VqqN6vgjbSBcIijNcacQGg");
  });
});
