<script lang="ts">
  /**
   * The approval of an application that is already taken over: shown when it is
   * on record, asked for when it or a part of it is missing, and taken back
   * right by right. Nothing is sent to the server.
   */
  import { onMount } from "svelte";
  import {
    approveAdoptionConsent,
    narrowAdoptionConsent,
    readAdoptionConsent,
    type ApplicationAdoptionConsentState,
    type CanonicalService,
  } from "#lib/api/services.js";
  import { adoptionConsentErrorText, POWER_RIGHTS } from "#lib/adoption/consent.js";
  import Modal from "#lib/components/Modal.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import ServiceAdoptionConsent from "./ServiceAdoptionConsent.svelte";

  let {
    service,
    onClose,
    onComplete,
  }: {
    service: CanonicalService;
    onClose: () => void;
    onComplete: () => Promise<void>;
  } = $props();

  let current = $state<ApplicationAdoptionConsentState | null>(null);
  let agreed = $state(false);
  let again = $state(false);
  let busy = $state(false);
  let error = $state<string | null>(null);

  async function run(action: () => Promise<ApplicationAdoptionConsentState>) {
    busy = true;
    error = null;
    try {
      current = await action();
      again = false;
      return true;
    } catch (cause) {
      error = adoptionConsentErrorText(cause);
      return false;
    } finally {
      agreed = false;
      busy = false;
    }
  }
  const load = () => run(() => readAdoptionConsent(service.id));
  const shown = $derived(again ? current?.offer : current?.consent);
  const deciding = $derived(!!shown && !shown.decided_at);
  const powers = $derived(
    (deciding ? [] : (shown?.rights ?? [])).filter((right) =>
      POWER_RIGHTS.includes(right),
    ),
  );
  async function approve() {
    const offered = shown!;
    if (await run(() => approveAdoptionConsent(service.id, offered)))
      await onComplete();
  }
  async function keep(rights: string[]) {
    if (await run(() => narrowAdoptionConsent(service.id, rights)))
      await onComplete();
  }
  onMount(load);
</script>

<Modal title={tr("ui.services.adoptionConsent.title")} {onClose}>
  <div class="space-y-4" data-testid="service-adoption-consent-dialog">
    <p class="text-sm">{service.name}</p>
    {#if shown}
      <ServiceAdoptionConsent
        consent={shown}
        disabled={busy || error !== null}
        onTakeBack={deciding
          ? undefined
          : (right) => keep(powers.filter((other) => other !== right))}
        bind:agreed
      />
    {/if}
    {#if powers.length > 0}
      <p class="text-sm text-muted-foreground">
        {tr("ui.services.adoptionConsent.takeBackEffect")}
      </p>
    {/if}
    {#if error}<p class="text-sm text-destructive" role="alert">{error}</p>{/if}
  </div>
  {#snippet footer()}
    <Button variant="secondary" onclick={onClose}
      >{tr("ui.common.close")}</Button
    >
    {#if error}
      <Button variant="primary" onclick={load} disabled={busy}
        >{tr("ui.services.adoptionDraft.readAgain")}</Button
      >
    {:else if deciding}
      <Button
        variant="primary"
        onclick={approve}
        disabled={busy || !agreed}
        testId="approve-adoption-consent"
        >{tr("ui.services.adoptionConsent.allow")}</Button
      >
    {:else}
      {#if powers.length > 0}
        <Button
          variant="secondary"
          onclick={() => keep([])}
          disabled={busy}
          testId="take-back-all"
          >{tr("ui.services.adoptionConsent.takeBackAll")}</Button
        >
      {/if}
      {#if current?.offer}
        <Button
          variant="primary"
          onclick={() => (again = true)}
          disabled={busy}
          testId="allow-again"
          >{tr("ui.services.adoptionConsent.allowAgain")}</Button
        >
      {/if}
    {/if}
  {/snippet}
</Modal>
