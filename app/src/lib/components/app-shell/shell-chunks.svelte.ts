import { tick, untrack } from "svelte";
import { localAnswer } from "#lib/ai/local-answer.svelte.js";
import { accountChange } from "#lib/auth/account-change.svelte.js";
import { walletPrompt } from "#lib/kombify-wallet/denials.svelte.js";
import {
  INTRODUCTION_START_EVENT,
  requestIntroductionStart,
} from "#lib/onboarding/introduction.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import {
  companionPanel,
  companionPanelPlace,
} from "#lib/stores/companionPanel.svelte.js";

type PanelKind = "local" | "hosted";
type CompanionMode = Parameters<typeof companionPanelPlace>[0]["mode"];

export interface ShellChunksOptions {
  framed: boolean;
  getAuthInitialized: () => boolean;
  getDeploymentMode: () => CompanionMode;
}

export function createShellChunks(options: ShellChunksOptions) {
  // Lazy chunks (introduction, Companion panels): a fetch that worked is kept,
  // one that failed is forgotten, so the next attempt asks the network again.
  // An attempt is made again when the Companion switch is turned on, when the
  // person asks for the introduction, and when the network comes back; none
  // of them needs a page reload, and nothing else re-triggers a fetch.
  // Plain bookkeeping read by event handlers, not state a template renders.
  const chunkLoads = new Map<string, Promise<unknown>>();
  const failedChunks = new Set<string>();
  let chunkRetry = $state(0);

  // `_retry` is read by the template so a retry re-evaluates the await block.
  function loadChunk<T>(
    name: string,
    load: () => Promise<T>,
    _retry: number,
  ): Promise<T> {
    const known = chunkLoads.get(name) as Promise<T> | undefined;
    if (known) return known;
    failedChunks.delete(name);
    const next = load().catch((error: unknown) => {
      chunkLoads.delete(name);
      failedChunks.add(name);
      throw error;
    });
    chunkLoads.set(name, next);
    return next;
  }

  const loadIntroduction = () =>
    import("#lib/components/onboarding/IntroductionHost.svelte");
  const loadWalletPrompt = () =>
    import("#lib/kombify-wallet/components/WalletPromptHost.svelte");
  const loadLocalCompanion = () =>
    import("#lib/components/LocalCompanionHost.svelte");
  const loadHostedCompanion = () =>
    import("#lib/components/CompanionHost.svelte");

  // The Wallet prompt is closed until an API refusal asks for it, so its code
  // (the Wallet client behind "allow") is fetched the first time one does.
  const walletPromptWanted = $derived(
    authStore.walletSource === "kombify" && walletPrompt.request !== null,
  );
  $effect(() => {
    if (!walletPromptWanted) return;
    let cancelled = false;
    // A chunk that cannot load drops the request: nothing is left half open,
    // and the next refusal asks again (and fetches again). A request that has
    // changed or gone meanwhile is not dismissed by an older failure.
    loadChunk("walletPrompt", loadWalletPrompt, chunkRetry).catch(() => {
      if (!cancelled) walletPrompt.dismiss();
    });
    return () => {
      cancelled = true;
    };
  });

  /** Allows a fresh attempt for failed chunks; false when none had failed. */
  function retryFailedChunks(only?: string): boolean {
    if (only ? !failedChunks.has(only) : failedChunks.size === 0) return false;
    if (only) failedChunks.delete(only);
    else failedChunks.clear();
    untrack(() => chunkRetry++);
    return true;
  }

  $effect(() => {
    if (companionPanel.enabled) retryFailedChunks();
  });

  $effect(() => {
    function onIntroductionRequest(event: Event): void {
      if (!retryFailedChunks("introduction")) return;
      // The host that mounts after the retry missed this request: send it
      // again once it listens.
      const detail = (event as CustomEvent<{ tourOnly?: boolean } | undefined>)
        .detail;
      void loadChunk("introduction", loadIntroduction, chunkRetry)
        .then(() => tick())
        .then(() => setTimeout(() => requestIntroductionStart(detail), 0))
        .catch(() => {});
    }
    const onOnline = () => void retryFailedChunks();
    window.addEventListener(INTRODUCTION_START_EVENT, onIntroductionRequest);
    window.addEventListener("online", onOnline);
    return () => {
      window.removeEventListener(
        INTRODUCTION_START_EVENT,
        onIntroductionRequest,
      );
      window.removeEventListener("online", onOnline);
    };
  });

  // The Companion panel belongs to the signed-in owner: another owner gets a fresh mount.
  const panelOwner = $derived(authStore.cloudUser?.sub ?? null);
  const panelHere = $derived(
    options.getAuthInitialized() &&
      !accountChange.leaving &&
      companionPanelPlace({
        framed: options.framed,
        mode: options.getDeploymentMode(),
      }) === "here",
  );
  // Mounted from the first time the person's switch is on, then kept while it is
  // switched off, so the conversation survives; one switched off from the start loads nothing.
  // That holds per owner and per panel: the local Companion or the kombify one (hosted). A
  // switch between them while off drops the started one and loads the other only when on.
  const panelKind = $derived<PanelKind>(
    localAnswer.active ? "local" : "hosted",
  );
  let panelStarted = $state.raw<{
    owner: string | null;
    kind: PanelKind;
  } | null>(null);
  $effect(() => {
    if (!panelHere) panelStarted = null;
    else if (companionPanel.enabled)
      panelStarted = { owner: panelOwner, kind: panelKind };
    else if (
      panelStarted &&
      (panelStarted.owner !== panelOwner || panelStarted.kind !== panelKind)
    )
      panelStarted = null;
  });
  const panelMounted = $derived(
    panelHere &&
      (companionPanel.enabled ||
        (panelStarted?.owner === panelOwner &&
          panelStarted.kind === panelKind)),
  );

  return {
    loadChunk,
    loadIntroduction,
    loadWalletPrompt,
    loadLocalCompanion,
    loadHostedCompanion,
    get chunkRetry() {
      return chunkRetry;
    },
    get walletPromptWanted() {
      return walletPromptWanted;
    },
    get panelOwner() {
      return panelOwner;
    },
    get panelMounted() {
      return panelMounted;
    },
  };
}

export type ShellChunks = ReturnType<typeof createShellChunks>;
