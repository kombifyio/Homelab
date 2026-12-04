// @vitest-environment jsdom

import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import type { Auth0Client } from "@auth0/auth0-spa-js";

import {
  __setAuth0ClientForTest,
  clearGatewayAuth,
  completeGatewayRedirectIfPresent,
  getGatewayToken,
  renewGatewayTokenInWindow,
  startGatewayLogin,
} from "./gateway-auth";

afterEach(() => {
  __setAuth0ClientForTest(null);
});

function fakeClient(over: Partial<Auth0Client>): Auth0Client {
  return over as Auth0Client;
}

describe("getGatewayToken", () => {
  it("returns the silently-acquired audience token", async () => {
    const getTokenSilently = vi.fn().mockResolvedValue("tok_abc");
    __setAuth0ClientForTest(fakeClient({ getTokenSilently }));

    await expect(getGatewayToken()).resolves.toBe("tok_abc");
    expect(getTokenSilently).toHaveBeenCalledTimes(1);
  });

  it("does not navigate away on a silent-auth miss", async () => {
    const loginWithRedirect = vi.fn();
    __setAuth0ClientForTest(
      fakeClient({
        getTokenSilently: vi
          .fn()
          .mockRejectedValue(new Error("login_required")),
        loginWithRedirect,
      }),
    );

    await expect(getGatewayToken()).rejects.toThrow("login_required");
    expect(loginWithRedirect).not.toHaveBeenCalled();
  });

  // Session renewal (AUTHENTICATION.md §6) renews in a window and never
  // forces a credential login: a live Auth0 session completes it silently.
  it("renews in a window without forcing a credential login", async () => {
    const getTokenSilently = vi.fn().mockResolvedValue("tok_new");
    const loginWithPopup = vi.fn().mockResolvedValue(undefined);
    __setAuth0ClientForTest(fakeClient({ getTokenSilently, loginWithPopup }));

    await expect(renewGatewayTokenInWindow()).resolves.toBe("renewed");

    expect(loginWithPopup).toHaveBeenCalledTimes(1);
    const params = loginWithPopup.mock.calls[0]?.[0]?.authorizationParams;
    expect(params.prompt).toBeUndefined();
    expect(params.max_age).toBeUndefined();
    expect(params.acr_values).toBeUndefined();
  });

  it("reports a blocked renewal window instead of failing", async () => {
    const loginWithPopup = vi
      .fn()
      .mockRejectedValue(
        new Error(
          "Unable to open a popup for loginWithPopup - window.open returned `null`",
        ),
      );
    __setAuth0ClientForTest(fakeClient({ loginWithPopup }));

    await expect(renewGatewayTokenInWindow()).resolves.toBe("blocked");
  });

  it("claims an SPA callback on the app origin", async () => {
    window.history.pushState({}, "", "/?code=abc&state=xyz");
    const handleRedirectCallback = vi.fn().mockResolvedValue({
      appState: { returnTo: "/dashboard" },
    });
    __setAuth0ClientForTest(fakeClient({ handleRedirectCallback }));

    await expect(completeGatewayRedirectIfPresent()).resolves.toBe(
      "/dashboard",
    );
    expect(handleRedirectCallback).toHaveBeenCalledTimes(1);
    expect(window.location.search).not.toContain("code=");
  });

  it("leaves a foreign OIDC callback for the v2 handler", async () => {
    window.history.pushState({}, "", "/?code=abc&state=xyz");
    __setAuth0ClientForTest(
      fakeClient({
        handleRedirectCallback: vi
          .fn()
          .mockRejectedValue(new Error("missing_transaction")),
      }),
    );

    await expect(completeGatewayRedirectIfPresent()).resolves.toBeNull();
    expect(window.location.search).toContain("code=abc");
  });

  it("does not start a second SPA login while one is already navigating", async () => {
    const loginWithRedirect = vi.fn().mockResolvedValue(undefined);
    __setAuth0ClientForTest(fakeClient({ loginWithRedirect }));

    await expect(startGatewayLogin({ returnTo: "/dashboard" })).resolves.toBe(
      true,
    );
    await expect(startGatewayLogin({ returnTo: "/wallet" })).resolves.toBe(
      true,
    );
    expect(loginWithRedirect).toHaveBeenCalledTimes(1);
  });

  // platform-jx5m6: a staff MFA refusal made every API call replay the same
  // rejected refresh token (hundreds of Auth0 mfa_required events per hour).
  it("stops silent refresh on an MFA refusal and steps up exactly once", async () => {
    const refusal = Object.assign(
      new Error("Multifactor authentication required"),
      {
        error: "mfa_required",
      },
    );
    const getTokenSilently = vi.fn().mockRejectedValue(refusal);
    const loginWithRedirect = vi.fn().mockResolvedValue(undefined);
    __setAuth0ClientForTest(
      fakeClient({ getTokenSilently, loginWithRedirect }),
    );

    const concurrent = await Promise.allSettled([
      getGatewayToken(),
      getGatewayToken(),
      getGatewayToken(),
    ]);
    // Auth init and the boot login may both ask.
    await startGatewayLogin({ returnTo: "/dashboard" });
    await startGatewayLogin({ returnTo: "/dashboard" });
    await expect(getGatewayToken()).rejects.toBe(refusal);

    expect(concurrent.every((r) => r.status === "rejected")).toBe(true);
    expect(getTokenSilently).toHaveBeenCalledTimes(1);
    expect(loginWithRedirect).toHaveBeenCalledTimes(1);
    const loginArgs = loginWithRedirect.mock.calls[0]?.[0];
    if (!loginArgs) throw new Error("loginWithRedirect was not called");
    const params = loginArgs.authorizationParams;
    expect(params.acr_values).toBe(
      "http://schemas.openid.net/pape/policies/2007/06/multi-factor",
    );
    expect(params.prompt).toBeUndefined();
    expect(loginArgs.appState).toEqual({
      returnTo: "/dashboard",
    });
  });

  it("throws when the token comes back empty", async () => {
    __setAuth0ClientForTest(
      fakeClient({ getTokenSilently: vi.fn().mockResolvedValue("") }),
    );

    await expect(getGatewayToken()).rejects.toThrow("gateway_token_empty");
  });

  it("clears the cached Auth0 SPA session without navigating", async () => {
    const logout = vi.fn().mockResolvedValue(undefined);
    __setAuth0ClientForTest(fakeClient({ logout }));

    await clearGatewayAuth();

    expect(logout).toHaveBeenCalledWith({ openUrl: false });
  });
});

// The SDK client is built lazily on first use. These tests load a fresh copy
// of the module with the Auth0 config set and a controllable SDK, so the
// construction path (not the injected test client) is what runs.
describe("gateway client construction", () => {
  async function loadModule() {
    vi.resetModules();
    vi.stubEnv("VITE_AUTH0_DOMAIN", "login.example.test");
    vi.stubEnv("VITE_AUTH0_SPA_CLIENT_ID", "spa-client");
    vi.stubEnv("VITE_AUTH0_AUDIENCE", "https://api.example.test");
    const createAuth0Client = vi.fn();
    vi.doMock("@auth0/auth0-spa-js", () => ({ createAuth0Client }));
    const mod = await import("./gateway-auth");
    return { mod, createAuth0Client };
  }

  function deferred<T>() {
    let resolve!: (value: T) => void;
    let reject!: (reason: unknown) => void;
    const promise = new Promise<T>((res, rej) => {
      resolve = res;
      reject = rej;
    });
    return { promise, resolve, reject };
  }

  afterEach(() => {
    vi.doUnmock("@auth0/auth0-spa-js");
    vi.unstubAllEnvs();
    vi.resetModules();
  });

  it("builds one client for concurrent callers", async () => {
    const { mod, createAuth0Client } = await loadModule();
    const building = deferred<Auth0Client>();
    createAuth0Client.mockReturnValue(building.promise);
    const loginWithRedirect = vi.fn().mockResolvedValue(undefined);
    const getTokenSilently = vi.fn().mockResolvedValue("tok_one");

    const token = mod.getGatewayToken();
    const login = mod.startGatewayLogin({ returnTo: "/dashboard" });
    const renew = mod.getGatewayToken({ fresh: true });
    await vi.waitFor(() => expect(createAuth0Client).toHaveBeenCalled());
    building.resolve(fakeClient({ getTokenSilently, loginWithRedirect }));

    await expect(token).resolves.toBe("tok_one");
    await expect(login).resolves.toBe(true);
    await expect(renew).resolves.toBe("tok_one");
    expect(createAuth0Client).toHaveBeenCalledTimes(1);
  });

  it("discards a client that finishes after the session was cleared", async () => {
    const { mod, createAuth0Client } = await loadModule();
    const building = deferred<Auth0Client>();
    createAuth0Client.mockReturnValueOnce(building.promise);
    const logout = vi.fn().mockResolvedValue(undefined);
    const staleToken = vi.fn().mockResolvedValue("tok_stale");
    const stale = fakeClient({ logout, getTokenSilently: staleToken });

    const token = mod.getGatewayToken();
    const settled = token.then(
      () => "resolved",
      (err: Error) => err.message,
    );
    await vi.waitFor(() => expect(createAuth0Client).toHaveBeenCalledTimes(1));
    await mod.clearGatewayAuth();
    building.resolve(stale);

    // The late client is signed out locally and never serves a token.
    await expect(settled).resolves.toBe("gateway_auth_cleared");
    expect(logout).toHaveBeenCalledWith({ openUrl: false });
    expect(staleToken).not.toHaveBeenCalled();

    // The next caller builds a fresh client instead of reusing the stale one.
    const fresh = fakeClient({
      getTokenSilently: vi.fn().mockResolvedValue("tok_fresh"),
    });
    createAuth0Client.mockResolvedValueOnce(fresh);
    await expect(mod.getGatewayToken()).resolves.toBe("tok_fresh");
    expect(createAuth0Client).toHaveBeenCalledTimes(2);
    await mod.clearGatewayAuth();
  });

  it("retries construction after a failed one", async () => {
    const { mod, createAuth0Client } = await loadModule();
    createAuth0Client.mockRejectedValueOnce(new Error("network"));
    createAuth0Client.mockResolvedValueOnce(
      fakeClient({ getTokenSilently: vi.fn().mockResolvedValue("tok_ok") }),
    );

    await expect(mod.getGatewayToken()).rejects.toThrow("network");
    await expect(mod.getGatewayToken()).resolves.toBe("tok_ok");
    expect(createAuth0Client).toHaveBeenCalledTimes(2);
  });
});
