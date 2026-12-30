<script lang="ts">
  /**
   * Installed use cases, one shared use-case row each, with their changes
   * (configure, remove) in the row's action menu. Services shows them as its
   * "Installed use cases" view (`/services?tab=use-cases`); the configure and
   * remove flows link back there. A deployment whose configuration cannot be
   * read is left out; the others stay listed. A newer version of the apps behind
   * a use case shows on its card as it does on the apps' own cards.
   */
  import { onMount } from "svelte";
  import { EntityActionMenu } from "@kombiverselabs/ui/entity";
  import {
    UseCaseCardCompact,
    useCaseLabels,
  } from "@kombiverselabs/ui/usecase";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { Button as LinkButton } from "@kombiverselabs/ui/primitives";
  import {
    CircleArrowUp,
    Plus,
    SlidersHorizontal,
    Trash2,
  } from "@lucide/svelte";
  import { theme } from "#lib/stores/theme.js";
  import { listKitDeployments } from "#lib/api/stacks.js";
  import {
    getUseCaseConfiguration,
    type InstalledUseCaseConfiguration,
  } from "#lib/api/useCaseConfiguration.js";
  import {
    listServiceApplications,
    type ServiceApplication,
  } from "#lib/api/services.js";
  import {
    useCaseUpdate,
    type UseCaseUpdate,
  } from "#lib/services/use-case-updates.js";
  import {
    configureUseCasesHref,
    placeUseCasesHref,
    removeUseCasesHref,
  } from "#lib/server-links.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { localUseCaseArt } from "#lib/components/wizard/use-case-art.js";
  import { getLocale, tr } from "#lib/i18n.svelte.js";

  type InstalledUseCase = {
    stackId: string;
    stackName: string;
    useCase: InstalledUseCaseConfiguration;
  };

  let useCases = $state<InstalledUseCase[]>([]);
  let applications = $state<ServiceApplication[]>([]);
  let stackCount = $state(0);
  let status = $state<"loading" | "ready" | "error">("loading");
  let retrying = $state(false);
  const multipleStacks = $derived(stackCount > 1);
  const resolvedAppearance = theme.resolved;
  let controller: AbortController | null = null;

  async function load() {
    controller?.abort();
    const current = new AbortController();
    controller = current;
    // The cards do not wait for the versions, and show without them too.
    void listServiceApplications()
      .then((items) => {
        if (!current.signal.aborted) applications = items;
      })
      .catch(() => {});
    try {
      const stacks = await listKitDeployments();
      const results = await Promise.allSettled(
        stacks.map(async (stack) => ({
          stack,
          view: await getUseCaseConfiguration(stack.id, current.signal),
        })),
      );
      if (current.signal.aborted) return;
      stackCount = stacks.length;
      useCases = results.flatMap((result) =>
        result.status === "fulfilled"
          ? result.value.view.use_cases.map((useCase) => ({
              stackId: result.value.stack.id,
              stackName: result.value.stack.name,
              useCase,
            }))
          : [],
      );
      status = "ready";
    } catch {
      if (!current.signal.aborted) status = "error";
    } finally {
      if (!current.signal.aborted) retrying = false;
    }
  }

  function retry() {
    retrying = true;
    void load();
  }

  function useCaseHref(entry: InstalledUseCase, base: string): string {
    const separator = base.includes("?") ? "&" : "?";
    return `${base}${separator}use-case=${encodeURIComponent(entry.useCase.id)}`;
  }

  /** Configure opens on this use case's first configurable workload, if any. */
  function configureHref(entry: InstalledUseCase): string | undefined {
    const workload = entry.useCase.workloads.find((member) => member.eligible);
    return workload
      ? `${configureUseCasesHref(entry.stackId)}?workload=${encodeURIComponent(workload.workload_ref)}`
      : undefined;
  }

  function updateOf(entry: InstalledUseCase): UseCaseUpdate | undefined {
    return useCaseUpdate(
      entry.useCase,
      useCases
        .filter((other) => other.stackId === entry.stackId)
        .map((other) => other.useCase),
      applications.filter((app) => app.kit_deployment_id === entry.stackId),
    );
  }

  function useCaseActions(entry: InstalledUseCase, update?: UseCaseUpdate) {
    const configure = configureHref(entry);
    const removable = entry.useCase.workloads.some(
      (member) => member.removal_eligible,
    );
    return [
      ...(update?.href
        ? [
            {
              id: "update",
              label: tr("ui.nodeRow.update"),
              icon: CircleArrowUp,
              href: update.href,
              state: "ready" as const,
            },
          ]
        : []),
      {
        id: "configure",
        label: tr("ui.apps.useCaseConfigure"),
        icon: SlidersHorizontal,
        href: configure,
        state: configure ? ("ready" as const) : ("disabled" as const),
      },
      {
        id: "remove",
        label: tr("ui.apps.useCaseRemove"),
        icon: Trash2,
        href: useCaseHref(entry, removeUseCasesHref(entry.stackId)),
        state: removable ? ("ready" as const) : ("disabled" as const),
      },
    ];
  }

  function useCaseVariant(entry: InstalledUseCase): string {
    const tools = [
      ...new Set(
        entry.useCase.workloads
          .map((member) => member.alternative)
          .filter(Boolean),
      ),
    ].join(" · ");
    return multipleStacks
      ? [entry.stackName, tools].filter(Boolean).join(" · ")
      : tools;
  }

  onMount(() => {
    void load();
    return () => controller?.abort();
  });
</script>

<section
  aria-labelledby="installed-use-cases-title"
  data-testid="installed-use-cases"
>
  <h2 id="installed-use-cases-title" class="sr-only">
    {tr("ui.homelab.installedUseCases")}
  </h2>
  {#if status === "loading"}
    <LoadingNote label={tr("common.loadingShort")} />
  {:else if status === "error"}
    <ErrorCallout
      testId="installed-use-cases-error"
      message={tr("ui.installedUseCases.unavailable")}
      onRetry={retry}
      {retrying}
    />
  {:else if useCases.length === 0}
    <div data-testid="installed-use-cases-empty">
      <EmptyState
        title={tr("ui.installedUseCases.empty")}
        description={tr("ui.installedUseCases.emptyBody")}
      >
        {#snippet actions()}
          <span class="contents" data-testid="installed-use-cases-add">
            <LinkButton href={placeUseCasesHref()} variant="primary">
              <Plus class="h-4 w-4" aria-hidden="true" />
              {tr("ui.services.addUseCases")}
            </LinkButton>
          </span>
        {/snippet}
      </EmptyState>
    </div>
  {:else}
    <div
      class="grid grid-cols-1 gap-2 sm:grid-cols-[repeat(auto-fill,minmax(19rem,1fr))]"
    >
      {#each useCases as entry (`${entry.stackId}:${entry.useCase.id}`)}
        {@const localArt = localUseCaseArt(
          entry.useCase.id,
          $resolvedAppearance === "dark",
        )}
        {@const update = updateOf(entry)}
        <UseCaseCardCompact
          class={update?.security ? "kf-update-security" : undefined}
          status={update ? "update" : undefined}
          statusLabel={update?.label}
          variantLabel={update?.apps}
          data-testid="installed-use-case-row"
          data-stack-id={entry.stackId}
          data-use-case-id={entry.useCase.id}
          data-local-art={localArt ? "true" : undefined}
          style={localArt ? `--local-art: ${localArt}` : undefined}
          name={entry.useCase.name}
          layout="row"
          labels={useCaseLabels(getLocale())}
          art={entry.useCase.id}
          dark={$resolvedAppearance === "dark"}
          planState="included"
          selectable={false}
          selected={false}
          description={useCaseVariant(entry)}
          detailsHref={configureHref(entry)}
        >
          {#snippet controls()}
            <EntityActionMenu
              actions={useCaseActions(entry, update)}
              label={tr("ui.nodeRow.moreActions", { app: entry.useCase.name })}
            />
          {/snippet}
        </UseCaseCardCompact>
      {/each}
    </div>
  {/if}
</section>

<style>
  section :global([data-local-art] .kf-uc-art) {
    background: var(--local-art) center 35% / cover no-repeat;
  }
  section :global([data-local-art] .kf-uc-art > svg) {
    visibility: hidden;
  }
</style>
