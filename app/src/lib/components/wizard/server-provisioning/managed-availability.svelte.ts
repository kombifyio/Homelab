import { untrack } from "svelte";
import { fromStore } from "svelte/store";
import type { ManagedServerAllowance } from "#lib/api/stacks.js";
import type { CreationContext } from "#lib/creation/context.js";
import { managedProviders } from "#lib/wizard/managed-providers.js";
import type {
  ManagedProviderID,
  RuntimeOfferingID,
  StackConfig,
} from "#lib/wizard/index.js";
import {
  RETURN_RECHECK_DELAYS_MS,
  formatManagedSummary,
  formatManagedUnavailableReason,
  getMissingBaseFeatures,
  type ManagedProviderOption,
} from "./provisioning-helpers.js";

export interface ManagedAvailabilityOptions {
  readonly creation: CreationContext;
  readonly getConfig: () => StackConfig;
}

export class ManagedAvailabilityState {
  readonly #creation: CreationContext;
  readonly #getConfig: () => StackConfig;
  readonly #allFeatures;
  readonly #featuresReady;
  readonly #featuresLoading;
  readonly #featuresErrorKind;

  #allowanceAnswer = $state<{
    provider: ManagedProviderID;
    offering: RuntimeOfferingID;
    answer: ManagedServerAllowance;
  } | null>(null);
  #allowanceRevision = $state(0);
  #allowanceCheck = 0;
  #returnRecheckAttempt = $state(0);

  constructor(options: ManagedAvailabilityOptions) {
    this.#creation = options.creation;
    this.#getConfig = options.getConfig;
    this.#allFeatures = fromStore(options.creation.features.all);
    this.#featuresReady = fromStore(options.creation.features.ready);
    this.#featuresLoading = fromStore(options.creation.features.loading);
    this.#featuresErrorKind = fromStore(options.creation.features.errorKind);

    // Only the latest check for this provider and package can answer.
    $effect(() => {
      const provider = this.allowanceProvider;
      const offering = this.allowanceOffering;
      void this.#allowanceRevision;
      const plan = untrack(() => this.#creation.managedPlan);
      const check = ++this.#allowanceCheck;
      this.#allowanceAnswer = null;
      if (!provider || !plan) return;
      void plan.allowance(provider, offering).then((answer) => {
        if (check === this.#allowanceCheck) {
          this.#allowanceAnswer = { provider, offering, answer };
        }
      });
    });

    $effect(() => {
      if (
        !this.managedReturnPending ||
        !this.planNeeded ||
        this.featuresLoading ||
        this.allowancePending ||
        this.#returnRecheckAttempt >= RETURN_RECHECK_DELAYS_MS.length
      ) {
        return;
      }
      const delay = RETURN_RECHECK_DELAYS_MS[this.#returnRecheckAttempt]!;
      const timer = setTimeout(() => {
        this.#returnRecheckAttempt += 1;
        this.recheck();
      }, delay);
      return () => clearTimeout(timer);
    });
  }

  get featuresReady(): boolean {
    return this.#featuresReady.current;
  }

  get featuresLoading(): boolean {
    return this.#featuresLoading.current;
  }

  get featuresErrorKind() {
    return this.#featuresErrorKind.current;
  }

  readonly entitlementVerificationFailed = $derived.by(() =>
    Boolean(this.#featuresErrorKind.current),
  );

  readonly monthlyRuntimeAvailable = $derived.by(
    () =>
      this.#featuresReady.current &&
      !this.#featuresLoading.current &&
      !this.entitlementVerificationFailed &&
      this.#allFeatures.current.get("monthly_runtime")?.enabled === true &&
      this.#allFeatures.current.get("monthly_runtime_cloudkit")?.enabled ===
        true,
  );

  readonly visibleManagedProviders: readonly ManagedProviderOption[] =
    $derived.by(() => (this.monthlyRuntimeAvailable ? managedProviders : []));

  // A plan can hold the managed runtime features and still include no
  // server (Starter). Where a plan is sold, the account's signed budget is
  // asked once the features name a provider; only its verified "none" closes
  // the managed server, and only its "included" chooses it after a checkout.
  readonly allowanceProvider = $derived.by(() =>
    this.#creation.managedPlan !== undefined &&
    this.#creation.auth.isAuthenticated
      ? (this.visibleManagedProviders.find(
          (provider) => provider.value === this.#getConfig().providerId,
        )?.value ?? this.visibleManagedProviders[0]?.value)
      : undefined,
  );

  readonly allowanceOffering = $derived.by(
    () => this.#getConfig().runtimeOfferingId,
  );

  // An answer for another package cannot enable this selection.
  readonly managedAllowance = $derived.by<ManagedServerAllowance | "pending">(
    () =>
      this.allowanceProvider &&
      this.#allowanceAnswer?.provider === this.allowanceProvider &&
      this.#allowanceAnswer.offering === this.allowanceOffering
        ? this.#allowanceAnswer.answer
        : "pending",
  );

  readonly allowancePending = $derived.by(
    () =>
      this.allowanceProvider !== undefined &&
      this.managedAllowance === "pending",
  );

  readonly noServerInPlan = $derived.by(
    () =>
      this.allowanceProvider !== undefined && this.managedAllowance === "none",
  );

  readonly verificationFailed = $derived.by(
    () =>
      this.entitlementVerificationFailed ||
      (this.allowanceProvider !== undefined &&
        this.managedAllowance === "unknown"),
  );

  readonly managedRuntimeSelectable = $derived.by(
    () =>
      this.visibleManagedProviders.length > 0 &&
      (this.allowanceProvider === undefined ||
        this.managedAllowance === "included"),
  );

  // An unavailable check for the initial provider must not hide a different
  // eligible provider. Opening the options never grants provisioning access.
  readonly canEditManaged = $derived.by(
    () => this.visibleManagedProviders.length > 0 && !this.noServerInPlan,
  );

  readonly missingBaseFeatures = $derived.by(() =>
    getMissingBaseFeatures(this.#allFeatures.current),
  );

  // A conclusive answer that this account has no plan for a managed server,
  // on a surface that sells one: the step offers the plan beside the free way
  // with a device of one's own, instead of only naming missing features.
  readonly managedPlan = $derived.by(() => this.#creation.managedPlan);

  readonly planNeeded = $derived.by(
    () =>
      this.managedPlan !== undefined &&
      this.#creation.auth.isAuthenticated &&
      this.#featuresReady.current &&
      !this.#featuresLoading.current &&
      !this.entitlementVerificationFailed &&
      (this.missingBaseFeatures.length > 0 || this.noServerInPlan),
  );

  readonly managedSummary = $derived.by(() =>
    formatManagedSummary({
      managedAllowance: this.managedAllowance,
      verificationFailed: this.verificationFailed,
      featuresReady: this.#featuresReady.current,
      featuresLoading: this.#featuresLoading.current,
      allowancePending: this.allowancePending,
      planNeeded: this.planNeeded,
    }),
  );

  readonly managedUnavailableReason = $derived.by(() =>
    formatManagedUnavailableReason({
      managedAllowance: this.managedAllowance,
      featuresReady: this.#featuresReady.current,
      featuresLoading: this.#featuresLoading.current,
      allowancePending: this.allowancePending,
      verificationFailed: this.verificationFailed,
      planNeeded: this.planNeeded,
      featuresErrorKind: this.#featuresErrorKind.current,
      missingBaseFeatures: this.missingBaseFeatures,
    }),
  );

  // Back from the plan checkout the person asked for a managed server: the
  // step opens on it, and chooses it once the plan's server has arrived. The
  // creation holds the return, so a step mounted again acts on it only while
  // neither it nor the person has chosen.
  readonly managedReturnPending = $derived.by(
    () => this.#creation.managedPlan?.returned === true,
  );

  loadInitial(): void {
    void this.#creation.features.load(this.managedReturnPending);
  }

  // The return from the plan checkout ends with the first choice, the
  // person's own or the step's.
  endReturn(): void {
    const plan = this.#creation.managedPlan;
    if (plan?.returned) plan.endReturn();
  }

  // "Try again" while the plan is being activated: features, then the budget.
  recheck = (): void => {
    void this.#creation.features.load(true).then(() => {
      this.#allowanceRevision += 1;
    });
  };
}
