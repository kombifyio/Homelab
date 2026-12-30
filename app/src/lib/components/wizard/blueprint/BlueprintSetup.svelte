<script lang="ts">
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import type { SetupLimit } from "#lib/wizard/blueprintRepairs.js";
  import type { WorkloadBootstrapLevel } from "#lib/wizard/types.js";
  import { appName, levelName } from "./names.js";

  let {
    limit,
    localDefault,
    busy = false,
    oncheck,
  }: {
    limit?: Omit<SetupLimit, "binding">;
    localDefault?: WorkloadBootstrapLevel;
    busy?: boolean;
    oncheck?: (event: MouseEvent) => void;
  } = $props();

  const uid = $props.id();
</script>

{#if localDefault}
  <p data-testid="blueprint-local-default">
    {tr("wizard.bootstrapLevels.stackDefault")} ·
    <strong>{levelName(localDefault)}</strong> · {tr(`wizard.result.depth.${localDefault}`)}
  </p>
{:else if limit}
  <section data-testid="blueprint-setup-limit" aria-labelledby="{uid}-limit">
    <h4 id="{uid}-limit">{tr("wizard.bootstrapLevels.title")}</h4>
    <p>{tr("wizard.blueprint.limit.note")}</p>
    <ul>
      {#if limit.stackFrom}
        <li>
          {tr("wizard.blueprint.levelChange", {
            app: tr("wizard.bootstrapLevels.stackDefault"),
            from: levelName(limit.stackFrom),
            to: levelName(limit.level),
          })}
        </li>
      {/if}
      {#each limit.apps as change (change.workload)}
        <li>
          {tr("wizard.blueprint.levelChange", {
            app: appName(change.workload, change.group),
            from: levelName(change.from),
            to: levelName(limit.level),
          })}
        </li>
      {/each}
    </ul>
    <div class="check">
      <Button
        size="sm"
        variant="secondary"
        disabled={busy || !oncheck}
        testId="blueprint-check-limit"
        onclick={oncheck}
      >
        {tr("wizard.blueprint.limit.action", {
          level: levelName(limit.level),
        })}
      </Button>
    </div>
  </section>
{/if}

<style>
  section {
    border-top: 1px solid var(--border);
    padding-top: 14px;
  }
  h4 {
    font-size: 14px;
    font-weight: 600;
  }
  ul {
    list-style: none;
    padding: 0;
    margin: 4px 0 0;
  }
  .check {
    margin-top: 10px;
  }
</style>
