import { paraglideVitePlugin } from "@inlang/paraglide-js";
import { sveltekit } from "@sveltejs/kit/vite";
import adapterStatic from "@sveltejs/adapter-static";
import { vitePreprocess } from "@sveltejs/vite-plugin-svelte";
import { sentrySvelteKit } from "@sentry/sveltekit";
import tailwindcss from "@tailwindcss/vite";
import { mdsvex } from "mdsvex";
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { defineConfig, type ViteUserConfig } from "vite-plus";
import {
  creationCoreRestrictedImports,
  wizardStepRestrictedImports,
} from "./lint-restrictions.mjs";

// A release build passes its version. The public source tree carries it in a
// generated VERSION file. Every other build shows the version baseline.
const publicVersionFile = new URL("../VERSION", import.meta.url);
const appVersion: string =
  process.env.HOMELAB_PRODUCT_VERSION ||
  (existsSync(publicVersionFile)
    ? readFileSync(publicVersionFile, "utf-8").trim()
    : JSON.parse(
        readFileSync(
          new URL("../.kombify/version-policy.json", import.meta.url),
          "utf-8",
        ),
      ).baseline);
if (
  !/^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$/.test(
    appVersion,
  )
) {
  throw new Error(
    `The product version must be SemVer; got ${JSON.stringify(appVersion)}`,
  );
}

function resolveBuildRevision(): string {
  const candidates = [
    process.env.RENDER_GIT_COMMIT,
    process.env.GIT_COMMIT,
    process.env.GITHUB_SHA,
  ]
    .map((value) => value?.trim().toLowerCase() || "")
    .filter(Boolean);
  const revisions = [...new Set(candidates)];
  if (revisions.length > 1) {
    throw new Error("Build revision inputs identify different Git commits");
  }
  const revision = revisions[0] || "";
  if (revision && !/^[0-9a-f]{40}$/.test(revision)) {
    throw new Error("Build revision must be a full 40-character Git SHA");
  }
  return revision;
}

const buildRevision = resolveBuildRevision();
const sentryRelease =
  process.env.SENTRY_RELEASE ||
  process.env.PUBLIC_SENTRY_RELEASE ||
  buildRevision ||
  `kombify-homelab@${appVersion}`;

process.env.SENTRY_RELEASE ||= sentryRelease;
process.env.PUBLIC_SENTRY_RELEASE ||= sentryRelease;

const shouldUploadSourceMaps = Boolean(
  process.env.SENTRY_AUTH_TOKEN && process.env.SENTRY_ORG,
);

// Backend origin for the dev/preview server proxy (see overrides below).
const devBackendTarget =
  process.env.HOMELAB_DEV_API_PROXY ||
  process.env.HOMELAB_API_URL ||
  "http://127.0.0.1:5260";
const devBackendProxy = {
  "/api": devBackendTarget,
  "/install.sh": devBackendTarget,
  "/install.ps1": devBackendTarget,
  // Go-owned root redirects (web convergence). Exact paths only;
  // /auth/sso and /auth/cloud-link-complete remain frontend routes.
  "/auth/callback": devBackendTarget,
  "/auth/logout": devBackendTarget,
  "/docs": devBackendTarget,
} as const;

// Public settings that differ between Preview and Stable are runtime values:
// Go injects window.__HOMELAB_PUBLIC_CONFIG__ into index.html from the
// serving process environment (internal/frontend/frontend.go), so one image
// serves every channel. A build maps each import.meta.env read to that object
// and keeps a build-time value only as the fallback for a page Go did not serve.
const publicRuntimeConfigNames = [
  "VITE_GATEWAY_API_BASE",
  "VITE_AUTH0_DOMAIN",
  "VITE_AUTH0_SPA_CLIENT_ID",
  "VITE_AUTH0_AUDIENCE",
] as const;

function publicRuntimeConfigDefine(): Record<string, string> {
  return Object.fromEntries(
    publicRuntimeConfigNames.map((name) => [
      `import.meta.env.${name}`,
      `(globalThis.__HOMELAB_PUBLIC_CONFIG__?.${name} || ${JSON.stringify(process.env[name] || "")})`,
    ]),
  );
}

// Vite+ (D-2026-10-30-06): `vp check` reads the `lint` and `fmt` blocks, `vp test` the test
// branch at the end (Vitest runs in mode "test"), `vp dev` and `vp build` the app branch. Only
// .ts/.js sources are in scope (`.svelte.ts` runes modules included); .svelte files stay on the
// ESLint and Prettier bridge (eslint.config.js) and svelte-check until Oxc reaches Svelte
// parity (`oxlint-svelte-bridge`). The import boundaries below live in lint-restrictions.mjs so
// both lanes share them.
const checkIgnorePatterns = [
  "build/**",
  "build-static/**",
  ".e2e/**",
  ".svelte-kit/**",
  "dist/**",
  "node_modules/**",
  "messages/**",
  "project.inlang/**",
  "src/lib/paraglide/**",
  "test-results*/**",
  "playwright-report*/**",
  // Outside the TypeScript project (tsconfig.json), so the type-aware lint leaves them alone.
  "playwright*.config.ts",
  "**/*.{md,json,jsonc,yml,yaml,toml,css,html,svelte}",
];

// typescript-eslint "recommended" rules the previous ESLint run applied to .ts files.
const typescriptRecommended: Record<string, "error"> = Object.fromEntries(
  [
    "ban-ts-comment",
    "no-array-constructor",
    "no-duplicate-enum-values",
    "no-empty-object-type",
    "no-extra-non-null-assertion",
    "no-misused-new",
    "no-namespace",
    "no-non-null-asserted-optional-chain",
    "no-require-imports",
    "no-this-alias",
    "no-unnecessary-type-constraint",
    "no-unsafe-declaration-merging",
    "no-unsafe-function-type",
    "no-wrapper-object-types",
    "prefer-as-const",
    "prefer-namespace-keyword",
    "triple-slash-reference",
  ].map((rule) => [`typescript/${rule}`, "error" as const]),
);

const lint: NonNullable<ViteUserConfig["lint"]> = {
    // The ESLint bridge and its shared boundaries are plain config, outside the TypeScript project.
    ignorePatterns: [...checkIgnorePatterns, "eslint.config.js", "lint-restrictions.mjs"],
    options: { typeAware: true, typeCheck: true },
    rules: {
      ...typescriptRecommended,
      "typescript/no-explicit-any": "warn",
      "typescript/no-unused-expressions": "warn",
      // ESLint `eslint-recommended` rules for .ts that oxlint does not enable by default (no hits).
      "no-var": "error",
      "prefer-rest-params": "error",
      "prefer-spread": "error",
      // ESLint `js.configs.recommended` rules oxlint ships but leaves off by default. They were
      // errors in ESLint; they stay warnings here because fixing the hits is application source.
      "no-useless-assignment": "warn",
      "preserve-caught-error": "warn",
    },
    overrides: [
      {
        files: ["src/lib/creation/core/**"],
        rules: { "no-restricted-imports": ["error", creationCoreRestrictedImports] },
      },
      {
        files: ["src/lib/components/wizard/**"],
        rules: { "no-restricted-imports": ["error", wizardStepRestrictedImports] },
      },
      {
        // `.svelte.ts` runes modules were ESLint-ignored before; this one finding was a warning
        // under oxlint's defaults and is not raised to an error for them.
        files: ["**/*.svelte.ts"],
        rules: { "typescript/no-this-alias": "warn" },
      },
      {
        // Type-only `#lib/i18n.js` imports. The old ESLint patterns never matched `#lib/...`
        // (gitignore comment syntax), so these were never enforced; oxlint matches them. Kept as
        // warnings until the core stops importing MessageKey (application source, not this package).
        files: [
          "src/lib/creation/core/processes.ts",
          "src/lib/creation/core/validation.ts",
          "src/lib/creation/core/embed-contract.ts",
        ],
        rules: { "no-restricted-imports": ["warn", creationCoreRestrictedImports] },
      },
    ],
};

// Prettier defaults the TypeScript lane used before (oxfmt defaults to printWidth 100).
const fmt: NonNullable<ViteUserConfig["fmt"]> = {
  ignorePatterns: checkIgnorePatterns,
  printWidth: 80,
  singleQuote: false,
  trailingComma: "all",
  semi: true,
};

const toolchain = {
  fmt,
  lint,
};

const appConfig = async ({ command }: { command: string }) =>
  defineConfig({
    ...toolchain,
    plugins: [
      ...(command === "serve" && process.env.HOMELAB_CONNECTOR_LOOK === "1"
        ? [(await import("./scripts/connector-look.js")).connectorLook()]
        : []),
      ...(command === "serve" && process.env.HOMELAB_MODERN_LOOK === "1"
        ? [(await import("./scripts/modern-look.js")).modernLook(devBackendTarget)]
        : []),
      ...(command === "serve" &&
      (process.env.HOMELAB_MOVE_LOOK === "1" ||
        process.env.HOMELAB_MOVE_LOOK === "unfenced")
        ? [
            (await import("./scripts/move-look.js")).moveLook(
              process.env.HOMELAB_MOVE_LOOK === "1",
            ),
          ]
        : []),
      ...(command === "serve" && process.env.HOMELAB_MANAGED_LOOK === "1"
        ? [(await import("./scripts/managed-look.js")).managedLook(devBackendTarget)]
        : []),
      ...(command === "serve" && process.env.HOMELAB_HOMELAB_LOOK === "1"
        ? [(await import("./scripts/homelab-look.js")).homelabLook(devBackendTarget)]
        : []),
      ...(command === "serve" && process.env.HOMELAB_ADDRESS_LOOK === "1"
        ? [(await import("./scripts/home-address-look.js")).homeAddressLook()]
        : []),
      ...(command === "serve" &&
      (process.env.HOMELAB_TERMINAL_LOOK === "1" ||
        process.env.HOMELAB_TERMINAL_LOOK === "flag-off")
        ? [
            (await import("./scripts/terminal-look.js")).terminalLook(
              devBackendTarget,
              process.env.HOMELAB_TERMINAL_LOOK === "1",
            ),
          ]
        : []),
      paraglideVitePlugin({
        project: "./project.inlang",
      }),
      tailwindcss(),
      ...(await sentrySvelteKit({
        // adapter-static build (ADR-033 OQ2): no Node SSR runtime to instrument.
        adapter: "other",
        // The load wrappers import the Sentry SDK into every route node, which
        // would put it back on the entry path (the SDK loads lazily, see
        // src/lib/observability/sentry-lazy.ts). A load error still reaches
        // Sentry through handleError (src/hooks.client.ts).
        autoInstrument: false,
        autoUploadSourceMaps: shouldUploadSourceMaps,
        org: process.env.SENTRY_ORG,
        project: process.env.SENTRY_PROJECT || "kombify-homelab",
        sentryUrl: process.env.SENTRY_URL,
        authToken: process.env.SENTRY_AUTH_TOKEN,
        release: {
          name: sentryRelease,
        },
        telemetry: false,
        silent: process.env.SENTRY_DEBUG !== "1",
        errorHandler(error) {
          if (process.env.SENTRY_SOURCE_MAPS_REQUIRED === "1") {
            throw error;
          }
          console.warn(`[Sentry] Source map upload skipped: ${error.message}`);
        },
      })),
      // SvelteKit 3 folds the former svelte.config.js into these plugin
      // options (the file is no longer supported).
      sveltekit({
        extensions: [".svelte", ".md"],

        preprocess: [
          vitePreprocess(),
          mdsvex({
            extensions: [".md"],
          }),
        ],

        // Single build for every deployment (ADR-033 OQ2 web convergence): a
        // static SPA in build-static, embedded into the Go binary via
        // internal/frontend/dist (-tags homelab_static_ui) and served by Go.
        // The legacy HOMELAB_DESKTOP_STATIC toggle is accepted but ignored —
        // the static build is no longer desktop-only.
        adapter: adapterStatic({
          pages: "build-static",
          assets: "build-static",
          fallback: "index.html",
          strict: false,
        }),
      }),
    ],
    define: {
      __APP_VERSION__: JSON.stringify(appVersion),
      __APP_COMMIT__: JSON.stringify(buildRevision),
      __APP_BUILD_TIME__: JSON.stringify(new Date().toISOString()),
      __SENTRY_RELEASE__: JSON.stringify(sentryRelease),
      ...(command === "build" ? publicRuntimeConfigDefine() : {}),
    },
    server: {
      fs: {
        allow: [".."],
      },
      // Dev-only backend proxy. The retired SvelteKit api/[...path] SSR
      // route used to forward same-origin /api calls to the Go backend; in
      // the static-SPA world (ADR-033 OQ2) vite dev owns that concern so
      // `pnpm dev` / `mise run dev:app` keep working against a local
      // backend. Production serves the SPA from the Go binary directly.
      proxy: devBackendProxy,
    },
    preview: {
      proxy: devBackendProxy,
    },
  });

// Unit tests (formerly vitest.config.ts): the plain SvelteKit plugin and the mocks for the
// two SvelteKit 3 modules the units import.
const testConfig = {
  ...toolchain,
  plugins: [
    paraglideVitePlugin({
      project: "./project.inlang",
    }),
    sveltekit(),
  ],
  test: {
    environment: "node",
    include: ["src/**/*.test.ts", "src/**/*.spec.ts"],
    exclude: ["tests/**", "node_modules/**", "dist/**", "build/**"],
    globals: true,
    testTimeout: 15000,
    maxWorkers: 1,
  },
  define: {
    __APP_VERSION__: JSON.stringify(appVersion),
    __APP_COMMIT__: JSON.stringify(""),
    __APP_BUILD_TIME__: JSON.stringify(""),
  },
  resolve: {
    alias: {
      // SvelteKit 3: `$lib` is gone (package.json "imports" owns `#lib`) and
      // `$app/environment` was renamed to `$app/env`.
      "$app/env": path.resolve(
        import.meta.dirname,
        "test/mocks/app-environment.ts",
      ),
      "$app/navigation": path.resolve(
        import.meta.dirname,
        "test/mocks/app-navigation.ts",
      ),
    },
  },
};

export default defineConfig(({ command, mode }) =>
  mode === "test" ? testConfig : appConfig({ command }),
);
