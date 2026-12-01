import svelte from "eslint-plugin-svelte";
import ts from "typescript-eslint";
import {
  creationCoreRestrictedImports,
  wizardStepExemptFiles,
  wizardStepRestrictedImports,
} from "./lint-restrictions.mjs";

// Tracked VoidZero bridge (DEVELOPMENT-ENVIRONMENT-STANDARD.md §3, exemption
// `oxlint-svelte-bridge`): ESLint owns only Svelte templates until Oxc has equivalent
// Svelte parsing and reactivity rules. TypeScript and JavaScript, `.svelte.ts` runes
// modules included, stay exclusively under oxlint and oxfmt (`vp check`, the `lint` block of
// vite.config.ts). Exit criterion: delete this file once oxlint and oxfmt cover `.svelte` at
// parity.
const svelteFiles = ["**/*.svelte"];

// ESLint matches `group` as gitignore patterns, where a leading `#` starts a comment, so the
// `#lib/...` aliases never matched. Escape it (oxlint takes the unescaped form).
const escapeHash = ({ patterns }) => ({
  patterns: patterns.map((pattern) => ({
    ...pattern,
    group: pattern.group.map((glob) => (glob.startsWith("#") ? `\\${glob}` : glob)),
  })),
});

export default [
  {
    ignores: [
      "**/*.{js,ts,mjs,cjs,jsx,tsx}",
      "build/",
      "build-static/",
      ".e2e/",
      ".svelte-kit/",
      "dist/",
      "**/dist/**",
      "node_modules/",
      "project.inlang/",
      "src/lib/paraglide/",
      "test-results*/",
      "playwright-report*/",
    ],
  },
  // typescript-eslint recommended, scoped to Svelte `<script lang="ts">` blocks.
  // The `eslint-recommended` entry already targets `.ts` only (it would switch on `prefer-const`
  // and `no-var` for runes `let` declarations in `.svelte`), so it is left out here.
  ...ts.configs.recommended
    .filter((config) => !config.files)
    .map((config) => ({ ...config, files: svelteFiles })),
  ...svelte.configs["flat/recommended"],
  {
    files: svelteFiles,
    languageOptions: {
      // `svelte/prefer-svelte-reactivity` resolves `URL` and `URLSearchParams` as declared globals;
      // without them (the `globals` package is gone) it silently stops reporting them.
      globals: { URL: "readonly", URLSearchParams: "readonly" },
      parserOptions: {
        parser: ts.parser,
      },
    },
    rules: {
      "no-alert": "error",
      // Was an error through `@eslint/js` recommended (7 hits in .svelte); that package is gone, so
      // the one rule that had findings stays on as a warning (fixing them is application source).
      "no-useless-assignment": "warn",
      // Prettier emits `{" "}` to keep significant whitespace, which this rule then reports.
      "svelte/no-useless-mustaches": "warn",
      "@typescript-eslint/no-unused-vars": [
        "warn",
        { argsIgnorePattern: "^_", varsIgnorePattern: "^_" },
      ],
      "@typescript-eslint/no-explicit-any": "warn",
      "@typescript-eslint/no-unused-expressions": "warn",
      // Allow empty patterns (used in destructuring)
      "no-empty-pattern": "warn",
      // Svelte specific - relaxed for existing codebase
      "svelte/no-at-html-tags": "warn",
      "svelte/require-each-key": "warn", // TODO: Add keys to each blocks
      "svelte/valid-compile": "warn", // Some svelte-ignore comments need updating
      "svelte/no-unused-svelte-ignore": "warn", // Some ignores are outdated
      "svelte/no-navigation-without-resolve": "off", // SvelteKit 2.x migration - disable for now
      "svelte/prefer-svelte-reactivity": "warn", // Svelte 5 runes migration - warn only
      "svelte/no-useless-children-snippet": "warn", // Svelte 5 feature - warn only
    },
  },
  {
    files: ["src/lib/creation/core/**/*.svelte"],
    rules: { "no-restricted-imports": ["error", escapeHash(creationCoreRestrictedImports)] },
  },
  {
    files: ["src/lib/components/wizard/**/*.svelte"],
    ignores: wizardStepExemptFiles,
    rules: { "no-restricted-imports": ["error", escapeHash(wizardStepRestrictedImports)] },
  },
];
