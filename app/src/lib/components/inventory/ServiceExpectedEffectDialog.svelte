<script lang="ts">
  /**
   * The owner names what proves that an adopted Home Assistant works, either
   * through a tokenless local read or from what an existing read connection
   * shows right now. Nothing is triggered or switched here.
   */
  import { onMount } from "svelte";
  import {
    confirmExpectedEffect,
    readExpectedEffect,
    removeExpectedEffect,
    type CanonicalService,
    type ExpectedEffectState,
    type LocalReadState,
  } from "#lib/api/services.js";
  import { accountChange } from "#lib/auth/account-change.svelte.js";
  import Modal from "#lib/components/Modal.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatDateTime, tr } from "#lib/i18n.svelte.js";
  import {
    effectErrorText,
    effectReasonText,
    effectText,
  } from "#lib/services/expected-effect.js";
  import {
    localReadBindingKey,
    localReadErrorKind,
  } from "#lib/services/local-read.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import ServiceLocalReadSection from "./ServiceLocalReadSection.svelte";

  let {
    service,
    onClose,
    onComplete,
  }: {
    service: CanonicalService;
    onClose: () => void;
    onComplete: () => Promise<void>;
  } = $props();

  let current = $state<ExpectedEffectState | null>(null);
  let localRead = $state<LocalReadState | null>(null);
  let localReadRefreshSignal = $state(0);
  let chosen = $state(-1);
  let withValue = $state(true);
  let busy = $state(false);
  let localReadBusy = $state(false);
  const actionsBusy = $derived(busy || localReadBusy);
  let error = $state<string | null>(null);
  let consentEnded = $state(false);
  let adoptionEnded = $state(false);

  let mounted = false;
  let generation = 0;
  let activeAbort: AbortController | null = null;
  let lastBindingKey = "";

  const bindingKey = $derived(
    localReadBindingKey({
      authenticated: authStore.isAuthenticated,
      subject: authStore.currentUser?.sub,
      tenantId: authStore.currentUser?.tenantId,
      orgId: authStore.currentUser?.orgId,
      service,
    }),
  );

  const initialAdoptionEnded = $derived(
    service.management_state !== "managed" ||
      (!service.adoption?.consent_given && !service.adoption?.consent_required),
  );
  const initialConsentEnded = $derived(
    Boolean(service.adoption?.consent_required) &&
      !service.adoption?.consent_given,
  );
  const isAdoptionEnded = $derived(adoptionEnded || initialAdoptionEnded);
  const isConsentEnded = $derived(
    !isAdoptionEnded && (consentEnded || initialConsentEnded),
  );
  const localReadConnected = $derived(localRead?.status === "connected");
  const offers = $derived(current?.offers ?? []);
  const offer = $derived(offers[chosen]?.target);
  const showExpectedEffectReason = $derived(
    Boolean(
      current?.reason_code &&
      !(
        localReadConnected &&
        current.reason_code === "read_only_connection_unavailable"
      ),
    ),
  );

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

  async function run(
    action: (
      serviceId: string,
      signal: AbortSignal,
    ) => Promise<ExpectedEffectState>,
  ) {
    if (!mounted || !authStore.isAuthenticated || accountChange.leaving) {
      return false;
    }
    const controller = abortInFlight();
    const seq = generation;
    const startedKey = bindingKey;
    const targetServiceId = service.id;
    busy = true;
    error = null;
    try {
      const next = await action(targetServiceId, controller.signal);
      if (!isCurrent(seq, startedKey, controller.signal)) return false;
      current = next;
      chosen = -1;
      withValue = true;
      return true;
    } catch (cause) {
      if (!isCurrent(seq, startedKey, controller.signal)) return false;
      const kind = localReadErrorKind(cause);
      if (kind === "adoption_ended") {
        adoptionEnded = true;
        current = null;
        error = null;
        return false;
      }
      if (kind === "consent_ended") {
        consentEnded = true;
        current = null;
        error = null;
        return false;
      }
      error = effectErrorText(cause);
      return false;
    } finally {
      if (isCurrent(seq, startedKey, controller.signal)) {
        busy = false;
      }
    }
  }

  const load = () => {
    if (isAdoptionEnded || isConsentEnded) return Promise.resolve(false);
    return run((id, signal) => readExpectedEffect(id, signal));
  };

  async function refreshAll() {
    localReadRefreshSignal += 1;
    if (!isAdoptionEnded && !isConsentEnded) {
      await load();
    }
  }

  async function confirm() {
    if (!offer) return;
    const target = { ...offer, value: withValue ? offer.value : undefined };
    const startedKey = bindingKey;
    if (await run((id, signal) => confirmExpectedEffect(id, target, signal))) {
      if (mounted && bindingKey === startedKey && !accountChange.leaving) {
        await onComplete();
      }
    }
  }

  async function remove() {
    const startedKey = bindingKey;
    if (await run((id, signal) => removeExpectedEffect(id, signal))) {
      if (mounted && bindingKey === startedKey && !accountChange.leaving) {
        await onComplete();
      }
    }
  }

  async function handleLocalReadConnected(effect: ExpectedEffectState) {
    const startedKey = bindingKey;
    current = effect;
    chosen = -1;
    withValue = true;
    error = null;
    if (mounted && bindingKey === startedKey && !accountChange.leaving) {
      await onComplete();
    }
  }

  async function handleLocalReadRevoked() {
    const startedKey = bindingKey;
    if (!isAdoptionEnded && !isConsentEnded) {
      await load();
    }
    if (mounted && bindingKey === startedKey && !accountChange.leaving) {
      await onComplete();
    }
  }

  $effect(() => {
    const key = bindingKey;
    const leaving = accountChange.leaving;
    const authed = authStore.isAuthenticated;
    if (!mounted) return;
    if (leaving || !authed) {
      activeAbort?.abort();
      activeAbort = null;
      generation += 1;
      current = null;
      localRead = null;
      chosen = -1;
      withValue = true;
      busy = false;
      error = null;
      lastBindingKey = key;
      return;
    }
    if (key !== lastBindingKey) {
      lastBindingKey = key;
      activeAbort?.abort();
      activeAbort = null;
      generation += 1;
      current = null;
      localRead = null;
      chosen = -1;
      withValue = true;
      busy = false;
      error = null;
      consentEnded = false;
      adoptionEnded = false;
      void load();
    }
  });

  onMount(() => {
    mounted = true;
    lastBindingKey = bindingKey;
    if (!isAdoptionEnded && !isConsentEnded) {
      void load();
    }
    return () => {
      mounted = false;
      activeAbort?.abort();
      activeAbort = null;
      generation += 1;
    };
  });
</script>

<Modal title={tr("ui.expectedEffect.title")} {onClose}>
  <div class="space-y-4 text-sm" data-testid="service-expected-effect-dialog">
    {#if !isAdoptionEnded && !isConsentEnded}
      <p>{tr("ui.expectedEffect.intro")}</p>
    {/if}

    <ServiceLocalReadSection
      {service}
      consentEnded={isConsentEnded}
      adoptionEnded={isAdoptionEnded}
      externalBusy={busy}
      onBusyChange={(pending) => {
        localReadBusy = pending;
      }}
      refreshSignal={localReadRefreshSignal}
      onStateChange={(next) => {
        localRead = next;
      }}
      onConnected={handleLocalReadConnected}
      onRevoked={handleLocalReadRevoked}
    />

    {#if !isAdoptionEnded && !isConsentEnded}
      {#if current?.target && !localReadConnected}
        <div data-testid="expected-effect-current">
          <p class="text-muted-foreground">
            {tr("ui.expectedEffect.current", {
              time: current.confirmed_at
                ? formatDateTime(current.confirmed_at)
                : "",
            })}
          </p>
          <p class="[overflow-wrap:anywhere]">{effectText(current.target)}</p>
        </div>
      {/if}
      {#if showExpectedEffectReason && current?.reason_code}
        <p role="status">{effectReasonText(current.reason_code)}</p>
      {:else if !localReadConnected && offers.length > 0}
        <fieldset class="space-y-2" disabled={actionsBusy}>
          <legend class="mb-1">{tr("ui.expectedEffect.offers")}</legend>
          {#each offers as { target }, index (`${target.automation.entity_id} ${target.device.entity_id}`)}
            <label class="flex min-h-11 items-start gap-2 py-1">
              <input
                type="radio"
                class="mt-1"
                name="expected-effect"
                value={index}
                bind:group={chosen}
              />
              <span class="min-w-0 [overflow-wrap:anywhere]"
                >{effectText(target)}</span
              >
            </label>
          {/each}
        </fieldset>
        {#if offer?.value}
          <label class="flex items-start gap-2">
            <input
              type="checkbox"
              class="mt-1"
              bind:checked={withValue}
              disabled={actionsBusy}
              data-testid="expected-effect-value"
            />
            {tr("ui.expectedEffect.withValue")}
          </label>
        {/if}
      {:else if !localReadConnected && current?.offers}
        <p role="status">{tr("ui.expectedEffect.none")}</p>
      {/if}
      {#if error}<p class="text-destructive" role="alert">{error}</p>{/if}
    {/if}
  </div>
  {#snippet footer()}
    <Button variant="secondary" onclick={onClose}
      >{tr("ui.common.close")}</Button
    >
    {#if current?.target && !localReadConnected && !isAdoptionEnded && !isConsentEnded}
      <Button
        variant="secondary"
        onclick={remove}
        disabled={actionsBusy}
        testId="remove-expected-effect">{tr("ui.expectedEffect.remove")}</Button
      >
    {/if}
    {#if !isAdoptionEnded && !isConsentEnded}
      <Button
        variant="secondary"
        onclick={() => void refreshAll()}
        disabled={actionsBusy}
        testId="read-expected-effect"
        >{tr("ui.services.adoptionDraft.readAgain")}</Button
      >
    {/if}
    {#if !localReadConnected && !isAdoptionEnded && !isConsentEnded && offers.length > 0}
      <Button
        variant="primary"
        onclick={confirm}
        disabled={actionsBusy || !offer}
        testId="confirm-expected-effect"
        >{tr("ui.expectedEffect.confirm")}</Button
      >
    {/if}
  {/snippet}
</Modal>
