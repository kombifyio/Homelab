/**
 * The creation context of the Homelab app itself: the one place that connects
 * the creation steps to the app's stores.
 */
import { fromStore } from "svelte/store";
import { replaceState } from "$app/navigation";
import { page } from "$app/state";
import { creationOrigin } from "#lib/adoption/existing-home-assistant.js";
import { readManagedServerAllowance } from "#lib/api/stacks.js";
import { listWorkers } from "#lib/api/workers.js";
import { renewGatewayTokenForAccountChange } from "#lib/auth/gateway-auth.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import {
  features,
  getDefaultEnabled,
  loadFeatures,
} from "#lib/stores/features.js";
import { operatorExperience } from "#lib/stores/operatorExperience.svelte.js";
import { theme } from "#lib/stores/theme.js";
import { MANAGED_SETUP_CONTINUATION } from "#lib/server-links.js";
import { managedPlanHref } from "#lib/support/plan.js";
import type {
  GoalsConfig,
  ManagedProviderID,
  RuntimeOfferingID,
} from "#lib/wizard/types.js";
import type { CreationContext } from "./context";
import { loadHomelabAccess, loadHouseholdPeople } from "./use-case-access";

const CONTINUE_INTENT_PARAM = "continue_intent";

export function appCreationContext(
  deploymentId: () => string | undefined = () => undefined,
  selectedGoals: () => GoalsConfig | undefined = () => undefined,
): CreationContext {
  const flags = fromStore(features.allFeatures);
  // The return from the plan checkout is acted on once per creation.
  let managedReturnEnded = $state(false);
  return {
    auth: {
      get modeDetected() {
        return authStore.modeDetected;
      },
      get isAuthenticated() {
        return authStore.isAuthenticated;
      },
      get lane() {
        return authStore.deploymentMode === "saas" ? "saas" : "self-hosted";
      },
      get withoutAccount() {
        return authStore.withoutAccount;
      },
      get walletSource() {
        return authStore.walletSource;
      },
      get signedInAccount() {
        return {
          email: authStore.userEmail ?? "",
          displayName: authStore.userName ?? "",
          emailVerified: authStore.currentUser?.email_verified === true,
        };
      },
    },
    get managedPlan() {
      // Plans are sold by kombify Cloud: only the hosted app names one.
      if (authStore.deploymentMode !== "saas") return undefined;
      const isReturned = () =>
        !managedReturnEnded &&
        page.url.searchParams.get(CONTINUE_INTENT_PARAM) ===
          MANAGED_SETUP_CONTINUATION;
      return {
        get href() {
          return managedPlanHref(selectedGoals());
        },
        returned: isReturned(),
        endReturn() {
          managedReturnEnded = true;
          // The creation keeps its target and step in shallow history
          // entries; without the continuation a reload does not act again.
          const url = new URL((page.shallow?.url ?? page.url).href);
          if (!url.searchParams.has(CONTINUE_INTENT_PARAM)) return;
          url.searchParams.delete(CONTINUE_INTENT_PARAM);
          void replaceState(
            `${url.pathname}${url.search}${url.hash}`,
            page.state,
          );
        },
        async allowance(
          providerId: ManagedProviderID,
          offeringId: RuntimeOfferingID,
        ) {
          const answer = await readManagedServerAllowance(
            providerId,
            offeringId,
          );
          // Right after a checkout the token still names the plan before it,
          // for as long as it is valid, and "Try again" would repeat that. Ask
          // once more with a new token before the person hears about it.
          if (answer !== "unknown" && (answer === "included" || !isReturned()))
            return answer;
          return (await renewGatewayTokenForAccountChange())
            ? readManagedServerAllowance(providerId, offeringId)
            : answer;
        },
      };
    },
    features: {
      all: features.allFeatures,
      ready: features.ready,
      loading: features.loading,
      errorKind: features.errorKind,
      load: (force) => loadFeatures(force),
      isEnabled: (flag) =>
        flags.current.get(flag)?.enabled ?? getDefaultEnabled(flag),
    },
    experience: {
      get level() {
        return operatorExperience.experience;
      },
      get setupAutonomy() {
        return operatorExperience.setupAutonomy;
      },
      load: () => operatorExperience.load(),
      saveSetupAutonomy: (setupAutonomy) =>
        operatorExperience.save({ setupAutonomy }),
    },
    appearance: theme.resolved,
    inventory: { listWorkers },
    homelabAccess: loadHomelabAccess,
    householdPeople: loadHouseholdPeople,
    get deploymentId() {
      return deploymentId();
    },
    get existingHomeAssistant() {
      return creationOrigin(deploymentId(), page.shallow?.url ?? page.url);
    },
  };
}
