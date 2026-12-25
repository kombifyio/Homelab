<script lang="ts">
  import "../app.css";
  import { browser } from "$app/env";
  import { page } from "$app/state";
  import { onMount, tick, untrack } from "svelte";
  import { initI18n, tr } from "#lib/i18n.svelte.js";
  import { getInfo } from "#lib/api/health.js";
  import { appDeployLabel, productIdentityLabel } from "#lib/config.js";
  import { sessionRenewal } from "#lib/auth/session-renewal.svelte.js";
  import {
    sessionNavigationChanged,
    watchSessionDrafts,
  } from "#lib/auth/session-navigation.js";
  import SessionRenewalPrompt from "#lib/components/SessionRenewalPrompt.svelte";
  import InAppDialogHost from "#lib/components/InAppDialogHost.svelte";
  import HomeNamesHost from "#lib/components/HomeNamesHost.svelte";
  import { walletPrompt } from "#lib/kombify-wallet/denials.svelte.js";
  import HomelabAnalytics from "#lib/components/HomelabAnalytics.svelte";
  // Direct imports: the `components` barrel re-exports the hub and the creation
  // wizard, which would pull the whole wizard into the app shell.
  import Toast from "#lib/components/Toast.svelte";
  import KeyboardShortcuts from "#lib/components/KeyboardShortcuts.svelte";
  import FooterModern from "#lib/components/FooterModern.svelte";
  import {
    SidebarNav,
    InlineTabNav,
  } from "#lib/components/navigation/index.js";
  import { afterNavigate } from "$app/navigation";
  import { TRANSIENT_PANEL_DISMISS_EVENT } from "@kombiverselabs/ui/shell";
  import { navPreview } from "#lib/stores/navPreview.svelte.js";
  import { onboardingStore } from "#lib/onboarding/store.svelte.js";
  import {
    INTRODUCTION_START_EVENT,
    requestIntroductionStart,
  } from "#lib/onboarding/introduction.js";
  import { localAnswer } from "#lib/ai/local-answer.svelte.js";
  import CompanionHeaderControl from "#lib/components/companion/CompanionHeaderControl.svelte";
  import { hasCompanionBridge } from "#lib/client/companion-bridge.js";
  import {
    companionPanel,
    companionPanelPlace,
  } from "#lib/stores/companionPanel.svelte.js";
  import { features, loadFeatures } from "#lib/stores/features.js";
  import { refreshAiSetup, startAiSetup } from "#lib/ai/ai-setup-state.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { accountChange } from "#lib/auth/account-change.svelte.js";
  import { theme } from "#lib/stores/theme.js";
  import {
    deploymentMode,
    isSaaSEmbedded,
    isHostNavigationOwned,
    showSidebar,
    showInlineTabs,
  } from "#lib/stores/deploymentMode.js";
  import { withHostNavigation } from "#lib/embedded-navigation.js";
  import { STEP_UP_COMPLETE_PATH } from "#lib/auth/step-up.js";
  import { SESSION_RENEWAL_ROUTE } from "#lib/auth/session-renewal.svelte.js";
  import { CONTENT_PANE_ID } from "#lib/navigation.js";
  import {
    loadRailPreference,
    saveRailPreference,
  } from "#lib/rail-preference.js";
  import { initBridge, destroyBridge } from "#lib/stores/postMessageBridge.js";
  import {
    initViewContext,
    setViewContextRoute,
  } from "#lib/stores/viewContext.svelte.js";
  import {
    clearStackIdentity,
    hydrateStackIdentityFromBackend,
    initStackIdentity,
  } from "#lib/stores/stackIdentity.js";
  import { Download, Menu, Plus, RefreshCw, X } from "@lucide/svelte";
  import {
    checkClientUpdate,
    inClientShell,
    restartToUpdate,
    watchClientUpdate,
  } from "#lib/client/shell-bridge.js";
  import { toast } from "#lib/stores/toast.js";
  import HomelabBrandLogo from "#lib/components/HomelabBrandLogo.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import {
    pageBanner,
    setPageBannerHosted,
  } from "#lib/stores/pageBanner.svelte.js";

  let { children } = $props();
  // Only the sidebar shell has the phone top bar that shows a page banner.
  $effect(() => {
    setPageBannerHosted($showSidebar);
  });
  const banner = $derived(pageBanner.current);
  // Read with optional chaining: a page that ends clears its banner while
  // the button's own effects may still run once.
  const bannerAction = $derived(banner?.action ?? null);
  const ActionIcon = $derived(bannerAction?.icon ?? Plus);
  // The Windows client's update: "Restart to update" while one waits, a short note after it applied.
  let updateReady = $state(false);
  let updateVersion = $state("");
  let checkingUpdate = $state(false);
  let restartingClient = $state(false);
  // The check and restart controls exist only inside the Windows client's shell.
  const inShell = inClientShell();

  async function checkForUpdate() {
    if (checkingUpdate || restartingClient) return;
    checkingUpdate = true;
    const answer = await checkClientUpdate();
    checkingUpdate = false;
    if (answer.result === "ready") {
      updateReady = true;
      updateVersion = answer.version;
    } else if (answer.result === "none") {
      toast.success(tr("clientUpdate.upToDate"));
    } else if (answer.result === "error") {
      toast.error(tr("clientUpdate.checkFailed"));
    }
  }
  let productIdentity = $state("");
  // Start with sidebar closed by default to avoid mobile overlay blocking clicks
  let sidebarOpen = $state(false);
  // The rail's width and fold are a device preference (see rail-preference.ts).
  const storedRail = browser
    ? loadRailPreference()
    : { collapsed: false, width: 256 };
  let sidebarCollapsed = $state(storedRail.collapsed);
  let sidebarWidth = $state(storedRail.width);
  const MOBILE_BREAKPOINT = 768;
  const COMPACT_RAIL_BREAKPOINT = 1024;
  let viewportWidth = $state(
    browser ? window.innerWidth : COMPACT_RAIL_BREAKPOINT,
  );
  const isMobileViewport = $derived(viewportWidth < MOBILE_BREAKPOINT);
  const isCompactViewport = $derived(
    viewportWidth >= MOBILE_BREAKPOINT &&
      viewportWidth < COMPACT_RAIL_BREAKPOINT,
  );
  const framed = browser && window.parent !== window;
  // A page that needs a signed-in person has settled the sign-in before this
  // layout exists. It then starts in its final shell: a page built in the
  // signed-out branch first would be thrown away and load everything twice.
  // A framed page may still wait for the session of its host.
  const signInSettled =
    browser && authStore.ready && (!framed || authStore.isAuthenticated);
  if (signInSettled) {
    initStackIdentity();
    // Nothing is awaited inside when the mode is given: the shell is chosen
    // before the first render.
    void deploymentMode.init(authStore.deploymentMode).catch(() => {});
  }
  let authInitialized = $state(signInSettled);
  let authSyncVersion = 0;

  // Lazy chunks (introduction, Companion panels): a fetch that worked is kept,
  // one that failed is forgotten, so the next attempt asks the network again.
  // An attempt is made again when the Companion switch is turned on, when the
  // person asks for the introduction, and when the network comes back; none
  // of them needs a page reload, and nothing else re-triggers a fetch.
  // Plain bookkeeping read by event handlers, not state a template renders.
  // eslint-disable-next-line svelte/prefer-svelte-reactivity
  const chunkLoads = new Map<string, Promise<unknown>>();
  // eslint-disable-next-line svelte/prefer-svelte-reactivity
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
    authInitialized &&
      !accountChange.leaving &&
      companionPanelPlace({ framed, mode: $deploymentMode.mode }) === "here",
  );
  // Mounted from the first time the person's switch is on, then kept while it is
  // switched off, so the conversation survives; one switched off from the start loads nothing.
  // That holds per owner and per panel: the local Companion or the kombify one (hosted). A
  // switch between them while off drops the started one and loads the other only when on.
  type PanelKind = "local" | "hosted";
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

  // The account's AI use needs the signed-in session: read it again at every sign-in and sign-out.
  $effect(() => {
    if (!authInitialized) return;
    void authStore.isAuthenticated;
    void refreshAiSetup(true);
  });

  $effect(() => {
    if (!authInitialized) {
      return;
    }

    const authenticated = authStore.isAuthenticated;
    const sessionKind = authStore.v2SessionActive ? "v2" : "local";
    const userEmail = authStore.userEmail;
    const currentVersion = ++authSyncVersion;

    if (!authenticated) {
      features.reset();
      clearStackIdentity();
      navPreview.clear();
      onboardingStore.clear();
      return;
    }
    // Flyout contents: loaded once per identity, never on hover.
    navPreview.load(userEmail || "anonymous");
    void onboardingStore.load(userEmail || "anonymous");

    void (async () => {
      try {
        await refreshEmbeddedSessionIfNeeded();
        await Promise.all([
          loadFeatures(true),
          hydrateStackIdentityFromBackend(),
        ]);
      } finally {
        const staleSync = currentVersion !== authSyncVersion;
        const sessionChanged =
          !authStore.isAuthenticated ||
          authStore.userEmail !== userEmail ||
          (authStore.v2SessionActive ? "v2" : "local") !== sessionKind;

        if (!staleSync && sessionChanged) {
          features.reset();
          clearStackIdentity();
        }
      }
    })();
  });

  // Any transient panel (nav flyout, user menu) closes on navigation; the
  // package listens for this event and the product decides when to fire it.
  afterNavigate(() => {
    if (sessionNavigationChanged()) void sessionRenewal.onNavigation();
    window.dispatchEvent(new CustomEvent(TRANSIENT_PANEL_DISMISS_EVENT));

    // Cloud-owned embeds may navigate through content links or a parent
    // postMessage without repeating the ownership flag. Keep it in the URL so
    // a subsequent reload cannot unexpectedly restore the tool's own chrome.
    if ($isHostNavigationOwned) {
      const currentPath = `${window.location.pathname}${window.location.search}${window.location.hash}`;
      const preservedPath = withHostNavigation(currentPath);
      if (preservedPath !== currentPath) {
        window.history.replaceState(window.history.state, "", preservedPath);
      }
    }
  });

  // Name the page for the host (inside kombify Cloud its Companion cannot see
  // this frame). Pages add the object they show on top of this.
  $effect(() => {
    setViewContextRoute(page.url.pathname);
  });

  // Initialize i18n and deployment mode on mount
  onMount(() => {
    const stopSessionDrafts = watchSessionDrafts();
    document.getElementById("homelab-initial-loading")?.remove();
    // Initialize bridge early when in iframe to receive theme messages ASAP
    if (window.parent !== window) {
      initBridge();
    }
    const stopViewContext = initViewContext();
    const stopClientUpdate = watchClientUpdate((update) => {
      updateReady = update.state === "ready";
      if (update.state === "ready") updateVersion = update.version;
      if (update.state === "updated")
        toast.success(
          tr("clientUpdate.updated", { version: update.version }),
        );
    });
    // Which AI the person has set rides on every panel turn and error report (support context).
    const stopAiSetup = startAiSetup();

    if (!signInSettled) initStackIdentity();
    theme.init();
    initI18n();
    loadApiInfo();
    if (!signInSettled) void (async () => {
      try {
        // The step-up completion page only reports to the frame that opened
        // its window and closes, and the session renewal route only hands
        // its window to Universal Login. Neither may start a sign-in of its
        // own: a standalone SaaS load would, and could navigate the window
        // away before it finishes.
        if (
          page.url.pathname !== STEP_UP_COMPLETE_PATH &&
          page.url.pathname !== SESSION_RENEWAL_ROUTE
        ) {
          await authStore.init({ embedded: window.parent !== window });
          await deploymentMode.init(authStore.deploymentMode);
          await refreshEmbeddedSessionIfNeeded();
        }
      } finally {
        authInitialized = true;
      }
    })();

    const syncViewport = () => {
      viewportWidth = window.innerWidth;
      if (viewportWidth >= MOBILE_BREAKPOINT) sidebarOpen = false;
    };
    syncViewport();

    window.addEventListener("resize", syncViewport);
    return () => {
      stopSessionDrafts();
      stopViewContext();
      stopClientUpdate();
      stopAiSetup();
      destroyBridge();
      window.removeEventListener("resize", syncViewport);
      authInitialized = false;
    };
  });

  async function loadApiInfo() {
    try {
      const info = await getInfo();
      productIdentity = productIdentityLabel(info.version, info.revision);
    } catch (err) {
      console.error("Failed to fetch API info", err);
      productIdentity = appDeployLabel;
    }
  }

  async function refreshEmbeddedSessionIfNeeded() {
    if (typeof window === "undefined") return;
    if (window.parent === window) return;
    if (authStore.deploymentMode !== "saas") return;

    const { refreshEmbeddedCloudSession } =
      await import("#lib/auth/embedded-session.js");
    await refreshEmbeddedCloudSession();
  }

  // Use derived stores for reactive values in Svelte 5
  // A session check that got no definite answer is not a signed-out person:
  // the shell stays and the page shows its own error state. The check is
  // repeated once when the page is looked at again (it becomes visible or the
  // window regains focus) or on the next reload (AUTHENTICATION.md §6).
  const isLoggedIn = $derived(
    authStore.isAuthenticated || authStore.v2SessionUnconfirmed,
  );
  // SvelteKit 3: `$app/state` replaces the `$app/stores` page store, so the
  // former `derived(page, …)` store becomes a plain `$derived` rune.
  const isAuthPage = $derived(page.url.pathname === "/login");
  const footerInFlow = $derived(
    page.url.pathname === "/settings" ||
      page.url.pathname.startsWith("/settings/") ||
      page.url.pathname === "/credits",
  );
  const isDashboard = $derived(
    page.url.pathname === "/dashboard" || page.url.pathname === "/dashboard/",
  );

  let menuButton = $state<HTMLButtonElement | null>(null);

  function toggleSidebar() {
    sidebarOpen = !sidebarOpen;
  }

  function closeSidebar(restoreFocus = false) {
    if (!sidebarOpen) return;
    sidebarOpen = false;
    if (restoreFocus) menuButton?.focus();
  }

  // Opening the drawer moves focus to its first link, so keyboard and screen
  // reader users land in the menu they just asked for.
  $effect(() => {
    if (!sidebarOpen) return;
    const frame = requestAnimationFrame(() => {
      document
        .querySelector<HTMLElement>("#app-navigation a[href]")
        ?.focus({ preventScroll: true });
    });
    return () => cancelAnimationFrame(frame);
  });

  /** Escape closes the mobile drawer and hands focus back to its button. */
  function handleWindowKeydown(event: KeyboardEvent) {
    // A modal dialog owns Escape while it is open; the drawer waits for it.
    if (
      event.key === "Escape" &&
      sidebarOpen &&
      !event.defaultPrevented &&
      !document.querySelector("dialog[open]")
    ) {
      closeSidebar(true);
    }
  }

  /** Skip link: move focus into the content so the next Tab starts there. */
  function skipToContent(event: MouseEvent) {
    const target = document.getElementById(CONTENT_PANE_ID);
    if (!target) return;
    event.preventDefault();
    target.focus({ preventScroll: true });
    target.scrollIntoView({ block: "start" });
  }

  /*
   * The package reports every change: a drag sets the
   * width, an overshoot folds, a drag out of a folded rail unfolds. Folding
   * never overwrites the remembered width.
   */
  function handleRailCollapsedChange(next: boolean) {
    sidebarCollapsed = next;
    persistRail();
  }

  function handleRailResize(next: number) {
    sidebarWidth = next;
    persistRail();
  }

  function persistRail() {
    saveRailPreference({ collapsed: sidebarCollapsed, width: sidebarWidth });
  }
</script>

<svelte:head>
  <title>Homelab Runtime</title>
  <meta name="description" content="Hybrid Infrastructure Control Plane" />
</svelte:head>

<svelte:window onkeydown={handleWindowKeydown} />

<!-- The first-run setup and tour (and the AI SDK behind its notice) are their
     own chunk, fetched when the signed-in shell mounts, not part of the app
     shell every page loads. -->
{#snippet introduction()}
  {#await loadChunk("introduction", loadIntroduction, chunkRetry) then { default: IntroductionHost }}
    <IntroductionHost />
  {:catch}
    <!-- Chunk unavailable (stale build handled by the client hooks): no introduction until a retry. -->
  {/await}
{/snippet}

{#if accountChange.leaving}
  <!-- The browser is signed in as somebody else: the page starts over. -->
{:else if authInitialized && isLoggedIn && !isAuthPage}
  <!-- Authenticated Layout -->

  <!-- Skip link: first stop of the tab order, visible only while focused. -->
  <a
    href={"#" + CONTENT_PANE_ID}
    class="skip-link"
    data-testid="skip-to-content"
    onclick={skipToContent}
  >
    {tr("shell.skipToContent")}
  </a>

  {#if $showSidebar}
    <!-- Self-Hosted Mode: Full Sidebar Layout -->
    <div
      data-kx="app"
      class="flex h-screen flex-col overflow-hidden min-[48rem]:flex-row {inShell
        ? 'client-actions-frame client-actions-beside'
        : ''}"
    >
      <!-- Mobile top bar: the menu button and the product mark live in a bar
           of their own, so the page content starts below it instead of
           running underneath a floating button. -->
      <header
        class="relative z-[45] flex h-14 shrink-0 items-center gap-3 border-b border-border bg-card px-4 min-[48rem]:hidden"
        data-testid="mobile-top-bar"
      >
        <button
          bind:this={menuButton}
          type="button"
          data-kx="control"
          onclick={toggleSidebar}
          class="rounded-lg border border-border bg-card p-2.5 text-foreground transition-colors hover:bg-accent"
          aria-label={tr("ui.layout.toggleMenu")}
          aria-expanded={sidebarOpen}
          aria-controls="app-navigation"
        >
          {#if sidebarOpen}
            <X class="w-6 h-6" />
          {:else}
            <Menu class="w-6 h-6" />
          {/if}
        </button>
        <a
          href="/dashboard"
          class="-m-1.5 flex shrink-0 items-center p-1.5"
          aria-label={tr("shell.homeLink")}
        >
          <HomelabBrandLogo
            collapsed
            class="h-8 w-8 shrink-0 object-contain"
          />
        </a>
        <!-- A page may put its title and its one action up here instead of a
             title block of its own (pageBanner). A long title truncates; the
             full text stays in the heading for assistive technology. -->
        {#if banner?.title}
          <h1
            class="min-w-0 flex-1 truncate text-base font-semibold text-foreground"
            title={banner.title}
            data-testid="mobile-top-bar-title"
          >
            {banner.title}
          </h1>
        {/if}
        {#if bannerAction}
          <span class="ml-auto shrink-0">
            <Button
              variant="primary"
              class="size-11! min-h-11! justify-center p-0!"
              ariaLabel={bannerAction?.label}
              disabled={bannerAction?.disabled}
              testId={bannerAction?.testId}
              anchor={bannerAction?.anchor}
              onclick={() => bannerAction?.onSelect()}
            >
              <ActionIcon class="size-5" />
            </Button>
          </span>
        {/if}
        <!-- The Companion control, only in the desktop client; on a wider
             window it sits in the rail head. -->
        {#if isMobileViewport && hasCompanionBridge()}
          <CompanionHeaderControl
            class={banner?.title || bannerAction ? "" : "ms-auto"}
          />
        {/if}
      </header>

      <!-- Sidebar overlay for mobile -->
      {#if sidebarOpen}
        <button
          type="button"
          class="client-actions-scrim min-[48rem]:hidden fixed inset-x-0 top-14 bottom-0 z-30 bg-black/65 backdrop-blur-[1px]"
          onclick={() => closeSidebar(true)}
          aria-label={tr("ui.layout.closeMenu")}
        ></button>
      {/if}

      <!-- Sidebar positioning wrapper: geometry only. The package SidebarNav
           owns the shared navigation material. From 48rem through narrow
           desktop it remains visible in its compact 76px form; only true
           mobile uses the drawer. -->
      <div
        id="app-navigation"
        inert={isMobileViewport && !sidebarOpen}
        data-onboarding-anchor="homelab-nav"
        class="fixed top-14 bottom-0 start-0 z-40 max-w-[86vw] overflow-visible shadow-2xl transition-transform duration-300 motion-reduce:transition-none min-[48rem]:relative min-[48rem]:top-auto min-[48rem]:bottom-auto min-[48rem]:h-full min-[48rem]:max-w-none min-[48rem]:shadow-none {sidebarOpen
          ? 'translate-x-0'
          : '-translate-x-full rtl:translate-x-full min-[48rem]:translate-x-0 rtl:min-[48rem]:translate-x-0'}"
      >
        <SidebarNav
          collapsed={!isMobileViewport && (sidebarCollapsed || isCompactViewport)}
          onCollapsedChange={isMobileViewport || isCompactViewport
            ? undefined
            : handleRailCollapsedChange}
          width={isMobileViewport ? 310 : isCompactViewport ? 76 : sidebarWidth}
          onResize={isMobileViewport || isCompactViewport ? undefined : handleRailResize}
          onNavigate={() => {
            if (isMobileViewport) sidebarOpen = false;
          }}
          phone={isMobileViewport}
        />
      </div>

      <!-- Main content -->
      <div class="client-actions-pane relative flex flex-1 min-h-0 min-w-0 flex-col">
        <main
          id={CONTENT_PANE_ID}
          tabindex="-1"
          inert={isMobileViewport && sidebarOpen}
          class="flex-1 min-h-0 min-w-0 overflow-auto overflow-x-hidden flex flex-col outline-none {isDashboard ? 'lg:overflow-hidden' : ''}"
        >
          <SessionRenewalPrompt />
          {@render introduction()}
          <div class="launcher-clear-end flex-1 min-w-0 {isDashboard ? 'lg:min-h-0 lg:overflow-y-auto' : ''}">
            {@render children()}
          </div>
          {#if !$isSaaSEmbedded && footerInFlow}
            <FooterModern
              class="launcher-clear-side shrink-0"
              apiVersion={productIdentity}
              showLegal={authStore.deploymentMode === "saas"}
            />
          {/if}
        </main>
        {#if !$isSaaSEmbedded && !footerInFlow}
          <FooterModern
            class="launcher-clear-side shrink-0"
            apiVersion={productIdentity}
            showLegal={authStore.deploymentMode === "saas"}
            revealOnEdge={true}
          />
        {/if}
      </div>
    </div>
  {:else if $isHostNavigationOwned}
    <!-- Cloud-owned embedded mode: the parent owns site navigation, account,
         notifications, Companion and the full-app action. The frame is the
         viewport, so this shell keeps the same definite-height chain as the
         other shells: viewport-bound pages (the Node dashboard's `h-full` +
         `contain: size`) resolve against it, and everything else scrolls
         inside `main` instead of collapsing to its padding. -->
    <div
      data-kx="app"
      data-navigation-owner="host"
      class="flex h-screen flex-col overflow-hidden {inShell
        ? 'client-actions-frame'
        : ''}"
    >
      <main
        id={CONTENT_PANE_ID}
        tabindex="-1"
        class="flex min-h-0 min-w-0 flex-1 flex-col overflow-auto overflow-x-hidden outline-none {isDashboard ? 'lg:overflow-hidden' : ''}"
      >
        <SessionRenewalPrompt />
        <div class="min-w-0 flex-1 {isDashboard ? 'lg:min-h-0 lg:overflow-y-auto' : ''}">
          {@render children()}
        </div>
      </main>
    </div>
  {:else if $showInlineTabs}
    <!-- SaaS Embedded Mode: Inline Tab Navigation. The tabs keep the tool's
         sections and the Full App action; `main` is the one scroll container,
         with the same definite-height chain as the other shells. -->
    <div
      data-kx="app"
      class="flex h-screen flex-col overflow-hidden {inShell
        ? 'client-actions-frame'
        : ''}"
    >
      <!-- Inline Tab Navigation Header -->
      <div class="shrink-0" data-onboarding-anchor="homelab-nav">
        <InlineTabNav apiVersion={productIdentity} />
      </div>

      <!-- Main content -->
      <main
        id={CONTENT_PANE_ID}
        tabindex="-1"
        class="flex min-h-0 min-w-0 flex-1 flex-col overflow-auto overflow-x-hidden outline-none {isDashboard ? 'lg:overflow-hidden' : ''}"
      >
        <SessionRenewalPrompt />
        {@render introduction()}
        <div class="flex-1 min-w-0 {isDashboard ? 'lg:min-h-0 lg:overflow-y-auto' : ''}">
          {@render children()}
        </div>
      </main>
    </div>
  {:else}
    <!-- Fallback: Simple layout without navigation -->
    <div data-kx="app" class="min-h-screen {inShell ? 'client-actions-frame' : ''}">
      <SessionRenewalPrompt />
      {@render children()}
    </div>
  {/if}
{:else}
  <!-- Unauthenticated Layout (Login/Register pages) -->
  <div data-kx="app" class="min-h-screen {inShell ? 'client-actions-frame' : ''}">
    {@render children()}
  </div>
{/if}

{#if inShell}
  <!-- Small actions at the window's top edge, never a notice above the page. The check stays first and
       in place in every state (idle, an update waiting, after a check); only a restart disables it.
       Every shell reserves the strip they sit in (`client-actions-frame`), so no header or page
       control ever lies under them, at any width or direction. -->
  <div class="fixed end-3 top-1 z-50 flex items-center gap-2">
    <Button
      variant="ghost"
      size="sm"
      testId="client-update-check"
      ariaLabel={tr("clientUpdate.check")}
      disabled={restartingClient}
      onclick={checkForUpdate}
    >
      <RefreshCw
        class={`size-4 ${checkingUpdate ? "animate-spin" : ""}`}
        aria-hidden="true"
      />
    </Button>
    {#if updateReady}
      <Button
        variant="primary"
        size="sm"
        class="gap-1.5"
        testId="client-update-restart"
        disabled={restartingClient}
        onclick={() => {
          restartingClient = restartToUpdate();
        }}
      >
        <Download class="size-4" aria-hidden="true" />
        {tr("clientUpdate.restart", { version: updateVersion })}
      </Button>
    {/if}
  </div>
{/if}

<InAppDialogHost />
{#if authStore.isAuthenticated}<HomeNamesHost />{/if}
{#if walletPromptWanted}
  {#await loadChunk("walletPrompt", loadWalletPrompt, chunkRetry) then { default: WalletPromptHost }}
    <WalletPromptHost />
  {:catch}
    <!-- Chunk unavailable: the request is dropped above, the next refusal asks again. -->
  {/await}
{/if}

<!--
  Standalone owns Companion. Inside Cloud the portal already mounts one;
  a second in-iframe launcher is the duplicate the Workbench embed already
  retired (owner report 2026-08-26). `ready.chrome.companion: host`.
  The person's own switch for this panel (the Companion control in the rail
  head) decides whether it shows; the PC Companion's switch does not affect it,
  so both may run together. It mounts the first time the switch is on; switched
  off afterwards it stays mounted but minimised, hidden and inert, and takes no
  question from a screen, so switching it on again finds the conversation and
  the draft as they were. A sign-out unmounts it; another owner gets a fresh
  mount. When the person chose a local answer
  (local-ai-runtimes.v1 rule 9, flag `local_ai_providers`), the local Companion answers instead.
-->
{#if panelMounted}
  {#key panelOwner}
    <!-- The panels carry the Companion embed and AI SDK: their own chunks,
         fetched the first time a panel mounts, not part of the app shell. -->
    {#if localAnswer.active}
      {#await loadChunk("localCompanion", () => import("#lib/components/LocalCompanionHost.svelte"), chunkRetry) then { default: LocalCompanionHost }}
        <LocalCompanionHost enabled={companionPanel.enabled && !(isMobileViewport && sidebarOpen)} />
      {:catch}
        <!-- Chunk unavailable (stale build handled by the client hooks): no panel until a retry. -->
      {/await}
    {:else}
      {#await loadChunk("companion", () => import("#lib/components/CompanionHost.svelte"), chunkRetry) then { default: CompanionHost }}
        <CompanionHost enabled={companionPanel.enabled && !(isMobileViewport && sidebarOpen)} />
      {:catch}
        <!-- Chunk unavailable (stale build handled by the client hooks): no panel until a retry. -->
      {/await}
    {/if}
  {/key}
{/if}

<!-- Product analytics: no replay, no persistent anonymous identity -->
<HomelabAnalytics />

<!-- Global Toast Notifications -->
<Toast />

<!-- Global Keyboard Shortcuts Handler -->
<KeyboardShortcuts />

<style>
  /* The floating Companion launcher never covers content or footer links: its
   * reserve (CompanionHost) stays free at the end of the content and on the
   * launcher's side of the footer. Without a floating launcher it is 0. */
  @media (width < 48rem) {
    #app-navigation :global(aside) {
      max-inline-size: 100%;
    }
    #app-navigation[inert] {
      visibility: hidden;
    }
    main {
      scroll-padding-block-end: var(--homelab-launcher-reserve, 0px);
    }
  }

  .launcher-clear-end {
    padding-block-end: var(--homelab-launcher-reserve, 0px);
  }

  /* Keep the whole approval control above the floating launcher on short screens. */
  @media (max-width: 25rem) and (max-height: 40rem) {
    main:has(:global(.service-settings .ha-connector)) {
      margin-block-end: var(--homelab-launcher-reserve, 0px);
      scroll-padding-block-end: 0;
    }

    main:has(:global(.service-settings .ha-connector)) .launcher-clear-end {
      padding-block-end: 0;
    }
  }

  /* The Windows client's actions lie at the window's top edge. Every shell frame reserves the
     strip they occupy (top 0.25rem + a small button's 2rem row, plus a gap), so the buttons sit
     over reserved frame space — never over a rail head, top bar or page control, LTR or RTL,
     phone or desktop. The phone drawer's fixed offset moves down with its header. */
  .client-actions-frame {
    padding-block-start: 2.75rem;
  }
  /* Beside a sidebar only the content pane gives way; the sidebar keeps its full height. */
  @media (min-width: 48rem) {
    .client-actions-beside {
      padding-block-start: 0;
    }
    .client-actions-beside .client-actions-pane {
      padding-block-start: 2.75rem;
    }
  }
  @media (max-width: 47.99rem) {
    .client-actions-frame :global(#app-navigation),
    .client-actions-frame :global(.client-actions-scrim) {
      top: calc(3.5rem + 2.75rem);
    }
  }

  /* A row of controls at the end of a page ends beside the launcher, not under it: before the
     page is scrolled to its end, the row passes the launcher's height. The page's own side space
     (at least 1rem) counts. */
  :global(.launcher-clear-controls) {
    padding-right: calc(
      max(0px, var(--homelab-launcher-reserve, 0px) - 1rem) *
        (1 - var(--homelab-launcher-left, 0))
    );
    padding-left: calc(
      max(0px, var(--homelab-launcher-reserve, 0px) - 1rem) *
        var(--homelab-launcher-left, 0)
    );
  }

  :global(footer.launcher-clear-side) {
    padding-right: calc(
      var(--homelab-launcher-reserve, 0px) * (1 - var(--homelab-launcher-left, 0))
    );
    padding-left: calc(
      var(--homelab-launcher-reserve, 0px) * var(--homelab-launcher-left, 0)
    );
  }

  /* Skip link: off-screen until it has focus, then the first thing on screen. */
  .skip-link {
    position: fixed;
    inset-block-start: -4rem;
    inset-inline-start: 0.75rem;
    z-index: 200;
    border-radius: 0.5rem;
    border: 1px solid var(--border);
    background: var(--card);
    padding: 0.5rem 0.875rem;
    color: var(--foreground);
    font-size: 0.875rem;
    font-weight: 500;
    box-shadow: 0 8px 24px rgb(0 0 0 / 0.35);
  }
  .skip-link:focus {
    inset-block-start: 0.75rem;
    outline: 2px solid var(--ring, var(--primary));
    outline-offset: 2px;
  }
</style>
