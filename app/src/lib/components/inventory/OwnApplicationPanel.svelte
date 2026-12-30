<!--
  An app StackKits runs as an own application (adopted with Stack it or created
  on the server): what it is called and for, its signed state, health from the
  last status observation, image, and the data copy of its latest tag update with its size, Restore and
  Discard. Every change is reviewed on the server first and approved once.
-->
<script lang="ts">
  import {
    isMessageKey,
    tr,
    formatDateTime,
    type MessageKey,
  } from "#lib/i18n.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import type { CanonicalService } from "#lib/api/services.js";
  import {
    ownApplicationGrants,
    ownApplicationHealth,
    ownApplicationReason,
    refreshOwnApplicationStatus,
    runOwnApplicationBackup,
    runOwnApplicationCheckpoint,
    runOwnApplicationPower,
    runOwnApplicationRemove,
  } from "#lib/services/own-application.js";
  import { byteSize } from "#lib/services/stack-it-plan.js";
  import { features, getDefaultEnabled } from "#lib/stores/features.js";
  import OwnApplicationProfileDialog from "./OwnApplicationProfileDialog.svelte";

  let {
    component,
    onChanged,
  }: {
    component: CanonicalService;
    onChanged: () => Promise<void>;
  } = $props();

  let busy = $state(false);
  let error = $state<string | null>(null);
  let editingProfile = $state(false);

  const allFeatures = features.allFeatures;
  const profileOn = $derived(
    $allFeatures.get("own_application_creation")?.enabled ??
      getDefaultEnabled("own_application_creation"),
  );
  const own = $derived(component.own_application);
  const status = $derived(own?.status);
  const security = $derived(own?.security);
  const monitoring = $derived(own?.monitoring);
  const securityLine = $derived(securityText());
  const checkpoint = $derived(status?.checkpoint);
  const health = $derived(ownApplicationHealth(component));
  const showCheckpoint = $derived(
    checkpoint && checkpoint.state !== "discarded" && checkpoint.state !== "planned",
  );

  const NOT_ASSESSABLE_KEYS: Record<string, MessageKey> = {
    rpm_not_supported: "ui.ownApp.security.reason.rpm",
    no_package_database: "ui.ownApp.security.reason.noPackages",
    unsupported_os: "ui.ownApp.security.reason.unsupported",
    release_not_indexed: "ui.ownApp.security.reason.release",
    package_database_unreadable: "ui.ownApp.security.reason.unreadable",
    package_set_truncated: "ui.ownApp.security.reason.unreadable",
    guard_read_failed: "ui.ownApp.security.reason.unreadable",
    agent_capability_missing: "ui.ownApp.security.reason.guard",
  };
  const MONITORING_KEYS: Record<string, MessageKey> = {
    pending: "ui.ownApp.monitoring.pending",
    monitoring_not_reported: "ui.ownApp.monitoring.pending",
    monitoring_not_active: "ui.ownApp.monitoring.notActive",
    monitoring_auth_required: "ui.ownApp.monitoring.authRequired",
    monitoring_unreachable: "ui.ownApp.monitoring.unreachable",
    monitoring_failed: "ui.ownApp.monitoring.unreachable",
    monitoring_ambiguous: "ui.ownApp.monitoring.ambiguous",
    monitoring_release_unavailable: "ui.ownApp.monitoring.release",
  };

  // The assessment line: coverage always travels with "no known
  // vulnerabilities"; a container that could not be read is never clean.
  function securityText(): string {
    if (!security || security.status === "pending") return tr("ui.ownApp.security.pending");
    if (security.status === "unavailable") return tr("ui.ownApp.security.unavailable");
    if (security.status === "not_assessable") {
      const key = NOT_ASSESSABLE_KEYS[security.reason_code ?? ""] ?? "ui.ownApp.security.reason.guard";
      return tr("ui.ownApp.security.notAssessable", { reason: tr(key) });
    }
    const sets = security.coverage?.assessed ?? [];
    const count = sets.reduce((sum, set) => sum + set.packages, 0);
    const ecosystem = sets.map((set) => set.ecosystem).join(", ");
    const counts = security.counts ?? { total: 0, high: 0, unrated: 0 };
    let line =
      counts.total === 0
        ? tr("ui.ownApp.security.clean", { count, ecosystem })
        : tr("ui.ownApp.security.found", { total: counts.total, count, ecosystem, high: counts.high });
    if (counts.unrated > 0) line += " · " + tr("ui.ownApp.security.unrated", { unrated: counts.unrated });
    return line;
  }

  function monitoringText(): string {
    if (monitoring?.registered) return tr("ui.ownApp.monitoring.registered");
    return tr(MONITORING_KEYS[monitoring?.reason_code ?? "pending"] ?? "ui.ownApp.monitoring.unreachable");
  }

  async function act(run: () => Promise<string | null>) {
    busy = true;
    error = null;
    try {
      error = await run();
      await onChanged();
    } finally {
      busy = false;
    }
  }

  const HEALTH_KEYS: Record<string, MessageKey> = {
    healthy: "ui.ownApp.health.healthy",
    running: "ui.ownApp.health.running",
    starting: "ui.ownApp.health.starting",
    stopped: "ui.ownApp.health.stopped",
    unhealthy: "ui.ownApp.health.unhealthy",
    unknown: "ui.ownApp.health.unknown",
  };
  const CHECKPOINT_STATE_KEYS: Record<string, MessageKey> = {
    kept: "ui.ownApp.checkpointState.kept",
    restored: "ui.ownApp.checkpointState.restored",
    restoring: "ui.ownApp.checkpointState.restoring",
    retained: "ui.ownApp.checkpointState.retained",
    taken: "ui.ownApp.checkpointState.taken",
  };

  function checkpointStateLabel(state: string): string {
    const key = CHECKPOINT_STATE_KEYS[state];
    return key ? tr(key) : state;
  }

  function stateLabel(state?: string): string {
    if (!state) return tr("ui.ownApp.health.unknown");
    const key = `ui.ownApp.state.${state}`;
    return isMessageKey(key) ? tr(key) : state;
  }
</script>

{#if own}
  <section
    class="space-y-3 rounded-xl border border-border/70 bg-card p-4 text-sm"
    data-testid="own-application-panel"
  >
    <div class="flex items-center justify-between gap-3">
      <h2 class="text-base font-semibold text-foreground">{tr("ui.ownApp.title")}</h2>
      <div class="flex flex-wrap justify-end gap-2">
        {#if profileOn && status?.state !== "removed"}
          <Button
            variant="secondary"
            size="sm"
            disabled={busy}
            onclick={() => (editingProfile = true)}
            testId="own-app-profile">{tr("ui.ownApp.profile.button")}</Button
          >
        {/if}
        {#if ownApplicationGrants(component, "status")}
          <Button
            variant="secondary"
            size="sm"
            disabled={busy}
            onclick={() => act(() => refreshOwnApplicationStatus(component))}
            testId="own-app-status">{tr("ui.ownApp.checkStatus")}</Button
          >
        {/if}
      </div>
    </div>

    {#if own.profile?.summary}
      <p class="break-words text-foreground" data-testid="own-app-summary">
        {own.profile.summary}
      </p>
    {/if}

    {#if status?.state !== "removed"}
      <p class="text-muted-foreground" data-testid="own-app-support">
        {tr("ui.ownApp.support")}
      </p>
    {/if}

    {#if own.reason_code && own.actions.length === 0}
      <p class="text-muted-foreground">{ownApplicationReason(own.reason_code)}</p>
    {/if}

    <dl class="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5">
      <dt class="text-muted-foreground">{tr("ui.ownApp.state")}</dt>
      <dd>{stateLabel(status?.state)}</dd>
      <dt class="text-muted-foreground">{tr("ui.ownApp.health")}</dt>
      <dd data-testid="own-app-health">
        {tr(
          health === "unknown" && status?.at
            ? "ui.ownApp.health.unreported"
            : (HEALTH_KEYS[health] ?? "ui.ownApp.health.unknown"),
        )}
        {#if status?.at}<span class="text-xs text-muted-foreground">
            · {formatDateTime(status.at)}</span
          >{/if}
      </dd>
      {#if status?.source_image || status?.image}
        <dt class="text-muted-foreground">{tr("ui.ownApp.image")}</dt>
        <dd class="break-all font-mono text-xs">
          {status?.source_image || status?.image}
        </dd>
      {/if}
      <dt class="text-muted-foreground">
        {tr("ui.ownApp.securityObservability")}
      </dt>
      <dd data-testid="own-app-security-observability">
        {#if security}
          {securityLine}
          {#if security?.findings?.some((finding) => finding.high)}
            <ul class="mt-1 space-y-0.5 text-xs" data-testid="own-app-security-findings">
              {#each security.findings.filter((finding) => finding.high) as finding (finding.id)}
                <li>
                  <a class="font-mono underline" href={finding.url} target="_blank" rel="noopener noreferrer">{finding.id}</a>
                  · {finding.package} {finding.installed}{#if finding.cvss !== undefined}
                    · CVSS {finding.cvss}{/if}{#if finding.fixed_version}
                    · {tr("ui.ownApp.security.fixed", { version: finding.fixed_version })}{/if}
                </li>
              {/each}
            </ul>
          {/if}
        {:else}
          {tr("ui.ownApp.integration.disabled")}
        {/if}
      </dd>
      <dt class="text-muted-foreground">
        {tr("ui.ownApp.monitoringIntegration")}
      </dt>
      <dd data-testid="own-app-monitoring-integration">
        {monitoring ? monitoringText() : tr("ui.ownApp.integration.disabled")}
      </dd>
    </dl>

    {#if showCheckpoint && checkpoint}
      <div
        class="space-y-2 rounded-lg border border-border/70 bg-background/40 p-3"
        data-testid="own-app-checkpoint"
      >
        <p class="font-medium text-foreground">{tr("ui.ownApp.checkpoint")}</p>
        <p>
          {tr("ui.ownApp.checkpointLine", {
            size: byteSize(checkpoint.retained_bytes),
            date: checkpoint.at ? formatDateTime(checkpoint.at) : "?",
          })}
        </p>
        <p class="text-xs text-muted-foreground">
          {checkpointStateLabel(checkpoint.state)}
        </p>
        <div class="flex flex-wrap gap-2">
          {#if ownApplicationGrants(component, "checkpoint_rollback")}
            <Button
              variant="secondary"
              size="sm"
              disabled={busy}
              onclick={() => act(() => runOwnApplicationCheckpoint(component, "rollback"))}
              testId="own-app-restore-data">{tr("ui.ownApp.restoreData")}</Button
            >
          {/if}
          {#if ownApplicationGrants(component, "checkpoint_discard")}
            <Button
              variant="destructive"
              size="sm"
              disabled={busy}
              onclick={() => act(() => runOwnApplicationCheckpoint(component, "discard"))}
              testId="own-app-discard">{tr("ui.ownApp.discard")}</Button
            >
          {/if}
        </div>
      </div>
    {/if}

    <div class="flex flex-wrap gap-2">
      {#if ownApplicationGrants(component, "rollback")}
        <Button
          variant="secondary"
          size="sm"
          disabled={busy}
          onclick={() => act(() => runOwnApplicationPower(component, "rollback"))}
          testId="own-app-rollback">{tr("ui.ownApp.rollback")}</Button
        >
      {/if}
      {#if ownApplicationGrants(component, "backup")}
        <Button
          variant="secondary"
          size="sm"
          disabled={busy}
          onclick={() => act(() => runOwnApplicationBackup(component))}
          testId="own-app-backup">{tr("ui.ownApp.backup")}</Button
        >
      {/if}
      {#if ownApplicationGrants(component, "remove")}
        <Button
          variant="destructive"
          size="sm"
          disabled={busy}
          onclick={() => act(() => runOwnApplicationRemove(component))}
          testId="own-app-remove">{tr("ui.ownApp.remove.button")}</Button
        >
      {/if}
    </div>

    {#if busy}<p role="status" class="text-muted-foreground">
        {tr("ui.ownApp.waiting")}
      </p>{/if}
    {#if error}<ErrorCallout message={error} />{/if}
  </section>
  {#if editingProfile}
    <OwnApplicationProfileDialog
      {component}
      onClose={() => (editingProfile = false)}
      onSaved={onChanged}
    />
  {/if}
{/if}
