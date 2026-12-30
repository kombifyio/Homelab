<script lang="ts">
  import type { OwnerSlice } from "#lib/creation/core/index.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { useWizardField } from "#lib/wizard/validation-context.js";
  let { config, onedit }: {
    config: OwnerSlice;
    onedit: (field: "email" | "displayName", value: string) => void;
  } = $props();
  const emailField = useWizardField("owner-email");
</script>

<div class="owner-fields">
  <div class="email-field">
    <label for="owner-email">{tr("wizard.login.profile.email")}</label>
    <input
      id="owner-email"
      type="email"
      value={config.owner.email}
      oninput={(event) => onedit("email", event.currentTarget.value)}
      autocomplete="email"
      required
      aria-invalid={emailField.invalid ? "true" : undefined}
      aria-describedby={emailField.describedBy("owner-email-guidance")}
      placeholder="you@example.com"
    />
    {#if emailField.invalid}
      <span id={emailField.errorId} role="alert" class="field-error" data-testid="owner-email-error">
        {emailField.message}
      </span>
    {/if}
  </div>
  <label for="owner-display-name"
    ><span>{tr("wizard.login.profile.name")}</span>
    <input
      id="owner-display-name"
      type="text"
      value={config.owner.displayName}
      oninput={(event) => onedit("displayName", event.currentTarget.value)}
      autocomplete="name"
    />
  </label>
  <p id="owner-email-guidance">{tr("wizard.login.profile.emailHint")}</p>
</div>

<style>
  .owner-fields {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
    gap: 14px 22px;
    max-width: 850px;
    align-items: start;
  }
  label, .email-field {
    display: grid;
    gap: 8px;
    font-size: 13px;
    font-weight: 550;
  }
  input {
    width: 100%;
    min-width: 0;
    padding: 12px 14px;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--input);
    color: var(--foreground);
    font-size: 14px;
  }
  input::placeholder {
    color: var(--muted-foreground);
  }
  input:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  .field-error {
    color: var(--destructive);
    font-size: 13px;
    font-weight: 400;
    line-height: 1.5;
  }
  p {
    grid-column: 1 / -1;
    font-size: 12px;
    color: var(--muted-foreground);
    line-height: 1.7;
  }
  @media (max-width: 650px) {
    .owner-fields {
      grid-template-columns: 1fr;
    }
  }
</style>
