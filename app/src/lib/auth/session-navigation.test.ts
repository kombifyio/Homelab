// @vitest-environment jsdom
import {
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from "vite-plus/test";

const options = {
  kind: "session",
  hosted: true,
  authModeConfirmed: true,
  portalUrl: "https://kombify.io",
  renewUrl: "/auth/renew",
} as const;
const startGatewayLogin = vi.hoisted(() => vi.fn());
vi.mock("#lib/auth/gateway-auth.js", () => ({ startGatewayLogin }));
let assign: ReturnType<typeof vi.fn>;
beforeEach(() => {
  vi.resetModules();
  startGatewayLogin.mockReset();
  sessionStorage.clear();
  assign = vi.fn();
  vi.stubGlobal("window", {
    location: {
      origin: "https://homelab.kombify.io",
      hostname: "homelab.kombify.io",
      pathname: "/dashboard",
      search: "?view=servers",
      assign,
    },
    sessionStorage,
  });
});
afterEach(() => {
  vi.unstubAllGlobals();
});

describe("standalone session navigation", () => {
  it("launches once per page and preserves the original route", async () => {
    const { navigateForSessionRenewal } =
      await import("./session-navigation.js");
    expect(await navigateForSessionRenewal(options)).toBe(true);
    expect(await navigateForSessionRenewal(options)).toBe(false);
    expect(assign).toHaveBeenCalledExactlyOnceWith(
      "https://kombify.io/auth/homelab-launch?return_to=%2Fdashboard%3Fview%3Dservers",
    );
  });
  it("uses the public portal for a null SaaS portal URL on the hosted front door", async () => {
    const nav = await import("./session-navigation.js");
    expect(
      await nav.navigateForSessionRenewal({ ...options, portalUrl: null }),
    ).toBe(true);
    expect(assign).toHaveBeenCalledExactlyOnceWith(
      "https://kombify.io/auth/homelab-launch?return_to=%2Fdashboard%3Fview%3Dservers",
    );
  });
  it("requires a named portal on another hostname", async () => {
    window.location.hostname = "stack.example.test";
    const nav = await import("./session-navigation.js");
    expect(
      await nav.navigateForSessionRenewal({ ...options, portalUrl: null }),
    ).toBe(false);
    expect(assign).not.toHaveBeenCalled();
  });
  it.each([false, "fault"])(
    "releases a Gateway attempt after a declined or failed start: %s",
    async (outcome) => {
      const nav = await import("./session-navigation.js");
      const gateway = { ...options, kind: "gateway" as const };
      if (outcome === "fault") {
        startGatewayLogin.mockRejectedValueOnce(new Error("unavailable"));
        await expect(nav.navigateForSessionRenewal(gateway)).rejects.toThrow(
          "unavailable",
        );
      } else {
        startGatewayLogin.mockResolvedValueOnce(false);
        expect(await nav.navigateForSessionRenewal(gateway)).toBe(false);
      }
      expect(
        sessionStorage.getItem("homelab:auth:portal-renewal-at"),
      ).toBeNull();
      startGatewayLogin.mockResolvedValueOnce(true);
      expect(await nav.navigateForSessionRenewal(gateway)).toBe(true);
      expect(await nav.navigateForSessionRenewal(gateway)).toBe(false);
      expect(startGatewayLogin).toHaveBeenCalledTimes(2);
      expect(
        sessionStorage.getItem("homelab:auth:portal-renewal-at"),
      ).not.toBeNull();
    },
  );
  it("keeps the short TTL guard across a page reload", async () => {
    const first = await import("./session-navigation.js");
    await first.navigateForSessionRenewal(options);
    vi.resetModules();
    const second = await import("./session-navigation.js");
    expect(await second.navigateForSessionRenewal(options)).toBe(false);
    expect(assign).toHaveBeenCalledTimes(1);
  });
  it("allows a later recovery after the TTL", async () => {
    sessionStorage.setItem(
      "homelab:auth:portal-renewal-at",
      String(Date.now() - 61_000),
    );
    const { navigateForSessionRenewal } =
      await import("./session-navigation.js");
    expect(await navigateForSessionRenewal(options)).toBe(true);
  });
  it("holds an edited form until the next route", async () => {
    const nav = await import("./session-navigation.js");
    nav.sessionNavigationChanged();
    const stop = nav.watchSessionDrafts();
    const input = document.createElement("input");
    document.body.append(input);
    input.value = "unsaved";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    expect(await nav.navigateForSessionRenewal(options)).toBe(false);
    window.location.pathname = "/settings";
    nav.sessionNavigationChanged();
    expect(await nav.navigateForSessionRenewal(options)).toBe(true);
    stop();
    input.remove();
  });
  it("honors a wizard draft even before a native input event", async () => {
    const nav = await import("./session-navigation.js");
    const stop = nav.protectSessionDraft(() => true);
    expect(await nav.navigateForSessionRenewal(options)).toBe(false);
    stop();
    expect(await nav.navigateForSessionRenewal(options)).toBe(true);
  });
  it("does not navigate without persistent loop protection", async () => {
    vi.spyOn(sessionStorage, "setItem").mockImplementation(() => {
      throw new Error("denied");
    });
    const nav = await import("./session-navigation.js");
    // jsdom's Storage uses prototype methods.
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("denied");
    });
    expect(await nav.navigateForSessionRenewal(options)).toBe(false);
    vi.restoreAllMocks();
  });
  it.each(["https://elsewhere.test", "http://["])(
    "refuses an untrusted or malformed portal: %s",
    async (portalUrl) => {
      const nav = await import("./session-navigation.js");
      expect(
        await nav.navigateForSessionRenewal({
          ...options,
          portalUrl,
        }),
      ).toBe(false);
      expect(assign).not.toHaveBeenCalled();
    },
  );
  it("keeps recovery in place until the mode is confirmed", async () => {
    const nav = await import("./session-navigation.js");
    expect(
      await nav.navigateForSessionRenewal({
        ...options,
        authModeConfirmed: false,
      }),
    ).toBe(false);
    expect(assign).not.toHaveBeenCalled();
  });
  it("never treats the hosted front door as a self-hosted login", async () => {
    const nav = await import("./session-navigation.js");
    expect(
      await nav.navigateForSessionRenewal({ ...options, hosted: false }),
    ).toBe(false);
    expect(assign).not.toHaveBeenCalled();
  });
  it("keeps the Windows shell in place", async () => {
    Object.defineProperty(window, "chrome", { value: { webview: {} } });
    const nav = await import("./session-navigation.js");
    expect(await nav.navigateForSessionRenewal(options)).toBe(false);
    expect(assign).not.toHaveBeenCalled();
  });
});
