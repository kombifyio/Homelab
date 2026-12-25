<script lang="ts">
  import { MapPin } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { setServerLocation } from "#lib/api/server-location.js";
  import type { ServerLocationClass } from "#lib/api/tunnel.js";

  interface Props {
    serverId: string;
    environmentClass?: string;
    onChanged?: () => void;
  }

  let { serverId, environmentClass, onChanged }: Props = $props();

  let busy = $state<ServerLocationClass | null>(null);
  let error = $state("");

  const current = $derived(
    environmentClass === "local" || environmentClass === "cloud"
      ? environmentClass
      : "",
  );

  async function choose(next: ServerLocationClass) {
    if (busy !== null || next === current) return;
    busy = next;
    error = "";
    try {
      await setServerLocation(serverId, next);
      onChanged?.();
    } catch (err) {
      error = parseApiError(err).message;
    } finally {
      busy = null;
    }
  }
</script>

<section data-kx="plate" class="p-5" data-testid="server-location-card">
  <div class="mb-3 flex items-center gap-2">
    <MapPin class="h-5 w-5 text-primary" />
    <h2 class="text-lg font-semibold text-foreground">
      {tr("wizard.server.managed.location")}
    </h2>
  </div>
  <div
    class="flex flex-wrap items-center gap-2"
    role="group"
    aria-label={tr("wizard.server.managed.location")}
  >
    <button
      type="button"
      data-kx="control"
      data-variant={current === "local" ? "primary" : "secondary"}
      class="rounded-lg px-3 py-1.5 text-sm font-medium"
      disabled={busy !== null}
      aria-pressed={current === "local"}
      onclick={() => void choose("local")}
      data-testid="server-location-local"
    >
      {busy === "local"
        ? tr("nodeAvailability.saving")
        : tr("wizard.selfDisclosure.placement.home")}
    </button>
    <button
      type="button"
      data-kx="control"
      data-variant={current === "cloud" ? "primary" : "secondary"}
      class="rounded-lg px-3 py-1.5 text-sm font-medium"
      disabled={busy !== null}
      aria-pressed={current === "cloud"}
      onclick={() => void choose("cloud")}
      data-testid="server-location-cloud"
    >
      {busy === "cloud"
        ? tr("nodeAvailability.saving")
        : tr("ui.services.placement.cloud")}
    </button>
  </div>
  {#if error}
    <p class="mt-3 text-sm text-destructive" role="alert">{error}</p>
  {/if}
</section>
