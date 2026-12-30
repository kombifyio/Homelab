<!--
  RecoveryPassphraseCard - optional client-side hashed recovery passphrase
  for custom owner bootstraps. Plaintext never leaves the browser; only the
  argon2id hash is stored on the config.
-->
<script lang="ts">
  import type { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";
  import WizardFieldError from "../WizardFieldError.svelte";
  import { useWizardField } from "#lib/wizard/validation-context.js";

  interface Props {
    owner: OwnerStepState;
  }

  let { owner }: Props = $props();
  const recoveryField = useWizardField("owner-recovery");
  const confirmField = useWizardField("owner-confirm");
  const mismatch = $derived(
    Boolean(owner.recoveryPassphraseConfirm) && !owner.recoveryPassphrasesMatch,
  );
</script>

<div class="space-y-4" data-testid="recovery-passphrase-card">
  <div>
    <h3 class="text-lg font-semibold text-foreground">
      {tr("wizard.login.recovery.extra")}
    </h3>
    <p class="text-sm text-muted-foreground mt-1">
      {tr("wizard.login.recovery.extraDescription")}
    </p>
  </div>

  <div class="grid gap-3 md:grid-cols-2">
    <div>
      <label
        for="recovery-passphrase"
        class="block text-sm text-muted-foreground mb-1"
        >{tr("wizard.login.recovery.passphrase")}</label
      >
      <input
        id="recovery-passphrase"
        type="password"
        bind:value={owner.recoveryPassphrase}
        aria-invalid={recoveryField.invalid ? "true" : undefined}
        aria-describedby={recoveryField.describedBy()}
        oninput={owner.resetRecoveryHash}
        autocomplete="new-password"
        class="w-full px-3 py-2 bg-input border border-border rounded-lg text-foreground focus:border-primary focus:ring-1 focus:ring-primary"
      />
      <WizardFieldError field={recoveryField} />
    </div>
    <div>
      <label
        for="recovery-passphrase-confirm"
        class="block text-sm text-muted-foreground mb-1"
        >{tr("wizard.login.recovery.confirm")}</label
      >
      <input
        id="recovery-passphrase-confirm"
        type="password"
        bind:value={owner.recoveryPassphraseConfirm}
        oninput={owner.resetRecoveryHash}
        onblur={owner.syncRecoveryHash}
        autocomplete="new-password"
        aria-invalid={mismatch || confirmField.invalid ? "true" : undefined}
        aria-describedby={confirmField.invalid
          ? confirmField.errorId
          : mismatch ? "recovery-mismatch" : undefined}
        class="w-full px-3 py-2 bg-input border border-border rounded-lg text-foreground focus:border-primary focus:ring-1 focus:ring-primary {owner.recoveryPassphraseConfirm &&
        !owner.recoveryPassphrasesMatch
          ? 'border-destructive'
          : ''}"
      />
      {#if confirmField.invalid}
        <WizardFieldError field={confirmField} />
      {:else if mismatch}
        <p id="recovery-mismatch" class="text-destructive text-xs">
          {tr("wizard.login.recovery.mismatch")}
        </p>
      {/if}
    </div>
  </div>

  <div class="space-y-2">
    <p class="text-xs text-muted-foreground" data-testid="recovery-strength">
      {tr("wizard.login.recovery.strength")}: {owner.recoveryStrength.score}/4
    </p>
    {#if owner.recoveryStrength.feedback.length > 0}
      <ul class="space-y-1 text-xs text-muted-foreground">
        {#each owner.recoveryStrength.feedback as item}
          <li>{item}</li>
        {/each}
      </ul>
    {/if}
    {#if owner.isHashingRecovery}
      <p class="text-xs text-muted-foreground" data-testid="recovery-status">
        {tr("wizard.login.recovery.hashing")}
      </p>
    {:else if owner.hasRecoveryHash}
      <p class="text-xs text-success" data-testid="recovery-status">
        {tr("wizard.login.recovery.ready")}
      </p>
    {/if}
  </div>
</div>
