import { expect, test, type Page } from "@playwright/test";
import { requireHomelabTestUser } from "../../src/lib/testing/homelab-test-users";

import {
  authenticateRuntimeUser,
  captureGatewayApiSession,
} from "./runtime-auth";

const PRODUCT_BASE = requireLiveProductURL(
  process.env.HOMELAB_RUNTIME_E2E_PRODUCT_URL ??
    process.env.HOMELAB_E2E_PRODUCT_URL ??
    process.env.PLAYWRIGHT_BASE_URL ??
    "https://homelab.kombify.io",
);
const API_BASE = requireLiveProductURL(
  process.env.HOMELAB_RUNTIME_E2E_API_URL ??
    process.env.HOMELAB_API_URL ??
    PRODUCT_BASE,
);
const SESSION_COOKIE_NAME =
  process.env.HOMELAB_E2E_SESSION_COOKIE_NAME ?? "homelab_session";
const tierClaim = "https://kombify.io/tier";
// The token carries no entitlement list: the Gateway decides on Administration's committed
// projection and serves the person's own decided list at GET /v1/entitlements/current.
const GATEWAY_ORIGIN = requireLiveProductURL(
  process.env.KOMBIFY_API_ORIGIN ?? "https://api.kombify.io",
);
const commonEntitlements = [
  "homelab.managed.runtime",
  "homelab.managed.runtime.cloudkit",
] as const;
// Managed-server capacity comes from the quota entitlement of the token's own
// paid tier (Cloud plan-entitlement-budgets: pro and ayn grant servers). The
// lane fixture is ayn; the long-lived TEST_RIL_PRO_USER fixture is pro.
// Paid tier aliases canonicalize like the edge (cloudflare-edge entitlements.ts).
const managedServerTiers: Record<string, "pro" | "ayn"> = {
  pro: "pro",
  premium: "pro",
  pro_plus: "pro",
  ayn: "ayn",
  all_you_need: "ayn",
  all_you_need_tier: "ayn",
};
const managedProviders = ["centron", "ionos"] as const;
type ManagedProviderID = (typeof managedProviders)[number];

function selectedManagedProviders(): ManagedProviderID[] {
  const requested = (process.env.HOMELAB_RUNTIME_E2E_PROVIDER_ID ?? "all")
    .trim()
    .toLowerCase();
  if (!requested || requested === "all") return [...managedProviders];
  if (managedProviders.includes(requested as ManagedProviderID)) {
    return [requested as ManagedProviderID];
  }
  throw new Error(
    "HOMELAB_RUNTIME_E2E_PROVIDER_ID must be exactly centron, ionos, or all",
  );
}

function decodeGatewayTokenClaims(token: string): Record<string, unknown> {
  const parts = token.split(".");
  if (parts.length !== 3) {
    throw new Error("Gateway bearer token is not a JWT with a payload");
  }
  try {
    const decoded = JSON.parse(
      Buffer.from(parts[1] ?? "", "base64url").toString("utf8"),
    ) as unknown;
    if (!decoded || typeof decoded !== "object" || Array.isArray(decoded)) {
      throw new Error("invalid JWT claim object");
    }
    return decoded as Record<string, unknown>;
  } catch {
    // Never include token material or decoded claims in the failure output.
    throw new Error("Gateway bearer token payload cannot be decoded safely");
  }
}

async function clearBrowserAuthState(page: Page) {
  // Playwright creates a new context per test, but clear both cookies and the
  // product storage explicitly so this check cannot reuse an earlier browser
  // session or cached access token.
  await page.context().clearCookies();
  await page.goto(`/login?runtime_authority_fresh=${Date.now()}`, {
    waitUntil: "domcontentloaded",
  });
  await page.evaluate(() => {
    window.localStorage.clear();
    window.sessionStorage.clear();
  });
}

function assertFreshCloudClaims(
  claims: Record<string, unknown>,
  issuedAfterSeconds: number,
): "pro" | "ayn" {
  const tier =
    typeof claims[tierClaim] === "string"
      ? managedServerTiers[claims[tierClaim] as string]
      : undefined;
  expect(tier).toBeDefined();
  const issuedAt = claims.iat;
  expect(typeof issuedAt).toBe("number");
  expect(issuedAt as number).toBeGreaterThanOrEqual(issuedAfterSeconds);
  return tier as "pro" | "ayn";
}

async function assertManagedEntitlements(
  token: string,
  tier: "pro" | "ayn",
  providerID: ManagedProviderID,
): Promise<void> {
  const response = await fetch(`${GATEWAY_ORIGIN}/v1/entitlements/current`, {
    headers: { Authorization: `Bearer ${token}`, Accept: "application/json" },
  });
  expect(response.status, "GET /v1/entitlements/current").toBe(200);
  const body = (await response.json()) as {
    schema?: unknown;
    entitlements?: unknown;
  };
  expect(body.schema).toBe("kombify.entitlements.current.v1");
  expect(Array.isArray(body.entitlements)).toBe(true);
  const granted = new Set(
    (body.entitlements as unknown[]).filter(
      (value): value is string => typeof value === "string",
    ),
  );
  for (const entitlement of [
    ...commonEntitlements,
    `cloud.runtime.credits.${tier}`,
    `homelab.managed.runtime.${providerID}`,
  ]) {
    expect(granted.has(entitlement), entitlement).toBe(true);
  }
}

async function assertAuthenticatedCloudOwner(
  token: string,
  claims: Record<string, unknown>,
): Promise<void> {
  const issuer = (process.env.HOMELAB_AUTH_CLOUD_ISSUER ?? "https://login.kombify.io").replace(/[/]+$/, "");
  const expectedUser = requireHomelabTestUser("cloud");
  expect(
    claims.iss === issuer || claims.iss === issuer + "/",
    "The Gateway token must name the configured Auth0 authority",
  ).toBe(true);
  const response = await fetch(requireLiveProductURL(issuer) + "/userinfo", {
    headers: { Authorization: `Bearer ${token}` },
    redirect: "error",
    signal: AbortSignal.timeout(15_000),
  });
  expect(response.ok, "Auth0 UserInfo must validate the actual Gateway bearer").toBe(true);
  const user = await response.json() as Record<string, unknown>;
  const subjectMatches = typeof user.sub === "string" && user.sub.length > 0 && user.sub === claims.sub;
  const fixtureMatches = typeof user.email === "string" &&
    user.email.trim().toLowerCase() === expectedUser.email.trim().toLowerCase();
  expect(
    subjectMatches && fixtureMatches && user.email_verified === true,
    "The authenticated owner must match the selected canonical shared fixture",
  ).toBe(true);
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

function managedAuthorityFailureReason(value: unknown): string {
  if (!isRecord(value) || !isRecord(value.error)) return "";
  const details = isRecord(value.error.details) ? value.error.details : {};
  return typeof details.reason_code === "string"
    ? details.reason_code.trim()
    : "";
}

for (const providerID of selectedManagedProviders()) {
  test(`fresh cloud token proves request-bound managed authority for ${providerID}`, async ({
    page,
  }) => {
    await clearBrowserAuthState(page);
    // Permit normal clock skew while still rejecting a browser-cached token.
    const issuedAfterSeconds = Math.floor(Date.now() / 1000) - 120;
    await authenticateRuntimeUser("cloud", page, {
      productBase: PRODUCT_BASE,
      apiBase: API_BASE,
      sessionCookieName: SESSION_COOKIE_NAME,
    });
    const gateway = await captureGatewayApiSession(page);
    const claims = decodeGatewayTokenClaims(gateway.token);
    const tier = assertFreshCloudClaims(claims, issuedAfterSeconds);
    await assertManagedEntitlements(gateway.token, tier, providerID);
    await assertAuthenticatedCloudOwner(gateway.token, claims);

    await test.info().attach(`managed-runtime-claims-${providerID}.json`, {
      body: Buffer.from(
        `${JSON.stringify({
          kind: "homelab-managed-runtime-token-claims/v1",
          entitlement_source: "GET /v1/entitlements/current",
          provider_id: providerID,
          fresh_auth0_token: {
            token_material_omitted: true,
            subject_omitted: true,
            userinfo_verified_owner_matches_selected_fixture: true,
            issued_after_test_start: true,
          },
          claims: {
            tier,
            required_entitlements: [
              ...commonEntitlements,
              `homelab.managed.runtime.${providerID}`,
            ],
          },
        })}\n`,
        "utf8",
      ),
      contentType: "application/json",
    });

    const query = new URLSearchParams({ provider_id: providerID });
    if (providerID === "centron") {
      query.set("runtime_offering_id", "monthly-runtime-premium");
    }
    const response = await fetch(
      `${gateway.apiBase}/managed-runtimes/authority?${query}`,
      { headers: { Authorization: `Bearer ${gateway.token}` } },
    );
    if (!response.ok) {
      // Surface only the stable, server-owned reason code. Tenant diagnostics
      // and response bodies remain omitted, but an opaque 503 cannot guide an
      // operator toward entitlement, activation, or custody remediation.
      const failureEnvelope = (await response
        .json()
        .catch(() => null)) as unknown;
      const reason = managedAuthorityFailureReason(failureEnvelope);
      throw new Error(
        `Gateway managed-runtime authority preflight returned HTTP ${response.status}${reason ? ` (${reason})` : ""}`,
      );
    }
    const envelope = (await response.json()) as unknown;
    const data =
      isRecord(envelope) && isRecord(envelope.data) ? envelope.data : envelope;
    if (!isRecord(data)) {
      throw new Error(
        "Gateway managed-runtime authority preflight returned no data object",
      );
    }
    expect(data.provider_id).toBe(providerID);
    expect(data.budget_key).toBe("cloud.runtime.credits");
    expect(data.decision_source).toBe(
      "edge_v2_entitlement+signed_budget:cloud.runtime.credits#managed_servers",
    );
    expect(data.request_bound).toBe(true);
    expect(data.admission_preflight).toBe(true);

    await test.info().attach(`managed-runtime-authority-${providerID}.json`, {
      body: Buffer.from(
        `${JSON.stringify({
          kind: "homelab-managed-runtime-authority-preflight/v1",
          provider_id: providerID,
          gateway: {
            budget_key: "cloud.runtime.credits",
            request_bound: true,
            admission_preflight: true,
          },
        })}\n`,
        "utf8",
      ),
      contentType: "application/json",
    });
  });
}

function requireLiveProductURL(value: string): string {
  const parsed = new URL(value);
  const host = parsed.hostname.toLowerCase();
  if (
    parsed.protocol !== "https:" ||
    host === "localhost" ||
    host === "127.0.0.1" ||
    host === "::1"
  ) {
    throw new Error(
      "Managed runtime authority preflight requires a live HTTPS SaaS URL",
    );
  }
  parsed.hash = "";
  parsed.search = "";
  return parsed.toString().replace(/\/+$/g, "");
}
