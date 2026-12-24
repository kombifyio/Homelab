/**
 * The two states of the Companion control in the rail head, each derived only
 * from what this window knows; nothing is assumed ready. Read inside
 * `$derived`, so the words follow the language.
 *
 * - `ready`: switched on and usable now (green).
 * - `off`: off, not installed, not running, unavailable here or still being
 *   checked (grey); the reason says which.
 * - `busy`: a write is running (neutral pulse).
 * - `error`: a real failure, not merely "off": a refused switch, a read that
 *   failed (red).
 */
import { tr } from "#lib/i18n.svelte.js";
import type { CompanionSettingsState } from "#lib/settings/companion/controller.js";
import type { CompanionPanelPlace } from "#lib/stores/companionPanel.svelte.js";

export type CompanionTone = "ready" | "off" | "busy" | "error";

export interface CompanionStatus {
  tone: CompanionTone;
  label: string;
  reason?: string;
}

/**
 * The Companion panel inside Homelab: the person's switch for this app, where
 * the panel can mount (`companionPanelPlace`), whether it is mounted and
 * switched on (registered with `companion`) and whether it is expanded. The PC Companion does not affect it; both may run
 * together.
 */
export function panelStatus(input: {
  enabled: boolean;
  place: CompanionPanelPlace;
  mounted: boolean;
  open: boolean;
  /** This window can set up a local AI, which answers without an account. */
  ownAi: boolean;
}): CompanionStatus {
  // Before the switch: it changes nothing here, on or off.
  if (input.place === "no-account") {
    return {
      tone: "off",
      label: tr("companion.header.state.unavailable"),
      reason: input.ownAi
        ? tr("companion.header.panel.accountOrAiReason")
        : tr("companion.header.panel.accountReason"),
    };
  }
  if (!input.enabled) {
    return {
      tone: "off",
      label: tr("companion.header.state.off"),
      reason: tr("companion.header.panel.offReason"),
    };
  }
  if (input.place === "elsewhere") {
    return {
      tone: "off",
      label: tr("companion.header.state.unavailable"),
      reason: tr("companion.header.panel.hostReason"),
    };
  }
  if (input.place === "checking" || !input.mounted) {
    return { tone: "off", label: tr("companion.header.state.checking") };
  }
  return {
    tone: "ready",
    label: tr("companion.header.state.ready"),
    reason: input.open
      ? tr("companion.header.panel.openReason")
      : tr("companion.header.panel.minimizedReason"),
  };
}

/**
 * The desktop Companion on this PC, over the Windows client's bridge: whether
 * the bridge exists, the shared controller's state (its snapshot holds
 * `installed`, `running` and `enabled`), why the last read failed, whether
 * the `enabled` write is in flight and why the last one was refused. Its value
 * holds for every kombify app on this PC.
 *
 * The controller keeps its last snapshot when a later read fails, so a failed
 * read wins over that snapshot: what it says may no longer be true.
 */
export function pcStatus(input: {
  bridge: boolean;
  state: CompanionSettingsState | null;
  readFailure: "unavailable" | "failed" | null;
  busy: boolean;
  /** The refusal of the last `enabled` write, in the settings tab's words. */
  refusal?: string;
}): CompanionStatus {
  const snapshot = input.state?.snapshot ?? null;
  if (!input.bridge) {
    return {
      tone: "off",
      label: tr("companion.header.state.unavailable"),
      reason: tr("companion.header.pc.noBridge"),
    };
  }
  if (input.busy) {
    return { tone: "busy", label: tr("companion.header.state.busy") };
  }
  if (input.refusal) {
    return {
      tone: "error",
      label: tr("companion.header.state.error"),
      reason: input.refusal,
    };
  }
  if (snapshot !== null && input.readFailure === "failed") {
    return {
      tone: "error",
      label: tr("companion.header.state.error"),
      reason: tr("companion.settings.reasons.unreachable"),
    };
  }
  if (input.readFailure === "unavailable") {
    return {
      tone: "off",
      label: tr("companion.header.state.unavailable"),
      reason: tr("companion.header.pc.notCarried"),
    };
  }
  if (snapshot === null) {
    if (input.state?.status === "unreachable") {
      return {
        tone: "error",
        label: tr("companion.header.state.error"),
        reason: tr("companion.settings.reasons.unreachable"),
      };
    }
    return { tone: "off", label: tr("companion.header.state.checking") };
  }
  if (!snapshot.enabled) {
    return snapshot.installed
      ? {
          tone: "off",
          label: tr("companion.header.state.off"),
          reason: tr("companion.header.pc.offReason"),
        }
      : {
          tone: "off",
          label: tr("companion.header.state.notInstalled"),
          reason: tr("companion.header.pc.notInstalledReason"),
        };
  }
  if (!snapshot.installed) {
    return {
      tone: "off",
      label: tr("companion.header.state.notInstalled"),
      reason: tr("companion.header.pc.enabledNotInstalled"),
    };
  }
  if (!snapshot.running) {
    return {
      tone: "off",
      label: tr("companion.header.state.notRunning"),
      reason: tr("companion.header.pc.notRunningReason"),
    };
  }
  return { tone: "ready", label: tr("companion.header.state.ready") };
}
