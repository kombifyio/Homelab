<script lang="ts">
  import { formatNumber, tr } from "#lib/i18n.svelte.js";
  import {
    list,
    type BlueprintNodeLoad,
    type BlueprintReport,
  } from "#lib/api/blueprintReport.js";
  import { moduleName, roleName, serverName } from "./names.js";

  let { report }: { report: BlueprintReport } = $props();
  const loads = $derived(list(report.fit?.load));
  const nodes = $derived(Object.entries(report.binding.nodes ?? {}));
  function amount(value: number | undefined, unit: "cores" | "gb"): string {
    if (value === undefined || value === null)
      return tr("wizard.blueprint.resources.unknown");
    return tr(
      unit === "cores"
        ? "wizard.blueprint.resources.cores"
        : "wizard.blueprint.resources.gb",
      { value: formatNumber(value, { maximumFractionDigits: 1 }) },
    );
  }

  function resourceRows(load: BlueprintNodeLoad) {
    const partial = list(load.unmeasured).length > 0;
    // An unmeasured part makes the peak a lower and the rest an upper bound.
    const bound = (
      key: "atLeast" | "atMost",
      value: number | undefined,
      unit: "cores" | "gb",
    ) =>
      partial && value !== undefined
        ? tr(`wizard.blueprint.resources.${key}`, {
            amount: amount(value, unit),
          })
        : amount(value, unit);
    return [
      {
        name: tr("wizard.blueprint.resources.cpu"),
        total: amount(load.observed?.cpuCores, "cores"),
        used: amount(load.observedUsage?.cpuCores, "cores"),
        peak: bound("atLeast", load.peakCpuCores, "cores"),
        left: bound("atMost", load.headroomCpuCores, "cores"),
        short: (load.headroomCpuCores ?? 0) < 0,
      },
      {
        name: tr("wizard.blueprint.resources.memory"),
        total: amount(load.observed?.ramGB, "gb"),
        used: amount(load.observedUsage?.ramGB, "gb"),
        peak: bound("atLeast", load.peakRamGB, "gb"),
        left: bound("atMost", load.headroomRamGB, "gb"),
        short: (load.headroomRamGB ?? 0) < 0,
      },
      {
        name: tr("wizard.blueprint.resources.storage"),
        total: amount(load.observed?.storageGB, "gb"),
        used: amount(load.observedUsage?.storageGB, "gb"),
        peak: tr("wizard.blueprint.resources.unknown"),
        left: amount(load.headroomStorageGB, "gb"),
        short: (load.headroomStorageGB ?? 0) < 0,
      },
    ];
  }
</script>

{#if nodes.length}
  <dl data-testid="blueprint-server-roles">
    {#each nodes as [id, node] (id)}
      {@const platform = report.fit?.platforms?.find(
        (item) => item.nodeRef === id,
      )}
      <div>
        <dt>{serverName(id, report.newHome)}</dt>
        <dd>
          {list(node.roles).map(roleName).join(" · ")}
          {#if platform?.architecture || platform?.system}
            <span class="note"
              >{[platform.system, platform.architecture]
                .filter(Boolean)
                .join(" · ")}</span
            >
          {/if}
        </dd>
      </div>
    {/each}
  </dl>
{/if}
{#if report.fit?.release && report.fit.evidenceRelease}
  <p class="note">
    {tr("wizard.blueprint.resources.versions", {
      release: report.fit.release,
      evidence: report.fit.evidenceRelease,
    })}
  </p>
{/if}
{#if loads.length === 0}
  <p class="note">{tr("wizard.blueprint.notChecked")}</p>
{/if}
{#each loads as load (load.nodeRef)}
  <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
  <div
    class="scroll"
    tabindex="0"
    role="region"
    aria-label={serverName(load.nodeRef, report.newHome)}
  >
    <table>
      <caption>
        {serverName(load.nodeRef, report.newHome)}
      </caption>
      <thead>
        <tr>
          <td></td>
          <th scope="col">{tr("wizard.blueprint.resources.total")}</th>
          <th scope="col">{tr("wizard.blueprint.resources.used")}</th>
          <th scope="col">{tr("wizard.blueprint.resources.peak")}</th>
          <th scope="col">{tr("wizard.blueprint.resources.left")}</th>
        </tr>
      </thead>
      <tbody>
        {#each resourceRows(load) as row (row.name)}
          <tr>
            <th scope="row">{row.name}</th>
            <td>{row.total}</td>
            <td>{row.used}</td>
            <td>{row.peak}</td>
            <td>
              {row.left}
              {#if row.short}
                <strong>{tr("wizard.blueprint.resources.short")}</strong>
              {/if}
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
  {#if list(load.unmeasured).length > 0}
    <p class="note">
      {tr("wizard.blueprint.resources.unmeasured", {
        parts: list(load.unmeasured).map(moduleName).join(", "),
      })}
    </p>
  {/if}
{/each}

<style>
  dl > div {
    display: flex;
    flex-wrap: wrap;
    justify-content: space-between;
    gap: 2px 16px;
    margin-block-end: 6px;
  }
  dt {
    font-weight: 500;
  }
  dd > span {
    display: block;
  }
  .note {
    color: var(--muted-foreground);
    font-size: 12px;
  }
  .scroll:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
    border-radius: 6px;
  }
  .scroll {
    overflow-x: auto;
  }
  table {
    width: 100%;
    border-collapse: collapse;
    font-variant-numeric: tabular-nums;
  }
  caption {
    padding-block: 4px;
    text-align: start;
    font-weight: 600;
  }
  th,
  td {
    padding: 5px 12px 5px 0;
    text-align: start;
    white-space: nowrap;
  }
  :dir(rtl) :is(th, td) {
    padding: 5px 0 5px 12px;
  }
  th {
    color: var(--muted-foreground);
    font-weight: 500;
  }
</style>
