<script lang="ts">
  /**
   * Whether kombify can reach an adopted Home Assistant through the person's
   * own connection. Read only: see `adoption/access.ts` for why a connection
   * is never confirmed, used or ended here.
   */
  import { onMount } from "svelte";
  import {
    readAdoptedAccess,
    type AdoptedAccess,
  } from "#lib/adoption/access.js";
  import { readAdoptionConsent } from "#lib/api/services.js";
  import HouseholdRoomsLink from "#lib/components/HouseholdRoomsLink.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";

  let { serviceId }: { serviceId: string } = $props();

  const TEXT: Record<AdoptedAccess, MessageKey> = {
    none: "ui.services.adoptedAccess.none",
    unclear: "ui.services.adoptedAccess.unclear",
    unread: "ui.services.adoptedAccess.unread",
  };
  let access = $state<AdoptedAccess | null>(null);

  let reading: AbortController | undefined;

  /** Only the newest reading of a section still on the page may answer. */
  async function load() {
    reading?.abort();
    reading = new AbortController();
    const { signal } = reading;
    access = null;
    let answer: AdoptedAccess = "unread";
    try {
      const { consent } = await readAdoptionConsent(serviceId, signal);
      answer = await readAdoptedAccess(consent.installation_identity, signal);
    } catch {
      // Not read: said below, unless this reading was ended.
    }
    if (!signal.aborted) access = answer;
  }
  onMount(() => {
    void load();
    return () => reading?.abort();
  });
</script>

<section class="mb-3 space-y-2 text-sm" data-testid="adopted-access">
  <h4 class="text-sm font-medium">{tr("ui.services.adoptedAccess.title")}</h4>
  <div role="status" data-access={access ?? "loading"}>
    <p>
      {tr(access ? TEXT[access] : "ui.services.adoptedAccess.loading")}
    </p>
    {#if access === "unclear"}
      <p class="text-muted-foreground">
        {tr("ui.services.adoptedAccess.manage")}
      </p>
    {/if}
  </div>
  {#if access === "none" || access === "unclear"}
    <HouseholdRoomsLink />
  {/if}
  {#if access === "unread"}
    <Button variant="secondary" size="sm" onclick={load}
      >{tr("ui.services.adoptionDraft.readAgain")}</Button
    >
  {/if}
</section>
