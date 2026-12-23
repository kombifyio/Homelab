import type { ManagedServerLocation } from "#lib/api/stacks.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import type { WizardPreviewState } from "./WizardPreviewController.js";

/** Continent names for the location ids of the catalog; an unknown id is named by its country. */
const CONTINENTS: Record<string, MessageKey> = {
  europe: "wizard.server.managed.locations.europe",
  america: "wizard.server.managed.locations.america",
  asia: "wizard.server.managed.locations.asia",
};

/** Whether a provider builds managed servers at this place; without a place it does. */
export function buildsAt(location: ManagedServerLocation | undefined, provider: string): boolean {
  return !location || Boolean(location.provider_regions[provider]);
}

/**
 * The region an order names at a chosen place. A provider that does not build
 * there gets the region of one that does: the order is then refused instead of
 * creating the server somewhere else.
 */
export function managedOrderRegion(location: ManagedServerLocation, provider: string): string {
  return location.provider_regions[provider] ?? Object.values(location.provider_regions)[0] ?? "";
}

/** "Frankfurt, Germany"; a place that is the country itself is named once. */
export function managedLocationPlace(location: ManagedServerLocation, locale: string): string {
  const country = (language: string) =>
    location.country_code
      ? (new Intl.DisplayNames([language], { type: "region" }).of(location.country_code) ?? "")
      : "";
  if (!location.place || country("en") === location.place) return country(locale) || location.place;
  return [location.place, country(locale)].filter(Boolean).join(", ");
}

export function managedLocationContinent(location: ManagedServerLocation, locale: string): string {
  const key = CONTINENTS[location.id];
  return key ? tr(key) : managedLocationPlace(location, locale);
}

/** A recommendation without the switches to a provider that does not build at the chosen place. */
export function keepManagedLocation(
  state: WizardPreviewState,
  location: ManagedServerLocation | undefined,
): WizardPreviewState {
  if (!location || state.phase !== "resolved") return state;
  const { server_fit: fit, pro_starters: starters } = state.result;
  const leaves = (action?: string, provider?: string) =>
    action === "switch_provider" && !buildsAt(location, provider ?? "");
  return {
    ...state,
    result: {
      ...state.result,
      ...(fit && leaves(fit.recovery?.action, fit.recovery?.provider_id)
        ? { server_fit: { ...fit, recovery: undefined } }
        : {}),
      ...(starters
        ? {
            pro_starters: Object.fromEntries(
              Object.entries(starters).map(([id, starter]) => [
                id,
                {
                  ...starter,
                  alternatives: starter.alternatives?.filter(
                    (item) => !leaves(item.kind, item.provider_id),
                  ),
                },
              ]),
            ),
          }
        : {}),
    },
  };
}
