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
});
