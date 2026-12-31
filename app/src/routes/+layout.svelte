<script lang="ts">
  import "../app.css";
  import InAppDialogHost from "#lib/components/InAppDialogHost.svelte";
  import FirstSetupApprovalDialog from "#lib/components/FirstSetupApprovalDialog.svelte";
  import Toast from "#lib/components/Toast.svelte";
  import { companion } from "#lib/creation/companion.js";
  import { page } from "$app/state";
  import { accountChange } from "#lib/auth/account-change.svelte.js";
  import { inClientShell } from "#lib/client/shell-bridge.js";
  import ClientUpdateBar from "#lib/components/app-shell/ClientUpdateBar.svelte";
  import { createShellChunks } from "#lib/components/app-shell/shell-chunks.svelte.js";
  import { createShellLifecycle } from "#lib/components/app-shell/shell-lifecycle.svelte.js";
  import ShellOverlays from "#lib/components/app-shell/ShellOverlays.svelte";
  import SidebarShell from "#lib/components/app-shell/SidebarShell.svelte";
  // Direct imports: the `components` barrel re-exports the hub and the creation
  // wizard, which would pull the whole wizard into the app shell.
  import { InlineTabNav } from "#lib/components/navigation/index.js";
  import { reportEmbeddedSections } from "#lib/components/navigation/embedded-sections.svelte.js";
  import SessionRenewalPrompt from "#lib/components/SessionRenewalPrompt.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { CONTENT_PANE_ID } from "#lib/navigation.js";
  import {
    deploymentMode,
    isHostNavigationOwned,
    isSaaSEmbedded,
    showInlineTabs,
    showSidebar,
  } from "#lib/stores/deploymentMode.js";
  import { setPageBannerHosted } from "#lib/stores/pageBanner.svelte.js";

  let { children } = $props();

  // Only the sidebar shell has the phone top bar that shows a page banner.
  $effect(() => {
    setPageBannerHosted($showSidebar);
  });

  const inShell = inClientShell();
  // Start with sidebar closed by default to avoid mobile overlay blocking clicks
  let sidebarOpen = $state(false);

  const shell = createShellLifecycle({
    onDesktopViewport: () => {
      sidebarOpen = false;
    },
  });

  reportEmbeddedSections(() =>
    $isHostNavigationOwned && shell.authInitialized && shell.isLoggedIn && !shell.isAuthPage
      ? page.url.pathname
      : null,
  );

  const chunks = createShellChunks({
    framed: shell.framed,
    getAuthInitialized: () => shell.authInitialized,
    getDeploymentMode: () => $deploymentMode.mode,
  });

  /** Skip link: move focus into the content so the next Tab starts there. */
  function skipToContent(event: MouseEvent) {
    const target = document.getElementById(CONTENT_PANE_ID);
    if (!target) return;
    event.preventDefault();
    target.focus({ preventScroll: true });
    target.scrollIntoView({ block: "start" });
  }
</script>

<svelte:head>
  <title>Homelab Runtime</title>
  <meta name="description" content="Hybrid Infrastructure Control Plane" />
</svelte:head>

<!-- The first-run setup and tour (and the AI SDK behind its notice) are their
     own chunk, fetched when the signed-in shell mounts, not part of the app
     shell every page loads. -->
{#snippet introduction()}
  {#await chunks.loadChunk("introduction", chunks.loadIntroduction, chunks.chunkRetry) then { default: IntroductionHost }}
    <IntroductionHost />
  {:catch}
    <!-- Chunk unavailable (stale build handled by the client hooks): no introduction until a retry. -->
  {/await}
{/snippet}

{#if accountChange.leaving}
  <!-- The browser is signed in as somebody else: the page starts over. -->
{:else if companion}
  <!-- Companion owns all navigation, account UI and introductory messages. -->
  <main data-kx="app" data-navigation-owner="host" class="h-dvh overflow-hidden">
    {@render children()}
  </main>
{:else if shell.authInitialized && shell.isLoggedIn && !shell.isAuthPage}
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
    <SidebarShell
      {children}
      {introduction}
      bind:sidebarOpen
      isMobileViewport={shell.isMobileViewport}
      isCompactViewport={shell.isCompactViewport}
      {inShell}
      isDashboard={shell.isDashboard}
      footerInFlow={shell.footerInFlow}
      isSaaSEmbedded={$isSaaSEmbedded}
      productIdentity={shell.productIdentity}
    />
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
        class="flex min-h-0 min-w-0 flex-1 flex-col overflow-auto overflow-x-hidden outline-none {shell.isDashboard
          ? 'lg:overflow-hidden'
          : ''}"
      >
        <SessionRenewalPrompt />
        <div
          class="min-w-0 flex-1 {shell.isDashboard
            ? 'lg:min-h-0 lg:overflow-y-auto'
            : ''}"
        >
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
        <InlineTabNav apiVersion={shell.productIdentity} />
      </div>

      <!-- Main content -->
      <main
        id={CONTENT_PANE_ID}
        tabindex="-1"
        class="flex min-h-0 min-w-0 flex-1 flex-col overflow-auto overflow-x-hidden outline-none {shell.isDashboard
          ? 'lg:overflow-hidden'
          : ''}"
      >
        <SessionRenewalPrompt />
        {@render introduction()}
        <div
          class="flex-1 min-w-0 {shell.isDashboard
            ? 'lg:min-h-0 lg:overflow-y-auto'
            : ''}"
        >
          {@render children()}
        </div>
      </main>
    </div>
  {:else}
    <!-- Fallback: Simple layout without navigation -->
    <div
      data-kx="app"
      class="min-h-screen {inShell ? 'client-actions-frame' : ''}"
    >
      <SessionRenewalPrompt />
      {@render children()}
    </div>
  {/if}
{:else}
  <!-- Unauthenticated Layout (Login/Register pages) -->
  <div
    data-kx="app"
    class="min-h-screen {inShell ? 'client-actions-frame' : ''}"
  >
    {@render children()}
  </div>
{/if}

{#if companion}
  <InAppDialogHost />
  <FirstSetupApprovalDialog />
  <Toast />
{:else}
  <ClientUpdateBar />
  <ShellOverlays
    {chunks}
    isMobileViewport={shell.isMobileViewport}
    {sidebarOpen}
  />
{/if}

<style>
  @media (width < 48rem) {
    main {
      scroll-padding-block-end: var(--homelab-launcher-reserve, 0px);
    }
  }

  /* Keep the whole approval control above the floating launcher on short screens. */
  @media (max-width: 25rem) and (max-height: 40rem) {
    main:has(:global(.service-settings .ha-connector)) {
      margin-block-end: var(--homelab-launcher-reserve, 0px);
      scroll-padding-block-end: 0;
    }
  }

  .client-actions-frame {
    padding-block-start: 2.75rem;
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
      var(--homelab-launcher-reserve, 0px) *
        (1 - var(--homelab-launcher-left, 0))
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
