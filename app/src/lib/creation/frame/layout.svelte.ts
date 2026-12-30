import { untrack } from "svelte";
import { setupConflicts } from "#lib/wizard/setup-decisions.js";
import type { LayoutSelection } from "#lib/api/layout.js";
import {
  acceptedLayoutFromPreview,
  layoutPreviewView,
  layoutSelectionKey,
  type LayoutPreviewState,
} from "#lib/wizard/LayoutPreviewController.js";
import {
  layoutRunTarget,
  type LayoutRecommendationAcceptance,
  type LayoutRunTarget,
} from "#lib/api/layout.js";
import {
  cloudDataPlacements as cloudDataPlacementsOf,
  withCloudDataConsent,
} from "#lib/wizard/cloud-data-consent.js";
import {
  buildLayoutSelection,
  selectedCanonicalUseCasesFromGoals,
} from "#lib/wizard/index.js";
import type { CreationProcess } from "../core/index";
import type { StackConfig } from "#lib/wizard/index.js";
import type { LayoutPreviewController } from "#lib/wizard/LayoutPreviewController.js";
import {
  homeAskWithoutConsent,
  type CloudDataPlacement,
} from "#lib/wizard/cloud-data-consent.js";
import type { CreationFrameOptions } from "./options";

export interface LayoutAccess {
  getLayoutPins(): Record<string, string>;
  setLayoutPins(pins: Record<string, string>): void;
  setCarriedConsent(values: string[]): void;
  getHomePins(): string[];
  setHomePins(values: string[]): void;
  getSentHomePins(): string[];
  setSentHomePins(values: string[]): void;
}

export interface LayoutHost {
  readonly options: CreationFrameOptions;
  cloudDataConsent: Record<string, boolean>;
  readonly layoutSelection: LayoutSelection | null;
}

export interface EffectiveLayoutPinsHost {
  readonly options: CreationFrameOptions;
  readonly config: StackConfig;
}

export function effectiveLayoutPinsValue(
  host: EffectiveLayoutPinsHost,
  layoutPins: Record<string, string>,
): Record<string, string> {
  const preferred = host.options.preferredLayoutServerId?.trim();
  const excluded = new Set(host.options.preferredLayoutExcludedGoals ?? []);
  const goals = selectedCanonicalUseCasesFromGoals(host.config.goals);
  const base: Record<string, string> = preferred
    ? Object.fromEntries(
        goals
          .filter((goal) => !excluded.has(goal))
          .map((goal) => [goal, preferred]),
      )
    : {};
  return { ...base, ...layoutPins };
}

/** Whether each shown placement keeps its data on the Cloud server. */
export function cloudDataKeepValue(
  placements: readonly CloudDataPlacement[],
  consent: Record<string, boolean>,
  carriedConsent: readonly string[],
): Record<string, boolean> {
  return Object.fromEntries(
    placements.map((placement) => [
      placement.key,
      consent[placement.key] ?? carriedConsent.includes(placement.placement),
    ]),
  );
}

/** The recommendation for the current question has arrived or failed. */
export function layoutSettledValue(
  state: LayoutPreviewState,
  selection: LayoutSelection | null,
): boolean {
  if (!selection) return true;
  return (
    (state.phase === "resolved" || state.phase === "failed") &&
    state.key === layoutSelectionKey(selection)
  );
}

/**
 * At confirm, every Cloud placement whose data the person keeps home goes
 * to its Home server instead: the question is asked again with that use
 * case pinned there ("pin"). A confirm that follows such a question never
 * asks again: an app still on the Cloud without consent stops it
 * ("no-home"), as does one without a Home server.
 */
export function askCloudDataHomeValue(
  access: LayoutAccess,
  params: {
    placements: CloudDataPlacement[];
    keep: Record<string, boolean>;
    effectivePins: Record<string, string>;
    again: boolean;
  },
): "none" | "pin" | "no-home" {
  const ask = homeAskWithoutConsent(
    params.placements,
    params.keep,
    params.effectivePins,
  );
  if (ask.kind !== "pin") return ask.kind;
  if (params.again) return "no-home";
  access.setCarriedConsent(
    params.placements
      .filter((placement) => params.keep[placement.key])
      .map((placement) => placement.placement),
  );
  access.setHomePins(Object.keys(ask.pins));
  access.setLayoutPins({ ...access.getLayoutPins(), ...ask.pins });
  return "pin";
}

/**
 * Ends a confirm. Sent: the consent it carried is not read again. Not
 * sent: the Home pins it added go too, so the recommendation is asked as
 * the person left it and nothing is pre-checked.
 */
export function endCloudDataConfirmValue(
  access: LayoutAccess,
  sent: boolean,
): void {
  access.setCarriedConsent([]);
  if (!sent && access.getHomePins().length > 0) {
    const pins = { ...access.getLayoutPins() };
    for (const goal of access.getHomePins()) delete pins[goal];
    access.setLayoutPins(pins);
  }
  if (sent)
    access.setSentHomePins([
      ...access.getSentHomePins(),
      ...access.getHomePins(),
    ]);
  access.setHomePins([]);
}

/** A refused or replaced run asks again without the Home pins its confirm added. */
export function dropSentHomePinsValue(access: LayoutAccess): void {
  if (access.getSentHomePins().length === 0) return;
  const pins = { ...access.getLayoutPins() };
  for (const goal of access.getSentHomePins()) delete pins[goal];
  access.setLayoutPins(pins);
  access.setSentHomePins([]);
}

export function followLayout(
  host: LayoutHost,
  layouts: LayoutPreviewController,
  access: LayoutAccess,
): void {
  let targetSeen = untrack(
    () =>
      `${host.options.layoutStackId ?? ""}\u0000${host.options.preferredLayoutServerId ?? ""}`,
  );
  $effect(() => {
    const target = `${host.options.layoutStackId ?? ""}\u0000${host.options.preferredLayoutServerId ?? ""}`;
    if (target === targetSeen) return;
    targetSeen = target;
    untrack(() => {
      host.cloudDataConsent = {};
      access.setCarriedConsent([]);
      access.setLayoutPins({});
      access.setHomePins([]);
      access.setSentHomePins([]);
    });
  });
  $effect(() => {
    const selection = host.layoutSelection;
    untrack(() => layouts.update(selection));
  });
  $effect(() => {
    const replacement = host.options.layoutReplacement;
    if (!replacement) return;
    untrack(() => {
      // A replaced recommendation is decided again from off.
      host.cloudDataConsent = {};
      endCloudDataConfirmValue(access, false);
      dropSentHomePinsValue(access);
      if (host.layoutSelection)
        layouts.adopt(host.layoutSelection, replacement);
    });
  });
  let refreshSeen = untrack(() => host.options.layoutRefresh);
  $effect(() => {
    const requested = host.options.layoutRefresh;
    if (requested === refreshSeen) return;
    refreshSeen = requested;
    untrack(() => {
      host.cloudDataConsent = {};
      endCloudDataConfirmValue(access, false);
      dropSentHomePinsValue(access);
      layouts.retry(host.layoutSelection);
    });
  });
}

export interface LayoutEnabledHost {
  readonly options: CreationFrameOptions;
  readonly process: CreationProcess;
}

export function layoutEnabledValue(host: LayoutEnabledHost): boolean {
  return (
    Boolean(host.options.layoutStackId) &&
    host.process.inheritsAccess &&
    !host.options.nodeAlternative
  );
}

export interface LayoutSelectionHost {
  readonly options: CreationFrameOptions;
  readonly process: CreationProcess;
  readonly config: StackConfig;
  readonly layoutState: LayoutPreviewState;
}

export function layoutSelectionValue(
  host: LayoutSelectionHost,
  effectivePins: Record<string, string>,
): LayoutSelection | null {
  return layoutEnabledValue(host) &&
    !setupConflicts(host.config).length &&
    host.options.layoutStackId &&
    host.process.layoutFlow
    ? buildLayoutSelection(
        host.config,
        host.options.layoutStackId,
        host.process.layoutFlow,
        effectivePins,
      )
    : null;
}

export function verifiedLayoutValue(
  enabled: boolean,
  state: LayoutPreviewState,
  selection: LayoutSelection | null,
): LayoutRecommendationAcceptance | undefined {
  return enabled ? acceptedLayoutFromPreview(state, selection) : undefined;
}

/** Cloud placements of apps that keep data in the acceptable recommendation. */
export function cloudDataPlacementsValue(
  verified: LayoutRecommendationAcceptance | undefined,
  state: LayoutPreviewState,
): CloudDataPlacement[] {
  return verified ? cloudDataPlacementsOf(layoutPreviewView(state)) : [];
}

export function layoutAcceptanceValue(
  verified: LayoutRecommendationAcceptance | undefined,
  placements: CloudDataPlacement[],
  keep: Record<string, boolean>,
): LayoutRecommendationAcceptance | undefined {
  return withCloudDataConsent(verified, placements, keep);
}

/** The deployment the accepted recommendation adds to; it may be another one of the homelab. */
export function layoutTargetValue(
  acceptance: LayoutRecommendationAcceptance | undefined,
  state: LayoutPreviewState,
): LayoutRunTarget | undefined {
  return acceptance ? layoutRunTarget(layoutPreviewView(state)) : undefined;
}
