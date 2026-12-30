// @vitest-environment jsdom

import {
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from "vite-plus/test";

vi.mock("$app/env", () => ({ browser: true }));

import { authStore } from "#lib/stores/auth.svelte.js";
import { sessionRenewal } from "#lib/auth/session-renewal.svelte.js";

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

function renewalAnswer(): Response {
  return answer(
    401,
    {
      error_code: "session_renewal_required",
      reason: "session_expired",
      renew_url: "/auth/renew",
    },
    { "x-kombify-session-renewal": "required" },
  );
}

// Owner order platform-9w3x2x.6: the standalone hosted page renews its session
// in place (one exact-origin Cloud exchange, no window, no navigation) before
// anything falls back to the loop-guarded top-level launch.
const navigateForSessionRenewalMock = vi.fn(async (_options: unknown) => false);
vi.mock("#lib/auth/session-navigation.js", () => ({
  navigateForSessionRenewal: navigateForSessionRenewalMock,
}));

const QUIET_PORTAL = "http://localhost:5261";
const QUIET_SIGNAL = {
  kind: "session" as const,
  reason: "session_expired",
  renewUrl: "/auth/renew",
};

describe("standalone hosted quiet renewal", () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  let whoamiQueue: Response[];

  function install(
    handler: (url: string, init: RequestInit) => Promise<Response> | Response,
  ) {
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) =>
      handler(input instanceof Request ? input.url : String(input), init ?? {}),
    );
    vi.stubGlobal("fetch", fetchMock);
  }

  function callsTo(fragment: string) {
    const calls = fetchMock.mock.calls as [
      RequestInfo | URL,
      RequestInit | undefined,
    ][];
    return calls.filter(([input]) => String(input).includes(fragment));
  }

  function hostedDeployment() {
    authStore.reset();
    authStore.deploymentMode = "saas";
    authStore.authModeConfirmed = true;
    authStore.portalUrl = QUIET_PORTAL;
  }

  beforeEach(() => {
    whoamiQueue = [];
    hostedDeployment();
    document.cookie = "csrf_token=local-csrf";
    navigateForSessionRenewalMock.mockClear();
    vi.spyOn(window, "open").mockReturnValue(null);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("never silently renews a revoked device session", async () => {
    const revokedAnswer = () =>
      answer(
        401,
        {
          error_code: "session_renewal_required",
          reason: "device_revoked",
          renew_url: "/api/v2/auth/login",
        },
        {
          "x-kombify-session-renewal": "required",
          "reason-code": "device_revoked",
        },
      );

    // Case 1: triggering signal already carries device_revoked.
    install((url) => {
      throw new Error(`unexpected fetch on revoked device: ${url}`);
    });
    await expect(
      sessionRenewal.renew({
        kind: "session",
        reason: "device_revoked",
        renewUrl: "/api/v2/auth/login",
      }),
    ).resolves.toBe(false);
    expect(callsTo("/api/tools/sso-refresh")).toHaveLength(0);
    expect(callsTo("/api/v1/auth/portal-verify")).toHaveLength(0);

    // Case 2: initial signal is generic, whoami probe returns device_revoked.
    navigateForSessionRenewalMock.mockClear();
    whoamiQueue = [revokedAnswer()];
    install((url) => {
      if (url.includes("/api/v2/whoami")) return whoamiQueue.shift()!;
      throw new Error(`unexpected portal fetch on revoked device: ${url}`);
    });
    await expect(sessionRenewal.renew(QUIET_SIGNAL)).resolves.toBe(false);
    expect(callsTo("/api/v2/whoami")).toHaveLength(1);
    expect(callsTo("/api/tools/sso-refresh")).toHaveLength(0);
    expect(callsTo("/api/v1/auth/portal-verify")).toHaveLength(0);
  });

  it("never asks a portal from a self-hosted deployment", async () => {
    authStore.reset();
    authStore.deploymentMode = "self-hosted";
    authStore.authModeConfirmed = true;
    authStore.portalUrl = QUIET_PORTAL;
    whoamiQueue = [renewalAnswer()];
    install((url) => {
      if (url.includes("/api/v2/whoami")) return whoamiQueue.shift()!;
      throw new Error(`unexpected fetch: ${url}`);
    });

    await expect(sessionRenewal.renew(QUIET_SIGNAL)).resolves.toBe(false);

    expect(callsTo("/api/tools/sso-refresh")).toHaveLength(0);
    expect(navigateForSessionRenewalMock).toHaveBeenCalledWith(
      expect.objectContaining({ hosted: false }),
    );
  });

  it("never asks an unvetted portal_url for the person's session", async () => {
    authStore.portalUrl = "https://homelab.kombify.io.evil.test";
    whoamiQueue = [renewalAnswer()];
    install((url) => {
      if (url.includes("/api/v2/whoami")) return whoamiQueue.shift()!;
      throw new Error(`unexpected fetch: ${url}`);
    });

    await expect(sessionRenewal.renew(QUIET_SIGNAL)).resolves.toBe(false);

    expect(callsTo("/api/tools/sso-refresh")).toHaveLength(0);
  });
});
