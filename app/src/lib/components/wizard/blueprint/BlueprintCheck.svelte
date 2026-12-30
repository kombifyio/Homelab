<script lang="ts">
  import { onDestroy } from "svelte";
  import { FileCheck2 } from "@lucide/svelte";
  import { Toggle } from "@kombiverselabs/ui/primitives";
  import {
    BlueprintRefused,
    InvalidBlueprintFile,
    previewBlueprint,
    type BlueprintSource,
    type BlueprintTarget,
  } from "#lib/api/blueprint.js";
  import type {
    BlueprintBinding,
    BlueprintRepair,
    BlueprintReport,
  } from "#lib/api/blueprintReport.js";
  import type { BlueprintProfile } from "#lib/api/useCaseCatalog.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";
  import { repairedBinding, setupLimit } from "#lib/wizard/blueprintRepairs.js";
  import { creationTemplates } from "#lib/wizard/creationTemplates.js";
  import type { WorkloadBootstrapLevel } from "#lib/wizard/types.js";
  import Report from "./BlueprintReport.svelte";
  import {
    handoffConfigFromReport,
    type ApprovedBlueprintHandoff,
  } from "./gallery-model.js";
  import { appName, levelName } from "./names.js";

  let {
    profiles,
    target,
    level,
    onapply,
  }: {
    profiles: BlueprintProfile[];
    target: BlueprintTarget;
    level: WorkloadBootstrapLevel;
    onapply?: (handoff: ApprovedBlueprintHandoff) => void;
  } = $props();

  // The frame keys this component by release choices, target and setup
  // level. A private file and the decisions made here never enter a draft.
  const uid = $props.id();
  let selected = $state<string>();
  let file = $state.raw<File>();
  let optional = $state<string[]>([]);
  let result = $state.raw<BlueprintReport>();
  // The report answers the file as it was sent, before any decision here.
  let untouchedFile = $state(false);
  let problem = $state<MessageKey>();
  let busy = $state(false);
  let request: AbortController | undefined;
  const sourceId = $derived(selected ?? profiles[0]?.id ?? "");
  const profile = $derived(profiles.find((item) => item.id === sourceId));
  const limit = $derived(
    result && untouchedFile ? setupLimit(result, level) : undefined,
  );

  function profileName(id: string) {
    const template = creationTemplates(profiles).find((item) => item.id === id);
    return template ? tr(template.titleKey) : id;
  }

  function reset() {
    request?.abort();
    request = undefined;
    busy = false;
    result = undefined;
    untouchedFile = false;
    problem = undefined;
  }
  onDestroy(() => request?.abort());

  function pick(id: string) {
    reset();
    selected = id;
    optional = [];
    file = undefined;
  }

  async function check(repair?: BlueprintRepair | "limit") {
    if (busy) return;
    let source: BlueprintSource;
    if (profile) {
      source = {
        profile: { id: profile.id, setupLevel: level, with: [...optional] },
      };
    } else if (file) {
      source = { file };
    } else return;

    const controller = new AbortController();
    request = controller;
    problem = undefined;
    busy = true;
    try {
      let binding: BlueprintBinding | undefined;
      if (repair === "limit") {
        if (!limit || !("file" in source)) return;
        binding = limit.binding;
      } else if (repair && result) binding = repairedBinding(result, repair);
      const next = await previewBlueprint(
        target,
        source,
        binding,
        controller.signal,
      );
      if (request === controller) {
        result = next;
        untouchedFile = !repair && "file" in source;
      }
    } catch (error) {
      if (request !== controller) return;
      // Keep the last server-confirmed binding when a follow-up is busy or
      // interrupted. The unconfirmed edit is never committed optimistically.
      if (!repair) result = undefined;
      if (error instanceof InvalidBlueprintFile)
        problem = "wizard.blueprint.pick.fileError";
      else if (error instanceof BlueprintRefused)
        problem = "wizard.blueprint.pick.refused";
      else
        problem = repair
          ? "wizard.blueprint.pick.retry"
          : "wizard.blueprint.pick.error";
    } finally {
      if (request === controller) {
        busy = false;
        request = undefined;
      }
    }
  }
</script>

<details
  class="rounded-xl border border-border bg-card text-card-foreground"
  data-testid="blueprint-check"
  ontoggle={(event) => {
    if (!event.currentTarget.open) pick(profiles[0]?.id ?? "");
  }}
>
  <summary
    class="cursor-pointer rounded-xl px-4 py-3 text-sm font-medium focus-visible:outline-2 focus-visible:outline-primary"
  >
    <FileCheck2 size={17} class="mx-1 inline-block" aria-hidden="true" />
    {tr("wizard.blueprint.pick.title")}
  </summary>
  <div class="space-y-4 border-t border-border p-4">
    <p class="max-w-prose text-sm text-muted-foreground" id="{uid}-hint">
      {tr("wizard.blueprint.pick.note")}
    </p>
    <div class="space-y-1">
      <label class="text-sm font-medium" for="{uid}-source"
        >{tr("wizard.blueprint.pick.source")}</label
      >
      <select
        id="{uid}-source"
        aria-describedby="{uid}-hint"
        class="w-full rounded-lg border border-border bg-background px-3 py-2 text-sm text-foreground"
        value={sourceId}
        onchange={(event) => pick(event.currentTarget.value)}
      >
        {#each profiles as item (item.id)}
          <option value={item.id}>{profileName(item.id)}</option>
        {/each}
        <option value="">{tr("wizard.blueprint.pick.file")}</option>
      </select>
    </div>

    {#if profile}
      <p class="break-words text-sm">
        {profile.blueprintGoals.map((goal) => appName(goal, goal)).join(" · ")}
        <span class="text-muted-foreground"> · {levelName(level)}</span>
      </p>
      {#if profile.optionalWorkloads?.length}
        <fieldset class="flex flex-wrap gap-2">
          <legend class="mb-1 text-sm font-medium"
            >{tr("wizard.blueprint.pick.extras")}</legend
          >
          {#each profile.optionalWorkloads as ref (ref)}
            <Toggle
              pressed={optional.includes(ref)}
              label={appName(ref)}
              onchange={(enabled) => {
                reset();
                optional = enabled
                  ? [...optional, ref]
                  : optional.filter((name) => name !== ref);
              }}>{appName(ref)}</Toggle
            >
          {/each}
        </fieldset>
      {/if}
    {:else}
      <label class="block space-y-2 text-sm">
        <span class="font-medium">{tr("wizard.blueprint.pick.fileLabel")}</span>
        <input
          type="file"
          accept=".json,application/json"
          class="block w-full max-w-full text-sm"
          onchange={(event) => {
            reset();
            file = event.currentTarget.files?.[0];
          }}
        />
      </label>
    {/if}

    <div class="flex flex-wrap items-center gap-3">
      <Button
        type="button"
        variant="secondary"
        disabled={busy || (!profile && !file)}
        onclick={() => void check()}
        testId="blueprint-run-preview"
      >
        {result
          ? tr("wizard.blueprint.pick.restart")
          : tr("wizard.blueprint.pick.check")}
      </Button>
      <a
        href="/configurations"
        class="text-sm font-medium text-primary underline-offset-4 hover:underline"
        data-testid="blueprint-open-gallery"
      >
        {tr("wizard.blueprint.gallery.browseLink")}
      </a>
      {#if busy && !result}
        <p role="status" class="text-sm text-muted-foreground">
          {tr("wizard.blueprint.checking")}
        </p>
      {/if}
    </div>
    {#if problem}
      <ErrorCallout message={tr(problem)} />
    {/if}
    {#if result}
      <Report
        report={result}
        {limit}
        {busy}
        onrepair={check}
        onapply={onapply
          ? (approved) => {
              const label = profile
                ? profileName(profile.id)
                : (file?.name ?? "");
              const handoff = handoffConfigFromReport(approved, label);
              if (handoff) onapply(handoff);
            }
          : undefined}
      />
    {/if}
  </div>
</details>
