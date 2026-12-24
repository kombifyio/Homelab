<!--
  HomeRestore - the server of a homelab that kombify operates is gone. The
  homelab's own page says so. While the provider may still have the server, the
  first offer starts it again; the other one brings the homelab back from its
  backup onto a new server. The same place then shows how far it is and, once
  the homelab answers again, what is left to do. It is hidden while the server
  answers. A link from elsewhere (`/dashboard?restore=<deployment>`) opens the
  preview, or says why nothing can be brought back.

  Homelab decides everything (GET/POST home-restore); this component words its
  codes and sends the one request the answer names. An unknown code falls back
  to a general sentence with the code under the technical details.
-->
<script lang="ts">
  import { onMount, type Snippet } from "svelte";
  import {
    ArrowRight,
    Check,
    ChevronRight,
    Circle,
    KeyRound,
    LoaderCircle,
    Minus,
    MonitorSmartphone,
    RotateCcw,
    ServerOff,
    TriangleAlert,
    Users,
    Vault,
  } from "@lucide/svelte";
  import { Button as LinkButton } from "@kombiverselabs/ui/primitives";
  import {
    continueHomeRestore,
    getHomeRestore,
    startHomeRestore,
    type HomeRestore,
    type HomeRestoreAction,
  } from "#lib/api/homeRestore.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { startGatewayStepUp } from "#lib/auth/gateway-auth.js";
  import { cloudVaultHref } from "#lib/cloud-links.js";
  import { ownTabHref } from "#lib/embedded-navigation.js";
  import Modal from "#lib/components/Modal.svelte";
  import CopyKey from "#lib/components/server-drives/CopyKey.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatRelative } from "#lib/dashboard/time.js";
  import { formatDateTime, isMessageKey, tr } from "#lib/i18n.svelte.js";
  import { planHref } from "#lib/support/plan.js";

  type HomeRestoreState = "hidden" | "offer" | "refused" | "running" | "done";

  interface Props {
    stackId: string;
    /** Shown above the title when the person has several homelabs. */
    name?: string;
    /** The server is no longer in the inventory, not merely silent. */
    serverGone?: boolean;
    /** Opened through a link: refusals show, and the preview opens. */
    asked?: boolean;
    /** When the newest rollout of this homelab failed, if it did. */
    failedAt?: string | null;
    /** The way on from such a failure where the restore names none itself. */
    failureHelp?: Snippet;
    /** What this place shows now, so the page can step back. */
    onState?: (state: HomeRestoreState) => void;
    onChanged?: () => void | Promise<void>;
  }

  let {
    stackId,
    name = "",
    serverGone = false,
    asked = false,
    failedAt = null,
    failureHelp,
    onState,
    onChanged,
  }: Props = $props();

  const RUNNING_POLL_MS = 5_000;
  const IDLE_POLL_MS = 30_000;
  /** One request cuts the old server off within 85 seconds, or the next does. */
  const CUT_OFF_MS = 100_000;
  const CUT_OFF_TURNS = 3;
  const DONE_SHOWN_MS = 14 * 24 * 60 * 60 * 1000;
  const RESUME_MARKER = "kombify.homelab.home-restore-resume";
  const RESUME_MAX_AGE_MS = 10 * 60 * 1000;
  /**
   * Reasons that are no news on the homelab's page: the server answers or did
   * minutes ago, the page already shows what runs or that it is switched off,
   * or kombify never operated this server.
   */
  const QUIET = new Set([
    "old_server_answers",
    "server_recently_seen",
    "server_switched_off",
    "server_setup_running",
    "restore_running",
    "own_hardware",
    "several_servers",
  ]);

  /** What a plan lacks for the new server; the way on is the plan. */
  const PLAN = ["subscription_paused", "subscription_ended", "plan_too_small"];

  let view = $state<HomeRestore | null>(null);
  /** The code of a refusal that came without a view. */
  let refused = $state("");
  let previewOpen = $state(false);
  let starting = $state(false);
  let continuing = $state(false);
  /** The server was told to start; it needs minutes until it answers. */
  let restarted = $state(false);
  let notice = $state<{ text: string; details?: string; ownTab?: boolean } | null>(
    null,
  );
  let doneSeen = $state(false);
  /** How many reads in a row showed the present phase. */
  let phaseReads = $state(0);
  const sent = new Set<string>();
  /** The key of a request Homelab wants repeated exactly as it was. */
  let sameKey = "";

  const run = $derived(view?.restore);
  const running = $derived(
    Boolean(view && run && !["none", "restored"].includes(view.phase)),
  );
  const reason = $derived(view?.reason_code || refused);
  const answers = $derived(view?.server?.answers === true);
  const mode = $derived.by<HomeRestoreState>(() => {
    if (running) return "running";
    if (view?.available && view.copy) return "offer";
    if (view?.phase === "restored" && answers && run?.restored_at) {
      const age = Date.now() - Date.parse(run.restored_at);
      if (!doneSeen && age < DONE_SHOWN_MS) return "done";
      return "hidden";
    }
    // Not offered here at all: nothing to say, not even to a link.
    if (!reason || reason === "restore_unavailable") return "hidden";
    if (asked) return "refused";
    // A server that never reported was never a home; its failed setup shows
    // where it always did. A gone server whose owner holds the backup key still
    // needs the way back to its access file even after its row is gone.
    return !QUIET.has(reason) &&
      !answers &&
      (Boolean(view?.server?.last_seen_at) ||
        (reason === "owner_holds_key" && Boolean(view?.server?.gone)))
      ? "refused"
      : "hidden";
  });

  // ── What stopped a running restore, and the one thing that continues it ──
  const cutOffStuck = $derived(
    view?.phase === "closing_old_server" &&
      !starting &&
      Boolean(
        run?.last_error ||
          (run && Date.now() - Date.parse(run.started_at) > CUT_OFF_MS),
      ),
  );
  const paused = $derived(running && PLAN.includes(view?.reason_code ?? ""));
  /** The new server answers and nothing has been set up on it yet. */
  const setUpDue = $derived(
    view?.phase === "ready_to_restore" &&
      view.next?.action === "restore" &&
      !view.reason_code &&
      !run?.last_error &&
      !notice,
  );
  const needsHelp = $derived(
    view?.phase === "starting_server" &&
      !view.next &&
      Boolean(
        failedAt && run && Date.parse(failedAt) > Date.parse(run.started_at),
      ),
  );
  const stopped = $derived(
    running &&
      !continuing &&
      (paused ||
        needsHelp ||
        cutOffStuck ||
        Boolean(notice) ||
        // Homelab names a request here only where it no longer goes on alone.
        (Boolean(view?.next) &&
          view?.phase !== "closing_old_server" &&
          // The server is up and nothing puts the backup on it: the set-up
          // ended early. Two reads, so the moment between two jobs is not one.
          (view?.phase !== "ready_to_restore" || !setUpDue || phaseReads > 1))),
  );

  const STEPS = ["old_server", "new_server", "data", "apps"] as const;
  const step = $derived.by(() => {
    switch (view?.phase) {
      case "closing_old_server":
      case "removing_old_server":
        return 0;
      case "server_needed":
      case "starting_server":
        return 1;
      default:
        return run?.result ? 3 : 2;
    }
  });

  // ── The preview ─────────────────────────────────────────────────────────
  interface Item {
    id: string;
    text: string;
  }
  /** Codes in the order Homelab sends them; one this build cannot word is left out. */
  function items(codes: string[]): Item[] {
    return codes.flatMap((code) => {
      const key = `homeRestore.item.${code}`;
      return isMessageKey(key) ? [{ id: code, text: tr(key) }] : [];
    });
  }
  const AFTERWARDS = new Set(["device_connections", "member_access"]);
  const comesBack = $derived<Item[]>([
    ...items(view?.comes_back ?? []),
    ...(view?.photos ?? [])
      .filter((photo) => photo.comes_back)
      .map((photo) => ({
        id: `photos-${photo.app}`,
        text: tr("homeRestore.item.photos", { app: appName(photo.app) }),
      })),
  ]);
  const lost = $derived<Item[]>([
    ...(view?.photos ?? [])
      .filter((photo) => !photo.comes_back)
      .map((photo) => ({
        id: `photos-${photo.app}`,
        text: tr(
          photo.reason === "not_in_plan"
            ? "homeRestore.item.photosNotInPlan"
            : "homeRestore.item.photosNoCopy",
          { app: appName(photo.app) },
        ),
      })),
    ...items(
      (view?.does_not_come_back ?? []).filter((code) => !AFTERWARDS.has(code)),
    ),
  ]);
  const afterwards = $derived(
    items(
      (view?.does_not_come_back ?? []).filter((code) => AFTERWARDS.has(code)),
    ),
  );

  function appName(app: string): string {
    return app.charAt(0).toUpperCase() + app.slice(1);
  }

  function reasonText(code: string): string {
    if (code === "server_starting") return tr("homeRestore.serverStarting");
    if (code === "server_limit") return tr("homeRestore.reason.no_server_available");
    const key = `homeRestore.reason.${code}`;
    return isMessageKey(key) ? tr(key) : tr("homeRestore.reason.other");
  }

  function reasonOf(cause: unknown): string {
    const details = parseApiError(cause).details as
      | { reason_code?: unknown }
      | null
      | undefined;
    return typeof details?.reason_code === "string" ? details.reason_code : "";
  }

  // ── Reading ─────────────────────────────────────────────────────────────
  function show(next: HomeRestore) {
    phaseReads = next.phase === view?.phase ? phaseReads + 1 : 1;
    const came = view && view.phase !== "restored" && next.phase === "restored";
    view = next;
    refused = "";
    doneSeen = next.restore ? wasSeen(next.restore.id) : false;
    if (next.restore && next.phase !== "none") previewOpen = false;
    if (came) void onChanged?.();
  }

  let reading = false;
  async function read() {
    if (reading) return;
    reading = true;
    try {
      show(await getHomeRestore(stackId));
    } catch (cause) {
      const code =
        reasonOf(cause) ||
        (parseApiError(cause).status === 404
          ? "restore_unavailable"
          : "restore_state_unavailable");
      // The last known state stays, unless there is nothing to show any more;
      // without one only a link needs an answer.
      if (view && code !== "restore_unavailable") return;
      view = null;
      refused = code;
    } finally {
      reading = false;
    }
  }

  // ── Starting and continuing ─────────────────────────────────────────────
  /** `resumed` is the key of the start that a second factor interrupted. */
  async function start(resumed = "") {
    const copyAt =
      (view?.next?.body?.copy_at as string | undefined) ?? view?.copy?.at;
    if (!copyAt || starting) return;
    starting = true;
    notice = null;
    const key = resumed || crypto.randomUUID();
    try {
      show(await startHomeRestore(stackId, copyAt, key));
      for (
        let turn = 1;
        turn < CUT_OFF_TURNS &&
        view?.phase === "closing_old_server" &&
        !view.restore?.last_error;
        turn++
      ) {
        show(await startHomeRestore(stackId, copyAt, crypto.randomUUID()));
      }
      await onChanged?.();
    } catch (cause) {
      const code = reasonOf(cause);
      if (code.endsWith("step_up_required")) {
        if (!resumed && (await stepUp(copyAt, key))) return;
        notice = { text: tr("ui.privilegedRoute.stepUpUnavailable"), ownTab: true };
      } else if (code === "restore_running") {
        await read();
      } else if (code) {
        await read();
        notice = { text: reasonText(code), details: code };
      } else {
        // No answer is not a refusal: the start may well be running.
        await read();
        if (!running)
          notice = {
            text: tr("homeRestore.startFailed"),
            details: parseApiError(cause).message,
          };
      }
    } finally {
      starting = false;
    }
  }

  /**
   * Sets the new server up by itself the first time: the owner already
   * confirmed all of it. The key names the restore and the server, so two open
   * pages start one set-up, not two. After a failure the owner sends it again,
   * with a key of its own.
   */
  async function proceed(again = false) {
    const next = view?.next;
    if (!run || continuing) return;
    // Homelab may have gone on since the failure this answers.
    if (!next) return void (notice = null);
    if (next.action === "continue") return start();
    const base = `home-restore-${run.id}-${run.attempts}-${next.action}-${run.server_id ?? ""}`;
    if (!again && sent.has(base)) return;
    sent.add(base);
    continuing = true;
    notice = null;
    const key = again ? sameKey || `${base}-${crypto.randomUUID()}` : base;
    sameKey = "";
    try {
      await continueHomeRestore(next, key);
      await onChanged?.();
    } catch (cause) {
      const details = parseApiError(cause).details as
        | { retry_scope?: unknown }
        | null
        | undefined;
      if (details?.retry_scope === "exact_same_idempotency_key") sameKey = key;
      notice = {
        text: tr("homeRestore.stopped.body"),
        details: parseApiError(cause).message,
      };
    } finally {
      await read();
      continuing = false;
    }
  }

  /** Starts the silent or switched-off server; nothing else changes. */
  async function startServer(action: HomeRestoreAction) {
    if (continuing) return;
    continuing = true;
    notice = null;
    try {
      await continueHomeRestore(action, `home-start-${crypto.randomUUID()}`);
      restarted = true;
      await onChanged?.();
    } catch (cause) {
      notice = {
        text: tr("homeRestore.serverStartFailed"),
        details: parseApiError(cause).message,
      };
    } finally {
      await read();
      continuing = false;
    }
  }

  $effect(() => {
    if (setUpDue) void proceed();
  });
  $effect(() => onState?.(mode));
  $effect(() => {
    if (mode !== "offer") previewOpen = false;
  });

  // ── The second factor ───────────────────────────────────────────────────
  // The same sign-in as for the recovery code: it comes back to this place and
  // sends exactly the start this browser asked for minutes ago, once.
  function storage(kind: "session" | "local"): Storage | null {
    try {
      return kind === "session" ? sessionStorage : localStorage;
    } catch {
      return null;
    }
  }


  async function stepUp(copyAt: string, key: string): Promise<boolean> {
    try {
      storage("session")?.setItem(
        RESUME_MARKER,
        JSON.stringify({ stackId, copyAt, key, at: Date.now() }),
      );
    } catch {
      // Without storage the owner confirms again after the sign-in.
    }
    const left = await startGatewayStepUp({ returnTo: ownTabHref(stackId) }).catch(
      () => false,
    );
    if (!left) storage("session")?.removeItem(RESUME_MARKER);
    return left;
  }

  function resume() {
    let marker: {
      stackId?: string;
      copyAt?: string;
      key?: string;
      at?: number;
    } | null = null;
    try {
      marker = JSON.parse(storage("session")?.getItem(RESUME_MARKER) ?? "null");
    } catch {
      marker = null;
    }
    if (marker?.stackId !== stackId) return;
    storage("session")?.removeItem(RESUME_MARKER);
    const age = Date.now() - (marker.at ?? 0);
    if (age < 0 || age > RESUME_MAX_AGE_MS) return;
    // Once, and only while this very start is still open: another tab may have
    // sent it in the meantime, or a newer backup may have arrived.
    const seen =
      view?.next?.action === "continue"
        ? view.next.body.copy_at
        : view?.available
          ? view.copy?.at
          : undefined;
    if (marker.key && marker.copyAt && marker.copyAt === seen)
      void start(marker.key);
  }

  // ── Once it is back ─────────────────────────────────────────────────────
  const seenKey = (id: string) => `homelab:home-restore-seen:${id}`;
  function wasSeen(id: string): boolean {
    try {
      return storage("local")?.getItem(seenKey(id)) === "1";
    } catch {
      return false;
    }
  }
  function markSeen() {
    if (!run) return;
    doneSeen = true;
    try {
      storage("local")?.setItem(seenKey(run.id), "1");
    } catch {
      // It shows again after a reload, for at most two weeks.
    }
  }

  const missing = $derived(run?.result?.missing ?? []);

  onMount(() => {
    let timer: ReturnType<typeof setTimeout>;
    let ended = false;
    const tick = async () => {
      if (document.visibilityState !== "hidden") await read();
      if (!ended)
        timer = setTimeout(
          tick,
          running || starting ? RUNNING_POLL_MS : IDLE_POLL_MS,
        );
    };
    void read().then(() => {
      if (ended) return;
      if (asked && view?.available) previewOpen = true;
      resume();
      timer = setTimeout(tick, running ? RUNNING_POLL_MS : IDLE_POLL_MS);
    });
    const shown = () => {
      if (document.visibilityState === "visible") void read();
    };
    document.addEventListener("visibilitychange", shown);
    return () => {
      ended = true;
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", shown);
      onState?.("hidden");
    };
  });

  const ICONS = {
    offer: { icon: ServerOff, tone: "bg-warning/15 text-warning" },
    refused: { icon: ServerOff, tone: "bg-warning/15 text-warning" },
    stopped: { icon: TriangleAlert, tone: "bg-destructive/10 text-destructive" },
    running: { icon: RotateCcw, tone: "bg-primary/10 text-primary" },
    done: { icon: Check, tone: "bg-success/15 text-success" },
  };
  const look = $derived(
    ICONS[stopped ? "stopped" : mode === "hidden" ? "offer" : mode],
  );
  const title = $derived.by(() => {
    if (mode === "done") return tr("homeRestore.done.title");
    if (stopped) return tr("homeRestore.stopped.title");
    if (mode === "running") return tr("homeRestore.running.title");
    if (reason === "server_switched_off") return tr("homeRestore.switchedOff");
    if (view?.server && !answers && reason === "server_recently_seen")
      return tr("homeRestore.silent");
    if (!view?.server || answers || QUIET.has(reason))
      return tr("homeRestore.action");
    return tr(
      view.server.gone || (serverGone && !view.restart)
        ? "homeRestore.gone"
        : "homeRestore.silent",
    );
  });
  const line = $derived.by(() => {
    if (mode === "offer" || mode === "refused") {
      if (notice && !previewOpen) return notice.text;
      if (restarted && view?.restart) return tr("homeRestore.serverStarting");
    }
    if (mode === "offer")
      return tr("homeRestore.offer", { when: formatDateTime(view!.copy!.at) });
    if (mode === "refused") return reasonText(reason);
    if (mode === "done")
      return tr("homeRestore.asOf", {
        when: formatDateTime(run?.result?.copy_at ?? run!.restored_at!),
      });
    if (paused) return notice?.text ?? reasonText(view!.reason_code!);
    if (stopped) return notice?.text ?? tr("homeRestore.stopped.body");
    // Homelab waits for the limit of new servers and then goes on by itself.
    if (reason === "server_limit") return tr("homeRestore.running.limit");
    return tr(
      step < 2 || view?.phase === "ready_to_restore"
        ? "homeRestore.running.back"
        : "homeRestore.running.leave",
    );
  });
  const technical = $derived(
    stopped || (notice && !previewOpen)
      ? notice?.details || run?.last_error || ""
      : mode === "refused" && reasonText(reason) === tr("homeRestore.reason.other")
        ? reason
        : "",
  );
</script>

{#snippet list(heading: string, entries: Item[], Icon: typeof Check, tone: string)}
  {#if entries.length > 0}
    <div>
      <h3 class="text-sm font-semibold text-foreground">{heading}</h3>
      <ul class="mt-2 space-y-1.5">
        {#each entries as entry (entry.id)}
          <li class="flex items-start gap-2 text-sm text-foreground/90">
            <Icon class="mt-0.5 size-4 shrink-0 {tone}" aria-hidden="true" />
            <span class="min-w-0">{entry.text}</span>
          </li>
        {/each}
      </ul>
    </div>
  {/if}
{/snippet}

{#snippet todo(Icon: typeof Check, text: string, href = "", external = false)}
  <li>
    <svelte:element
      this={href ? "a" : "div"}
      class="flex items-center gap-3 py-2.5 text-sm text-foreground {href
        ? 'transition-colors hover:text-primary'
        : ''}"
      {...href ? { href } : {}}
      {...external ? { target: "_blank", rel: "noopener" } : {}}
    >
      <Icon class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
      <span class="min-w-0 flex-1">{text}</span>
      {#if href}
        <ChevronRight
          class="size-4 shrink-0 text-muted-foreground rtl:rotate-180"
          aria-hidden="true"
        />
      {/if}
    </svelte:element>
  </li>
{/snippet}

{#if mode !== "hidden"}
  {@const Icon = look.icon}
  <section
    data-kx="plate"
    class="p-4 sm:p-5"
    aria-labelledby="home-restore-title-{stackId}"
    data-testid="home-restore"
    data-state={stopped ? "stopped" : mode}
    data-phase={view?.phase}
    data-reason={reason}
  >
    <!-- Done is a small way out beside the title, not an action of its own. -->
    <div
      class="flex gap-4 sm:flex-row sm:items-center {mode === 'done'
        ? 'items-start'
        : 'flex-col'}"
    >
      <div class="flex min-w-0 flex-1 items-start gap-3">
        <span
          class="grid size-10 shrink-0 place-items-center rounded-full {look.tone}"
        >
          <Icon class="size-5" aria-hidden="true" />
        </span>
        <div class="min-w-0" role="status">
          {#if name}
            <p class="truncate text-xs text-muted-foreground">{name}</p>
          {/if}
          <h2
            id="home-restore-title-{stackId}"
            class="text-lg leading-tight font-semibold text-foreground"
          >
            {title}
          </h2>
          <p class="mt-1 text-sm text-muted-foreground">
            {line}
            {#if (mode === "offer" || mode === "refused") && !answers && view?.server?.last_seen_at}
              <span class="whitespace-nowrap">
                {tr("homeRestore.lastSeen", {
                  when: formatRelative(view.server.last_seen_at),
                })}
              </span>
            {/if}
          </p>
        </div>
      </div>

      {#if (mode === "offer" || mode === "refused") && view?.restart}
        <Button
          variant="primary"
          class="w-full sm:w-auto"
          testId="home-restore-start-server"
          disabled={continuing}
          onclick={() => view?.restart && void startServer(view.restart)}
        >
          {continuing ? tr("homeRestore.starting") : tr("homeRestore.startServer")}
        </Button>
      {/if}
      {#if mode === "offer"}
        <Button
          variant={view?.restart ? "secondary" : "primary"}
          class="w-full sm:w-auto"
          testId="home-restore-open"
          onclick={() => {
            notice = null;
            previewOpen = true;
          }}
        >
          {tr("homeRestore.action")}
        </Button>
      {:else if PLAN.includes(reason) && (mode === "refused" || paused)}
        <LinkButton
          variant={view?.restart ? "secondary" : "primary"}
          href={planHref()}
          target="_blank"
          rel="noopener"
          >{tr(
            reason === "subscription_paused"
              ? "homeRestore.subscription"
              : "maintenance.choosePlan",
          )}</LinkButton
        >
        {#if paused && !notice?.ownTab && view?.next?.action === "continue"}
          {@render goOn("secondary")}
        {/if}
      {:else if mode === "refused" && reason === "restore_state_unavailable"}
        <Button variant="secondary" size="sm" onclick={() => void read()}>
          {tr("common.retry")}
        </Button>
      {:else if stopped && !needsHelp && !notice?.ownTab && (view?.next || notice)}
        {@render goOn("primary")}
      {:else if mode === "done"}
        <Button variant="secondary" size="sm" testId="home-restore-done" onclick={markSeen}>
          {tr("homeRestore.done.close")}
        </Button>
      {/if}
    </div>

    {#if mode === "running"}
      <ol
        class="mt-4 grid gap-2.5 sm:grid-cols-4 sm:gap-4"
        data-testid="home-restore-steps"
      >
        {#each STEPS as id, index (id)}
          {@const state =
            index < step ? "done" : index > step ? "ahead" : stopped ? "stopped" : "now"}
          <li
            class="flex items-center gap-2 text-sm sm:border-t-2 sm:pt-2.5 {state === 'done'
              ? 'text-foreground sm:border-primary'
              : state === 'now'
                ? 'font-medium text-foreground sm:border-primary/50'
                : state === 'stopped'
                  ? 'font-medium text-foreground sm:border-destructive'
                  : 'text-muted-foreground sm:border-border'}"
            aria-current={index === step ? "step" : undefined}
            data-state={state}
          >
            {#if state === "done"}
              <Check class="size-4 shrink-0 text-primary" aria-hidden="true" />
            {:else if state === "now"}
              <LoaderCircle
                class="size-4 shrink-0 text-primary motion-safe:animate-spin"
                aria-hidden="true"
              />
            {:else if state === "stopped"}
              <TriangleAlert
                class="size-4 shrink-0 text-destructive"
                aria-hidden="true"
              />
            {:else}
              <Circle class="size-4 shrink-0 opacity-50" aria-hidden="true" />
            {/if}
            <span class="min-w-0">{tr(`homeRestore.step.${id}`)}</span>
          </li>
        {/each}
      </ol>
    {/if}

    <!-- kombify cannot open this backup; the owner can, without the server. -->
    {#if mode === "refused" && reason === "owner_holds_key"}
      <CopyKey {stackId} lost={view?.restart ? "silent" : "gone"} />
    {/if}

    {#if needsHelp && failureHelp}
      <div class="mt-4">{@render failureHelp()}</div>
    {/if}

    {#if notice?.ownTab && mode === "running"}
      {@render ownTab()}
    {/if}

    {#if mode === "done"}
      <ul class="mt-3 divide-y divide-border/60 border-t border-border/60">
        {#each missing as item (item.app)}
          {@render todo(TriangleAlert, tr("homeRestore.done.missing", { app: appName(item.app) }))}
        {/each}
        {@render todo(MonitorSmartphone, tr("homeRestore.done.devices"))}
        {#if (run?.result?.people_suspended ?? 0) > 0}
          {@render todo(Users, tr("homeRestore.done.people"), "/actors")}
        {/if}
        {@render todo(
          KeyRound,
          tr("homeRestore.done.recovery"),
          `/settings?tab=homelab&kit_deployment_id=${encodeURIComponent(stackId)}`,
        )}
        {#if (run?.result?.deliver_again ?? 0) > 0}
          {@render todo(Vault, tr("homeRestore.done.vault"), cloudVaultHref(), true)}
        {/if}
      </ul>
    {/if}

    {#if technical}
      <details class="mt-3 text-xs text-muted-foreground">
        <summary class="cursor-pointer select-none">
          {tr("errorCallout.details")}
        </summary>
        <p class="mt-1 break-words font-mono" dir="ltr">{technical}</p>
      </details>
    {/if}
  </section>
{/if}

{#snippet goOn(variant: "primary" | "secondary")}
  <Button
    {variant}
    class="w-full sm:w-auto"
    testId="home-restore-continue"
    disabled={starting}
    onclick={() => void proceed(true)}
  >
    {starting
      ? tr("homeRestore.starting")
      : tr(
          view?.next?.action === "start_server"
            ? "homeRestore.startServer"
            : "homeRestore.continue",
        )}
  </Button>
{/snippet}

{#snippet choosePlan()}
  <a
    class="mt-2 inline-block text-sm font-medium text-primary underline-offset-4 hover:underline"
    href={planHref()}
    target="_blank"
    rel="noopener">{tr("maintenance.choosePlan")}</a
  >
{/snippet}

{#snippet ownTab()}
  <a
    class="mt-2 inline-block text-sm font-medium text-primary underline-offset-4 hover:underline"
    href={ownTabHref(stackId)}
    target="_blank"
    rel="noopener">{tr("homeRestore.ownTab")}</a
  >
{/snippet}

{#if previewOpen && view?.copy && mode === "offer"}
  <Modal
    title={tr("homeRestore.preview.title")}
    description={tr("homeRestore.asOf", { when: formatDateTime(view.copy.at) })}
    maxWidth="xl"
    testId="home-restore-preview"
    onClose={() => {
      if (!starting) previewOpen = false;
    }}
  >
    <div class="space-y-5">
      {#if notice}
        <div
          {@attach (box) => box.scrollIntoView({ block: "nearest" })}
          class="rounded-md border border-warning/40 bg-warning/10 p-3 text-sm text-foreground"
          role="alert"
          data-testid="home-restore-notice"
        >
          <p>{notice.text}</p>
          {#if notice.ownTab}{@render ownTab()}{/if}
          {#if PLAN.includes(notice.details ?? "")}{@render choosePlan()}{/if}
        </div>
      {/if}
      <div class="grid gap-5 sm:grid-cols-2">
        {@render list(tr("homeRestore.preview.back"), comesBack, Check, "text-success")}
        {@render list(tr("homeRestore.preview.lost"), lost, Minus, "text-muted-foreground")}
      </div>
      {@render list(
        tr("homeRestore.preview.after"),
        afterwards,
        ArrowRight,
        "text-primary rtl:rotate-180",
      )}
      <div class="space-y-2.5 border-t border-border pt-4 text-sm text-foreground">
        <p class="flex items-start gap-2">
          <KeyRound class="mt-0.5 size-4 shrink-0 text-primary" aria-hidden="true" />
          <span class="min-w-0">{tr("homeRestore.preview.kombifyOpens")}</span>
        </p>
        <p class="flex items-start gap-2">
          <ServerOff class="mt-0.5 size-4 shrink-0 text-warning" aria-hidden="true" />
          <span class="min-w-0">{tr("homeRestore.preview.oldServer")}</span>
        </p>
      </div>
    </div>
    {#snippet footer()}
      <Button
        variant="secondary"
        disabled={starting}
        onclick={() => (previewOpen = false)}
      >
        {tr("common.cancel")}
      </Button>
      <Button
        variant="primary"
        testId="home-restore-start"
        disabled={starting}
        onclick={() => void start()}
      >
        {starting ? tr("homeRestore.starting") : tr("homeRestore.preview.confirm")}
      </Button>
    {/snippet}
  </Modal>
{/if}
