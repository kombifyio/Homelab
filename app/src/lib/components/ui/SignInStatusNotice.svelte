<script lang="ts">
  import { AlertTriangle, Info } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { cn } from "#lib/utils.js";

  interface Props {
    notices: readonly string[];
    tone?: "neutral" | "warning";
    onRetry?: () => void;
    retrying?: boolean;
    testId?: string;
    class?: string;
  }

  let {
    notices,
    tone = "warning",
    onRetry,
    retrying = false,
    testId = "people-notice",
    class: className = "",
  }: Props = $props();
</script>

{#each notices as notice (notice)}
  <div
    role="status"
    class={cn(
      "m-2 flex items-start gap-2 rounded-lg border p-2.5 text-xs",
      tone === "neutral"
        ? "border-border bg-muted/30 text-muted-foreground"
        : "border-warning/30 bg-warning/10 text-warning",
      className,
    )}
    data-testid={testId}
  >
    {#if tone === "neutral"}
      <Info class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
    {:else}
      <AlertTriangle class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
    {/if}
    <p class="flex-1">{notice}</p>
    {#if onRetry}
      <button
        type="button"
        class="shrink-0 rounded px-1 font-medium underline underline-offset-2 hover:no-underline disabled:opacity-50"
        onclick={onRetry}
        disabled={retrying}>{tr("common.retry")}</button
      >
    {/if}
  </div>
{/each}
