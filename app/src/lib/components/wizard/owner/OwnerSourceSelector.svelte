<script lang="ts">
  import {
    Check,
    UserRound,
    UserRoundPlus,
    BadgeCheck,
    House,
  } from "@lucide/svelte";
  import type { WizardDeploymentLane } from "#lib/wizard/index.js";
  import type { OwnerSlice } from "#lib/creation/core/index.js";
  import type { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import WizardFieldError from "../WizardFieldError.svelte";
  import CloudLinkCard from "./CloudLinkCard.svelte";
  import LocalOwnerForm from "./LocalOwnerForm.svelte";
  import OwnerProfileSummary from "./OwnerProfileSummary.svelte";
  let {
    config,
    owner,
    lane,
  }: {
    config: OwnerSlice;
    owner: OwnerStepState;
    lane: WizardDeploymentLane;
  } = $props();
  const legendId = $props.id();
  const profile = useWizardField("owner-profile");
  const profileSelected = $derived(
    owner.bootstrapAuto || config.owner.source === "cloud-linked",
  );
  const email = $derived(
    lane === "saas" ? owner.signedInEmail : owner.cloudLink.external_email,
  );
  const name = $derived(
    lane === "saas"
      ? owner.signedInAccount.displayName
      : owner.cloudLink.external_name,
  );
  const profileReady = $derived(
    lane === "saas" ? owner.signedInProfileReady : owner.cloudLinkReady,
  );
</script>

{#if owner.bootstrapSkipped}
  <div class="existing-owner">
    <House size={32} aria-hidden="true" />
    <div>
      <h3>{tr("wizard.login.profile.existing")}</h3>
      <p>{tr("wizard.login.profile.existingHint")}</p>
    </div>
  </div>
{:else}
  <fieldset
    class="owner-options"
    role="radiogroup"
    aria-labelledby={legendId}
    aria-invalid={profile.invalid ? "true" : undefined}
    aria-describedby={profile.describedBy()}
  >
    <legend id={legendId} class="sr-only">{tr("wizard.login.owner.title")}</legend>
    <label class="owner-choice" class:selected={profileSelected}>
      <input
        type="radio"
        name="homelab-owner-source"
        checked={profileSelected}
        onchange={() =>
          lane === "saas"
            ? owner.useAutoOwnerBootstrap()
            : owner.selectOwnerSource("cloud-linked")}
        data-testid={lane === "saas"
          ? "owner-auto-default"
          : "owner-source-cloud-linked-select"}
      />
      <span class="choice-art" aria-hidden="true"
        ><UserRound size={34} strokeWidth={1.3} /><span class="art-detail"
          ><BadgeCheck size={19} /></span
        ></span
      >
      <span class="choice-copy"
        ><strong>{tr("wizard.login.profile.title")}</strong><span
          >{tr("wizard.login.profile.description")}</span
        ></span
      >
      <span class="choice-check" aria-hidden="true"
        >{#if profileSelected}<Check size={14} />{/if}</span
      >
    </label>
    <label class="owner-choice" class:selected={!profileSelected}>
      <input
        type="radio"
        name="homelab-owner-source"
        checked={!profileSelected}
        onchange={() => owner.useCustomOwnerBootstrap()}
        data-testid="owner-source-local"
      />
      <span class="choice-art" aria-hidden="true"
        ><UserRoundPlus size={34} strokeWidth={1.3} /></span
      >
      <span class="choice-copy"
        ><strong>{tr("wizard.login.profile.local")}</strong><span
          >{tr("wizard.login.profile.localDescription")}</span
        ></span
      >
      <span class="choice-check" aria-hidden="true"
        >{#if !profileSelected}<Check size={14} />{/if}</span
      >
    </label>
  </fieldset>
  <div class="owner-detail">
    <WizardFieldError field={profile} />
    {#if profileSelected}
      {#if lane !== "saas"}<CloudLinkCard {config} {owner} flat />
      {:else}
        <OwnerProfileSummary {name} {email} verified={profileReady} />
      {/if}
      {#if !profile.invalid || lane !== "saas"}
      <p
        class="profile-note"
        class:needs-verification={lane === "saas" && !profileReady}
      >
        {tr(
          lane === "saas" && !profileReady
            ? "wizard.login.profile.unverified"
            : "wizard.login.profile.dataOnly",
        )}
      </p>
      {/if}
    {:else}<LocalOwnerForm {config} onedit={owner.editLocalOwner} />{/if}
  </div>
{/if}

<style>
  .owner-options {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 18px;
    border: 0;
    padding: 0;
    margin: 0;
  }
  .owner-choice {
    position: relative;
    display: flex;
    align-items: center;
    gap: 22px;
    padding: 27px 26px;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    cursor: pointer;
    transition:
      border-color 160ms,
      background 160ms;
  }
  .owner-choice:hover,
  .owner-choice.selected {
    border-color: var(--primary);
    background: color-mix(in oklch, var(--primary) 5%, var(--card));
  }
  .owner-choice:has(input:focus-visible) {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
  }
  .owner-choice input {
    position: absolute;
    opacity: 0;
    inline-size: 1px;
    block-size: 1px;
  }
  .choice-art {
    position: relative;
    display: grid;
    flex-shrink: 0;
    place-items: center;
    width: 68px;
    height: 68px;
    color: var(--primary);
    border: 1px solid color-mix(in oklch, var(--primary) 20%, transparent);
    border-radius: 50%;
  }
  .art-detail {
    position: absolute;
    inset-inline-end: -5px;
    bottom: 1px;
    background: var(--card);
    padding: 3px;
    border-radius: 50%;
  }
  .choice-copy {
    display: grid;
    gap: 7px;
    padding-inline-end: 10px;
  }
  .choice-copy strong {
    font-size: 16px;
    font-weight: 600;
    line-height: 1.45;
  }
  .choice-copy > span,
  .profile-note,
  .existing-owner p {
    font-size: 13px;
    line-height: 1.7;
    color: var(--muted-foreground);
  }
  .choice-check {
    position: absolute;
    inset-inline-end: 14px;
    top: 14px;
    width: 21px;
    height: 21px;
    display: grid;
    place-items: center;
    border: 1px solid var(--border);
    border-radius: 50%;
  }
  .selected .choice-check {
    background: var(--primary);
    border-color: var(--primary);
    color: var(--primary-foreground);
  }
  .owner-detail {
    padding-block: 25px 10px;
  }
  .existing-owner {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 15px;
  }
  .profile-note {
    margin-top: 14px;
  }
  .needs-verification {
    color: var(--warning);
  }
  .existing-owner h3 {
    font-size: 18px;
    margin-bottom: 6px;
  }
  @media (max-width: 700px) {
    .owner-options {
      grid-template-columns: 1fr;
    }
    .owner-choice {
      padding: 22px;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .owner-choice {
      transition: none;
    }
  }
</style>
