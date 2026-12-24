import { expect, test } from "@playwright/test";
import { createHash } from "node:crypto";
import { mkdir, writeFile } from "node:fs/promises";
import path from "node:path";
import { leaveGoalsStep } from "../helpers/test-utils";

import {
  authenticateRuntimeUser,
  captureGatewayApiSession,
  fetchBrowserWhoAmI,
  type RuntimeAuthRole,
  type RuntimeGatewaySession,
} from "./runtime-auth";
import {
  assertRuntimeInventoryExpectation,
  runtimeInventoryExpectation,
  type RuntimeInventoryAssertionResult,
  type RuntimeInventoryExpectation,
} from "./runtime-inventory-profile";

const PRODUCT_BASE = requireLiveProductURL(
  "Homelab Runtime product",
  firstProductURL(
    process.env.HOMELAB_RUNTIME_E2E_PRODUCT_URL,
    process.env.HOMELAB_E2E_PRODUCT_URL,
    process.env.PLAYWRIGHT_BASE_URL,
  ) || "https://homelab.kombify.io",
);
const API_BASE = requireLiveProductURL(
  "Homelab Runtime API",
  firstProductURL(
    process.env.HOMELAB_RUNTIME_E2E_API_URL,
    process.env.HOMELAB_API_URL,
    PRODUCT_BASE,
  ) || PRODUCT_BASE,
);
const SESSION_COOKIE_NAME =
  process.env.HOMELAB_E2E_SESSION_COOKIE_NAME ?? "homelab_session";
const RUNTIME_AUTH_OPTIONS = {
  productBase: PRODUCT_BASE,
  apiBase: API_BASE,
  sessionCookieName: SESSION_COOKIE_NAME,
};
const INVENTORY_TOOLS = [
  "get_stack_operations",
  "list_servers",
  "list_services",
  "server_access_context",
  "server_health",
].sort();
const INVENTORY_EXPECTATION = runtimeInventoryExpectation(process.env);
const EARLY_ACCESS =
  process.env.HOMELAB_E2E_EXPECTED_CHANNEL?.trim() === "early-access";

// Data protection profile journey step (DATA-ARCHITECTURE.md §5.6). Set only
// where the profile chain is switched on: "off" (Homelab verification off),
// "standard", or the axes of the test user's profile joined by "+" ("eu",
// "zero", "eu+zero"). The read goes through the Gateway, which signs the
// profile; the product origin never carries one.
const EXPECTED_DATA_PROFILE =
  process.env.HOMELAB_E2E_EXPECTED_DATA_PROFILE?.trim().toLowerCase() ?? "";
const allRoles: RuntimeAuthRole[] = ["oneliner", "remote", "cloud"];
const selectableRoles: RuntimeAuthRole[] = [...allRoles, "free"];
const roles = runtimeAuthRolesFromEnv(
  process.env.HOMELAB_RUNTIME_E2E_AUTH_ROLES,
);

type WizardPageContext = {
  surface?: string;
  route?: string;
  page?: { facts?: Record<string, string> };
};
type ContextWindow = Window & { __wizardContexts?: WizardPageContext[] };

test("Render refuses file bytes and requires authentication for artifact metadata", async ({
  request,
}) => {
  test.skip(
    process.env.HOMELAB_E2E_EXPECT_RENDER_DOWNLOAD_DENIAL !== "1",
    "select only for a Render-hosted product origin",
  );
  // Installers and exports remain forbidden on Render. Agent routes authorize
  // Cloudflare/R2 delivery with bounded metadata, so anonymous requests must
  // stop at authentication rather than being mistaken for file downloads.
  const cases = [
    { method: "GET", route: "/install.sh", status: 503 },
    { method: "GET", route: "/install.ps1", status: 503 },
    {
      method: "GET",
      route: "/api/v1/stacks/render-download-probe/export",
      accept: "application/json",
      status: 503,
    },
    {
      method: "GET",
      route: "/api/v1/stacks/render-download-probe/export",
      accept: "application/yaml",
      status: 503,
    },
    { method: "POST", route: "/api/v1/agent/binary/linux/amd64", status: 401 },
    {
      method: "POST",
      route: "/api/v1/agent/stackkit-release/linux/amd64",
      status: 401,
    },
  ];
  for (const entry of cases) {
    for (const range of ["", "bytes=0-0"]) {
      const response = await request.fetch(`${API_BASE}${entry.route}`, {
        method: entry.method,
        headers: {
          Accept: entry.accept ?? "*/*",
          ...(range ? { Range: range, "If-None-Match": '"probe"' } : {}),
        },
      });
      expect(response.status(), `${entry.method} ${entry.route} ${range}`).toBe(
        entry.status,
      );
      expect(response.headers()["content-type"]).toContain("application/json");
      expect(response.headers()["content-disposition"]).toBeUndefined();
      expect(response.headers()["content-range"]).toBeUndefined();
      expect(response.headers()["x-kombify-artifact-sha256"]).toBeUndefined();
      const body = await response.body();
      expect(body.length).toBeLessThan(1024);
      const error = JSON.parse(body.toString()).error;
      if (entry.status === 503) {
        expect(error.details.reason_code).toBe("render_downloads_forbidden");
      } else {
        expect(error.code).toBe("UNAUTHORIZED");
      }
    }
  }
  expect((await request.get(`${API_BASE}/api/v1/health`)).status()).toBe(200);
});

test("the Companion follows live wizard use-case choices", async ({ page }) => {
  test.skip(!roles.includes("cloud"), "the cloud runtime role is not selected");
  const bootstrapFailures: string[] = [];
  page.on("response", async (response) => {
    const pathname = new URL(response.url()).pathname;
    if (
      response.status() < 400 ||
      !/\/(homelab|features|use-cases)$/.test(pathname)
    )
      return;
    const body = await response.json().catch(() => undefined);
    const code = body?.error?.code ?? body?.code ?? body?.error;
    bootstrapFailures.push(
      `${pathname} HTTP ${response.status()}${
        typeof code === "string" && /^[a-zA-Z0-9_-]+$/.test(code)
          ? ` ${code}`
          : ""
      }`,
    );
  });
  page.on("requestfailed", (request) => {
    const pathname = new URL(request.url()).pathname;
    if (/\/(homelab|features|use-cases)$/.test(pathname)) {
      bootstrapFailures.push(`${pathname} ${request.failure()?.errorText}`);
    }
  });
  // Observe the real host -> panel message, without intercepting any product
  // API or retaining the panel's authentication messages.
  await page.addInitScript(() => {
    (window as ContextWindow).__wizardContexts = [];
    window.addEventListener("message", (event) => {
      const message = event.data;
      if (message?.type !== "kombify:panel-bridge") return;
      const envelope =
        message.kind === "context.set"
          ? message.payload
          : message.kind === "host.init"
            ? message.payload?.context
            : undefined;
      if (envelope?.context)
        (window as ContextWindow).__wizardContexts?.push(envelope.context);
    });
  });
  await authenticateRuntimeUser("cloud", page, RUNTIME_AUTH_OPTIONS);
  // The wizard itself, without the choice between existing and new targets.
  await page.goto("/stacks/new?target=new");
  await expect(page.getByTestId("creation-goals"))
    .toBeVisible()
    .catch((cause) => {
      throw new Error(
        `wizard bootstrap failed: ${bootstrapFailures.join("; ")}`,
        { cause },
      );
    });
  await page.locator("[data-kombify-companion-launcher]").click();
  const current = async () => {
    for (const frame of page.frames()) {
      const context = await frame
        .evaluate(() => (window as ContextWindow).__wizardContexts?.at(-1))
        .catch(() => undefined);
      if (context?.surface === "homelab") return context;
    }
    return undefined;
  };
  await expect
    .poll(async () => (await current())?.page?.facts?.wizardStep)
    .toBe("goals");
  const initial = await current();
  expect(initial?.route).toBe("/stacks/new");
  expect(initial?.page?.facts?.availableUseCases?.split("+")).toEqual(
    expect.arrayContaining(["media", "files"]),
  );
  expect(initial?.page?.facts?.mediaOptions?.split("+")).toContain(
    "app:jellyfin",
  );
  expect(initial?.page?.facts?.filesOptions?.split("+")).toContain(
    "app:paperless-ngx",
  );
  // These choices remain in the tab's wizard draft. Never submit a run or
  // create infrastructure during this context regression journey. The card
  // toggle reads wizard.goals.add/remove followed by the card title.
  for (const name of ["Media Streaming", "Documents & Files"]) {
    const remove = page.getByRole("button", {
      name: `Remove from your kit ${name}`,
      exact: true,
    });
    const id = name === "Media Streaming" ? "media" : "files";
    if (await remove.isVisible()) await remove.click();
    await expect
      .poll(
        async () =>
          (await current())?.page?.facts?.selectedUseCases?.split("+") ?? [],
      )
      .not.toContain(id);
    await page
      .getByRole("button", { name: `Add to your kit ${name}`, exact: true })
      .click();
    await expect
      .poll(
        async () =>
          (await current())?.page?.facts?.selectedUseCases?.split("+") ?? [],
      )
      .toContain(id);
  }
  await expect
    .poll(
      async () =>
        (await current())?.page?.facts?.selectedUseCases?.split("+") ?? [],
    )
    .toEqual(expect.arrayContaining(["media", "files"]));
  await leaveGoalsStep(page);
  await expect
    .poll(async () => (await current())?.page?.facts?.wizardStep)
    .toBe("server");
  await leaveCreation(page);
  await expect.poll(async () => (await current())?.route).toBe("/settings");
  expect((await current())?.page?.facts?.wizardStep).toBeUndefined();
});

test.describe.serial("Runtime Auth0 smoke", () => {
  for (const role of roles) {
    test(`${role} user can create a Homelab Runtime browser session`, async ({
      page,
    }) => {
      const ownPropertyErrors: string[] = [];
      page.on("pageerror", (error) => {
        if (/Object\.hasOwn is not a function/.test(error.message)) {
          ownPropertyErrors.push(error.message);
        }
      });
      const auth = await authenticateRuntimeUser(
        role,
        page,
        RUNTIME_AUTH_OPTIONS,
      );
      expect(auth.token).toBeTruthy();
      await expect(page.getByText("Session Expired")).toHaveCount(0);
      if (process.env.HOMELAB_RUNTIME_E2E_USE_CASE_PLACEMENT === "1") {
        test.setTimeout(300_000);
        await verifyBuilderPlan(page);
        await verifyUseCasePlacement(page);
      }
      const whoami = await fetchBrowserWhoAmI(page);
      expect(whoami.status).toBe(200);
      await test.step("the hosted control plane installs no host software for a signed-in person", () =>
        verifyHostInstallRefused(auth.token),
      );
      await test.step("a maintenance cancel on a server the person does not own answers one refusal", () =>
        verifyMaintenanceCancelRefusedOnce(auth.token),
      );
      if (role === "cloud") {
        if (INVENTORY_EXPECTATION) {
          assertCanonicalDemoPrincipal(whoami.body);
        }
        const gateway = await captureGatewayApiSession(page);
        await verifyTestTenantBoundary(gateway, whoami.body);
        if (INVENTORY_EXPECTATION) {
          await verifyCloudInventoryCore(page, auth.token);
        } else {
          await verifyCanonicalCloudRuntimeCore(page, gateway);
        }
        await verifyConnectClientList(page);
        if (EXPECTED_DATA_PROFILE) {
          await verifyDataProfile(page, EXPECTED_DATA_PROFILE);
        }
        await verifyExistingTargetsFirst(page, gateway);
        await verifyCreationProcesses(page, gateway);
        await page.goto("/stacks/new", { waitUntil: "domcontentloaded" });
        await openNewServerWizard(page);
        await expect(page).toHaveURL(/[?&]step=goals(&|$)/);
        const storage = page.getByTestId("easy-feature-storage");
        await expect(storage).toBeVisible();
        if ((await storage.getAttribute("data-plan")) === "available") {
          await storage
            .getByRole("button", {
              name: /^Add to your kit /,
              pressed: false,
            })
            .click();
        }
        await expect(storage).toHaveAttribute("data-plan", /^(included|required)$/);
        await leaveGoalsStep(page);
        await expect(page.getByTestId("easy-step-2")).toBeVisible();
        await verifyStepNavigation(page);
        await leaveCreation(page);
      }
      expect(ownPropertyErrors).toEqual([]);
    });
  }

  test("cloud user can create a session through the Windows browser handoff login URL", async ({
    page,
  }) => {
    const identifierSubmissions: boolean[] = [];
    page.on("request", (request) => {
      const url = new URL(request.url());
      if (
        url.origin !== "https://login.kombify.io" ||
        url.pathname !== "/u/login/identifier" || request.method() !== "POST"
      ) return;
      const fields = new URLSearchParams(request.postData() ?? "");
      if (fields.has("username")) {
        identifierSubmissions.push(Boolean(fields.get("username")));
      }
    });
    const auth = await authenticateRuntimeUser("cloud", page, {
      ...RUNTIME_AUTH_OPTIONS,
      entryPath:
        "/api/v2/auth/login?return_to=%2Fstacks&client=windows&open_browser=1",
    });
    expect(identifierSubmissions).toContain(true);
    expect(identifierSubmissions).not.toContain(false);
    expect(auth.token).toBeTruthy();
    await expect(page.getByText("Session Expired")).toHaveCount(0);
    const whoami = await fetchBrowserWhoAmI(page);
    expect(whoami.status).toBe(200);
    if (INVENTORY_EXPECTATION) {
      assertCanonicalDemoPrincipal(whoami.body);
    }
  });
});

// The handoff is a review of wishes; it never starts provider work. The
// Builder plan keeps its own server-side creation draft
// (src/lib/wizard/draft-storage.ts), separate from the normal one.
async function verifyBuilderPlan(page: import("@playwright/test").Page) {
  const draftWrites: Array<{ key: string; method: string; body: any }> = [];
  const observeDraft = (request: import("@playwright/test").Request) => {
    const match = new URL(request.url()).pathname.match(
      /\/creation\/drafts\/([^/]+)$/,
    );
    if (!match?.[1] || request.method() === "GET") return;
    let body: any;
    try {
      body = request.postDataJSON();
    } catch {
      body = null;
    }
    draftWrites.push({
      key: decodeURIComponent(match[1]),
      method: request.method(),
      body,
    });
  };
  page.on("request", observeDraft);
  await page.goto(
    "/stacks/new?builder-plan=photos%3Alocal%2Cdocuments%3Acloud%2Cwebsite%3Amanaged%2Cmedia%3Alocal&builder-session=12345678-1234-4123-8123-123456789abc",
  );
  await expect(
    page.getByRole("heading", { name: "Review your Builder plan" }),
  ).toBeVisible();
  await expect(
    page.getByText("This idea is not yet available as a wizard prefill."),
  ).toBeVisible();
  await page.getByRole("checkbox", { name: "Media", exact: true }).uncheck();
  await page
    .getByLabel("Preferred location for Documents")
    .selectOption("local");
  await page.getByRole("button", { name: "Open creation wizard" }).click();
  await expect(page.getByTestId("easy-step-1")).toBeVisible({
    timeout: 180_000,
  });
  await expect(page.getByLabel("Your Builder plan")).toBeFocused();
  await expect(
    page.getByRole("button", { name: "Remove from your kit Photo Memories", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Add to your kit Media Streaming", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", {
      name: "Remove from your kit Documents & Files",
    }),
  ).toBeVisible();
  await expect(page.getByLabel("Your Builder plan")).toContainText(
    "Website — Managed service",
  );
  const builderKey = `stack-builder-${new URL(page.url()).searchParams.get("builder-session")}`;
  await page
    .getByRole("button", { name: "Remove from your kit Photo Memories" })
    .click();
  await expect
    .poll(() =>
      draftWrites.some(
        ({ key, method, body }) =>
          key === builderKey &&
          method === "PUT" &&
          body?.answers?.goals?.photos === false,
      ),
    )
    .toBe(true);
  await page.reload();
  await expect(page.getByTestId("easy-step-1")).toBeVisible({
    timeout: 180_000,
  });
  await expect(page.getByLabel("Your Builder plan")).toContainText(
    "Documents — At home",
  );
  await expect(
    page.getByRole("button", { name: "Add to your kit Photo Memories" }),
  ).toBeVisible();
  await leaveGoalsStep(page);
  await expect(page.getByTestId("easy-step-2")).toBeVisible();
  // The Builder plan never writes or discards the normal creation draft.
  expect(
    draftWrites.filter(({ key }) => key !== builderKey).map(({ key }) => key),
  ).toEqual([]);
  page.off("request", observeDraft);
  await leaveCreation(page);
}

// Cloud's use-case handoff opens the creation wizard with the use case
// selected; the owner's existing servers are offered on its Server step,
// next to a new server. A chosen server that runs a StackKit takes the use
// case through it with its verified distribution. There is no separate target
// page and no "Change target" control. Real owner reads and planner responses;
// no API or browser routes are replaced.
async function verifyUseCasePlacement(page: import("@playwright/test").Page) {
  const plans: Array<{ stack: string; goals: string[]; body: any }> = [];
  const observe = async (response: import("@playwright/test").Response) => {
    if (
      !new URL(response.url()).pathname.endsWith(
        "/api/v1/unifier/layout/recommendations",
      )
    )
      return;
    if (!response.ok()) return;
    const request = response.request().postDataJSON();
    const body = await response.json();
    plans.push({
      stack: request.stack_id,
      goals: request.goals,
      body: body.data ?? body,
    });
  };
  page.on("response", observe);
  try {
    await page.goto("/stacks/new?use-case=vault", {
      waitUntil: "domcontentloaded",
    });
    await expect(page.getByTestId("easy-step-1")).toBeVisible({
      timeout: 180_000,
    });
    await expect(page.getByTestId("use-case-target-back")).toHaveCount(0);
    // One homelab per person: the sidebar adds use cases, never a homelab.
    await expect(page.getByRole("link", { name: "Add use cases" })).toBeVisible();
    await expect(page.getByRole("link", { name: "Create homelab" })).toHaveCount(0);
    await expect(
      page
        .getByTestId("creation-goals")
        .locator('[aria-pressed="true"]')
        .first(),
    ).toBeVisible();
    await leaveGoalsStep(page);
    const homelab = await openServerChoice(page);
    if (homelab) {
      const chosen = homelab.locator(
        '[data-testid="homelab-server"]:has(input:checked)',
      );
      if (await chosen.count()) {
        await expect(page).toHaveURL(/[?&]target=server(%3A|:)/);
        await expect(page.getByTestId("server-provisioning-step")).toHaveCount(
          0,
        );
        const stackkit = (await chosen.getAttribute("data-has-stackkit")) === "true";
        if (stackkit) {
          await expect
            .poll(() =>
              plans.some(
                (entry) =>
                  entry.goals.length === 1 && entry.goals[0] === "vault",
              ),
            )
            .toBe(true);
          for (const id of [3, 4, 5])
            await expect(page.getByTestId(`wizard-step-${id}`)).toHaveAttribute(
              "data-state",
              "inactive",
            );
        }
      }
      // A new server stays one click away on the same step.
      await page.getByTestId("homelab-server-new").click();
      await expect(page).toHaveURL(/[?&]target=new(&|$)/);
    }
    await expect(page.getByTestId("server-provisioning-step")).toBeVisible();
    await expect(page.getByTestId("wizard-step-3")).not.toHaveAttribute(
      "data-state",
      "inactive",
    );
    await expect(page).toHaveURL(
      /[?&]use-case=vault(?:&|$)/,
    );
    await leaveCreation(page);
  } finally {
    page.off("response", observe);
  }
}

// The Server step once the owner's servers are read: their homelab's servers
// with a new server beside them, or, without any, the new server alone.
// Returns the homelab region when the owner has servers.
async function openServerChoice(page: import("@playwright/test").Page) {
  await expect(page.getByTestId("easy-step-2")).toBeVisible();
  const homelab = page.getByTestId("homelab-servers");
  await expect(
    page
      .locator(
        '[data-testid="homelab-servers"] [role="radiogroup"], [data-testid="server-provisioning-step"]',
      )
      .first(),
  ).toBeVisible({ timeout: 180_000 });
  if (!(await homelab.count())) return null;
  await expect(homelab.locator('input[type="radio"]:checked')).toHaveCount(1);
  return homelab;
}

// Use cases a person adds start in the same wizard: one use case is chosen,
// then the Server step names the servers of their homelab.
async function selectStorageAndOpenServerStep(
  page: import("@playwright/test").Page,
) {
  await expect(page.getByTestId("easy-step-1")).toBeVisible({
    timeout: 180_000,
  });
  const storage = page.getByTestId("easy-feature-storage");
  await expect(storage).toBeVisible();
  if ((await storage.getAttribute("data-plan")) === "available") {
    await storage
      .getByRole("button", { name: /^Add to your kit /, pressed: false })
      .click();
  }
  await leaveGoalsStep(page);
  return openServerChoice(page);
}

// The wizard keeps the owner's answers and step on the server so a reload,
// another frame or another device resumes them (src/lib/wizard/draft-storage.ts);
// its own "Leave page" dialog ends that draft. A page.goto accepts the
// browser's leave prompt instead and keeps the draft, so the next creation
// entry would resume at the step reached here rather than open at Goals.
// Called on the wizard past Goals.
async function leaveCreation(page: import("@playwright/test").Page) {
  // Leaving ends the draft, including a save still pending from the last step.
  const discarded = page.waitForResponse(
    (response) =>
      response.request().method() === "DELETE" &&
      /\/creation\/drafts\/[^/]+$/.test(new URL(response.url()).pathname),
  );
  await page.getByRole("link", { name: "Settings", exact: true }).click();
  await page
    .getByRole("alertdialog")
    .getByRole("button", { name: "Leave page", exact: true })
    .click();
  await expect(page).toHaveURL(/\/settings(?:[?#]|$)/);
  await expect(page.getByTestId("easy-wizard")).toHaveCount(0);
  expect((await discarded).ok()).toBe(true);
}

async function openNewServerWizard(page: import("@playwright/test").Page) {
  // The wizard opens at once; existing servers are a choice on its Server step.
  await expect(page.getByTestId("easy-wizard")).toBeVisible({
    timeout: 180_000,
  });
  await expect(page.getByTestId("use-case-target-back")).toHaveCount(0);
}

// Use cases go onto the owner's existing servers before a new one is offered
// (kombify-Techstack-8m9s.1): Apps offers "Add use cases" with any
// number of StackKits, and on the Server step a server that runs a StackKit
// is chosen first, which leaves Access, Users and Login with that StackKit.
// Real owner reads only; nothing is submitted.
async function verifyExistingTargetsFirst(
  page: import("@playwright/test").Page,
  gateway: RuntimeGatewaySession,
) {
  const listed = await authenticatedJSON(gateway, "/api/v1/stacks");
  const rows = listed.body?.data ?? listed.body;
  const stacks = { count: Array.isArray(rows) ? rows.length : 0 };
  if (stacks.count > 0) {
    await page.goto("/apps", { waitUntil: "domcontentloaded" });
    await expect(page.getByTestId("add-use-cases-button")).toBeVisible({
      timeout: 60_000,
    });
  }
  await page.goto("/use-cases/new", { waitUntil: "domcontentloaded" });
  await expect(page.getByTestId("use-case-target-back")).toHaveCount(0);
  const serverStepKept = page.waitForResponse(
    (response) =>
      response.request().method() === "PUT" &&
      /\/creation\/drafts\/[^/]+$/.test(new URL(response.url()).pathname) &&
      response.request().postDataJSON()?.step === "server",
    { timeout: 180_000 },
  );
  // Read only before the reload; an account without a server ends earlier.
  serverStepKept.catch(() => undefined);
  const homelab = await selectStorageAndOpenServerStep(page);
  if (!homelab) {
    expect(stacks.count).toBe(0);
    return leaveCreation(page);
  }
  const ready = homelab.locator(
    '[data-testid="homelab-server"][data-state="ready"][data-has-stackkit="true"]',
  );
  if ((await ready.count()) === 0) return leaveCreation(page);
  await ready.first().click();
  await expect(page).toHaveURL(/[?&]target=server(%3A|:)/);
  for (const id of [3, 4, 5])
    await expect(page.getByTestId(`wizard-step-${id}`)).toHaveAttribute(
      "data-state",
      "inactive",
    );
  // The choice survives a reload once the wizard has kept the step. A reload
  // before that cancels the save, which the browser's leave prompt warns about.
  expect((await serverStepKept).ok()).toBe(true);
  await page.reload({ waitUntil: "domcontentloaded" });
  await expect(page.getByTestId("easy-step-2")).toBeVisible({ timeout: 60_000 });
  await expect(
    page.locator('[data-testid="homelab-server"]:has(input:checked)'),
  ).toHaveCount(1, { timeout: 180_000 });
  await leaveCreation(page);
}

// Each creation process shows only the steps it can change (kombify-Techstack-8m9s.3
// and .4): adding a server asks for the use cases and the server, a new StackKit
// from that page also for access and users, and the homelab settings act on Users
// and Login. A server the owner started from that cannot be used is named instead
// of silently replaced. Real owner reads only; nothing is submitted.
async function verifyCreationProcesses(
  page: import("@playwright/test").Page,
  gateway: RuntimeGatewaySession,
) {
  const stepState = (id: number, state: string) =>
    expect(page.getByTestId(`wizard-step-${id}`)).toHaveAttribute(
      "data-state",
      state,
    );
  await page.goto("/use-cases/new?server=no-such-server", {
    waitUntil: "domcontentloaded",
  });
  if (await selectStorageAndOpenServerStep(page))
    await expect(page.getByTestId("use-case-preferred-skipped")).toBeVisible();
  await leaveCreation(page);

  const listed = await authenticatedJSON(gateway, "/api/v1/stacks");
  const rows = listed.body?.data ?? listed.body;
  const stackId = Array.isArray(rows) ? rows[0]?.id : undefined;
  if (!stackId) return;

  await page.goto(`/stacks/${encodeURIComponent(stackId)}/servers/new`, {
    waitUntil: "domcontentloaded",
  });
  await expect(page.getByTestId("easy-step-1")).toBeVisible({ timeout: 60_000 });
  await stepState(1, "current");
  for (const id of [3, 4, 5]) await stepState(id, "inactive");
  // One more server needs no new use case; without one there is nothing to
  // configure, and Next opens the Server step at once.
  const next = page.getByTestId("wizard-next");
  await expect(next).not.toHaveAttribute("aria-disabled", "true");
  await next.click();
  await expect(page.getByTestId("easy-step-2")).toBeVisible();
  await page.locator(".advanced-trigger").click();
  await page
    .locator("button[aria-pressed]", { hasText: /New StackKit/i })
    .click();
  for (const id of [3, 4]) await stepState(id, "upcoming");
  await stepState(5, "inactive");
  await leaveCreation(page);

  // The module a host frames answers on its own route: Cloud's popup opens it.
  await page.goto(
    "/embed/creation?embedded=true&host_navigation=true&process=add-use-case&frame=sheet&use-case=vault",
    { waitUntil: "domcontentloaded" },
  );
  await expect(page.getByTestId("creation-embed")).toHaveAttribute(
    "data-process",
    "add-use-case",
    { timeout: 60_000 },
  );
  await expect(page.getByTestId("easy-wizard")).toBeVisible({
    timeout: 180_000,
  });
  await expect(page.getByTestId("use-case-target-back")).toHaveCount(0);
  // A use case opened there asks where it runs first, then that use case
  // alone; on a server of the homelab nothing else is asked.
  await expect(page.getByTestId("easy-step-2")).toBeVisible();
  await stepState(1, "current");
  await expect(page).toHaveURL(/[?&]step=server(&|$)/);
  // Without a ready server of the homelab the step waits for a new one.
  if (
    (await page.getByTestId("wizard-next").getAttribute("aria-disabled")) !==
    "true"
  ) {
    await page.getByTestId("wizard-next").click();
    await expect(page.getByTestId("easy-step-1")).toBeVisible();
    await expect(page.locator("[data-card-id]")).toHaveCount(1);
    await expect(page.locator('[data-card-id="vault"]')).toBeVisible();
  }

  await page.goto("/settings/homelab", { waitUntil: "domcontentloaded" });
  const settingsEmpty = page.getByTestId("homelab-settings-empty");
  await expect(
    page.getByTestId("homelab-settings-users").or(settingsEmpty),
  ).toBeVisible({ timeout: 60_000 });
  if (await settingsEmpty.isVisible()) return;
  for (const id of [1, 2, 3]) await stepState(id, "inactive");
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("homelab-settings-login")).toBeVisible();
  await page.getByTestId("wizard-step-4-select").click();
  await expect(page.getByTestId("homelab-settings-users")).toBeVisible();
}

// Steps already reached open from the stepper and from the browser history,
// the step is in the address and survives a reload (kombify-Techstack-8m9s.2).
async function verifyStepNavigation(page: import("@playwright/test").Page) {
  const current = (id: number) =>
    expect(page.getByTestId(`wizard-step-${id}`)).toHaveAttribute(
      "data-state",
      "current",
    );
  await expect(page).toHaveURL(/[?&]step=server(&|$)/);
  await expect(page.getByTestId("wizard-step-3-select")).toHaveCount(0);
  // A step already reached says in one line what it holds.
  await expect(page.getByTestId("wizard-step-1-summary")).not.toBeEmpty();
  await page.getByTestId("wizard-step-1-select").click();
  await current(1);
  await expect(page.getByTestId("easy-step-1")).toBeVisible();
  await expect(page).toHaveURL(/[?&]step=goals(&|$)/);
  await page.goBack();
  await current(2);
  await expect(page.getByTestId("easy-step-2")).toBeVisible();
  await page.goBack();
  await current(1);
  await page.goForward();
  await current(2);
  await expect(page.getByTestId("easy-step-2")).toBeVisible();
  await expect(page.getByText(/Leave this page\?/)).toHaveCount(0);
  await page.reload({ waitUntil: "domcontentloaded" });
  await expect(page.getByTestId("easy-step-2")).toBeVisible({ timeout: 60_000 });
  await current(2);
}

// A missing Box route must leave the existing Connect clients and counts intact
// (platform-ezugz.4). Observe both real Gateway reads; no API replacement.
async function verifyConnectClientList(page: import("@playwright/test").Page) {
  const [clients, edges, servers] = await Promise.all([
    page.waitForResponse(
      (response) => new URL(response.url()).pathname === "/v1/connect/devices",
      { timeout: 20_000 },
    ),
    page.waitForResponse(
      (response) =>
        new URL(response.url()).pathname === "/v1/connect/edge-devices",
      { timeout: 20_000 },
    ),
    page.waitForResponse((response) => isUIAPIURL(response.url(), "servers"), {
      timeout: 20_000,
    }),
    page.goto("/dashboard", { waitUntil: "domcontentloaded" }),
  ]);
  if (!clients.ok()) return;
  const body = await clients.json();
  const devices = body.devices as { device_id: string; display_name: string }[];
  expect(Array.isArray(devices)).toBe(true);
  // The Dashboard's devices panel is the one list of the homelab's clients.
  const section = page.getByTestId("dashboard-people");
  for (const device of devices) {
    await expect(
      section.getByText(device.display_name, { exact: true }).first(),
    ).toBeVisible();
  }
  if ([403, 404, 503].includes(edges.status())) {
    await expect(
      section.getByText("Box devices are unavailable here.", { exact: false }),
    ).toHaveCount(0);
    await expect(
      section.getByText("Could not refresh Box devices", { exact: false }),
    ).toHaveCount(0);
    // The devices source answered, so its section shows no error state.
    await expect(section.getByTestId("devices-state")).toHaveCount(0);
    // When the server source answered too, the server list remains visible.
    if (servers.ok()) {
      await expect(page.getByTestId("server-inventory-panel")).toBeVisible();
    }
  }
}

// The general live Auth0 smoke follows the canonical runtime authorities
// (verifyCanonicalCloudRuntimeCore). The older exact local-anchor profile
// retains this REST/MCP compatibility proof until that fixture is migrated
// independently.
async function verifyCloudInventoryCore(
  page: Parameters<typeof authenticateRuntimeUser>[1],
  token: string,
) {
  const servers = await authenticatedJSON(token, "/api/v1/inventory/servers");
  const services = await authenticatedJSON(token, "/api/v1/inventory/services");
  const initialize = await authenticatedJSON(token, "/api/v1/mcp", {
    method: "POST",
    headers: {
      Accept: "application/json, text/event-stream",
      "MCP-Protocol-Version": "2025-11-25",
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: "p1-initialize",
      method: "initialize",
      params: {
        protocolVersion: "2025-11-25",
        capabilities: {},
        clientInfo: { name: "homelab-p1-gate", version: "1" },
      },
    }),
  });
  const tools = await authenticatedJSON(token, "/api/v1/mcp", {
    method: "POST",
    headers: {
      Accept: "application/json, text/event-stream",
      "MCP-Protocol-Version": "2025-11-25",
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: "p1-tools",
      method: "tools/list",
      params: {},
    }),
  });
  const listServers = await authenticatedJSON(token, "/api/v1/mcp", {
    method: "POST",
    headers: {
      Accept: "application/json, text/event-stream",
      "MCP-Protocol-Version": "2025-11-25",
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: "p1-list-servers",
      method: "tools/call",
      params: { name: "list_servers", arguments: {} },
    }),
  });
  const listServices = await authenticatedJSON(token, "/api/v1/mcp", {
    method: "POST",
    headers: {
      Accept: "application/json, text/event-stream",
      "MCP-Protocol-Version": "2025-11-25",
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: "p1-list-services",
      method: "tools/call",
      params: { name: "list_services", arguments: {} },
    }),
  });

  const actualTools = Array.isArray(tools.body?.result?.tools)
    ? tools.body.result.tools
        .map((tool: { name?: unknown }) => String(tool?.name ?? "").trim())
        .filter(Boolean)
        .sort()
    : [];
  expect(actualTools).toEqual(INVENTORY_TOOLS);
  expect(initialize.body?.result?.protocolVersion).toBe("2025-11-25");
  expect(listServers.body?.result?.isError).not.toBe(true);
  expect(listServices.body?.result?.isError).not.toBe(true);

  const restServerIDs = inventoryIDs(servers.body, "servers", true);
  const restServiceIDs = inventoryIDs(services.body, "services", true);
  const exactInventory = INVENTORY_EXPECTATION
    ? assertRuntimeInventoryExpectation(
        INVENTORY_EXPECTATION,
        servers.body,
        services.body,
      )
    : null;
  expect(
    restServerIDs.length,
    "P1 inventory proof requires at least one real REST server",
  ).toBeGreaterThan(0);
  expect(
    restServiceIDs.length,
    "P1 inventory proof requires at least one real REST service",
  ).toBeGreaterThan(0);
  const mcpServerIDs = inventoryIDs(
    listServers.body?.result?.structuredContent,
    "servers",
    false,
  );
  const mcpServiceIDs = inventoryIDs(
    listServices.body?.result?.structuredContent,
    "services",
    false,
  );
  expect(mcpServerIDs).toEqual(restServerIDs);
  expect(mcpServiceIDs).toEqual(restServiceIDs);
  if (INVENTORY_EXPECTATION && exactInventory) {
    const exactMCPInventory = assertRuntimeInventoryExpectation(
      INVENTORY_EXPECTATION,
      listServers.body?.result?.structuredContent,
      listServices.body?.result?.structuredContent,
    );
    expect(mcpServerIDs).toEqual(exactInventory.serverIds);
    expect(mcpServiceIDs).toEqual(exactInventory.serviceIds);
    expect(exactMCPInventory.semantic).toEqual(exactInventory.semantic);
  }
  expect(
    mcpServerIDs.length,
    "P1 inventory proof requires at least one MCP server",
  ).toBeGreaterThan(0);
  expect(
    mcpServiceIDs.length,
    "P1 inventory proof requires at least one MCP service",
  ).toBeGreaterThan(0);

  const artifactsDir = path.resolve(
    process.env.RUNTIME_E2E_ARTIFACTS_DIR ?? "../artifacts/runtime-e2e",
  );
  await mkdir(artifactsDir, { recursive: true });
  const stackOperationStatuses: number[] = [];
  page.on("response", (response) => {
    if (isStackOperationsURL(response.url())) {
      stackOperationStatuses.push(response.status());
    }
  });
  const stacksResponsePromise = page.waitForResponse(
    (response) =>
      response.request().method() === "GET" &&
      isUIAPIURL(response.url(), "stacks"),
    { timeout: 20_000 },
  );
  await page.goto("/dashboard", { waitUntil: "domcontentloaded" });
  const stacksResponse = await stacksResponsePromise;
  assertCandidateUIResponseOrigin(stacksResponse.url());
  expect(stacksResponse.ok()).toBe(true);
  const stackIDs = uiStackIDs(await stacksResponse.json());
  await expect(page.getByTestId("stacks-dashboard")).toBeVisible();
  if (stackIDs.length > 0) {
    await expect(page.getByTestId("stack-action-bar")).toBeVisible();
    await expect
      .poll(() => stackOperationStatuses.some(isHTTP2xx), { timeout: 20_000 })
      .toBe(true);
  }
  await expect(page.getByTestId("stacks-error-panel")).toHaveCount(0);
  // Unattested: the dashboard leg's proof is the assertions above. The image
  // is kept for triage only, so it must not carry the inventory artifact name
  // the gate hashes against the evidence.
  await writeFile(
    path.join(artifactsDir, "p1-dashboard.png"),
    await page.screenshot({ fullPage: true }),
  );

  // The canonical server inventory is an observation surface, not a dashboard
  // control: the dashboard renders the servers the operator acts on, and the
  // authoritative record (with its REST/DOM parity proof) lives on /monitoring.
  const monitoringInventoryResponsePromise = page.waitForResponse(
    (response) =>
      response.request().method() === "GET" &&
      new URL(response.url()).pathname.endsWith("/api/v1/servers"),
    { timeout: 20_000 },
  );
  await page.goto("/monitoring", { waitUntil: "domcontentloaded" });
  const monitoringInventoryResponse = await monitoringInventoryResponsePromise;
  assertCandidateUIResponseOrigin(monitoringInventoryResponse.url());
  expect(monitoringInventoryResponse.ok()).toBe(true);
  await expect(page.getByTestId("monitoring-section-right-now")).toBeVisible();
  await expect(
    page.getByTestId("monitoring-inventory-unavailable"),
  ).toHaveCount(0);
  // Parity is asserted against the authoritative REST record above, so the
  // page cannot pass by rendering a stale or partial population of its own.
  await expect(page.getByTestId("monitoring-node-summary")).toHaveCount(
    restServerIDs.length,
  );
  const dashboardDOMServerIDs = await domInventoryIDs(
    page,
    "monitoring-node-summary",
    "data-server-id",
  );
  expect(dashboardDOMServerIDs).toEqual(restServerIDs);
  expect(
    dashboardDOMServerIDs.length,
    "P1 inventory proof requires a canonical server card",
  ).toBeGreaterThan(0);
  if (INVENTORY_EXPECTATION && exactInventory) {
    await assertExpectedDashboardInventory(page, INVENTORY_EXPECTATION, exactInventory);
  }
  const inventoryScreenshot = await page.screenshot({ fullPage: true });
  await writeFile(
    path.join(artifactsDir, "p1-inventory-monitoring.png"),
    inventoryScreenshot,
  );

  const servicesResponsePromise = page.waitForResponse(
    (response) =>
      response.request().method() === "GET" &&
      isUIAPIURL(response.url(), "registry/services"),
    { timeout: 20_000 },
  );
  const servicesInventoryResponsePromise = page.waitForResponse(
    (response) =>
      response.request().method() === "GET" &&
      isUIAPIURL(response.url(), "inventory/services"),
    { timeout: 20_000 },
  );
  await page.goto("/services", { waitUntil: "domcontentloaded" });
  const [servicesResponse, servicesInventoryResponse] = await Promise.all([
    servicesResponsePromise,
    servicesInventoryResponsePromise,
  ]);
  assertCandidateUIResponseOrigin(servicesResponse.url());
  assertCandidateUIResponseOrigin(servicesInventoryResponse.url());
  expect(servicesResponse.ok()).toBe(true);
  expect(servicesInventoryResponse.ok()).toBe(true);
  const registryServiceIDs = uiRegistryServiceIDs(
    await servicesResponse.json(),
  );
  const uiServiceIDs = inventoryIDs(
    await servicesInventoryResponse.json(),
    "services",
    true,
  );
  expect(uiServiceIDs).toEqual(restServiceIDs);
  await expect(page.getByTestId("services-page")).toBeVisible();
  await expect(page.getByTestId("runtime-service-card")).toHaveCount(
    uiServiceIDs.length,
  );
  await expect(page.getByTestId("runtime-service-list")).toBeVisible();
  await expect(page.getByTestId("inventory-services-error-panel")).toHaveCount(
    0,
  );
  const registryWarningCount = await page
    .getByTestId("registry-services-warning")
    .count();
  expect(registryWarningCount).toBe(0);
  const servicesDOMIDs = await domInventoryIDs(
    page,
    "runtime-service-card",
    "data-service-id",
  );
  expect(servicesDOMIDs).toEqual(restServiceIDs);
  expect(
    servicesDOMIDs.length,
    "P1 inventory proof requires a canonical service card",
  ).toBeGreaterThan(0);
  if (INVENTORY_EXPECTATION && exactInventory) {
    await assertExpectedServicesInventory(page, exactInventory);
  }
  const servicesScreenshot = await page.screenshot({ fullPage: true });
  await writeFile(
    path.join(artifactsDir, "p1-inventory-services.png"),
    servicesScreenshot,
  );

  const evidence = {
    schema_version: 1,
    kind: "homelab-p1-inventory-core",
    result: "PASS",
    head_sha: process.env.GITHUB_SHA ?? "",
    origin: PRODUCT_BASE,
    expectation: {
      profile: INVENTORY_EXPECTATION?.profile ?? null,
      exact_fixture_required: Boolean(INVENTORY_EXPECTATION),
      exact_fixture_verified: Boolean(exactInventory),
    },
    rest: {
      servers_status: servers.status,
      services_status: services.status,
      response_shape_valid: true,
      server_count: restServerIDs.length,
      service_count: restServiceIDs.length,
      server_ids_sha256: idsSha256(restServerIDs),
      service_ids_sha256: idsSha256(restServiceIDs),
    },
    mcp: {
      initialize_status: initialize.status,
      protocol_version: initialize.body?.result?.protocolVersion,
      tools_list_status: tools.status,
      actual_tools: actualTools,
      list_servers_status: listServers.status,
      list_servers_is_error: listServers.body?.result?.isError,
      list_services_status: listServices.status,
      list_services_is_error: listServices.body?.result?.isError,
      response_shape_valid: true,
      server_count: mcpServerIDs.length,
      service_count: mcpServiceIDs.length,
      server_ids_sha256: idsSha256(mcpServerIDs),
      service_ids_sha256: idsSha256(mcpServiceIDs),
      server_ids_match_rest: true,
      service_ids_match_rest: true,
      server_count_matches_rest: true,
      service_count_matches_rest: true,
      semantic_fields_match_rest: Boolean(exactInventory),
    },
    ui: {
      dashboard: {
        // The canonical inventory proof moved to /monitoring; the dashboard
        // surface is still exercised above (rendered, no error panel).
        path: "/monitoring",
        rendered: true,
        backend_origin: new URL(monitoringInventoryResponse.url()).origin,
        backend_status: monitoringInventoryResponse.status(),
        backend_response_shape_valid: true,
        backend_item_count: restServerIDs.length,
        backend_ids_sha256: idsSha256(restServerIDs),
        dom_item_count: dashboardDOMServerIDs.length,
        dom_ids_sha256: idsSha256(dashboardDOMServerIDs),
        dom_ids_match_backend: true,
        dom_count_matches_backend: true,
        legacy_stacks_status: stacksResponse.status(),
        stack_operations_status: stackOperationStatuses.find(isHTTP2xx) ?? null,
        expected_state: "data",
        state_matches_backend: true,
        error_panel_absent: true,
        screenshot_sha256: sha256(inventoryScreenshot),
      },
      services: {
        path: "/services",
        rendered: true,
        backend_origin: new URL(servicesInventoryResponse.url()).origin,
        backend_status: servicesInventoryResponse.status(),
        backend_response_shape_valid: true,
        backend_item_count: uiServiceIDs.length,
        backend_ids_sha256: idsSha256(uiServiceIDs),
        dom_item_count: servicesDOMIDs.length,
        dom_ids_sha256: idsSha256(servicesDOMIDs),
        dom_ids_match_backend: true,
        dom_count_matches_backend: true,
        registry_backend_status: servicesResponse.status(),
        registry_response_shape_valid: true,
        registry_item_count: registryServiceIDs.length,
        registry_warning_absent: registryWarningCount === 0,
        expected_state: "data",
        state_matches_backend: true,
        error_panel_absent: true,
        screenshot_sha256: sha256(servicesScreenshot),
        registry_backend_ok: servicesResponse.ok(),
      },
    },
    verified_at: new Date().toISOString(),
  };
  await writeFile(
    path.join(artifactsDir, "inventory-core-evidence.json"),
    `${JSON.stringify(evidence, null, 2)}\n`,
    "utf8",
  );
}

async function verifyCanonicalCloudRuntimeCore(
  page: Parameters<typeof authenticateRuntimeUser>[1],
  gateway: RuntimeGatewaySession,
) {
  const servers = await authenticatedJSON(gateway, "/api/v1/servers");
  const services = await authenticatedJSON(gateway, "/api/v1/services");
  const cockpit = await authenticatedJSON(gateway, "/api/v1/monitor/cockpit");
  const serverRows = canonicalRows(servers.body, "servers");
  const serviceRows = canonicalRows(services.body, "services");
  const restServerIDs = canonicalRowIDs(serverRows, "servers");
  const restServiceIDs = canonicalRowIDs(serviceRows, "services");
  const expectedServerRef = String(
    process.env.HOMELAB_RUNTIME_E2E_EXPECTED_SERVER_ID ?? "",
  ).trim();
  const expectedServiceCount = Number(
    process.env.HOMELAB_RUNTIME_E2E_EXPECTED_SERVICE_COUNT ?? "0",
  );
  const expectedServer = expectedServerRef
    ? serverRows.find((candidate) =>
        [candidate.id, candidate.name]
          .map((value) => String(value ?? "").trim())
          .includes(expectedServerRef),
      )
    : undefined;
  const cockpitData = requireRecord(
    requireRecord(cockpit.body, "cockpit response").data,
    "cockpit data",
  );
  const selectedKitDeploymentID = String(
    expectedServer?.kit_deployment_id ?? cockpitData.kit_deployment_id ?? "",
  ).trim();

  expect(
    restServerIDs.length,
    "Canonical runtime proof requires at least one real server",
  ).toBeGreaterThan(0);
  if (expectedServerRef) {
    expect(
      expectedServer,
      `Canonical servers omitted id/name ${expectedServerRef}; observed=${JSON.stringify(serverDiagnostic(serverRows))}`,
    ).toBeTruthy();
    expect(String(expectedServer?.environment_class ?? "").toLowerCase()).toBe(
      "cloud",
    );
    expect(String(expectedServer?.offering ?? "").toLowerCase()).toBe(
      "external_vps",
    );
    expect(String(expectedServer?.provider_id ?? "").toLowerCase()).toBe(
      "hostinger",
    );

    const expectedServerID = String(expectedServer?.id ?? "").trim();
    const serverServices = serviceRows.filter(
      (service) => String(service.server_id ?? "").trim() === expectedServerID,
    );
    if (Number.isInteger(expectedServiceCount) && expectedServiceCount > 0) {
      const cockpit = await authenticatedJSON(
        gateway,
        `/api/v1/monitor/cockpit?kit_deployment_id=${encodeURIComponent(String(expectedServer?.kit_deployment_id ?? "").trim())}`,
      );
      expect(
        serverServices,
        `Canonical service authority omitted ${expectedServerRef}; cockpit diagnostic=${JSON.stringify(cockpitServiceDiagnostic(cockpit.body))}`,
      ).toHaveLength(expectedServiceCount);
    }
    for (const service of serverServices) {
      expect(service.target_kind).toBe("server");
      expect(service.management_state).toBe("observed");
      expect(String(service.desired_state ?? "").trim()).not.toBe("");
      expect(String(service.observed_state ?? "").trim()).not.toBe("");
      expect(
        String(
          requireRecord(service.health, "service health").state ?? "",
        ).trim(),
      ).not.toBe("");
      expect(
        [
          service.desired_state,
          service.observed_state,
          requireRecord(service.health, "service health").state,
        ].map((value) => String(value ?? "").toLowerCase()),
      ).not.toContain("migrating");
    }
  }

  const artifactsDir = path.resolve(
    process.env.RUNTIME_E2E_ARTIFACTS_DIR ?? "../artifacts/runtime-e2e",
  );
  await mkdir(artifactsDir, { recursive: true });

  const homelabQuery = selectedKitDeploymentID
    ? `?kit_deployment_id=${encodeURIComponent(selectedKitDeploymentID)}`
    : "";
  await page.goto("/dashboard", {
    waitUntil: "domcontentloaded",
  });
  await expect(page.getByTestId("stacks-dashboard")).toBeVisible();
  await expect(page.getByTestId("stacks-error-panel")).toHaveCount(0);
  if (expectedServiceCount > 0) {
    await expect(page.getByTestId("stack-running-services-kpi")).toContainText(
      `${expectedServiceCount} recorded`,
    );
  }
  await writeFile(
    path.join(artifactsDir, "canonical-dashboard.png"),
    await page.screenshot({ fullPage: true }),
  );

  const monitoringServersResponse = page.waitForResponse(
    (response) =>
      response.request().method() === "GET" &&
      isUIAPIURL(response.url(), "servers"),
    { timeout: 20_000 },
  );
  await page.goto(`/monitoring${homelabQuery}`, {
    waitUntil: "domcontentloaded",
  });
  const monitoringResponse = await monitoringServersResponse;
  expect(monitoringResponse.ok()).toBe(true);
  const monitoringAPIRows = canonicalRows(
    await monitoringResponse.json(),
    "servers",
  );
  const monitoringAPIIDs = canonicalRowIDs(monitoringAPIRows, "servers");
  await expect(
    page.getByTestId("monitoring-inventory-unavailable"),
  ).toHaveCount(0);
  await expect(page.getByTestId("monitoring-node-summary")).toHaveCount(
    monitoringAPIIDs.length,
  );
  const monitoringDOMIDs = await domInventoryIDs(
    page,
    "monitoring-node-summary",
    "data-server-id",
  );
  expect(monitoringDOMIDs).toEqual(monitoringAPIIDs);
  if (expectedServer) {
    const expectedServerID = String(expectedServer.id ?? "").trim();
    await expect(
      page.locator(
        `[data-testid="monitoring-node-summary"][data-server-id="${expectedServerID}"]`,
      ),
    ).toHaveCount(1);
    // Node identity lives on the node's own page; the fleet view carries the
    // three axes and the id it is addressable by.
    await page.goto(`/monitoring/${encodeURIComponent(expectedServerID)}`, {
      waitUntil: "domcontentloaded",
    });
    const identity = page.getByTestId("server-monitoring-identity");
    await expect(identity).toBeVisible({ timeout: 20_000 });
    await expect(identity).toContainText(/cloud/i);
    await expect(identity).toContainText(/external vps/i);
    await expect(identity).toContainText(/hostinger/i);
    await page.goto(`/monitoring${homelabQuery}`, {
      waitUntil: "domcontentloaded",
    });
    await expect(page.getByTestId("monitoring-node-summary")).toHaveCount(
      monitoringAPIIDs.length,
    );
  }
  await writeFile(
    path.join(artifactsDir, "canonical-monitoring.png"),
    await page.screenshot({ fullPage: true }),
  );

  // Leave the previous page first: a late read of its own would match the wait
  // below and lose its body when the navigation commits.
  await page.goto("about:blank");
  // The client replays a 401 or 429 once, so a failed first answer is not the
  // one the page renders.
  const servicesResponse = page.waitForResponse(
    (response) =>
      response.request().method() === "GET" &&
      response.ok() &&
      isUIAPIURL(response.url(), "services"),
    { timeout: 20_000 },
  );
  const applicationsResponse = page.waitForResponse(
    (response) =>
      response.request().method() === "GET" &&
      response.ok() &&
      isUIAPIURL(response.url(), "service-applications"),
    { timeout: 20_000 },
  );
  await page.goto("/services", { waitUntil: "domcontentloaded" });
  const [servicesUIResponse, applicationsUIResponse] = await Promise.all([
    servicesResponse,
    applicationsResponse,
  ]);
  const servicesAPIIDs = canonicalRowIDs(
    canonicalRows(await servicesUIResponse.json(), "services"),
    "services",
  );
  const applications = canonicalRows(
    await applicationsUIResponse.json(),
    "service-applications",
  ).filter((application) => application.system !== true);
  // The list renders only after the inventory loaded; every count below would
  // otherwise pass on an empty page.
  await expect(page.getByTestId("runtime-service-list")).toBeVisible();
  await expect(page.getByTestId("inventory-services-error-panel")).toHaveCount(
    0,
  );
  await expect(page.getByTestId("inventory-rows-rejected")).toHaveCount(0);
  // The page shows one card per application, so its services are components of
  // that card. A service no application claims has to show as a system service,
  // or it would be on no card at all.
  await expect(page.getByTestId("runtime-service-card")).toHaveCount(
    applications.length,
  );
  const applicationDOMIDs = await domInventoryIDs(
    page,
    "runtime-service-card",
    "data-service-id",
  );
  expect(applicationDOMIDs).toEqual(
    applications.map((application) => String(application.application_id)).sort(),
  );
  const componentIDs = new Set<string>(
    applications.flatMap((application) =>
      (application.components ?? []).map((component: { id: unknown }) =>
        String(component.id),
      ),
    ),
  );
  const systemDOMIDs = await domInventoryIDs(
    page,
    "system-service-card",
    "data-service-id",
  );
  expect(systemDOMIDs.filter((id) => componentIDs.has(id))).toEqual([]);
  expect(systemDOMIDs.filter((id) => !servicesAPIIDs.includes(id))).toEqual([]);
  expect(
    servicesAPIIDs.filter(
      (id) => !componentIDs.has(id) && !systemDOMIDs.includes(id),
    ),
  ).toEqual([]);
  expect(servicesAPIIDs).toEqual(restServiceIDs);
  await writeFile(
    path.join(artifactsDir, "canonical-services.png"),
    await page.screenshot({ fullPage: true }),
  );

  await writeFile(
    path.join(artifactsDir, "canonical-runtime-evidence.json"),
    `${JSON.stringify(
      {
        schema_version: 1,
        kind: "homelab-canonical-runtime-live",
        result: "PASS",
        head_sha: process.env.GITHUB_SHA ?? "",
        origin: PRODUCT_BASE,
        server_count: restServerIDs.length,
        service_count: restServiceIDs.length,
        server_ids: restServerIDs,
        service_ids_sha256: idsSha256(restServiceIDs),
        expected_server_ref: expectedServerRef || null,
        resolved_server_id: expectedServer
          ? String(expectedServer.id ?? "").trim()
          : null,
        expected_service_count: expectedServiceCount || null,
        dashboard_matches_api: true,
        monitoring_kit_deployment_id: selectedKitDeploymentID || null,
        monitoring_server_count: monitoringAPIIDs.length,
        monitoring_matches_api: true,
        services_matches_api: true,
        verified_at: new Date().toISOString(),
      },
      null,
      2,
    )}\n`,
    "utf8",
  );
}

function cockpitServiceDiagnostic(body: unknown) {
  const root = requireRecord(body, "cockpit response");
  const data = requireRecord(root.data, "cockpit data");
  const services = Array.isArray(data.services) ? data.services : [];
  return {
    kit_deployment_id: String(data.kit_deployment_id ?? "").trim(),
    count: services.length,
    services: services.map((service, index) => {
      const row = requireRecord(service, `cockpit services[${index}]`);
      return {
        id: String(row.id ?? "").trim(),
        name: String(row.name ?? "").trim(),
        status: String(row.status ?? "").trim(),
        target_server_id: String(row.target_server_id ?? "").trim(),
      };
    }),
  };
}

function serverDiagnostic(rows: Record<string, any>[]) {
  return rows.map((row) => ({
    id: String(row.id ?? "").trim(),
    name: String(row.name ?? "").trim(),
    kit_deployment_id: String(row.kit_deployment_id ?? "").trim(),
    environment_class: String(row.environment_class ?? "").trim(),
    offering: String(row.offering ?? "").trim(),
    provider_id: String(row.provider_id ?? "").trim(),
  }));
}

/**
 * The monitoring start page renders the three orthogonal axes per node, not
 * the node's identity facts: address, domain, OS and StackKit come from the
 * stack operations payload and are asserted on the stack server detail page,
 * which is the surface that still reports them.
 */
// The ids come from the REST read-back of this run, never from the profile.
async function assertExpectedDashboardInventory(
  page: Parameters<typeof authenticateRuntimeUser>[1],
  expectation: RuntimeInventoryExpectation,
  readBack: RuntimeInventoryAssertionResult,
) {
  const card = page.locator(
    `[data-testid="monitoring-node-summary"][data-server-id="${readBack.semantic.server.id}"]`,
  );
  await expect(card).toHaveCount(1);
  const axes = card.getByTestId("monitoring-node-axis");
  await expect(axes).toHaveCount(3);
  await expect(axes.filter({ hasText: /./ })).toHaveCount(3);
  await expect(card.locator('[data-axis="Conn"]')).toHaveText(
    new RegExp(escapeRegExp(expectation.server.connection), "i"),
  );
  await expect(card.locator('[data-axis="Life"]')).toHaveText(
    new RegExp(escapeRegExp(expectation.server.lifecycle), "i"),
  );
  await expect(card.locator('[data-axis="Health"]')).toHaveText(
    new RegExp(escapeRegExp(expectation.server.health), "i"),
  );
}

async function assertExpectedServicesInventory(
  page: Parameters<typeof authenticateRuntimeUser>[1],
  readBack: RuntimeInventoryAssertionResult,
) {
  await expect(page.getByTestId("runtime-service-card")).toHaveCount(
    readBack.serviceIds.length,
  );
  for (const service of readBack.semantic.services) {
    const card = page.locator(
      `[data-testid="runtime-service-card"][data-service-id="${service.id}"]`,
    );
    await expect(card).toHaveCount(1);
    await expect(
      card.getByText(new RegExp(`^${escapeRegExp(service.health)}$`, "i")),
    ).toBeVisible();
    await expect(card.locator("article")).toHaveCount(1);
    await expect(
      card.getByRole("button", { name: "Open", exact: true }),
    ).toBeVisible();
  }
}

async function verifyDataProfile(
  page: import("@playwright/test").Page,
  expected: string,
) {
  const gateway = await captureGatewayApiSession(page);
  const response = await fetch(`${gateway.apiBase}/data-profile`, {
    redirect: "error",
    headers: {
      Accept: "application/json",
      Authorization: `Bearer ${gateway.token}`,
      ...(EARLY_ACCESS ? { "x-kombify-release-channel": "early-access" } : {}),
    },
    signal: AbortSignal.timeout(15_000),
  });
  const body = (await response.json().catch(() => null)) as {
    data?: Record<string, string>;
    reason_code?: string;
    error?: { code?: string };
  } | null;
  if (expected === "off") {
    expect(response.status, "verification off answers 404").toBe(404);
    expect(JSON.stringify(body)).toContain("not active on this deployment");
    return;
  }
  expect(
    response.status,
    `data profile read: ${body?.reason_code ?? body?.error?.code ?? ""}`,
  ).toBe(200);
  const axes = new Set(expected === "standard" ? [] : expected.split("+"));
  expect(body?.data).toMatchObject({
    res: axes.has("eu") ? "eu" : "global",
    ret: axes.has("zero") ? "zero" : "standard",
    loc: "hosted",
    source: "edge",
  });
  test.info().annotations.push({
    type: "data-profile",
    description: JSON.stringify({
      origin: new URL(gateway.apiBase).origin,
      channel: EARLY_ACCESS ? "early-access" : "stable",
      status: response.status,
      res: body?.data?.res,
      ret: body?.data?.ret,
      loc: body?.data?.loc,
      source: body?.data?.source,
    }),
  });
  // Settings › Profile shows the same profile.
  await page.goto("/settings");
  const status = page.getByTestId("data-profile-status");
  await expect(status).toBeVisible();
  await expect(status).toHaveAttribute(
    "data-profile-res",
    body?.data?.res ?? "",
  );
  await expect(status).toHaveAttribute(
    "data-profile-ret",
    body?.data?.ret ?? "",
  );
}

// Both host dependency routes refuse every signed-in person on a hosted
// edition (platform-vijkk). The edge deny answers before the runtime, and a
// Preview mutation admission may refuse the install first; the status read
// passes no mutation gate, so its runtime answer must name the hosted
// refusal. The body names no real dependency, so even a regression installs
// nothing.
async function verifyHostInstallRefused(token: string) {
  for (const [method, endpoint] of [
    ["GET", "/api/v1/autoinstall/status"],
    ["POST", "/api/v1/autoinstall/install"],
  ] as const) {
    const response = await fetch(`${API_BASE}${endpoint}`, {
      method,
      redirect: "error",
      headers: {
        Accept: "application/json",
        Authorization: `Bearer ${token}`,
        ...(EARLY_ACCESS ? { "x-kombify-release-channel": "early-access" } : {}),
        ...(method === "POST" ? { "Content-Type": "application/json" } : {}),
      },
      body: method === "POST" ? JSON.stringify({ dependencies: ["__host_install_refusal_probe__"] }) : undefined,
      signal: AbortSignal.timeout(15_000),
    });
    const text = await response.text();
    expect(response.status, `${method} ${endpoint}`).toBe(403);
    if (method !== "GET" || !(response.headers.get("content-type") ?? "").includes("json")) continue;
    const body = JSON.parse(text);
    expect(body?.error?.details?.reason_code, `${method} ${endpoint}`).toBe("hosted_control_plane");
  }
}

// A maintenance cancel for a server the person does not own is refused once.
// It used to write its 404 and then read the nil server, so a second
// "internal server error" envelope followed the 404 in the same body
// (platform-7r1il). The body must be exactly one JSON refusal.
async function verifyMaintenanceCancelRefusedOnce(token: string) {
  const endpoint = "/api/v1/servers/srv-journey-not-owned/actions/job-journey-not-owned/cancel";
  const response = await fetch(`${API_BASE}${endpoint}`, {
    method: "POST",
    redirect: "error",
    headers: {
      Accept: "application/json",
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
      ...(EARLY_ACCESS ? { "x-kombify-release-channel": "early-access" } : {}),
    },
    body: "{}",
    signal: AbortSignal.timeout(15_000),
  });
  const text = await response.text();
  expect([403, 404], endpoint).toContain(response.status);
  let body: { error?: { code?: string } } | undefined;
  expect(() => { body = JSON.parse(text); }, `${endpoint} answers one JSON refusal`).not.toThrow();
  if (response.status === 404) expect(body?.error?.code, endpoint).toBe("NOT_FOUND");
  // Only a person with the maintenance entitlement reaches the ownership check
  // that wrote the second body; a 403 here says the fixture lacks it.
  if (response.status === 403) test.info().annotations.push({ type: "maintenance-cancel", description: "entitlement refusal; ownership check not reached" });
}

// Servers, stacks and services are read through the Gateway, as the web app
// reads them. The product origin serves no such row to a browser session: only
// an Edge-signed request reaches them (docs/CONFIGURATION.md, "PostgreSQL And
// Provider-Control Runtime Authority"), so the origin answers an empty list.
async function authenticatedJSON(
  session: string | RuntimeGatewaySession,
  endpoint: string,
  init: RequestInit = {},
) {
  const direct = typeof session === "string";
  const token = direct ? session : session.token;
  const url = direct
    ? `${API_BASE}${endpoint}`
    : `${session.apiBase}${endpoint.replace(/^\/api\/v1/, "")}`;
  const response = await fetch(url, {
    ...init,
    redirect: "error",
    headers: {
      Accept: "application/json",
      Authorization: `Bearer ${token}`,
      ...(EARLY_ACCESS ? { "x-kombify-release-channel": "early-access" } : {}),
      ...(init.body ? { "Content-Type": "application/json" } : {}),
      ...(init.headers ?? {}),
    },
    signal: AbortSignal.timeout(15_000),
  });
  const text = await response.text();
  let body: any;
  try {
    body = text ? JSON.parse(text) : null;
  } catch {
    throw new Error(`${endpoint} returned invalid JSON`);
  }
  if (!response.ok) {
    const diagnostic = safeAPIErrorDiagnostic(body);
    throw new Error(
      `${endpoint} failed with HTTP ${response.status}${diagnostic ? ` (${diagnostic})` : ""}`,
    );
  }
  return { status: response.status, body };
}

function safeAPIErrorDiagnostic(body: unknown) {
  if (!isRecord(body)) return "";
  const data = isRecord(body.data) ? body.data : null;
  const error = isRecord(body.error) ? body.error : null;
  const values = [
    body.reason_code,
    data?.reason_code,
    error?.reason_code,
    body.message,
    error?.message,
  ];
  return values
    .filter(
      (value): value is string =>
        typeof value === "string" && value.trim().length > 0,
    )
    .map((value) => value.trim().slice(0, 160))
    .filter((value, index, all) => all.indexOf(value) === index)
    .join(": ");
}

function inventoryIDs(
  body: unknown,
  collection: "servers" | "services",
  enveloped: boolean,
) {
  const root = requireRecord(body, `${collection} response`);
  const payload = enveloped
    ? requireRecord(root.data, `${collection} data envelope`)
    : root;
  if (!Array.isArray(payload[collection])) {
    throw new Error(`${collection} response omitted ${collection} array`);
  }
  if (
    typeof payload.observed_at !== "string" ||
    typeof payload.inventory_revision !== "number" ||
    !isRecord(payload.freshness)
  ) {
    throw new Error(`${collection} response has an invalid inventory shape`);
  }
  const ids = payload[collection].map((item, index) => {
    const record = requireRecord(item, `${collection}[${index}]`);
    const id = String(record.id ?? "").trim();
    if (!id) throw new Error(`${collection}[${index}] omitted id`);
    return id;
  });
  if (new Set(ids).size !== ids.length) {
    throw new Error(`${collection} response contains duplicate ids`);
  }
  return ids.sort();
}

function canonicalRows(
  body: unknown,
  collection: "servers" | "services" | "service-applications",
): Record<string, any>[] {
  const root = requireRecord(body, `${collection} canonical response`);
  if (!Array.isArray(root.data)) {
    throw new Error(`${collection} canonical response omitted data array`);
  }
  return root.data.map((item, index) =>
    requireRecord(item, `${collection}[${index}]`),
  );
}

function canonicalRowIDs(
  rows: Record<string, any>[],
  collection: "servers" | "services",
): string[] {
  const ids = rows.map((row, index) => {
    const id = String(row.id ?? "").trim();
    if (!id) throw new Error(`${collection}[${index}] omitted id`);
    return id;
  });
  if (new Set(ids).size !== ids.length) {
    throw new Error(`${collection} canonical response contains duplicate ids`);
  }
  return ids.sort();
}

function uiStackIDs(body: unknown) {
  const root = requireRecord(body, "stacks UI response");
  if (!Array.isArray(root.data)) {
    throw new Error("stacks UI response omitted data array");
  }
  return uniqueUIIDs(root.data, "stacks");
}

function uiRegistryServiceIDs(body: unknown) {
  const root = requireRecord(body, "services UI response");
  const data = requireRecord(root.data, "services UI data envelope");
  for (const field of ["catalog", "stacks", "servers", "services"]) {
    if (!Array.isArray(data[field])) {
      throw new Error(`services UI response omitted ${field} array`);
    }
  }
  return uniqueUIIDs(data.services, "registry services");
}

function uniqueUIIDs(items: unknown[], label: string) {
  const ids = items.map((item, index) => {
    const record = requireRecord(item, `${label}[${index}]`);
    const id = String(record.id ?? record.name ?? "").trim();
    if (!id) throw new Error(`${label}[${index}] omitted id/name`);
    return id;
  });
  if (new Set(ids).size !== ids.length) {
    throw new Error(`${label} response contains duplicate ids`);
  }
  return ids.sort();
}

function requireRecord(value: unknown, label: string): Record<string, any> {
  if (!isRecord(value)) throw new Error(`${label} must be an object`);
  return value;
}

function isRecord(value: unknown): value is Record<string, any> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

// The shared cloud test identity is confined to a test tenant
// (D-2026-10-22-02): its session is bound to one, and naming another tenant
// never widens what it reads. Read-only, so it is safe on production.
async function verifyTestTenantBoundary(
  gateway: RuntimeGatewaySession,
  body: unknown,
) {
  const whoami = requireRecord(body, "cloud whoami");
  const tenantID = String(whoami.tenantId ?? "").trim();
  const testSubjects = [
    process.env.TEST_RIL_PRO_USER_ID,
    process.env.TEST_ALL_YOU_NEED_USER_ID,
    ...String(process.env.HOMELAB_TEST_SUBJECTS ?? "").split(","),
  ]
    .map((value) => String(value ?? "").trim())
    .filter(Boolean);
  const demoTenant = String(process.env.HOMELAB_DEMO_TENANT_ID ?? "").trim();
  const testTenants = new Set([
    ...testSubjects.flatMap((subject) => [`usr:${subject}`, subject]),
    ...(demoTenant ? [demoTenant] : []),
  ]);
  if (testTenants.size > 0) {
    expect(
      tenantID.startsWith("test:") || testTenants.has(tenantID),
      `cloud test identity is bound to a non-test tenant`,
    ).toBe(true);
  } else {
    test.info().annotations.push({
      type: "test-tenant-boundary",
      description:
        "no test subject or demo tenant configured; tenant binding not asserted",
    });
  }

  const own = await authenticatedJSON(gateway, "/api/v1/stacks");
  expect(own.status).toBe(200);
  const foreign = await authenticatedJSON(gateway, "/api/v1/stacks", {
    headers: {
      "X-Org-ID": "org_test_boundary_probe",
      "X-Kombify-Tenant-ID": "org_test_boundary_probe",
    },
  });
  if (foreign.status !== 403 && foreign.status !== 401) {
    expect(foreign.status).toBe(200);
    expect(stackIDs(foreign.body)).toEqual(stackIDs(own.body));
  }
}

function stackIDs(body: unknown): string[] {
  const record = (body ?? {}) as Record<string, unknown>;
  const data = record.data ?? record.items ?? body;
  const items = Array.isArray(data)
    ? data
    : Array.isArray((data as Record<string, unknown> | null)?.items)
      ? ((data as Record<string, unknown>).items as unknown[])
      : [];
  return items
    .map((item) =>
      String((item as Record<string, unknown> | null)?.id ?? "").trim(),
    )
    .filter(Boolean)
    .sort();
}

function assertCanonicalDemoPrincipal(body: unknown) {
  const whoami = requireRecord(body, "cloud whoami");
  const expectedTenant = String(
    process.env.HOMELAB_DEMO_TENANT_ID ?? "",
  ).trim();
  const expectedSubject =
    String(process.env.HOMELAB_DEMO_USER_IDS ?? "")
      .split(",")
      .map((value) => value.trim())
      .find(Boolean) ?? "";
  if (!expectedTenant || !expectedSubject) {
    throw new Error(
      "Exact inventory profile requires HOMELAB_DEMO_TENANT_ID and HOMELAB_DEMO_USER_IDS",
    );
  }
  expect(String(whoami.subject ?? "").trim()).toBe(expectedSubject);
  expect(String(whoami.tenantId ?? "").trim()).toBe(expectedTenant);
}

function isUIAPIURL(url: string, suffix: string) {
  const pathname = new URL(url).pathname.replace(/\/+$/, "");
  return (
    pathname.endsWith(`/api/v1/${suffix}`) ||
    pathname.endsWith(`/v1/homelab/${suffix}`)
  );
}

function assertCandidateUIResponseOrigin(responseURL: string) {
  const product = new URL(PRODUCT_BASE);
  if (!product.hostname.endsWith(".onrender.com")) return;
  expect(new URL(responseURL).origin).toBe(product.origin);
}

function isStackOperationsURL(url: string) {
  const pathname = new URL(url).pathname.replace(/\/+$/, "");
  return /\/(?:api\/v1|v1\/homelab)\/stacks\/[^/]+\/operations$/.test(
    pathname,
  );
}

function isHTTP2xx(value: number) {
  return value >= 200 && value < 300;
}

async function domInventoryIDs(
  page: Parameters<typeof authenticateRuntimeUser>[1],
  testID: string,
  attribute: string,
) {
  const ids = await page
    .getByTestId(testID)
    .evaluateAll(
      (elements, attributeName) =>
        elements.map((element) => element.getAttribute(attributeName) ?? ""),
      attribute,
    );
  if (ids.some((id) => !id.trim())) {
    throw new Error(`${testID} omitted ${attribute}`);
  }
  if (new Set(ids).size !== ids.length) {
    throw new Error(`${testID} contains duplicate ${attribute} values`);
  }
  return ids.sort();
}

function idsSha256(ids: string[]) {
  return createHash("sha256").update(ids.join("\n"), "utf8").digest("hex");
}

function sha256(value: Buffer) {
  return createHash("sha256").update(value).digest("hex");
}

function escapeRegExp(value: string) {
  return value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

function firstProductURL(...values: Array<string | undefined>) {
  for (const value of values) {
    const normalized = normalizeURL(value);
    if (normalized && isLiveHTTPSURL(normalized)) return normalized;
  }
  return "";
}

function normalizeURL(value: string | undefined) {
  const raw = value?.trim();
  if (!raw) return "";
  try {
    const parsed = new URL(raw);
    parsed.hash = "";
    parsed.search = "";
    return parsed.toString().replace(/\/+$/g, "");
  } catch {
    return "";
  }
}

function requireLiveProductURL(label: string, value: string) {
  const normalized = normalizeURL(value);
  if (!normalized) {
    throw new Error(`${label} URL is required for SaaS Runtime Auth smoke.`);
  }
  const parsed = new URL(normalized);
  if (parsed.protocol !== "https:" || isLoopbackURL(normalized)) {
    throw new Error(
      `${label} URL must be a real HTTPS product origin, got ${normalized}. Runtime Auth smoke does not run against localhost/self-hosted targets.`,
    );
  }
  return normalized;
}

function isLiveHTTPSURL(value: string) {
  const parsed = new URL(value);
  return parsed.protocol === "https:" && !isLoopbackURL(value);
}

function isLoopbackURL(value: string) {
  const host = new URL(value).hostname.toLowerCase();
  return host === "localhost" || host === "127.0.0.1" || host === "::1";
}

function runtimeAuthRolesFromEnv(value: string | undefined) {
  const requested = value
    ?.split(",")
    .map((item) => item.trim())
    .filter(Boolean);
  if (!requested?.length) return allRoles;

  const roles: RuntimeAuthRole[] = [];
  const invalid: string[] = [];
  for (const role of requested) {
    if (selectableRoles.includes(role as RuntimeAuthRole)) {
      const typedRole = role as RuntimeAuthRole;
      if (!roles.includes(typedRole)) roles.push(typedRole);
      continue;
    }
    invalid.push(role);
  }
  if (invalid.length > 0) {
    throw new Error(
      `HOMELAB_RUNTIME_E2E_AUTH_ROLES contains unsupported roles: ${invalid.join(", ")}. Expected one or more of ${selectableRoles.join(", ")}.`,
    );
  }
  return roles;
}
