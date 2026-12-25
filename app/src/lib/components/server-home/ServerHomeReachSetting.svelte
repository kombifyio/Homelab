<script lang="ts">
  /**
   * Where the person uses the home on this server: only at home, or at home and
   * on the go. One confirmation starts the switch; it runs on the server, and
   * this row says where it stands. A home that cannot be switched shows none.
   */
  import { onDestroy, untrack } from "svelte";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import Button from "#lib/components/ui/Button.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import HomeAddressConfirm from "#lib/components/wizard/HomeAddressConfirm.svelte";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { HomelabAddressError } from "#lib/api/homelabAddress.js";
  import {
    changeHomeReach,
    getHomeReach,
    type HomeReachTarget,
    type ServerHomeReach,
  } from "#lib/api/server-home-reach.js";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";

  interface Props {
    serverId: string;
    homelabName: string;
    /** The home has another address now, so its links are read again. */
    onChanged?: () => void;
  }

  let { serverId, homelabName, onChanged }: Props = $props();

  const ASK_EVERY_MS = 5_000;
  // What stopped a switch, as far as the person can do or know something.
  const REASONS: Record<string, MessageKey> = {
    address_limit_reached: "wizard.create.accountAddress.limit",
    address_account_suspended: "wizard.create.accountAddress.blocked",
    kombify_me_unreachable: "serverHome.reach.reason.kombifyMe",
    too_many_requests: "serverHome.reach.reason.kombifyMe",
    home_not_running: "serverHome.reach.reason.signIn",
    sign_in_not_ready: "serverHome.reach.reason.signIn",
    server_busy: "serverHome.reach.reason.busy",
    local_backup_running: "serverHome.reach.reason.localBackup",
    server_no_answer: "serverHome.reach.reason.silent",
    has_other_server: "serverHome.reach.reason.notPossible",
    older_sign_in: "serverHome.reach.reason.notPossible",
    full_local: "serverHome.reach.reason.notPossible",
    setup_not_possible: "serverHome.reach.reason.notPossible",
    setup_differs: "serverHome.reach.reason.notPossible",
  };

  let view = $state<ServerHomeReach | null>(null);
  // The switch the person confirmed and Homelab has not taken yet.
  let sending = $state<HomeReachTarget | null>(null);
  let mailing = $state(false);
  let problem = $state("");
  let generation = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;

  const change = $derived(view?.change);
  const running = $derived(sending !== null || change?.state === "running");
  const target = $derived(sending ?? (running ? change?.target : undefined));
  const stuck = $derived(
    !running &&
      (change?.state === "unfinished" || change?.state === "way_in_missing"),
  );
  const failed = $derived(stuck || (!running && change?.state === "not_changed"));
  const fixed = $derived(running || stuck || mailing || view?.support !== "available");
  const url = $derived(view?.address ? `https://base.${view.address}` : "");
  const items = $derived([
    { value: "home", label: tr("wizard.access.home.title"), disabled: fixed },
    { value: "away", label: tr("wizard.access.anywhere.label"), disabled: fixed },
  ]);
  const failure = $derived.by(() => {
    if (!failed || !change) return "";
    const what =
      change.state === "not_changed"
        ? tr("serverHome.reach.notChanged")
        : change.state === "way_in_missing"
          ? tr("serverHome.reach.wayInMissing")
          : tr("serverHome.reach.unfinished");
    const reason = REASONS[change.reason_code ?? ""];
    return reason ? `${what} ${tr(reason)}` : what;
  });

  function schedule(): void {
    clearTimeout(timer);
    if (view?.change?.state === "running")
      timer = setTimeout(() => void ask(), ASK_EVERY_MS);
  }

  async function ask(): Promise<void> {
    const mine = generation;
    const before = view?.change?.state;
    try {
      const next = await getHomeReach(serverId);
      if (mine !== generation) return;
      view = next;
      if (before === "running" && next.change?.state !== "running") onChanged?.();
    } catch {
      // Nothing is claimed from a question that got no answer.
      if (mine !== generation) return;
    }
    schedule();
  }

  function reasonOf(cause: unknown): string | undefined {
    const details = parseApiError(cause).details as
      { reason_code?: string } | null | undefined;
    return details?.reason_code;
  }

  function refusal(cause: unknown): string {
    if (cause instanceof HomelabAddressError) return cause.message;
    switch (reasonOf(cause)) {
      case "owner_session_required":
        return tr("ui.serverAccess.agentActionsOwnerOnly");
      case "home_busy":
        return tr("serverHome.reach.reason.busy");
      case "offline":
      case "server_timeout":
        return tr("serverHome.reach.reason.silent");
      default:
        return parseApiError(cause).message;
    }
  }

  async function start(
    to: HomeReachTarget,
    options: { giveUp?: boolean; email?: string } = {},
  ): Promise<void> {
    const mine = ++generation;
    clearTimeout(timer);
    sending = to;
    problem = "";
    mailing = false;
    try {
      const next = await changeHomeReach(serverId, to, options);
      if (mine !== generation) return;
      view = next;
    } catch (cause) {
      if (mine !== generation) return;
      const reason = reasonOf(cause);
      if (reason === "home_address_unconfirmed") {
        mailing = true;
      } else if (reason === "home_reach_running" || reason === "home_reach_unchanged") {
        // Started in another window; its state is what counts.
        sending = null;
        await ask();
      } else {
        problem = refusal(cause);
      }
    }
    if (mine !== generation) return;
    sending = null;
    schedule();
  }

  async function pick(to: string): Promise<void> {
    if (fixed || (to !== "home" && to !== "away") || to === view?.reach) return;
    const agreed = await confirmInApp({
      title: tr(to === "away" ? "wizard.access.anywhere.label" : "wizard.access.home.title"),
      message: tr(to === "away" ? "serverHome.reach.confirmAway" : "serverHome.reach.confirmHome"),
      confirmText: tr("serverHome.reach.switch"),
    });
    if (agreed) await start(to);
  }

  $effect(() => {
    void serverId;
    untrack(() => {
      generation += 1;
      view = null;
      sending = null;
      mailing = false;
      problem = "";
      void ask();
    });
  });
  onDestroy(() => {
    generation += 1;
    clearTimeout(timer);
  });
</script>

{#if view && view.support !== "not_applicable"}
  <SettingsRow
    label={tr("serverHome.reach.label")}
    description={view.support === "update_required"
      ? tr("serverHome.reach.nextUpdate")
      : view.support === "offline"
        ? tr("drives.offline")
        : undefined}
    align="start"
    narrow="below"
  >
    <SegmentedControl
      label={tr("serverHome.reach.label")}
      {items}
      value={target ?? view.reach ?? ""}
      onchange={(next) => void pick(next)}
    />
    {#if running}
      <LoadingNote
        label={tr(target === "home" ? "serverHome.reach.goingHome" : "serverHome.reach.goingAway")}
        testid="home-reach-running"
      />
    {:else if failure}
      <p class="text-sm text-destructive" role="alert" data-testid="home-reach-failed">
        {failure}
      </p>
      {#if change}
        <div class="flex flex-wrap gap-2">
          <Button
            variant="secondary"
            onclick={() => void start(change.target)}
            testId="home-reach-retry"
          >
            {tr("common.retry")}
          </Button>
          {#if stuck && !change.gives_up}
            <Button
              variant="secondary"
              onclick={() =>
                void start(change.target === "away" ? "home" : "away", { giveUp: true })}
              testId="home-reach-go-back"
            >
              {tr("serverHome.reach.goBack")}
            </Button>
          {/if}
        </div>
      {/if}
    {/if}
    {#if problem}
      <p class="text-sm text-destructive" role="alert" data-testid="home-reach-refused">
        {problem}
      </p>
    {/if}
    {#if url && !running && !stuck}
      <div class="grid gap-1 text-sm">
        <a
          class="text-primary underline underline-offset-4 [overflow-wrap:anywhere]"
          href={url}
          target="_blank"
          rel="noopener noreferrer"
          data-testid="home-reach-address">{url.slice("https://".length)}</a
        >
        {#if change?.state === "done"}
          <p class="text-muted-foreground" role="status" data-testid="home-reach-done">
            {tr(change.target === "away" ? "serverHome.reach.doneAway" : "serverHome.reach.doneHome")}
          </p>
        {/if}
      </div>
    {/if}
  </SettingsRow>
  {#if mailing}
    <HomeAddressConfirm
      {serverId}
      {homelabName}
      email=""
      running
      onConfirmed={(email) => void start("away", { email })}
      onEmail={() => {}}
      onHomeOnly={() => (mailing = false)}
    />
  {/if}
{/if}
