<script lang="ts">
  /**
   * The home's own kombify.me address, confirmed with one click in a mail
   * before the homelab is created. The sign-in and every passkey hang on that
   * address, so the creation waits here and goes on by itself. Every way on is
   * offered from the first second. The request lives on the person's server,
   * so closing the program loses nothing.
   */
  import { onDestroy, onMount, tick, untrack } from "svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import {
    getHomeAddress,
    requestHomeAddress,
    withdrawHomeAddress,
    type HomeAddress,
  } from "#lib/api/server-home-address.js";

  interface Props {
    serverId: string;
    homelabName: string;
    /** The address the person already gave for their sign-in. */
    email: string;
    disabled?: boolean;
    onConfirmed: (email: string) => void;
    /** The mail address the person corrected here is their sign-in address too. */
    onEmail: (email: string) => void;
    onHomeOnly: () => void;
    onOwnDomain: () => void;
  }

  let {
    serverId,
    homelabName,
    email,
    disabled = false,
    onConfirmed,
    onEmail,
    onHomeOnly,
    onOwnDomain,
  }: Props = $props();

  const ASK_EVERY_MS = 5_000;
  // kombify.me sends three mails an hour to one address.
  const MAILS_AN_HOUR = 3;
  // The closed reasons of pkg/stackkitcommand home_address.go a person can meet
  // before the homelab exists; any other one is shown as refused.
  const REASONS = [
    "address_account_suspended",
    "address_limit_reached",
    "address_refused",
    "address_taken",
    "confirmation_expired",
    "kombify_me_unreachable",
    "mail_not_sent",
    "too_many_requests",
  ] as const;

  let answer = $state<HomeAddress>();
  // "send" while a mail is requested, "change" while another way is taken.
  let busy = $state<"" | "send" | "change">("");
  let problem = $state("");
  let mails = $state(0);
  // The address the person means. Only its confirmation goes on: the server may
  // still hold an address somebody else confirmed.
  let own = $state(untrack(() => email.trim()));
  let resent = $state(false);
  let editing = $state(false);
  let typed = $state("");
  let typedInvalid = $state(false);
  let emailInput = $state<HTMLInputElement>();
  let timer: ReturnType<typeof setTimeout> | undefined;
  let ended = false;

  const waiting = $derived(answer?.state === "waiting");
  const sentTo = $derived(waiting ? answer?.email || own : own || answer?.email || "");
  const mayResend = $derived(mails < MAILS_AN_HOUR);

  function reasonText(reason: string): string {
    const known = REASONS.find((item) => item === reason) ?? "address_refused";
    return tr(`wizard.create.homeAddress.reason.${known}`);
  }

  const same = (a: string, b: string) => a.toLowerCase() === b.toLowerCase();

  function take(next: HomeAddress): void {
    answer = next;
    if (next.support !== "available") {
      problem = tr(`wizard.create.homeAddress.support.${next.support}`);
      return;
    }
    problem = next.reason_code ? reasonText(next.reason_code) : "";
    const confirmed = next.state === "confirmed" || next.state === "open";
    if (confirmed && next.email && same(next.email, own)) {
      ended = true;
      onConfirmed(next.email);
    }
  }

  async function ask(): Promise<void> {
    clearTimeout(timer);
    if (ended || busy) return;
    try {
      take(await getHomeAddress(serverId));
    } catch {
      // The server may be busy for a moment; the next question follows.
    }
    schedule();
  }

  function schedule(): void {
    clearTimeout(timer);
    if (!ended) timer = setTimeout(() => void ask(), ASK_EVERY_MS);
  }

  async function send(to: string, again = false): Promise<void> {
    clearTimeout(timer);
    own = to;
    busy = "send";
    resent = false;
    problem = "";
    try {
      take(await requestHomeAddress(serverId, to, homelabName, getLocale()));
      if (answer?.state === "waiting") {
        mails += 1;
        resent = again;
      }
    } catch {
      problem = tr("wizard.create.homeAddress.serverSilent");
    } finally {
      busy = "";
      schedule();
    }
  }

  async function edit(): Promise<void> {
    typed = sentTo;
    typedInvalid = false;
    editing = true;
    await tick();
    emailInput?.focus();
  }

  async function sendToTyped(): Promise<void> {
    const to = typed.trim();
    typedInvalid = !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(to);
    if (typedInvalid) return;
    editing = false;
    if (to.toLowerCase() !== sentTo.toLowerCase()) mails = 0;
    onEmail(to);
    await send(to);
  }

  /** Another way: the open request is given back first, as far as possible. */
  async function leave(next: () => void): Promise<void> {
    clearTimeout(timer);
    ended = true;
    busy = "change";
    try {
      if (answer?.state && answer.state !== "none")
        await withdrawHomeAddress(serverId);
    } catch {
      // An unconfirmed request ends by itself after a day.
    }
    busy = "";
    next();
  }

  onMount(async () => {
    try {
      take(await getHomeAddress(serverId));
    } catch {
      problem = tr("wizard.create.homeAddress.serverSilent");
    }
    if (ended) return;
    if (answer?.support === "available") {
      const held = answer.email ?? "";
      // Nothing is asked for yet, or it was with another address: the mail goes
      // to the one the person gave.
      if (own && (answer.state === "none" || (held && !same(held, own)))) {
        await send(own);
        return;
      }
      // Without one the person names it, with the address the server holds as
      // the proposal. An open request already says on the page where it went.
      if (!own && answer.state !== "waiting") {
        await edit();
        return;
      }
      own ||= held;
    }
    schedule();
  });
  onDestroy(() => {
    ended = true;
    clearTimeout(timer);
  });
</script>

<section
  class="home-address"
  aria-labelledby="home-address-title"
  data-testid="home-address-confirm"
>
  <h3 id="home-address-title">
    {waiting
      ? tr("wizard.create.homeAddress.title", { email: sentTo })
      : tr("wizard.create.homeAddress.titleStart")}
  </h3>
  <p class="why">{tr("wizard.create.homeAddress.why")}</p>

  {#if problem}
    <p class="problem" role="alert" data-testid="home-address-problem">{problem}</p>
  {/if}

  {#if busy === "send"}
    <LoadingNote label={tr("wizard.create.homeAddress.sending")} />
  {:else if waiting && !editing}
    <LoadingNote
      label={tr("wizard.create.homeAddress.waiting")}
      testid="home-address-waiting"
    />
    <ul class="hints">
      <li>
        {answer?.key_label
          ? tr("wizard.create.homeAddress.hint.mail", { label: answer.key_label })
          : tr("wizard.create.homeAddress.hint.mailPlain")}
      </li>
      <li>{tr("wizard.create.homeAddress.hint.anyDevice")}</li>
      <li>{tr("wizard.create.homeAddress.hint.close")}</li>
    </ul>
    {#if resent}
      <p class="note" role="status">{tr("wizard.create.homeAddress.resent")}</p>
    {:else if !mayResend}
      <p class="note" role="status">{tr("wizard.create.homeAddress.enoughMails")}</p>
    {/if}
  {:else if !answer && !problem}
    <LoadingNote label={tr("wizard.create.homeAddress.asking")} />
  {/if}

  {#if editing}
    <form
      class="other"
      novalidate
      onsubmit={(event) => {
        event.preventDefault();
        void sendToTyped();
      }}
    >
      <label for="home-address-email">{tr("wizard.create.homeAddress.email")}</label>
      <div class="row">
        <input
          id="home-address-email"
          bind:this={emailInput}
          bind:value={typed}
          type="email"
          inputmode="email"
          autocapitalize="none"
          autocomplete="email"
          spellcheck="false"
          aria-invalid={typedInvalid ? "true" : undefined}
          aria-describedby={typedInvalid ? "home-address-email-error" : undefined}
          data-testid="home-address-email"
        />
        <button type="submit" data-kx="control" data-variant="primary" class="act">
          {tr("wizard.create.homeAddress.send")}
        </button>
      </div>
      {#if typedInvalid}
        <p id="home-address-email-error" class="problem" role="alert">
          {tr("wizard.create.homeAddress.emailInvalid")}
        </p>
      {/if}
    </form>
  {/if}

  <div class="ways" aria-label={tr("wizard.create.homeAddress.ways")} role="group">
    {#if !editing && answer?.support === "available"}
      <button
        type="button"
        data-kx="control"
        class="act"
        disabled={disabled || busy !== "" || !mayResend}
        onclick={() => void send(sentTo, true)}
        data-testid="home-address-resend"
        >{tr(waiting ? "wizard.create.homeAddress.resend" : "wizard.create.homeAddress.sendAgain")}</button
      >
      <button
        type="button"
        data-kx="control"
        class="act"
        disabled={disabled || busy !== ""}
        onclick={() => void edit()}
        data-testid="home-address-other">{tr("wizard.create.homeAddress.other")}</button
      >
    {/if}
    <button
      type="button"
      data-kx="control"
      class="act"
      disabled={disabled || busy === "change"}
      onclick={() => void leave(onHomeOnly)}
      data-testid="home-address-home-only">{tr("wizard.create.homeAddress.homeOnly")}</button
    >
    <button
      type="button"
      data-kx="control"
      class="act"
      disabled={disabled || busy === "change"}
      onclick={() => void leave(onOwnDomain)}
      data-testid="home-address-own-domain">{tr("wizard.create.homeAddress.ownDomain")}</button
    >
  </div>
</section>

<style>
  .home-address {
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
  .why,
  .note {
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
  .hints {
    max-width: 65ch;
    padding-inline-start: 18px;
    list-style: disc;
    color: var(--muted-foreground);
    font-size: 13px;
    line-height: 1.7;
  }
  .other {
    display: grid;
    gap: 7px;
    width: 100%;
    max-width: 520px;
  }
  .other label {
    font-size: 13px;
    font-weight: 600;
  }
  .row {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }
  .other input {
    flex: 1 1 240px;
    min-width: 0;
    min-height: 40px;
    padding: 8px 11px;
    border: 1px solid var(--border);
    border-radius: 9px;
    color: var(--foreground);
    background: var(--input);
    font-size: 14px;
  }
  .other input:focus {
    border-color: var(--ring);
    outline: 2px solid color-mix(in oklch, var(--ring) 22%, transparent);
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
    .ways .act {
      width: 100%;
    }
  }
</style>
