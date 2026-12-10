<script lang="ts">
  /**
   * The Wallet address. Which store backs it is decided by the deployment
   * (`wallet_source` of `GET /api/v1/auth/mode`). Hosted Homelab has no Vault
   * page of its own: the kombify Vault is Cloud's
   * (PLATFORM-ARCHITECTURE-TARGET.md), so this address replaces itself with
   * it. A self-hosted install keeps its own local secrets, which live in
   * Settings › Homelab, so this address leads there and keeps the part
   * (`#access`, `#recovery`) it named. Nothing moves until the mode is known.
   */
  import { goto } from "$app/navigation";
  import { page } from "$app/state";
  import { tr } from "#lib/i18n.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { settingsTabHref } from "#lib/settings/tabs.js";
  import { cloudVaultHref } from "#lib/cloud-links.js";

  const hostedVault = $derived(
    authStore.modeDetected && authStore.walletSource === "kombify",
  );
  // Only the deployment's `https:` Cloud origin (or the public portal) is
  // ever the target; `cloudVaultHref` enforces that.
  const vaultHref = $derived(hostedVault ? cloudVaultHref() : null);

  // Only a part the local secrets know rides along; anything else opens them.
  const PARTS = new Set(["#tools", "#access", "#recovery"]);

  $effect(() => {
    if (!authStore.modeDetected) return;
    if (vaultHref) {
      window.location.replace(vaultHref);
      return;
    }
    const part = PARTS.has(page.url.hash) ? page.url.hash : "";
    void goto(`${settingsTabHref("secrets")}${part}`, { replace: true });
  });
</script>

<div class="mx-auto w-full max-w-7xl px-4 py-6 md:px-6 md:py-8">
  {#if vaultHref}
    <!-- Shown only if the browser keeps the page (a blocked navigation). -->
    <a
      href={vaultHref}
      rel="noopener noreferrer"
      class="text-primary text-sm underline"
      data-testid="wallet-cloud-vault-link"
    >
      {tr("kwallet.picker.open_wallet")}
    </a>
  {:else}
    <p role="status" class="text-muted-foreground text-sm">
      {tr("common.loading")}
    </p>
  {/if}
</div>
