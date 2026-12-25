/**
 * kombify-Homelab i18n Reactive Store (Svelte 5 Runes)
 *
 * This file contains the reactive state for i18n using Svelte 5 runes.
 * Import from this file in components, use i18n.ts for non-reactive contexts.
 */

import {
  type Locale,
  type MessageKey,
  type MessageParams,
  type PluralMessageKey,
  defaultLocale,
  getStoredLocale,
  isLocaleLoaded,
  isMessageKey,
  loadLocale,
  localeDirection,
  setStoredLocale,
  t,
} from "./i18n";

// Reactive locale state using Svelte 5 runes
// The app is a client-side SPA, so the stored or browser language is resolved
// at module load: components that read `tr()` once during initialisation
// already see the right language.
// It names the locale whose messages are on screen: a preferred language whose
// catalog has not arrived yet is not "current" (the page is in English), so the
// language switcher can still pick it and trigger the fetch again.
let currentLocale = $state<Locale>(initialLocale());

function initialLocale(): Locale {
  if (typeof window === "undefined") return defaultLocale;
  const preferred = getStoredLocale();
  return isLocaleLoaded(preferred) ? preferred : defaultLocale;
}

// Track initialization
let initialized = $state(false);

// Bumped when a locale's messages arrive, so a `tr()` that already ran in the
// meantime (and rendered English) is read again.
let catalogVersion = $state(0);

// The locale the person asked for last: a slower earlier request must not
// switch the page back after a later one was applied.
let requestedLocale: Locale | null = null;

function settleLocale(locale: Locale): void {
  catalogVersion++;
  if (requestedLocale !== null && requestedLocale !== locale) return;
  if (currentLocale !== locale) currentLocale = locale;
  applyDocumentLocale(locale);
}

// Locales whose fetch failed and wait for the network to come back.
const waitingForNetwork = new Set<Locale>();

function retryWhenOnline(locale: Locale): void {
  if (typeof window === "undefined" || waitingForNetwork.has(locale)) return;
  waitingForNetwork.add(locale);
  window.addEventListener(
    "online",
    () => {
      waitingForNetwork.delete(locale);
      loadLocale(locale).then(
        () => settleLocale(locale),
        () => retryWhenOnline(locale),
      );
    },
    { once: true },
  );
}

/**
 * Fetch the messages of the language this device uses, before the first page
 * renders (`hooks.client.ts` awaits it). A failed fetch is not an error: the
 * page renders in English and the locale is read again when it is switched.
 */
export async function preloadActiveLocale(): Promise<void> {
  if (typeof window === "undefined") return;
  const locale = getStoredLocale();
  try {
    await loadLocale(locale);
  } catch {
    // English stays on screen (and in <html lang>) until a later attempt works.
    retryWhenOnline(locale);
    return;
  }
  settleLocale(locale);
}

/**
 * Keep <html lang> and <html dir> in step with the messages actually shown: a
 * locale whose catalog is missing renders English, which must not sit inside
 * `lang="ar" dir="rtl"`.
 */
function applyDocumentLocale(locale: Locale): void {
  if (typeof document === "undefined") return;
  const shown = isLocaleLoaded(locale) ? locale : defaultLocale;
  document.documentElement.lang = shown;
  document.documentElement.dir = localeDirection(shown);
}

/**
 * Initialize the i18n system - call this in +layout.svelte onMount
 */
export function initI18n(): void {
  if (typeof window !== "undefined" && !initialized) {
    const preferred = getStoredLocale();
    if (isLocaleLoaded(preferred)) {
      currentLocale = preferred;
    } else if (requestedLocale === null) {
      // The boot preload did not deliver it: try again, and settle the page
      // (messages, <html lang>, <html dir>) once it has.
      loadLocale(preferred).then(
        () => settleLocale(preferred),
        () => retryWhenOnline(preferred),
      );
    }
    applyDocumentLocale(currentLocale);
    initialized = true;
  }
}

/**
 * Get the current locale (reactive)
 */
export function getLocale(): Locale {
  return currentLocale;
}

/**
 * Set the current locale and persist to localStorage
 */
export function setLocale(locale: Locale): void {
  setStoredLocale(locale);
  requestedLocale = locale;
  if (isLocaleLoaded(locale)) {
    currentLocale = locale;
    applyDocumentLocale(locale);
    return;
  }
  // The page switches once the language's messages have arrived; if they
  // cannot be fetched it switches anyway and shows English, as it does for a
  // missing translation.
  const apply = () => settleLocale(locale);
  loadLocale(locale).then(apply, () => {
    apply();
    retryWhenOnline(locale);
  });
}

/**
 * Translate a key using the current locale (reactive)
 */
export function tr(key: MessageKey, params?: MessageParams): string {
  void catalogVersion;
  return t(key, currentLocale, params);
}

// Tables and lists format many values per render: building an Intl formatter
// costs far more than using one, so formatters are kept per locale and options.
// The cache is a bounded LRU (a Map's insertion order); an options object that
// does not serialise to a short key is formatted without caching. `undefined`
// options and an empty-string key can never collide: the key is prefixed by
// which of the two it is.
const FORMATTER_CACHE_LIMIT = 64;
const FORMATTER_KEY_LIMIT = 256;
const dateTimeFormats = new Map<string, Intl.DateTimeFormat>();
const numberFormats = new Map<string, Intl.NumberFormat>();
const pluralRulesByLocale = new Map<Locale, Intl.PluralRules>();

// Intl options are flat: sorting their own keys makes `{ a, b }` and `{ b, a }`
// one cache entry.
function stableStringify(options: object): string | undefined {
  const sorted: Record<string, unknown> = {};
  for (const name of Object.keys(options).sort()) {
    sorted[name] = (options as Record<string, unknown>)[name];
  }
  return JSON.stringify(sorted);
}

function cachedFormatter<T>(
  cache: Map<string, T>,
  locale: Locale,
  options: object | undefined,
  create: () => T,
): T {
  let optionsKey: string | undefined;
  try {
    optionsKey =
      options === undefined ? "u" : `o${stableStringify(options) ?? ""}`;
  } catch {
    optionsKey = undefined;
  }
  if (optionsKey === undefined || optionsKey.length > FORMATTER_KEY_LIMIT)
    return create();
  const key = `${locale}|${optionsKey}`;
  const hit = cache.get(key);
  if (hit !== undefined) {
    cache.delete(key);
    cache.set(key, hit);
    return hit;
  }
  const created = create();
  cache.set(key, created);
  if (cache.size > FORMATTER_CACHE_LIMIT) {
    const oldest = cache.keys().next().value;
    if (oldest !== undefined) cache.delete(oldest);
  }
  return created;
}

function pluralRules(locale: Locale): Intl.PluralRules {
  let rules = pluralRulesByLocale.get(locale);
  if (!rules) {
    rules = new Intl.PluralRules(locale);
    pluralRulesByLocale.set(locale, rules);
  }
  return rules;
}

/**
 * Translate a count-dependent message. Looks up `<key>.<plural category>`
 * for the active locale and falls back to `<key>.other`; `{count}` is filled in.
 */
export function trn(
  key: PluralMessageKey,
  count: number,
  params: MessageParams = {},
): string {
  const category = pluralRules(currentLocale).select(count);
  const specific = `${key}.${category}`;
  const resolved: MessageKey = isMessageKey(specific)
    ? specific
    : `${key}.other`;
  void catalogVersion;
  return t(resolved, currentLocale, { count, ...params });
}

/**
 * Translate a message that embeds one inline element (link, code, key cap).
 * The message carries one `{slot}` token per element; the text parts around
 * them are returned so the caller can render the elements in between.
 */
export function trParts(key: MessageKey, params?: MessageParams): string[] {
  void catalogVersion;
  return t(key, currentLocale, params).split("{slot}");
}

/**
 * Label for a machine state such as `connected` or `not_reported`. Known
 * states come from the `state.<value>` messages; anything else renders as the
 * plain words of the raw value.
 */
export function stateLabel(value: string | null | undefined): string {
  const raw = value || "unknown";
  const key = `state.${raw.replace(/-/g, "_")}`;
  void catalogVersion;
  return isMessageKey(key) ? t(key, currentLocale) : raw.replace(/[-_]/g, " ");
}

/** Format a date/time in the active locale. Invalid input renders as-is. */
export function formatDateTime(
  value: Date | string | number,
  options: Intl.DateTimeFormatOptions = {
    dateStyle: "medium",
    timeStyle: "short",
  },
): string {
  const date = value instanceof Date ? value : new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  return cachedFormatter(
    dateTimeFormats,
    currentLocale,
    options,
    () => new Intl.DateTimeFormat(currentLocale, options),
  ).format(date);
}

/** Format a date in the active locale. */
export function formatDate(value: Date | string | number): string {
  return formatDateTime(value, { dateStyle: "medium" });
}

/** Format a number in the active locale. */
export function formatNumber(
  value: number,
  options?: Intl.NumberFormatOptions,
): string {
  return cachedFormatter(
    numberFormats,
    currentLocale,
    options,
    () => new Intl.NumberFormat(currentLocale, options),
  ).format(value);
}

/** Format a share given in percent (`41.5` is 41.5 %) in the active locale. */
export function formatPercent(
  percent: number,
  maximumFractionDigits = 0,
): string {
  return formatNumber(percent / 100, {
    style: "percent",
    maximumFractionDigits,
  });
}

// Re-export types and utilities
export {
  type Locale,
  type MessageKey,
  type MessageParams,
  type PluralMessageKey,
  getAvailableLocales,
  isLocale,
  isMessageKey,
  localeDirection,
  t,
} from "./i18n";
