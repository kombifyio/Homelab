<script lang="ts">
  // First start (DESKTOP-FOUNDATION-STANDARD §5.3.0, D-2026-11-27-13): one decision between two
  // large cards, each with its own button. "On this computer" is the default path and needs no
  // account; "With my kombify account" opens kombify's own Homelab sign-in; "I have my own server"
  // stays quiet underneath. The cards are the earlier local onboarding's plates, improved
  // (D-2026-11-28-05), with the plain wording of the first start.
  // The creation wizard follows directly. First start asks nothing the wizard asks: where the
  // server runs is the wizard's Server step.
  import { tr } from "#lib/i18n.svelte.js";
  import { goto } from "$app/navigation";
  import { Monitor, ShieldCheck } from "@lucide/svelte";
  import { setLocalLANBridge } from "#lib/api/tunnel.js";
  import {
    cloudUiLoginUrl,
    normalizeServerUrl,
    rememberWindowsLocalClientContext,
    windowsLocalClientReturnUrl,
  } from "#lib/client/windows-onboarding.js";
  import { openAccountSignIn } from "#lib/client/shell-bridge.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { creationHref } from "#lib/server-links.js";
  import HomelabBrandLogo from "#lib/components/HomelabBrandLogo.svelte";
  import Button from "#lib/components/ui/Button.svelte";

  let showServerInput = $state(false);
  let serverUrl = $state("");
  let starting = $state(false);
  let failed = $state(false);
  const normalizedServerUrl = $derived(normalizeServerUrl(serverUrl));

  function signInWithAccount() {
    // The Windows client opens the sign-in in the system browser; a browser goes there itself.
    if (!openAccountSignIn()) window.location.assign(cloudUiLoginUrl);
  }

  async function startOnThisComputer() {
    starting = true;
    failed = false;
    try {
      await setLocalLANBridge(true);
      try {
        rememberWindowsLocalClientContext(window.localStorage);
      } catch {
        // Storage can be unavailable in restricted browser contexts.
      }
      await authStore.init();
      if (authStore.isAuthenticated || authStore.v2SessionActive) {
        await goto(creationHref("start"));
        return;
      }
      await goto(windowsLocalClientReturnUrl);
    } catch {
      failed = true;
    } finally {
      starting = false;
    }
  }
</script>

<svelte:head>
  <title>Homelab Runtime</title>
</svelte:head>

<main
  class="first-start flex min-h-screen w-full flex-col items-center justify-center bg-background py-10 text-foreground"
  data-testid="client-first-start"
>
  <section class="first-start__column flex flex-col items-center gap-8 text-center">
    <span class="first-start__mark">
      <HomelabBrandLogo collapsed class="size-12 object-contain" />
    </span>

    <h1 class="first-start__title">
      {tr("ui.clientOnboarding.welcome")}
    </h1>
    <div class="first-start__cards">
      <article
        data-kx="plate"
        class="first-start__card"
        data-testid="client-first-start-local"
      >
        <span class="first-start__badge first-start__badge--primary">
          <Monitor class="size-6" aria-hidden="true" />
        </span>
        <h2 class="first-start__card-title">
          {tr("ui.clientOnboarding.localWindowsInstallation")}
        </h2>
        <p class="first-start__card-text">
          {tr("ui.clientOnboarding.noAccountNeeded")}
        </p>
        <!-- The start opens the connection for servers at home, and Windows
             asks about it at that moment. -->
        <p class="first-start__card-text text-sm" data-testid="client-first-start-network">
          {tr("ui.clientOnboarding.networkPrompt")}
        </p>
        <Button
          variant="primary"
          size="lg"
          class="first-start__card-action"
          testId="client-first-start-continue"
          disabled={starting}
          onclick={startOnThisComputer}
        >
          {tr("ui.clientOnboarding.start")}
        </Button>
      </article>
      <article
        data-kx="plate"
        class="first-start__card"
        data-testid="client-first-start-account"
      >
        <span class="first-start__badge">
          <ShieldCheck class="size-6" aria-hidden="true" />
        </span>
        <h2 class="first-start__card-title">
          {tr("ui.clientOnboarding.withAccount")}
        </h2>
        <p class="first-start__card-text">
          {tr("ui.clientOnboarding.withAccountHint")}
        </p>
        <Button
          variant="secondary"
          size="lg"
          class="first-start__card-action first-start__card-action--quiet"
          testId="client-first-start-sign-in"
          onclick={signInWithAccount}
        >
          {tr("ui.clientOnboarding.signIn")}
        </Button>
      </article>
    </div>
    {#if showServerInput}
      <form
        class="flex w-full max-w-xl flex-col gap-3 sm:flex-row"
        onsubmit={(event) => {
          event.preventDefault();
          if (normalizedServerUrl)
            window.location.assign(normalizedServerUrl);
        }}
      >
        <input
          class="h-10 min-w-0 flex-1 rounded-md border border-border bg-background px-3 text-sm outline-none focus:border-primary"
          bind:value={serverUrl}
          aria-label={tr("ui.clientOnboarding.serverAddress")}
          placeholder="https://homelab.home"
          data-testid="client-first-start-server-url"
        />
        <Button type="submit" disabled={!normalizedServerUrl}>
          {tr("ui.clientOnboarding.connectServer")}
        </Button>
      </form>
    {:else}
      <button
        type="button"
        class="rounded-md px-2 py-1 text-sm text-muted-foreground hover:text-foreground"
        data-testid="client-first-start-own-server"
        onclick={() => (showServerInput = true)}
      >
        {tr("ui.clientOnboarding.ownServer")} ›
      </button>
    {/if}
    {#if failed}
      <p class="text-sm text-destructive" role="alert">
        {tr("ui.clientOnboarding.couldNotStart")}
      </p>
    {/if}
  </section>
</main>

<style>
  /* The column sets its own gutters: 1rem on each side, at most 48rem wide.
     The rack capture showed the main padding's right gutter missing on both
     widths, so the phone cards touched the right edge. */
  .first-start__column {
    width: min(48rem, calc(100% - 2rem));
    min-width: 0;
  }
  /* The app mark sits on a raised tile, as in the other desktop clients' first start. */
  .first-start__mark {
    display: grid;
    place-items: center;
    width: 4.5rem;
    height: 4.5rem;
    border-radius: 1.25rem;
    background: var(--card);
    box-shadow:
      0 1px 2px rgb(0 0 0 / 0.06),
      0 8px 24px rgb(0 0 0 / 0.08);
  }
  .first-start__title {
    margin: 0;
    font-family: var(--font-display, inherit);
    font-size: 1.75rem;
    line-height: 1.2;
    font-weight: 700;
    letter-spacing: -0.01em;
  }
  /* Two large cards, side by side from 40rem, stacked on a phone. */
  .first-start__cards {
    display: grid;
    width: 100%;
    gap: 1rem;
    grid-template-columns: minmax(0, 1fr);
    text-align: left;
  }
  @media (min-width: 40rem) {
    .first-start__cards {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
  }
  .first-start__card {
    display: flex;
    min-width: 0;
    flex-direction: column;
    align-items: flex-start;
    gap: 0.5rem;
    padding: 1.5rem;
  }
  .first-start__badge {
    display: grid;
    place-items: center;
    width: 3rem;
    height: 3rem;
    margin-bottom: 0.75rem;
    border-radius: 0.875rem;
    background: var(--muted);
    color: var(--primary);
  }
  .first-start__badge--primary {
    background: var(--primary);
    color: var(--primary-foreground);
  }
  .first-start__card-title {
    margin: 0;
    font-family: var(--font-display, inherit);
    font-size: 1.25rem;
    line-height: 1.3;
    font-weight: 700;
    letter-spacing: 0;
    overflow-wrap: anywhere;
  }
  .first-start__card-text {
    margin: 0 0 1.25rem;
    font-size: 0.9375rem;
    line-height: 1.5;
    color: var(--muted-foreground);
  }
  .first-start :global(.first-start__card-action) {
    width: 100%;
    margin-top: auto;
  }
  /* The second card's button reads as a button on the white card: the
     package's secondary control has no edge there. */
  .first-start .first-start__cards :global(.first-start__card-action--quiet) {
    border: 1px solid var(--border);
    background: var(--muted);
  }
</style>
