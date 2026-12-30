<script lang="ts">
  /**
   * Owner setup and revocation for tokenless local read of an adopted Home
   * Assistant (`/api/v1/services/{serviceId}/local-read`).
   *
   * Never writes automatically: generate (POST), connect (PUT), and revoke
   * (DELETE) each require explicit owner action and confirmation. Ephemeral
   * codes and manual inputs are kept strictly in component memory, bound to
   * owner, tenant, service and session, and cleared on close, unmount,
   * pagehide, or identity/service change.
   */
  import { onMount, tick } from "svelte";
  import {
    connectLocalRead,
    offerLocalRead,
    readLocalRead,
    removeLocalRead,
    type CanonicalService,
    type ExpectedEffectState,
    type LocalReadOffer,
    type LocalReadState,
  } from "#lib/api/services.js";
  import { accountChange } from "#lib/auth/account-change.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatDateTime, tr } from "#lib/i18n.svelte.js";
  import { effectText } from "#lib/services/expected-effect.js";
  import {
    LOCAL_READ_CODE_MAX,
    LOCAL_READ_URL_MAX,
    localReadBindingKey,
    localReadErrorKind,
    localReadErrorText,
    normalizeLocalReadCode,
    validateLocalReadGrantCode,
    validateLocalReadUrl,
    type LocalReadErrorKind,
  } from "#lib/services/local-read.js";
  import { authStore } from "#lib/stores/auth.svelte.js";

  interface Props {
    service: CanonicalService;
    consentEnded?: boolean;
    adoptionEnded?: boolean;
    externalBusy?: boolean;
    onBusyChange?: (pending: boolean) => void;
    refreshSignal?: number;
    onStateChange?: (state: LocalReadState | null) => void;
    onConnected?: (effect: ExpectedEffectState) => Promise<void> | void;
    onRevoked?: () => Promise<void> | void;
  }

  let {
    service,
    consentEnded = false,
    adoptionEnded = false,
    externalBusy = false,
    onBusyChange,
    refreshSignal = 0,
    onStateChange,
    onConnected,
    onRevoked,
  }: Props = $props();

  const uid = $props.id();

  let readState = $state<LocalReadState | null>(null);
  let loading = $state(false);
  let busy = $state(false);
  let error = $state<string | null>(null);
  let errorKind = $state<LocalReadErrorKind | null>(null);
  let endedNotice = $state<string | null>(null);

  // Ephemeral in-memory state only; never stored, logged, or placed in URLs.
  let offer = $state<LocalReadOffer | null>(null);
  let addressInput = $state("");
  let answerCodeInput = $state("");
  let connectConfirmed = $state(false);
  let confirmingRevoke = $state(false);
  let copied = $state(false);
  let copyFailed = $state(false);
  let addressError = $state<string | null>(null);
  let codeError = $state<string | null>(null);
  let confirmError = $state<string | null>(null);
  let nowMs = $state(Date.now());

  let offerCodeEl = $state<HTMLTextAreaElement | null>(null);
  let addressInputEl = $state<HTMLInputElement | null>(null);
  let answerCodeInputEl = $state<HTMLTextAreaElement | null>(null);
  let confirmCheckboxEl = $state<HTMLInputElement | null>(null);
  let revokeCancelHost = $state<HTMLElement | null>(null);
  let statusNoticeEl = $state<HTMLElement | null>(null);
  let errorAlertEl = $state<HTMLElement | null>(null);

  let mounted = false;
  let generation = 0;
  let activeAbort: AbortController | null = null;
  let expiryTimer: ReturnType<typeof setInterval> | undefined;
  let copyTimer: ReturnType<typeof setTimeout> | undefined;
  let lastBindingKey = "";
  let lastRefreshSignal = 0;

  const bindingKey = $derived(
    localReadBindingKey({
      authenticated: authStore.isAuthenticated,
      subject: authStore.currentUser?.sub,
      tenantId: authStore.currentUser?.tenantId,
      orgId: authStore.currentUser?.orgId,
      service,
      consentEnded,
      adoptionEnded,
    }),
  );

  const effectiveEnded = $derived<"consent" | "adoption" | null>(
    adoptionEnded || errorKind === "adoption_ended"
      ? "adoption"
      : consentEnded || errorKind === "consent_ended"
        ? "consent"
        : null,
  );

  const homeOnlyUnavailable = $derived(errorKind === "home_only");
  const paused = $derived(errorKind === "paused");
  const offerExpired = $derived(
    readState?.status === "expired" ||
      (offer !== null && nowMs >= Date.parse(offer.expires_at)),
  );
  const actionsDisabled = $derived(
    loading ||
      busy ||
      externalBusy ||
      !authStore.isAuthenticated ||
      accountChange.leaving,
  );
  const canRevoke = $derived(
    !homeOnlyUnavailable &&
      (readState?.status === "connected" ||
        readState?.status === "offered" ||
        readState?.status === "expired" ||
        (effectiveEnded !== null && !endedNotice)),
  );

  function clearTimers() {
    if (expiryTimer !== undefined) {
      clearInterval(expiryTimer);
      expiryTimer = undefined;
    }
    if (copyTimer !== undefined) {
      clearTimeout(copyTimer);
      copyTimer = undefined;
    }
  }

  function startExpiryWatch() {
    clearTimers();
    nowMs = Date.now();
    expiryTimer = setInterval(() => {
      nowMs = Date.now();
      if (offerExpired && !busy) {
        wipeEphemeral();
        readState = { service_id: service.id, status: "expired" };
        onStateChange?.(readState);
      }
    }, 15_000);
  }

  function wipeEphemeral() {
    clearTimers();
    offer = null;
    addressInput = "";
    answerCodeInput = "";
    connectConfirmed = false;
    confirmingRevoke = false;
    copied = false;
    copyFailed = false;
    addressError = null;
    codeError = null;
    confirmError = null;
  }

  function abortInFlight(): AbortController {
    activeAbort?.abort();
    generation += 1;
    const controller = new AbortController();
    activeAbort = controller;
    return controller;
  }

  function isCurrent(
    seq: number,
    startedKey: string,
    signal: AbortSignal,
  ): boolean {
    return (
      mounted &&
      seq === generation &&
      !signal.aborted &&
      bindingKey === startedKey &&
      authStore.isAuthenticated &&
      !accountChange.leaving
    );
  }

  function resetAll() {
    activeAbort?.abort();
    activeAbort = null;
    generation += 1;
    wipeEphemeral();
    readState = null;
    loading = false;
    busy = false;
    error = null;
    errorKind = null;
    endedNotice = null;
    onStateChange?.(null);
  }

  async function focusEl(el: HTMLElement | null) {
    await tick();
    el?.focus({ preventScroll: true });
  }

  /** Read-only status fetch (`GET /local-read`). Never writes. */
  async function load(clearNotice = false) {
    if (!mounted || !authStore.isAuthenticated || accountChange.leaving) return;
    if (consentEnded || adoptionEnded) {
      wipeEphemeral();
      readState = null;
      onStateChange?.(null);
      return;
    }
    const controller = abortInFlight();
    const seq = generation;
    const startedKey = bindingKey;
    const targetServiceId = service.id;
    loading = true;
    error = null;
    errorKind = null;
    if (clearNotice) endedNotice = null;

    try {
      const next = await readLocalRead(targetServiceId, controller.signal);
      if (!isCurrent(seq, startedKey, controller.signal)) return;
      readState = next;
      if (next.status !== "offered") wipeEphemeral();
      onStateChange?.(next);
    } catch (cause) {
      if (!isCurrent(seq, startedKey, controller.signal)) return;
      const kind = localReadErrorKind(cause);
      errorKind = kind;
      error = localReadErrorText(cause);
      if (kind === "consent_ended" || kind === "adoption_ended") {
        wipeEphemeral();
        readState = null;
        onStateChange?.(null);
      }
    } finally {
      if (isCurrent(seq, startedKey, controller.signal)) {
        loading = false;
      }
    }
  }

  /** Explicit owner action: generate one-time code (`POST /local-read`). */
  async function handleGenerate() {
    if (
      actionsDisabled ||
      effectiveEnded ||
      readState?.status === "connected"
    ) {
      return;
    }
    const controller = abortInFlight();
    const seq = generation;
    const startedKey = bindingKey;
    const targetServiceId = service.id;
    busy = true;
    error = null;
    errorKind = null;
    endedNotice = null;
    confirmingRevoke = false;
    copied = false;
    copyFailed = false;
    addressError = null;
    codeError = null;
    confirmError = null;
    connectConfirmed = false;

    try {
      const generated = await offerLocalRead(
        targetServiceId,
        controller.signal,
      );
      if (!isCurrent(seq, startedKey, controller.signal)) return;
      wipeEphemeral();
      offer = generated;
      readState = { service_id: targetServiceId, status: "offered" };
      startExpiryWatch();
      onStateChange?.(readState);
      await tick();
      if (isCurrent(seq, startedKey, controller.signal)) {
        offerCodeEl?.focus({ preventScroll: true });
      }
    } catch (cause) {
      if (!isCurrent(seq, startedKey, controller.signal)) return;
      const kind = localReadErrorKind(cause);
      errorKind = kind;
      error = localReadErrorText(cause);
      if (kind === "consent_ended" || kind === "adoption_ended") {
        wipeEphemeral();
        readState = null;
        onStateChange?.(null);
      } else if (kind === "connected") {
        wipeEphemeral();
        busy = false;
        await load(false);
        return;
      }
      await focusEl(errorAlertEl);
    } finally {
      if (isCurrent(seq, startedKey, controller.signal)) {
        busy = false;
      }
    }
  }

  async function handleCopyOffer() {
    if (!offer || offerExpired || !navigator.clipboard?.writeText) {
      copyFailed = true;
      copied = false;
      return;
    }
    try {
      const seq = generation;
      const code = offer.code;
      await navigator.clipboard.writeText(code);
      if (!mounted || generation !== seq || offer?.code !== code) return;
      copied = true;
      copyFailed = false;
      if (copyTimer !== undefined) clearTimeout(copyTimer);
      copyTimer = setTimeout(() => {
        copied = false;
      }, 4_000);
    } catch {
      copyFailed = true;
      copied = false;
    }
  }

  /** Explicit owner action: connect with manual address + answer code + confirmation (`PUT /local-read`). */
  async function handleConnect(event: SubmitEvent) {
    event.preventDefault();
    if (
      actionsDisabled ||
      effectiveEnded ||
      offerExpired ||
      readState?.status !== "offered"
    ) {
      return;
    }

    const urlIssue = validateLocalReadUrl(addressInput);
    const codeIssue = validateLocalReadGrantCode(answerCodeInput);
    const confirmIssue = connectConfirmed
      ? null
      : "ui.localRead.error.confirmRequired";

    addressError = urlIssue ? tr(urlIssue) : null;
    codeError = codeIssue ? tr(codeIssue) : null;
    confirmError = confirmIssue ? tr(confirmIssue) : null;

    if (urlIssue) {
      await focusEl(addressInputEl);
      return;
    }
    if (codeIssue) {
      await focusEl(answerCodeInputEl);
      return;
    }
    if (confirmIssue) {
      await focusEl(confirmCheckboxEl);
      return;
    }

    const controller = abortInFlight();
    const seq = generation;
    const startedKey = bindingKey;
    const targetServiceId = service.id;
    const submittedUrl = addressInput.trim();
    const submittedCode = normalizeLocalReadCode(answerCodeInput);

    busy = true;
    error = null;
    errorKind = null;
    endedNotice = null;
    confirmingRevoke = false;

    try {
      const effect = await connectLocalRead(
        targetServiceId,
        { url: submittedUrl, code: submittedCode },
        controller.signal,
      );
      if (!isCurrent(seq, startedKey, controller.signal)) return;

      // Clear all ephemeral codes and form inputs immediately on success.
      wipeEphemeral();
      readState = null;
      onStateChange?.(null);
      const refreshed = await readLocalRead(targetServiceId, controller.signal);
      if (!isCurrent(seq, startedKey, controller.signal)) return;
      readState = refreshed;
      onStateChange?.(refreshed);
      if (refreshed.status !== "connected") return;
      await onConnected?.(effect);
      if (isCurrent(seq, startedKey, controller.signal)) {
        await focusEl(statusNoticeEl);
      }
    } catch (cause) {
      if (!isCurrent(seq, startedKey, controller.signal)) return;
      const kind = localReadErrorKind(cause);
      errorKind = kind;
      error = localReadErrorText(cause);
      if (kind === "consent_ended" || kind === "adoption_ended") {
        wipeEphemeral();
        readState = null;
        onStateChange?.(null);
      } else if (kind === "not_offered" || kind === "connected") {
        wipeEphemeral();
        busy = false;
        await load(false);
        return;
      }
      await focusEl(errorAlertEl);
    } finally {
      if (isCurrent(seq, startedKey, controller.signal)) {
        busy = false;
      }
    }
  }

  async function openRevokeConfirm() {
    if (actionsDisabled || !canRevoke) return;
    confirmingRevoke = true;
    error = null;
    await tick();
    const cancelBtn = revokeCancelHost?.querySelector("button");
    if (cancelBtn instanceof HTMLElement) {
      cancelBtn.focus({ preventScroll: true });
    }
  }

  /** Explicit owner action: revoke on Homelab (`DELETE /local-read`), allowed even when consent/adoption ended. */
  async function handleConfirmRevoke() {
    if (actionsDisabled || !canRevoke || !confirmingRevoke) return;
    const controller = abortInFlight();
    const seq = generation;
    const startedKey = bindingKey;
    const targetServiceId = service.id;

    busy = true;
    error = null;

    try {
      const next = await removeLocalRead(targetServiceId, controller.signal);
      if (!isCurrent(seq, startedKey, controller.signal)) return;
      wipeEphemeral();
      readState = next;
      if (errorKind !== "consent_ended" && errorKind !== "adoption_ended") {
        errorKind = null;
      }
      endedNotice = tr("ui.localRead.revokedNotice");
      onStateChange?.(next);
      await onRevoked?.();
      if (isCurrent(seq, startedKey, controller.signal)) {
        await focusEl(statusNoticeEl);
      }
    } catch (cause) {
      if (!isCurrent(seq, startedKey, controller.signal)) return;
      errorKind = localReadErrorKind(cause);
      error = localReadErrorText(cause);
      await focusEl(errorAlertEl);
    } finally {
      if (isCurrent(seq, startedKey, controller.signal)) {
        busy = false;
      }
    }
  }

  $effect(() => {
    const key = bindingKey;
    const leaving = accountChange.leaving;
    const authed = authStore.isAuthenticated;
    if (!mounted) return;
    if (leaving || !authed) {
      resetAll();
      lastBindingKey = key;
      return;
    }
    if (key !== lastBindingKey) {
      lastBindingKey = key;
      resetAll();
      void load(true);
    }
  });

  $effect(() => {
    onBusyChange?.(busy || loading);
  });

  $effect(() => {
    const sig = refreshSignal;
    // Keep a refresh pending until the current write and its readback finish.
    if (!mounted || sig === lastRefreshSignal || busy || loading) return;
    lastRefreshSignal = sig;
    if (!consentEnded && !adoptionEnded) {
      void load(false);
    }
  });

  onMount(() => {
    mounted = true;
    lastBindingKey = bindingKey;
    lastRefreshSignal = refreshSignal;
    const onPageHide = () => resetAll();
    const onPageShow = (event: PageTransitionEvent) => {
      if (event.persisted) void load(true);
    };
    window.addEventListener("pageshow", onPageShow);
    window.addEventListener("pagehide", onPageHide);
    if (authStore.isAuthenticated && !accountChange.leaving) {
      void load(true);
    }
    return () => {
      mounted = false;
      window.removeEventListener("pagehide", onPageHide);
      window.removeEventListener("pageshow", onPageShow);
      activeAbort?.abort();
      activeAbort = null;
      generation += 1;
      wipeEphemeral();
    };
  });
</script>

<section
  class="space-y-3 rounded-lg border border-border bg-muted/20 p-4 text-sm"
  aria-labelledby="{uid}-heading"
  data-testid="service-local-read-section"
  data-local-read-state={effectiveEnded
    ? `${effectiveEnded}-ended`
    : paused
      ? "paused"
      : homeOnlyUnavailable
        ? "unavailable"
        : (readState?.status ?? (loading ? "loading" : "idle"))}
>
  <div class="flex flex-wrap items-center justify-between gap-2">
    <h3 id="{uid}-heading" class="text-sm font-semibold text-foreground">
      {tr("ui.localRead.title")}
    </h3>
    {#if !effectiveEnded && !homeOnlyUnavailable}
      <Button
        variant="ghost"
        size="sm"
        disabled={actionsDisabled}
        testId="local-read-refresh"
        onclick={() => void load(false)}
      >
        {tr("ui.localRead.refresh")}
      </Button>
    {/if}
  </div>

  {#if effectiveEnded === "adoption"}
    <p class="text-muted-foreground" role="status">
      {tr("ui.localRead.adoptionEnded")}
    </p>
  {:else if effectiveEnded === "consent"}
    <p class="text-muted-foreground" role="status">
      {tr("ui.localRead.consentEnded")}
    </p>
  {:else if loading && !readState}
    <p class="text-muted-foreground" role="status">
      {tr("ui.localRead.loading")}
    </p>
  {:else if homeOnlyUnavailable}
    <p class="text-muted-foreground" role="status">
      {tr("ui.localRead.reason.homeOnly")}
    </p>
  {:else if readState?.status === "connected"}
    <div
      bind:this={statusNoticeEl}
      tabindex="-1"
      class="space-y-2 outline-none"
      data-testid="local-read-connected"
    >
      <p class="font-medium text-foreground" role="status">
        {tr("ui.localRead.connectedStatus")}
      </p>
      <dl class="space-y-2 text-sm">
        {#if readState.url}
          <div>
            <dt class="text-xs text-muted-foreground">
              {tr("ui.localRead.connectedAddress")}
            </dt>
            <dd class="font-mono text-xs [overflow-wrap:anywhere]">
              <bdi dir="ltr">{readState.url}</bdi>
            </dd>
          </div>
        {/if}
        {#if readState.target}
          <div>
            <dt class="text-xs text-muted-foreground">
              {tr("ui.localRead.connectedEffect")}
            </dt>
            <dd class="[overflow-wrap:anywhere]">
              {effectText(readState.target)}
            </dd>
          </div>
        {/if}
      </dl>
      <p class="text-xs text-muted-foreground">
        {tr("ui.localRead.connectedNote")}
      </p>
    </div>
  {:else}
    <p class="text-muted-foreground">{tr("ui.localRead.intro")}</p>
    <p class="text-xs text-muted-foreground">
      {tr("ui.localRead.integrationNotice")}
    </p>

    <div class="flex flex-wrap items-center gap-2">
      <Button
        variant={readState?.status === "offered" ? "secondary" : "primary"}
        size="sm"
        disabled={actionsDisabled}
        testId="local-read-generate"
        onclick={() => void handleGenerate()}
      >
        {tr(
          readState?.status === "offered"
            ? "ui.localRead.generateAgain"
            : "ui.localRead.generate",
        )}
      </Button>
    </div>

    {#if offerExpired}
      <p class="text-xs font-medium text-destructive" role="alert">
        {tr("ui.localRead.offerExpired")}
      </p>
    {:else if readState?.status === "offered"}
      {#if offer}
        <div
          class="space-y-2 rounded-md border border-border bg-background p-3"
          data-testid="local-read-offer"
        >
          <label
            for="{uid}-offer-code"
            class="block text-xs font-medium text-foreground"
          >
            {tr("ui.localRead.offerCodeLabel")}
          </label>
          <p id="{uid}-offer-expiry" class="text-xs text-muted-foreground">
            {tr("ui.localRead.offerExpires", {
              time: formatDateTime(offer.expires_at),
            })}
          </p>
          <textarea
            bind:this={offerCodeEl}
            id="{uid}-offer-code"
            rows="3"
            readonly
            dir="ltr"
            autocomplete="off"
            spellcheck="false"
            aria-describedby="{uid}-offer-expiry {uid}-offer-steps"
            class="w-full rounded-md border border-border bg-muted/30 p-2 font-mono text-xs text-foreground [overflow-wrap:anywhere]"
            value={offer.code}
            data-testid="local-read-offer-code"></textarea>
          <div class="flex flex-wrap items-center gap-2">
            <Button
              variant="secondary"
              size="sm"
              disabled={actionsDisabled}
              testId="local-read-copy-offer"
              onclick={() => void handleCopyOffer()}
            >
              {tr("ui.localRead.copyCode")}
            </Button>
            {#if copied}
              <span class="text-xs text-muted-foreground" role="status">
                {tr("ui.localRead.copied")}
              </span>
            {:else if copyFailed}
              <span class="text-xs text-destructive" role="alert">
                {tr("ui.localRead.copyFailed")}
              </span>
            {/if}
          </div>
          <p id="{uid}-offer-steps" class="text-xs text-muted-foreground">
            {tr("ui.localRead.offerSteps")}
          </p>
        </div>
      {:else}
        <p class="text-xs text-muted-foreground" role="status">
          {tr("ui.localRead.offeredExisting")}
        </p>
      {/if}

      <form
        class="space-y-3 pt-1"
        autocomplete="off"
        novalidate
        onsubmit={(e) => void handleConnect(e)}
        data-testid="local-read-connect-form"
      >
        <div class="space-y-1">
          <label
            for="{uid}-address"
            class="block text-xs font-medium text-foreground"
          >
            {tr("ui.localRead.addressLabel")}
          </label>
          <input
            bind:this={addressInputEl}
            id="{uid}-address"
            type="url"
            dir="ltr"
            autocomplete="off"
            autocapitalize="off"
            autocorrect="off"
            spellcheck="false"
            maxlength={LOCAL_READ_URL_MAX}
            disabled={actionsDisabled}
            aria-invalid={addressError ? "true" : undefined}
            aria-describedby="{uid}-address-hint{addressError
              ? ` ${uid}-address-error`
              : ''}"
            class="w-full rounded-md border border-border bg-background px-3 py-2 font-mono text-xs text-foreground"
            bind:value={addressInput}
            oninput={() => {
              addressError = null;
            }}
            data-testid="local-read-address-input"
          />
          <p id="{uid}-address-hint" class="text-xs text-muted-foreground">
            {tr("ui.localRead.addressHint")}
          </p>
          {#if addressError}
            <p
              id="{uid}-address-error"
              class="text-xs text-destructive"
              role="alert"
            >
              {addressError}
            </p>
          {/if}
        </div>

        <div class="space-y-1">
          <label
            for="{uid}-answer"
            class="block text-xs font-medium text-foreground"
          >
            {tr("ui.localRead.answerCodeLabel")}
          </label>
          <textarea
            bind:this={answerCodeInputEl}
            id="{uid}-answer"
            rows="3"
            dir="ltr"
            autocomplete="off"
            autocapitalize="off"
            spellcheck="false"
            maxlength={LOCAL_READ_CODE_MAX}
            disabled={actionsDisabled}
            aria-invalid={codeError ? "true" : undefined}
            aria-describedby="{uid}-answer-hint{codeError
              ? ` ${uid}-answer-error`
              : ''}"
            class="w-full rounded-md border border-border bg-background p-2 font-mono text-xs text-foreground"
            bind:value={answerCodeInput}
            oninput={() => {
              codeError = null;
            }}
            data-testid="local-read-answer-input"></textarea>
          <p id="{uid}-answer-hint" class="text-xs text-muted-foreground">
            {tr("ui.localRead.answerCodeHint")}
          </p>
          {#if codeError}
            <p
              id="{uid}-answer-error"
              class="text-xs text-destructive"
              role="alert"
            >
              {codeError}
            </p>
          {/if}
        </div>

        <div class="space-y-1">
          <label class="flex items-start gap-2 text-xs text-foreground">
            <input
              bind:this={confirmCheckboxEl}
              id="{uid}-confirm"
              type="checkbox"
              class="mt-0.5"
              disabled={actionsDisabled}
              aria-invalid={confirmError ? "true" : undefined}
              aria-describedby={confirmError
                ? `${uid}-confirm-error`
                : undefined}
              bind:checked={connectConfirmed}
              onchange={() => {
                confirmError = null;
              }}
              data-testid="local-read-confirm-checkbox"
            />
            <span>{tr("ui.localRead.confirmConnect")}</span>
          </label>
          {#if confirmError}
            <p
              id="{uid}-confirm-error"
              class="text-xs text-destructive"
              role="alert"
            >
              {confirmError}
            </p>
          {/if}
        </div>

        <div class="flex flex-wrap items-center gap-2">
          <Button
            type="submit"
            variant="primary"
            size="sm"
            disabled={actionsDisabled ||
              !addressInput.trim() ||
              !answerCodeInput.trim() ||
              !connectConfirmed}
            testId="local-read-connect-submit"
          >
            {tr("ui.localRead.connectAction")}
          </Button>
        </div>
      </form>
    {/if}
  {/if}

  {#if endedNotice}
    <p
      bind:this={statusNoticeEl}
      tabindex="-1"
      class="rounded-md border border-border bg-background p-2 text-xs text-foreground outline-none"
      role="status"
      data-testid="local-read-ended-notice"
    >
      {endedNotice}
    </p>
  {/if}

  {#if paused}
    <div
      bind:this={errorAlertEl}
      tabindex="-1"
      class="rounded-md border border-warning/50 bg-warning/10 p-2 text-xs text-foreground outline-none"
      role="status"
      data-testid="local-read-paused"
    >
      <p>{tr("ui.localRead.pausedStatus")}</p>
      {#if error}<p class="mt-1 text-muted-foreground">{error}</p>{/if}
    </div>
  {:else if error && !homeOnlyUnavailable && errorKind !== "consent_ended" && errorKind !== "adoption_ended"}
    <p
      bind:this={errorAlertEl}
      tabindex="-1"
      class="text-xs text-destructive outline-none"
      role="alert"
      data-testid="local-read-error"
    >
      {error}
    </p>
  {/if}

  {#if canRevoke}
    {#if confirmingRevoke}
      <div
        class="space-y-2 rounded-md border border-destructive/40 bg-destructive/5 p-3"
        role="region"
        aria-labelledby="{uid}-revoke-title"
        data-testid="local-read-revoke-confirm-panel"
      >
        <p
          id="{uid}-revoke-title"
          class="text-xs font-semibold text-foreground"
        >
          {tr("ui.localRead.revokeConfirmTitle")}
        </p>
        <p class="text-xs text-muted-foreground">
          {tr("ui.localRead.revokeConfirmBody")}
        </p>
        <div class="flex flex-wrap items-center gap-2">
          <span bind:this={revokeCancelHost} class="contents">
            <Button
              variant="secondary"
              size="sm"
              disabled={actionsDisabled}
              testId="local-read-revoke-cancel"
              onclick={() => {
                confirmingRevoke = false;
              }}
            >
              {tr("ui.localRead.revokeCancel")}
            </Button>
          </span>
          <Button
            variant="destructive"
            size="sm"
            disabled={actionsDisabled}
            testId="local-read-revoke-confirm"
            onclick={() => void handleConfirmRevoke()}
          >
            {tr("ui.localRead.revokeConfirm")}
          </Button>
        </div>
      </div>
    {:else}
      <div class="pt-1">
        <Button
          variant="secondary"
          size="sm"
          disabled={actionsDisabled}
          testId="local-read-revoke"
          onclick={() => void openRevokeConfirm()}
        >
          {tr("ui.localRead.revokeAction")}
        </Button>
      </div>
    {/if}
  {/if}
</section>
