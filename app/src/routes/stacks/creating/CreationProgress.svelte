<script lang="ts">
  import { creation } from "./creation-controller.svelte.js";
  import { formatPercent, getLocale, tr } from "#lib/i18n.svelte.js";
  import { NEW_SERVER_CREATION_HREF } from "#lib/server-links.js";
  import GroupedTaskList from "#lib/components/ui/GroupedTaskList.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { Info } from "@lucide/svelte";
  import { onMount } from "svelte";
  import { page } from "$app/state";
  import { operatorExperience } from "#lib/stores/operatorExperience.svelte.js";
  import CreationFailure from "./CreationFailure.svelte";

  interface Props {
    /** While the run works the list is a reel centred on the active phase. */
    focused?: boolean;
  }

  let { focused = false }: Props = $props();

  // A run that cannot be loaded restarts in the flow it belongs to: the
  // address still names the operation and the deployment.
  const restartHref = $derived.by(() => {
    const operation = page.url.searchParams.get("operation");
    const stack = page.url.searchParams.get("stack_id");
    if (stack && (operation === "add-server" || operation === "add-use-case")) {
      const flow = operation === "add-server" ? "servers" : "use-cases";
      return `/stacks/${encodeURIComponent(stack)}/${flow}/new`;
    }
    return NEW_SERVER_CREATION_HREF;
  });

  // The waiting and pairing cards carry their own status; the reel only
  // details ordinary running steps, or the failure inside the failed phase.
  let showStepDetail = $derived(
    focused &&
      !creation.hasFailed &&
      !creation.agentPairingWaiting &&
      !creation.waitingForManagedRuntime &&
      Boolean(creation.currentStepInfo || creation.currentStepMessage),
  );
  // The server writes its own notes in English. In another language the step's
  // title and description above already say the same; only the owner's part
  // count, which is translated, adds to them.
  let showStepStatus = $derived(
    Boolean(creation.currentStepMessage) &&
      (getLocale() === "en" || creation.ownerProgressShown),
  );
  let showFailure = $derived(focused && creation.hasFailed);

  // The onboarding answer decides how much of the machinery shows unasked:
  // a technical audience gets the "how it works" lines open, everyone else
  // keeps them behind the info buttons.
  onMount(() => void operatorExperience.load());
  let technical = $derived(
    operatorExperience.experience === "techie" ||
      operatorExperience.experience === "expert",
  );
  let stepTechOpen = $state<boolean | undefined>(undefined);
  let stepTechShown = $derived(stepTechOpen ?? technical);
</script>

{#snippet stepDetail()}
  {#if creation.currentStepInfo}
    <p class="text-sm font-medium text-foreground">
      {creation.currentStepInfo.title}
    </p>
    <p class="mt-1 text-sm leading-relaxed text-muted-foreground">
      {creation.currentStepInfo.description}
    </p>
  {/if}
  {#if showStepStatus}
    <div class="mt-3 rounded-lg border border-primary/20 bg-primary/10 px-3 py-2">
      <p class="text-xs font-medium text-primary">
        {tr("ui.stacksCreatingCreationRunStatus.currentStatus")}
      </p>
      <p class="mt-1 text-sm text-foreground">
        {creation.currentStepMessage}
      </p>
    </div>
  {/if}
  {#if creation.currentStepInfo?.detail}
    <!-- How it works is for people who ask; the lines above are enough to
         follow along. -->
    <button
      type="button"
      class="mt-3 inline-flex items-center gap-1.5 text-xs text-muted-foreground transition-colors hover:text-primary"
      aria-expanded={stepTechShown}
      data-testid="creation-step-info"
      onclick={() => (stepTechOpen = !stepTechShown)}
    >
      <Info size={14} strokeWidth={1.8} aria-hidden="true" />
      {tr("creation.technical.summary")}
    </button>
    {#if stepTechShown}
      <p class="mt-1 text-xs leading-relaxed text-muted-foreground">
        {creation.currentStepInfo.detail}
      </p>
    {/if}
  {/if}
{/snippet}

{#snippet failureDetail()}
  <CreationFailure part="help" />
{/snippet}

{#snippet failureActions()}
  <div class="mt-4">
    <CreationFailure part="actions" />
  </div>
{/snippet}

<!-- Progress card with the phase list -->
<div data-kx="plate" class="p-6">
  {#if creation.initError}
    <div class="mb-6">
      <ErrorCallout
        title={tr("ui.stacksCreatingCreationProgress.setupCannotContinue")}
        message={creation.initError}
        testId="init-error"
      />
      <a
        href={restartHref}
        class="mt-3 inline-block text-sm text-primary hover:text-primary/80 underline"
      >
        {tr("ui.stacksCreatingCreationProgress.backToSetupWizard")}
      </a>
    </div>
  {/if}

  {#if creation.connectionIssue}
    <!-- The browser lost the job, not the job itself: the run keeps
         going on the server and this page keeps checking. -->
    <div
      class="mb-6 rounded-xl border border-warning/30 bg-warning/5 p-4"
      data-testid="creation-connection-issue"
      role="status"
    >
      <p class="text-sm font-medium text-foreground">
        {creation.connectionIssue === "auth"
          ? tr("ui.stacksCreatingCreation-controller.sessionExpired")
          : tr("ui.stacksCreatingCreation-controller.connectionToServerLost")}
      </p>
      <p class="mt-1 text-xs text-muted-foreground">
        {creation.connectionIssue === "auth"
          ? tr("ui.stacksCreatingCreation-controller.yourSessionIsNoLonger")
          : tr(
              "ui.stacksCreatingCreation-controller.afterFailedAttemptsTheBackend",
              { MAX_POLL_ERRORS: creation.maxPollErrors },
            )}
      </p>
      <button
        type="button"
        data-kx="control"
        class="mt-3 inline-flex items-center rounded-lg px-3 py-1.5 text-sm font-medium"
        onclick={creation.reconnect}
        data-testid="creation-reconnect"
      >
        {tr("ui.stacksCreatingCreationProgress.checkAgain")}
      </button>
    </div>
  {/if}

  <!-- Progress bar -->
  <div class="mb-5">
    <div class="flex justify-between text-sm mb-2">
      <span class="flex items-center gap-2">
        <span class="text-muted-foreground" id="creation-progress-label"
          >{tr("ui.stacksCreatingCreationProgress.progress")}</span
        >
        {#if focused && creation.phaseCount > 0}
          <span class="text-muted-foreground/60" aria-hidden="true">·</span>
          <span class="text-muted-foreground"
            >{tr("ui.creationRun.stepOf", {
              step: creation.phaseStep,
              total: creation.phaseCount,
            })}</span
          >
        {/if}
      </span>
      <span class="text-primary font-mono" aria-hidden="true"
        >{formatPercent(creation.overallProgress)}</span
      >
    </div>
    <div
      class="h-2 bg-muted rounded-full overflow-hidden"
      role="progressbar"
      aria-labelledby="creation-progress-label"
      aria-valuemin="0"
      aria-valuemax="100"
      aria-valuenow={creation.overallProgress}
    >
      <div
        class="h-full bg-primary rounded-full transition-all duration-500 ease-out"
        style="width: {creation.overallProgress}%"
      ></div>
    </div>
  </div>

  <!-- Phase-grouped task list -->
  <GroupedTaskList
    tasks={creation.tasks}
    groupLabels={creation.groupLabels}
    timeline={creation.taskTimeline}
    now={creation.progressClock}
    {focused}
    {technical}
    activeDetail={showFailure
      ? failureDetail
      : showStepDetail
        ? stepDetail
        : undefined}
    footer={showFailure ? failureActions : undefined}
  />
  {#if creation.applianceReceipt}
    <p class="mt-4 text-sm text-muted-foreground" role="status">
      {tr("wizard.smartHome.applianceRetained")}
    </p>
  {/if}

  <!-- Footer hint for in-progress -->
  {#if !creation.isComplete && !creation.hasFailed && (creation.waitingForManagedRuntime || creation.agentPairingWaiting)}
    <p class="text-center text-muted-foreground text-xs mt-4">
      {#if creation.waitingForManagedRuntime}
        {tr("ui.stacksCreatingCreationProgress.theNextCheckIsScheduled")}
      {:else if creation.agentPairingWaiting}
        {tr("ui.stacksCreatingCreationProgress.thisPageChecksTheReal")}
      {/if}
    </p>
  {/if}
</div>
