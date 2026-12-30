<script lang="ts">
  import { formatPercent, tr } from "#lib/i18n.svelte.js";
  import { statusLabel } from "#lib/server-card-adapter.js";
  import { statusKind } from "./operations.js";
  import type { DashboardOperations } from "./types.js";

  interface Props {
    operations: DashboardOperations | null;
    rolloutStep: string | null | undefined;
  }

  let { operations, rolloutStep }: Props = $props();
</script>

<section
  data-kx="plate"
  class="p-5"
  data-testid="runtime-lifecycle-progress"
  aria-label={tr("ui.homelab.rolloutProgress")}
>
  <div class="flex items-start justify-between gap-4">
    <div>
      <p class="text-sm font-medium text-foreground">
        {tr("ui.homelab.runtimeRollout")}
      </p>
      <p class="mt-1 text-sm text-muted-foreground">
        {rolloutStep ??
          tr("ui.homelabDashboardPage.thePersistedRolloutIsWaiting")}
      </p>
    </div>
    <span
      data-kx="status"
      data-status={statusKind(operations?.currentJob?.state || "pending")}
      class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
    >
      {statusLabel(operations?.currentJob?.state || "pending")}
    </span>
  </div>
  <div class="mt-4 h-2 overflow-hidden rounded-full bg-muted">
    <div
      class="h-full rounded-full bg-primary transition-[width]"
      style={`width: ${Math.max(0, Math.min(100, operations?.currentJob?.progress ?? 0))}%`}
    ></div>
  </div>
  <div
    class="mt-2 flex flex-wrap justify-between gap-2 text-xs text-muted-foreground"
  >
    <span>
      {tr("ui.homelab.phase", {
        phase: statusLabel(
          operations?.runtimeLifecycle?.current_phase ||
            operations?.currentJob?.step ||
            "pending",
        ),
      })}
    </span>
    <span>{formatPercent(operations?.currentJob?.progress ?? 0)}</span>
  </div>
</section>
