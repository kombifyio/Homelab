<script lang="ts">
  /**
   * Who owns the new deployment, when the wizard asked nothing about it: the
   * signed-in, verified kombify profile was bootstrapped as the owner, so the
   * Login step was left out of the founding run. Once the deployment is ready
   * the result shows that owner (the Login step's owner preview) and the
   * Pocket ID passkey with its "Make it yours" details, the same components
   * the Login step shows.
   */
  import { tr } from "#lib/i18n.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { createDefaultConfig } from "#lib/wizard/index.js";
  import { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
  import OwnerProfileSummary from "#lib/components/wizard/owner/OwnerProfileSummary.svelte";
  import PasskeySetupSection from "#lib/components/wizard/owner/PasskeySetupSection.svelte";

  // The hosted lane's owner answers: bootstrapped from the profile, with the
  // recovery that comes with it. Only read by the shared components.
  const config = $state(createDefaultConfig("saas"));
  const owner = new OwnerStepState(() => config);

  const account = $derived({
    email: authStore.userEmail ?? "",
    displayName: authStore.userName ?? "",
    emailVerified: authStore.currentUser?.email_verified === true,
  });
</script>

<section class="mb-6 grid gap-7" data-testid="creation-profile-owner">
  <div>
    <p class="text-xs font-semibold uppercase tracking-wide text-primary">
      {tr("wizard.login.owner.preview")}
    </p>
    <div class="mt-3">
      <OwnerProfileSummary
        name={account.displayName}
        email={account.email}
        verified={account.emailVerified}
      />
    </div>
  </div>
  <PasskeySetupSection {config} {owner} />
</section>
