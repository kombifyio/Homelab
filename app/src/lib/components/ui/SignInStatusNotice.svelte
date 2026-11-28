<script lang="ts">
  /**
   * The sign-in status of the homelab's people, as one warning callout per
   * notice (live status not reporting, sign-in not ready yet). The Dashboard's
   * people panel and the Team page show the same callout, so the warning reads
   * the same wherever the people list appears.
   */
  import { AlertTriangle } from "@lucide/svelte";
  import { cn } from "#lib/utils.js";

  interface Props {
    notices: readonly string[];
    testId?: string;
    class?: string;
  }

  let { notices, testId = "people-notice", class: className = "" }: Props =
    $props();
</script>

{#each notices as notice (notice)}
  <div
    role="status"
    class={cn(
      "m-2 flex items-start gap-2 rounded-lg border border-warning/30 bg-warning/10 p-2.5 text-xs text-warning",
      className,
    )}
    data-testid={testId}
  >
    <AlertTriangle class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
    <p>{notice}</p>
  </div>
{/each}
