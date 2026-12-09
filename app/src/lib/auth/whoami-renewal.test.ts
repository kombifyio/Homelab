// @vitest-environment jsdom

import {
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from "vite-plus/test";
import {
  getV2WhoAmI,
  isV2WhoAmINoSession,
  probeV2WhoAmI,
} from "#lib/api/auth.js";
import {
  SESSION_RENEWAL_ERROR_CODE,
  SESSION_RENEWAL_PENDING_CODE,
  sessionRenewal,
  type SessionRenewalSignal,
} from "#lib/auth/session-renewal.svelte.js";
import { authStore } from "#lib/stores/auth.svelte.js";

const SESSION = {
  subject: "person-1",
  tenantId: "tenant-1",
  email: "person@example.test",
};

function answer(
  status: number,
  body: unknown,
  headers: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json", ...headers },
  });
}

function renewalAnswer(
  options: { renewUrl?: string; header?: boolean; code?: boolean } = {},
): Response {
  const { renewUrl, header = true, code = true } = options;
  return answer(
    401,
    {
      ...(code ? { error_code: "session_renewal_required" } : {}),
      reason: "session_expired",
      ...(renewUrl ? { renew_url: renewUrl } : {}),
    },
    header ? { "x-kombify-session-renewal": "required" } : {},
  );
}

describe("whoami session renewal", () => {
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it.each([
    ["the renewal header", { code: false }],
    ["the renewal error code", { header: false }],
  ])("renews once on %s and replays to the session", async (_name, form) => {
    fetchMock
      .mockResolvedValueOnce(renewalAnswer(form))
      .mockResolvedValueOnce(answer(200, SESSION));
    const renew = vi.spyOn(sessionRenewal, "renew").mockResolvedValue(true);

    await expect(getV2WhoAmI()).resolves.toEqual(SESSION);

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(renew).toHaveBeenCalledTimes(1);
    expect(renew).toHaveBeenCalledWith({
      kind: "session",
      reason: "session_expired",
      renewUrl: "/auth/renew",
    });
  });

  it.each([
    [
      "the same-origin route the answer names",
      "/auth/renew?return_to=%2Fsettings",
      "/auth/renew?return_to=%2Fsettings",
    ],
    [
      "the established route for a cross-origin URL",
      "https://elsewhere.example/auth/renew",
      "/auth/renew",
    ],
    ["the established route for a malformed URL", "http://[", "/auth/renew"],
  ])("renews through %s", async (_name, answered, expected) => {
    fetchMock
      .mockResolvedValueOnce(renewalAnswer({ renewUrl: answered }))
      .mockResolvedValueOnce(answer(200, SESSION));
    const renew = vi.spyOn(sessionRenewal, "renew").mockResolvedValue(true);

    await expect(getV2WhoAmI()).resolves.toEqual(SESSION);

    expect(renew).toHaveBeenCalledWith(
      expect.objectContaining({ renewUrl: expected }),
    );
  });

  it("keeps an ordinary 401 as no session without renewing", async () => {
    fetchMock.mockResolvedValueOnce(answer(401, { error: "unauthorized" }));
    const renew = vi.spyOn(sessionRenewal, "renew");

    const err = await getV2WhoAmI().catch((error: unknown) => error);

    expect(isV2WhoAmINoSession(err)).toBe(true);
    expect(renew).not.toHaveBeenCalled();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("keeps a 503 as a fault and never renews", async () => {
    fetchMock.mockResolvedValueOnce(answer(503, { error: "unavailable" }));
    const renew = vi.spyOn(sessionRenewal, "renew");

    const err = await getV2WhoAmI().catch((error: unknown) => error);

    expect(isV2WhoAmINoSession(err)).toBe(false);
    expect(err).toMatchObject({ status: 503, retryable: true });
    expect(renew).not.toHaveBeenCalled();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("keeps a failed renewal pending after exactly one attempt", async () => {
    fetchMock.mockResolvedValueOnce(renewalAnswer());
    const renew = vi.spyOn(sessionRenewal, "renew").mockResolvedValue(false);

    const err = await getV2WhoAmI().catch((error: unknown) => error);

    expect(err).toMatchObject({
      status: 401,
      code: SESSION_RENEWAL_PENDING_CODE,
    });
    expect(isV2WhoAmINoSession(err)).toBe(false);
    expect(renew).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("does not renew again when the replay still answers 401", async () => {
    fetchMock
      .mockResolvedValueOnce(renewalAnswer())
      .mockResolvedValueOnce(renewalAnswer());
    const renew = vi.spyOn(sessionRenewal, "renew").mockResolvedValue(true);

    const err = await getV2WhoAmI().catch((error: unknown) => error);

    expect(err).toMatchObject({
      status: 401,
      code: SESSION_RENEWAL_PENDING_CODE,
    });
    expect(isV2WhoAmINoSession(err)).toBe(false);
    expect(renew).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("the probe inside a renewal never renews", async () => {
    fetchMock.mockResolvedValueOnce(renewalAnswer());
    const renew = vi.spyOn(sessionRenewal, "renew");

    const err = await probeV2WhoAmI().catch((error: unknown) => error);

    expect(err).toMatchObject({
      status: 401,
      code: SESSION_RENEWAL_ERROR_CODE,
    });
    expect(isV2WhoAmINoSession(err)).toBe(false);
    expect(renew).not.toHaveBeenCalled();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("shares one in-flight renewal between concurrent checks", async () => {
    const probe = vi
      .spyOn(authStore, "probeRenewedSession")
      .mockResolvedValue(true);
    const signal: SessionRenewalSignal = {
      kind: "session",
      reason: "session_expired",
      renewUrl: "/auth/renew",
    };

    const first = sessionRenewal.renew(signal);
    const second = sessionRenewal.renew(signal);

    expect(second).toBe(first);
    await expect(first).resolves.toBe(true);
    expect(probe).toHaveBeenCalledTimes(1);
  });
});
