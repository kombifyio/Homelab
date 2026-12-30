<script lang="ts">
  /**
   * The preview of a blueprint on this homelab: whether it can go ahead, what
   * is left to decide and what it would change. It only shows a report and
   * hands one repair at a time to its parent, which applies it and previews
   * again.
   */
  import { tick } from "svelte";
  import {
    CircleAlert,
    CircleCheck,
    CircleHelp,
    GitFork,
    OctagonX,
    ShieldCheck,
  } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";
  import {
    list,
    type BlueprintRepair,
    type BlueprintReport as Report,
  } from "#lib/api/blueprintReport.js";
  import { isLevel, type SetupLimit } from "#lib/wizard/blueprintRepairs.js";
  import {
    blueprintRefusalReason,
    canApplyBlueprintReport,
  } from "./gallery-model.js";
  import { decisionGroups } from "./decisions.js";
  import { supportKeys } from "./evidence.js";
  import type { Action } from "./actions.js";
  import BlueprintSetup from "./BlueprintSetup.svelte";
  import BlueprintDetails from "./BlueprintDetails.svelte";
  let {
    report,
    limit,
    busy,
    onrepair,
    onapply,
  }: {
    report: Report;
    /** Offered beside the findings: the same file with less setup. */
    limit?: SetupLimit;
    busy: boolean;
    onrepair: (repair: BlueprintRepair | "limit") => Promise<void>;
    /** Called only after explicit approval on an eligible ready report. */
    onapply?: (report: Report) => void | Promise<void>;
  } = $props();

  const uid = $props.id();
  let heading = $state<HTMLHeadingElement>();
  let approvalConfirmed = $state(false);
  const approvalDigest = $derived(report.approval?.digest ?? "");
  $effect(() => {
    void approvalDigest;
    approvalConfirmed = false;
  });

  const statusKey = $derived(
    report.status === "ready"
      ? "ready"
      : report.status === "decisions-needed"
        ? "decisions"
        : "cannot",
  );
  const groups = $derived(decisionGroups(report));
  const supportHelpKeys: Record<string, MessageKey> = {
    supported: "wizard.blueprint.support.supportedHelp",
    "compatible-by-composition": "wizard.blueprint.support.compatibleHelp",
    unverified: "wizard.blueprint.support.unverifiedHelp",
    incompatible: "wizard.blueprint.support.incompatibleHelp",
  };
  const pubStatusKeys: Record<string, MessageKey> = {
    listed: "wizard.blueprint.status.listed",
    revoked: "wizard.blueprint.status.revoked",
    withdrawn: "wizard.blueprint.status.withdrawn",
    stale: "wizard.blueprint.status.stale",
  };
  const support = $derived(report.fit?.support ?? "");
  const refusal = $derived(blueprintRefusalReason(report));
  const eligibleToApply = $derived(canApplyBlueprintReport(report));
  const ancestors = $derived(list(report.publication?.ancestors));
  const shortDigest = $derived(
    approvalDigest.length > 22
      ? `${approvalDigest.slice(0, 19)}…`
      : approvalDigest,
  );
  async function send(repair: BlueprintRepair | "limit", event: MouseEvent) {
    if (busy) return;
    const previous = report;
    const button = event.currentTarget;
    const hadFocus = button === document.activeElement;
    await onrepair(repair);
    await tick();
    // Disabling a pending button can move focus to the body. Respect a
    // deliberate move elsewhere while waiting for the preview.
    if (
      document.activeElement !== document.body &&
      document.activeElement !== button
    )
      return;
    if (previous !== report) heading?.focus();
    else if (hadFocus && button instanceof HTMLElement && button.isConnected)
      button.focus();
  }
</script>

{#snippet actionButton(action: Action, about: string)}
  <Button
    size="sm"
    variant={action.primary ? "primary" : "secondary"}
    disabled={busy}
    ariaLabel={about ? `${action.label}: ${about}` : undefined}
    testId="blueprint-repair"
    onclick={(event) => send(action.repair, event)}
  >
    {action.label}
  </Button>
{/snippet}

<section
  class="report"
  aria-labelledby="{uid}-title"
  data-testid="blueprint-report"
  data-status={report.status}
>
  <header>
    <div class="status">
      {#if statusKey === "ready"}
        <CircleCheck size={22} aria-hidden="true" />
      {:else if statusKey === "decisions"}
        <CircleHelp size={22} aria-hidden="true" />
      {:else}
        <OctagonX size={22} aria-hidden="true" />
      {/if}
      <h3 id="{uid}-title" tabindex="-1" bind:this={heading}>
        {tr(`wizard.blueprint.status.${statusKey}`)}
      </h3>
    </div>
    <p role="status">
      {busy
        ? tr("wizard.blueprint.checking")
        : tr(`wizard.blueprint.next.${statusKey}`)}
    </p>
    {#if supportKeys[support]}
      <p class="support" data-testid="blueprint-support">
        <ShieldCheck size={16} aria-hidden="true" />
        <span>
          <strong>{tr(supportKeys[support])}.</strong>
          {tr(supportHelpKeys[support]!)}
        </span>
      </p>
    {/if}
    <p class="note">{tr("wizard.blueprint.previewOnly")}</p>
  </header>

  {#if report.publication}
    {@const pub = report.publication}
    <section class="provenance" data-testid="blueprint-provenance">
      <div class="provenance-head">
        <strong>
          {pub.publication.publisher}/{pub.publication.id}@{pub.publication.version}
        </strong>
        <span class="trust-pill" data-trust={pub.status}>
          {tr(pubStatusKeys[pub.status] ?? "wizard.blueprint.unknown")}
        </span>
      </div>
      <dl class="provenance-grid">
        <div>
          <dt>{tr("wizard.blueprint.provenance.publisher")}</dt>
          <dd>{pub.publication.publisher}</dd>
        </div>
        <div>
          <dt>{tr("wizard.blueprint.provenance.version")}</dt>
          <dd>{pub.publication.version}</dd>
        </div>
        <div>
          <dt>{tr("wizard.blueprint.provenance.license")}</dt>
          <dd>{pub.publication.license}</dd>
        </div>
      </dl>
      <p class="note">
        {tr("wizard.blueprint.provenance.indexMeta", {
          sequence: String(pub.sequence),
          expires: pub.expiresAt.slice(0, 10),
        })}
      </p>
      {#if ancestors.length > 0}
        <p class="lineage">
          <GitFork size={13} aria-hidden="true" />
          <span>{tr("wizard.blueprint.provenance.lineage")}:</span>
          {ancestors
            .map(
              (ancestor) =>
                `${ancestor.publisher}/${ancestor.id}@${ancestor.version} (${ancestor.license})`,
            )
            .join(" ← ")}
        </p>
      {/if}
    </section>
  {:else if report.retainedPublication}
    {@const prior = report.retainedPublication.publication}
    <p class="note" data-testid="blueprint-retained-provenance">
      {tr("wizard.blueprint.provenance.retained", {
        name: `${prior.publisher}/${prior.id}@${prior.version}`,
        license: prior.license,
      })}
    </p>
  {/if}

  <BlueprintSetup
    {limit}
    localDefault={report.newHome && isLevel(report.binding.setupLevel)
      ? report.binding.setupLevel
      : undefined}
    {busy}
    oncheck={(event) => send("limit", event)}
  />

  {#if groups.length > 0}
    <div class="decisions" data-testid="blueprint-decisions">
      {#each groups as group (group.key)}
        <section class="group" aria-labelledby="{uid}-{group.key}">
          <h4 id="{uid}-{group.key}">{group.title}</h4>
          {#if group.help}<p class="note">{group.help}</p>{/if}
          <ul class="plain">
            {#each group.decisions as decision (decision.key)}
              <li class="decision">
                <div class="words">
                  <span class="tag" data-severity={decision.severity}>
                    {#if decision.severity === "blocked"}
                      <OctagonX size={13} aria-hidden="true" />
                    {:else if decision.severity === "evidence"}
                      <CircleAlert size={13} aria-hidden="true" />
                    {:else}
                      <CircleHelp size={13} aria-hidden="true" />
                    {/if}
                    {tr(`wizard.blueprint.severity.${decision.severity}`)}
                  </span>
                  <p class="what">{decision.title}</p>
                  {#if decision.detail}
                    <p class="note">{decision.detail}</p>
                  {/if}
                  {#if decision.levels.length > 0}
                    <ul class="plain levels">
                      {#each decision.levels as level (level.app)}
                        <li>
                          {tr("wizard.blueprint.levelChange", level)}
                        </li>
                      {/each}
                    </ul>
                    <p class="note">{tr("wizard.blueprint.levelsNext")}</p>
                  {/if}
                  {#if decision.sides}
                    <dl class="sides">
                      <div>
                        <dt>{tr("wizard.blueprint.side.mine")}</dt>
                        <dd>{decision.sides.mine}</dd>
                      </div>
                      <div>
                        <dt>{tr("wizard.blueprint.side.blueprint")}</dt>
                        <dd>{decision.sides.blueprint}</dd>
                      </div>
                    </dl>
                  {/if}
                  {#each decision.guidance as line (line)}
                    <p class="note">{line}</p>
                  {/each}
                </div>
                {#if decision.actions.length > 0}
                  <div class="actions">
                    {#each decision.actions as action (action.key)}
                      {@render actionButton(
                        action,
                        [decision.title, decision.detail]
                          .filter(Boolean)
                          .join(" "),
                      )}
                    {/each}
                  </div>
                {/if}
              </li>
            {/each}
          </ul>
          {#if group.omissions.length > 0}
            <div class="omit">
              <span class="note">{tr("wizard.blueprint.orOmit")}</span>
              {#each group.omissions as action (action.key)}
                {@render actionButton(action, "")}
              {/each}
            </div>
          {/if}
        </section>
      {/each}
    </div>
  {/if}
  <BlueprintDetails {report} {actionButton} />

  {#if onapply}
    <section class="apply-box" data-testid="blueprint-approval-box">
      {#if eligibleToApply}
        <h4>{tr("wizard.blueprint.apply.title")}</h4>
        <label class="approve-check">
          <input
            type="checkbox"
            data-testid="blueprint-approval-checkbox"
            bind:checked={approvalConfirmed}
            disabled={busy}
          />
          <span>
            {tr("wizard.blueprint.apply.confirm", { digest: shortDigest })}
          </span>
        </label>
        <div>
          <Button
            size="sm"
            variant="primary"
            disabled={busy || !approvalConfirmed}
            testId="blueprint-apply-action"
            onclick={() => onapply(report)}
          >
            {tr("wizard.blueprint.apply.action")}
          </Button>
        </div>
      {:else if refusal && refusal !== "unready"}
        <p class="refusal" role="alert" data-testid="blueprint-apply-refused">
          <OctagonX size={15} aria-hidden="true" />
          <span>
            {tr(
              refusal === "revoked"
                ? "wizard.blueprint.apply.blockedRevoked"
                : refusal === "withdrawn"
                  ? "wizard.blueprint.apply.blockedWithdrawn"
                  : refusal === "stale"
                    ? "wizard.blueprint.apply.blockedStale"
                    : "wizard.blueprint.apply.blockedIncompatible",
            )}
          </span>
        </p>
      {/if}
    </section>
  {/if}
</section>

<style>
  .report {
    display: grid;
    gap: 16px;
    border: 1px solid var(--border);
    border-radius: var(--radius-panel, 18px);
    padding: 16px 18px;
    background: var(--card);
    color: var(--foreground);
    font-size: 13px;
    line-height: 1.55;
    overflow-wrap: anywhere;
  }
  header {
    display: grid;
    gap: 6px;
  }
  .status {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .status > :global(svg),
  .support > :global(svg) {
    flex: none;
  }
  [data-status="ready"] .status > :global(svg) {
    color: var(--success);
  }
  [data-status="decisions-needed"] .status > :global(svg) {
    color: var(--primary);
  }
  [data-status="cannot-deploy"] .status > :global(svg) {
    color: var(--destructive);
  }
  h3 {
    font-size: 16px;
    font-weight: 600;
  }
  h3:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 3px;
  }
  h4 {
    font-size: 14px;
    font-weight: 600;
  }
  .note {
    color: var(--muted-foreground);
    font-size: 12px;
  }
  .support {
    display: flex;
    align-items: flex-start;
    gap: 6px;
    color: var(--muted-foreground);
  }
  .support strong {
    color: var(--foreground);
    font-weight: 600;
  }
  .plain {
    list-style: none;
    margin: 0;
    padding: 0;
  }
  .decisions {
    display: grid;
    gap: 14px;
  }
  .group {
    border-top: 1px solid var(--border);
    padding-top: 14px;
  }
  .decision {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px 16px;
    padding-block: 10px;
  }
  .words {
    flex: 1 1 260px;
    min-width: 0;
  }
  .what {
    font-weight: 500;
  }
  .tag {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    color: var(--muted-foreground);
    font-size: 11px;
  }
  .tag[data-severity="blocked"] {
    color: var(--destructive);
  }
  .levels {
    margin-top: 4px;
  }
  .sides {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 20px;
    margin-top: 4px;
  }
  .sides dt {
    color: var(--muted-foreground);
    font-size: 11px;
  }
  .actions,
  .omit {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }
  .provenance {
    display: grid;
    gap: 8px;
    border-radius: 12px;
    border: 1px solid var(--border);
    background: color-mix(in oklab, var(--muted) 45%, transparent);
    padding: 12px 14px;
  }
  .provenance-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }
  .provenance-grid {
    display: flex;
    flex-wrap: wrap;
    gap: 8px 20px;
    margin: 0;
  }
  .provenance-grid dt {
    font-size: 11px;
    color: var(--muted-foreground);
  }
  .provenance-grid dd {
    margin: 0;
    font-weight: 500;
  }
  .trust-pill {
    border-radius: 999px;
    padding: 2px 9px;
    font-size: 11px;
    font-weight: 600;
    border: 1px solid var(--border);
    background: var(--background);
  }
  .trust-pill[data-trust="listed"] {
    color: var(--success);
    border-color: color-mix(in oklab, var(--success) 40%, var(--border));
  }
  .trust-pill[data-trust="revoked"],
  .trust-pill[data-trust="withdrawn"] {
    color: var(--destructive);
    border-color: color-mix(in oklab, var(--destructive) 40%, var(--border));
  }
  .lineage {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 5px;
    font-size: 12px;
    color: var(--muted-foreground);
    margin: 0;
  }
  .apply-box {
    display: grid;
    gap: 10px;
    border-top: 1px solid var(--border);
    padding-top: 14px;
  }
  .approve-check {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    cursor: pointer;
    font-size: 12.5px;
  }
  .approve-check input {
    margin-top: 3px;
  }
  .refusal {
    display: flex;
    align-items: center;
    gap: 8px;
    color: var(--destructive);
    font-weight: 500;
    margin: 0;
  }
</style>
