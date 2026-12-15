// Genuine rendered-locale observation for the paid journeys (B3/B4/B5):
// for each beta locale, a fresh browser context reuses the journey's
// already-authenticated storage state (cookies captured from the
// authenticated Playwright context), stores that locale exactly as the app's
// own language switcher does (localStorage homelab-locale, see
// src/lib/i18n.ts), and opens an authenticated product route
// (/settings?tab=design). A probe PASSES only when the page stays on the
// authenticated Homelab origin (never redirected to /login or Auth0), the
// rendered <html lang> settles on the requested locale, AND the visible
// localized catalog heading of the design settings section is rendered
// (ui.settings.lookAndLanguage: "Look & language" / "Aussehen & Sprache" in
// messages/en.json and messages/de.json) — so an unauthenticated redirect or
// the static pre-catalog <html lang="en"> can never pass. A separate context
// keeps the authenticated journey page — and its language — untouched, and a
// failed probe is written as a FAIL observation (never silently dropped or
// defaulted) for scripts/paid-journey-receipt.mjs to reject fail-closed.
// Each observation carries the run identity this lane can actually know:
// journey (from the scenario), base_url, the StackKits release tag (the
// HOMELAB_RUNTIME_E2E_UPGRADE_TARGET_RELEASE the workflows pin for the
// upgrade, else the served health endpoint's stackkits_release) and the
// served Homelab revision (source_shas.homelab from /api/v1/health). The
// composed candidate_id is derived by the receipt composer from the run's
// finished_at, which the producer cannot know while the journey is running,
// so it is bound by release_tag + source_shas instead. No provisioning step
// is involved.

import { expect, type Browser, type Page } from "@playwright/test";
import { mkdir, writeFile } from "node:fs/promises";
import path from "node:path";
import { scrubSensitiveValue } from "../../src/lib/security/sensitive-data";

export const RUNTIME_LOCALES = ["en", "de"] as const;
export type RuntimeLocale = (typeof RUNTIME_LOCALES)[number];
export type PaidJourney = "B3" | "B4" | "B5";

// Visible catalog heading of the design settings section
// (ui.settings.lookAndLanguage) per locale, verified against
// messages/en.json and messages/de.json.
const UI_MARKERS: Record<RuntimeLocale, string> = {
  en: "Look & language",
  de: "Aussehen & Sprache",
};

// An authenticated product route whose design tab renders the marker above.
const PROBE_PATH = "/settings?tab=design";
const SHA40 = /^[0-9a-f]{40}$/;
const RELEASE_TAG = /^v\d+\.\d+\.\d+$/;

export interface RuntimeLocaleObservation {
  schema_version: 1;
  kind: "homelab-runtime-locale-observation/v1";
  journey: PaidJourney;
  locale: RuntimeLocale;
  ui_locales: [RuntimeLocale];
  observed_at: string;
  result: "PASS" | "FAIL";
  base_url: string;
  release_tag?: string;
  source_shas?: Record<string, string>;
  evidence: Record<string, unknown>;
}

/** Run identity both paid-journey workflows already hand this lane. */
async function runIdentity(baseUrl: string): Promise<{
  release_tag?: string;
  source_shas?: Record<string, string>;
}> {
  let releaseTag: string | undefined;
  const pinned = (process.env.HOMELAB_RUNTIME_E2E_UPGRADE_TARGET_RELEASE ?? "").trim();
  if (RELEASE_TAG.test(pinned)) releaseTag = pinned;
  let homelabRevision: string | undefined;
  try {
    const response = await fetch(`${baseUrl}/api/v1/health`, {
      signal: AbortSignal.timeout(10_000),
    });
    if (response.ok) {
      const payload = (await response.json()) as Record<string, unknown>;
      const data = (payload.data ?? payload) as Record<string, unknown>;
      if (typeof data.revision === "string" && SHA40.test(data.revision)) {
        homelabRevision = data.revision;
      }
      if (
        !releaseTag &&
        typeof data.stackkits_release === "string" &&
        RELEASE_TAG.test(data.stackkits_release)
      ) {
        releaseTag = data.stackkits_release;
      }
    }
  } catch {
    // No health readback: the observation carries no source binding and the
    // receipt composer rejects it fail-closed unless the pinned release
    // tag binds it.
  }
  return {
    ...(releaseTag ? { release_tag: releaseTag } : {}),
    ...(homelabRevision ? { source_shas: { homelab: homelabRevision } } : {}),
  };
}

export async function observeRuntimeLocales(args: {
  browser: Browser;
  authenticatedPage: Page;
  journey: PaidJourney;
  baseUrl: string;
  artifactsDir: string;
}): Promise<RuntimeLocaleObservation[]> {
  const baseUrl = args.baseUrl.replace(/\/+$/, "");
  const baseOrigin = new URL(baseUrl).origin;
  const identity = await runIdentity(baseUrl);
  // The journey's authenticated session, captured in memory only: never
  // written to disk and never part of the observation evidence.
  const storageState = await args.authenticatedPage.context().storageState();
  const observations: RuntimeLocaleObservation[] = [];
  for (const locale of RUNTIME_LOCALES) {
    const marker = UI_MARKERS[locale];
    let evidence: Record<string, unknown> = {};
    let result: RuntimeLocaleObservation["result"] = "FAIL";
    const context = await args.browser.newContext({
      locale: locale === "de" ? "de-DE" : "en-US",
      storageState,
    });
    try {
      await context.addInitScript((value: string) => {
        try {
          localStorage.setItem("homelab-locale", value);
        } catch {
          // Storage blocked: the browser locale still drives resolution.
        }
      }, locale);
      const page = await context.newPage();
      await page.goto(`${baseUrl}${PROBE_PATH}`, {
        waitUntil: "domcontentloaded",
        timeout: 30_000,
      });
      // PASS requires all of: still on the authenticated Homelab origin at
      // the settings route (not /login, not an Auth0 redirect), <html lang>
      // settled on the requested locale, and the visible localized catalog
      // heading rendered in the authenticated shell.
      await expect
        .poll(
          async () =>
            page.evaluate(
              (expected: { locale: string; marker: string; origin: string }) => {
                const url = new URL(location.href);
                return (
                  (document.documentElement.lang.split("-")[0] ?? "").toLowerCase() ===
                    expected.locale &&
                  url.origin === expected.origin &&
                  url.pathname.startsWith("/settings") &&
                  !url.pathname.startsWith("/login") &&
                  (document.body?.innerText ?? "").includes(expected.marker)
                );
              },
              { locale, marker, origin: baseOrigin },
            ),
          { timeout: 30_000 },
        )
        .toBe(true);
      const pageUrl = new URL(page.url());
      if (pageUrl.origin !== baseOrigin || !pageUrl.pathname.startsWith("/settings")) {
        throw new Error(
          `the probe left the authenticated Homelab settings route: ${page.url()}`,
        );
      }
      const rendered = await page.evaluate((expectedMarker: string) => ({
        document_lang: document.documentElement.lang,
        ui_marker: (document.body?.innerText ?? "").includes(expectedMarker)
          ? expectedMarker
          : null,
        dir: document.documentElement.dir,
        stored_locale: (() => {
          try {
            return localStorage.getItem("homelab-locale");
          } catch {
            return null;
          }
        })(),
        title: document.title,
      }), marker);
      if ((rendered.document_lang.split("-")[0] ?? "").toLowerCase() !== locale) {
        throw new Error(
          `rendered document language is ${rendered.document_lang}, not ${locale}`,
        );
      }
      if (rendered.ui_marker !== marker) {
        throw new Error(`localized catalog marker ${marker} was not rendered`);
      }
      evidence = scrubSensitiveValue(rendered) as Record<string, unknown>;
      result = "PASS";
    } catch (error) {
      evidence = scrubSensitiveValue({
        error: String(error).slice(0, 600),
      }) as Record<string, unknown>;
    } finally {
      await context.close().catch(() => undefined);
    }
    const observation: RuntimeLocaleObservation = {
      schema_version: 1,
      kind: "homelab-runtime-locale-observation/v1",
      journey: args.journey,
      locale,
      ui_locales: [locale],
      observed_at: new Date().toISOString(),
      result,
      base_url: baseUrl,
      ...identity,
      evidence,
    };
    await mkdir(args.artifactsDir, { recursive: true });
    await writeFile(
      path.join(args.artifactsDir, `locale-observation-${locale}.json`),
      `${JSON.stringify(observation, null, 2)}\n`,
    );
    observations.push(observation);
  }
  return observations;
}
