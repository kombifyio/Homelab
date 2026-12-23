import type { Page } from "@playwright/test";
import { mkdir, writeFile } from "node:fs/promises";
import path from "node:path";

// Use the dashboard the customer already opened. Do not copy the session,
// change the stored locale or create an extra browser context.
export async function observeRuntimeLocale({
  authenticatedPage: page, journey, baseUrl, artifactsDir,
}: { authenticatedPage: Page; journey: "B3" | "B4" | "B5" | "B6" | "B7" | "C"; baseUrl: string; artifactsDir: string }) {
  const base = baseUrl.replace(/\/+$/, "");
  const [rendered, health] = await Promise.all([
    page.waitForFunction((origin) => {
      if (window.location.origin !== origin || window.location.pathname !== "/dashboard") return false;
      const lang = document.documentElement.lang;
      const labels = document.body.innerText.split("\n").map((label) => label.trim());
      const marker = ["Settings", "Servers", "Services", "Add server"].find((label) => labels.includes(label));
      return marker && /^en(?:-[a-zA-Z0-9]+)*$/.test(lang)
        ? { document_lang: lang, ui_marker: marker, path: window.location.pathname }
        : false;
    }, new URL(base).origin, { timeout: 5_000 }),
    fetch(base + "/api/v1/health", { redirect: "error", signal: AbortSignal.timeout(5_000) }),
  ]);
  if (!health.ok) throw new Error("Cannot identify the dashboard revision");
  const payload = await health.json();
  const revision = (payload.data ?? payload).revision;
  if (!/^[0-9a-f]{40}$/.test(revision)) throw new Error("Missing Homelab dashboard revision");
  const observation = {
    schema_version: 1, kind: "homelab-runtime-locale-observation/v1",
    journey, locale: "en", observed_at: new Date().toISOString(), result: "PASS",
    base_url: base, source_shas: { homelab: revision }, evidence: await rendered.jsonValue(),
  };
  await mkdir(artifactsDir, { recursive: true });
  await writeFile(path.join(artifactsDir, "locale-observation-en.json"), JSON.stringify(observation) + "\n");
}
