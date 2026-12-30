import { describe, expect, it } from "vite-plus/test";
import {
  WalletTransportClientError,
  encryptCapture,
  verifyCaptureKey,
  type CaptureKey,
} from "./transport";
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
});
