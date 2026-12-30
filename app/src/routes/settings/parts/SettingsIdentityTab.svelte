<script lang="ts">
  import { cloudHref } from "#lib/cloud-links.js";
  import {
    defaultIdentity,
    StackIdentityDisplay,
    StackIdentityEditor,
    stackIdentityEditorLabels,
    stackIdentityLabelFor,
  } from "#lib/components/open-core/index.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import type { StackIdentity } from "#lib/stores/stackIdentity.js";
  import { SettingsSection } from "@kombiverselabs/ui/settings";
  import SettingsDestinationRow from "./SettingsDestinationRow.svelte";

  let {
    loading,
    loaded,
    editable,
    error,
    value,
    onSave,
  }: {
    loading: boolean;
    loaded: boolean;
    editable: boolean;
    error: string;
    value: StackIdentity | null;
    onSave: (updated: StackIdentity) => Promise<void>;
  } = $props();

  const fallbackIdentity = $derived({
    name: "",
    characterId: defaultIdentity.characterId,
    animationStyle: defaultIdentity.animationStyle,
    savedAt: null,
    animationEnabled: defaultIdentity.animationEnabled,
    iconStyle: defaultIdentity.iconStyle,
    glowColorOverride: defaultIdentity.glowColorOverride,
  });
</script>

<SettingsSection id="identity" title={tr("ui.settings.nameAndLogo")}>
  <div>
    {#if loading}
      <p class="text-sm text-muted-foreground">{tr("ui.login.loading")}</p>
    {:else if editable && loaded}
      <StackIdentityEditor
        identity={value ?? fallbackIdentity}
        labels={stackIdentityEditorLabels()}
        labelFor={stackIdentityLabelFor}
        locale={getLocale()}
        onSave={onSave}
      />
    {:else if loaded && value}
      <StackIdentityDisplay
        identity={value}
        labelFor={stackIdentityLabelFor}
      />
    {:else if loaded}
      <p class="text-sm text-muted-foreground">
        {tr("ui.settings.noHomelabIdentityConfigured")}
      </p>
    {/if}

    {#if error}
      <ErrorCallout class="mt-3" message={error} />
    {/if}
  </div>
  {#if loaded && !editable}
    <!-- The identity is the account's: Cloud edits it. -->
    <SettingsDestinationRow
      label={tr("ui.settings.editInCloud")}
      href={cloudHref("/dashboard/settings?tab=identity")}
      readout=""
      external={true}
    />
  {/if}
</SettingsSection>
