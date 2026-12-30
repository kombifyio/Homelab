<script lang="ts">
  import { tick } from "svelte";
  import {
    setupConflictMessage,
    type SetupConflict,
  } from "#lib/creation/core/validation.js";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    useWizardField,
    type WizardFieldState,
  } from "#lib/wizard/validation-context.js";
  import WizardFieldError from "../WizardFieldError.svelte";

  let {
    conflict,
    extras = [],
    pending,
    keep,
    change,
    onResolve,
  }: {
    conflict?: SetupConflict;
    extras?: string[];
    pending?: WizardFieldState;
    keep?: string;
    change?: string;
    onResolve?: (changeApp: boolean) => void;
  } = $props();

  const fields = {
    "files-office": useWizardField("files-office", "immediate"),
    "photos-extras": useWizardField("photos-extras", "immediate"),
    "ai-chat": useWizardField("ai-chat", "immediate"),
    "ai-documents": useWizardField("ai-documents", "immediate"),
    "files-app": useWizardField("files-app", "immediate"),
    "dev-app": useWizardField("dev-app", "immediate"),
    "dev-runner": useWizardField("dev-runner", "immediate"),
    "dev-ai": useWizardField("dev-ai", "immediate"),
    "smart-home-matter": useWizardField("smart-home-matter", "immediate"),
    "smart-home-openhab": useWizardField("smart-home-openhab", "immediate"),
    "mail-role": useWizardField("mail-role", "immediate"),
  };
  const field = $derived(conflict ? fields[conflict] : pending);
  const prompt = $derived(
    conflict === "files-office" ||
      conflict === "photos-extras" ||
      conflict === "ai-documents" ||
      conflict === "dev-runner" ||
      conflict === "dev-ai" ||
      conflict === "smart-home-matter" ||
      conflict === "smart-home-openhab",
  );

  async function resolve(event: MouseEvent, changeApp: boolean) {
    const card = (event.currentTarget as HTMLElement).closest(".goal-card");
    onResolve?.(changeApp);
    await tick();
    const target =
      card?.querySelector<HTMLElement>(
        "fieldset[aria-describedby] button:enabled",
      ) ??
      card?.querySelector<HTMLElement>('input[value="office"]:enabled') ??
      card?.querySelector<HTMLElement>(".goal-templates summary") ??
      card?.querySelector<HTMLElement>(
        '.kf-uc-setup-dot[aria-current="step"]',
      ) ??
      card?.querySelector<HTMLElement>(
        ".app-picker:enabled, .switch-option:enabled",
      );
    target?.focus();
  }
</script>

{#if field}
  <fieldset
    class="min-w-0"
    aria-describedby={prompt ? field.errorId : field.describedBy()}
  >
    <legend class="sr-only">{tr("wizard.goals.configure.tab")}</legend>
    {#if prompt && conflict}
      <!-- A requested switch is a normal decision. The sandbox has no
           validation context, but needs the same explanation and controls. -->
      <p
        class="my-2 text-sm"
        role="status"
        id={field.errorId}
        data-testid={field.errorId}
      >
        {tr(setupConflictMessage(conflict))}
        {#if extras.length}
          <strong class="block">{extras.join(" · ")}</strong>
        {/if}
      </p>
    {:else}
      <WizardFieldError {field} />
    {/if}
    <div class="flex flex-wrap gap-2">
      {#if pending?.retry}
        <button
          type="button"
          data-kx="control"
          data-variant="secondary"
          onclick={() => pending?.retry?.(new AbortController().signal)}
          >{tr("wizard.goals.saved.refresh")}</button
        >
      {/if}
      {#if keep}
        <button
          type="button"
          data-kx="control"
          data-variant="secondary"
          onclick={(event) => resolve(event, false)}>{keep}</button
        >
      {/if}
      {#if change}
        <button
          type="button"
          data-kx="control"
          data-variant="secondary"
          onclick={(event) => resolve(event, true)}>{change}</button
        >
      {/if}
    </div>
  </fieldset>
{/if}

<style>
  button {
    min-height: 44px;
    flex: 1 1 130px;
    padding: 8px 14px;
    color: var(--foreground);
    font-size: 0.875rem;
    font-weight: 600;
    line-height: 1.35;
    overflow-wrap: anywhere;
    border: 1px solid var(--border);
    border-radius: var(--radius-control, 10px);
    cursor: pointer;
  }
  button:hover {
    border-color: var(--primary);
  }
  button:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
</style>
