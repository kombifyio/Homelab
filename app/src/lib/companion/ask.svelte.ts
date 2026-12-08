/**
 * Lets a screen hand the Companion a question about what it shows.
 *
 * The Companion cannot see the page (it runs in the SDK's iframe), so a
 * failure that never reached the backend (a deploy-time 502, a timeout) is
 * invisible to its tools. A screen that shows such a failure asks on the
 * user's behalf with the exact error, through the controller CompanionHost
 * mounted once for the app, or the local Companion (LocalCompanionHost) when
 * the person chose a local answer.
 */

/** What a screen needs of a Companion: `CompanionController` of the embed SDK, or the local one. */
export interface CompanionAsker {
  submit(input: {
    prompt: string;
    freshSession?: boolean;
    harnessId?: string;
  }): void;
  /** Expands the panel; the conversation stays. */
  open?(): void;
  /** Minimises the panel; the conversation stays. */
  close?(): void;
}

// Raw, not a deep proxy: the unregister below compares against the controller
// it was handed, and a proxy would never equal it. A Companion mounted for a
// moment before the embedded mode was known then stayed "available" for good.
let active = $state.raw<CompanionAsker | null>(null);
let expanded = $state(false);

/** Registers the mounted controller; the returned function unregisters it. */
export function registerCompanion(controller: CompanionAsker): () => void {
  active = controller;
  expanded = false;
  return () => {
    if (active === controller) {
      active = null;
      expanded = false;
    }
  };
}

/** The mounted Companion reports whether its panel is expanded. */
export function reportCompanionOpen(
  controller: CompanionAsker,
  open: boolean,
): void {
  if (active === controller) expanded = open;
}

export const companion = {
  get available() {
    return active !== null;
  },
  /** Whether the mounted panel is expanded rather than minimised. */
  get isOpen() {
    return active !== null && expanded;
  },
  /** Expands or minimises the mounted panel; never switches it on or off. */
  setOpen(open: boolean): boolean {
    if (open && active?.open) {
      active.open();
      return true;
    }
    if (!open && active?.close) {
      active.close();
      return true;
    }
    return false;
  },
  /** Opens the panel on Homelab Factory (`ril-ops`, panel falls back to Companion) and sends `prompt` in a new conversation. */
  ask(prompt: string, options?: { harnessId?: string }): boolean {
    if (!active || !prompt.trim()) return false;
    active.submit({
      prompt,
      freshSession: true,
      harnessId: options?.harnessId ?? "ril-ops",
    });
    return true;
  },
};
