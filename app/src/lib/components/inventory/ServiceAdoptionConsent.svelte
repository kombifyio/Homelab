<script lang="ts">
  /**
   * What the household owner agrees to when an existing installation is taken
   * over, as the server wrote it. An entry without a text here is shown by its
   * id: nothing the person agrees to is left out.
   */
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import type { ApplicationAdoptionConsent } from "#lib/api/services.js";
  import { POWER_RIGHTS } from "#lib/adoption/consent.js";
  import Button from "#lib/components/ui/Button.svelte";

  let {
    consent,
    disabled = false,
    onTakeBack,
    agreed = $bindable(false),
  }: {
    consent: ApplicationAdoptionConsent;
    disabled?: boolean;
    /** Offered for each power action of an approval in force. */
    onTakeBack?: (right: string) => void;
    agreed?: boolean;
  } = $props();

  const RIGHTS: Record<string, MessageKey> = {
    verify: "ui.services.adoptionConsent.right.verify",
    start: "ui.services.adoptionConsent.right.start",
    stop: "ui.services.adoptionConsent.right.stop",
    restart: "ui.services.adoptionConsent.right.restart",
    release: "ui.services.adoptionConsent.right.release",
  };
  const CHANGES: Record<string, MessageKey> = {
    lifecycle_record: "ui.services.adoptionConsent.change.lifecycle_record",
    power_control: "ui.services.adoptionConsent.change.power_control",
  };
  const text = (keys: Record<string, MessageKey>, id: string) =>
    keys[id] ? tr(keys[id]) : id;
  const grantedPowerActions = $derived(
    consent.rights
      .filter((right) => POWER_RIGHTS.includes(right))
      .map((right) => text(RIGHTS, right)),
  );
  const changeText = (id: string) =>
    id === "power_control" && grantedPowerActions.length > 0
      ? tr("ui.services.adoptionConsent.change.power_control_actions", {
          actions: grantedPowerActions.join(", "),
        })
      : text(CHANGES, id);
  const time = (value: string) =>
    formatDateTime(new Date(value), {
      dateStyle: "medium",
      timeStyle: "short",
    });
</script>

<section class="space-y-3 text-sm" data-testid="service-adoption-consent">
  <p>
    {tr("ui.services.adoptionConsent.scope", {
      container: consent.container_id.slice(0, 12),
    })}
  </p>
  <div>
    <h4 class="text-sm font-normal text-muted-foreground">
      {tr("ui.services.adoptionConsent.rights")}
    </h4>
    <ul class="list-disc ps-5">
      {#each consent.rights as right (right)}
        <li>
          {text(RIGHTS, right)}
          {#if onTakeBack && POWER_RIGHTS.includes(right)}
            <Button
              variant="ghost"
              size="sm"
              {disabled}
              ariaLabel={tr("ui.services.adoptionConsent.takeBackOne", {
                right: text(RIGHTS, right),
              })}
              testId={`take-back-${right}`}
              onclick={() => onTakeBack(right)}
              >{tr("ui.services.adoptionConsent.takeBack")}</Button
            >
          {/if}
        </li>
      {/each}
    </ul>
  </div>
  <div>
    <h4 class="text-sm font-normal text-muted-foreground">
      {tr("ui.services.adoptionConsent.changes")}
    </h4>
    <ul class="list-disc ps-5">
      {#each consent.host_changes as change (change.id)}
        <li>{changeText(change.id)}</li>
      {/each}
    </ul>
  </div>
  <p>{tr("ui.services.adoptionConsent.unchanged")}</p>
  <p>{tr("ui.services.adoptionConsent.rightsEnd")}</p>
  {#if consent.decided_at}
    <p class="text-muted-foreground">
      {tr("ui.services.adoptionConsent.givenAt", {
        time: time(consent.decided_at),
      })}
    </p>
    {#if consent.narrowed_at}
      <p class="text-muted-foreground">
        {tr("ui.services.adoptionConsent.narrowedAt", {
          time: time(consent.narrowed_at),
        })}
      </p>
    {/if}
  {:else}
    <p class="text-muted-foreground">
      {tr("ui.services.adoptionConsent.approveBy", {
        time: time(consent.approve_by),
      })}
    </p>
    <label class="flex items-start gap-2">
      <input
        type="checkbox"
        class="mt-1"
        bind:checked={agreed}
        {disabled}
        data-testid="agree-adoption-consent"
      />
      {tr("ui.services.adoptionConsent.agree")}
    </label>
  {/if}
</section>
