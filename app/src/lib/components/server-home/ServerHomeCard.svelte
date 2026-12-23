<!--
  ServerHomeCard - the homelab a person installed on this server themselves,
  with the StackKits installer, before they connected it. Its owner adds it to
  their account once. kombify then keeps it in its own folder and brings it to
  its own StackKits version. A homelab that cannot join says why and offers no
  action.
-->
<script lang="ts">
  import { House } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { isMessageKey, tr } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { getJob } from "#lib/api/jobs.js";
  import {
    confirmServerHome,
    type CanonicalServer,
  } from "#lib/api/registry.js";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";

  interface Props {
    server: CanonicalServer;
    onChanged?: () => void | Promise<void>;
    /** Without its own frame, for a place that already has one. */
    plain?: boolean;
  }

  let { server, onChanged, plain = false }: Props = $props();

  const ENDED = ["completed", "failed", "canceled", "cancelled"];
  const POLL_MS = 5_000;

  let confirming = $state(false);
  let error = $state<string | null>(null);
  let progress = $state<number | null>(null);
  let jobError = $state<string | null>(null);

  const home = $derived(server.home);
  const stage = $derived(server.home?.state);
  const jobId = $derived(server.home?.job_id ?? "");
  const canJoin = $derived(
    server.allowed_actions?.includes("join_home") === true,
  );
  const updates = $derived(
    Boolean(
      home?.target_version &&
        home.version &&
        home.target_version !== home.version,
    ),
  );
  const facts = $derived(
    home
      ? [
          { label: tr("serverHome.folder"), value: home.folder },
          { label: tr("serverHome.version"), value: home.version },
        ].filter((fact) => fact.value)
      : [],
  );

  const reason = $derived.by(() => {
    if (!home?.reason) return "";
    const key = `serverHome.reason.${home.reason}`;
    return isMessageKey(key)
      ? tr(key, {
          name: home.name ?? "",
          folder: home.folder ?? "",
          version: home.version ?? "",
        })
      : tr("serverHome.reason.server_not_ready");
  });

  // Follows the job of a homelab that is joining; its end shows in the server.
  $effect(() => {
    const id = jobId;
    const joining = stage === "joining";
    progress = null;
    jobError = null;
    if (!id || (!joining && stage !== "failed")) return;
    let active = true;
    let timer: ReturnType<typeof setInterval> | null = null;
    const stop = () => {
      active = false;
      if (timer) clearInterval(timer);
    };
    const read = async () => {
      if (!active || (joining && document.visibilityState === "hidden")) return;
      try {
        const job = await getJob(id);
        if (!active) return;
        if (!joining) {
          jobError = job.error_details || job.error || null;
          return;
        }
        progress = job.progress ?? 0;
        if (ENDED.includes(job.state)) {
          stop();
          await onChanged?.();
        }
      } catch {
        // The next read answers; the server keeps the last known state.
      }
    };
    void read();
    if (joining) timer = setInterval(() => void read(), POLL_MS);
    return stop;
  });

  async function join() {
    if (!home || confirming) return;
    error = null;
    const accepted = await confirmInApp({
      title: tr("serverHome.confirm.title", { name: home.name ?? "" }),
      message: [
        tr("serverHome.confirm.body", {
          folder: home.folder ?? "",
          server: server.name,
        }),
        updates
          ? tr("serverHome.confirm.update", {
              from: home.version ?? "",
              to: home.target_version ?? "",
            })
          : "",
        tr("serverHome.confirm.pause"),
      ]
        .filter(Boolean)
        .join(" "),
      confirmText: tr("serverHome.join"),
    });
    if (!accepted) return;
    confirming = true;
    try {
      await confirmServerHome(server.id, home);
    } catch (cause) {
      error = parseApiError(cause).message;
    } finally {
      confirming = false;
      await onChanged?.();
    }
  }
</script>

{#if home}
  <section
    data-kx={plain ? undefined : "plate"}
    class={plain ? "" : "p-5"}
    data-testid="server-home"
    data-state={home.state}
    data-reason={home.reason ?? ""}
  >
    <div class="flex items-center gap-2">
      <House class="h-5 w-5 shrink-0 text-primary" aria-hidden="true" />
      <h2 class="min-w-0 truncate text-lg font-semibold text-foreground">
        {home.name || tr("serverHome.title")}
      </h2>
    </div>
    <p class="mt-1 text-sm text-muted-foreground" role="status">
      {tr(`serverHome.state.${home.state}`)}
    </p>

    {#if facts.length > 0}
      <dl class="mt-3 flex flex-wrap gap-x-8 gap-y-2 text-sm">
        {#each facts as fact (fact.label)}
          <div class="min-w-0">
            <dt class="text-xs text-muted-foreground">{fact.label}</dt>
            <dd class="break-all font-mono text-foreground">{fact.value}</dd>
          </div>
        {/each}
      </dl>
    {/if}

    {#if reason}
      <p class="mt-3 text-sm text-foreground" data-testid="server-home-reason">
        {reason}
      </p>
    {/if}

    {#if home.state === "joining"}
      <div class="mt-4 h-2 overflow-hidden rounded-full bg-muted">
        <div
          class="h-full rounded-full bg-primary transition-[width]"
          style={`width: ${Math.max(4, Math.min(100, progress ?? 0))}%`}
          role="progressbar"
          aria-label={tr("serverHome.state.joining")}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={progress ?? 0}
        ></div>
      </div>
    {/if}

    {#if home.state === "failed" && jobError}
      <details class="mt-3 text-xs text-muted-foreground">
        <summary class="cursor-pointer select-none">
          {tr("errorCallout.details")}
        </summary>
        <p class="mt-1 break-words font-mono">{jobError}</p>
      </details>
    {/if}

    {#if error}
      <ErrorCallout
        class="mt-3"
        testId="server-home-error"
        message={tr("serverHome.error")}
        details={error}
      />
    {/if}

    {#if canJoin}
      <Button
        class="mt-4"
        variant="primary"
        size="sm"
        testId="server-home-join"
        disabled={confirming}
        onclick={() => void join()}
      >
        {confirming
          ? tr("serverHome.joining")
          : home.state === "failed"
            ? tr("common.retry")
            : tr("serverHome.join")}
      </Button>
    {/if}
  </section>
{/if}
