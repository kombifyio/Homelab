import { getIonosDatacenterChoices } from "./standardBundle.js";
import type { ManagedProviderID } from "./types.js";

/**
 * Provider presentation only. Every plan with a managed server gets every
 * provider; which one a new server starts at is `provider_order` of the
 * offering, and free capacity comes from the create protection read.
 */
export const managedProviders = [
  {
    value: "ionos",
    label: "IONOS",
    domain: "ionos.com",
    logoUrl: undefined,
    place: undefined,
    partner: true,
    website: "https://www.ionos.de/server/vps",
  },
  {
    value: "centron",
    label: "centron",
    domain: "centron.de",
    logoUrl: undefined,
    place: { country: "DE" },
    partner: true,
    website: "https://www.centron.de/",
  },
  {
    value: "gcp",
    label: "Google Cloud",
    domain: "cloud.google.com",
    // The application icon mirror carries no Google Cloud mark.
    logoUrl: "/brand/providers/google-cloud.svg",
    place: { city: "Frankfurt" },
    partner: false,
    website: "https://cloud.google.com/compute",
  },
] as const satisfies ReadonlyArray<{
  value: ManagedProviderID;
  label: string;
  domain: string;
  logoUrl: string | undefined;
  /** Where the provider's servers stand, for people. IONOS has its own list. */
  place: { city: string } | { country: string } | undefined;
  /** Whether the partner directory offers it for renting a server directly. */
  partner: boolean;
  website: string;
}>;

/** Narrow a stored or received provider id to one the wizard can create at. */
export function isManagedProviderID(value: unknown): value is ManagedProviderID {
  return managedProviders.some((provider) => provider.value === value);
}

/** Where a server of this provider stands, for people; an unknown location is shown as it is. */
export function managedProviderPlace(value: string | undefined, locale: string, location = ""): string {
  const place = managedProviders.find((provider) => provider.value === value)?.place;
  if (!place) {
    // An IONOS location can carry a sub-location: "de/fra/2" stands in Frankfurt too.
    const city = getIonosDatacenterChoices().find((item) => `${location}/`.startsWith(`${item.value}/`));
    return city?.label ?? location;
  }
  if ("city" in place) return place.city;
  return new Intl.DisplayNames([locale], { type: "region" }).of(place.country) ?? place.country;
}

/** The provider's name for people; an unknown id is shown as it is. */
export function managedProviderLabel(value?: string): string {
  return managedProviders.find((provider) => provider.value === value)?.label ?? value ?? "";
}
