/**
 * The language, with its country, and the time zone a home is set up for. The
 * wizard asks nothing: both come from the language on screen and the browser,
 * the review shows them, and the run writes them into the homelab's setup.
 */
import { matchBrowserLocale, type Locale } from "#lib/i18n.js";

export interface HomeRegion {
  /** BCP 47 tag with a country: de-AT. */
  language: string;
  /** IANA name; absent when the browser names none StackKits knows. */
  timeZone?: string;
}

/** Every home starts with these; nothing is written for them. */
const DEFAULT_REGION: HomeRegion = { language: "en-US", timeZone: "UTC" };

function withCountry(tag: string): string | undefined {
  try {
    const { language, region } = new Intl.Locale(tag).maximize();
    return region && /^[A-Z]{2}$/.test(region)
      ? `${language}-${region}`
      : undefined;
  } catch {
    return undefined;
  }
}

/**
 * The country is the one the browser names for the language on screen (de-AT);
 * without one it is the language's main country, as StackKits' own default is.
 */
export function deviceHomeRegion(locale: Locale): HomeRegion {
  const named = navigator.languages.find(
    (tag) =>
      /-[A-Z]{2}\b/.test(tag) &&
      matchBrowserLocale(tag) === locale &&
      withCountry(tag),
  );
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone ?? "";
  return {
    language: withCountry(named ?? locale) ?? DEFAULT_REGION.language,
    ...(zone.includes("/") || zone === "UTC" ? { timeZone: zone } : {}),
  };
}

export function isDefaultHomeRegion(region: HomeRegion): boolean {
  return (
    region.language === DEFAULT_REGION.language &&
    (region.timeZone ?? DEFAULT_REGION.timeZone) === DEFAULT_REGION.timeZone
  );
}

/** "Deutsch (Österreich) · Europe/Vienna" */
export function homeRegionLabel(region: HomeRegion, locale: Locale): string {
  const language = new Intl.DisplayNames([locale], {
    type: "language",
    languageDisplay: "standard",
  }).of(region.language);
  return [language, region.timeZone?.replaceAll("_", " ")]
    .filter(Boolean)
    .join(" · ");
}
