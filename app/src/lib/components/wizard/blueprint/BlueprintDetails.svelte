<script lang="ts">
  import type { Snippet } from "svelte";
  import { Check } from "@lucide/svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";
  import BlueprintResources from "./BlueprintResources.svelte";
  import { list, type BlueprintReport } from "#lib/api/blueprintReport.js";
  import { isLevel } from "#lib/wizard/blueprintRepairs.js";
  import { gapGroups, supportKeys } from "./evidence.js";
  import {
    appName,
    levelName,
    productName,
    rightText,
    serverName,
  } from "./names.js";
  import { changeLines, fieldLines } from "./changes.js";
  import type { Action } from "./actions.js";
  let {
    report,
    actionButton,
  }: {
    report: BlueprintReport;
    actionButton: Snippet<[Action, string]>;
  } = $props();
  const changes = $derived(changeLines(report.changes));
  const fields = $derived(fieldLines(report));
  const migrated = $derived(list(report.update?.migrations).length);
  const choices = $derived(list(report.choices));
  const gaps = $derived(gapGroups(report));
  // Rights are read from the resolved plan: without one they are unknown.
  const rightsKnown = $derived(Boolean(report.planHash));
  const rights = $derived(
    (["required", "given", "not-required"] as const)
      .map((consent) => ({
        consent,
        effects: list(report.effects).filter(
          (effect) => effect.consent === consent,
        ),
      }))
      .filter(({ effects }) => effects.length > 0),
  );
  const sharesData = $derived(
    list(report.effects).some(
      ({ kind, origin }) => kind === "data-sharing" && origin === "blueprint",
    ),
  );
  const removes = $derived(
    changes.some(({ kind, app }) => app && kind === "removed"),
  );
  const dispositionKeys: Record<string, MessageKey> = {
    add: "wizard.blueprint.disposition.add",
    unchanged: "wizard.blueprint.disposition.unchanged",
    updated: "wizard.blueprint.disposition.updated",
    "kept-local": "wizard.blueprint.disposition.keptLocal",
    omitted: "wizard.blueprint.disposition.omitted",
  };
  const outcomeKeys: Record<string, MessageKey> = {
    updated: "wizard.blueprint.outcome.updated",
    "kept-local": "wizard.blueprint.outcome.keptLocal",
    released: "wizard.blueprint.outcome.released",
    conflict: "wizard.blueprint.outcome.conflict",
  };
</script>

<div class="sections">
  <details open={report.status === "ready"}>
    <summary>{tr("wizard.blueprint.section.changes")}</summary>
    <div class="body">
      {#if changes.length === 0 && fields.length === 0}
        <p class="note">
          {tr(
            report.candidate
              ? "wizard.blueprint.changes.none"
              : "wizard.blueprint.notChecked",
          )}
        </p>
      {/if}
      <ul class="plain rows">
        {#each changes as change (`${change.kind}:${change.text}`)}
          <li>
            <span>{change.text}</span>
            <span class="note">
              {tr(`wizard.blueprint.change.${change.kind}`)}
            </span>
          </li>
        {/each}
        {#each fields as field, index (index)}
          <li>
            <span>{field.text}</span>
            <span class="note">
              {field.from === field.to
                ? field.to
                : tr("wizard.blueprint.fromTo", {
                    from: field.from,
                    to: field.to,
                  })}
              · {tr(outcomeKeys[field.outcome] ?? outcomeKeys.updated!)}
            </span>
          </li>
        {/each}
      </ul>
      {#if migrated > 0}
        <p class="note">
          {tr("wizard.blueprint.changes.migrated", { count: migrated })}
        </p>
      {/if}
    </div>
  </details>

  {#if choices.length > 0}
    <details>
      <summary>{tr("wizard.blueprint.section.apps")}</summary>
      <ul class="plain rows body">
        {#each choices as choice (`${choice.group}:${choice.workload}`)}
          <li>
            <span>
              <strong>{appName(choice.workload, choice.group)}</strong>
              <span class="note">{productName(choice.alternative)}</span>
            </span>
            <span class="note">
              {tr(
                dispositionKeys[choice.disposition] ??
                  "wizard.blueprint.unknown",
              )}
              {#if choice.disposition !== "omitted"}
                · {tr("wizard.blueprint.setupLevel", {
                  level: levelName(choice.setupLevel),
                })}
                {#if report.newHome && choice.disposition === "add" && isLevel(choice.setupLevel)}
                  · {tr(`wizard.result.depth.${choice.setupLevel}`)}
                {/if}
                {#if choice.nodeRef}
                  · {serverName(choice.nodeRef, report.newHome)}
                {/if}
                {#if choice.fit && supportKeys[choice.fit.support]}
                  · {tr(supportKeys[choice.fit.support]!)}
                {/if}
              {/if}
            </span>
          </li>
        {/each}
      </ul>
    </details>
  {/if}

  <details>
    <summary>{tr("wizard.blueprint.section.resources")}</summary>
    <div class="body">
      <BlueprintResources {report} />
    </div>
  </details>

  <details>
    <summary>{tr("wizard.blueprint.section.rights")}</summary>
    <div class="body">
      {#if !rightsKnown}
        <p class="note">{tr("wizard.blueprint.notChecked")}</p>
      {:else}
        <p class="note">
          {tr(
            sharesData
              ? "wizard.blueprint.data.shared"
              : "wizard.blueprint.data.notShared",
          )}
          {tr(
            removes
              ? "wizard.blueprint.data.removed"
              : "wizard.blueprint.data.notRemoved",
          )}
        </p>
        {#each rights as { consent, effects } (consent)}
          <h5>
            {#if consent === "given"}
              <Check size={14} aria-hidden="true" />
            {/if}
            {tr(
              consent === "required"
                ? "wizard.blueprint.rights.open"
                : consent === "given"
                  ? "wizard.blueprint.rights.given"
                  : "wizard.blueprint.rights.existing",
            )}
          </h5>
          <ul class="plain rows">
            {#each effects as effect (effect.id)}
              {@const right = rightText(
                effect.id,
                effect.kind,
                effect.workload,
              )}
              <li>
                <span>{right.text}</span>
                {#if right.detail}<span class="note">{right.detail}</span>{/if}
              </li>
            {/each}
          </ul>
        {/each}
      {/if}
    </div>
  </details>

  {#if gaps.length > 0}
    <details>
      <summary>{tr("wizard.blueprint.section.evidence")}</summary>
      <div class="body">
        <p class="note">{tr("wizard.blueprint.gap.meaning")}</p>
        {#each gaps as group (group.key)}
          <h5>{group.title}</h5>
          <ul class="plain rows">
            {#each group.gaps as gap (`${gap.accepted}:${gap.text}`)}
              <li>
                <span>{gap.text}</span>
                {#if gap.accepted}
                  <span class="note">
                    {tr("wizard.blueprint.gap.accepted")}
                  </span>
                {/if}
                {#each gap.actions as action (action.key)}
                  {@render actionButton(action, `${group.title}: ${gap.text}`)}
                {/each}
              </li>
            {/each}
          </ul>
        {/each}
      </div>
    </details>
  {/if}
</div>

<style>
  h5 {
    display: flex;
    align-items: center;
    gap: 6px;
    margin-top: 12px;
    font-size: 12px;
    font-weight: 600;
  }
  .note {
    color: var(--muted-foreground);
    font-size: 12px;
  }
  .plain {
    list-style: none;
    margin: 0;
    padding: 0;
  }
  .sections {
    border-top: 1px solid var(--border);
  }
  details {
    border-bottom: 1px solid var(--border);
  }
  details:last-child {
    border-bottom: 0;
  }
  summary {
    cursor: pointer;
    padding-block: 12px;
    font-weight: 500;
  }
  summary:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
    border-radius: 6px;
  }
  .body {
    padding-bottom: 14px;
  }
  .rows > li {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    justify-content: space-between;
    gap: 2px 16px;
    padding-block: 5px;
  }
</style>
