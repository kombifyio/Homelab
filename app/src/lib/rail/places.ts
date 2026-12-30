/**
 * Homelab's rail entries as places of the account's navigation record
 * (`rails.homelab`): the stable id of each entry is `homelab:<nav item id>`,
 * the default arrangement is `sidebarNavGroups`. The dashboard and the
 * settings are never hidden (`REQUIRED_PLACES`).
 */
import {
  sidebarNavGroups,
  visibleNavItems,
  type NavGroup,
  type NavItem,
} from "#lib/navigation.js";
import {
  arrangeRail,
  type ArrangedItem,
  type Navigation,
  type RailGroup,
} from "./arrangement.js";

const placeId = (item: NavItem): string => `homelab:${item.id}`;

const ENTRIES: ReadonlyMap<string, NavItem> = new Map(
  sidebarNavGroups
    .flatMap((group) => group.items)
    .map((item) => [placeId(item), item]),
);
const GROUPS: ReadonlyMap<string, NavGroup> = new Map(
  sidebarNavGroups.map((group) => [group.id, group]),
);

/** This browser's copy of the record; signing out removes it. */
export const NAVIGATION_COPY_KEY = "homelab-navigation-copy";

/** The rail nobody arranged. */
export const DEFAULT_RAIL: readonly RailGroup[] = sidebarNavGroups.map(
  (group) => ({ id: group.id, items: group.items.map(placeId) }),
);

/** The entry of a place id; none for an own link or an id of a later version. */
export const railEntry = (id: string): NavItem | undefined => ENTRIES.get(id);
/** The product's group; none for a group the person added. */
export const railGroup = (id: string): NavGroup | undefined => GROUPS.get(id);

/** Which places this person and this window can show now (flags, phone-only entries). */
export function availablePlaces(
  isFeatureEnabled: (feature: string) => boolean,
  phone: boolean,
): (id: string) => boolean {
  const shown = new Set(
    visibleNavItems([...ENTRIES.values()], isFeatureEnabled, phone).map(
      placeId,
    ),
  );
  return (id) => shown.has(id);
}

export interface RailSection {
  id: string;
  /** The person's own title. */
  label?: string;
  /** The product's group, for its title when there is no own one. */
  product?: NavGroup;
  items: RailSectionItem[];
}

/** Either an entry of the product (with an own name and icon) or an own link. */
export type RailSectionItem = ArrangedItem &
  ({ entry: NavItem } | { entry?: undefined; label: string; url: string });

/** What the rail shows: the one list both shells render. */
export function railSections(
  navigation: Navigation | null,
  isFeatureEnabled: (feature: string) => boolean,
  phone: boolean,
): RailSection[] {
  return arrangeRail(
    "homelab",
    navigation,
    DEFAULT_RAIL,
    availablePlaces(isFeatureEnabled, phone),
  ).map((group) => {
    const product = railGroup(group.id);
    return {
      id: group.id,
      ...(group.label ? { label: group.label } : {}),
      ...(product ? { product } : {}),
      items: group.items.flatMap((item): RailSectionItem[] => {
        const entry = railEntry(item.id);
        if (entry) return [{ ...item, entry }];
        const { label, url } = item;
        return label && url ? [{ ...item, label, url }] : [];
      }),
    };
  });
}
