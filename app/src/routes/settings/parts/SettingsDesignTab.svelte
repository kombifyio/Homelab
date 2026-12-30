<script lang="ts">
  import Button from "#lib/components/ui/Button.svelte";
  import Switch from "#lib/components/ui/Switch.svelte";
  import {
    DASHBOARD_PRESETS,
    isPresetAvailable,
    type DashboardPresetId,
  } from "#lib/dashboard/presets.js";
  import {
    getAvailableLocales,
    getLocale,
    isLocale,
    setLocale,
    tr,
  } from "#lib/i18n.svelte.js";
  import {
    dashboardOwnerKey,
    dashboardPreset,
  } from "#lib/stores/dashboardPreset.svelte.js";
  import { shortcutsEnabled, shortcutsStore } from "#lib/stores/shortcuts.js";
  import { theme, type Theme } from "#lib/stores/theme.js";
  import {
    FINISHES,
    NAV_FLYOUT_PREFERENCES,
    type Finish,
  } from "@kombiverselabs/design/contract";
  import { SegmentedControl, Select } from "@kombiverselabs/ui/primitives";
  import {
    OptionTiles,
    RecipeSwatch,
    SettingsRow,
    SettingsSection,
  } from "@kombiverselabs/ui/settings";
  import { ChevronDown } from "@lucide/svelte";

  let {
    designMore,
    deviceFinishChosen,
    onShowMore,
    onDeviceFinishChosenChange,
  }: {
    designMore: boolean;
    deviceFinishChosen: boolean;
    onShowMore: () => void;
    onDeviceFinishChosenChange: (chosen: boolean) => void;
  } = $props();

  const APPEARANCE_MODES: readonly Theme[] = ["dark", "light", "system"];
  const themePreference = theme.preference;
  const resolvedAppearance = theme.resolved;
  // The finish swatches render the real package recipes in miniature, so
  // they need the RESOLVED appearance the page is showing, not the `system`
  // preference — the same resolution the theme store applies to the root.
  const swatchAppearance = $derived($resolvedAppearance);

  function pickFinish(finish: Finish) {
    theme.setFinish(finish);
    onDeviceFinishChosenChange(true);
  }

  function followAccount() {
    theme.followAccountFinish();
    onDeviceFinishChosenChange(false);
  }

  const finishValue = theme.finish;
  const navFlyoutValue = theme.navFlyout;
  // "Follow account" is the first finish tile: chosen while this device holds no finish of its own.
  const FOLLOW_ACCOUNT = "account";
  const finishOptions = $derived([
    { value: FOLLOW_ACCOUNT, label: tr("ui.settings.followAccount") },
    ...FINISHES.map((finish) => ({ value: finish, label: finish })),
  ]);
  const modeItems = $derived([
    { value: "inherit", label: tr("appearance.inherit") },
    ...APPEARANCE_MODES.map((mode) => ({
      value: mode,
      label: tr(`appearance.${mode}`),
    })),
  ]);
  const dashboardOptions = $derived(
    DASHBOARD_PRESETS.filter((preset) =>
      isPresetAvailable(preset.id, { ownerKey: dashboardOwnerKey() }),
    ).map((preset) => ({ value: preset.id, label: preset.label })),
  );
  const languageOptions = $derived(
    getAvailableLocales().map((locale) => ({
      value: locale.code,
      label: locale.name,
    })),
  );
  function pickMode(value: string) {
    if (value === "inherit") theme.followDefaultTheme();
    else theme.set(value as Theme);
  }
  function pickFinishTile(value: string) {
    if (value === FOLLOW_ACCOUNT) followAccount();
    else pickFinish(value as Finish);
  }
  const navFlyoutLabels: Record<
    (typeof NAV_FLYOUT_PREFERENCES)[number],
    string
  > = $derived({
    auto: tr("ui.settings.followFinish"),
    flag: tr("ui.settings.flag"),
    overlap: tr("ui.settings.overlap"),
    tether: tr("ui.settings.tether"),
    float: tr("ui.settings.float"),
  });
</script>

<SettingsSection
  id="appearance"
  class="scroll-mt-6"
  title={tr("ui.settings.lookAndLanguage")}
>
  <SettingsRow label={tr("ui.settings.mode")}>
    <SegmentedControl
      label={tr("ui.settings.appearanceMode")}
      items={modeItems}
      value={$themePreference ?? "inherit"}
      onchange={pickMode}
    />
  </SettingsRow>
  <SettingsRow label={tr("ui.settings.surface")} layout="stack">
    <OptionTiles
      label={tr("ui.settings.surfaceFinish")}
      name="settings-finish"
      columns={4}
      value={deviceFinishChosen ? $finishValue : FOLLOW_ACCOUNT}
      options={finishOptions}
      onchange={pickFinishTile}
    >
      {#snippet tile(option)}
        <!-- A miniature of the finish itself: the package's real plate and
             selection recipes at a quarter scale (KOMBIFY-DESIGN-SYSTEM-STANDARD §6). -->
        <RecipeSwatch
          finish={option.value === FOLLOW_ACCOUNT
            ? $finishValue
            : (option.value as Finish)}
          appearance={swatchAppearance}
          size="sm"
        />
      {/snippet}
    </OptionTiles>
  </SettingsRow>
  <SettingsRow label={tr("settings.language")}>
    <Select
      label={tr("settings.language")}
      options={languageOptions}
      value={getLocale()}
      onchange={(code) => {
        if (isLocale(code)) setLocale(code);
      }}
    />
  </SettingsRow>
  {#if designMore}
    <SettingsRow label={tr("ui.settings.navigationPreview")}>
      <Select
        label={tr("ui.settings.navigationPreviewShape")}
        options={NAV_FLYOUT_PREFERENCES.map((shape) => ({
          value: shape,
          label: navFlyoutLabels[shape],
        }))}
        value={$navFlyoutValue}
        onchange={(shape) =>
          theme.setNavFlyout(shape as (typeof NAV_FLYOUT_PREFERENCES)[number])}
      />
    </SettingsRow>
    <SettingsRow label={tr("ui.settings.dashboard")}>
      <Select
        label={tr("ui.settings.dashboardLayout")}
        options={dashboardOptions}
        value={dashboardPreset.current}
        onchange={(preset) => dashboardPreset.set(preset as DashboardPresetId)}
      />
    </SettingsRow>
    <SettingsRow
      label={tr("shortcuts.switchLabel")}
      for="settings-shortcuts-switch"
    >
      <Switch
        id="settings-shortcuts-switch"
        testId="settings-shortcuts-switch"
        checked={$shortcutsEnabled}
        onchange={(next) => shortcutsStore.setEnabled(next)}
        onText={tr("switch.on")}
        offText={tr("switch.off")}
      />
    </SettingsRow>
  {:else}
    <div>
      <Button
        variant="ghost"
        size="sm"
        testId="settings-design-more"
        onclick={onShowMore}
      >
        {tr("ui.settings.more")}
        <ChevronDown class="size-4" aria-hidden="true" />
      </Button>
    </div>
  {/if}
</SettingsSection>
