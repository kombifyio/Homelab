<script lang="ts">
  import { TriangleAlert } from "@lucide/svelte";
  import type { GuardEvidence, GuardFinding } from "#lib/api/guard.js";
  import { isMessageKey, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import { formatTime } from "./guard-panel-format.js";

  let { evidence }: { evidence: GuardEvidence } = $props();

  const findings = $derived(
    sortedFindings(evidence.extension.security?.findings ?? []),
  );

  // ----- findings -----------------------------------------------------------
  const SEVERITY_RANK: Record<string, number> = {
    critical: 0,
    high: 1,
    medium: 2,
    low: 3,
  };
  function sortedFindings(list: GuardFinding[]): GuardFinding[] {
    const stateRank = (finding: GuardFinding) =>
      finding.state === "drifted" ? 0 : finding.state === "unknown" ? 1 : 2;
    return [...list].sort(
      (a, b) =>
        stateRank(a) - stateRank(b) ||
        (SEVERITY_RANK[a.severity] ?? 9) - (SEVERITY_RANK[b.severity] ?? 9),
    );
  }
  function labelOr(id: string, raw: string): string {
    return isMessageKey(id) ? tr(id) : raw.replace(/[-_]/g, " ");
  }

  const POWER_STATE_KEYS: Record<string, MessageKey> = {
    canceled: "guard.power.state.canceled",
    line: "guard.power.state.line",
    on_battery: "guard.power.state.on_battery",
    shutdown: "guard.power.state.shutdown",
    unknown: "guard.power.state.unknown",
  };

  const POWER_OUTCOME_KEYS: Record<string, MessageKey> = {
    canceled: "guard.power.outcome.canceled",
    failed: "guard.power.outcome.failed",
    pending: "guard.power.outcome.pending",
    running: "guard.power.outcome.running",
    skipped: "guard.power.outcome.skipped",
    succeeded: "guard.power.outcome.succeeded",
  };

  function powerOutcomeLabel(outcome: string): string {
    const key = POWER_OUTCOME_KEYS[outcome];
    return key ? tr(key) : outcome;
  }
  function exceptionText(finding: GuardFinding): string {
    const exception = finding.exception;
    if (!exception) return "";
    const parts = [
      exception.reason,
      exception.approved_by
        ? tr("guard.findings.approvedBy", { name: exception.approved_by })
        : "",
      exception.expires_at
        ? tr("guard.findings.until", { at: formatTime(exception.expires_at) })
        : "",
    ].filter(Boolean);
    return parts.length > 0
      ? tr("guard.findings.exceptionWith", { detail: parts.join(" · ") })
      : tr("guard.findings.exception");
  }
</script>

{#if findings.length > 0}
  <section
    class="mt-5"
    aria-labelledby="guard-findings-title"
    data-testid="guard-findings"
  >
    <h3 id="guard-findings-title" class="text-sm font-semibold text-foreground">
      {tr("guard.findings.title")}
    </h3>
    <ul class="mt-2 flex flex-col gap-2">
      {#each findings as finding, index (finding.control + index)}
        <li
          class="rounded-md border border-border p-3 text-sm"
          data-testid="guard-finding"
        >
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
            <span class="font-mono text-xs text-foreground"
              >{finding.control}</span
            >
            <span
              class="inline-flex items-center gap-1 text-xs font-semibold {finding.state ===
              'drifted'
                ? 'text-warning'
                : 'text-muted-foreground'}"
            >
              {#if finding.state === "drifted"}
                <TriangleAlert class="h-3.5 w-3.5" aria-hidden="true" />
              {/if}
              {labelOr(`guard.findings.state.${finding.state}`, finding.state)}
            </span>
            <span class="text-xs text-muted-foreground">
              {tr("guard.findings.severity", {
                severity: labelOr(
                  `guard.findings.severity.${finding.severity}`,
                  finding.severity,
                ),
              })}
            </span>
          </div>
          {#if finding.expected || finding.observed}
            <dl class="mt-2 grid gap-x-4 gap-y-1 text-xs sm:grid-cols-2">
              {#if finding.expected}
                <div>
                  <dt class="text-muted-foreground">
                    {tr("guard.findings.expected")}
                  </dt>
                  <dd class="font-mono text-foreground">
                    {finding.expected}
                  </dd>
                </div>
              {/if}
              {#if finding.observed}
                <div>
                  <dt class="text-muted-foreground">
                    {tr("guard.findings.observed")}
                  </dt>
                  <dd class="font-mono text-foreground">
                    {finding.observed}
                  </dd>
                </div>
              {/if}
            </dl>
          {/if}
          {#if finding.remediation}
            <p class="mt-2 text-xs text-foreground">
              <span class="font-semibold"
                >{tr("guard.findings.remediation")}</span
              >
              {finding.remediation}
            </p>
          {/if}
          {#if finding.exception}
            <p class="mt-1 text-xs text-muted-foreground">
              {exceptionText(finding)}
            </p>
          {/if}
        </li>
      {/each}
    </ul>
  </section>
{/if}

{#if evidence.extension.connector}
  {@const connector = evidence.extension.connector}
  <section class="mt-5" data-testid="guard-connector">
    <h3 class="text-sm font-semibold">{tr("ui.serverAccess.connector")}</h3>
    <p class="mt-1 text-sm text-muted-foreground">
      {tr(`ui.serverAccess.connectorState.${connector.state}`)}
      {#if connector.observed_at}
        · {tr("guard.power.observed", {
          when: formatTime(connector.observed_at),
        })}
      {/if}
    </p>
  </section>
{/if}

{#if evidence.extension.power}
  {@const power = evidence.extension.power}
  <section class="mt-5" data-testid="guard-power">
    <h3 class="text-sm font-semibold">{tr("guard.power.title")}</h3>
    <p class="mt-1 text-sm text-muted-foreground">
      {tr(POWER_STATE_KEYS[power.state] ?? "guard.power.state.unknown")}
      {#if power.observed_at}
        · {tr("guard.power.observed", {
          when: formatTime(power.observed_at),
        })}
      {/if}
    </p>
    {#if power.charge_percent !== undefined}
      <p class="mt-1 text-sm text-muted-foreground">
        {tr("guard.power.charge", {
          percent: Math.round(power.charge_percent),
        })}
        {#if power.runtime_seconds !== undefined}
          · {tr("guard.power.runtime", {
            minutes: Math.round(power.runtime_seconds / 60),
          })}
        {/if}
      </p>
    {/if}
    {#if power.steps && power.steps.length > 0}
      <p class="mt-3 text-xs font-medium uppercase text-muted-foreground">
        {tr("guard.power.steps")}
      </p>
      <ul class="mt-1 space-y-1 text-sm">
        {#each power.steps as step (step.name)}
          <li class="flex flex-wrap items-baseline gap-2">
            <span class="font-medium">
              {labelOr(`guard.power.step.${step.name}`, step.name)}
            </span>
            <span class="text-muted-foreground">
              {powerOutcomeLabel(step.outcome)}
            </span>
            {#if step.detail}
              <span class="text-xs text-muted-foreground">{step.detail}</span>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
    {#if power.cancel_reason}
      <p class="mt-2 text-sm text-muted-foreground">
        {tr("guard.power.canceledBecause", {
          reason: labelOr(
            `guard.power.reason.${power.cancel_reason}`,
            power.cancel_reason,
          ),
        })}
      </p>
    {/if}
    {#if power.host_requested_at}
      <p class="mt-2 text-sm text-muted-foreground">
        {tr("guard.power.hostRequested", {
          when: formatTime(power.host_requested_at),
        })}
      </p>
    {/if}
    <p class="mt-2 text-xs text-muted-foreground">
      {tr("guard.power.evidence")}
    </p>
  </section>
{/if}
