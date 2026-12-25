<script lang="ts">
  /** Takes the place of a page of the home that this device cannot open yet. */
  import { onMount } from "svelte";
  import Modal from "#lib/components/Modal.svelte";
  import HomeNamesStep from "#lib/components/HomeNamesStep.svelte";
  import { homeNames } from "#lib/stores/home-names.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";

  onMount(() => void homeNames.load());

  function hold(event: MouseEvent): void {
    const link =
      event.target instanceof Element
        ? event.target.closest<HTMLAnchorElement>("a[href]")
        : null;
    if (!link || !homeNames.hold(link.href)) return;
    event.preventDefault();
    event.stopPropagation();
  }
</script>

<svelte:document onclickcapture={hold} />
<!-- The person comes back from the setup page or from another network. -->
<svelte:window
  onfocus={() => {
    if (homeNames.closed) void homeNames.check();
  }}
/>

{#if homeNames.wanted}
  <Modal
    title={tr(homeNames.closed ? "homeNames.title" : "homeNames.done")}
    onClose={homeNames.dismiss}
    maxWidth="md"
    testId="home-names-dialog"
  >
    {#if homeNames.closed}
      <HomeNamesStep home={homeNames.closed} />
    {:else}
      <a
        href={homeNames.wanted}
        target="_blank"
        rel="noopener noreferrer"
        data-kx="control"
        data-variant="primary"
        class="inline-flex min-h-10 items-center rounded-lg px-4 py-2 text-sm font-medium"
        onclick={homeNames.dismiss}>{tr("entity.app.open")}</a
      >
    {/if}
  </Modal>
{/if}
