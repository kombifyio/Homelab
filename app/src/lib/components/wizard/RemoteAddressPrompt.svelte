<script lang="ts">
  /**
   * The address question at Create: access from home and on the go needs a
   * base domain on any server but a kombify VPS, or the founding run is
   * refused. The person enters one (the Access step's own address field and
   * its prerequisites) or, where the kit allows it without a domain, keeps the
   * homelab at home on their own Wi-Fi.
   * Nothing is submitted until one of the two is chosen.
   */
  import { tr } from "#lib/i18n.svelte.js";
  import { usableBaseDomain } from "#lib/creation/frame.svelte.js";

  interface Props {
    /** The base domain entered so far, if any. */
    domain?: string;
    disabled?: boolean;
    /** False when the kit needs a domain even at home. */
    homeOnly?: boolean;
    /** The person chose their own domain: only the field is asked for. */
    chosen?: boolean;
    /** Opens the Server step: a connected server gets its address by itself. */
    onConnectServer?: () => void;
    onDomain: (domain: string) => void;
    onHomeOnly: () => void;
  }

  let {
    domain = "",
    disabled = false,
    homeOnly = true,
    chosen = false,
    onConnectServer,
    onDomain,
    onHomeOnly,
  }: Props = $props();

  let value = $state("");
  let primed = false;
  $effect(() => {
    if (primed) return;
    primed = true;
    value = domain;
  });
  const usable = $derived(usableBaseDomain(value));
</script>

<div
  class="rounded-lg border border-warning/30 bg-warning/10 p-4"
  role="alert"
  data-testid="wizard-address-prompt"
>
  <p class="font-medium text-foreground">
    {tr(chosen ? "wizard.access.address.custom" : "wizard.create.address.title")}
  </p>
  <p class="mt-1 text-sm text-muted-foreground">
    {tr(
      chosen
        ? "wizard.access.address.customBody"
        : onConnectServer
        ? "wizard.create.address.bodyConnect"
        : homeOnly
          ? "wizard.create.address.body"
          : "wizard.create.address.bodyDomain",
    )}
  </p>
  {#if onConnectServer}
    <button
      type="button"
      data-kx="control"
      data-variant="primary"
      class="mt-4 inline-flex items-center justify-center rounded-lg px-4 py-2 text-sm font-medium disabled:pointer-events-none disabled:opacity-50"
      {disabled}
      onclick={onConnectServer}
      data-testid="wizard-address-connect-server"
    >
      {tr("wizard.create.address.connectServer")}
    </button>
  {/if}

  <label class="mt-4 block text-sm" for="wizard-address-domain">
    <span class="font-medium text-foreground"
      >{tr("wizard.access.address.domainLabel")}</span
    >
    <input
      id="wizard-address-domain"
      class="mt-2 w-full max-w-md rounded-lg border border-border bg-input px-3 py-2 text-foreground outline-none focus:border-primary focus:ring-2 focus:ring-primary/30"
      type="text"
      inputmode="url"
      autocapitalize="none"
      spellcheck="false"
      autocomplete="off"
      placeholder={tr("wizard.access.address.domainPlaceholder")}
      bind:value
      {disabled}
      data-testid="wizard-address-domain"
      onkeydown={(event) => {
        if (event.key === "Enter" && usable) onDomain(usable);
      }}
    />
  </label>
  <p class="mt-3 text-xs text-muted-foreground">
    <strong class="text-foreground"
      >{tr("wizard.access.address.prerequisites")}</strong
    >
    {tr("wizard.access.address.prerequisitesBody")}
  </p>

  <div class="mt-4 flex flex-wrap items-center gap-2">
    <button
      type="button"
      data-kx="control"
      data-variant="primary"
      class="inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-4 py-2 text-sm font-medium disabled:pointer-events-none disabled:opacity-50"
      disabled={disabled || !usable}
      onclick={() => usable && onDomain(usable)}
      data-testid="wizard-address-use-domain"
    >
      {tr("wizard.create.address.useDomain")}
    </button>
    {#if homeOnly}
    <button
      type="button"
      data-kx="control"
      class="inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-3 py-1.5 text-sm font-medium disabled:pointer-events-none disabled:opacity-50"
      {disabled}
      onclick={onHomeOnly}
      data-testid="wizard-address-home-only"
    >
      {tr("wizard.create.address.useHome")}
    </button>
    {/if}
  </div>
</div>
