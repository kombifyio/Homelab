/**
 * What the edit mode of a navigation needs beside the rules in `arrangement`:
 * the entries it lists (hidden ones at their place), and the pointer drag that
 * finds where an entry or a group would land. No framework in here.
 */
import {
  arrangedItem,
  fullRail,
  isHidden,
  moveGroup,
  REQUIRED_PLACES,
  resetRail,
  type ArrangedItem,
  type Navigation,
  type RailGroup,
  type RailId,
} from "./arrangement.js";

export interface EditorItem extends ArrangedItem {
  hidden: boolean;
  /** The way to the start page or the settings: it never goes away. */
  required: boolean;
}

export interface EditorGroup {
  id: string;
  label?: string;
  items: EditorItem[];
}

/**
 * The arrangement as the edit mode lists it: like `arrangeRail`, but with the
 * hidden places in their place and the empty groups as targets.
 */
export function editorGroups(
  rail: RailId,
  navigation: Navigation | null,
  defaults: readonly RailGroup[],
  available: (placeId: string) => boolean,
): EditorGroup[] {
  return fullRail(rail, navigation, defaults).map(({ id, label, items }) => ({
    id,
    ...(label ? { label } : {}),
    items: items.flatMap((entry) => {
      if (!entry.startsWith("link:") && !available(entry)) return [];
      const item = arrangedItem(navigation, entry);
      return item
        ? {
            ...item,
            hidden: isHidden(navigation, entry),
            required: REQUIRED_PLACES.has(entry),
          }
        : [];
    }),
  }));
}

/** The person changed something that a reset of this rail would take back. */
export const isRailChanged = (
  rail: RailId,
  navigation: Navigation | null,
): boolean =>
  JSON.stringify(resetRail(rail, navigation)) !== JSON.stringify(navigation);

/** Puts a group before another one (`null`: at the end). */
export function placeGroup(
  rail: RailId,
  navigation: Navigation | null,
  defaults: readonly RailGroup[],
  id: string,
  before: string | null,
): Navigation | null {
  const order = fullRail(rail, navigation, defaults).map((group) => group.id);
  const from = order.indexOf(id);
  const at = before === null ? order.length : order.indexOf(before);
  if (from < 0 || at < 0) return navigation;
  const to = at > from ? at - 1 : at;
  let next = navigation;
  for (let step = from; step !== to; step += to > from ? 1 : -1)
    next = moveGroup(rail, next, defaults, id, to > from ? 1 : -1);
  return next;
}

/** Where a dragged entry lands: in `group`, before `before` (`null`: at its end). */
export interface ItemTarget {
  group: string;
  before: string | null;
}

/** First element whose middle is below the pointer, by its data attribute. */
function firstBelow(
  elements: Iterable<HTMLElement>,
  y: number,
  name: string,
): string | null {
  for (const element of elements) {
    const { top, height } = element.getBoundingClientRect();
    if (y < top + height / 2) return element.dataset[name] ?? null;
  }
  return null;
}

/** `[data-nav-group]` holds `[data-nav-item]`; both carry their id. */
export function itemTargetAt(list: HTMLElement, y: number): ItemTarget | null {
  const groups = [...list.querySelectorAll<HTMLElement>("[data-nav-group]")];
  const group =
    groups.find((element) => y < element.getBoundingClientRect().bottom) ??
    groups.at(-1);
  if (!group?.dataset.navGroup) return null;
  return {
    group: group.dataset.navGroup,
    before: firstBelow(
      group.querySelectorAll<HTMLElement>("[data-nav-item]"),
      y,
      "navItem",
    ),
  };
}

export const groupTargetAt = (list: HTMLElement, y: number): string | null =>
  firstBelow(
    list.querySelectorAll<HTMLElement>("[data-nav-group]"),
    y,
    "navGroup",
  );

const DRAG_START_PX = 4;
const SCROLL_EDGE_PX = 40;
const SCROLL_STEP_PX = 8;

/**
 * Follows the pointer from a handle until it is let go. `over` gets the
 * pointer's height while dragging, `end` the last one, or `null` when the drag
 * was given up (Escape, a cancelled touch, a plain click). The list scrolls
 * while the pointer is at its edge.
 */
export function followDrag(
  event: PointerEvent,
  list: HTMLElement,
  over: (y: number) => void,
  end: (y: number | null) => void,
): void {
  if (event.button !== 0) return;
  const { pointerId } = event;
  const start = event.clientY;
  let y = start;
  let dragging = false;
  let frame = 0;

  const scroll = () => {
    const { top, bottom } = list.getBoundingClientRect();
    const step =
      y < top + SCROLL_EDGE_PX
        ? -SCROLL_STEP_PX
        : y > bottom - SCROLL_EDGE_PX
          ? SCROLL_STEP_PX
          : 0;
    const before = list.scrollTop;
    if (step) list.scrollTop += step;
    if (list.scrollTop !== before) over(y);
    frame = requestAnimationFrame(scroll);
  };
  const move = (next: PointerEvent) => {
    if (next.pointerId !== pointerId) return;
    y = next.clientY;
    if (!dragging && Math.abs(y - start) < DRAG_START_PX) return;
    if (!dragging) {
      dragging = true;
      frame = requestAnimationFrame(scroll);
    }
    over(y);
  };
  const stop = (result: number | null) => {
    cancelAnimationFrame(frame);
    window.removeEventListener("pointermove", move);
    window.removeEventListener("pointerup", up);
    window.removeEventListener("pointercancel", cancel);
    window.removeEventListener("keydown", key, true);
    end(result);
  };
  const up = (next: PointerEvent) => {
    if (next.pointerId === pointerId) stop(dragging ? next.clientY : null);
  };
  const cancel = (next: PointerEvent) => {
    if (next.pointerId === pointerId) stop(null);
  };
  const key = (next: KeyboardEvent) => {
    if (next.key !== "Escape") return;
    next.preventDefault();
    next.stopPropagation();
    stop(null);
  };
  window.addEventListener("pointermove", move);
  window.addEventListener("pointerup", up);
  window.addEventListener("pointercancel", cancel);
  window.addEventListener("keydown", key, true);
}
