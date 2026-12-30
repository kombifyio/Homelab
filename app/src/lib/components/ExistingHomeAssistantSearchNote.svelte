<!--
  What a search without a finding means. "None" is said only after every own
  server was searched; each state names the way on, and the address always is one.
-->
<script lang="ts">
  import {
    existingSearchState,
    type ExistingInstallations,
    type ExistingSearchState,
  } from "#lib/adoption/existing-home-assistant.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";

  let {
    list,
    addressHref,
    onRetry,
    busy = false,
  }: {
    list: ExistingInstallations;
    /** Where the person can connect Home Assistant by its address. */
    addressHref: string;
    onRetry: () => void;
    busy?: boolean;
  } = $props();

  const TEXT: Record<Exclude<ExistingSearchState, "found">, MessageKey> = {
    no_server: "ui.existingHomeAssistant.noServer",
    none: "ui.existingHomeAssistant.none",
    not_connected: "ui.existingHomeAssistant.notConnected",
    unfinished: "ui.existingHomeAssistant.unfinished",
  };
  const state = $derived(existingSearchState(list));
</script>

{#if state !== "found"}
  <div
    class="space-y-3 text-sm"
    data-testid="existing-none"
    data-search={state}
  >
    <p role="status">{tr(TEXT[state])}</p>
    <p class="text-muted-foreground">
      {tr("ui.existingHomeAssistant.ownDevice")}
    </p>
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
      {#if state === "no_server"}
        <a class="text-primary hover:underline" href="/servers/connect"
          >{tr("ui.existingHomeAssistant.connect")}</a
        >
      {:else}
        <Button
          variant="secondary"
          disabled={busy}
          onclick={onRetry}
          testId="existing-check-again"
          >{tr("ui.existingHomeAssistant.checkAgain")}</Button
        >
      {/if}
      <a class="text-primary hover:underline" href={addressHref}
        >{tr("ui.existingHomeAssistant.address.title")}</a
      >
    </div>
  </div>
{/if}
