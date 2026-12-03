<script lang="ts">
  /**
   * Setup depth per selected use case (ADR-0055 bootstrap levels), folded
   * away by default. Each row shows where its effective level comes from: the
   * stack default or the person's own override.
   */
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import { tr } from "#lib/i18n.svelte.js";
  import { useCaseTitle } from "#lib/wizard/creationGoalText.js";
  import {
    STACK_DEFAULT_BOOTSTRAP_LEVEL,
    WORKLOAD_BOOTSTRAP_LEVELS,
    type WorkloadBootstrapLevel,
  } from "#lib/wizard/types.js";

  let {
    goals,
    levels = {},
    defaultLevel = STACK_DEFAULT_BOOTSTRAP_LEVEL,
    bareMode = false,
    onchange,
    ondisclose,
  }: {
    goals: string[];
    levels?: Record<string, WorkloadBootstrapLevel>;
    defaultLevel?: WorkloadBootstrapLevel;
    bareMode?: boolean;
    onchange: (goal: string, level: WorkloadBootstrapLevel | undefined) => void;
    ondisclose?: (event: { kind: "group"; id: string; open: boolean }) => void;
  } = $props();

  const INHERIT = "inherit";
  const levelLabel = (level: WorkloadBootstrapLevel) =>
    ({
      clean: tr("wizard.bootstrapLevels.level.clean"),
      identity: tr("wizard.bootstrapLevels.level.identity"),
      tailored: tr("wizard.bootstrapLevels.level.tailored"),
    })[level];
  const rank = (level: WorkloadBootstrapLevel) =>
    WORKLOAD_BOOTSTRAP_LEVELS.indexOf(level);

  const effectiveDefault = $derived<WorkloadBootstrapLevel>(
    bareMode ? "clean" : defaultLevel,
  );
  const selectableLevels = $derived<readonly WorkloadBootstrapLevel[]>(
    bareMode ? ["clean"] : WORKLOAD_BOOTSTRAP_LEVELS,
  );
  const items = $derived([
    {
      value: INHERIT,
      label: tr("wizard.bootstrapLevels.level.inherit", {
        level: levelLabel(effectiveDefault),
      }),
    },
    ...selectableLevels.map((level) => ({
      value: level,
      label: levelLabel(level),
    })),
  ]);
  const overridden = $derived(goals.filter((goal) => levels[goal]));

  function select(goal: string, value: string) {
    onchange(
      goal,
      value === INHERIT ? undefined : (value as WorkloadBootstrapLevel),
    );
  }
</script>

<details
  class="bootstrap-levels"
  data-testid="workload-bootstrap-levels"
  open={overridden.length > 0}
  ontoggle={(event) =>
    ondisclose?.({
      kind: "group",
      id: "workload-bootstrap-levels",
      open: (event.currentTarget as HTMLDetailsElement).open,
    })}
>
  <summary>
    <span>{tr("wizard.bootstrapLevels.title")}</span>
    {#if overridden.length > 0}
      <span class="badge" data-source="override"
        >{tr("wizard.bootstrapLevels.source.override")}</span
      >
    {/if}
  </summary>
  <ul>
    {#each goals as goal (goal)}
      {@const useCase = useCaseTitle(goal)}
      {@const own = levels[goal]}
      {@const effective = bareMode ? "clean" : (own ?? effectiveDefault)}
      <li data-testid="workload-bootstrap-level" data-goal={goal}>
        <div class="row">
          <span class="name">{useCase}</span>
          <span
            class="badge"
            data-testid="workload-bootstrap-level-source"
            data-source={own && !bareMode ? "override" : "default"}
            >{own && !bareMode
              ? tr("wizard.bootstrapLevels.source.override")
              : tr("wizard.bootstrapLevels.source.default")}</span
          >
        </div>
        <SegmentedControl
          class="level-choice"
          label={tr("wizard.bootstrapLevels.label", { useCase })}
          value={bareMode ? INHERIT : (own ?? INHERIT)}
          {items}
          onchange={(value) => select(goal, value)}
        />
        {#if rank(effective) < rank(effectiveDefault)}
          <p
            class="downgrade"
            role="note"
            data-testid="workload-bootstrap-level-downgrade"
          >
            {tr("wizard.bootstrapLevels.downgrade", { useCase })}
          </p>
        {/if}
      </li>
    {/each}
  </ul>
</details>

<style>
  .bootstrap-levels {
    padding-top: 16px;
    border-top: 1px solid var(--border);
  }
  summary {
    display: flex;
    align-items: center;
    gap: 10px;
    color: var(--muted-foreground);
    font-size: 13px;
    cursor: pointer;
  }
  summary:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 3px;
  }
  ul {
    display: grid;
    gap: 16px;
    margin-top: 14px;
  }
  li {
    display: grid;
    gap: 8px;
  }
  .row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 6px 12px;
  }
  .name {
    font-size: 14px;
    font-weight: 600;
  }
  .badge {
    padding: 3px 9px;
    border: 1px solid var(--border);
    border-radius: 999px;
    color: var(--muted-foreground);
    font-size: 11px;
  }
  .badge[data-source="override"] {
    border-color: color-mix(in oklab, var(--primary) 45%, transparent);
    color: var(--primary);
  }
  li :global(.level-choice) {
    flex-wrap: wrap;
  }
  .downgrade {
    color: var(--muted-foreground);
    font-size: 12px;
    line-height: 1.45;
  }
</style>
