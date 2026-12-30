<script lang="ts">
  /**
   * The problem case of one adopted Home Assistant installation, on the page
   * where that installation is operated. Every step uses a route that already
   * exists; the server decides again whether it is permitted.
   */
  import {
    getCanonicalService,
    getGovernedActionCard,
    type AdoptedIncident,
    type CanonicalService,
  } from "#lib/api/services.js";
  import ServiceAdoptionConsentDialog from "#lib/components/inventory/ServiceAdoptionConsentDialog.svelte";
  import ServiceExpectedEffectDialog from "#lib/components/inventory/ServiceExpectedEffectDialog.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    incidentCauseText,
    incidentEpisodeText,
    incidentStateText,
    incidentStepText,
  } from "#lib/services/adopted-incident.js";
  import { effectReasonText } from "#lib/services/expected-effect.js";
  import { localReadBindingKey } from "#lib/services/local-read.js";
  import {
    isActionActive,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { when } from "./detail-helpers.js";

  interface Props {
    component: CanonicalService;
    incident: AdoptedIncident;
    named: boolean;
    tracker: ServiceActionTracker;
    onRestart: (component: CanonicalService) => void;
    onReloadQuietly: () => Promise<void>;
  }

  let {
    component,
    incident,
    named,
    tracker,
    onRestart,
    onReloadQuietly,
  }: Props = $props();

  let reviewing = $state(false);
  let naming = $state(false);
  let checking = $state(false);
  let checkFailed = $state(false);
  let checkedReason = $state<string>();

  const settled = $derived(incident.state === "resolved");
  const step = $derived(incidentStepText(incident));
  // A reload of the page does not check, so the answer just read is kept.
  const reason = $derived(checkedReason ?? incident.check_reason_code);
  const awaitsCheck = $derived(
    ["check_again", "trigger_expected_effect"].includes(
      incident.next_step ?? "",
    ),
  );
  const checkable = $derived(
    awaitsCheck ||
      ["repair_prepared", "await_escalation"].includes(
        incident.next_step ?? "",
      ) ||
      ["unavailable", "unconfirmed"].includes(incident.state),
  );
  const canManageLocalReadFromCheck = $derived(
    Boolean(
      component.adoption?.consent_given &&
      awaitsCheck &&
      reason &&
      [
        "home_assistant_confirm_again",
        "read_only_connection_unavailable",
        "home_assistant_answer_unproven",
        "expected_effect_changed",
      ].includes(reason),
    ),
  );

  // Reading the restart's card continues a pending readback or functional check.
  // Without a restart, reading the service checks an installation that recovered.
  async function checkAgain() {
    checking = true;
    checkFailed = false;
    checkedReason = undefined;
    try {
      if (incident.state === "open" && awaitsCheck)
        checkedReason = (await getCanonicalService(component.id))
          .adopted_incident?.check_reason_code;
      else if (incident.action_card_id)
        await getGovernedActionCard(incident.action_card_id);
    } catch {
      checkFailed = true;
    }
    await onReloadQuietly();
    checking = false;
  }
</script>

<section
  class="space-y-3 rounded-lg border p-4 text-sm text-foreground {settled
    ? 'border-border bg-muted/25'
    : 'border-warning/50 bg-warning/10'}"
  aria-labelledby="incident-{component.id}"
  data-testid="application-adopted-incident"
  data-state={incident.state}
>
  <h2 id="incident-{component.id}" class="text-base font-semibold">
    {tr("ui.adoptedIncident.title")}
    {#if named}<bdi class="font-mono text-xs font-normal"
        >{component.name || component.service_key}</bdi
      >{/if}
  </h2>
  <p role="status">{incidentStateText(incident)}</p>
  {#if incident.earlier_installation && incident.state !== "earlier_open"}
    <p>{tr("ui.adoptedIncident.earlierInstallation")}</p>
  {/if}

  {#if incident.causes.length > 0}
    <div>
      <h3 class="text-sm font-medium">{tr("ui.adoptedIncident.causes")}</h3>
      <ul class="mt-1 list-disc space-y-1 ps-5">
        {#each incident.causes as cause (cause.class)}
          <li data-cause={cause.class}>{incidentCauseText(cause)}</li>
        {/each}
      </ul>
    </div>
  {:else if incident.state === "open"}
    <p>{tr("ui.adoptedIncident.noCauseNow")}</p>
  {/if}

  {#if step || checkable}
    <div class="space-y-2">
      {#if step}
        <h3 class="text-sm font-medium">{tr("ui.adoptedIncident.nextStep")}</h3>
        <p data-step={incident.next_step}>{step}</p>
      {/if}
      {#if incident.next_step === "review_consent"}
        <Button
          variant="primary"
          size="sm"
          testId="incident-review-consent"
          onclick={() => (reviewing = true)}
          >{tr("ui.services.adoptionConsent.review")}</Button
        >
      {:else if incident.next_step === "name_expected_effect"}
        <Button
          variant="primary"
          size="sm"
          testId="incident-name-effect"
          onclick={() => (naming = true)}>{tr("ui.expectedEffect.open")}</Button
        >
      {:else if incident.next_step === "restart"}
        <Button
          variant="primary"
          size="sm"
          testId="incident-restart"
          disabled={isActionActive(tracker.jobs[component.id])}
          onclick={() => onRestart(component)}
          >{tr("ui.adoptedIncident.restart")}</Button
        >
      {:else if checkable}
        <div class="flex flex-wrap items-center gap-2">
          <Button
            variant="secondary"
            size="sm"
            testId="incident-check-again"
            disabled={checking}
            onclick={() => void checkAgain()}
            >{tr("ui.adoptedIncident.checkAgain")}</Button
          >
          {#if canManageLocalReadFromCheck}
            <Button
              variant="secondary"
              size="sm"
              testId="incident-manage-local-read"
              onclick={() => (naming = true)}
              >{tr("ui.expectedEffect.open")}</Button
            >
          {/if}
        </div>
      {/if}
      {#if reason && awaitsCheck}
        <p role="status" data-check-reason={reason}>
          {effectReasonText(reason)}
        </p>
      {/if}
      {#if checkFailed}
        <p role="alert">{tr("ui.adoptedIncident.checkUnreadable")}</p>
      {/if}
    </div>
  {/if}

  {#if incident.history?.length}
    <details>
      <summary class="min-h-11 cursor-pointer content-center font-medium">
        {tr("ui.adoptedIncident.history.title", {
          count: incident.history.length,
        })}
      </summary>
      <ol class="space-y-2">
        {#each incident.history as episode (episode.episode_id)}
          <li>
            <span class="text-muted-foreground">{when(episode.opened_at)}</span
            ><br />{incidentEpisodeText(episode)}
          </li>
        {/each}
      </ol>
    </details>
  {/if}
</section>

{#if reviewing}
  <ServiceAdoptionConsentDialog
    service={component}
    onClose={() => (reviewing = false)}
    onComplete={onReloadQuietly}
  />
{/if}

{#if naming}
  {#key localReadBindingKey( { authenticated: authStore.isAuthenticated, subject: authStore.currentUser?.sub, tenantId: authStore.currentUser?.tenantId, orgId: authStore.currentUser?.orgId, service: component } )}
    <ServiceExpectedEffectDialog
      service={component}
      onClose={() => (naming = false)}
      onComplete={onReloadQuietly}
    />
  {/key}
{/if}
