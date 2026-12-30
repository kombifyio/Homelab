<script lang="ts">
  import Button from "#lib/components/ui/Button.svelte";
  import { StatusState } from "@kombiverselabs/ui/states";
  import type { DashboardLinkLine } from "./types.js";

  interface Props {
    linkLines: DashboardLinkLine[];
    confirmStarting: string | null;
    confirmError: string | null;
    onConfirmAtHome: (deploymentId: string) => void;
  }

  let { linkLines, confirmStarting, confirmError, onConfirmAtHome }: Props =
    $props();
</script>

{#if linkLines.length > 0}
  <div class="mb-3 shrink-0" data-testid="homelab-link-status">
    {#each linkLines as line (line.id)}
      {#if line.action}
        <StatusState
          size="inline"
          kind={line.kind}
          title={line.title}
          description={line.description}
        >
          {#snippet actions()}
            <Button
              variant="secondary"
              size="sm"
              testId="homelab-confirm-at-home"
              disabled={confirmStarting !== null}
              onclick={() => onConfirmAtHome(line.deploymentId)}
            >
              {line.action}
            </Button>
          {/snippet}
        </StatusState>
      {:else}
        <StatusState
          size="inline"
          kind={line.kind}
          title={line.title}
          description={line.description}
        />
      {/if}
    {/each}
    {#if confirmError}
      <StatusState size="inline" kind="error" title={confirmError} />
    {/if}
  </div>
{/if}
