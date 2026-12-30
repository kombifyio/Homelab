<!--
  CreationPageFrame: the page frame of the creation flow.

  Five recognizable modules; each process visits only the ones it can change.
  The flow itself is in #lib/creation (core: session, processes, validation;
  frame: its state; modules: the steps). This frame adds what belongs to a page:
  the address, browser history and the prompt before leaving.

  Dispatches 'oncreate' event with StackConfig when the person creates the
  homelab on the last step.

  Answers and the step continue in every frame and on every device (draftKey):
  Homelab Runtime keeps the non-secret part of the config per owner and process until
  the creation is accepted, the person chooses to leave, or it expires.
  Passwords and passphrases are never stored. The steps open once the kept
  draft was read.

  The step is part of the address (`?step=goals`), one history entry per step:
  the browser's back and forward buttons move between steps, and every step
  already reached opens from the stepper. Moving forward past a step that is
  not complete stops on that step and shows what is missing.
-->
<script lang="ts">
  import type { Snippet } from "svelte";
  import {
    beforeNavigate,
    goto,
    pushState,
    replaceState,
  } from "$app/navigation";
  import { page } from "$app/state";
  import type {
    LayoutRecommendationAcceptance,
    LayoutRecommendationView,
    LayoutRunTarget,
  } from "#lib/api/layout.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { appCreationContext } from "#lib/creation/app-context.svelte.js";
  import { provideCreationContext } from "#lib/creation/context.js";
  import {
    creationStepOnly,
    type CreationProcess,
  } from "#lib/creation/core/index.js";
  import { CreationFrame } from "#lib/creation/frame.svelte.js";
  import type { CreationFrameOptions } from "#lib/creation/frame/options.js";
  import type { HomelabServerSelection } from "#lib/creation/homelab-servers.js";
  import { useCreationEntry } from "#lib/creation/host.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { onCreationCommand } from "#lib/stores/postMessageBridge.js";
  import { useViewContextOverlay } from "#lib/stores/viewContext.svelte.js";
  import {
    ACTIVE_STANDARD_BUNDLE,
    type ManagedProviderID,
    type StackConfig,
  } from "#lib/wizard/index.js";
  import { provideWizardValidation } from "#lib/wizard/validation-context.js";
  import Stepper from "./Stepper.svelte";
  import CreationCreatePrompts from "./creation-page-frame/CreationCreatePrompts.svelte";
  import CreationFrameBanners from "./creation-page-frame/CreationFrameBanners.svelte";
  import CreationStepStage from "./creation-page-frame/CreationStepStage.svelte";
  import { createSubmissionController } from "./creation-page-frame/create-submission.svelte.js";
  import {
    buildSharedStepperProps,
    buildWizardViewContext,
  } from "./creation-page-frame/frame-helpers.js";
  import { createFrameNavigation } from "./creation-page-frame/frame-navigation.svelte.js";

  interface Props {
    /** Which creation this is: its steps, what it inherits, the run it ends in. */
    process: CreationProcess;
    /**
     * Called when the person creates on the last step. `layoutRecommendation`
     * is the recommended distribution the person was shown, present only when
     * it is recorded, open and verified against their hardware; the run request
     * carries it, and finishing the run accepts it. `layoutTarget` is the
     * deployment that run must extend, which can be another deployment of the
     * homelab than `layoutStackId`.
     */
    oncreate?: (
      config: StackConfig,
      extras?: {
        layoutRecommendation?: LayoutRecommendationAcceptance;
        layoutTarget?: LayoutRunTarget;
      },
    ) => void;
    initialConfig?: StackConfig;
    isDeploying?: boolean;
    /** Text of the final button; the catalog's "Create homelab" when omitted. */
    submitLabel?: string;
    submittingLabel?: string;
    /**
     * Keeps the entered answers and the step under this name, per owner, for
     * every frame and device. Without it nothing is kept.
     */
    draftKey?: string;
    /**
     * Feedback about the submission (progress, errors). It renders directly
     * above the footer navigation, where the person pressed the button.
     */
    footerNotice?: Snippet;
    /**
     * The deployment the wizard adds to. With a process that has a layout flow
     * and a selected use case, the wizard asks for the recommended distribution
     * of the selection and shows it on the Goals step.
     */
    layoutStackId?: string;
    /** The deployment the run changes, where that is not the one above. */
    homeStackId?: string;
    /** A replacement a superseded run handed back; shown to be confirmed again. */
    layoutReplacement?: LayoutRecommendationView;
    /** Changes when the shown recommendation must be asked for again. */
    layoutRefresh?: number;
    /** Use cases the homelab already runs; the Goals step shows them as installed. */
    installedGoals?: readonly string[];
    profileStatus?: "applied" | "failed";
    managedSelectionIssue?: CreationFrameOptions["managedSelectionIssue"];
    onretryoffering?: (config: StackConfig, signal: AbortSignal) => Promise<void>;
    onmanagedproviderselect?: (provider: ManagedProviderID) => void;
    nodeOptions?: Snippet<[StackConfig]>;
    nodeAlternative?: Snippet;
    /** The person's existing servers, offered on the Server step. */
    homelab?: HomelabServerSelection;
    /** The connected server a new homelab is set up on, when it is known. */
    targetServerId?: string;
    /** The server chosen inside an existing deployment to pin added use cases to. */
    preferredLayoutServerId?: string;
    /** Canonical goals already running on that deployment (excluded from default pins). */
    preferredLayoutExcludedGoals?: readonly string[];
  }

  let {
    process: requestedProcess,
    oncreate,
    initialConfig,
    isDeploying = false,
    submitLabel,
    submittingLabel,
    draftKey,
    footerNotice,
    layoutStackId,
    homeStackId,
    layoutReplacement,
    layoutRefresh = 0,
    installedGoals,
    profileStatus,
    managedSelectionIssue,
    onretryoffering,
    onmanagedproviderselect,
    nodeOptions,
    nodeAlternative,
    homelab,
    targetServerId,
    preferredLayoutServerId,
    preferredLayoutExcludedGoals,
  }: Props = $props();

  // Inside the embedded module the host owns the page around this frame: its
  // dialog has no place in the browser's history, and one step can stand alone.
  const entry = useCreationEntry();
  // Hosted, the frame fits the host's screen: one continue control at the
  // top, and the step below it takes the remaining height.
  const hosted = entry !== null;
  const singleStep = $derived(
    entry?.frame === "step" && entry.step && !requestedProcess.inactive[entry.step]
      ? entry.step
      : undefined,
  );
  const frameProcess = $derived(
    singleStep
      ? creationStepOnly(requestedProcess, singleStep, "wizard.step.inherited")
      : requestedProcess,
  );

  const creation = appCreationContext(
    () => layoutStackId,
    // A blank wizard's suggested Files card is not a household choice.
    () => (initialConfig || frame.draftRestored || frame.userEdited ? frame.config.goals : undefined),
  );
  provideCreationContext(creation);

  const frame = new CreationFrame(creation, {
    get process() { return frameProcess; },
    get initialConfig() { return initialConfig; },
    get isDeploying() { return isDeploying; },
    get draftKey() { return draftKey; },
    get layoutStackId() { return layoutStackId; },
    get homeStackId() { return homeStackId; },
    get layoutReplacement() { return layoutReplacement; },
    get layoutRefresh() { return layoutRefresh; },
    get installedGoals() { return installedGoals; },
    onRecommendationOpen: () => nav.openServerStep(),
    get managedSelectionIssue() { return managedSelectionIssue; },
    get onmanagedproviderselect() { return onmanagedproviderselect; },
    get nodeOptions() { return nodeOptions; },
    get nodeAlternative() { return nodeAlternative; },
    get homelab() { return homelab; },
    get targetServerId() { return targetServerId; },
    get preferredLayoutServerId() { return preferredLayoutServerId; },
    get preferredLayoutExcludedGoals() { return preferredLayoutExcludedGoals; },
  });
  const standardBundle = ACTIVE_STANDARD_BUNDLE;

  const firstInvalidControl = provideWizardValidation({
    get attempted() { return frame.attempted; },
    get issues() { return frame.stepIssues; },
    get retry() {
      const retry = onretryoffering;
      const refresh = async () => frame.reloadCatalog();
      return {
        "files-saved": refresh,
        "dev-saved": refresh,
        "mail-saved": refresh,
        ...(retry ? { "managed-offering": (signal: AbortSignal) => retry(frame.config, signal) } : {}),
      };
    },
  });
  useViewContextOverlay(() => buildWizardViewContext(frame));

  let stepContent = $state<HTMLDivElement | undefined>();
  let addressPrompt = $state<HTMLDivElement | undefined>();
  const currentUrl = $derived(page.shallow?.url ?? page.url);

  const nav = createFrameNavigation({
    frame,
    hosted,
    getCurrentUrl: () => currentUrl,
    getPagePathname: () => page.url.pathname,
    writeHistoryStep: (targetUrl, replace) =>
      (replace || entry ? replaceState : pushState)(targetUrl, page.state),
    navigateTo: (url) => goto(url),
    subscribeGoToStepCommand: (handler) =>
      onCreationCommand((command) => {
        if (command.command === "go-to-step") handler(command.step);
      }),
    firstInvalidControl,
    getStepContentElement: () => stepContent,
  });

  const submission = createSubmissionController({
    frame,
    getIsDeploying: () => isDeploying,
    getLayoutStackId: () => layoutStackId,
    getPreferredLayoutServerId: () => preferredLayoutServerId,
    getOnCreate: () => oncreate,
    writeStep: nav.writeStep,
    revealIssues: nav.revealIssues,
    openServerStep: nav.openServerStep,
    openAccessStep: nav.openAccessStep,
    getAddressPromptElement: () => addressPrompt,
  });

  const configuring = $derived(
    frame.current === "goals" &&
      (frame.goalsStage === "configure" || Boolean(frame.process.focusGoal)),
  );
  const sharedStepperProps = $derived(
    buildSharedStepperProps(frame, nav, {
      hasNodeAlternative: Boolean(nodeAlternative),
      isDeploying,
      deployLabel: submitLabel,
      deployingLabel: submittingLabel,
      onDeploy: () => submission.handleCreate(),
    }),
  );

  beforeNavigate((navigation) => nav.handleBeforeNavigate(navigation));

  /*
   * The Goals step emits raw disclosure observations (§3 rule 5), and nothing
   * here consumes them yet — deliberately. Wiring an observation sink is
   * kombify-Techstack-joei, not a counter invented here that nothing reads.
   */
</script>

<div
  class={hosted
    ? "flex min-h-0 w-full min-w-0 flex-1 flex-col"
    : "w-full min-w-0"}
  data-testid="easy-wizard"
  data-creation-hosted={hosted ? "true" : undefined}
  data-goals-configuring={configuring ? "true" : undefined}
  data-layout-accepted={frame.layoutAcceptance ? "true" : undefined}
  onpointerdowncapture={() => (frame.interacted = true)}
  onkeydowncapture={() => (frame.interacted = true)}
  onclickcapture={() => (frame.interacted = true)}
  oninput={() => (frame.userEdited = true)}
  onchange={() => (frame.userEdited = true)}
  data-standard-bundle-id={standardBundle.id}
  data-standard-bundle-version={standardBundle.version}
>
  {#if frame.draftReadError}
    <ErrorCallout
      message={tr(frame.draftReadError.message)}
      onRetry={frame.draftReadError.retry}
    />
  {:else if frame.draftLoading}
    <LoadingNote label={tr("common.loading")} />
  {:else}
    {#if !singleStep}
      <Stepper
        {...sharedStepperProps}
        showDeploy={!nodeAlternative}
        reachableSteps={nav.reachableSteps}
        stepSummaries={nav.stepSummaries}
        onselect={nav.goTo}
        dense={hosted || configuring}
      />
    {/if}

    <CreationFrameBanners
      profileStatus={frame.current === "goals" ? profileStatus : undefined}
      draftRestored={frame.draftRestored}
      profileChoicesChanged={frame.profileChoicesChanged}
      onDismissDraftRestored={() => {
        frame.draftRestored = false;
        frame.profileChoicesChanged = false;
      }}
    />

    <CreationStepStage
      {frame}
      {hosted}
      process={nav.process}
      hasPlatform={nav.hasPlatform}
      platformOpen={nav.platformOpen}
      currentModule={nav.currentModule}
      cloudDataNotice={submission.cloudDataNotice}
      onOpenServerStep={() => nav.openServerStep()}
      onEditGoal={nav.editGoal}
      bind:stepContent
    />

    <CreationCreatePrompts
      {frame}
      {hosted}
      {isDeploying}
      {submission}
      bind:addressPrompt
    />

    {#if footerNotice}
      <!-- Takes no room while the notice has nothing to show; as wide as the
           step above it. -->
      <div
        class="mx-auto hidden w-full min-w-0 space-y-4 has-[*]:block {hosted
          ? 'mt-3 max-h-[40%] shrink-0 overflow-y-auto'
          : 'mt-8'} {frame.current === 'goals' || frame.current === 'server'
          ? ''
          : 'max-w-4xl'}"
      >
        {@render footerNotice()}
      </div>
    {/if}

    <!-- Hosted, the bar at the top is the one continue control; a step shown
         alone has no bar there and keeps this one. On a multi-step wizard's
         final step, the top bar already holds the single create button so the
         footer only keeps Back (platform-z61vfr). -->
    {#if !hosted || singleStep}
      <Stepper
        navigationOnly
        dense={configuring}
        {...sharedStepperProps}
        showDeploy={Boolean(singleStep) && !nodeAlternative}
      />
    {/if}
  {/if}
</div>
