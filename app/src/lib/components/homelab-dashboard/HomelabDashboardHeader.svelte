<script lang="ts">
  import ClientDownloadMenu from "#lib/components/app-shell/ClientDownloadMenu.svelte";
  import HomelabTitle from "#lib/components/dashboard/HomelabTitle.svelte";
  import { dashboardGreeting } from "#lib/dashboard/greeting.js";
  import type { StackIdentity } from "#lib/stores/stackIdentity.js";
  import type { Snippet } from "svelte";

  interface Props {
    hasServerInventory: boolean;
    identity: StackIdentity | null;
    homelabTitle: string;
    actions: Snippet;
  }

  let { hasServerInventory, identity, homelabTitle, actions }: Props = $props();
</script>

<div
  class={hasServerInventory ? "mb-3 shrink-0" : "mb-6"}
  data-testid="homelab-header"
>
  <!-- The Stack Identity header as on Cloud's home: the greeting over the
       homelab's name, with its character or its v2 lockup at Cloud's
       size. No second badge beside the actions. -->
  <header
    class="flex flex-wrap items-center justify-between gap-x-4 gap-y-3 py-5"
  >
    <div class="min-w-0">
      <p
        class="truncate text-sm text-muted-foreground"
        data-testid="homelab-greeting"
      >
        {dashboardGreeting()}
      </p>
      <HomelabTitle
        {identity}
        fallback={homelabTitle}
        class="text-2xl leading-tight font-semibold text-foreground sm:text-[30px]"
      />
    </div>
    <div class="ms-auto flex flex-wrap items-center gap-2">
      {@render actions()}
      <ClientDownloadMenu />
    </div>
  </header>
</div>
