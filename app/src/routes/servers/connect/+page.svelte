<script lang="ts">
  import { onMount } from "svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import OwnServerConnect from "#lib/components/OwnServerConnect.svelte";
  import { prepareServerConnectCommand } from "#lib/wizard/server-connect-command.js";
  import type { ServerLocationClass } from "#lib/api/tunnel.js";

  let environmentClass = $state<ServerLocationClass | undefined>(undefined);
  let command = $state("");
  let addressMissing = $state(false);
  let pairing = $state("");
  let expiresAt = $state("");
  let busy = $state(false);
  let error = $state("");
  let destroyed = false;
  let requestGeneration = 0;

  async function prepare(
    targetLocation: ServerLocationClass | undefined = environmentClass,
  ) {
    const generation = ++requestGeneration;
    busy = true;
    error = "";
    command = "";
    pairing = "";
    expiresAt = "";
    try {
      const next = await prepareServerConnectCommand(targetLocation);
      if (destroyed || generation !== requestGeneration) return;
      ({ command, pairing, expiresAt, addressMissing } = next);
    } catch {
      if (!destroyed && generation === requestGeneration) {
        error = tr("connect.unavailable");
      }
    } finally {
      if (!destroyed && generation === requestGeneration) {
        busy = false;
      }
    }
  }

  function selectLocation(next: ServerLocationClass) {
    if (next === environmentClass && !error) return;
    environmentClass = next;
    void prepare(next);
  }

  function renew() {
    if (busy) return;
    void prepare(environmentClass);
  }

  // Choosing Connect server is the explicit preparation action; no deployment
  // or operated change is created by this account-level pairing.
  onMount(() => {
    void prepare(environmentClass);
    return () => {
      destroyed = true;
    };
  });
</script>

<svelte:head
  ><title>{tr("connect.title")} | Homelab Runtime</title></svelte:head
>
<div class="mx-auto w-full max-w-4xl px-4 py-8 sm:px-6 sm:py-12">
  <section
    class="rounded-2xl border border-border bg-card p-5 sm:p-8"
    aria-labelledby="connect-title"
  >
    <h1 id="connect-title" class="mb-4 text-2xl font-semibold text-foreground">
      {tr("connect.title")}
    </h1>
    <div
      class="mb-5 flex flex-wrap items-center gap-2"
      role="group"
      aria-label={tr("wizard.server.managed.location")}
      data-testid="connect-server-location"
    >
      <span class="mr-1 text-sm font-medium text-muted-foreground">
        {tr("wizard.server.managed.location")}:
      </span>
      <button
        type="button"
        aria-pressed={environmentClass === "local"}
        data-kx="control"
        data-variant={environmentClass === "local" ? "primary" : "secondary"}
        data-testid="connect-location-local"
        class="rounded-lg px-3 py-1.5 text-sm font-medium"
        onclick={() => selectLocation("local")}
      >
        {tr("wizard.selfDisclosure.placement.home")}
      </button>
      <button
        type="button"
        aria-pressed={environmentClass === "cloud"}
        data-kx="control"
        data-variant={environmentClass === "cloud" ? "primary" : "secondary"}
        data-testid="connect-location-cloud"
        class="rounded-lg px-3 py-1.5 text-sm font-medium"
        onclick={() => selectLocation("cloud")}
      >
        {tr("ui.services.placement.cloud")}
      </button>
    </div>
    <OwnServerConnect
      {command}
      {addressMissing}
      {pairing}
      {expiresAt}
      {busy}
      {error}
      showConnectedServer
      onRenew={renew}
    />
    <a
      href="/dashboard"
      data-kx="control"
      class="mt-5 inline-flex rounded-lg px-3 py-2 text-sm"
      >{tr("connect.servers")}</a
    >
  </section>
</div>
