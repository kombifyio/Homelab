<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import { Sparkles } from "@lucide/svelte";
  import ErrorAiHandoverButton from "#lib/components/support/ErrorAiHandoverButton.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import {
    ERROR_TROUBLESHOOTING,
    getTroubleshootingForError,
    looksLikeTechnicalFailureText,
  } from "#lib/wizard/provider-errors.js";
  import { creation } from "./creation-controller.svelte.js";

  interface Props {
    /**
     * The failure lives in the progress list instead of replacing it: the
     * help sits inside the failed phase, the actions under the list.
     */
    part: "help" | "actions";
  }

  let { part }: Props = $props();

  let copiedTechnicalDetails = $state(false);

  const headerIsTechnical = $derived(
    looksLikeTechnicalFailureText(creation.failedTask?.errorMessage),
  );

  // Classify only raw technical inputs (never an already-localized phase
  // title) so we never produce a title/body mismatch or re-classify translated
  // copy.
  const failureGuide = $derived.by(() => {
    const task = creation.failedTask;
    if (!task) return null;
    const raw = [
      headerIsTechnical ? task.errorMessage : "",
      task.errorDetails,
    ]
      .filter(Boolean)
      .join("\n");
    if (!raw) return null;
    return getTroubleshootingForError(raw);
  });

  // Always present plain-language summary text first; internal field paths and
  // machine error codes stay inside the collapsed technical details disclosure.
  // When the phase header already displays the plain-language title, show only
  // a matching explanation body (without repeating the header title).
  const humanSummary = $derived.by(() => {
    const task = creation.failedTask;
    if (!task) return null;
    const guide = failureGuide;
    const hasSpecificGuide =
      Boolean(guide) && guide !== ERROR_TROUBLESHOOTING.unknown_error;
    if (headerIsTechnical) {
      return {
        title:
          (hasSpecificGuide ? guide?.message : "") ||
          tr("ui.stacksCreatingCreationFailure.anErrorOccurred"),
        body: hasSpecificGuide ? (guide?.details ?? "") : "",
      };
    }
    if (
      hasSpecificGuide &&
      guide?.details &&
      (!task.errorMessage || guide.message === task.errorMessage)
    ) {
      return {
        title: task.errorMessage ? "" : guide.message,
        body: guide.details,
      };
    }
    return null;
  });

  async function copyTechnicalDetails() {
    if (!technicalDetailsText) return;
    if (technicalDetailsText === creation.failedTask?.errorDetails?.trim()) {
      await creation.copyErrorDetails();
      return;
    }
    try {
      await navigator.clipboard.writeText(technicalDetailsText);
      copiedTechnicalDetails = true;
      setTimeout(() => {
        copiedTechnicalDetails = false;
      }, 2000);
    } catch {
      // Clipboard may be unavailable; the <pre> remains selectable by keyboard.
    }
  }

  const copiedDetailsShown = $derived(
    copiedTechnicalDetails || creation.copiedErrorDetails,
  );

  const troubleshootingSteps = $derived.by(() => {
    const rawSteps = creation.failedTask?.troubleshooting ?? [];
    const cleanSteps = rawSteps.filter(
      (step) => !looksLikeTechnicalFailureText(step),
    );
    if (cleanSteps.length > 0 && cleanSteps.length === rawSteps.length) {
      return cleanSteps;
    }
    return (failureGuide?.steps ?? []).filter(
      (step) => !looksLikeTechnicalFailureText(step),
    );
  });

  const retryErrorMessage = $derived.by(() => {
    const raw = creation.retryError?.trim();
    if (!raw) return "";
    if (!looksLikeTechnicalFailureText(raw)) return raw;
    const guide = getTroubleshootingForError(raw);
    return guide !== ERROR_TROUBLESHOOTING.unknown_error
      ? `${guide.message}. ${guide.details}`
      : tr("creation.failure.cause.retryGeneric");
  });

  const technicalDetailsText = $derived.by(() => {
    const parts: string[] = [];
    const base = creation.failedTask?.errorDetails?.trim();
    if (base) parts.push(base);
    const rawRetry = creation.retryError?.trim();
    if (
      rawRetry &&
      looksLikeTechnicalFailureText(rawRetry) &&
      (!base || !base.includes(rawRetry))
    ) {
      parts.push(rawRetry);
    }
    return parts.join("\n\n");
  });
</script>


{#if part === "help"}
<div class="flex flex-col" data-testid="creation-failure">
{#if creation.firstSetupSentence}
  <p class="mb-4 text-sm text-foreground" data-testid="first-setup-refusal">
    {creation.firstSetupSentence}
  </p>
{/if}
{#each creation.dockerReceipts as receipt (receipt.key)}
  <div class="mb-4 text-sm text-foreground" data-testid="docker-receipt">
    <p>{receipt.sentence}</p>
    {#if receipt.added.length > 0}
      <!-- An engine brings many packages; the list must stay reachable by keyboard. -->
      <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
      <ul
        tabindex="0"
        aria-label={receipt.sentence}
        class="mt-1 max-h-48 list-disc overflow-y-auto ps-5 text-xs"
      >
        {#each receipt.added as entry (entry)}
          <li><code class="break-all">{entry}</code></li>
        {/each}
      </ul>
    {/if}
  </div>
{/each}
{#if humanSummary && !creation.modernFailureSentence && !creation.firstSetupSentence}
  <div
    class="bg-destructive/5 border border-destructive/20 rounded-xl p-4 mb-4"
    data-testid="creation-failure-summary"
  >
    {#if humanSummary.title}
      <p
        class="text-sm font-medium text-foreground"
        data-testid="creation-failure-summary-title"
      >
        {humanSummary.title}
      </p>
    {/if}
    {#if humanSummary.body}
      <p
        class="text-sm text-muted-foreground leading-relaxed {humanSummary.title ? 'mt-1.5' : ''}"
        data-testid="creation-failure-summary-body"
      >
        {humanSummary.body}
      </p>
    {/if}
  </div>
{/if}

{#if creation.postLeaseManagedCloudFailure && creation.lease}
  <div
    class="bg-primary/10 border border-primary/25 rounded-xl p-4 mb-4"
    data-testid="managed-lease-failure-summary"
  >
    <p class="text-sm font-medium text-foreground mb-2">
      {tr("ui.stacksCreatingCreationFailure.existingManagedVmLeaseReferenced")}
    </p>
    <p class="text-sm text-muted-foreground">
      {tr("ui.creationFailure.lease")} {creation.lease.id}{creation.lease.provider
        ? ` · ${creation.lease.provider}`
        : ""}{creation.lease.host || creation.lease.publicIp
        ? ` · ${creation.lease.host || creation.lease.publicIp}`
        : ""}
    </p>
    <p class="text-sm text-muted-foreground mt-2">
      {#if creation.stackKitArtifactOrRoutingFailure}
        {tr("ui.stacksCreatingCreationFailure.vpsProvisioningCompletedOnlyStackkit")}
      {:else}
        {tr("ui.stacksCreatingCreationFailure.theRolloutReachedTheExisting")}
      {/if}
      {tr("ui.stacksCreatingCreationFailure.theExactRetryEndpointValidates")}
    </p>
  </div>
{/if}

{#if creation.connectRemoteStackKitFailed}
  <div
    class="bg-primary/10 border border-primary/25 rounded-xl p-4 mb-4"
    data-testid="connect-remote-stackkit-failure-summary"
  >
    <p class="text-sm font-medium text-foreground mb-2">
      {tr("ui.stacksCreatingCreationFailure.nodeConnectionSucceeded")}
    </p>
    <p class="text-sm text-muted-foreground">
      {tr("ui.stacksCreatingCreationFailure.sshEnrollmentCompletedAndThe")}
    </p>
  </div>
{/if}

{#if creation.modernFailureSentence}
  <div
    class="bg-primary/10 border border-primary/25 rounded-xl p-4 mb-4"
    data-testid="modern-link-failure-summary"
  >
    <p class="text-sm font-medium text-foreground">
      {creation.modernFailureSentence}
    </p>
  </div>
{/if}

{#if retryErrorMessage}
  <ErrorCallout
    class="mb-4"
    message={retryErrorMessage}
    testId="creation-retry-error"
  />
{/if}

<!-- Intelligent troubleshooting from failed task -->
{#if creation.firstSetupSentence}
  <!-- The sentence above is the whole way on. -->
{:else if troubleshootingSteps.length > 0}
  <div
    class="mb-4"
    data-testid="creation-troubleshooting"
  >
    <p
      class="mb-2 text-sm font-medium text-foreground"
    >
      {tr("ui.stacksCreatingCreationFailure.whatYouCanDo")}
    </p>
    <ol
      class="text-sm text-foreground space-y-2 list-decimal list-inside"
    >
      {#each troubleshootingSteps as step (step)}
        <li class="leading-relaxed text-foreground/90">{step}</li>
      {/each}
    </ol>
  </div>
{:else}
  <!-- Fallback suggestions if no specific troubleshooting available -->
  <div class="mb-4">
    <p class="text-sm text-muted-foreground mb-3">
      {tr("ui.stacksCreatingCreationFailure.possibleSolutions")}
    </p>
    <ul class="text-sm text-foreground/80 space-y-2">
      <li class="flex items-start gap-2">
        <span class="text-primary">•</span>
        <span>{tr("ui.stacksCreatingCreationFailure.checkYourNetworkConnection")}</span>
      </li>
      {#if creation.failurePrimaryActionAvailable}
      <li class="flex items-start gap-2">
        <span class="text-primary">•</span>
        <span>{tr("creation.failure.tryAgain")}</span>
      </li>
      {/if}
      <li class="flex items-start gap-2">
        <span class="text-primary">•</span>
        <span>{tr("creation.failure.contactSupport")}</span>
      </li>
    </ul>
  </div>
{/if}
<!-- Raw diagnostics are for support: collapsed, with a copy button. -->
{#if technicalDetailsText}
<details
  class="rounded-lg border border-border/70 px-3 py-2"
  data-testid="creation-failure-technical-details"
>
  <summary
    class="cursor-pointer select-none text-xs font-medium text-muted-foreground"
  >
    {tr("creation.technical.summary")}
  </summary>
  <div class="mt-3 flex items-center justify-end gap-3">
    <button
      type="button"
      data-kx="control"
      class="inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-3 py-1.5 text-sm font-medium"
      data-testid="copy-error-details-button"
      onclick={copyTechnicalDetails}
    >
      {copiedDetailsShown
        ? tr("ui.common.copiedCheck")
        : tr("ui.stacksCreatingCreationFailure.copyErrorDetails")}
    </button>
  </div>
  <!-- A scrollable code block must be reachable by keyboard. -->
  <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
  <pre
    data-testid="error-details-text"
    tabindex="0"
    class="mt-3 max-h-48 overflow-x-auto overflow-y-auto whitespace-pre-wrap rounded border border-destructive/20 bg-background p-3 text-xs text-foreground">{technicalDetailsText}</pre>
  <p class="sr-only" role="status">
    {copiedDetailsShown ? tr("ui.common.copiedCheck") : ""}
  </p>
</details>
{/if}
</div>
{:else}
<!-- The retry on the existing server leads; the Companion handoff
     sits next to it; Operations stays a quiet way out. -->
<div class="flex flex-wrap items-center gap-2">
  {#if creation.failurePrimaryActionAvailable}
    <button
      onclick={creation.handleFailurePrimaryAction}
      disabled={creation.failurePrimaryActionDisabled}
      data-kx="control"
      data-variant="primary"
      class="inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-xl px-5 py-2.5 text-sm font-medium disabled:pointer-events-none disabled:opacity-50"
    >
      {creation.failurePrimaryActionLabel}
    </button>
  {/if}
  {#if creation.companionAvailable && creation.failedTask}
    <button
      onclick={creation.askCompanionAboutFailure}
      data-kx="control"
      data-testid="creation-failure-ask-companion"
      class="inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-xl px-5 py-2.5 text-sm font-medium"
    >
      <Sparkles class="h-4 w-4" aria-hidden="true" />
      {tr("ui.stacksCreatingCreationFailure.askCompanion")}
    </button>
  {:else if creation.failedTask}
    <!-- Embedded in kombify Cloud, Homelab Runtime's own Companion is not
         mounted: the host's Companion takes the failure instead. The
         button renders only where such a host exists. -->
    <ErrorAiHandoverButton
      context={creation.failureHandoverContext}
      class="mt-0"
    />
  {/if}
  <button
    onclick={creation.goToStack}
    class="inline-flex items-center justify-center whitespace-nowrap rounded-xl px-3 py-2.5 text-sm font-medium text-muted-foreground transition-colors hover:text-foreground"
  >
    {tr("ui.stacksCreatingCreationFailure.operations")}
  </button>
</div>
{/if}
