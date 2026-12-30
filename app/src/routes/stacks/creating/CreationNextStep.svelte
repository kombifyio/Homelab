<script lang="ts">
  import { UseCaseFirstSteps } from "@kombiverselabs/ui/usecase";
  import {
    existingHomeAssistantHref,
    loadKeptAdoption,
  } from "#lib/adoption/existing-home-assistant.js";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import { creation } from "./creation-controller.svelte.js";
  import HomeNamesStep from "#lib/components/HomeNamesStep.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { homeNames } from "#lib/stores/home-names.svelte.js";
  import CreationInstallCommand from "./CreationInstallCommand.svelte";
  import {
    readyHead,
    stepAction,
    stepDetail,
  } from "#lib/components/usecase-onboarding/FirstStepParts.svelte";
  import {
    FirstStepChoices,
    loadReadyUseCases,
    type ReadyUseCase,
  } from "#lib/components/usecase-onboarding/readyFirstSteps.svelte.js";

  // One card, on top, says what to do now: run the command on your own server,
  // or go on to the homelab. Everything else on the finished page is detail.
  const connectServer = $derived(creation.installCommandVisible);
  const managed = $derived(creation.serverProvisioningMode === "kombify-cloud");
  // On the person's own server the setup runs only after their review: a run
  // that has just prepared it leads there, one that has finished it does not.
  const installed = $derived(managed || creation.homelabInstalled);
  // A verified Modern Homelab: the passkey at home is left, or nothing is.
  const modern = $derived(connectServer ? null : creation.modernOutcome);

  // A home used only at home is ready for the person once this device opens it.
  const closedHome = $derived(
    !connectServer && installed ? homeNames.closedFor(creation.stackId) : undefined,
  );
  const checkingHome = $derived(!connectServer && installed && homeNames.waiting);

  // The Home Assistant chosen before this creation is reviewed after it.
  let keptInstallation = $state<{ ref: string; server_id: string } | null>(
    null,
  );
  $effect(() => {
    void loadKeptAdoption().then(
      (kept) =>
        (keptInstallation = kept.installation
          ? {
              ref: kept.installation.ref,
              server_id: kept.installation.server_id,
            }
          : null),
      () => undefined,
    );
  });

  // Once the rollout is done: the use cases it made ready show their first steps
  // above the way on to the homelab.
  const locale = $derived(getLocale());
  const choices = new FirstStepChoices();
  let ready = $state<ReadyUseCase[]>([]);
  const installedSmartHome = $derived(
    ready.some((entry) => entry.slug === "smart-home"),
  );
  $effect(() => {
    // Chosen use cases are only "ready" when the setup has run.
    const stackId =
      !connectServer && (installed || modern) ? creation.stackId : "";
    if (!stackId) {
      ready = [];
      return;
    }
    let current = true;
    void loadReadyUseCases(stackId).then((found) => {
      if (current) ready = found;
    });
    return () => {
      current = false;
    };
  });
</script>

<section
  class="rounded-2xl border border-primary/30 bg-primary/5 p-5 sm:p-6"
  aria-labelledby="creation-next-step-title"
  data-testid="creation-next-step"
>
  <h2
    id="creation-next-step-title"
    class="text-xs font-semibold uppercase tracking-wide text-primary"
  >
    {tr("creation.next.title")}
  </h2>
  <p class="mt-2 text-lg font-semibold text-foreground">
    {#if connectServer}
      {tr("creation.next.connectHeadline")}
    {:else if closedHome}
      {tr("homeNames.title")}
    {:else if checkingHome}
      {tr("creation.next.installedStatus")}
    {:else if modern === "passkey"}
      {tr("stack.link.done.passkeyHeadline")}
    {:else if modern === "done"}
      {tr("stack.link.done.openHeadline")}
    {:else if installed}
      {tr("creation.next.openHeadline")}
    {:else}
      {tr("creation.next.reviewHeadline")}
    {/if}
  </p>
  {#if !closedHome && !checkingHome}<p class="mt-1 max-w-2xl text-sm text-muted-foreground">
    {#if connectServer}
      {tr("creation.next.connectBody")}
    {:else if modern === "passkey"}
      <!-- Only while Verify saw the cloud server waiting for the person's
           first passkey at home (design 5.1 step 7). -->
      {tr("stack.link.done.passkeyBody")}
    {:else if installed || modern === "done"}
      {tr("creation.next.openBody")}
    {:else}
      {tr("creation.next.reviewBody")}
    {/if}
  </p>{/if}

  {#if connectServer}
    <div class="mt-5">
      <CreationInstallCommand />
    </div>
  {:else if closedHome}
    <div class="mt-3"><HomeNamesStep home={closedHome} /></div>
  {:else if checkingHome}
    <LoadingNote class="mt-2" label={tr("homeNames.checking")} />
  {:else if ready.length > 0}
    <div class="mt-4 grid gap-3.5" data-testid="use-case-ready-steps">
      {#each ready as useCase, index (useCase.slug)}
        <UseCaseFirstSteps
          steps={choices.items(useCase, locale)}
          {locale}
          heading="eyebrow"
          title={tr("useCaseFirstSteps.title")}
          foot={index === ready.length - 1 && choices.anyAgentOpen(ready)
            ? allToKubi
            : undefined}
        >
          {#snippet head()}
            {@render readyHead(useCase, creation.stackName)}
          {/snippet}
          {#snippet action(step)}
            {@render stepAction(choices, useCase, step)}
          {/snippet}
          {#snippet detail(step)}
            {@render stepDetail(choices, useCase, step)}
          {/snippet}
        </UseCaseFirstSteps>
      {/each}
    </div>
  {/if}

  {#snippet allToKubi()}
    <button
      type="button"
      data-kx="control"
      data-testid="first-steps-all-kubi"
      onclick={() => choices.handAllToKubi(ready, locale)}
    >
      {tr("useCaseFirstSteps.allToKubi")}
    </button>
  {/snippet}

  <button
    type="button"
    onclick={creation.goToStack}
    data-kx="control"
    data-variant={connectServer || closedHome || checkingHome ? undefined : "primary"}
    class="mt-5 inline-flex w-full items-center justify-center gap-2 whitespace-nowrap rounded-xl px-4 py-3 text-sm font-medium disabled:pointer-events-none disabled:opacity-50 sm:w-auto"
    data-testid="continue-to-stackkit-rollout"
  >
    {modern
      ? tr("creation.next.dashboard")
      : managed
        ? tr("ui.stacksCreating.openOperations")
        : connectServer || installed
          ? tr("creation.next.dashboard")
          : tr("creation.next.review")}
  </button>
  {#if keptInstallation && !installedSmartHome}
    <a
      class="mt-3 block text-sm text-primary underline"
      href={existingHomeAssistantHref({
        installation: keptInstallation.ref,
        server: keptInstallation.server_id,
      })}
      data-testid="continue-existing-home-assistant"
      >{tr("ui.existingHomeAssistant.continue")}</a
    >
  {/if}
</section>
