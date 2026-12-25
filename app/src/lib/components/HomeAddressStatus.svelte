<script lang="ts">
  /**
   * Whether the home opens at its own address, and what is missing. A home at a
   * kombify.me address it registered itself has one button to try again; a home
   * used only at home needs every device set up once. Shows nothing for a home
   * without either, and with `closedOnly` nothing for an open one. `reach` tells
   * the owner's sign-in next to it whether its page can be opened.
   */
  import { onMount } from "svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import HomeNamesStep from "#lib/components/HomeNamesStep.svelte";
  import { listCanonicalServers, type CanonicalServer } from "#lib/api/registry.js";
  import {
    getHomeAddress,
    openHomeAddress,
    type HomeAddress,
    type HomeAddressReach,
  } from "#lib/api/server-home-address.js";
  import {
    certificateCode,
    deviceSetupUrl,
    homeNames,
    homeNamesOf,
    type HomeNames,
  } from "#lib/stores/home-names.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";

  let {
    stackId,
    closedOnly = false,
    reach = $bindable("checking"),
  }: { stackId: string; closedOnly?: boolean; reach?: HomeAddressReach } = $props();

  let serverId = $state("");
  let answer = $state<HomeAddress>();
  let opening = $state(false);
  let silent = $state(false);
  let home = $state.raw<HomeNames>();
  let copied = $state(false);

  $effect(() => {
    if (home) reach = homeNames.isClosed(home) ? "device" : "open";
  });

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

  onMount(() => {
    void read();
    return () => {
      left = true;
      homeNames.waiting = false;
    };
  });

  let left = false;

  async function servers(): Promise<{ all: CanonicalServer[]; own?: CanonicalServer }> {
    const all = await listCanonicalServers();
    return {
      all,
      own: all.find(
        (server) => server.kit_deployment_id === stackId && server.worker_id,
      ),
    };
  }

  async function read(): Promise<void> {
    try {
      let { all, own } = await servers();
      // Right after the setup the server has not reported its home yet.
      for (
        let tries = 12;
        !closedOnly && own && !own.capabilities?.home_names && tries > 0;
        tries -= 1
      ) {
        homeNames.waiting = true;
        await new Promise((resolve) => setTimeout(resolve, 5_000));
        if (left) return;
        ({ all, own } = await servers());
      }
      if (own && homeNamesOf(own)) {
        await homeNames.load(all);
        home = homeNames.homeOf(stackId);
        return;
      }
      if (own) {
        answer = await getHomeAddress(own.id);
        serverId = own.id;
      }
    } catch {
      // Nothing is known, so nothing is claimed here.
    } finally {
      if (!left) homeNames.waiting = false;
    }
    settle();
  }

  function settle() {
    reach = answer?.address && answer.state !== "open" ? "closed" : "open";
  }

  async function copy(): Promise<void> {
    if (!home) return;
    try {
      await navigator.clipboard.writeText(deviceSetupUrl(home));
      copied = true;
    } catch {
      // The address stays on the page to be written down.
    }
  }

  async function open(): Promise<void> {
    opening = true;
    silent = false;
    try {
      answer = await openHomeAddress(serverId);
      settle();
    } catch {
      silent = true;
    } finally {
      opening = false;
    }
  }
</script>

{#if answer?.address && !(closedOnly && answer.state === "open" && !answer.reason_code)}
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

{#if home && closedOnly && homeNames.isClosed(home)}
  <section class="address" aria-labelledby="home-names-status">
    <h2 id="home-names-status">{tr("homeNames.title")}</h2>
    <HomeNamesStep {home} />
  </section>
{:else if home && !closedOnly && !homeNames.isClosed(home)}
  <section class="address" aria-labelledby="home-names-status" data-testid="home-names-status">
    <h2 id="home-names-status">{tr("homeNames.others")}</h2>
    <p>{tr("homeNames.othersBody")}</p>
    <div class="copy">
      <code dir="ltr">{deviceSetupUrl(home)}</code>
      <button type="button" data-kx="control" class="act" onclick={() => void copy()}
        >{tr(copied ? "ui.common.copiedCheck" : "ui.common.copy")}</button
      >
    </div>
    <details>
      <summary>{tr("homeNames.code")}</summary>
      <code dir="ltr">{certificateCode(home)}</code>
    </details>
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
  .copy {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 12px;
  }
  code {
    font-size: 14px;
    overflow-wrap: anywhere;
  }
  details,
  details code {
    color: var(--muted-foreground);
    font-size: 13px;
  }
  .act {
    min-height: 40px;
    padding: 8px 14px;
    border-radius: 9px;
    font-size: 14px;
    font-weight: 500;
  }
</style>
