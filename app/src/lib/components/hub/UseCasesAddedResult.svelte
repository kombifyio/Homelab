<!--
  What an accepted extend run did: saved, or rolling out with live progress
  per job. Once every job completed, the use cases it added are ready and
  their first steps replace the bare way back, which stays below them.
-->
<script lang="ts">
  import UseCaseRunProgress from "./UseCaseRunProgress.svelte";
  import UseCaseFirstSteps from "../usecase-onboarding/UseCaseFirstSteps.svelte";
  import type { WizardRunResponse } from "#lib/api/wizardRuns.js";
  import { START_PAGE_HREF } from "#lib/navigation.js";
  import { tr } from "#lib/i18n.svelte.js";

  let {
    result,
    stackId,
    stackName = "",
    progressHref = "",
    embedded = false,
  }: {
    result: WizardRunResponse;
    stackId: string;
    /** The deployment's name, said in the ready line. */
    stackName?: string;
    /** The Creation Screen, when the run follows one provisioning job. */
    progressHref?: string;
    embedded?: boolean;
  } = $props();

  let rolledOut = $state(false);
</script>

<section
  class="mx-auto max-w-2xl rounded-xl border border-success/30 bg-success/5 p-5"
  data-testid="add-use-cases-result"
  data-run-state={result.state}
  role="status"
>
  <h1 class="text-lg font-semibold text-foreground">
    {result.state === "provisioning"
      ? tr("layout.addUseCases.provisioning.title")
      : tr("layout.addUseCases.accepted.title")}
  </h1>
  <p class="mt-1 text-sm text-muted-foreground">
    {result.state === "provisioning"
      ? tr("layout.addUseCases.provisioning.body")
      : tr("layout.addUseCases.accepted.body")}
  </p>
  {#if result.state === "provisioning"}
    <UseCaseRunProgress
      {stackId}
      jobIds={result.job_ids ?? (result.job_id ? [result.job_id] : [])}
      runId={result.run_id}
      onsettled={(succeeded) => (rolledOut = succeeded)}
    />
  {/if}
  {#snippet ways()}
    {#if result.state === "provisioning" && progressHref && !rolledOut}
      <a
        href={progressHref}
        data-kx="control"
        data-variant="secondary"
        class="inline-flex items-center rounded-xl px-4 py-2 text-sm font-medium"
        data-testid="add-use-cases-progress"
      >
        {tr("layout.addUseCases.provisioning.progress")}
      </a>
    {/if}
    {#if !embedded}
      <a
        href={START_PAGE_HREF}
        data-kx="control"
        data-variant={(result.state === "provisioning" && progressHref) ||
        rolledOut
          ? undefined
          : "primary"}
        class="inline-flex items-center rounded-xl px-4 py-2 text-sm font-medium"
        data-testid="add-use-cases-back"
      >
        {tr("layout.addUseCases.backToHomelab")}
      </a>
    {/if}
  {/snippet}
  {#if rolledOut}
    <UseCaseFirstSteps
      {stackId}
      runId={result.run_id}
      stackName={stackName || result.name || ""}
      footer={ways}
    />
  {:else}
    <div class="mt-4 flex flex-wrap gap-2">
      {@render ways()}
    </div>
  {/if}
</section>
