<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import { Sparkles } from "@lucide/svelte";
  import { onDestroy, onMount } from "svelte";
  import { cn } from "#lib/utils.js";
  import {
    AI_HANDOVER_SCHEMA,
    SUPPORT_AGENT_ID,
    errorHandoverForTransport,
    type ErrorAiHandoverContext,
  } from "#lib/support/error-handover.js";
  import {
    aiErrorHandoverAvailable,
    cancelAiErrorHandoverUpdates,
    requestAiErrorHandover,
    type AiErrorHandoverRequest,
    type AiErrorHandoverUpdate,
  } from "#lib/stores/postMessageBridge.js";

  interface Props {
    context?: ErrorAiHandoverContext | null;
    class?: string;
  }

  let { context = null, class: className = "" }: Props = $props();
  let handoverState = $state<
    "idle" | "connecting" | "accepted" | "ready" | "failed" | "standalone"
  >("idle");
  let handoverFailure = $state("");
  let handoverAttempt = 0;
  let cancelActiveHandover: () => void = () => undefined;
  let previousContext = $state<ErrorAiHandoverContext | null>(null);

  $effect(() => {
    if (context === previousContext) return;
    cancelActiveHandover();
    cancelActiveHandover = () => undefined;
    previousContext = context;
    handoverAttempt += 1;
    handoverState = "idle";
    handoverFailure = "";
  });

  function askKombifyAI() {
    if (!context) return;

    const attempt = ++handoverAttempt;
    handoverFailure = "";
    const prompt = tr("ui.aiHandover.diagnosePrompt");
    const errorContext = errorHandoverForTransport(
      context,
      tr("ui.homelabBrandLogo.kombifyHomelab"),
      prompt,
    );
    const request: AiErrorHandoverRequest = {
      schema: AI_HANDOVER_SCHEMA,
      targetPanelMode: "support",
      agentId: SUPPORT_AGENT_ID,
      prompt,
      errorContext: { ...errorContext },
    };
    const handleUpdate = (update: AiErrorHandoverUpdate) => {
      if (attempt !== handoverAttempt) return;
      if (update.status === "accepted") {
        handoverState = "accepted";
      } else if (update.status === "session-ready") {
        handoverState = "ready";
      } else {
        handoverFailure = update.error.message;
        handoverState = "failed";
      }
    };
    cancelActiveHandover();
    const sentToParent = requestAiErrorHandover(request, handleUpdate);
    cancelActiveHandover = sentToParent
      ? () => cancelAiErrorHandoverUpdates(request, handleUpdate)
      : () => undefined;

    handoverState = sentToParent ? "connecting" : "standalone";
  }

  // The action is only offered where it can be delivered: inside the kombify
  // Cloud shell. Standalone it used to render a button whose only effect was a
  // hint that it does not work here.
  let handoverReachable = $state(false);
  onMount(() => {
    handoverReachable = aiErrorHandoverAvailable();
  });

  onDestroy(() => cancelActiveHandover());
</script>

{#if context && handoverReachable}
  <div class={cn("mt-3 flex flex-wrap items-center gap-2", className)}>
    <button
      type="button"
      onclick={askKombifyAI}
      disabled={handoverState === "connecting" ||
        handoverState === "accepted" ||
        handoverState === "ready"}
      aria-busy={handoverState === "connecting" || handoverState === "accepted"}
      class="inline-flex min-h-9 items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-1.5 text-sm font-medium text-destructive transition-colors hover:bg-destructive/20 focus:outline-none focus:ring-2 focus:ring-destructive/50 disabled:cursor-not-allowed disabled:opacity-60"
      data-testid="ask-kombify-ai-error"
    >
      <Sparkles class="h-4 w-4 shrink-0" aria-hidden="true" />
      <span>{tr("ui.aiHandover.ask")}</span>
    </button>
    {#if handoverState === "connecting"}
      <span class="text-xs text-destructive/80" role="status" aria-live="polite">
        {tr("ui.aiHandover.connecting")}
      </span>
    {:else if handoverState === "accepted"}
      <span class="text-xs text-destructive/80" role="status" aria-live="polite">
        {tr("ui.aiHandover.preparing")}
      </span>
    {:else if handoverState === "ready"}
      <span class="text-xs text-destructive/80" role="status" aria-live="polite">
        {tr("ui.aiHandover.opened")}
      </span>
    {:else if handoverState === "failed"}
      <span class="text-xs text-destructive/80" role="alert">
        {tr("ui.aiHandover.couldNotOpen", { error: handoverFailure })}
      </span>
    {:else if handoverState === "standalone"}
      <span class="text-xs text-destructive/80">
        {tr("ui.aiHandover.cloudOnly")}
      </span>
    {/if}
  </div>
{/if}
