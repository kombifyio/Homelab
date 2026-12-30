<script lang="ts">
  import type { WizardFieldState } from "#lib/wizard/validation-context.js";

  let { field, message }: { field: WizardFieldState; message?: string } =
    $props();
</script>

{#if field.invalid}
  <p
    id={field.errorId}
    data-testid={field.errorId}
    role="alert"
    tabindex="-1"
    class="my-2 text-sm font-medium text-destructive focus-visible:outline-2 focus-visible:outline-ring"
  >
    {message ?? field.message}
  </p>
{/if}
