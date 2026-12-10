<script lang="ts">
  /**
   * The homelab's title: the saved Stack Identity, without a badge behind it.
   * A stack_identity.v2 record is one lockup (its own mark and wordmark, in
   * the colours the person chose in kombify Cloud), the same component Cloud's
   * home uses, so both show the identity alike. A v1 identity keeps the
   * character icon and the name in its text effect. Before an identity is
   * saved, the plain fallback text (owner direction 2026-09-26).
   */
  import {
    StackIdentityIcon,
    StackIdentityIntro,
    StackIdentityName,
  } from "@kombiverselabs/ui/identity";
  import type { StackIdentity } from "@kombiverselabs/ui/identity";
  import type { StackIdentityV2 } from "@kombiverselabs/design/stack-identity/v2";

  interface Props {
    identity: (StackIdentity & { v2?: StackIdentityV2 | null }) | null | undefined;
    fallback: string;
    class?: string;
    /** Type size of a v2 wordmark in px (Cloud's home: 26); its mark is half again as tall. */
    size?: number;
  }

  let { identity, fallback, class: className = "", size = 26 }: Props = $props();
  let saved = $derived(identity?.savedAt && identity.name?.trim() ? identity : null);
  let v2 = $derived(saved?.v2 ?? null);
</script>

{#if v2}
  <h1 class="min-w-0 text-foreground" data-testid="homelab-title" data-identity="v2">
    <StackIdentityIntro
      identity={v2}
      {size}
      markSize={Math.round(size * 1.5)}
      moment="open"
      class="max-w-full"
    />
  </h1>
{:else}
  <div class="flex min-w-0 items-center gap-3">
    {#if saved}
      <StackIdentityIcon identity={saved} size="md" class="shrink-0" />
    {/if}
    <h1 class="min-w-0 truncate {className}" data-testid="homelab-title">
      {#if saved}
        <StackIdentityName identity={saved} />
      {:else}
        {fallback}
      {/if}
    </h1>
  </div>
{/if}
