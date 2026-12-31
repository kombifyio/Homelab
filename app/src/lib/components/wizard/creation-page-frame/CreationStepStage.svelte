<!--
  CreationStepStage: scrollable content container for the active creation step
  (or platform sub-page) and the final-step summary (cloud data consent,
  notices, hardware hint zone, and architecture preview).
-->
<script lang="ts">
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import type {
    CreationProcess,
    CreationStepKey,
  } from "#lib/creation/core/index.js";
  import type { CreationFrame } from "#lib/creation/frame.svelte.js";
  import type { CREATION_MODULES } from "#lib/creation/modules.js";
  import { tr } from "#lib/i18n.svelte.js";
  import CloudDataConsent from "../CloudDataConsent.svelte";
  import CreationGoalSummary from "./CreationGoalSummary.svelte";
  import CreationArchitecturePreview from "../CreationArchitecturePreview.svelte";
  import PlatformStep from "../steps/PlatformStep.svelte";
  import StorageChoice from "./StorageChoice.svelte";
  import WizardHintZone from "../WizardHintZone.svelte";
  import type { CloudDataNotice } from "./frame-helpers.js";

  interface Props {
    frame: CreationFrame;
    hosted: boolean;
    process: CreationProcess;
    hasPlatform: boolean;
    platformOpen: boolean;
    currentModule: (typeof CREATION_MODULES)[CreationStepKey];
    cloudDataNotice: CloudDataNotice;
    onOpenServerStep: () => void;
    onEditGoal: (id: string) => void;
    stepContent?: HTMLDivElement;
  }

  let {
    frame,
    hosted,
    process,
    hasPlatform,
    platformOpen,
    currentModule,
    cloudDataNotice,
    onOpenServerStep,
    onEditGoal,
    stepContent = $bindable<HTMLDivElement | undefined>(),
  }: Props = $props();
</script>

<div
  bind:this={stepContent}
  tabindex="-1"
  class="mx-auto w-full min-w-0 scroll-mt-6 outline-none {hosted
    ? 'min-h-0 flex-1 overflow-y-auto overscroll-contain'
    : ''} {frame.current === 'goals' || frame.current === 'server'
    ? ''
    : 'max-w-4xl'}"
>
  {#if !process.inactive[frame.current]}
    {#if hasPlatform && platformOpen}
      <PlatformStep
        bind:config={frame.config}
        services={frame.platformCatalog}
        managedAddress={frame.managedAddressAvailable}
      />
    {:else}
      <currentModule.Component {...currentModule.props(frame)} />
    {/if}
  {/if}

  {#if frame.storageHold && (frame.current === "server" || frame.current === frame.lastStep)}
    <StorageChoice {frame} hold={frame.storageHold} {onOpenServerStep} />
  {/if}

  {#if frame.current === frame.lastStep}
    <div class="mt-6">
      {#if !process.inactive.goals && frame.current !== "goals"}
        <CreationGoalSummary
          config={frame.config}
          catalog={frame.useCaseCatalog}
          questions={[...frame.primaryGoalQuestions, ...frame.advancedGoalQuestions]}
          stackChoices={frame.setupDefaults}
          hardware={frame.setupHardware}
          onedit={onEditGoal}
          onremoveinterest={(goal) => frame.setGoal(goal, false)}
        />
      {/if}
      {#if frame.cloudDataPlacements.length > 0}
        <div class="mb-6">
          <CloudDataConsent
            placements={frame.cloudDataPlacements}
            consent={frame.cloudDataKeep}
            onchange={frame.setCloudDataConsent}
          />
        </div>
      {/if}
      {#if cloudDataNotice}
        <div class="mb-6">
          <ErrorCallout
            tone={cloudDataNotice === "unavailable" ? "info" : "warning"}
            title={cloudDataNotice === "unavailable"
              ? tr("layout.addUseCases.unavailable.title")
              : tr("placement.cloudData.homeUnfit.title")}
            message={cloudDataNotice === "unavailable"
              ? tr("layout.addUseCases.unavailable.body")
              : tr("placement.cloudData.homeUnfit.body")}
            testId="cloud-data-notice"
          />
        </div>
      {/if}
      {#if !frame.storageHold}
        <WizardHintZone
          state={frame.recommendationState}
          onopen={onOpenServerStep}
        />
      {/if}
      <CreationArchitecturePreview
        config={frame.config}
        recommendedStackKit={frame.recommendedStackKit}
        homelab={frame.options.homelab}
        region={frame.homeRegion}
        existing={process.run !== "found"}
      />
    </div>
  {/if}
</div>
