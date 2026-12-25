<script module lang="ts">
  import type { WizardRemoteConnectResult } from "#lib/api/wizardRemoteSSH.js";

  // A connection goes on when the person steps back to look at something; the
  // page then waits for the same one instead of connecting the server twice.
  const connecting = new Map<string, Promise<WizardRemoteConnectResult>>();
</script>

<script lang="ts">
  /**
   * Connects the person's server before the homelab is created. It is the
   * server that asks for the kombify.me address of a homelab, and on a
   * connected one the set-up starts by itself. Over SSH it connects with the
   * sign-in from the Server step; otherwise the person runs the command and
   * this waits for the server.
   */
  import { onDestroy, onMount, untrack } from "svelte";
  import OwnServerConnect from "#lib/components/OwnServerConnect.svelte";
  import HomelabReachHelp from "#lib/components/HomelabReachHelp.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { listCanonicalServers } from "#lib/api/registry.js";
  import { getHomeAddress } from "#lib/api/server-home-address.js";
  import { connectWizardRemoteServer } from "#lib/api/wizardRemoteSSH.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import { homelabServerChoices } from "#lib/creation/homelab-servers.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { connectTarget } from "#lib/wizard/connected-server.js";
  import type { StackConfig } from "#lib/wizard/index.js";
  import { getTroubleshootingForError } from "#lib/wizard/provider-errors.js";
  import { remoteServerLogin } from "#lib/wizard/remote-credential.js";
  import {
    prepareServerConnectCommand,
    type ServerConnectCommand,
  } from "#lib/wizard/server-connect-command.js";

  interface Props {
    config: StackConfig;
    /** The homelab gets its kombify.me address from this server. */
    getsAddress: boolean;
    disabled?: boolean;
    onConnected: (target: string, serverId: string) => void;
    onServerStep: () => void;
    onHomeOnly: () => void;
    onOwnDomain: () => void;
  }

  let {
    config,
    getsAddress,
    disabled = false,
    onConnected,
    onServerStep,
    onHomeOnly,
    onOwnDomain,
  }: Props = $props();

  const ASK_EVERY_MS = 4_000;
  // A server that has just connected loads its first parts for a moment.
  const READY_WITHIN_MS = 120_000;

  const creation = useCreationContext();
  // The parent shows a new panel for another server.
  const target = untrack(() => connectTarget(config));
  const byCommand = target === "command";
  const host = untrack(() => config.serverProvisioning.remote.host.trim());

  let step = $state<"connecting" | "ready" | "failed">("connecting");
  let problem = $state("");
  let unreachable = $state(false);
  let addressMissing = $state(false);
  let command = $state<ServerConnectCommand>();
  let preparing = $state(false);
  let commandProblem = $state("");
  let ended = false;
  // Creating while the server is being connected would connect it twice.
  const held = $derived(disabled || (!byCommand && step === "connecting"));

  const wait = (ms: number) => new Promise((done) => setTimeout(done, ms));

  async function finish(serverId: string): Promise<void> {
    if (!ended) step = "ready";
    const until = Date.now() + READY_WITHIN_MS;
    while (!ended && Date.now() < until) {
      try {
        if ((await getHomeAddress(serverId)).support === "available") break;
      } catch {
        // The server is still getting ready.
      }
      await wait(ASK_EVERY_MS);
    }
    onConnected(target, serverId);
  }

  /** The reason in the person's words, with what to do about it. */
  function explain(reason: string): string {
    if (!/^remote_ssh_(auth_failed|sudo_refused|host_key_changed|not_ready)$/.test(reason))
      return tr("wizard.create.connect.failed");
    const known = getTroubleshootingForError(reason);
    return `${known.message}. ${known.details} ${known.steps.join(" ")}`;
  }

  async function connect(): Promise<void> {
    step = "connecting";
    problem = "";
    unreachable = false;
    addressMissing = false;
    let running = connecting.get(target);
    if (!running) {
      running = connectWizardRemoteServer(
        remoteServerLogin(
          config.serverProvisioning.remote,
          creation.auth.walletSource === "kombify",
        ),
      ).finally(() => connecting.delete(target));
      connecting.set(target, running);
    }
    try {
      const result = await running;
      if (result.success && result.server_id) return await finish(result.server_id);
      unreachable = result.reason_code === "remote_ssh_homelab_unreachable";
      addressMissing = result.reason_code === "remote_connect_address_missing";
      problem = explain(result.reason_code ?? "");
    } catch (error) {
      // The answer already says it in the person's language when it can.
      problem =
        (error instanceof Error && error.message) ||
        tr("wizard.create.connect.failed");
    }
    step = "failed";
  }

  async function prepare(): Promise<void> {
    if (preparing) return;
    preparing = true;
    commandProblem = "";
    try {
      command = await prepareServerConnectCommand();
    } catch {
      commandProblem = tr("connect.unavailable");
    } finally {
      preparing = false;
    }
  }

  const connectedIds = async () =>
    homelabServerChoices(await listCanonicalServers())
      .filter((server) => server.state === "ready" && !server.deploymentId)
      .map((server) => server.id);

  /** Waits for the server that connects while this page is open. */
  async function watch(): Promise<void> {
    let known: Set<string> | undefined;
    while (!ended) {
      try {
        const ids = await connectedIds();
        const added = known && ids.find((id) => !known?.has(id));
        if (added) return await finish(added);
        known ??= new Set(ids);
      } catch {
        // The next look follows.
      }
      await wait(ASK_EVERY_MS);
    }
  }

  onMount(() => {
    if (!byCommand) return void connect();
    void prepare();
    void watch();
  });
  onDestroy(() => {
    ended = true;
  });
</script>

<section
  class="connect-first"
  aria-labelledby="connect-first-title"
  data-testid="wizard-connect-first"
>
  <h3 id="connect-first-title">
    {tr(
      byCommand || step === "failed"
        ? "wizard.create.connect.titleCommand"
        : "wizard.create.connect.title",
    )}
  </h3>
  <p class="why">
    {tr(getsAddress ? "wizard.create.connect.why" : "wizard.create.connect.whyFirst")}
  </p>

  {#if step === "ready"}
    <LoadingNote label={tr("wizard.create.connect.ready")} testid="connect-first-ready" />
  {:else if byCommand}
    <OwnServerConnect
      command={command?.command ?? ""}
      addressMissing={command?.addressMissing ?? false}
      pairing={command?.pairing ?? ""}
      expiresAt={command?.expiresAt ?? ""}
      busy={preparing}
      error={commandProblem}
      onRenew={() => void prepare()}
    />
    {#if command?.command}
      <LoadingNote
        label={tr("wizard.create.connect.waiting")}
        testid="connect-first-waiting"
      />
    {/if}
  {:else if step === "connecting"}
    <LoadingNote
      label={tr("wizard.create.connect.connecting", { host })}
      testid="connect-first-connecting"
    />
  {:else if unreachable}
    <div role="alert" data-testid="connect-first-problem"><HomelabReachHelp /></div>
  {:else}
    <p class="problem" role="alert" data-testid="connect-first-problem">
      {addressMissing ? tr("connect.addressMissing") : problem}
    </p>
  {/if}

  {#if step !== "ready"}
    <div class="ways" role="group" aria-label={tr("wizard.create.homeAddress.ways")}>
      {#if step === "failed"}
        <button
          type="button"
          data-kx="control"
          data-variant="primary"
          class="act"
          {disabled}
          onclick={() => void connect()}
          data-testid="connect-first-again">{tr("common.retry")}</button
        >
      {/if}
      <button
        type="button"
        data-kx="control"
        class="act"
        {disabled}
        onclick={onServerStep}
        data-testid="connect-first-change">{tr("wizard.create.connect.change")}</button
      >
      {#if getsAddress}
        <button
          type="button"
          data-kx="control"
          class="act"
          disabled={held}
          onclick={onHomeOnly}
          data-testid="connect-first-home-only"
          >{tr("wizard.create.homeAddress.homeOnly")}</button
        >
        <button
          type="button"
          data-kx="control"
          class="act"
          disabled={held}
          onclick={onOwnDomain}
          data-testid="connect-first-own-domain"
          >{tr("wizard.create.homeAddress.ownDomain")}</button
        >
      {/if}
    </div>
  {/if}
</section>

<style>
  .connect-first {
    display: grid;
    gap: 14px;
    justify-items: start;
    padding-block: 24px;
    border-block: 1px solid var(--border);
  }
  h3 {
    font-size: 20px;
    font-weight: 600;
    letter-spacing: -0.015em;
    overflow-wrap: anywhere;
  }
  .why {
    max-width: 65ch;
    color: var(--muted-foreground);
    font-size: 14px;
    line-height: 1.65;
  }
  .problem {
    max-width: 65ch;
    color: var(--destructive);
    font-size: 14px;
    line-height: 1.6;
  }
  .ways {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    padding-top: 4px;
  }
  .act {
    min-height: 40px;
    padding: 8px 14px;
    border-radius: 9px;
    font-size: 14px;
    font-weight: 500;
  }
  .act:disabled {
    opacity: 0.5;
    pointer-events: none;
  }
  @media (max-width: 520px) {
    .ways,
    .act {
      width: 100%;
    }
  }
</style>
