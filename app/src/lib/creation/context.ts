/**
 * What the creation steps need from their surroundings. A frame provides it, so
 * a step mounts wherever a frame can answer these and imports no app store,
 * route or worker list of its own.
 */
import { getContext, setContext } from "svelte";
import type { Readable } from "svelte/store";
import type { ExistingHomeAssistantContext } from "#lib/adoption/existing-home-assistant.js";
import type { ManagedServerAllowance } from "#lib/api/stacks.js";
import type { Worker } from "#lib/api/workers.js";
import type { FeatureFlag, FeaturesErrorKind } from "#lib/stores/features.js";
import type {
  SelfDisclosureExperience,
  SelfDisclosureSetupAutonomy,
} from "#lib/api/operatorProfile.js";
import type {
  ManagedProviderID,
  RuntimeOfferingID,
  WizardDeploymentLane,
} from "#lib/wizard/types.js";
import type { SignedInOwnerAccount } from "#lib/wizard/session-owner.js";
import type { HomelabAccessFacts, HouseholdPeople } from "./use-case-access";

export interface CreationContext {
  auth: {
    readonly modeDetected: boolean;
    readonly isAuthenticated: boolean;
    readonly lane: WizardDeploymentLane;
    /** "kombify": this surface reaches servers with a Wallet item. */
    readonly walletSource: string;
    readonly withoutAccount: boolean;
    readonly signedInAccount: SignedInOwnerAccount;
  };
  /**
   * The plan a managed server needs, on a surface that sells one (the hosted
   * app). Absent elsewhere: the Server step then names no plan.
   */
  readonly managedPlan?: {
    /** Cloud's plan page; a completed checkout returns to this creation. */
    readonly href: string;
    /**
     * The person came back from that checkout and this creation has not acted
     * on it yet.
     */
    readonly returned: boolean;
    /**
     * Ends the return for this creation: the Server step chose the managed
     * server, or the person chose something else. A step mounted again later
     * then keeps that choice.
     */
    endReturn(): void;
    /** Checks the signed budget for this provider and package without reserving it. */
    allowance(
      providerId: ManagedProviderID,
      offeringId: RuntimeOfferingID,
    ): Promise<ManagedServerAllowance>;
  };
  features: {
    all: Readable<Map<string, FeatureFlag>>;
    ready: Readable<boolean>;
    loading: Readable<boolean>;
    errorKind: Readable<FeaturesErrorKind>;
    load(force?: boolean): Promise<unknown>;
    isEnabled(flag: string): boolean;
  };
  experience: {
    /** The guidance axis, in the five steps the use-case setup reads. */
    readonly level: SelfDisclosureExperience | null;
    /** The person's proposed setup depth for a new homelab. */
    readonly setupAutonomy: SelfDisclosureSetupAutonomy | null;
    load(): Promise<unknown>;
    /** Stores the setup autonomy into the person's own profile (§9.4). */
    saveSetupAutonomy(value: SelfDisclosureSetupAutonomy): Promise<void>;
  };
  appearance: Readable<"light" | "dark">;
  inventory: {
    listWorkers(): Promise<Worker[]>;
  };
  /** The homelab's access default and saved decisions. */
  homelabAccess(): Promise<HomelabAccessFacts>;
  /** The household people as the home server reports them now. */
  householdPeople(): Promise<HouseholdPeople>;
  /** The deployment this frame works on, when there is one. */
  readonly deploymentId: string | undefined;
  /** Where a look at an existing Home Assistant comes back to. */
  readonly existingHomeAssistant: ExistingHomeAssistantContext;
}

const CONTEXT_KEY = Symbol("creation-context");

export function provideCreationContext(context: CreationContext): void {
  setContext(CONTEXT_KEY, context);
}

export function useCreationContext(): CreationContext {
  const context = getContext<CreationContext | undefined>(CONTEXT_KEY);
  if (!context) throw new Error("A creation step needs a creation frame.");
  return context;
}
