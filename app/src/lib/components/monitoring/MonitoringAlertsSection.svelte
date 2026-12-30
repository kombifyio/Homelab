<script lang="ts">
  import { AlertTriangle } from "@lucide/svelte";
  import type { AlertState } from "#lib/api/monitoring.js";
  import type { CanonicalServer } from "#lib/api/registry.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { serverDetailHref } from "#lib/server-links.js";
  import { findAlertServer, formatStamp } from "./monitoring-helpers.js";

  interface Props {
    alerts: AlertState[];
    alertsUnavailable: boolean;
    inventoryById: Record<string, CanonicalServer>;
    onRetry: () => void;
  }

  let { alerts, alertsUnavailable, inventoryById, onRetry }: Props = $props();
</script>

<!-- Alerts: what is firing right now, from the monitor's alert states. The
     rail flyout and the dashboard's Alerts tile land here. -->
<section
  id="alerts"
  class="mb-4 scroll-mt-4 rounded-lg border border-border bg-card p-4"
  data-testid="monitoring-section-alerts"
  aria-labelledby="monitoring-alerts-title"
>
  <div class="mb-3 flex flex-wrap items-center justify-between gap-3">
    <h2
      id="monitoring-alerts-title"
      class="text-sm font-semibold text-foreground"
    >
      {tr("nav.monitoring.alerts")}
    </h2>
    <span class="text-[11.5px] text-muted-foreground">
      {tr("monitoring.alertsHint")}
    </span>
  </div>
  {#if alertsUnavailable}
    <ErrorCallout
      tone="warning"
      class="mb-3"
      message={tr("monitoring.alertsUnavailable")}
      {onRetry}
      testId="monitoring-alerts-unavailable"
    />
  {/if}
  {#if alerts.length === 0}
    {#if !alertsUnavailable}
      <p
        class="text-sm text-muted-foreground"
        data-testid="monitoring-no-alerts"
      >
        {tr("monitoring.noAlerts")}
      </p>
    {/if}
  {:else}
    <ul class="flex flex-col divide-y divide-border">
      {#each alerts as alert (alert.rule.name + alert.rule.expr)}
        {@const affected = findAlertServer(alert, inventoryById)}
        <li
          class="flex flex-wrap items-start gap-x-3 gap-y-1 py-2.5 first:pt-0 last:pb-0"
          data-testid="monitoring-alert-row"
          data-severity={alert.rule.severity}
        >
          <AlertTriangle
            class="mt-0.5 h-4 w-4 shrink-0 {alert.rule.severity === 'critical'
              ? 'text-destructive'
              : 'text-warning'}"
            aria-hidden="true"
          />
          <div class="min-w-0 flex-1">
            <p class="text-[13px] font-medium text-foreground">
              {alert.rule.message || alert.rule.name}
            </p>
            <p class="text-[11.5px] text-muted-foreground">
              {#if affected}
                <a
                  class="text-primary hover:underline"
                  href={serverDetailHref({
                    serverId: affected.id,
                    deploymentId: affected.kit_deployment_id,
                  })}>{affected.name}</a
                >
                ·
              {/if}
              {tr("monitoring.alertSince", {
                time: formatStamp(
                  alert.active_since ?? alert.fired_at ?? undefined,
                ),
              })}
            </p>
          </div>
          <span
            data-kx="status"
            data-status={alert.rule.severity === "critical" ? "error" : "warn"}
            class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
            >{alert.rule.severity}</span
          >
        </li>
      {/each}
    </ul>
  {/if}
</section>
