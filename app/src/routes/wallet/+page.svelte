<script lang="ts">
  /**
   * The Wallet address. Which store backs it is decided by the deployment
   * (`wallet_source` of `GET /api/v1/auth/mode`): hosted Homelab uses the
   * central kombify Wallet natively; a self-hosted install keeps its own local
   * secrets, which live in Settings › Homelab, so this address leads there and
   * keeps the part (`#access`, `#recovery`) it named. Nothing is shown until
   * the mode is known, so the wrong store is never asked for its items.
   */
  import { goto } from "$app/navigation";
  import { page } from "$app/state";
  import { tr } from "#lib/i18n.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { settingsTabHref } from "#lib/settings/tabs.js";
  import KombifyWalletPage from "#lib/kombify-wallet/components/KombifyWalletPage.svelte";

  const localSecrets = $derived(
    authStore.modeDetected && authStore.walletSource !== "kombify",
  );

  // Only a part the local secrets know rides along; anything else opens them.
  const PARTS = new Set(["#tools", "#access", "#recovery"]);

  $effect(() => {
    if (localSecrets) {
      const part = PARTS.has(page.url.hash) ? page.url.hash : "";
      void goto(`${settingsTabHref("secrets")}${part}`, { replace: true });
    }
  });
</script>

{#if authStore.modeDetected && authStore.walletSource === "kombify"}
  <KombifyWalletPage />
{:else}
  <div class="mx-auto w-full max-w-7xl px-4 py-6 md:px-6 md:py-8">
    <p role="status" class="text-muted-foreground text-sm">
      {tr("kwallet.loading")}
    </p>
  </div>
{/if}
