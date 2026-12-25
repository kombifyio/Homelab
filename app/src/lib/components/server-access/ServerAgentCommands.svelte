<script lang="ts">
  import { untrack } from "svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { listJobs, type JobDetail } from "#lib/api/jobs.js";
  import { tr, formatDateTime, type MessageKey } from "#lib/i18n.svelte.js";

  /**
   * What agents ran on this server over SSH: the owner's receipts, newest
   * first (StackKits ADR-0058). Without a receipt nothing is shown, because
   * most servers never have one.
   */
  let { serverId, stackId }: { serverId: string; stackId: string } = $props();

  const PAGE = 100;
  const AGENTS: Record<string, string> = {
    "root.workbench-orchestrator": "Kubi",
    "root.server-manager": "Server Manager",
  };
  const OUTCOMES: Record<string, MessageKey> = {
    refused: "ui.serverCommands.refused",
    failed: "ui.serverCommands.failed",
    timed_out: "ui.serverCommands.timedOut",
  };

  type Receipt = { id: string; at: string; fields: Record<string, unknown> };
  let receipts = $state<Receipt[]>([]);
  let page = $state(0);
  let more = $state(false);
  let loading = $state(false);
  let failed = $state(false);
  let generation = 0;

  const text = (value: unknown): string =>
    typeof value === "string" ? value : "";

  function receiptOf(job: JobDetail): Receipt[] {
    const fields = typeof job.result === "object" ? job.result : undefined;
    return fields && fields.server_id === serverId
      ? [{ id: job.id, at: text(fields.started_at) || job.created_at, fields }]
      : [];
  }

  function outcome(fields: Record<string, unknown>): string {
    const named = OUTCOMES[text(fields.outcome)];
    const code = fields.exit_code;
    if (typeof code === "number" && code !== 0 && fields.outcome !== "timed_out")
      return tr("ui.serverCommands.doneExit", { code });
    if (named) return tr(named);
    return tr(
      fields.outcome === "succeeded"
        ? "ui.serverCommands.done"
        : "ui.serverCommands.running",
    );
  }

  async function load(next: number) {
    const mine = ++generation;
    loading = true;
    failed = false;
    try {
      const found = await listJobs({
        type: "agent-terminal.ssh",
        kitDeploymentId: stackId,
        page: next,
        perPage: PAGE,
      });
      if (mine !== generation) return;
      const seen = new Set(next === 1 ? [] : receipts.map(({ id }) => id));
      const added = found.items
        .flatMap(receiptOf)
        .filter(({ id }) => !seen.has(id));
      receipts = next === 1 ? added : [...receipts, ...added];
      page = next;
      more = found.items.length === PAGE;
    } catch {
      if (mine === generation) failed = true;
    }
    if (mine === generation) loading = false;
  }

  $effect(() => {
    if (serverId && stackId) untrack(() => void load(1));
    return () => {
      generation += 1;
    };
  });
</script>

{#if receipts.length > 0 || failed || more}
  <section
    class="mb-6"
    aria-labelledby="server-agent-commands"
    data-testid="server-agent-commands"
  >
    <h3
      id="server-agent-commands"
      class="mb-2 text-sm font-medium text-muted-foreground"
    >
      {tr("ui.serverCommands.title")}
    </h3>
    <ul class="divide-y divide-border">
      {#each receipts as { id, at, fields } (id)}
        <li class="py-3 text-sm">
          <div class="flex flex-wrap items-baseline justify-between gap-x-3">
            <p class="font-medium text-foreground">
              {AGENTS[text(fields.agent_instance)] ??
                text(fields.agent_instance)}
              ·
              {tr(
                fields.purpose === "repair"
                  ? "ui.serverCommands.repaired"
                  : "ui.serverCommands.looked",
              )}
              · {outcome(fields)}
            </p>
            <span class="text-xs text-muted-foreground">
              {formatDateTime(at)}
            </span>
          </div>
          {#if text(fields.command)}
            <!-- A command keeps its own direction: it neither turns nor is turned by the page. -->
            <pre
              dir="ltr"
              class="mt-1 whitespace-pre-wrap font-mono text-xs text-foreground [overflow-wrap:anywhere] [unicode-bidi:isolate]"><code
                >{text(fields.command)}</code
              ></pre>
          {:else}
            <p class="mt-1 text-muted-foreground">
              {tr("ui.serverCommands.notRecorded")}
            </p>
          {/if}
        </li>
      {/each}
    </ul>
    {#if failed}
      <p class="text-sm text-warning" role="status">
        {tr("ui.serverCommands.loadFailed")}
      </p>
    {/if}
    {#if more}
      <Button
        variant="ghost"
        size="sm"
        disabled={loading}
        onclick={() => void load(page + 1)}
      >
        {tr("ui.serverCommands.older")}
      </Button>
    {/if}
  </section>
{/if}
