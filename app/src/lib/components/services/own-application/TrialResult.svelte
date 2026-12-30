<!--
  What the trial of an own application found, above the plan it was made for.
  The person reads their own language, chosen by the codes; the words of the
  server and of the image stand only in the closed details, as plain text.
-->
<script lang="ts">
  import { CircleCheck, Info, TriangleAlert } from "@lucide/svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    trialDetails,
    trialFindings,
  } from "#lib/services/own-application-creation.js";
  import type { TrialEnd } from "#lib/services/own-application-setup.svelte.js";

  let { trial }: { trial: TrialEnd } = $props();

  const found = $derived("found" in trial ? trial.found : null);
  const words = {
    works: {
      tone: "success",
      Icon: CircleCheck,
      title: "ui.ownApp.create.trial.works",
      hint: "ui.ownApp.create.trial.works.hint",
    },
    fails: {
      tone: "warning",
      Icon: TriangleAlert,
      title: "ui.ownApp.create.trial.fails",
      hint: null,
    },
    inconclusive: {
      tone: "info",
      Icon: Info,
      title: "ui.ownApp.create.trial.unsure",
      hint: "ui.ownApp.create.trial.unsure.hint",
    },
  } as const;
</script>

{#if "missing" in trial}
  <ErrorCallout
    tone="warning"
    testId="own-app-trial-missing"
    message={trial.missing}
  />
{:else if found}
  {@const { tone, Icon, title, hint } = words[found.verdict]}
  {@const details = trialDetails(found)}
  <ErrorCallout {tone} testId="own-app-trial-{found.verdict}">
    <Icon class="mt-0.5 size-4 shrink-0" aria-hidden="true" />
    <div class="min-w-0 flex-1 space-y-1.5 text-foreground">
      <p class="font-semibold">{tr(title)}</p>
      {#if found.reasons.length > 0}
        <ul class="list-disc space-y-1 ps-5">
          {#each trialFindings(found) as finding (`${finding.service}/${finding.text}`)}
            <li>
              {#if finding.service}<bdi
                  dir="ltr"
                  class="break-all font-mono text-xs">{finding.service}</bdi
                >:{/if}
              {finding.text}
            </li>
          {/each}
        </ul>
      {/if}
      {#if hint}<p>{tr(hint)}</p>{/if}
      {#if details}
        <details class="text-xs text-muted-foreground">
          <summary class="cursor-pointer select-none"
            >{tr("errorCallout.details")}</summary
          >
          <p
            dir="ltr"
            class="mt-1 max-h-60 overflow-y-auto whitespace-pre-wrap break-all text-start font-mono"
          >
            {details}
          </p>
        </details>
      {/if}
    </div>
  </ErrorCallout>
{/if}
