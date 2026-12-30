<script lang="ts">
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import type { ReconnectOutcome } from "./types.js";

  interface Props {
    outcome: ReconnectOutcome | null;
  }

  let { outcome }: Props = $props();
</script>

{#if outcome}
  <div class="mt-4" data-testid="reconnect-outcome" data-tone={outcome.tone}>
    <ErrorCallout
      tone={outcome.tone}
      title={outcome.title}
      message={outcome.body}
    />
  </div>
{/if}
