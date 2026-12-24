<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import GuidedNextSteps from "#lib/components/hub/GuidedNextSteps.svelte";
  import {
    resolveGuidance,
    toAiHandoverContext,
    type ServerOutcome,
    type ServerOutcomeStatus,
    type GuidanceStep,
  } from "#lib/support/server-outcome.js";
  import { cn } from "#lib/utils.js";

  interface Props {
    outcome: ServerOutcome;
    surface: string;
    resourceId?: string;
    resourceName?: string;
    route?: string;
    onRetry?: () => void;
    retrying?: boolean;
    onStepAction?: (step: GuidanceStep) => void;
    compact?: boolean;
    class?: string;
  }

  let {
    outcome,
    surface,
    resourceId,
    resourceName,
    route,
    onRetry,
    retrying = false,
    onStepAction,
    compact = false,
    class: className = "",
  }: Props = $props();

  const toneByStatus: Record<
    ServerOutcomeStatus,
    "error" | "warning" | "info" | "success"
  > = {
    available: "success",
    disabled: "warning",
    blocked: "warning",
    degraded: "warning",
    pending: "info",
    failed: "error",
  };

  const tone = $derived(toneByStatus[outcome.status] ?? "error");
  const guidance = $derived(resolveGuidance(outcome));
  const aiHandoverContext = $derived(
    toAiHandoverContext(outcome, { surface, resourceId, resourceName, route }),
  );
  // Never offer retry for a non-retryable outcome or without an exact host
  // action (FEATURE-ENTITLEMENT-UX §3). A visible no-op retry is worse than no
  // retry because it falsely claims the surface owns recovery.
  const steps = $derived(
    outcome.retryable && onRetry
      ? guidance.nextSteps
      : guidance.nextSteps.filter((step) => step.kind !== "retry"),
  );
  // A failed job without a reason code hands over its raw error here. That text
  // belongs to the technical details, not under the explanation.
  const metaBits = $derived(
    [
      outcome.reasonCode && !/\s/.test(outcome.reasonCode)
        ? `reason: ${outcome.reasonCode}`
        : "",
      outcome.requestId ? `request: ${outcome.requestId}` : "",
    ].filter(Boolean),
  );

  function handleStepAction(step: GuidanceStep) {
    if (step.kind === "retry") {
      if (!retrying) onRetry?.();
      return;
    }
    onStepAction?.(step);
  }
</script>

<ErrorCallout
  {tone}
  {aiHandoverContext}
  class={cn(compact ? "text-sm" : "", className)}
>
  <div
    class="space-y-1"
    data-testid="guidance-panel"
    data-status={outcome.status}
  >
    {#if guidance.title}
      <p class="font-semibold text-foreground">{guidance.title}</p>
    {/if}
    {#if guidance.body}
      <p class="text-sm text-foreground/90">{guidance.body}</p>
    {/if}
    {#if steps.length > 0}
      <GuidedNextSteps {steps} onAction={handleStepAction} />
    {/if}
    {#if metaBits.length > 0}
      <p class="mt-2 font-mono text-xs text-muted-foreground">
        {metaBits.join("  ·  ")}
      </p>
    {/if}
    {#if retrying}
      <p class="text-xs text-muted-foreground">{tr("ui.guidance.retrying")}</p>
    {/if}
  </div>
</ErrorCallout>
