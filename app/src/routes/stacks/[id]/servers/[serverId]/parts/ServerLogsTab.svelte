<script lang="ts">
  import type { CanonicalServer } from "#lib/api/registry.js";
  import type { RuntimeLogEntry } from "#lib/api/runtime-logs.js";
  import type { StackServerDetailsPayload } from "#lib/api/stacks.js";
  import ServerAgentCommands from "#lib/components/server-access/ServerAgentCommands.svelte";
  import { formatDateTime, tr } from "#lib/i18n.svelte.js";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { TerminalSquare } from "@lucide/svelte";
  import {
    runtimeLogKey,
    runtimeLogLevelClass,
  } from "./server-detail-helpers.js";

  interface Props {
    stackId: string | undefined;
    serverId: string | undefined;
    details: StackServerDetailsPayload;
    canonicalServer: CanonicalServer | null;
    runtimeLogs: RuntimeLogEntry[];
    runtimeLogsError: string | null;
  }

  let {
    stackId,
    serverId,
    details,
    canonicalServer,
    runtimeLogs,
    runtimeLogsError,
  }: Props = $props();
</script>

<!-- Boxless section (operator direction 2026-08-19) -->
<section>
  <div class="mb-4 flex items-center gap-2">
    <TerminalSquare class="h-5 w-5 text-primary" />
    <h2 class="text-lg font-semibold text-foreground">
      {tr("ui.stacksIdServersServerId.logs")}
    </h2>
  </div>
  {#if stackId && serverId}
    <ServerAgentCommands
      serverId={canonicalServer?.id || details.server.server_id || serverId}
      {stackId}
    />
  {/if}
  {#if runtimeLogsError}
    <p class="mb-3 text-sm text-warning">{runtimeLogsError}</p>
  {/if}
  {#if runtimeLogs.length > 0}
    <div
      class="mb-5 max-h-[32rem] space-y-2 overflow-y-auto font-mono text-xs"
      data-testid="runtime-live-logs"
    >
      {#each runtimeLogs as log (runtimeLogKey(log))}
        <div class="rounded-lg border border-border bg-background/60 p-3">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class={runtimeLogLevelClass(log.level)}
              >{log.level.toUpperCase()} · {log.source || "runtime"}</span
            >
            <span class="text-muted-foreground"
              >{formatDateTime(log.timestamp)}</span
            >
          </div>
          <p class="mt-1 whitespace-pre-wrap break-words text-foreground">
            {log.message}
          </p>
          {#if log.job_id}
            <p class="mt-1 text-muted-foreground">
              {tr("ui.serverDetail.jobLabel", { id: log.job_id })}
            </p>
          {/if}
        </div>
      {/each}
    </div>
  {:else if details.logs.length === 0}
    <EmptyState
      size="inline"
      title={tr("ui.stacksIdServersServerId.noServerInstallerOrStackkits")}
    />
  {/if}
  {#if details.logs.length > 0}
    <h3 class="mb-2 text-sm font-medium text-muted-foreground">
      {tr("ui.stacksIdServersServerId.activityHistory")}
    </h3>
    <div class="space-y-2">
      {#each details.logs as log (log.id || `${log.created}-${log.action}`)}
        <div class="rounded-lg bg-muted/40 p-3 text-sm">
          <div class="flex items-center justify-between gap-3">
            <p class="font-medium text-foreground">{log.action}</p>
            <span class="text-xs text-muted-foreground">
              {String(log.created || "")}
            </span>
          </div>
          <p class="mt-1 text-muted-foreground">
            {String(log.details || "")}
          </p>
        </div>
      {/each}
    </div>
  {/if}
</section>
