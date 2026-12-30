<!--
  Where the last owner of a removed homelab finds their Home Assistant copies.
  Nothing is shown without one, nor when that could never be read.
-->
<script lang="ts">
  import { onMount } from "svelte";
  import { SettingsRow, SettingsSection } from "@kombiverselabs/ui/settings";
  import {
    inOrder,
    isRefusal,
    readRetainedCopies,
    type RetainedCopies,
  } from "#lib/adoption/own-copies.js";
  import { notEnded, readAgain } from "#lib/adoption/retained-copies.svelte.js";
  import { formatDateTime, tr } from "#lib/i18n.svelte.js";

  let retained = $state<RetainedCopies[]>([]);
  const ask = inOrder();
  async function read() {
    retained = notEnded(retained);
    const first = ask();
    try {
      const now = await readRetainedCopies();
      if (first()) retained = notEnded(now);
    } catch (cause) {
      if (!isRefusal(cause)) retained = notEnded(retained);
      else if (first()) retained = [];
    }
  }
  onMount(() => void read());
  readAgain(
    () => retained,
    () => void read(),
  );
</script>

{#if retained.length > 0}
  <SettingsSection
    id="retained-copies"
    title={tr("ui.homeAssistantConnections.copies.settings")}
  >
    <div data-testid="settings-retained-copies">
      {#each retained as item (JSON.stringify( [item.stack_id, item.binding_ref] ))}
        <SettingsRow
          label={item.stack_name}
          description={tr("ui.homeAssistantConnections.copies.settingsUntil", {
            date: formatDateTime(item.copies_until),
          })}
        >
          <a class="text-primary hover:underline" href="/services/existing"
            >{tr("ui.homeAssistantConnections.copies.settingsLink")}</a
          >
        </SettingsRow>
      {/each}
    </div>
  </SettingsSection>
{/if}
