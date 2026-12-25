<script lang="ts">
  /**
   * The kombify.me address a home registered itself: open, or what is missing
   * and one button to try again. Shows nothing for a home without one.
   */
  import { onMount } from "svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { listCanonicalServers } from "#lib/api/registry.js";
  import {
    getHomeAddress,
    openHomeAddress,
    type HomeAddress,
  } from "#lib/api/server-home-address.js";
  import { tr } from "#lib/i18n.svelte.js";

  let { stackId }: { stackId: string } = $props();

  let serverId = $state("");
  let answer = $state<HomeAddress>();
  let opening = $state(false);
  let silent = $state(false);

  const url = $derived(answer?.address ? `https://base.${answer.address}/device/` : "");
  const reason = $derived.by(() => {
    if (silent) return tr("creation.address.reason.silent");
    switch (answer?.reason_code) {
      case "sign_in_not_ready":
      case "home_not_installed":
        return tr("creation.address.reason.sign_in_not_ready");
      case "kombify_me_unreachable":
      case "too_many_requests":
        return tr("creation.address.reason.kombify_me_unreachable");
      default:
        return tr("creation.address.reason.other");
    }
  });

  onMount(async () => {
    try {
      const own = (await listCanonicalServers()).find(
        (server) => server.kit_deployment_id === stackId && server.worker_id,
      );
      if (!own) return;
      answer = await getHomeAddress(own.id);
      serverId = own.id;
    } catch {
      // Nothing is known, so nothing is claimed here.
    }
  });

  async function open(): Promise<void> {
    opening = true;
    silent = false;
    try {
      answer = await openHomeAddress(serverId);
    } catch {
      silent = true;
    } finally {
      opening = false;
    }
  }
</script>

{#if answer?.address}
  <section class="address" aria-labelledby="home-address-status" data-testid="home-address-status">
    {#if answer.state === "open" && !answer.reason_code}
      <h2 id="home-address-status">{tr("creation.address.open")}</h2>
      <p>{tr("creation.address.openBody")}</p>
      <a href={url} target="_blank" rel="noopener noreferrer">{answer.address}</a>
    {:else}
      {#if answer.state === "open"}
        <h2 id="home-address-status">{answer.address}</h2>
        <p role="alert">{tr("creation.address.notClosed")}</p>
      {:else}
        <h2 id="home-address-status">{tr("creation.address.closed")}</h2>
        <p>{tr("creation.address.closedBody")} {reason}</p>
      {/if}
      {#if opening}
        <LoadingNote label={tr("creation.address.opening")} />
      {:else}
        <button
          type="button"
          data-kx="control"
          class="act"
          onclick={() => void open()}
          data-testid="home-address-open">{tr("creation.address.retry")}</button
        >
      {/if}
    {/if}
  </section>
{/if}

<style>
  .address {
    display: grid;
    gap: 8px;
    justify-items: start;
    margin-bottom: 24px;
    padding-block: 18px;
    border-block: 1px solid var(--border);
  }
  h2 {
    font-size: 17px;
    font-weight: 600;
  }
  p {
    max-width: 65ch;
    color: var(--muted-foreground);
    font-size: 14px;
    line-height: 1.65;
  }
  a {
    color: var(--primary);
    font-size: 14px;
    text-decoration: underline;
    text-underline-offset: 3px;
    overflow-wrap: anywhere;
  }
  .act {
    min-height: 40px;
    padding: 8px 14px;
    border-radius: 9px;
    font-size: 14px;
    font-weight: 500;
  }
</style>
