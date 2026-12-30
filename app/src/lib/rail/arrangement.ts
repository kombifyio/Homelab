/**
 * `kombify.navigation/v1`: how a person (or their Companion) arranged the
 * navigation. One record per account (`navigation` of
 * `/api/v1/overview-preferences`) holds the order, groups, names, icons,
 * hidden places, own links and the start page of every kombify navigation.
 *
 * Ported as it is from kombify Cloud (`src/lib/home/navigation.ts`), the
 * reference of these rules; a rule changes there first. This product hands in
 * its default arrangement and says which places it can show now; everything
 * else follows from the record.
 *
 * - `arrangeRail` answers what a navigation shows.
 * - `fullRail` answers the whole arrangement (hidden, unknown and not yet
 *   available places included): what an editor works on and what is stored.
 * - Every edit is a function from one record to the next. It returns the given
 *   record itself when there is nothing to change.
 * - `navigationPatch` turns two records into the smallest body for `PUT`.
 */

/** The rails that share the record. `account`: Cloud's rail and the Companion app. */
export const NAVIGATION_RAILS = [
  "account",
  "homelab",
  "studio",
  "paperwork",
] as const;
export type RailId = (typeof NAVIGATION_RAILS)[number];

/** Lucide icon names (kebab-case) a place or link may carry. */
export const NAVIGATION_ICONS = [
  "home",
  "sofa",
  "server",
  "monitor",
  "tv",
  "music",
  "film",
  "image",
  "camera",
  "gamepad-2",
  "briefcase",
  "file-text",
  "mail",
  "calendar",
  "check-square",
  "message-circle",
  "users",
  "heart",
  "star",
  "bookmark",
  "folder",
  "hard-drive",
  "cloud",
  "globe",
  "link",
  "shopping-cart",
  "wallet",
  "wrench",
  "settings",
  "shield",
  "activity",
  "bot",
  "sparkles",
  "sun",
  "leaf",
  "book-open",
] as const;
export type NavigationIcon = (typeof NAVIGATION_ICONS)[number];

export const NAVIGATION_LIMITS = {
  links: 24,
  groupsPerRail: 12,
  itemsPerRail: 64,
  hidden: 200,
  items: 200,
  label: 40,
  url: 2048,
} as const;

/** "Discover more": the way back to everything that is hidden. */
export const DISCOVER_PLACE = "module:discover";

/** Start pages, settings and the way back: renamed and moved, never hidden. */
export const REQUIRED_PLACES: ReadonlySet<string> = new Set([
  "module:dashboard",
  "module:settings",
  DISCOVER_PLACE,
  "homelab:dashboard",
  "homelab:settings",
  "studio:companion",
  "paperwork:today",
  "paperwork:settings",
]);

export interface NavigationItem {
  label?: string;
  icon?: NavigationIcon;
}

export interface NavigationLink {
  /** `lnk_` and eight characters; a rail names it as `link:<id>`. */
  id: string;
  label: string;
  url: string;
  icon?: NavigationIcon;
}

export interface RailGroup {
  /** A group of the product (`main`), or an own one (`grp_` and eight characters). */
  id: string;
  /** Absent: the product's own title for its group. An own group has one. */
  label?: string;
  /** Place ids and `link:<id>`, in order. */
  items: string[];
}

export interface Navigation {
  /** The place the product opens with; null: its own start page. */
  start: string | null;
  /** Places taken out of every rail. Wins over everything else. */
  hidden: string[];
  /** Own names and icons, by place id. */
  items: Record<string, NavigationItem>;
  links: NavigationLink[];
  /** Order and groups per rail; an absent rail has the product's arrangement. */
  rails: Partial<Record<RailId, RailGroup[]>>;
}

/** A partial change: see `mergeNavigation`. */
export interface NavigationPatch {
  start?: string | null;
  hidden?: string[];
  items?: Record<string, NavigationItem | null>;
  links?: NavigationLink[];
  rails?: Partial<Record<RailId, RailGroup[] | null>>;
}

export const emptyNavigation = (): Navigation => ({
  start: null,
  hidden: [],
  items: {},
  links: [],
  rails: {},
});

// ---------------------------------------------------------------- vocabulary

const PLACE =
  /^(?:module:[a-z][a-z0-9-]{0,63}|(?:homelab|studio|paperwork):[a-z0-9][a-z0-9-]{0,47}|app:[^\s\p{C}]{1,124})$/u;
const LINK_ID = /^lnk_[a-z0-9]{8}$/;
const OWN_GROUP = /^grp_[a-z0-9]{8}$/;
const PRODUCT_GROUP = /^[a-z][a-z0-9-]{0,47}$/;
/** Line breaks, control characters and the marks that turn text around. */
const NOT_PLAIN = /[\p{Cc}\u2028\u2029\u202a-\u202e\u2066-\u2069]/u;

/** By form only: a product adds a section without a release anywhere else. */
export const isNavigationPlace = (id: string): boolean => PLACE.test(id);
export const isLinkId = (id: string): boolean => LINK_ID.test(id);
export const isOwnGroupId = (id: string): boolean => OWN_GROUP.test(id);
export const isGroupId = (id: string): boolean =>
  OWN_GROUP.test(id) || PRODUCT_GROUP.test(id);
export const isNavigationIcon = (name: unknown): name is NavigationIcon =>
  NAVIGATION_ICONS.includes(name as NavigationIcon);

/** How a rail names an own link. */
export const linkItem = (linkId: string): string => `link:${linkId}`;
const linkOf = (item: string): string | null =>
  item.startsWith("link:") ? item.slice(5) : null;
export const isRailItem = (id: string): boolean =>
  isNavigationPlace(id) || LINK_ID.test(linkOf(id) ?? "");

/** The name as it is stored, or null when it is none: one plain line of 1 to 40 characters. */
export function cleanLabel(value: unknown): string | null {
  if (typeof value !== "string") return null;
  const label = value.trim();
  const length = [...label].length;
  return length < 1 || length > NAVIGATION_LIMITS.label || NOT_PLAIN.test(label)
    ? null
    : label;
}

/** The address as it is stored, or null: `https:`, no sign-in data in it, at most 2,048 characters. */
export function cleanUrl(value: unknown): string | null {
  if (typeof value !== "string") return null;
  const text = value.trim();
  if (text.length > NAVIGATION_LIMITS.url || !/^https:\/\//i.test(text))
    return null;
  try {
    const url = new URL(text);
    return url.protocol === "https:" &&
      url.hostname &&
      !url.username &&
      !url.password &&
      url.href.length <= NAVIGATION_LIMITS.url
      ? url.href
      : null;
  } catch {
    return null;
  }
}

/** Where an own link goes, to show beside its name: host name and an unusual port. */
export function linkHost(url: string): string {
  try {
    return new URL(url).host;
  } catch {
    return "";
  }
}

/** "nas.example.org" or "192.168.1.5", never "2.5" or "v2.10". */
const HOST_NAME =
  /^(?:(?:[\p{L}\p{M}\p{N}_-]+\.)+\p{L}[\p{L}\p{M}\p{N}-]+|\d{1,3}(?:\.\d{1,3}){3})$/u;

/**
 * A link never hides where it goes: a name that itself reads like an address
 * (it holds "://", or it is a host name, with or without port and path) is
 * refused unless it is the link's own host. Every surface also shows
 * `linkHost` with the name.
 */
export function isLinkLabel(label: string, url: string): boolean {
  // As the eye reads it: wide forms as plain ones, without invisible characters.
  const text = label
    .normalize("NFKC")
    .replace(/\p{Cf}/gu, "")
    .trim();
  if (text.includes("://")) return false;
  const name = text.split(/[/?#:]/, 1)[0]!;
  if (!HOST_NAME.test(name)) return true;
  try {
    return new URL(`https://${name}`).hostname === new URL(url).hostname;
  } catch {
    return false;
  }
}

const ID_CHARACTERS = "abcdefghijklmnopqrstuvwxyz0123456789";

/** A new id for an own link (`lnk_`) or group (`grp_`). */
export function newNavigationId(kind: "lnk" | "grp"): string {
  const bytes = crypto.getRandomValues(new Uint8Array(8));
  return `${kind}_${[...bytes].map((byte) => ID_CHARACTERS[byte % 36]).join("")}`;
}

// ---------------------------------------------------------------------- read

const record = (value: unknown): Record<string, unknown> =>
  value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
const list = (value: unknown): unknown[] => (Array.isArray(value) ? value : []);
const unique = <T>(values: readonly T[]): T[] => [...new Set(values)];

/**
 * The record from anything that was stored or sent. What this version cannot
 * read is left out and the rest stays; null when nothing is left.
 */
export function readNavigation(value: unknown): Navigation | null {
  const raw = record(value);
  const links: NavigationLink[] = [];
  for (const entry of list(raw.links).map(record)) {
    const label = cleanLabel(entry.label);
    const url = cleanUrl(entry.url);
    if (typeof entry.id !== "string" || !isLinkId(entry.id) || !label || !url)
      continue;
    if (!isLinkLabel(label, url)) continue;
    if (links.some((link) => link.id === entry.id)) continue;
    links.push({
      id: entry.id,
      label,
      url,
      ...(isNavigationIcon(entry.icon) ? { icon: entry.icon } : {}),
    });
  }
  const known = new Set(links.map((link) => linkItem(link.id)));
  const places = (values: unknown): string[] =>
    unique(
      list(values).filter(
        (id): id is string => typeof id === "string" && isNavigationPlace(id),
      ),
    );
  const items: Navigation["items"] = {};
  for (const [id, entry] of Object.entries(record(raw.items))) {
    const label = cleanLabel(record(entry).label);
    const { icon } = record(entry);
    if (isNavigationPlace(id) && (label || isNavigationIcon(icon)))
      items[id] = {
        ...(label ? { label } : {}),
        ...(isNavigationIcon(icon) ? { icon } : {}),
      };
  }
  const rails: Navigation["rails"] = {};
  for (const rail of NAVIGATION_RAILS) {
    const placed = new Set<string>();
    const groups: RailGroup[] = [];
    for (const group of list(record(raw.rails)[rail]).map(record)) {
      if (typeof group.id !== "string" || !isGroupId(group.id)) continue;
      if (groups.some((other) => other.id === group.id)) continue;
      const label = cleanLabel(group.label);
      if (isOwnGroupId(group.id) && !label) continue;
      const held = list(group.items).filter(
        (id): id is string =>
          typeof id === "string" &&
          (isNavigationPlace(id) || known.has(id)) &&
          !placed.has(id) &&
          Boolean(placed.add(id)),
      );
      groups.push({ id: group.id, ...(label ? { label } : {}), items: held });
    }
    if (groups.length) rails[rail] = groups;
  }
  return orNull({
    start:
      typeof raw.start === "string" && isNavigationPlace(raw.start)
        ? raw.start
        : null,
    hidden: places(raw.hidden).filter((id) => !REQUIRED_PLACES.has(id)),
    items,
    links,
    rails,
  });
}

/** A record that says nothing is no record: back to the product's defaults. */
export function orNull(navigation: Navigation): Navigation | null {
  return navigation.start === null &&
    navigation.hidden.length === 0 &&
    Object.keys(navigation.items).length === 0 &&
    navigation.links.length === 0 &&
    Object.keys(navigation.rails).length === 0
    ? null
    : navigation;
}

// ------------------------------------------------------------------- arrange

const copyGroups = (groups: readonly RailGroup[]): RailGroup[] =>
  groups.map((group) => ({ ...group, items: [...group.items] }));

/** Last, but before "Discover more" when that closes the group. */
function append(group: RailGroup, id: string): void {
  if (group.items.at(-1) === DISCOVER_PLACE)
    group.items.splice(group.items.length - 1, 0, id);
  else group.items.push(id);
}

/**
 * The whole arrangement of a rail: the stored groups in their order (or the
 * product's defaults), then every default place nobody placed, at the end of
 * its default group (of the last group when that one is gone). An own link
 * that stands in no rail closes the account's rail.
 */
export function fullRail(
  rail: RailId,
  navigation: Navigation | null,
  defaults: readonly RailGroup[],
): RailGroup[] {
  const stored = navigation?.rails[rail];
  const groups = copyGroups(stored?.length ? stored : defaults);
  if (stored?.length) {
    const placed = new Set(groups.flatMap((group) => group.items));
    for (const group of defaults)
      for (const id of group.items) {
        if (placed.has(id)) continue;
        const home =
          groups.find((other) => other.id === group.id) ?? groups.at(-1)!;
        append(home, id);
      }
  }
  if (rail === "account" && navigation && groups.length) {
    const placed = new Set(
      [groups, ...Object.values(navigation.rails)].flatMap((other) =>
        other.flatMap((group) => group.items),
      ),
    );
    for (const { id } of navigation.links)
      if (!placed.has(linkItem(id))) append(groups.at(-1)!, linkItem(id));
  }
  return groups;
}

export interface ArrangedItem {
  /** The place id, or `link:<id>`. */
  id: string;
  /** The person's own name; absent: the product's. */
  label?: string;
  icon?: NavigationIcon;
  /** Only on an own link: opens in a new tab with `noopener noreferrer`. */
  url?: string;
}

export interface ArrangedGroup {
  id: string;
  /** The person's own title; absent: the product's for its group. */
  label?: string;
  items: ArrangedItem[];
}

export const isHidden = (navigation: Navigation | null, id: string): boolean =>
  !REQUIRED_PLACES.has(id) && (navigation?.hidden.includes(id) ?? false);

/** One entry with the person's own name and icon. */
export function arrangedItem(
  navigation: Navigation | null,
  id: string,
): ArrangedItem | null {
  const linkId = linkOf(id);
  if (linkId === null) return { id, ...navigation?.items[id] };
  const link = navigation?.links.find((entry) => entry.id === linkId);
  return link
    ? {
        id,
        label: link.label,
        url: link.url,
        ...(link.icon ? { icon: link.icon } : {}),
      }
    : null;
}

/**
 * What a rail shows: `fullRail` without the places that are hidden, that the
 * product does not know or that this person may not see now (`shows`), and
 * without empty groups.
 */
export function arrangeRail(
  rail: RailId,
  navigation: Navigation | null,
  defaults: readonly RailGroup[],
  shows: (placeId: string) => boolean,
): ArrangedGroup[] {
  return fullRail(rail, navigation, defaults)
    .map(({ id, label, items }) => ({
      id,
      ...(label ? { label } : {}),
      items: items.flatMap((item) => {
        if (
          linkOf(item) === null &&
          (isHidden(navigation, item) || !shows(item))
        )
          return [];
        return arrangedItem(navigation, item) ?? [];
      }),
    }))
    .filter((group) => group.items.length > 0);
}

// ---------------------------------------------------------------------- edit

type Held = Navigation | null;
const from = (navigation: Held): Navigation => navigation ?? emptyNavigation();

/** Takes a place out of every navigation. It opens by address, search and "Discover more". */
export function hidePlace(navigation: Held, id: string): Held {
  if (REQUIRED_PLACES.has(id) || !isNavigationPlace(id)) return navigation;
  if (navigation?.hidden.includes(id)) return navigation;
  const base = from(navigation);
  return base.hidden.length >= NAVIGATION_LIMITS.hidden
    ? navigation
    : { ...base, hidden: [...base.hidden, id] };
}

export function showPlace(navigation: Held, id: string): Held {
  return navigation?.hidden.includes(id)
    ? {
        ...navigation,
        hidden: navigation.hidden.filter((other) => other !== id),
      }
    : navigation;
}

/** Writes a rail; the stored one is always the whole arrangement. */
function withRail(
  rail: RailId,
  navigation: Held,
  groups: RailGroup[],
): Navigation {
  const base = from(navigation);
  return { ...base, rails: { ...base.rails, [rail]: groups } };
}

/**
 * Puts an entry into a group, directly before another entry of it (`null`:
 * at its end). Entries this product does not show keep their place.
 */
export function placeItem(
  rail: RailId,
  navigation: Held,
  defaults: readonly RailGroup[],
  id: string,
  groupId: string,
  before: string | null,
): Held {
  if (id === before) return navigation;
  const groups = fullRail(rail, navigation, defaults);
  const held = JSON.stringify(groups);
  const target = groups.find((group) => group.id === groupId);
  if (!target || !groups.some((group) => group.items.includes(id)))
    return navigation;
  if (before !== null && !target.items.includes(before)) return navigation;
  for (const group of groups)
    group.items = group.items.filter((other) => other !== id);
  target.items.splice(
    before === null ? target.items.length : target.items.indexOf(before),
    0,
    id,
  );
  return JSON.stringify(groups) === held
    ? navigation
    : withRail(rail, navigation, groups);
}

/**
 * One step up or down among the entries the person sees (`shown`), over the
 * border into the neighbouring group: what the arrow keys do.
 */
export function moveItem(
  rail: RailId,
  navigation: Held,
  defaults: readonly RailGroup[],
  id: string,
  delta: -1 | 1,
  shown: (id: string) => boolean,
): Held {
  const groups = fullRail(rail, navigation, defaults).map((group) => ({
    id: group.id,
    items: group.items.filter((item) => item === id || shown(item)),
  }));
  const at = groups.findIndex((group) => group.items.includes(id));
  if (at < 0) return navigation;
  const { id: groupId, items } = groups[at]!;
  const index = items.indexOf(id);
  const place = (group: string, before: string | null) =>
    placeItem(rail, navigation, defaults, id, group, before);
  if (delta < 0) {
    if (index > 0) return place(groupId, items[index - 1]!);
    const above = groups[at - 1];
    return above ? place(above.id, null) : navigation;
  }
  if (index < items.length - 1) return place(groupId, items[index + 2] ?? null);
  const below = groups[at + 1];
  return below ? place(below.id, below.items[0] ?? null) : navigation;
}

/** An own name for a place or link; null gives a place its own name back. */
export function renameItem(
  navigation: Held,
  id: string,
  label: string | null,
): Held {
  const clean = label === null ? undefined : (cleanLabel(label) ?? null);
  if (clean === null) return navigation;
  return withItem(navigation, id, { label: clean });
}

/** An own icon for a place or link; null gives the default back. */
export function setItemIcon(
  navigation: Held,
  id: string,
  icon: NavigationIcon | null,
): Held {
  return withItem(navigation, id, { icon: icon ?? undefined });
}

function withItem(
  navigation: Held,
  id: string,
  change: { label?: string | undefined; icon?: NavigationIcon | undefined },
): Held {
  const linkId = linkOf(id);
  if (linkId !== null) return updateLink(navigation, linkId, change);
  if (!isNavigationPlace(id)) return navigation;
  const base = from(navigation);
  const held = base.items[id] ?? {};
  const next = { ...held, ...change };
  if (next.label === held.label && next.icon === held.icon) return navigation;
  const items = { ...base.items };
  delete items[id];
  if (next.label || next.icon) {
    if (Object.keys(items).length >= NAVIGATION_LIMITS.items) return navigation;
    items[id] = {
      ...(next.label ? { label: next.label } : {}),
      ...(next.icon ? { icon: next.icon } : {}),
    };
  }
  return { ...base, items };
}

/** Adds an own link at the end of a group (default: the last one). */
export function addLink(
  rail: RailId,
  navigation: Held,
  defaults: readonly RailGroup[],
  link: NavigationLink,
  groupId?: string,
): Held {
  const label = cleanLabel(link.label);
  const url = cleanUrl(link.url);
  const base = from(navigation);
  if (
    !label ||
    !url ||
    !isLinkLabel(label, url) ||
    !isLinkId(link.id) ||
    base.links.some((other) => other.id === link.id) ||
    base.links.length >= NAVIGATION_LIMITS.links
  )
    return navigation;
  const groups = fullRail(rail, navigation, defaults);
  const target = groups.find((group) => group.id === groupId) ?? groups.at(-1);
  if (!target) return navigation;
  append(target, linkItem(link.id));
  return {
    ...withRail(rail, base, groups),
    links: [...base.links, { ...link, label, url }],
  };
}

export function updateLink(
  navigation: Held,
  linkId: string,
  change: { label?: string; url?: string; icon?: NavigationIcon },
): Held {
  const held = navigation?.links.find((link) => link.id === linkId);
  if (!navigation || !held) return navigation;
  const label = "label" in change ? cleanLabel(change.label) : held.label;
  const url = "url" in change ? cleanUrl(change.url) : held.url;
  if (!label || !url || !isLinkLabel(label, url)) return navigation;
  const icon = "icon" in change ? change.icon : held.icon;
  if (label === held.label && url === held.url && icon === held.icon)
    return navigation;
  const next = { id: linkId, label, url, ...(icon ? { icon } : {}) };
  return {
    ...navigation,
    links: navigation.links.map((link) => (link.id === linkId ? next : link)),
  };
}

/** Removes an own link everywhere it stands. */
export function removeLink(navigation: Held, linkId: string): Held {
  if (!navigation?.links.some((link) => link.id === linkId)) return navigation;
  return {
    ...navigation,
    links: navigation.links.filter((link) => link.id !== linkId),
    rails: withoutItems(navigation.rails, new Set([linkItem(linkId)])),
  };
}

function withoutItems(
  rails: Navigation["rails"],
  gone: ReadonlySet<string>,
): Navigation["rails"] {
  return Object.fromEntries(
    Object.entries(rails).map(([rail, groups]) => [
      rail,
      groups.map((group) => ({
        ...group,
        items: group.items.filter((id) => !gone.has(id)),
      })),
    ]),
  );
}

/** Adds an own, still empty group at the end. */
export function addGroup(
  rail: RailId,
  navigation: Held,
  defaults: readonly RailGroup[],
  group: { id: string; label: string },
): Held {
  const label = cleanLabel(group.label);
  const groups = fullRail(rail, navigation, defaults);
  if (
    !label ||
    !isOwnGroupId(group.id) ||
    groups.some((other) => other.id === group.id) ||
    groups.length >= NAVIGATION_LIMITS.groupsPerRail
  )
    return navigation;
  return withRail(rail, navigation, [
    ...groups,
    { id: group.id, label, items: [] },
  ]);
}

/** null gives a group of the product its own title back. */
export function renameGroup(
  rail: RailId,
  navigation: Held,
  defaults: readonly RailGroup[],
  groupId: string,
  label: string | null,
): Held {
  const clean = label === null ? null : cleanLabel(label);
  if (clean === null && (label !== null || isOwnGroupId(groupId)))
    return navigation;
  const groups = fullRail(rail, navigation, defaults);
  const group = groups.find((other) => other.id === groupId);
  if (!group || (group.label ?? null) === clean) return navigation;
  if (clean) group.label = clean;
  else delete group.label;
  return withRail(rail, navigation, groups);
}

export function moveGroup(
  rail: RailId,
  navigation: Held,
  defaults: readonly RailGroup[],
  groupId: string,
  delta: -1 | 1,
): Held {
  const groups = fullRail(rail, navigation, defaults);
  const at = groups.findIndex((group) => group.id === groupId);
  if (at < 0 || !groups[at + delta]) return navigation;
  groups.splice(at + delta, 0, ...groups.splice(at, 1));
  return withRail(rail, navigation, groups);
}

/** Dissolves a group; what it held joins the group before it (else the next). */
export function removeGroup(
  rail: RailId,
  navigation: Held,
  defaults: readonly RailGroup[],
  groupId: string,
): Held {
  const groups = fullRail(rail, navigation, defaults);
  const at = groups.findIndex((group) => group.id === groupId);
  if (at < 0 || groups.length === 1) return navigation;
  const [gone] = groups.splice(at, 1);
  if (at > 0) for (const id of gone!.items) append(groups[at - 1]!, id);
  else groups[0]!.items.unshift(...gone!.items);
  return withRail(rail, navigation, groups);
}

/** The place the product opens with; null: its own start page. */
export function setStart(navigation: Held, id: string | null): Held {
  if (id !== null && !isNavigationPlace(id)) return navigation;
  return (navigation?.start ?? null) === id
    ? navigation
    : { ...from(navigation), start: id };
}

const placesOf: Record<RailId, RegExp> = {
  account: /^(?:module|app):/,
  homelab: /^homelab:/,
  studio: /^studio:/,
  paperwork: /^paperwork:/,
};

/**
 * One navigation back to the product's defaults: its arrangement, and the
 * names, icons, hidden places and start page of its own places. Links go with
 * the last rail that shows them. The other rails stay as they are.
 */
export function resetRail(rail: RailId, navigation: Held): Held {
  if (!navigation) return navigation;
  const own = placesOf[rail];
  const rails = { ...navigation.rails };
  delete rails[rail];
  const placed = new Set(
    Object.values(rails).flatMap((groups) =>
      groups.flatMap((group) => group.items),
    ),
  );
  const standing = new Set(
    navigation.rails[rail]?.flatMap((group) => group.items),
  );
  return orNull({
    start:
      navigation.start && own.test(navigation.start) ? null : navigation.start,
    hidden: navigation.hidden.filter((id) => !own.test(id)),
    items: Object.fromEntries(
      Object.entries(navigation.items).filter(([id]) => !own.test(id)),
    ),
    links: navigation.links.filter(({ id }) => {
      const item = linkItem(id);
      return placed.has(item) || !(standing.has(item) || rail === "account");
    }),
    rails,
  });
}

// ---------------------------------------------------------------------- save

const same = (a: unknown, b: unknown): boolean =>
  JSON.stringify(a) === JSON.stringify(b);

/** Only what changed between two records, as `navigation` of `PUT`; null: nothing did. */
export function navigationPatch(
  before: Held,
  after: Held,
): { navigation: NavigationPatch | null } | null {
  if (same(before, after)) return null;
  const target = after && orNull(after);
  if (!target) return before && orNull(before) ? { navigation: null } : null;
  const base = from(before);
  const entries = <T>(
    held: Record<string, T | undefined>,
    next: Record<string, T | undefined>,
  ): Record<string, T | null> =>
    Object.fromEntries(
      unique([...Object.keys(held), ...Object.keys(next)])
        .filter((key) => !same(held[key], next[key]))
        .map((key) => [key, next[key] ?? null]),
    );
  const items = entries(base.items, target.items);
  const rails = entries(base.rails, target.rails) as NavigationPatch["rails"];
  const patch: NavigationPatch = {
    ...(base.start === target.start ? {} : { start: target.start }),
    ...(same(base.hidden, target.hidden) ? {} : { hidden: target.hidden }),
    ...(Object.keys(items).length ? { items } : {}),
    ...(same(base.links, target.links) ? {} : { links: target.links }),
    ...(Object.keys(rails!).length ? { rails } : {}),
  };
  return Object.keys(patch).length ? { navigation: patch } : null;
}

/**
 * The record after a patch, or why it is refused (`reason` of
 * `overview_navigation_invalid`). `start`, `hidden` and `links` are replaced;
 * `items` per place and `rails` per rail, where null removes the entry; an
 * absent field stays. Taking a link out of `links` takes it out of every rail
 * the patch does not carry. A patch of null starts over.
 */
export function mergeNavigation(
  current: Held,
  patch: NavigationPatch | null,
): { navigation: Held } | { reason: string } {
  if (patch === null) return { navigation: null };
  const base = from(current);
  const next: Navigation = {
    start: patch.start === undefined ? base.start : patch.start,
    hidden: unique(patch.hidden ?? base.hidden),
    items: { ...base.items },
    links: patch.links ?? base.links,
    rails: {},
  };
  for (const [id, item] of Object.entries(patch.items ?? {}))
    if (item?.label || item?.icon) next.items[id] = item;
    else delete next.items[id];
  const known = new Set(next.links.map((link) => linkItem(link.id)));
  const dangling = new Set(
    base.links.map((link) => linkItem(link.id)).filter((id) => !known.has(id)),
  );
  next.rails = withoutItems(base.rails, dangling);
  for (const [rail, groups] of Object.entries(patch.rails ?? {}) as [
    RailId,
    RailGroup[] | null,
  ][])
    if (groups?.length) next.rails[rail] = groups;
    else delete next.rails[rail];
  const reason = navigationProblem(next);
  return reason ? { reason } : { navigation: orNull(next) };
}

/** What holds between the parts of a record; the form of each part is checked before. */
export function navigationProblem(navigation: Navigation): string | null {
  const { hidden, items, links, rails } = navigation;
  if (hidden.some((id) => REQUIRED_PLACES.has(id)))
    return "navigation_place_required";
  if (Object.keys(items).length > NAVIGATION_LIMITS.items)
    return "navigation.items.limit";
  const known = new Set(links.map((link) => linkItem(link.id)));
  if (known.size !== links.length) return "navigation.links.id";
  if (!links.every((link) => isLinkLabel(link.label, link.url)))
    return "navigation.links.label";
  for (const groups of Object.values(rails)) {
    const ids = groups.map((group) => group.id);
    if (new Set(ids).size !== ids.length) return "navigation.rails.id";
    if (groups.some((group) => isOwnGroupId(group.id) && !group.label))
      return "navigation.rails.label";
    const placed = groups.flatMap((group) => group.items);
    if (placed.length > NAVIGATION_LIMITS.itemsPerRail)
      return "navigation.rails.items.limit";
    if (
      new Set(placed).size !== placed.length ||
      placed.some((id) => linkOf(id) !== null && !known.has(id))
    )
      return "navigation.rails.items";
  }
  return null;
}
