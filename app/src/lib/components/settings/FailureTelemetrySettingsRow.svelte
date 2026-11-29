<script lang="ts">
  import { onMount } from "svelte";
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import { get, put } from "#lib/api/client.js";
  import Button from "#lib/components/ui/Button.svelte";
  import Switch from "#lib/components/ui/Switch.svelte";
  import { tr } from "#lib/i18n.svelte.js";

  type Preference =
    | { kind: "loading" }
    | { kind: "unconfirmed" }
    | { kind: "ready"; enabled: boolean }
    | { kind: "saving"; enabled: boolean };

  const endpoint = "/api/v1/failures/telemetry-preference";
  const switchId = "settings-failure-telemetry-switch";
  let preference = $state<Preference>({ kind: "loading" });

  function confirmedState(response: unknown): Preference {
    if (
      response &&
      typeof response === "object" &&
      "enabled" in response &&
      typeof response.enabled === "boolean"
    ) {
      return { kind: "ready", enabled: response.enabled };
    }
    return { kind: "unconfirmed" };
  }

  async function loadPreference() {
    preference = { kind: "loading" };
    try {
      preference = confirmedState(await get<unknown>(endpoint));
    } catch {
      preference = { kind: "unconfirmed" };
    }
  }

  async function savePreference(enabled: boolean) {
    if (preference.kind !== "ready") return;
    preference = { kind: "saving", enabled: preference.enabled };
    try {
      preference = confirmedState(await put<unknown>(endpoint, { enabled }));
    } catch {
      preference = { kind: "unconfirmed" };
    }
  }

  onMount(() => void loadPreference());
</script>

<SettingsRow
  label={tr("settings.failureTelemetry.label")}
  description={tr("settings.failureTelemetry.description")}
  for={preference.kind === "ready" || preference.kind === "saving" ? switchId : undefined}
>
  {#if preference.kind === "ready" || preference.kind === "saving"}
    <Switch
      id={switchId}
      testId={switchId}
      checked={preference.enabled}
      disabled={preference.kind === "saving"}
      onchange={(enabled) => void savePreference(enabled)}
      onText={tr("switch.on")}
      offText={tr("switch.off")}
    />
  {:else if preference.kind === "loading"}
    <span class="text-sm text-muted-foreground" role="status">
      {tr("common.loading")}
    </span>
  {:else}
    <div class="flex flex-wrap items-center gap-2">
      <span class="text-sm text-muted-foreground" role="status">
        {tr("settings.failureTelemetry.unconfirmed")}
      </span>
      <Button variant="secondary" onclick={() => void loadPreference()}>
        {tr("common.retry")}
      </Button>
    </div>
  {/if}
</SettingsRow>
