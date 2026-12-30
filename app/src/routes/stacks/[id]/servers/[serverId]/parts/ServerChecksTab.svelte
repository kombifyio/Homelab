<script lang="ts">
  import type { StackServerDetailsPayload } from "#lib/api/stacks.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { ListChecks } from "@lucide/svelte";
  import { formatStatus, statusKind } from "./server-detail-helpers.js";

  interface Props {
    checks: StackServerDetailsPayload["checks"];
  }

  let { checks }: Props = $props();
</script>

<!-- Boxless section (operator direction 2026-08-19) -->
<section>
  <div class="mb-4 flex items-center gap-2">
    <ListChecks class="h-5 w-5 text-warning" />
    <h2 class="text-lg font-semibold text-foreground">
      {tr("ui.stacksIdServersServerId.checks")}
    </h2>
  </div>
  {#if checks.length === 0}
    <EmptyState
      size="inline"
      title={tr("ui.stacksIdServersServerId.noPreCheckResultIs")}
    />
  {:else}
    <div class="space-y-3">
      {#each checks as check (check.id)}
        <div class="rounded-lg border border-border bg-background/40 p-3">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <p class="font-medium text-foreground">{check.check_type}</p>
            <span
              data-kx="status"
              data-status={statusKind(check.status)}
              class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
              >{formatStatus(check.status)}</span
            >
          </div>
          {#if check.message}
            <p class="mt-1 text-sm text-muted-foreground">
              {check.message}
            </p>
          {/if}
        </div>
      {/each}
    </div>
  {/if}
</section>
