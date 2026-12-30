<script lang="ts">
  import { onMount, untrack } from "svelte";
  import { formatDateTime, tr } from "#lib/i18n.svelte.js";
  import { Check, Copy } from "@lucide/svelte";
  import { listSubstrates } from "#lib/api/substrates.js";
  import { listCanonicalServers } from "#lib/api/registry.js";
  import { homelabServerChoices } from "#lib/creation/homelab-servers.js";
  import {
    connectedServerCreationHref,
    NEW_SERVER_CREATION_HREF,
  } from "#lib/server-links.js";
  import { authStore } from "#lib/stores/auth.svelte.js";

  let {
    command,
    addressMissing = false,
    pairing,
    expiresAt,
    busy = false,
    error = "",
    showConnectedServer = false,
    onRenew,
  }: {
    command: string;
    /** This self-hosted Homelab has no HTTPS address a server could reach. */
    addressMissing?: boolean;
    pairing: string;
    expiresAt: string;
    busy?: boolean;
    error?: string;
    /** Offer the creation on a server that connects while this page is open. */
    showConnectedServer?: boolean;
    onRenew: () => void;
  } = $props();

  let now = $state(Date.now());
  let copied = $state("");
  let copyFailed = $state(false);
  const ready = $derived(
    Boolean(command && pairing && Date.parse(expiresAt) > now),
  );
  onMount(() => {
    const timer = setInterval(() => {
      now = Date.now();
    }, 1000);
    return () => clearInterval(timer);
  });

  // The same command run in a Proxmox VE shell connects that host as a
  // hypervisor instead of a server. Its StackKit then runs in a guest VM, so
  // the next step is the VM, not a wait for a server that never comes.
  const PROXMOX_POLL_MS = 5000;
  let proxmoxHost = $state("");
  onMount(() => {
    // The baseline is the hypervisor list before this command can have run:
    // it is read once while the pairing is still unused, and a host is
    // offered only when it appears after that.
    let known: Set<string> | null = null;
    let inFlight = false;
    let stopped = false;
    let poll: ReturnType<typeof setInterval> | undefined;
    const stop = () => {
      stopped = true;
      if (poll) clearInterval(poll);
    };
    const check = async () => {
      if (inFlight || stopped) return;
      inFlight = true;
      try {
        const current = (await listSubstrates()).substrates ?? [];
        if (stopped) return;
        if (!known) {
          known = new Set(current.map((entry) => entry.server_id));
          return;
        }
        const added = current.find((entry) => !known?.has(entry.server_id));
        if (added) {
          proxmoxHost = added.name || added.node || added.server_id;
          stop();
        }
      } catch {
        // No hypervisor projection for this account: nothing to offer.
      } finally {
        inFlight = false;
      }
    };
    void check();
    poll = setInterval(() => {
      // Keep looking only while a pairing can still be redeemed; an expired
      // one connects nothing new.
      if (ready) void check();
    }, PROXMOX_POLL_MS);
    return stop;
  });
  // A server that connects under this page's pairing command is offered the
  // creation with itself chosen, instead of a new server. The baseline is
  // the server list before the command can have run, as with the hypervisor
  // above; only a ready newcomer is offered, never one still connecting.
  let connectedServer = $state<{ id: string; name: string } | null>(null);
  if (untrack(() => showConnectedServer)) {
    onMount(() => {
      let known: Set<string> | null = null;
      let inFlight = false;
      let stopped = false;
      let poll: ReturnType<typeof setInterval> | undefined;
      const stop = () => {
        stopped = true;
        if (poll) clearInterval(poll);
      };
      const check = async () => {
        if (inFlight || stopped) return;
        inFlight = true;
        try {
          const current = homelabServerChoices(await listCanonicalServers());
          if (stopped) return;
          if (!known) {
            known = new Set(current.map((entry) => entry.id));
            return;
          }
          const added = current.find(
            (entry) => entry.state === "ready" && !known?.has(entry.id),
          );
          if (added) {
            connectedServer = { id: added.id, name: added.name };
            stop();
          }
        } catch {
          // No server list for this account: nothing to offer.
        } finally {
          inFlight = false;
        }
      };
      void check();
      poll = setInterval(() => {
        if (ready) void check();
      }, PROXMOX_POLL_MS);
      return stop;
    });
  }
  async function copy(value: string, part: string) {
    if (!ready) return;
    try {
      await navigator.clipboard.writeText(value);
      copied = part;
      copyFailed = false;
    } catch {
      copyFailed = true;
    }
  }
</script>

<div class="max-w-3xl" data-testid="own-server-connect">
  {#if connectedServer}
    <section
      class="mb-5 rounded-xl border border-primary/40 bg-background p-4"
      data-testid="connect-server-connected"
      role="status"
    >
      <h3 class="text-sm font-semibold">
        {tr("connect.serverConnected", { server: connectedServer.name })}
      </h3>
      <p class="mt-2 text-sm text-muted-foreground">
        {tr("connect.serverConnectedBody")}
      </p>
      <a
        href={connectedServerCreationHref(connectedServer.id)}
        data-kx="control"
        data-variant="primary"
        class="mt-3 inline-flex rounded-lg px-3 py-2 text-sm"
        >{tr("connect.serverCreate")}</a
      >
    </section>
  {/if}
  {#if proxmoxHost}
    <section
      class="mb-5 rounded-xl border border-primary/40 bg-background p-4"
      data-testid="connect-proxmox-host"
      role="status"
    >
      <h3 class="text-sm font-semibold">{tr("connect.proxmoxConnected")}</h3>
      <p class="mt-2 text-sm text-muted-foreground">
        {tr("connect.proxmoxBody", { host: proxmoxHost })}
      </p>
      <a
        href={NEW_SERVER_CREATION_HREF}
        data-kx="control"
        data-variant="primary"
        class="mt-3 inline-flex rounded-lg px-3 py-2 text-sm"
        >{tr("connect.proxmoxCreateVm")}</a
      >
    </section>
  {/if}
  {#if addressMissing}
    <p class="text-sm text-foreground" data-testid="connect-address-missing">
      {tr("connect.addressMissing")}
      <a
        href="https://github.com/kombifyio/Homelab#give-homelab-an-https-address"
        target="_blank"
        rel="noopener noreferrer"
        class="text-primary underline underline-offset-2"
        >{tr("connect.addressHelp")}</a
      >
    </p>
  {:else}
    <!-- Without kombify Cloud there is no account the server could join. -->
    {#if authStore.deploymentMode === "saas"}
      <p class="text-sm text-muted-foreground">{tr("connect.intro")}</p>
      <p class="mt-2 text-sm text-muted-foreground">{tr("connect.plan")}</p>
    {:else}
      <p class="text-sm text-muted-foreground">{tr("connect.introLocal")}</p>
    {/if}
    <p class="mt-2 text-sm" data-testid="connect-host-changes">
      {tr("connect.hostChanges")}
    </p>
    <div class="mt-5 grid gap-4 sm:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
      <section class="min-w-0 rounded-xl border border-border bg-background p-4">
        <h3 class="text-sm font-semibold">{tr("connect.command")}</h3>
        {#if command}
          <pre
            class="my-3 overflow-x-auto whitespace-pre-wrap break-all text-sm text-primary"
            data-testid="connect-command">{command}</pre>
        {:else}
          <p class="my-3 text-sm text-muted-foreground">
            {tr("connect.unavailable")}
          </p>
        {/if}
        <button
          type="button"
          data-kx="control"
          class="inline-flex items-center gap-2 rounded-lg px-3 py-2 text-sm disabled:opacity-50"
          disabled={!ready}
          onclick={() => copy(command, "command")}
        >
          {#if copied === "command"}<Check
              class="h-4 w-4"
              aria-hidden="true"
            />{:else}<Copy class="h-4 w-4" aria-hidden="true" />{/if}
          {copied === "command"
            ? tr("ui.common.copiedCheck")
            : tr("connect.copyCommand")}
        </button>
      </section>
      <section class="min-w-0 rounded-xl border border-border bg-background p-4">
        <h3 class="text-sm font-semibold">{tr("connect.pairing")}</h3>
        <p class="my-3 text-sm text-muted-foreground">{tr("connect.hidden")}</p>
        <button
          type="button"
          data-kx="control"
          class="inline-flex items-center gap-2 rounded-lg px-3 py-2 text-sm disabled:opacity-50"
          disabled={!ready}
          onclick={() => copy(pairing, "pairing")}
        >
          {#if copied === "pairing"}<Check
              class="h-4 w-4"
              aria-hidden="true"
            />{:else}<Copy class="h-4 w-4" aria-hidden="true" />{/if}
          {copied === "pairing"
            ? tr("ui.common.copiedCheck")
            : tr("connect.copyPairing")}
        </button>
      </section>
    </div>
    <div
      class="mt-3 flex flex-wrap items-center gap-x-4 gap-y-2 text-xs text-muted-foreground"
    >
      {#if expiresAt && Number.isFinite(Date.parse(expiresAt))}
        <p>{tr("connect.expires", { time: formatDateTime(expiresAt) })}</p>
      {/if}
      {#if !ready && !busy}<p>{tr("connect.needsPairing")}</p>{/if}
      <button
        type="button"
        class="rounded px-2 py-1 text-primary disabled:opacity-50"
        disabled={busy}
        onclick={() => {
          copied = "";
          onRenew();
        }}>{busy ? tr("connect.preparing") : tr("connect.renew")}</button
      >
    </div>
    <p class="mt-2 min-h-4 text-xs text-muted-foreground" role="status">
      {error ||
        (copyFailed
          ? tr("connect.copyFailed")
          : copied
            ? tr("ui.common.copiedCheck")
            : "")}
    </p>
  {/if}
</div>
