import {
  isValidSubstrateGuest,
  selectedCanonicalUseCasesFromGoals,
  type StackConfig,
} from "#lib/wizard/index.js";
import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
import { smartHomeOriginOpen } from "#lib/components/wizard/creation-goal-card/smart-home-mail-setup.js";
import { setupConflicts } from "#lib/wizard/setup-decisions.js";
import { normalizeRunKitSlug } from "#lib/wizard/wizardRunRequest.js";
import type { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
import type { CreationContext } from "../context";
import type { CreationFacts, CreationProcess } from "../core/index";
import { MODERN_HOMELAB_FOUNDING_FLAG } from "../modern-founding";
import type { CreationFrameOptions } from "./options";

export interface FactsHost {
  readonly process: CreationProcess;
  readonly config: StackConfig;
  readonly pendingSavedSetups?: CreationFacts["pendingSavedSetups"];
  readonly smartHomeRefusal?: CreationFacts["smartHomeRefusal"];
  readonly smartHomeExistingConflict?: boolean;
  readonly catalogState: "loading" | "ready" | "error";
  readonly useCaseCatalog: ReadonlyMap<string, UseCaseCatalogView>;
  readonly serverSelectionReady: boolean;
  readonly options: CreationFrameOptions;
  readonly context: CreationContext;
  readonly owner: OwnerStepState;
}

// Read at the moment a step or a move asks, so each fact tracks only itself.
export function createCreationFacts(host: FactsHost): CreationFacts {
  const frame = host;
  return {
    get requireGoal() {
      return frame.process.requireGoal;
    },
    get hasSelectedGoal() {
      return selectedCanonicalUseCasesFromGoals(frame.config.goals).length > 0;
    },
    get pendingSavedSetups() {
      return frame.pendingSavedSetups?.filter(({ goal }) => frame.config.goals?.[goal]);
    },
    get setupConflicts() {
      return setupConflicts(frame.config);
    },
    get smartHomeOriginOpen() {
      // A Smart Home the homelab already has was decided before.
      return (
        !frame.options.installedGoals?.includes("smart-home") &&
        smartHomeOriginOpen(
          frame.config,
          frame.useCaseCatalog.get("smart-home"),
        )
      );
    },
    get smartHomeRefusal() {
      return frame.smartHomeRefusal;
    },
    get serverHomeAssistantConflict() {
      return Boolean(frame.smartHomeExistingConflict);
    },
    get serverStepInactive() {
      return Boolean(frame.process.inactive.server);
    },
    get catalogState() {
      return frame.catalogState;
    },
    get serverSelectionReady() {
      return frame.serverSelectionReady;
    },
    get serverChoiceRequired() {
      return Boolean(
        frame.options.homelab?.loading ||
          frame.options.homelab?.selectionRequired,
      );
    },
    get existingServer() {
      return Boolean(frame.options.homelab?.selected);
    },
    // Modern Homelab is founded only on two of the person's connected
    // servers, so a new server never satisfies the server step.
    get modernNeedsCloudServer() {
      return (
        frame.context.features.isEnabled(MODERN_HOMELAB_FOUNDING_FLAG) &&
        frame.process.run === "found" &&
        normalizeRunKitSlug(frame.config) === "modern-homelab"
      );
    },
    get modernHomeServerValid() {
      const homeId = frame.options.homelab?.selected ?? "";
      return (
        frame.options.homelab?.servers.find((server) => server.id === homeId)
          ?.environmentClass === "local"
      );
    },
    get modernCloudServerValid() {
      const homeId = frame.options.homelab?.selected ?? "";
      const cloudId = (
        frame.config.serverProvisioning.modernCloudServerId ?? ""
      ).trim();
      const cloud = frame.options.homelab?.servers.find(
        (server) => server.id === cloudId,
      );
      return (
        Boolean(cloudId) &&
        cloudId !== homeId &&
        cloud?.environmentClass === "cloud" &&
        cloud.publicAddressReady === true
      );
    },
    get managedSelectionIssue() {
      return frame.options.managedSelectionIssue?.(frame.config);
    },
    get serverMode() {
      return frame.config.serverProvisioning.mode;
    },
    get hypervisorGuestValid() {
      return isValidSubstrateGuest(frame.config.serverProvisioning.substrate);
    },
    get remoteHost() {
      return frame.config.serverProvisioning.remote.host;
    },
    get usesWallet() {
      return frame.context.auth.walletSource === "kombify";
    },
    get walletItemChosen() {
      return Boolean(frame.config.serverProvisioning.remote.sshWalletItemId);
    },
    get accessMode() {
      return frame.config.network.accessMode;
    },
    get publicAccess() {
      return frame.config.network.publicAccess;
    },
    get inheritsAccess() {
      return frame.process.inheritsAccess;
    },
    get hasUsers() {
      const { onlyMe, familyFriends, public: open } = frame.config.audience;
      return onlyMe || familyFriends || open;
    },
    get ownerValid() {
      return frame.owner.adminIsValid();
    },
    get ownerIssues() {
      return frame.owner.ownerValidationErrors();
    },
  };
}
