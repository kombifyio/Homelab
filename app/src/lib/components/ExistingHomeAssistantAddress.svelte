<!--
  Connecting a Home Assistant by its address, for one no search can find. The
  person names everything and starts it: nothing is guessed, scanned or sent
  before that. The access token is chosen from the kombify Vault and never
  typed, shown or kept here. The connection is read-only.
-->
<script lang="ts">
  import { onMount } from "svelte";
  import { addressErrorText } from "#lib/adoption/existing-errors.js";
  import { fetchApi } from "#lib/api/client.js";
  import {
    creationPath,
    recheckPageAccount,
  } from "#lib/auth/account-change.svelte.js";
  import {
    isCurrentCanonicalServer,
    listCanonicalServers,
    type CanonicalServer,
  } from "#lib/api/registry.js";
  import { getWalletItems, type WalletItem } from "#lib/api/wallet.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import HomeChangeNote from "#lib/components/plan/HomeChangeNote.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { homeChangesRefused } from "#lib/stores/features.js";

  let {
    stack = "",
    onLinked,
  }: {
    /** Only servers of this homelab; empty offers every own homelab. */
    stack?: string;
    onLinked: () => void;
  } = $props();

  const uid = $props.id();
  const FIELD =
    "w-full rounded-lg border border-border bg-background px-3 py-2";

  let open = $state(false);
  let ready = $state(false);
  let busy = $state(false);
  let error = $state("");
  let unread = $state(false);
  let done = $state<"linked" | "known" | "">("");
  let servers = $state<CanonicalServer[]>([]);
  let tokens = $state<WalletItem[]>([]);
  let nodeId = $state("");
  let url = $state("");
  let method = $state("");
  let tokenItem = $state("");

  const hosted = $derived(authStore.deploymentMode === "saas");
  const server = $derived(servers.find((item) => item.node_id === nodeId));
  const complete = $derived(
    Boolean(server?.kit_deployment_id && url.trim() && method && tokenItem),
  );

  async function load() {
    open = true;
    if (hosted || $homeChangesRefused) return;
    busy = true;
    error = "";
    unread = false;
    try {
      const [own, items] = await Promise.all([
        listCanonicalServers(stack || undefined),
        getWalletItems(),
      ]);
      servers = own.filter(
        (item) =>
          isCurrentCanonicalServer(item) &&
          Boolean(item.kit_deployment_id) &&
          (!stack || item.kit_deployment_id === stack),
      );
      tokens = items.filter(
        (item) => item.kind === "api_key" || item.kind === "oauth_token",
      );
      ready = true;
    } catch (cause) {
      error = addressErrorText(cause);
      unread = true;
    } finally {
      busy = false;
    }
  }

  async function connect(event: SubmitEvent) {
    event.preventDefault();
    if (!server || !complete || busy) return;
    busy = true;
    error = "";
    unread = false;
    done = "";
    try {
      await recheckPageAccount("decision");
      const { data: answer } = await fetchApi<{ existing?: boolean }>(
        creationPath("/api/v1/registry/services/home-assistant/import"),
        {
          method: "POST",
          once: true,
          body: JSON.stringify({
            stack_id: server.kit_deployment_id,
            server_id: server.node_id,
            url: url.trim(),
            token_wallet_item_id: tokenItem,
            installation_method: method,
          }),
        },
      );
      done = answer.existing ? "known" : "linked";
      onLinked();
    } catch (cause) {
      error = addressErrorText(cause);
    } finally {
      busy = false;
    }
  }

  onMount(() => {
    if (window.location.hash === "#address") void load();
  });
</script>

<svelte:window
  onhashchange={() => {
    if (!open && window.location.hash === "#address") void load();
  }}
/>

<section
  id="address"
  class="mt-8 scroll-mt-20 space-y-3 text-sm"
  aria-labelledby={`${uid}-title`}
  data-testid="existing-address"
>
  <h2 id={`${uid}-title`} class="text-lg font-semibold">
    {tr("ui.existingHomeAssistant.address.title")}
  </h2>
  <p class="text-muted-foreground">
    {tr("ui.existingHomeAssistant.address.intro")}
  </p>

  {#if !open}
    <Button
      variant="secondary"
      onclick={() => void load()}
      testId="existing-address-open"
      >{tr("ui.existingHomeAssistant.address.open")}</Button
    >
  {:else if $homeChangesRefused}
    <HomeChangeNote />
  {:else if hosted}
    <p data-testid="existing-address-hosted">
      {tr("ui.existingHomeAssistant.address.hosted")}
    </p>
    <a class="text-primary hover:underline" href="/servers/connect"
      >{tr("ui.existingHomeAssistant.connect")}</a
    >
  {:else if !ready}
    {#if !error}<LoadingNote label={tr("ui.login.loading")} />{/if}
  {:else if servers.length === 0}
    <p data-testid="existing-address-no-server">
      {tr("ui.existingHomeAssistant.address.noServer")}
    </p>
  {:else}
    <form
      class="space-y-4 rounded-xl border border-border bg-card p-5"
      onsubmit={connect}
      data-testid="existing-address-form"
    >
      <fieldset class="grid gap-4 sm:grid-cols-2" disabled={busy}>
        <label class="space-y-1.5 sm:col-span-2">
          <span class="block font-medium"
            >{tr("ui.existingHomeAssistant.address.url")}</span
          >
          <input
            class={FIELD}
            type="url"
            dir="ltr"
            autocomplete="off"
            required
            placeholder="http://192.168.1.20:8123"
            bind:value={url}
            data-testid="existing-address-url"
          />
        </label>
        <label class="space-y-1.5">
          <span class="block font-medium"
            >{tr("ui.existingHomeAssistant.address.type")}</span
          >
          <select
            class={FIELD}
            required
            bind:value={method}
            data-testid="existing-address-type"
          >
            <option value="" disabled
              >{tr("ui.existingHomeAssistant.address.choose")}</option
            >
            <option value="haos"
              >{tr("ui.services.adoptionDraft.type.haos")}</option
            >
            <option value="container"
              >{tr("ui.services.adoptionDraft.type.container")}</option
            >
          </select>
          <span class="block text-muted-foreground"
            >{tr("ui.existingHomeAssistant.address.typeNote")}</span
          >
        </label>
        <label class="space-y-1.5">
          <span class="block font-medium"
            >{tr("ui.existingHomeAssistant.address.server")}</span
          >
          <select
            class={FIELD}
            required
            bind:value={nodeId}
            data-testid="existing-address-server"
          >
            <option value="" disabled
              >{tr("ui.existingHomeAssistant.address.choose")}</option
            >
            {#each servers as item (item.node_id)}<option value={item.node_id}
                >{item.name}</option
              >{/each}
          </select>
          <span class="block text-muted-foreground"
            >{tr("ui.existingHomeAssistant.address.serverNote")}</span
          >
        </label>
        <div class="space-y-1.5 sm:col-span-2">
          <label class="block font-medium" for={`${uid}-token`}
            >{tr("ui.existingHomeAssistant.address.token")}</label
          >
          <select
            id={`${uid}-token`}
            class={FIELD}
            required
            bind:value={tokenItem}
            aria-describedby={`${uid}-token-note`}
            data-testid="existing-address-token"
          >
            <option value="" disabled
              >{tr(
                tokens.length > 0
                  ? "ui.existingHomeAssistant.address.choose"
                  : "ui.existingHomeAssistant.address.noToken",
              )}</option
            >
            {#each tokens as item (item.id)}<option value={item.id}
                >{[item.name, item.url].filter(Boolean).join(" · ")}</option
              >{/each}
          </select>
          <p id={`${uid}-token-note`} class="text-muted-foreground">
            {tr("ui.existingHomeAssistant.address.tokenNote")}
          </p>
          <div class="flex flex-wrap items-center gap-3">
            <a
              class="text-primary hover:underline"
              href="/wallet"
              target="_blank"
              rel="noopener">{tr("kwallet.picker.open_wallet")}</a
            >
            <Button variant="ghost" size="sm" onclick={() => void load()}
              >{tr("ui.existingHomeAssistant.address.reload")}</Button
            >
          </div>
        </div>
      </fieldset>
      <Button
        type="submit"
        variant="primary"
        disabled={!complete || busy}
        testId="existing-address-submit"
        >{tr("ui.existingHomeAssistant.address.submit")}</Button
      >
    </form>
  {/if}

  {#if error}
    <ErrorCallout
      testId="existing-address-error"
      message={error}
      onRetry={unread ? () => void load() : null}
      retryLabel={tr("ui.login.tryAgain")}
    />
  {/if}
  <div role="status">
    {#if done}<p data-testid="existing-address-done">
        {tr(
          done === "linked"
            ? "ui.existingHomeAssistant.address.linked"
            : "ui.existingHomeAssistant.address.known",
        )}
      </p>{/if}
  </div>
</section>
