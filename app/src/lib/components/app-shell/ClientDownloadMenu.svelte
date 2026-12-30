<script lang="ts">
  import { Download } from "@lucide/svelte";
  import { Menu } from "@kombiverselabs/ui/primitives";
  import {
    startClientDownload,
    windowsClientDownload,
  } from "#lib/client/client-download.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { isSaaSEmbedded } from "#lib/stores/deploymentMode.js";

  // The download icon of a page header: one click opens the clients of this app. The account menu
  // (UserMenu) lists the same rows.
  let { class: className = "" }: { class?: string } = $props();

  const href = $derived(
    windowsClientDownload(authStore.deploymentMode, $isSaaSEmbedded),
  );
</script>

{#if href}
  <div
    class="client-download shrink-0 {className}"
    data-testid="client-download"
  >
    <Menu
      label={tr("clientDownload.label")}
      items={[{ id: "windows", label: tr("clientDownload.windows") }]}
      onselect={() => startClientDownload(href)}
    >
      {#snippet trigger()}
        <Download class="size-5" aria-hidden="true" />
      {/snippet}
    </Menu>
  </div>
{/if}

<style>
  .client-download :global(summary) {
    display: grid;
    place-items: center;
    inline-size: 2.75rem;
    block-size: 2.75rem;
  }
  /* The shared Menu pins its plate to the physical right and lets a row wrap at the trigger's
     width. This trigger sits at the inline end, in both writing directions. */
  .client-download :global(.kx-menu__plate) {
    right: auto;
    inset-inline-end: 0;
    inline-size: max-content;
    max-inline-size: calc(100vw - 2rem);
  }
</style>
