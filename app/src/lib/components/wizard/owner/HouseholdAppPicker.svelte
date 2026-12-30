<script lang="ts">
  import {
    householdApps,
    type HouseholdApp,
  } from "#lib/api/homelabIdentity.js";
  import { tr, getLocale, type MessageKey } from "#lib/i18n.svelte.js";
  import { householdAppLabel } from "./household-app-label.js";

  let {
    name,
    disabled = false,
    oninvite,
    current,
  }: {
    name: string;
    disabled?: boolean;
    current?: HouseholdApp[];
    oninvite?: (apps: HouseholdApp[]) => void;
  } = $props();

  // Suggestions only. Replace the visible checkboxes without saving or changing a role.
  // The same three people and apps as kombify Cloud offers.
  const suggestions: { label: MessageKey; apps: HouseholdApp[] }[] = [
    { label: "wizard.identity.adultApps", apps: ["photos", "media", "smart-home", "files"] },
    { label: "wizard.identity.childApps", apps: ["photos", "media", "smart-home"] },
    { label: "wizard.identity.guestApps", apps: ["photos", "media"] },
  ];

  let selected = $state<HouseholdApp[]>([]);
  let beforeSuggestion = $state<HouseholdApp[] | null>(null);
  function appList(apps: HouseholdApp[]) {
    return new Intl.ListFormat(getLocale()).format(apps.map(householdAppLabel));
  }
  let editing = $state(false);
  const unchanged = $derived(
    current &&
      current.length === selected.length &&
      current.every((app) => selected.includes(app)),
  );
</script>

{#if current && !editing}
  <button
    type="button"
    data-testid="household-edit-apps"
    class="min-h-10 rounded-md px-3 text-sm font-medium text-primary disabled:opacity-50"
    {disabled}
    onclick={() => {
      beforeSuggestion = null;
      selected = [...(current ?? [])];
      editing = true;
    }}
  >
    {tr("wizard.identity.editApps")}
  </button>
{:else}
  <fieldset
    class="min-w-0 w-full"
    {disabled}
    data-testid="household-app-picker"
  >
    <legend class="text-sm font-medium">
      {tr("wizard.identity.chooseApps", { name })}
    </legend>
    <details class="mt-2">
      <summary class="cursor-pointer py-2 text-sm font-medium text-primary">
        {tr("wizard.identity.appSuggestions")}
      </summary>
      <p class="max-w-prose text-sm leading-relaxed text-muted-foreground">
        {tr("wizard.identity.appSuggestionsHint")}
      </p>
      <div class="mt-2 flex flex-wrap gap-2">
        {#each suggestions as suggestion (suggestion.label)}
          <button
            type="button"
            class="min-h-10 rounded-md border border-border px-3 text-start text-sm disabled:opacity-50"
            data-testid={"household-suggest-" + suggestion.label.split(".").pop()}
            disabled={disabled || suggestion.apps.some((app) => !householdApps.includes(app))}
            onclick={() => {
              beforeSuggestion = [...selected];
              selected = [...suggestion.apps];
            }}
          >
            <span class="font-medium">{tr(suggestion.label)}</span>
            <span class="block text-xs text-muted-foreground">
              {appList(suggestion.apps)}
            </span>
          </button>
        {/each}
        {#if beforeSuggestion}
          <button
            type="button"
            class="min-h-10 px-2 text-sm text-primary"
            {disabled}
            onclick={() => {
              selected = beforeSuggestion ?? [];
              beforeSuggestion = null;
            }}
          >
            {tr("wizard.identity.undoSuggestion")}
          </button>
        {/if}
      </div>
    </details>
    <span class="sr-only" aria-live="polite">{appList(selected)}</span>
    <div class="mt-2 flex flex-wrap items-center gap-x-4 gap-y-1">
      {#each householdApps as app (app)}
        <label class="inline-flex min-h-10 items-center gap-2 text-sm">
          <input
            class="size-4 accent-primary"
            type="checkbox"
            value={app}
            bind:group={selected}
          />
          {householdAppLabel(app)}
        </label>
      {/each}
      {#if editing}
        <button
          type="button"
          class="min-h-10 px-2 text-sm"
          onclick={() => (editing = false)}
        >
          {tr("common.cancel")}
        </button>
      {/if}
      <button
        type="button"
        class="ms-auto min-h-10 rounded-md bg-primary px-3 text-sm font-medium text-primary-foreground disabled:cursor-not-allowed disabled:opacity-50"
        disabled={!oninvite || selected.length === 0 || unchanged}
        onclick={() => oninvite?.([...selected])}
      >
        {tr(editing ? "wizard.identity.saveApps" : "wizard.identity.invite")}
      </button>
    </div>
  </fieldset>
{/if}
