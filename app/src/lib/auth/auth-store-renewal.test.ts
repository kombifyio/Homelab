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
import {
  SESSION_RENEWAL_ERROR_CODE,
  quietRenewalPortalOrigin,
  sessionRenewal,
} from "#lib/auth/session-renewal.svelte.js";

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

describe("auth store session renewal", () => {
  let whoamiAnswers: Response[];
  let fetchMock: ReturnType<typeof vi.fn>;

  function whoamiCalls(): number {
    return fetchMock.mock.calls.filter(([input]) =>
      String(input).includes("/api/v2/whoami"),
    ).length;
  }

  beforeEach(() => {
    authStore.reset();
    whoamiAnswers = [];
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = input instanceof Request ? input.url : String(input);
      if (url.includes("/api/v2/whoami")) {
        const next = whoamiAnswers.shift();
        if (!next) throw new Error(`unexpected whoami: ${url}`);
        return next;
      }
      if (url.includes("/api/v2/auth/providers")) {
        return answer(200, { providers: [] });
      }
      if (url.includes("/api/v1/auth/mode")) {
        return answer(200, {
          mode: "local",
          deployment_mode: "self-hosted",
          is_first_run: false,
          cloud_auth_url: null,
          portal_url: null,
          allow_local_login: true,
        });
      }
      if (url.includes("/api/v1/csrf")) {
        return answer(200, { token: "test-csrf" });
      }
      if (url.includes("/api/v1/auth/portal-verify")) {
        return answer(200, {
          data: {
            cloud_user: {
              sub: "person-1",
              email: "person@example.test",
              name: "Person",
            },
          },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("keeps a pending renewal signed in and starts no second renewal", async () => {
    whoamiAnswers.push(answer(200, SESSION));
    await authStore.init();
    expect(authStore.v2SessionActive).toBe(true);
    const renew = vi.spyOn(sessionRenewal, "renew").mockResolvedValue(false);

    whoamiAnswers.push(renewalAnswer());
    await expect(authStore.refreshSession()).resolves.toBe(true);

    expect(authStore.v2SessionActive).toBe(true);
    expect(authStore.cloudUser?.sub).toBe("person-1");
    expect(authStore.v2SessionUnconfirmed).toBe(false);
    expect(renew).toHaveBeenCalledTimes(1);
    expect(whoamiCalls()).toBe(2);
  });

  it("completes a portal login without starting a renewal", async () => {
    const renew = vi.spyOn(sessionRenewal, "renew");
    whoamiAnswers.push(renewalAnswer());

    await expect(
      authStore.completePortalLogin("portal-token"),
    ).rejects.toMatchObject({ status: 401, code: SESSION_RENEWAL_ERROR_CODE });

    expect(renew).not.toHaveBeenCalled();
    expect(whoamiCalls()).toBe(1);
  });

  it("keeps a page retry pending when renewal has a transient failure", async () => {
    const { authHandler } = await import("#lib/stores/authHandler.svelte.js");
    vi.spyOn(sessionRenewal, "renewFromControl").mockRejectedValue(
      Object.assign(new Error("unavailable"), { status: 503 }),
    );
    await expect(
      authHandler.handleUnauthorized(undefined, undefined, { status: 401 }),
    ).resolves.toBe("reauth_required");
  });
});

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

  it("renews in place through the Cloud portal without a window or a navigation", async () => {
    whoamiQueue = [renewalAnswer(), answer(200, SESSION)];
    install((url) => {
      if (url.includes("/api/v2/whoami")) return whoamiQueue.shift()!;
      if (url === `${QUIET_PORTAL}/api/tools/sso-refresh`)
        return answer(200, { token: "cloud-tool-token" });
      if (url.includes("/api/v1/auth/portal-verify"))
        return answer(200, { data: { cloud_user: { sub: "person-1" } } });
      throw new Error(`unexpected fetch: ${url}`);
    });

    await expect(sessionRenewal.renew(QUIET_SIGNAL)).resolves.toBe(true);

    expect(window.open).not.toHaveBeenCalled();
    expect(navigateForSessionRenewalMock).not.toHaveBeenCalled();
    expect(
      window.sessionStorage.getItem("homelab:auth:portal-renewal-at"),
    ).toBeNull();

    const cloudCall = callsTo("/api/tools/sso-refresh")[0]!;
    const cloudInit = cloudCall[1];
    expect(String(cloudCall[0])).toBe(`${QUIET_PORTAL}/api/tools/sso-refresh`);
    expect(cloudInit?.method).toBe("POST");
    expect(cloudInit?.credentials).toBe("include");
    const cloudHeaders = new Headers(cloudInit?.headers as HeadersInit);
    expect(cloudHeaders.get("x-homelab-renewal")).toBe("1");
    expect(cloudHeaders.get("content-type")).toBe("application/json");
    expect(JSON.parse(String(cloudInit?.body))).toEqual({
      toolId: "kombifystack",
    });

    // The exchange is same-origin and names no portal origin: homelab_session
    // stays SameSite=Lax instead of being downgraded for a frame.
    const exchangeCall = callsTo("/api/v1/auth/portal-verify")[0]!;
    const exchangeInit = exchangeCall[1];
    expect(String(exchangeCall[0])).toBe("/api/v1/auth/portal-verify");
    expect(JSON.parse(String(exchangeInit?.body))).toEqual({
      token: "cloud-tool-token",
    });
    expect(
      new Headers(exchangeInit?.headers as HeadersInit).get("x-csrf-token"),
    ).toBe("local-csrf");

    // whoami is probed once for the signal and once as the confirmation.
    expect(callsTo("/api/v2/whoami")).toHaveLength(2);
  });

  it("fails cleanly on a definite Cloud termination and keeps the navigation contract", async () => {
    whoamiQueue = [renewalAnswer()];
    install((url) => {
      if (url.includes("/api/v2/whoami")) return whoamiQueue.shift()!;
      if (url === `${QUIET_PORTAL}/api/tools/sso-refresh`)
        return answer(401, {
          error_code: "session_renewal_required",
          reason: "session_expired",
        });
      throw new Error(`unexpected fetch: ${url}`);
    });

    await expect(sessionRenewal.renew(QUIET_SIGNAL)).resolves.toBe(false);

    expect(window.open).not.toHaveBeenCalled();
    expect(callsTo("/api/v1/auth/portal-verify")).toHaveLength(0);
    expect(navigateForSessionRenewalMock).toHaveBeenCalledTimes(1);
    expect(navigateForSessionRenewalMock).toHaveBeenCalledWith(
      expect.objectContaining({
        kind: "session",
        hosted: true,
        portalUrl: QUIET_PORTAL,
      }),
    );
  });

  it("preserves transient network, 429 and 5xx faults without navigating or writing an attempt marker", async () => {
    for (const fault of [
      () => {
        throw new TypeError("Failed to fetch");
      },
      () => answer(503, { error_code: "portal_worker_identity_store_unavailable" }),
      () => answer(429, { error: "RateLimitError", retryable: true }),
    ]) {
      sessionRenewal.confirmation = null;
      navigateForSessionRenewalMock.mockClear();
      whoamiQueue = [renewalAnswer()];
      install((url) => {
        if (url.includes("/api/v2/whoami")) return whoamiQueue.shift()!;
        if (url.includes("/api/tools/sso-refresh")) return fault();
        throw new Error(`unexpected fetch: ${url}`);
      });

      await expect(sessionRenewal.renew(QUIET_SIGNAL)).rejects.toThrow();

      expect(window.open).not.toHaveBeenCalled();
      expect(callsTo("/api/v1/auth/portal-verify")).toHaveLength(0);
      expect(callsTo("/api/tools/sso-refresh")).toHaveLength(1);
      expect(navigateForSessionRenewalMock).not.toHaveBeenCalled();
      expect(sessionRenewal.confirmation).toBeNull();
      expect(
        window.sessionStorage.getItem("homelab:auth:portal-renewal-at"),
      ).toBeNull();
    }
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

  it("keeps a refused exchange pending in place", async () => {
    whoamiQueue = [renewalAnswer()];
    install((url) => {
      if (url.includes("/api/v2/whoami")) return whoamiQueue.shift()!;
      if (url === `${QUIET_PORTAL}/api/tools/sso-refresh`)
        return answer(200, { token: "cloud-tool-token" });
      if (url.includes("/api/v1/auth/portal-verify"))
        return answer(403, { error_code: "csrf_token_invalid" });
      throw new Error(`unexpected fetch: ${url}`);
    });

    await expect(sessionRenewal.renew(QUIET_SIGNAL)).resolves.toBe(false);

    expect(window.open).not.toHaveBeenCalled();
    expect(navigateForSessionRenewalMock).toHaveBeenCalledTimes(1);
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

describe("quiet renewal portal trust", () => {
  const homelab = {
    origin: "https://homelab.kombify.io",
    protocol: "https:",
    hostname: "homelab.kombify.io",
  };
  const localPage = {
    origin: "http://localhost:5173",
    protocol: "http:",
    hostname: "localhost",
  };
  const localIpPage = {
    origin: "http://127.0.0.1:5173",
    protocol: "http:",
    hostname: "127.0.0.1",
  };
  const hosted = { hosted: true, authModeConfirmed: true };

  it.each([
    // The canonical standalone front door and both portal entry points.
    ["https://kombify.io", homelab, "https://kombify.io"],
    ["https://app.kombify.io", homelab, "https://app.kombify.io"],
    ["https://kombify.io/", homelab, "https://kombify.io"],
    // The local development pair, and nothing else outside https.
    ["http://localhost:5261", localPage, "http://localhost:5261"],
    ["http://127.0.0.1:5261", localIpPage, "http://127.0.0.1:5261"],
    // Noncanonical ports, userinfo and non-http loopback protocols are refused.
    ["https://kombify.io:8443", homelab, null],
    ["https://app.kombify.io:8443", homelab, null],
    ["https://user:pass@kombify.io", homelab, null],
    [
      "https://kombify.io",
      {
        origin: "https://homelab.kombify.io:8443",
        protocol: "https:",
        hostname: "homelab.kombify.io",
      },
      null,
    ],
    [
      "https://kombify.io",
      {
        origin: "http://homelab.kombify.io",
        protocol: "http:",
        hostname: "homelab.kombify.io",
      },
      null,
    ],
    ["ftp://localhost:21", localPage, null],
    ["ws://localhost:5261", localPage, null],
    [
      "http://localhost:5261",
      { origin: "file://localhost", protocol: "file:", hostname: "localhost" },
      null,
    ],
    // A sibling product, a lookalike host, a preview host and plain http.
    ["https://techstack.kombify.io", homelab, null],
    ["https://homelab.kombify.io.evil.test", homelab, null],
    ["https://kombify-homelab.onrender.com", homelab, null],
    ["http://kombify.io", homelab, null],
    ["https://evil.test", homelab, null],
    // A trusted portal asked from a page that is not the front door.
    [
      "https://kombify.io",
      { origin: "https://evil.test", protocol: "https:", hostname: "evil.test" },
      null,
    ],
    ["https://kombify.io", localPage, null],
    ["http://localhost:5261", homelab, null],
  ])("resolves %s from %j", (portalUrl, location, expected) => {
    expect(
      quietRenewalPortalOrigin(
        { ...hosted, portalUrl },
        location as { origin?: string; protocol?: string; hostname: string },
      ),
    ).toBe(expected);
  });

  it.each([
    ["a self-hosted deployment", { hosted: false, authModeConfirmed: true }],
    ["an unconfirmed mode", { hosted: true, authModeConfirmed: false }],
    ["no portal_url", { hosted: true, authModeConfirmed: true }],
    ["a malformed portal_url", { hosted: true, authModeConfirmed: true }],
  ])("never resolves %s", (_name, deployment) => {
    const portalUrl =
      _name === "no portal_url"
        ? null
        : _name === "a malformed portal_url"
          ? "http://["
          : "https://kombify.io";
    expect(
      quietRenewalPortalOrigin({ ...deployment, portalUrl }, homelab),
    ).toBeNull();
  });

  it("resolves nothing without a browser location", () => {
    expect(
      quietRenewalPortalOrigin(
        { ...hosted, portalUrl: "https://kombify.io" },
        null,
      ),
    ).toBeNull();
  });
});
