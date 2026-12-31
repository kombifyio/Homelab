import { untrack } from "svelte";
import { ApiRequestError } from "#lib/api/client.js";
import type {
  LayoutRecommendationAcceptance,
  LayoutRunTarget,
} from "#lib/api/layout.js";
import { getHomeAddress } from "#lib/api/server-home-address.js";
import type { CreationStepKey } from "#lib/creation/core/index.js";
import { managedCreationPauses } from "#lib/creation/creation-pause.svelte.js";
import type { CreationFrame } from "#lib/creation/frame.svelte.js";
import type { StackConfig } from "#lib/wizard/index.js";
import {
  creationScopeTag,
  scrollElementIntoView,
  type CloudDataNotice,
} from "./frame-helpers.js";

export type CreationCreateCallback = (
  config: StackConfig,
  extras?: {
    layoutRecommendation?: LayoutRecommendationAcceptance;
    layoutTarget?: LayoutRunTarget;
  },
) => void;

export interface CreateSubmissionOptions {
  frame: CreationFrame;
  getIsDeploying: () => boolean;
  getLayoutStackId: () => string | undefined;
  getPreferredLayoutServerId: () => string | undefined;
  getOnCreate: () => CreationCreateCallback | undefined;
  writeStep: (key: CreationStepKey, replace: boolean) => void;
  revealIssues: () => Promise<void>;
  openServerStep: () => void;
  openAccessStep: () => Promise<void>;
  getAddressPromptElement: () => HTMLDivElement | undefined;
}

export function createSubmissionController(options: CreateSubmissionOptions) {
  const { frame } = options;
  const session = frame.session;

  // The questions at Create, shown until they are answered. They belong to the
  // step with Create on it: an answer given on another step creates nothing.
  const atCreate = $derived(frame.current === frame.lastStep);
  let addressAsked = $state(false);
  let ownDomainAsked = $state(false);
  const showsAddressPrompt = $derived(
    atCreate &&
      (ownDomainAsked || (addressAsked && frame.remoteAccessNeedsAddress)),
  );
  // A server that is not connected yet is connected first, right here.
  let connectAsked = $state(false);
  const showsConnect = $derived(
    atCreate && connectAsked && !ownDomainAsked && frame.connectsServerFirst,
  );
  // A homelab without kombify Cloud gets its own kombify.me address before it
  // is created: Create opens the question, the click in the mail answers it.
  let homeAddressAsked = $state(false);
  let homeAddressConfirmedFor = $state("");
  const showsHomeAddress = $derived(
    atCreate &&
      homeAddressAsked &&
      frame.homeAddressServer !== "" &&
      homeAddressConfirmedFor !== frame.homeAddressServer,
  );

  // An open request goes on where it was left, also after the program was
  // closed: the server knows it, the wizard asks it once on its last step.
  let homeAddressLookedFor = "";
  $effect(() => {
    const server = frame.homeAddressServer;
    if (
      !server ||
      frame.current !== frame.lastStep ||
      homeAddressAsked ||
      options.getIsDeploying() ||
      homeAddressLookedFor === server
    )
      return;
    homeAddressLookedFor = server;
    void getHomeAddress(server)
      .then((answer) => {
        if (answer.state === "waiting" && frame.homeAddressServer === server)
          homeAddressAsked = true;
      })
      .catch((error: unknown) => {
        // The server of an old draft is gone: Create connects it again.
        if (error instanceof ApiRequestError && error.status === 404)
          delete frame.config.serverProvisioning.connectedServer;
      });
  });

  function revealAddressPrompt() {
    return scrollElementIntoView(options.getAddressPromptElement, "center");
  }

  /** The field for an own domain: in the access step, or right here without one. */
  function askOwnDomain() {
    connectAsked = false;
    homeAddressAsked = false;
    if (frame.process.inactive.access) {
      ownDomainAsked = true;
      void revealAddressPrompt();
    } else void options.openAccessStep();
  }

  function useOnlyAtHome() {
    frame.useHomeAccessOnly();
    connectAsked = false;
    homeAddressAsked = false;
    void handleCreate();
  }

  let confirmAfterLayout = $state<"pinned" | "home-ask" | null>(null);
  let cloudDataNotice = $state<CloudDataNotice>(null);

  $effect(() => {
    void options.getLayoutStackId();
    void options.getPreferredLayoutServerId();
    confirmAfterLayout = null;
    cloudDataNotice = null;
  });

  $effect(() => {
    if (!confirmAfterLayout || !frame.layoutSettled) return;
    const pending = confirmAfterLayout;
    confirmAfterLayout = null;
    untrack(() => void handleCreate(pending === "home-ask"));
  });

  let confirmingCreate = false;

  // Handle create. `afterHomeAsk` is the confirm that follows the Home
  // re-ask of apps whose data stays home: it never asks again.
  async function handleCreate(afterHomeAsk = false) {
    if (confirmAfterLayout || confirmingCreate) return;
    confirmingCreate = true;
    cloudDataNotice = null;
    let sent = false;
    try {
      sent = await confirmCreate(afterHomeAsk);
    } finally {
      confirmingCreate = false;
      if (!confirmAfterLayout) frame.endCloudDataConfirm(sent);
    }
  }

  async function revealProviderHold() {
    session.open("server");
    options.writeStep("server", false);
    await options.revealIssues();
  }

  /** True when the run was handed on. */
  async function confirmCreate(afterHomeAsk: boolean): Promise<boolean> {
    frame.attempted = true;
    frame.enforceExistingOwnerReuse();
    // A step changed after it was passed opens again with what is missing.
    const incomplete = session.firstIncompleteBefore(frame.current);
    if (incomplete !== undefined) {
      session.open(incomplete);
      options.writeStep(incomplete, false);
      await options.revealIssues();
      return false;
    }
    if (!frame.canDeploy) {
      if (frame.stepIssues.length > 0) {
        await options.revealIssues();
      } else if (
        frame.creationHeldByProvider &&
        !frame.process.inactive.server
      ) {
        await revealProviderHold();
      }
      return false;
    }
    if (frame.connectsServerFirst) {
      connectAsked = true;
      await revealAddressPrompt();
      return false;
    }
    // Access from home and on the go needs an address on any server but a
    // kombify VPS: ask here, before the run is refused for it.
    if (frame.remoteAccessNeedsAddress) {
      addressAsked = true;
      await revealAddressPrompt();
      return false;
    }
    if (
      frame.homeAddressServer &&
      homeAddressConfirmedFor !== frame.homeAddressServer
    ) {
      homeAddressAsked = true;
      await revealAddressPrompt();
      return false;
    }

    const recoveryReady = await frame.owner.syncRecoveryHash();
    if (!recoveryReady || !frame.owner.adminIsValid()) {
      await options.revealIssues();
      return false;
    }

    // A chosen server pin must settle and be accepted before anything is sent:
    // never fall through to an unpinned run when a pinned preview is pending,
    // refused, or infeasible.
    const requiresPinnedLayout = Boolean(
      frame.layoutSelection?.pins &&
        Object.keys(frame.layoutSelection.pins).length > 0,
    );
    if (requiresPinnedLayout && !frame.layoutSettled) {
      confirmAfterLayout = "pinned";
      return false;
    }
    // An app whose data the person keeps home goes to the Home server: ask
    // again with that choice and confirm once the new recommendation is
    // verified. Without one, nothing is sent.
    if ((afterHomeAsk || requiresPinnedLayout) && !frame.layoutAcceptance) {
      cloudDataNotice = frame.layoutFailed ? "unavailable" : "home-unfit";
      return false;
    }
    switch (frame.askCloudDataHome(afterHomeAsk)) {
      case "pin":
        confirmAfterLayout = "home-ask";
        return false;
      case "no-home":
        cloudDataNotice = "home-unfit";
        return false;
    }
    if (frame.context.auth.isAuthenticated) {
      let verifiedScope = false;
      for (let attempt = 0; attempt < 3; attempt++) {
        const currentScope = frame.creationScope;
        if (!currentScope) {
          verifiedScope = true;
          break;
        }
        await managedCreationPauses.refresh(currentScope);
        if (!frame.canDeploy) {
          if (frame.creationHeldByProvider && !frame.process.inactive.server) {
            await revealProviderHold();
          } else if (frame.stepIssues.length > 0) {
            await options.revealIssues();
          }
          return false;
        }
        if (
          creationScopeTag(frame.creationScope) ===
          creationScopeTag(currentScope)
        ) {
          verifiedScope = true;
          break;
        }
      }
      if (!verifiedScope || !frame.canDeploy) return false;
    }
    if (!frame.canDeploy) return false;
    options.getOnCreate()?.(frame.finalizedConfig(), {
      layoutRecommendation: frame.layoutAcceptance,
      layoutTarget: frame.layoutTarget,
    });
    return true;
  }

  function handleServerConnected(target: string, serverId: string) {
    frame.config.serverProvisioning.connectedServer = { target, serverId };
    // The person may have gone back to a step meanwhile.
    if (!connectAsked || !atCreate) return;
    connectAsked = false;
    void handleCreate();
  }

  function handleConnectServerStep() {
    connectAsked = false;
    options.openServerStep();
  }

  function handleHomeAddressConfirmed(email: string) {
    frame.config.network.homeAddressEmail = email;
    homeAddressConfirmedFor = frame.homeAddressServer;
    homeAddressAsked = false;
    void handleCreate();
  }

  function handleRemoteDomain(domain: string) {
    frame.useRemoteAddress(domain);
    addressAsked = false;
    ownDomainAsked = false;
    void handleCreate();
  }

  function handleRemoteHomeOnly() {
    frame.useHomeAccessOnly();
    addressAsked = false;
    ownDomainAsked = false;
    void handleCreate();
  }

  return {
    get showsConnect() {
      return showsConnect;
    },
    get showsHomeAddress() {
      return showsHomeAddress;
    },
    get showsAddressPrompt() {
      return showsAddressPrompt;
    },
    get ownDomainAsked() {
      return ownDomainAsked;
    },
    get cloudDataNotice() {
      return cloudDataNotice;
    },
    handleCreate,
    askOwnDomain,
    useOnlyAtHome,
    handleServerConnected,
    handleConnectServerStep,
    handleHomeAddressConfirmed,
    handleRemoteDomain,
    handleRemoteHomeOnly,
  };
}

export type CreateSubmissionController = ReturnType<
  typeof createSubmissionController
>;
