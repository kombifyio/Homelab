<script lang="ts">
  import { CircleAlert, ExternalLink, Lock } from "@lucide/svelte";
  import { page } from "$app/state";
  import { withAuthReturnTo } from "#lib/auth/login-experience.js";
  import SessionRenewalPanel from "#lib/components/SessionRenewalPanel.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import type { AddUseCasesRun } from "#lib/creation/add-use-cases.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";
  import type { ErrorAiHandoverContext } from "#lib/support/error-handover.js";

  interface Props {
    addRunNotice: AddUseCasesRun["notice"];
    chosenDeployment: string | undefined;
    isDeploying: boolean;
    validationStage: string;
    sessionRenewalRequired: boolean;
    deployError: string | null;
    deployErrorMessage: string | null;
    deployErrorSteps: string[];
    deployErrorTechnical: string | null;
    deployErrorRetryable: boolean;
    changeUnfinished: boolean;
    deployErrorHandover: ErrorAiHandoverContext | null;
    conflictStackId: string | null;
    showLoginHint: boolean;
    errorRegion?: HTMLDivElement;
    renewalRegion?: HTMLDivElement;
    onRenewed: () => Promise<void>;
    onRetryCreate: () => void;
    onOpenDashboard: () => void;
    onOpenConflictStack: () => void;
    onClearError: () => void;
  }

  let {
    addRunNotice,
    chosenDeployment,
    isDeploying,
    validationStage,
    sessionRenewalRequired,
    deployError,
    deployErrorMessage,
    deployErrorSteps,
    deployErrorTechnical,
    deployErrorRetryable,
    changeUnfinished,
    deployErrorHandover,
    conflictStackId,
    showLoginHint,
    errorRegion = $bindable(),
    renewalRegion = $bindable(),
    onRenewed,
    onRetryCreate,
    onOpenDashboard,
    onOpenConflictStack,
    onClearError,
  }: Props = $props();

  const currentUrl = $derived(page.shallow?.url ?? page.url);
  const loginHref = $derived(
    withAuthReturnTo("/login", `${currentUrl.pathname}${currentUrl.search}`),
  );
</script>

{#if addRunNotice && chosenDeployment}
  <ErrorCallout
    tone={addRunNotice.tone}
    title={addRunNotice.title}
    message={addRunNotice.body}
    details={addRunNotice.details ?? null}
    action={addRunNotice.action ?? null}
    testId="add-use-cases-notice"
  />
{/if}

{#if isDeploying && validationStage}
  <div
    class="flex items-center gap-3 rounded-lg border border-primary/30 bg-primary/10 p-4"
    role="status"
    data-testid="validation-progress"
  >
    <svg
      class="h-5 w-5 shrink-0 animate-spin text-primary"
      fill="none"
      viewBox="0 0 24 24"
      aria-hidden="true"
    >
      <circle
        class="opacity-25"
        cx="12"
        cy="12"
        r="10"
        stroke="currentColor"
        stroke-width="4"
      ></circle>
      <path
        class="opacity-75"
        fill="currentColor"
        d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4zm2 5.291A7.962 7.962 0 014 12H0c0 3.042 1.135 5.824 3 7.938l3-2.647z"
      ></path>
    </svg>
    <p class="font-medium text-foreground">{validationStage}</p>
  </div>
{/if}

{#if sessionRenewalRequired}
  <div
    bind:this={renewalRegion}
    tabindex="-1"
    class="scroll-mt-6 rounded-xl outline-none focus-visible:ring-2 focus-visible:ring-ring"
  >
    <SessionRenewalPanel {onRenewed} />
  </div>
{/if}

{#if deployError}
  <div
    bind:this={errorRegion}
    tabindex="-1"
    class="scroll-mt-6 rounded-xl outline-none focus-visible:ring-2 focus-visible:ring-ring"
    data-testid="deploy-error-region"
  >
    <ErrorCallout
      tone={showLoginHint ? "warning" : "error"}
      testId="deploy-error"
      aiHandoverContext={deployErrorHandover}
      onRetry={deployErrorRetryable ? onRetryCreate : null}
      retryLabel={tr("common.retry")}
      retrying={isDeploying}
    >
      {#if showLoginHint}
        <Lock class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      {:else}
        <CircleAlert class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      {/if}
      <div class="min-w-0 flex-1 space-y-2">
        <p class="font-semibold text-foreground">{deployError}</p>
        {#if deployErrorMessage}
          <p class="whitespace-pre-line break-words text-sm text-foreground/90">
            {deployErrorMessage}
          </p>
        {/if}
        {#if deployErrorSteps.length > 0}
          <div class="text-sm text-foreground/90">
            <p class="font-medium">{tr("ui.configFlow.nextSteps")}</p>
            <ul class="mt-1 list-disc space-y-0.5 ps-5">
              {#each deployErrorSteps as step (step)}
                <li>{step}</li>
              {/each}
            </ul>
          </div>
        {/if}
        {#if showLoginHint}
          <div class="rounded-lg border border-border bg-muted/50 p-3">
            <p class="mb-2 text-sm text-muted-foreground">
              {tr("ui.configFlow.defaultCredentials")}
            </p>
            <div class="space-y-1 font-mono text-xs">
              <p class="text-primary">admin@homelab.local</p>
              <p class="text-muted-foreground">
                {tr("ui.configurationFlow.useTheAdminPasswordConfigured")}
              </p>
            </div>
            <a
              href={loginHref}
              data-kx="control"
              data-variant="primary"
              class="mt-3 inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-3 py-1.5 text-sm font-medium"
            >
              {tr("ui.configFlow.continueSetup")}
            </a>
          </div>
        {/if}
        {#if deployErrorTechnical}
          <details
            class="text-xs text-muted-foreground"
            data-testid="deploy-error-details"
          >
            <summary class="cursor-pointer select-none">
              {tr("wizard.error.technicalDetails")}
            </summary>
            <p
              class="mt-1 whitespace-pre-line break-words font-mono text-foreground/80"
            >
              {deployErrorTechnical}
            </p>
          </details>
        {/if}
        <div class="flex flex-wrap items-center gap-3">
          {#if changeUnfinished}
            <Button variant="secondary" onclick={onOpenDashboard}>
              <ExternalLink class="h-4 w-4" aria-hidden="true" />
              {tr("modernChange.unfinished.open")}
            </Button>
          {/if}
          {#if conflictStackId}
            <Button variant="secondary" onclick={onOpenConflictStack}>
              <ExternalLink class="h-4 w-4" aria-hidden="true" />
              {tr("ui.configFlow.openExisting")}
            </Button>
          {/if}
          <button
            type="button"
            class="text-sm text-muted-foreground underline underline-offset-2 hover:text-foreground"
            onclick={onClearError}
          >
            {tr("ui.common.dismiss")}
          </button>
        </div>
      </div>
    </ErrorCallout>
  </div>
{/if}
