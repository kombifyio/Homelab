// Structural guard for Homelab's settings pages (KOMBIFY-DESIGN-SYSTEM-STANDARD.md §10.3, run first
// by `pnpm check`): a settings page is drawn only from the product's own settings components and
// layout, so it looks like every other settings page. It fails on the shape that once made the
// Companion tab look foreign (StackKits #3405): another package's own settings renderer, a stylesheet
// of its own, or a page that no longer sits inside the settings shell.
//
//   1. No file of the app imports the renderer entries of `@kombiverselabs/ui/companion-settings`
//      (the unreleased Brand section with its own Svelte/React renderer and stylesheet). Its
//      framework-neutral state logic is ported next to the page (`src/lib/settings/companion/`).
//   2. A settings surface (`src/routes/settings/**`, `src/lib/components/settings/**`,
//      `src/lib/settings/**`) holds no stylesheet, imports none, and has no `<style>` block: spacing,
//      colours, radii and typography come from the settings components and the app theme.
//   3. The settings route page renders through `SettingsShell` and `SettingsSection` of
//      `@kombiverselabs/ui/settings`.
//   4. Every settings component (`src/lib/components/settings/*.svelte`) is drawn from the host
//      settings components of `@kombiverselabs/ui/settings` (SettingsSection/SettingsRow); a
//      component that is only a control inside a row is listed in CONTROL_ONLY. Enforces
//      KOMBIFY-DESIGN-SYSTEM-STANDARD.md §1 "Integrate, never bolt on".
//   5. A settings surface carries no theme tokens of its own: no colour literal, no CSS custom
//      property declaration, no `:root`, `@theme` or `@apply`; colours come from the app theme.
//   Known, frozen exceptions live in `scripts/settings-structure-baseline.json` (burn-down only:
//   an entry may be removed, never added).
import fs from "node:fs";
import path from "node:path";

const root = path.resolve(import.meta.dirname, "..");
const src = path.join(root, "src");
const SURFACES = [
  "src/routes/settings",
  "src/lib/components/settings",
  "src/lib/settings",
];
const failures = [];
const baseline = JSON.parse(
  fs.readFileSync(
    path.join(root, "scripts/settings-structure-baseline.json"),
    "utf8",
  ),
);
const baselined = (rule, where) => (baseline[rule] ?? []).includes(where);
/** Settings components that are only a control placed inside a host SettingsRow. */
const CONTROL_ONLY = [
  "src/lib/components/settings/CompanionChordButton.svelte",
];
const HOST_IMPORT = new RegExp(
  "from\\s*[\"']@kombiverselabs/ui/settings[\"']",
  "u",
);
const THEME_TOKEN =
  /#[0-9a-fA-F]{3,8}\b|\brgba?\(|\bhsla?\(|^\s*--[\w-]+\s*:|style="[^"]*--[\w-]+\s*:|:root\b|@theme\b|@apply\b/mu;

function* walk(dir) {
  if (!fs.existsSync(dir)) return;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const file = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name !== "node_modules" && entry.name !== ".svelte-kit")
        yield* walk(file);
    } else yield file;
  }
}

const rel = (file) => path.relative(root, file).split(path.sep).join("/");
const inSurface = (file) =>
  SURFACES.some((surface) => rel(file).startsWith(`${surface}/`));
const isCode = (file) =>
  /\.(ts|js|mjs|svelte)$/u.test(file) && !file.endsWith(".d.ts");

/** The code of a Svelte or script file without its comments, so commented-out markup proves nothing. */
function withoutComments(text) {
  return text
    .replace(/<!--[\s\S]*?-->/gu, "")
    .replace(/\/\*[\s\S]*?\*\//gu, "")
    .replace(/(^|[^:"'`\w])\/\/[^\n]*/gu, "$1");
}

/** Import specifiers of a source file: static, side-effect and dynamic imports, and re-exports. */
function specifiers(text) {
  const found = [];
  const pattern =
    /(?:\bimport\s+(?:[^"'`;]*?\sfrom\s+)?|\bexport\s+[^"'`;]*?\sfrom\s+|\bimport\s*\(\s*)(["'])([^"'\n]+)\1/gu;
  for (const match of text.matchAll(pattern)) found.push(match[2]);
  return found;
}

for (const file of walk(src)) {
  const where = rel(file);
  if (inSurface(file) && file.endsWith(".css")) {
    failures.push(
      `${where}: a settings surface holds no stylesheet of its own`,
    );
  }
  if (!isCode(file)) continue;
  const text = fs.readFileSync(file, "utf8");
  for (const specifier of specifiers(text)) {
    if (/^@[^/]+\/ui\/companion-settings(\/|$)/u.test(specifier)) {
      failures.push(
        `${where}: imports ${specifier}; the Companion tab is drawn from Homelab Runtime's own settings components (state logic: src/lib/settings/companion/)`,
      );
    }
    if (inSurface(file) && /\.css(\?.*)?$/u.test(specifier)) {
      failures.push(
        `${where}: a settings surface imports a stylesheet (${specifier})`,
      );
    }
  }
  if (
    inSurface(file) &&
    file.endsWith(".svelte") &&
    /<style[\s>]/u.test(text)
  ) {
    failures.push(
      `${where}: a settings component has no <style> block of its own`,
    );
  }
}

for (const file of walk(src)) {
  const where = rel(file);
  if (!inSurface(file) || !isCode(file)) continue;
  const text = withoutComments(fs.readFileSync(file, "utf8"));
  if (
    where.startsWith("src/lib/components/settings/") &&
    file.endsWith(".svelte") &&
    !CONTROL_ONLY.includes(where) &&
    !baselined("hostComponents", where) &&
    !HOST_IMPORT.test(text)
  ) {
    failures.push(
      `${where}: a settings component is drawn from SettingsSection/SettingsRow of @kombiverselabs/ui/settings`,
    );
  }
  if (!baselined("themeTokens", where) && THEME_TOKEN.test(text)) {
    failures.push(
      `${where}: a settings surface carries no theme tokens of its own (colour literal, custom property, :root, @theme, @apply)`,
    );
  }
}

const pagePath = path.join(src, "routes/settings/+page.svelte");
if (!fs.existsSync(pagePath)) {
  failures.push("src/routes/settings/+page.svelte: missing");
} else {
  const page = withoutComments(fs.readFileSync(pagePath, "utf8"));
  for (const name of ["SettingsShell", "SettingsSection"]) {
    const imported = new RegExp(
      `import\\s*\\{[^}]*\\b${name}\\b[^}]*\\}\\s*from\\s*["']@kombiverselabs/ui/settings["']`,
      "u",
    ).test(page);
    if (!imported || !new RegExp(`<${name}[\\s>]`, "u").test(page)) {
      failures.push(
        `src/routes/settings/+page.svelte: renders without ${name} of @kombiverselabs/ui/settings`,
      );
    }
  }
}

if (failures.length > 0) {
  console.error(`check-settings-structure: ${failures.length} finding(s)`);
  for (const failure of failures) console.error(`  ${failure}`);
  process.exit(1);
}
console.log(
  "check-settings-structure: settings pages use only Homelab Runtime's own settings components",
);
