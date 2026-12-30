<script lang="ts">
  import { cloudHref } from "#lib/cloud-links.js";
  import FailureTelemetrySettingsRow from "#lib/components/settings/FailureTelemetrySettingsRow.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import {
    dataProfileLabelKeys,
    dataProfileState,
  } from "#lib/data-profile/data-profile.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { requestIntroductionStart } from "#lib/onboarding/introduction.js";
  import { personName } from "#lib/person-name.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { SettingsRow, SettingsSection } from "@kombiverselabs/ui/settings";
  import SettingsDestinationRow from "./SettingsDestinationRow.svelte";

  const HELP_HREF = "https://docs.kombify.io/homelab";

  let { onReplaySetup }: { onReplaySetup: () => void } = $props();
</script>

<SettingsSection id="account-profile" title={tr("ui.settings.profile")}>
  {#if personName()}
    <SettingsRow label={tr("ui.settings.name")}>
      <span class="text-sm" data-testid="settings-profile-name"
        >{personName()}</span
      >
    </SettingsRow>
  {/if}
  <SettingsRow label={tr("ui.settings.email")}>
    <span class="text-sm" data-testid="settings-profile-email"
      >{authStore.userEmail || tr("ui.settings.signedIn")}</span
    >
  </SettingsRow>
  {#if $dataProfileState.status === "resolved" && authStore.deploymentMode !== "saas"}
    <SettingsRow label={tr("dataProfile.label")}>
      <span
        class="text-sm"
        data-testid="data-profile-status"
        data-profile-res={$dataProfileState.profile.res}
        data-profile-ret={$dataProfileState.profile.ret}
        data-profile-loc={$dataProfileState.profile.loc}
        >{dataProfileLabelKeys($dataProfileState.profile)
          .map((key) => tr(key))
          .join(" · ")}</span
      >
    </SettingsRow>
  {:else if $dataProfileState.status === "resolved"}
    <!-- The profile is the account's: Cloud's Data & retention edits it. -->
    <SettingsDestinationRow
      label={tr("dataProfile.label")}
      href={cloudHref("/dashboard/settings?tab=data")}
      readout={dataProfileLabelKeys($dataProfileState.profile)
        .map((key) => tr(key))
        .join(" · ")}
      external={true}
      profile={{
        testId: "data-profile-status",
        res: $dataProfileState.profile.res,
        ret: $dataProfileState.profile.ret,
        loc: $dataProfileState.profile.loc,
      }}
    />
  {:else if $dataProfileState.status === "unresolved"}
    <SettingsRow label={tr("dataProfile.label")}>
      <span
        class="text-sm text-warning"
        role="status"
        data-testid="data-profile-status"
        data-profile-unresolved="true">{tr("dataProfile.unresolved")}</span
      >
    </SettingsRow>
  {/if}
  {#if authStore.deploymentMode === "saas" && authStore.isAuthenticated && authStore.currentUser?.sub.startsWith("auth0|")}
    {#key JSON.stringify([authStore.currentUser.sub, authStore.currentUser.tenantId, authStore.currentUser.orgId])}
      <FailureTelemetrySettingsRow />
    {/key}
  {/if}
</SettingsSection>

<SettingsSection id="account-setup" title={tr("ui.settings.setupAndHelp")}>
  <SettingsRow label={tr("setupReplay.restart")}>
    <Button
      variant="secondary"
      size="sm"
      testId="settings-repeat-setup"
      onclick={onReplaySetup}
    >
      {tr("ui.clientOnboarding.start")}
    </Button>
  </SettingsRow>
  <SettingsRow label={tr("introduction.restart")}>
    <Button
      variant="secondary"
      size="sm"
      testId="settings-replay-introduction"
      onclick={() => requestIntroductionStart({ tourOnly: true })}
    >
      {tr("ui.clientOnboarding.start")}
    </Button>
  </SettingsRow>
  <SettingsDestinationRow
    label={tr("ui.settings.documentation")}
    href={HELP_HREF}
    readout=""
    external={true}
  />
  <SettingsDestinationRow
    label={tr("ui.settings.creditsTrademarks")}
    href="/credits"
  />
</SettingsSection>
