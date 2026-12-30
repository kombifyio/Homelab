<script lang="ts">
  import GuidancePanel from "#lib/components/hub/GuidancePanel.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";
  import { tr } from "#lib/i18n.svelte.js";
  import type { ServerOutcome } from "#lib/support/server-outcome.js";
  import type { Snippet } from "svelte";
  import type { ReconnectOutcome } from "./types.js";

  interface Props {
    message: NodeMessage;
    operationsError: string | null;
    operationsUnavailableOutcome: ServerOutcome | null;
    homelabId: string | undefined;
    homelabTitle: string;
    retryingOperations: boolean;
    reconnectOutcome: ReconnectOutcome | null;
    decommissionError: string | null;
    onRetryOperations: () => void;
    retryButton: Snippet;
    reviewStartButton: Snippet;
  }

  let {
    message,
    operationsError,
    operationsUnavailableOutcome,
    homelabId,
    homelabTitle,
    retryingOperations,
    reconnectOutcome,
    decommissionError,
    onRetryOperations,
    retryButton,
    reviewStartButton,
  }: Props = $props();
</script>

{#if message.kind === "app-action-failed"}
  <p class="text-sm text-foreground/90" data-testid="app-action-failed">
    {message.summary}
  </p>
{:else if message.kind === "evidence-stale"}
  <div data-testid="operations-evidence-stale" class="space-y-1">
    <p class="text-sm text-foreground/90">
      {tr("ui.homelab.evidenceStaleBody")}
    </p>
    {#if operationsError}
      <details class="text-xs text-muted-foreground">
        <summary class="cursor-pointer select-none">
          {tr("errorCallout.details")}
        </summary>
        <p class="mt-1 font-mono break-words">{operationsError}</p>
      </details>
    {/if}
    {@render retryButton()}
  </div>
{:else if message.kind === "reconfirming"}
  <p
    class="text-sm text-foreground/90"
    data-testid="operations-evidence-reconfirming"
  >
    {tr("ui.homelab.reconfirming")}
  </p>
{:else if message.kind === "stale"}
  <div class="space-y-2" data-testid="stacks-stale-notice">
    <p class="text-sm text-foreground/90">
      {tr("ui.homelabDashboardPage.lastVerifiedStateRetainedThe")}
    </p>
    {@render retryButton()}
  </div>
{:else if message.kind === "operations-unavailable" && operationsUnavailableOutcome}
  <GuidancePanel
    outcome={operationsUnavailableOutcome}
    surface="stacks.hub"
    resourceId={homelabId}
    resourceName={homelabTitle}
    onRetry={onRetryOperations}
    retrying={retryingOperations}
  />
{:else if message.kind === "rollout-ready"}
  <div class="space-y-2" data-testid="stackkit-rollout-guidance">
    <p class="text-sm text-foreground/90">
      {tr("ui.homelab.reviewHint")}
    </p>
    {@render reviewStartButton()}
  </div>
{:else if message.kind === "reconnect-outcome" && reconnectOutcome}
  <p class="text-sm text-foreground/90" data-testid="reconnect-outcome">
    {reconnectOutcome.body}
  </p>
{:else if message.kind === "decommission-error"}
  <ErrorCallout message={decommissionError} />
{/if}
