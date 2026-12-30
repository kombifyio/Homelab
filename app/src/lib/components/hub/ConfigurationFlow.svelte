<script lang="ts">
  import { untrack } from "svelte";
  import { goto as svelteGoto } from "$app/navigation";
  import { page } from "$app/state";
  import type { OperatorSelfDisclosure } from "#lib/api/operatorProfile.js";
  import HomeChangeNote from "#lib/components/plan/HomeChangeNote.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import CreationPageFrame from "#lib/components/wizard/CreationPageFrame.svelte";
  import { AddUseCasesRun } from "#lib/creation/add-use-cases.svelte.js";
  import {
    CREATION_PROCESSES,
    focusedOnUseCase,
    withServerChoice,
  } from "#lib/creation/core/index.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { MANAGED_SETUP_CONTINUATION } from "#lib/server-links.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { loadFeatures } from "#lib/stores/features.js";
  import { clearWizardDraft } from "#lib/wizard/draft-storage.js";
  import type { StackConfig } from "#lib/wizard/index.js";
  import SelfDisclosureReview from "./SelfDisclosureReview.svelte";
  import UseCasesAddedResult from "./UseCasesAddedResult.svelte";
  import DeployFeedbackNotice from "./configuration-flow/DeployFeedbackNotice.svelte";
  import { createCreationSubmitController } from "./configuration-flow/creation-submit-controller.svelte.js";
  import { buildDraftKey } from "./configuration-flow/flow-helpers.js";
  import { createSelfDisclosureController } from "./configuration-flow/self-disclosure-controller.svelte.js";
  import { createServerSelectionController } from "./configuration-flow/server-selection.svelte.js";

  interface Props {
    /** Remove page-owned spacing/title so the host can mount the full flow. */
    embedded?: boolean;
    /** Host-owned navigation keeps the flow usable in a panel or modal shell. */
    onNavigate?: (href: string) => void | Promise<void>;
    /** Ephemeral creation intent selected by the caller, without profile storage. */
    initialConfig?: StackConfig;
    /** Separate a caller-owned creation draft from the normal creation draft. */
    draftScope?: string;
    /** Already enrolled canonical server selected for its first StackKit. */
    existingServerId?: string;
    /** Voluntary answers a link handed over (the kombify Cloud capture surface). */
    selfDisclosure?: OperatorSelfDisclosure | null;
    /** Called once the handed-over answers were stored, discarded or given up on. */
    onSelfDisclosureSettled?: () => void;
    /**
     * Offer the person's existing servers on the Server step. A server that
     * runs a StackKit takes the use cases through it; one without gets its
     * first StackKit; otherwise a new server is set up.
     */
    chooseServer?: boolean;
    /** The server the person started from, chosen first when it can be used. */
    preferredServerId?: string;
    /**
     * The one use case the person opened the creation for (a use case on the
     * dashboard): the server comes first, then that use case alone.
     */
    focusGoal?: string;
  }

  let {
    embedded = false,
    onNavigate,
    initialConfig,
    draftScope,
    existingServerId,
    selfDisclosure = null,
    onSelfDisclosureSettled,
    chooseServer = false,
    preferredServerId = "",
    focusGoal = "",
  }: Props = $props();

  const serverSelection = createServerSelectionController({
    chooseServer: untrack(() => chooseServer),
    getPreferredServerId: () => preferredServerId,
  });

  $effect(() => {
    serverSelection.syncOnAuthReady();
  });

  // Use cases for a server that runs a StackKit go through that StackKit.
  const addRun = new AddUseCasesRun();
  // One draft per process and target, the same in every frame: the module
  // that places use cases on a server and the page it continues on
  // (`/use-cases/new?server=`) both name that server.
  const draftServer = $derived(
    existingServerId || (chooseServer ? preferredServerId : ""),
  );
  const draftKey = $derived(buildDraftKey(draftScope, draftServer, focusGoal));
  // An accepted run ends the draft.
  $effect(() => {
    if (addRun.result) void clearWizardDraft(untrack(() => draftKey));
  });

  const disclosure = createSelfDisclosureController({
    handedOver: untrack(() => selfDisclosure),
    onSettled: () => onSelfDisclosureSettled?.(),
    getInitialConfig: () => initialConfig,
    getFocusGoal: () => focusGoal,
    getChooseServer: () => chooseServer,
  });

  $effect(() => {
    disclosure.syncSavedDecisions();
  });

  async function navigate(href: string) {
    if (onNavigate) {
      await onNavigate(href);
      return;
    }
    await svelteGoto(href);
  }

  let isHydrated = $state(false);
  let readinessStarted = false;
  $effect(() => {
    if (
      readinessStarted ||
      authStore.loading ||
      !authStore.modeDetected ||
      !authStore.isAuthenticated
    ) {
      return;
    }
    readinessStarted = true;
    void loadFeatures().finally(() => {
      isHydrated = true;
    });
  });

  const baseProcess = $derived(
    serverSelection.chosenDeployment
      ? withServerChoice(CREATION_PROCESSES["add-use-case"])
      : serverSelection.joinTarget
        ? withServerChoice(CREATION_PROCESSES["join-on-server"])
        : serverSelection.chosenServer
          ? withServerChoice(CREATION_PROCESSES["place-on-server"])
          : existingServerId
            ? CREATION_PROCESSES["place-on-server"]
            : CREATION_PROCESSES.stack,
  );
  // Keep the server-first order after the step consumes the one-shot return.
  const managedReturn = untrack(
    () =>
      serverSelection.newServerChosen &&
      page.url.searchParams.get("continue_intent") ===
        MANAGED_SETUP_CONTINUATION,
  );
  const process = $derived(
    (focusGoal && baseProcess.key !== "stack") || managedReturn
      ? focusedOnUseCase(baseProcess, focusGoal)
      : baseProcess,
  );
  const targetServerId = $derived(
    serverSelection.chosenServer && !serverSelection.chosenDeployment
      ? serverSelection.chosenServer.id
      : existingServerId,
  );
  // The attempt a refusal ends: a join's key belongs to its deployment.
  const attemptTarget = $derived(
    serverSelection.joinTarget
      ? {
          stackId: serverSelection.joinTarget,
          existingServerId: targetServerId,
        }
      : {},
  );

  const submitController = createCreationSubmitController({
    addRun,
    navigate,
    getProcess: () => process,
    getTargetServerId: () => targetServerId,
    getAttemptTarget: () => attemptTarget,
    getChosenDeployment: () => serverSelection.chosenDeployment,
    getDeploymentNames: () => serverSelection.deploymentNames,
    getJoinTarget: () => serverSelection.joinTarget,
    getJoinTargets: () => serverSelection.joinTargets,
  });
</script>

<div
  class={embedded
    ? "flex min-h-0 w-full min-w-0 flex-1 flex-col overflow-x-hidden px-5 pt-3 pb-1"
    : "w-full min-w-0 overflow-x-hidden px-3 py-6 sm:px-6 lg:p-8"}
  data-flow="configuration"
  data-presentation={embedded ? "embedded" : "page"}
>
  {#if isHydrated}
    <span class="hidden" aria-hidden="true" data-testid="hydrated"></span>
  {/if}

  {#if disclosure.reviewSelfDisclosure && disclosure.handedOver}
    <SelfDisclosureReview
      disclosure={disclosure.handedOver}
      onuse={(notes) => disclosure.useHandedOver(notes)}
      ondiscard={() => disclosure.discardHandedOver()}
    />
  {/if}

  {#if disclosure.state === "applying"}
    <!-- The frame only opens once the profile handoff has settled. -->
    <p
      class="mb-4 rounded-lg border border-border bg-muted/40 px-4 py-3 text-sm text-muted-foreground"
      role="status"
      data-testid="self-disclosure-status"
      data-state={disclosure.state}
    >
      {tr("wizard.selfDisclosure.applying")}
    </p>
  {/if}

  <!-- Wizard Content -->
  {#if disclosure.savedDecisionsLoading}
    <LoadingNote label={tr("common.loading")} />
  {:else if disclosure.savedDecisionsError}
    <ErrorCallout testId="homelab-load-error">
      <div
        class="flex min-w-0 flex-1 flex-wrap items-center justify-between gap-3"
      >
        <p class="text-foreground">{tr("wizard.settings.loadError")}</p>
        <Button
          variant="secondary"
          onclick={() => disclosure.retrySavedDecisions()}
        >
          {tr("common.retry")}
        </Button>
      </div>
    </ErrorCallout>
  {:else if addRun.result && serverSelection.chosenDeployment}
    {@const extended = addRun.target ?? {
      stackId: serverSelection.chosenDeployment,
      stackName:
        serverSelection.deploymentNames.get(serverSelection.chosenDeployment) ??
        "",
    }}
    <UseCasesAddedResult
      result={addRun.result}
      stackId={extended.stackId}
      progressHref={addRun.progressHref(extended.stackId, extended.stackName)}
      {embedded}
    />
  {:else if !disclosure.holdWizardForSelfDisclosure}
    {#if serverSelection.homeRefused}
      <HomeChangeNote class="mb-6" planText={tr("homeChanges.newServerFree")} />
    {/if}
    <CreationPageFrame
      {process}
      oncreate={submitController.handleCreate}
      isDeploying={submitController.isDeploying || addRun.submitting}
      initialConfig={disclosure.wizardPrefill}
      profileStatus={disclosure.state === "applied" || disclosure.state === "failed"
        ? disclosure.state
        : undefined}
      {draftKey}
      homelab={serverSelection.homelab}
      {targetServerId}
      preferredLayoutServerId={serverSelection.chosenDeployment
        ? serverSelection.chosenServer?.id
        : undefined}
      preferredLayoutExcludedGoals={serverSelection.chosenDeployment
        ? (serverSelection.deploymentGoals.get(
            serverSelection.chosenDeployment,
          ) ?? [])
        : undefined}
      layoutStackId={serverSelection.chosenDeployment}
      homeStackId={serverSelection.joinTarget || undefined}
      layoutReplacement={serverSelection.chosenDeployment
        ? addRun.replacement
        : undefined}
      layoutRefresh={addRun.refresh}
      submitLabel={serverSelection.addsToHomelab
        ? tr("layout.addUseCases.submit")
        : undefined}
      submittingLabel={serverSelection.addsToHomelab
        ? tr("layout.addUseCases.submitting")
        : undefined}
    >
      {#snippet footerNotice()}
        <DeployFeedbackNotice
          addRunNotice={addRun.notice}
          chosenDeployment={serverSelection.chosenDeployment}
          isDeploying={submitController.isDeploying}
          validationStage={submitController.validationStage}
          sessionRenewalRequired={submitController.sessionRenewalRequired}
          deployError={submitController.deployError}
          deployErrorMessage={submitController.deployErrorMessage}
          deployErrorSteps={submitController.deployErrorSteps}
          deployErrorTechnical={submitController.deployErrorTechnical}
          deployErrorRetryable={submitController.deployErrorRetryable}
          changeUnfinished={submitController.changeUnfinished}
          deployErrorHandover={submitController.deployErrorHandover}
          conflictStackId={submitController.conflictStackId}
          showLoginHint={submitController.showLoginHint}
          bind:errorRegion={submitController.errorRegion}
          bind:renewalRegion={submitController.renewalRegion}
          onRenewed={submitController.onRenewed}
          onRetryCreate={submitController.retryCreate}
          onOpenDashboard={() => void navigate("/dashboard")}
          onOpenConflictStack={submitController.openConflictStack}
          onClearError={submitController.clearCreateError}
        />
      {/snippet}
    </CreationPageFrame>
  {/if}
</div>

<style>
  /* The stepper already separates the card from both page edges. */
  @media (min-width: 48rem) and (max-height: 60rem) {
    [data-presentation="page"]:has(:global([data-goals-configuring])) {
      padding-block: clamp(8px, 8dvh - 52px, 24px);
    }
  }
</style>
