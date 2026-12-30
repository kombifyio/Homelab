<script lang="ts">
  /**
   * One described setting of an installed application: its words, the control
   * its type asks for, the rule it breaks, and the way back to the default.
   * A release without the newer descriptor parts shows the same field without
   * them.
   */
  import { tick } from "svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { TriangleAlert } from "@lucide/svelte";
  import type {
    PublicConfigurationSetting,
    PublicSettingValue,
  } from "#lib/api/useCaseConfiguration.js";
  import {
    settingHelp,
    settingLabel,
    settingProblem,
    settingUnit,
    settingValueText,
    timeZones,
  } from "#lib/services/use-case-settings.js";

  let {
    field,
    value,
    onchange,
  }: {
    field: PublicConfigurationSetting;
    value: PublicSettingValue | undefined;
    onchange: (next: PublicSettingValue) => void;
  } = $props();

  const id = $derived(`configure-setting-${field.key}`);
  const help = $derived(settingHelp(field));
  // A stored value the person has not touched is never called wrong.
  const problem = $derived(
    Object.is(value, field.current) ? undefined : settingProblem(field, value),
  );
  // Being turned on now: its help says what that opens up.
  const opens = $derived(
    Boolean(field.widens) && value === true && field.current !== true,
  );
  // An emptied number field reads as NaN, which is a problem and never sent.
  const emptied = $derived(Number.isNaN(value));
  const canReset = $derived(
    field.default !== undefined && !Object.is(value, field.default),
  );
  const describedBy = $derived(
    [
      help && `${id}-help`,
      field.default !== undefined && `${id}-default`,
      problem && `${id}-problem`,
    ]
      .filter(Boolean)
      .join(" ") || undefined,
  );
  const inputClass =
    "w-full rounded-lg border border-border bg-background px-3 py-2 text-sm text-foreground";

  // The button leaves with the difference it takes back, so the keyboard goes on in the field.
  async function reset() {
    if (field.default === undefined) return;
    onchange(field.default);
    await tick();
    document.getElementById(id)?.focus();
  }

  function chooseOption(index: number) {
    const next = field.options?.[index];
    if (next !== undefined) onchange(next);
  }
</script>

<div class="space-y-1.5" data-testid={`${id}-field`}>
  {#if field.type === "boolean" && !field.options?.length}
    <label
      class="flex items-center gap-2.5 text-sm font-medium text-foreground"
    >
      <input
        {id}
        type="checkbox"
        class="h-4 w-4 shrink-0"
        checked={value === true}
        aria-describedby={describedBy}
        onchange={(event) => onchange(event.currentTarget.checked)}
        data-testid={id}
      />
      {settingLabel(field)}
    </label>
  {:else}
    <label for={id} class="block text-sm font-medium text-foreground"
      >{settingLabel(field)}</label
    >
  {/if}
  {#if help}
    <p
      id={`${id}-help`}
      class={opens
        ? "flex max-w-prose gap-2 rounded-lg border border-warning/40 bg-warning/10 px-3 py-2 text-sm text-foreground"
        : "max-w-prose text-sm text-muted-foreground"}
      data-opens={opens || undefined}
    >
      {#if opens}<TriangleAlert
          class="mt-0.5 h-4 w-4 shrink-0 text-warning"
          aria-hidden="true"
        />{/if}
      <span>{help}</span>
    </p>
  {/if}
  {#if field.options?.length}
    <select
      {id}
      class={inputClass}
      value={field.options.findIndex((option) => Object.is(option, value))}
      aria-describedby={describedBy}
      onchange={(event) => chooseOption(Number(event.currentTarget.value))}
      data-testid={id}
    >
      <option value={-1} disabled>{tr("configure.keep")}</option>
      {#each field.options as option, index (index)}
        <option value={index}>{settingValueText(field, option)}</option>
      {/each}
    </select>
  {:else if field.type === "number"}
    <div class="flex items-center gap-2">
      <input
        {id}
        type="number"
        min={field.min}
        max={field.max}
        step={field.step ?? "any"}
        required={emptied}
        class="{inputClass} sm:max-w-40"
        value={emptied ? "" : (value ?? "")}
        aria-invalid={problem ? true : undefined}
        aria-describedby={describedBy}
        oninput={(event) => onchange(event.currentTarget.valueAsNumber)}
        data-testid={id}
      />
      {#if field.unit}
        <span class="text-sm text-muted-foreground">{settingUnit(field)}</span>
      {/if}
    </div>
  {:else if field.type === "string"}
    <input
      {id}
      type="text"
      class={inputClass}
      maxlength={field.max_length}
      list={field.format === "time-zone" ? `${id}-zones` : undefined}
      autocomplete="off"
      spellcheck={field.format || field.pattern ? false : undefined}
      value={value ?? ""}
      aria-invalid={problem ? true : undefined}
      aria-describedby={describedBy}
      oninput={(event) => onchange(event.currentTarget.value)}
      data-testid={id}
    />
    {#if field.format === "time-zone"}
      <datalist id={`${id}-zones`}>
        {#each timeZones() as zone (zone)}<option value={zone}></option>{/each}
      </datalist>
    {/if}
  {/if}
  {#if problem}
    <p id={`${id}-problem`} class="text-sm text-destructive" role="status">
      {problem}
    </p>
  {/if}
  {#if field.default !== undefined}
    <p
      class="flex min-h-6 flex-wrap items-center gap-x-3 text-sm text-muted-foreground"
    >
      <span id={`${id}-default`}
        >{tr("configure.default", {
          value: settingValueText(field, field.default),
        })}</span
      >
      {#if canReset}
        <button
          type="button"
          class="text-primary hover:underline"
          aria-label={tr("configure.resetSetting", {
            setting: settingLabel(field),
          })}
          onclick={reset}
          data-testid={`${id}-reset`}>{tr("configure.reset")}</button
        >
      {/if}
    </p>
  {/if}
</div>
