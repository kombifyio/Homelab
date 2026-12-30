<script lang="ts">
  import type { Snippet } from "svelte";
  import { browser } from "$app/env";
  import { Menu, Plus, X } from "@lucide/svelte";
  import { hasCompanionBridge } from "#lib/client/companion-bridge.js";
  import ClientDownloadMenu from "#lib/components/app-shell/ClientDownloadMenu.svelte";
  import CompanionHeaderControl from "#lib/components/companion/CompanionHeaderControl.svelte";
  import FooterModern from "#lib/components/FooterModern.svelte";
  import HomelabBrandLogo from "#lib/components/HomelabBrandLogo.svelte";
  import { SidebarNav } from "#lib/components/navigation/index.js";
  import SessionRenewalPrompt from "#lib/components/SessionRenewalPrompt.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { CONTENT_PANE_ID } from "#lib/navigation.js";
  import {
    loadRailPreference,
    saveRailPreference,
  } from "#lib/rail-preference.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { pageBanner } from "#lib/stores/pageBanner.svelte.js";

  interface Props {
    children: Snippet;
    introduction: Snippet;
    sidebarOpen?: boolean;
    isMobileViewport: boolean;
    isCompactViewport: boolean;
    inShell: boolean;
    isDashboard: boolean;
    footerInFlow: boolean;
    isSaaSEmbedded: boolean;
    productIdentity: string;
  }

  let {
    children,
    introduction,
    sidebarOpen = $bindable(false),
    isMobileViewport,
    isCompactViewport,
    inShell,
    isDashboard,
    footerInFlow,
    isSaaSEmbedded,
    productIdentity,
  }: Props = $props();

  const banner = $derived(pageBanner.current);
  // Read with optional chaining: a page that ends clears its banner while
  // the button's own effects may still run once.
  const bannerAction = $derived(banner?.action ?? null);
  const ActionIcon = $derived(bannerAction?.icon ?? Plus);

  // The rail's width and fold are a device preference (see rail-preference.ts).
  const storedRail = browser
    ? loadRailPreference()
    : { collapsed: false, width: 256 };
  let sidebarCollapsed = $state(storedRail.collapsed);
  let sidebarWidth = $state(storedRail.width);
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
        .querySelector<HTMLElement>(
          "#app-navigation :is(a[href], [data-variant=primary])",
        )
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

<svelte:window onkeydown={handleWindowKeydown} />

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
      <HomelabBrandLogo collapsed class="h-8 w-8 shrink-0 object-contain" />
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
    <!-- The client download on a phone. The desktop client, with its
         Companion control, offers none. -->
    {#if isMobileViewport}
      <ClientDownloadMenu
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
      onResize={isMobileViewport || isCompactViewport
        ? undefined
        : handleRailResize}
      onNavigate={() => {
        if (isMobileViewport) sidebarOpen = false;
      }}
      phone={isMobileViewport}
    />
  </div>

  <!-- Main content -->
  <div
    class="client-actions-pane relative flex flex-1 min-h-0 min-w-0 flex-col"
  >
    <main
      id={CONTENT_PANE_ID}
      tabindex="-1"
      inert={isMobileViewport && sidebarOpen}
      class="flex-1 min-h-0 min-w-0 overflow-auto overflow-x-hidden flex flex-col outline-none {isDashboard
        ? 'lg:overflow-hidden'
        : ''}"
    >
      <SessionRenewalPrompt />
      {@render introduction()}
      <div
        class="launcher-clear-end flex-1 min-w-0 {isDashboard
          ? 'lg:min-h-0 lg:overflow-y-auto'
          : ''}"
      >
        {@render children()}
      </div>
      {#if !isSaaSEmbedded && footerInFlow}
        <FooterModern
          class="launcher-clear-side shrink-0"
          apiVersion={productIdentity}
          showLegal={authStore.deploymentMode === "saas"}
        />
      {/if}
    </main>
    {#if !isSaaSEmbedded && !footerInFlow}
      <FooterModern
        class="launcher-clear-side shrink-0"
        apiVersion={productIdentity}
        showLegal={authStore.deploymentMode === "saas"}
        revealOnEdge={true}
      />
    {/if}
  </div>
</div>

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

  /* An own link in the shared rail: its name like every other entry's, and
     under it the host, which wraps and is never cut (as in the edit mode). */
  #app-navigation :global(.kx-rail-text) {
    flex-direction: column-reverse;
    padding-block: 0.25rem;
    text-align: start;
  }
  #app-navigation :global(.kx-rail-text .kx-rail-label) {
    font-size: inherit;
    font-weight: inherit;
  }
  #app-navigation :global(.kx-rail-kicker) {
    font-size: 0.6875rem;
    font-weight: 400;
    overflow-wrap: anywhere;
  }
  /* A title of one long word stays inside the rail. */
  #app-navigation :global(.kx-rail-group) {
    overflow-wrap: anywhere;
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
</style>
