/**
 * Keyboard focus recovery for Home Assistant review transitions.
 *
 * Moves focus to the named element the person reads next only when the
 * previously focused control disappeared, became disabled, or was a transient
 * status note superseded by a new state. Deliberate focus on any active control
 * is never stolen.
 */

export interface InstallationTarget {
  readonly serverId: string;
  readonly ref: string;
}

/** Named focus targets in priority order inside the adoption review dialog. */
const ADOPTION_FOCUS_ORDER = [
  "error",
  "expired",
  "verified",
  "withdrawn",
  "checking",
  "stale",
  "draft",
] as const;

/** Whether an element is a disabled form control, including inside a disabled fieldset. */
export function isDisabledControl(element: Element | null): boolean {
  if (!(element instanceof HTMLElement)) return false;
  if (element.matches(":disabled")) return true;
  if ("disabled" in element && Boolean((element as HTMLButtonElement).disabled))
    return true;
  return element.closest("fieldset:disabled") !== null;
}

/**
 * The next element to focus inside `ServiceAdoptionDialog` after a state
 * transition, or null when focus already sits on an active control the person
 * chose deliberately.
 */
export function adoptionDialogFocusTarget(
  dialog: HTMLElement,
  content: HTMLElement,
  activeElement: Element | null,
): HTMLElement | null {
  const target = ADOPTION_FOCUS_ORDER.map((name) =>
    content.querySelector<HTMLElement>(`[data-adoption-focus="${name}"]`),
  ).find((candidate) => candidate !== null);
  if (!target) return null;

  const inside = activeElement !== null && dialog.contains(activeElement);
  const dropped =
    !inside ||
    activeElement === dialog ||
    (activeElement instanceof HTMLElement &&
      activeElement.matches("[data-modal-panel]"));
  const disabled = isDisabledControl(activeElement);
  const programmatic =
    activeElement instanceof HTMLElement &&
    activeElement.hasAttribute("data-adoption-focus");

  if (!dropped && !disabled && !programmatic) return null;
  if (activeElement === target) return null;
  return target;
}

/**
 * The control to focus on `/services/existing` after a review closes or a
 * choice is saved/discarded, or null when focus is already on an active
 * element inside the page content. Matches both server and source ref so
 * identical references in two homes never focus the wrong row.
 */
export function existingListFocusTarget(
  content: HTMLElement,
  target: InstallationTarget | null | undefined,
  activeElement: Element | null,
): HTMLElement | null {
  const keptFocus =
    activeElement !== null &&
    content.contains(activeElement) &&
    activeElement !== content &&
    !isDisabledControl(activeElement);
  if (keptFocus) return null;

  if (target?.ref && target.serverId) {
    const row = [
      ...content.querySelectorAll<HTMLElement>("[data-installation]"),
    ].find(
      (item) =>
        item.dataset.installation === target.ref &&
        item.dataset.server === target.serverId,
    );
    const buttons = [
      ...(row?.querySelectorAll<HTMLElement>("button") ?? []),
    ].filter((button) => !isDisabledControl(button));
    const action = buttons.at(-1);
    if (action) return action;
  }
  return activeElement === content ? null : content;
}
