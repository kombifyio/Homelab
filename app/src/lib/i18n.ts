/**
 * kombify-Homelab Internationalization (i18n)
 *
 * Thin runtime adapter over the message catalogs (`messages/*.json`, the same
 * files Paraglide JS compiles and `scripts/check-i18n.mjs` verifies).
 * Locale resolution: explicit choice stored on this device, then the browser
 * language list, then English.
 */

import { defineCustomClientStrategy } from "#lib/paraglide/runtime.js";
import englishMessages from "../../messages/en.json";
import type enMessages from "../../messages/en.json";

export type Locale = "en" | "de" | "es" | "fr" | "zh-Hans" | "hi" | "ar";
export type MessageKey = Exclude<keyof typeof enMessages, "$schema">;
export type PluralMessageKey = MessageKey extends infer K
  ? K extends `${infer Base}.other`
    ? Base
    : never
  : never;

export const defaultLocale: Locale = "en";

export interface LocaleInfo {
  code: Locale;
  /** Endonym: the language's name in that language. */
  name: string;
  dir: "ltr" | "rtl";
}

const localeInfos: LocaleInfo[] = [
  { code: "en", name: "English", dir: "ltr" },
  { code: "de", name: "Deutsch", dir: "ltr" },
  { code: "es", name: "Español", dir: "ltr" },
  { code: "fr", name: "Français", dir: "ltr" },
  { code: "zh-Hans", name: "简体中文", dir: "ltr" },
  { code: "hi", name: "हिन्दी", dir: "ltr" },
  { code: "ar", name: "العربية", dir: "rtl" },
];

const LOCALE_STORAGE_KEY = "homelab-locale";

export function isLocale(value: unknown): value is Locale {
  return localeInfos.some((info) => info.code === value);
}

/** Map one BCP 47 tag from the browser to a supported locale, if any. */
export function matchBrowserLocale(tag: string): Locale | undefined {
  const [language] = tag.toLowerCase().split("-");
  switch (language) {
    case "en":
    case "de":
    case "es":
    case "fr":
    case "hi":
    case "ar":
      return language;
    case "zh":
      return "zh-Hans";
    default:
      return undefined;
  }
}

/**
 * Resolve the locale: an explicit choice stored on this device wins, then the
 * first supported language of the browser, then English.
 */
export function resolveLocale(
  stored: string | null | undefined,
  browserLanguages: readonly string[],
): Locale {
  if (isLocale(stored)) return stored;
  for (const tag of browserLanguages) {
    const match = matchBrowserLocale(tag);
    if (match) return match;
  }
  return defaultLocale;
}

// Resolve the locale for this device
export function getStoredLocale(): Locale {
  if (typeof window === "undefined") return defaultLocale;
  let stored: string | null = null;
  try {
    stored = localStorage.getItem(LOCALE_STORAGE_KEY);
  } catch {
    // Storage can be blocked; fall back to the browser language.
  }
  const languages =
    typeof navigator === "undefined"
      ? []
      : navigator.languages?.length
        ? navigator.languages
        : [navigator.language];
  return resolveLocale(stored, languages);
}

// Store the explicit locale choice in localStorage
export function setStoredLocale(locale: Locale): void {
  if (typeof window === "undefined") return;
  try {
    localStorage.setItem(LOCALE_STORAGE_KEY, locale);
  } catch {
    // The choice still applies for this session.
  }
}

/** Reading direction of a locale. */
export function localeDirection(locale: Locale): "ltr" | "rtl" {
  return localeInfos.find((info) => info.code === locale)?.dir ?? "ltr";
}

// Keep the Paraglide strategy strictly read-only so Paraglide's own lazy
// getLocale() initialization never persists a browser-detected locale into
// localStorage; explicit user changes call setStoredLocale() via setLocale().
defineCustomClientStrategy("custom-homelab", {
  getLocale: () => getStoredLocale(),
  setLocale: () => {},
});

// Translation function (static, for use in non-reactive contexts)
export type MessageParams = Record<string, string | number>;

type Catalog = Readonly<Record<string, string>>;

// One catalog per locale. English is the base locale and the fallback, so it
// ships in the app shell; every other locale is its own chunk, fetched when it
// becomes the active one (`loadLocale`), so a page carries the strings of one
// language instead of all of them. Until a locale's chunk has arrived its
// messages render in English, as a missing translation does.
const catalogs = new Map<Locale, Catalog>([["en", englishMessages as Catalog]]);

const catalogLoaders: Record<
  Exclude<Locale, "en">,
  () => Promise<{ default: Catalog }>
> = {
  de: () => import("../../messages/de.json"),
  es: () => import("../../messages/es.json"),
  fr: () => import("../../messages/fr.json"),
  "zh-Hans": () => import("../../messages/zh-Hans.json"),
  hi: () => import("../../messages/hi.json"),
  ar: () => import("../../messages/ar.json"),
};

const catalogLoads = new Map<Locale, Promise<void>>();

/** Whether the messages of `locale` are available for `t`. */
export function isLocaleLoaded(locale: Locale): boolean {
  return catalogs.has(locale);
}

/**
 * Fetch the message catalog of `locale`. Concurrent calls share one request, a
 * failed or malformed request can be retried (it is never kept), and a locale
 * that is already loaded resolves at once.
 */
export function loadLocale(locale: Locale): Promise<void> {
  if (isLocaleLoaded(locale) || !Object.hasOwn(catalogLoaders, locale)) {
    return Promise.resolve();
  }
  const running = catalogLoads.get(locale);
  if (running) return running;
  const load = catalogLoaders[locale as Exclude<Locale, "en">]()
    .then((module) => {
      const loaded = (module as { default?: unknown } | undefined)?.default;
      if (!loaded || typeof loaded !== "object") {
        throw new Error(`Malformed message catalog for "${locale}"`);
      }
      catalogs.set(locale, loaded as Catalog);
    })
    .finally(() => {
      catalogLoads.delete(locale);
    });
  catalogLoads.set(locale, load);
  return load;
}

const PLACEHOLDER = /\{([A-Za-z_][A-Za-z0-9_]*)\}/g;

// A placeholder the caller gave no value for stays literal (`{name}`), which
// `trParts` relies on for its `{slot}` tokens.
function fill(text: string, params?: MessageParams): string {
  if (!params || !text.includes("{")) return text;
  return text.replace(PLACEHOLDER, (token, name: string) =>
    Object.hasOwn(params, name) ? String(params[name]) : token,
  );
}

export function isMessageKey(key: string): key is MessageKey {
  return Object.hasOwn(englishMessages, key) && key !== "$schema";
}

export function t(
  key: MessageKey,
  locale?: Locale,
  params?: MessageParams,
): string {
  if ((key as string) === "$schema") return key;
  const catalog =
    catalogs.get(locale || getStoredLocale()) ?? (englishMessages as Catalog);
  const text = Object.hasOwn(catalog, key)
    ? catalog[key]
    : Object.hasOwn(englishMessages, key)
      ? (englishMessages as Catalog)[key]
      : undefined;
  if (typeof text !== "string") return key;
  return fill(text, params);
}

// Get all available locales
export function getAvailableLocales(): { code: Locale; name: string }[] {
  return localeInfos.map(({ code, name }) => ({ code, name }));
}
