# Homelab localization catalogs

`en.json` is the English source catalog. `de.json`, `es.json`, `fr.json`,
`zh-Hans.json`, `hi.json` and `ar.json` are complete translations for the
runtime locales (`src/lib/i18n.ts`) with identical message IDs and
placeholders. French addresses the reader as "vous".

Paraglide JS compiles `project.inlang/settings.json` through the Vite pipeline
(and `scripts/compile-paraglide.mjs`) into ignored `src/lib/paraglide/` modules.
`src/lib/i18n.ts` and `src/lib/i18n.svelte.ts` provide the thin runtime adapter
preserving `homelab-locale` persistence, browser language negotiation, Arabic
RTL direction, and existing helper signatures.
