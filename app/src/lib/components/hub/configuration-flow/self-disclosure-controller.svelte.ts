import { fromStore } from "svelte/store";
import { getHomelab } from "#lib/api/homelab.js";
import {
  canonicalSelfDisclosure,
  getOperatorSelfDisclosure,
  putOperatorSelfDisclosure,
  selfDisclosureExpectation,
  type OperatorSelfDisclosure,
} from "#lib/api/operatorProfile.js";
import { USE_CASE_ACCESS_FLAG } from "#lib/creation/use-case-access.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import { features } from "#lib/stores/features.js";
import { operatorExperience } from "#lib/stores/operatorExperience.svelte.js";
import type { StackConfig } from "#lib/wizard/index.js";
import {
  mergeSelfDisclosureHandoff,
  selfDisclosureWizardConfig,
} from "#lib/wizard/self-disclosure-handoff.js";
import { storedBlockedWizardConfig } from "#lib/wizard/stored-decisions.js";
import { noUseCases } from "./flow-helpers.js";

export type SelfDisclosureState =
  | "none"
  | "review"
  | "applying"
  | "applied"
  | "failed"
  | "discarded";

export interface SelfDisclosureControllerOptions {
  handedOver: OperatorSelfDisclosure | null;
  onSettled: () => void;
  getInitialConfig: () => StackConfig | undefined;
  getFocusGoal: () => string;
  getChooseServer: () => boolean;
}

// A link only prefills. Anyone can craft one, so handed-over answers are
// shown for review and stored only when the operator chooses "Use these
// answers"; "Discard" drops them. The wizard mounts after that choice, so a
// confirmed profile already shapes its first recommendation. A failed write
// never blocks creation: the wizard then opens without the stored profile.
export class SelfDisclosureController {
  private readonly options: SelfDisclosureControllerOptions;
  private readonly allFeaturesStore = fromStore(features.allFeatures);

  readonly handedOver: OperatorSelfDisclosure | null;

  state = $state<SelfDisclosureState>("none");
  savedConfig = $state<StackConfig>();
  savedDecisionsLoading = $state(true);
  savedDecisionsError = $state(false);
  private savedDecisionsRequested = $state(false);

  constructor(options: SelfDisclosureControllerOptions) {
    this.options = options;
    this.handedOver = options.handedOver;
    this.state = options.handedOver ? "review" : "none";
  }

  // Saved access decisions reopen only while their feature flag is on.
  readonly restoredConfig = $derived.by(() => {
    if (!this.savedConfig?.useCaseAccess) return this.savedConfig;
    if (
      this.allFeaturesStore.current.get(USE_CASE_ACCESS_FLAG)?.enabled === true
    ) {
      return this.savedConfig;
    }
    const { useCaseAccess: _hidden, ...rest } = this.savedConfig;
    return rest;
  });

  readonly wizardPrefill = $derived.by(() => {
    const initialConfig = this.options.getInitialConfig();
    const focusGoal = this.options.getFocusGoal();
    const chooseServer = this.options.getChooseServer();
    const selection =
      initialConfig ??
      (focusGoal
        ? selfDisclosureWizardConfig({ goals: [focusGoal] })
        : undefined);
    if (!this.handedOver || this.state === "discarded") {
      return (
        selection ??
        this.restoredConfig ??
        (chooseServer ? noUseCases() : undefined)
      );
    }
    const prefill = selfDisclosureWizardConfig(this.handedOver);
    // A profile import must not replace an explicit creation selection.
    return selection
      ? { ...prefill, ...selection, household: prefill.household }
      : prefill;
  });

  // Only a signed-in operator has a profile to store into. A signed-out
  // visitor gets the prefilled wizard at once; the sign-in redirect keeps the
  // URL, so the review appears on the way back.
  readonly reviewSelfDisclosure = $derived(
    this.state === "review" &&
      !authStore.loading &&
      authStore.modeDetected &&
      authStore.isAuthenticated,
  );

  readonly holdWizardForSelfDisclosure = $derived(
    this.state === "applying" ||
      (this.state === "review" &&
        (authStore.loading ||
          !authStore.modeDetected ||
          authStore.isAuthenticated)),
  );

  syncSavedDecisions(): void {
    if (
      authStore.loading ||
      !authStore.modeDetected ||
      this.savedDecisionsRequested
    ) {
      return;
    }
    this.savedDecisionsRequested = true;
    if (!authStore.isAuthenticated) {
      this.savedDecisionsLoading = false;
      return;
    }
    if (this.options.getInitialConfig() || this.handedOver) {
      this.savedDecisionsLoading = false;
      return;
    }
    void getHomelab()
      .then((view) => {
        this.savedConfig = storedBlockedWizardConfig(view?.homelab);
        this.savedDecisionsLoading = false;
      })
      .catch(() => {
        this.savedDecisionsError = true;
        this.savedDecisionsLoading = false;
      });
  }

  retrySavedDecisions(): void {
    this.savedDecisionsRequested = false;
    this.savedDecisionsError = false;
    this.savedDecisionsLoading = true;
  }

  private settle(nextState: "applied" | "failed" | "discarded"): void {
    this.state = nextState;
    this.options.onSettled();
  }

  useHandedOver(notes: string): void {
    if (this.state !== "review" || !this.handedOver) return;
    this.state = "applying";
    const answers = this.handedOver;
    // The link fills only questions Homelab has no answer for, against the
    // exact stored value: a local answer or a concurrent edit always wins.
    void getOperatorSelfDisclosure()
      .then((record) =>
        putOperatorSelfDisclosure(
          mergeSelfDisclosureHandoff(
            canonicalSelfDisclosure(record.disclosure),
            answers,
            notes,
          ),
          "link",
          selfDisclosureExpectation(record),
        ),
      )
      .then(
        (saved) => {
          operatorExperience.applySaved(saved.disclosure);
          this.settle("applied");
        },
        () => this.settle("failed"),
      );
  }

  discardHandedOver(): void {
    if (this.state !== "review") return;
    this.settle("discarded");
  }
}

export function createSelfDisclosureController(
  options: SelfDisclosureControllerOptions,
): SelfDisclosureController {
  return new SelfDisclosureController(options);
}
