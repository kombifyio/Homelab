<script lang="ts">
  import { onMount } from "svelte";
  import type { Component } from "svelte";
  import {
    AudioLines,
    Bell,
    ChevronDown,
    Languages,
    MessagesSquare,
    Mic,
    Monitor,
    RefreshCw,
    Repeat,
    Route,
    Timer,
    Volume2,
  } from "@lucide/svelte";
  import Switch from "#lib/components/ui/Switch.svelte";
  import { Button, SegmentedControl } from "@kombiverselabs/ui/primitives";
  import { formatDateTime, formatPercent, isMessageKey, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import { readsServerText } from "#lib/support/server-text.js";
  import {
    listEdgeDevices,
    readEdgeSettings,
    writeEdgeSettings,
    removeEdgeDevice,
    record,
    reportedOptions,
    supportsDesign,
    supportsListed,
    supportsSetting,
    firmwareVersionPattern,
    type BoxSettings,
    type EdgeDevice,
    type SettingsRead,
  } from "#lib/api/edgeDevices.js";

  let { device, onremoved }: { device: EdgeDevice; onremoved: () => void } =
    $props();
  // The parent keys the editor by device id, so each mount owns this snapshot.
  // svelte-ignore state_referenced_locally
  let live = $state<EdgeDevice>(device);
  let current = $state<SettingsRead | null>(null);
  let busy = $state(false);
  let message = $state<MessageKey | "">("");
  let pollError = $state(false);
  let pending = $state<{ section: string; key: string; value: unknown } | null>(
    null,
  );
  let confirming = $state(false);
  /** Slider position while it is dragged; saved only when it is let go. */
  let volumeDraft = $state<number | null>(null);
  let invalidPin = $state(false);
  let disposed = false;

  const desired = $derived(current?.document ?? live.settings);
  const rejected = $derived(live.sync?.rejected_revision === desired.revision);
  const waiting = $derived(
    (live.sync?.applied_revision ?? 0) < desired.revision,
  );
  const updatePending = $derived(
    (desired.firmware?.update_request ?? 0) >
      (live.firmware_update?.handled_request ?? 0),
  );
  const updating = $derived(
    ["checking", "installing", "rebooting"].includes(
      live.firmware_update?.state ?? "idle",
    ),
  );
  const locked = $derived(busy || !current || !!pending);
  const wakeOn = $derived(value("wake", "enabled") !== false);
  const cuesOn = $derived(value("assist", "sound_cues") !== false);
  const volume = $derived(
    volumeDraft ?? (Number(text("audio", "volume")) || 0),
  );
  const supports = (path: string) => supportsSetting(live, path);
  const listed = (path: string) => supportsListed(live, path);
  /** Request time limits offered, in seconds. */
  const TURN_LIMITS = [60, 120, 300, 600];
  const hasDesign = $derived(supportsDesign(live));
  const hasFirmware = $derived(
    [
      "firmware.channel",
      "firmware.target_version",
      "firmware.auto_update",
      "firmware.update_request",
    ].some(supports),
  );
  const options = $derived({
    phrase: reportedOptions(live, "wake", "phrases").filter((v) =>
      /^[a-z0-9_]{1,15}$/.test(v),
    ),
    voice: reportedOptions(live, "assist", "voices", [
      "auto",
      "female",
      "male",
    ]),
    style: reportedOptions(live, "assist", "sound_cue_styles", [
      "chime",
      "pop",
      "glass",
      "bell",
    ]),
    design: reportedOptions(live, "display", "designs", ["classic", "watch"]),
    locale: reportedOptions(live, "", "locales", [
      "en",
      "de",
      "es",
      "zh-Hans",
      "ar",
      "hi",
    ]),
  });

  /** Chips beside the label when they fit, under it when they would crowd it. */
  function layoutFor(items: { label: string }[]): "inline" | "stack" | "auto" {
    const length = items.reduce((sum, item) => sum + item.label.length, 0);
    return length > 20 ? "stack" : length > 12 ? "auto" : "inline";
  }
  function optionLabel(option: string, translated: boolean): string {
    if (!translated) return option;
    const key = `box.option.${option}`;
    return isMessageKey(key) ? tr(key) : option;
  }

  function value(section: string, key: string): unknown {
    if (pending?.section === section && pending.key === key)
      return pending.value;
    if (!section) return desired.locale ?? live.reported.locale;
    const part = record(desired[section as keyof BoxSettings]);
    // An explicit null pin follows the channel; it must not revive an old
    // device-reported target while the new revision is still pending.
    return part && Object.hasOwn(part, key)
      ? part[key]
      : record(live.reported[section])?.[key];
  }
  function text(section: string, key: string): string {
    const v = value(section, key);
    return typeof v === "string" || typeof v === "number" ? String(v) : "";
  }
  async function reload() {
    busy = true;
    try {
      const result = await readEdgeSettings(device.device_id);
      if (disposed) return;
      if (result.state === "ready") {
        current = result.value;
        message = "";
      } else {
        current = null;
        message = "box.loadError";
      }
    } finally {
      busy = false;
    }
  }
  async function save(section: string, key: string, next: unknown) {
    if (!current || busy) return;
    if (section === "firmware" && key === "target_version") {
      invalidPin =
        next !== null &&
        (typeof next !== "string" || !firmwareVersionPattern.test(next));
      if (invalidPin) return;
    }
    pending = { section, key, value: next };
    const document = section
      ? {
          ...current.document,
          [section]: {
            ...record(current.document[section as keyof BoxSettings]),
            [key]: next,
          },
        }
      : { ...current.document, [key]: next };
    busy = true;
    message = "";
    try {
      const result = await writeEdgeSettings(
        device.device_id,
        document,
        current.etag,
      );
      if (disposed) return;
      if (result.state === "ready") {
        current = result.value;
        pending = null;
        message = "box.saved";
      } else if (result.status === 400 || result.status === 404) {
        pending = null;
        await reload();
        message = result.status === 400 ? "box.invalidSave" : "box.deviceGone";
      } else if (result.state === "conflict") {
        const fresh = await readEdgeSettings(device.device_id);
        current = fresh.state === "ready" ? fresh.value : null;
        if (section === "firmware" && key === "update_request" && current) {
          pending = null;
          message = "box.updateConflict";
        } else message = "box.conflict";
      } else message = "box.saveError";
    } finally {
      busy = false;
    }
  }
  async function refresh() {
    if (busy) return;
    const result = await listEdgeDevices();
    if (disposed || busy) return;
    const found =
      result.state === "ready"
        ? result.value.find((d) => d.device_id === device.device_id)
        : undefined;
    pollError = !found;
    if (found) {
      live = found;
      if (
        !pending &&
        current &&
        current.document.revision !== found.settings.revision
      )
        await reload();
    }
  }
  async function retry() {
    if (!pending || !current) return;
    if (
      pending.section === "firmware" &&
      pending.key === "update_request" &&
      (current.document.firmware?.update_request ?? 0) >= Number(pending.value)
    ) {
      // A lost response may have committed the request already. Never lower
      // the counter or turn an uncertain response into a second OTA command.
      pending = null;
      message = "box.updateConflict";
      return;
    }
    await save(pending.section, pending.key, pending.value);
  }
  async function updateNow() {
    if (!current || busy || pending || updatePending || updating) return;
    await save(
      "firmware",
      "update_request",
      Math.max(
        desired.firmware?.update_request ?? 0,
        live.firmware_update?.handled_request ?? 0,
      ) + 1,
    );
  }
  async function remove() {
    busy = true;
    const result = await removeEdgeDevice(device.device_id);
    if (!disposed) {
      if (result.state === "ready") onremoved();
      else message = "box.removeError";
      busy = false;
    }
  }
  onMount(() => {
    void reload();
    // Poll only while this sheet is open. No background dashboard watch loop.
    let polling = false;
    const timer = setInterval(() => {
      if (!polling) {
        polling = true;
        void refresh().finally(() => (polling = false));
      }
    }, 15000);
    return () => {
      disposed = true;
      clearInterval(timer);
    };
  });
</script>

<!--
  Box settings (owner review 2026-12-07): the sheet widens for an edge device,
  every setting is one row with an icon, on/off is a switch, and a choice is a
  row of chips that changes with one tap (no dropdowns). Rows that only matter
  while their switch is on appear with it; firmware and removal fold away.
  No row may widen the sheet.
-->

{#snippet row(
  icon: Component,
  label: string,
  control: import("svelte").Snippet,
  layout: "inline" | "stack" | "auto" = "inline",
)}
  {@const Icon = icon}
  <div
    class="flex min-h-12 gap-x-3 gap-y-2 border-t border-border/50 py-2 first:border-t-0 {layout ===
    'stack'
      ? 'flex-col'
      : layout === 'auto'
        ? 'max-sm:flex-col sm:items-center sm:justify-between'
        : 'items-center justify-between'}"
  >
    <span class="flex min-w-0 items-center gap-2.5 text-sm font-medium">
      <span
        class="grid size-7 shrink-0 place-items-center rounded-md bg-primary/10 text-primary"
        aria-hidden="true"><Icon class="size-4" /></span
      >
      <span class="min-w-0">{label}</span>
    </span>
    <div
      class="flex min-w-0 items-center gap-2 {layout === 'stack'
        ? 'ps-[2.375rem]'
        : layout === 'auto'
          ? 'max-sm:ps-[2.375rem] sm:shrink-0 sm:justify-end'
          : 'shrink-0 justify-end'}"
    >
      {@render control()}
    </div>
  </div>
{/snippet}

{#snippet toggle(icon: Component, section: string, key: string, label: string)}
  {#if supports(`${section}.${key}`)}
    {#snippet control()}
      <Switch
        checked={value(section, key) === true}
        {label}
        disabled={locked}
        onText={tr("box.on")}
        offText={tr("box.off")}
        onchange={(next) => {
          if (!locked) void save(section, key, next);
        }}
      />
    {/snippet}
    {@render row(icon, label, control)}
  {/if}
{/snippet}

{#snippet chips(
  icon: Component,
  section: string,
  key: string,
  label: string,
  items: { value: string; label: string }[],
  numeric = false,
)}
  {#if supports(section ? `${section}.${key}` : key)}
    {#snippet control()}
      {#if items.length > 0}
        <SegmentedControl
          class="flex-wrap"
          {items}
          value={text(section, key)}
          {label}
          onchange={(next) => {
            if (!locked) void save(section, key, numeric ? Number(next) : next);
          }}
        />
      {:else}
        <span class="text-xs text-muted-foreground">{tr("box.noOptions")}</span>
      {/if}
    {/snippet}
    {@render row(icon, label, control, layoutFor(items))}
  {/if}
{/snippet}

{#snippet group(title: string, rows: import("svelte").Snippet)}
  <section class="min-w-0 space-y-1.5">
    <h3
      class="px-1 text-[11px] font-semibold tracking-wider text-muted-foreground uppercase"
    >
      {title}
    </h3>
    <div class="rounded-xl border border-border/60 bg-card px-3 shadow-xs">
      {@render rows()}
    </div>
  </section>
{/snippet}

<div data-testid="box-settings" class="box-settings min-w-0 space-y-5">
  <div role="status" aria-live="polite" class="space-y-2 text-sm">
    <div class="flex items-center justify-between gap-3">
      <p class="flex min-w-0 items-center gap-2">
        <span
          aria-hidden="true"
          class="size-2 shrink-0 rounded-full {rejected
            ? 'bg-destructive'
            : waiting
              ? 'bg-warning'
              : 'bg-success'}"
        ></span>
        <span class="truncate"
          >{tr(
            rejected ? "box.rejected" : waiting ? "box.pending" : "box.applied",
            { revision: desired.revision },
          )}</span
        >
      </p>
      {#if !pending}
        <Button
          variant="ghost"
          size="sm"
          disabled={busy}
          ariaLabel={tr("box.refresh")}
          onclick={() => {
            void reload();
            void refresh();
          }}><RefreshCw class="size-4 {busy ? 'animate-spin' : ''}" /></Button
        >
      {/if}
    </div>
    {#if rejected && live.sync?.reject_reason && readsServerText()}<p class="text-warning">
        {live.sync.reject_reason}
      </p>{/if}
    {#if live.sync?.local_pending}<p class="text-muted-foreground">
        {tr("box.localPending")}
      </p>{/if}
    {#if pollError}<p class="text-warning">{tr("box.loadError")}</p>{/if}
    {#if message}<p
        class={message === "box.saved"
          ? "text-muted-foreground"
          : "text-warning"}
      >
        {tr(message)}
      </p>{/if}
    {#if pending}
      <div class="flex flex-wrap gap-2">
        <Button
          size="sm"
          disabled={busy || !current}
          onclick={() => void retry()}>{tr("box.retry")}</Button
        >
        <Button
          size="sm"
          variant="ghost"
          disabled={busy}
          onclick={() => {
            pending = null;
            void reload();
          }}>{tr("box.discard")}</Button
        >
      </div>
    {/if}
  </div>

  <fieldset disabled={locked} class="min-w-0 space-y-5">
    {#snippet voiceRows()}
      {#if supports("audio.volume")}
        {#snippet slider()}
          <div class="flex w-36 max-w-full items-center gap-3 sm:w-48">
            <input
              type="range"
              min="0"
              max="100"
              step="5"
              aria-label={tr("box.volume")}
              class="min-w-0 flex-1 accent-primary"
              value={volume}
              disabled={locked}
              oninput={(event) =>
                (volumeDraft = event.currentTarget.valueAsNumber)}
              onchange={(event) => {
                const next = event.currentTarget.valueAsNumber;
                volumeDraft = null;
                void save("audio", "volume", next);
              }}
            />
            <span class="w-8 text-end text-sm tabular-nums">{volume}</span>
          </div>
        {/snippet}
        {@render row(Volume2, tr("box.volume"), slider)}
      {/if}
      {@render chips(
        Mic,
        "assist",
        "voice",
        tr("box.voice"),
        options.voice.map((o) => ({ value: o, label: optionLabel(o, true) })),
      )}
      {@render chips(
        Languages,
        "",
        "locale",
        tr("box.locale"),
        options.locale.map((o) => ({ value: o, label: optionLabel(o, true) })),
      )}
      {@render chips(
        Route,
        "assist",
        "route",
        tr("box.route"),
        ["fast", "agent"].map((o) => ({
          value: o,
          label: optionLabel(o, true),
        })),
      )}
      {@render toggle(Bell, "assist", "sound_cues", tr("box.cues"))}
      {#if cuesOn}
        {@render chips(
          Bell,
          "assist",
          "sound_cue_style",
          tr("box.style"),
          options.style.map((o) => ({ value: o, label: optionLabel(o, true) })),
        )}
      {/if}
    {/snippet}
    {@render group(tr("box.group.voice"), voiceRows)}

    {#snippet dialogRows()}
      {@render toggle(AudioLines, "wake", "enabled", tr("box.wake"))}
      {#if wakeOn}
        {@render chips(
          AudioLines,
          "wake",
          "phrase",
          tr("box.phrase"),
          options.phrase.map((o) => ({
            value: o,
            label: o.replaceAll("_", " "),
          })),
        )}
      {/if}
      {#if listed("assist.conversation")}
        {@render toggle(
          MessagesSquare,
          "assist",
          "conversation",
          tr("box.conversation"),
        )}
      {/if}
      {@render chips(
        Repeat,
        "assist",
        "max_followups",
        tr("box.followups"),
        [0, 1, 2, 3].map((n) => ({ value: String(n), label: String(n) })),
        true,
      )}
      {#if listed("assist.turn_max_s")}
        {@render chips(
          Timer,
          "assist",
          "turn_max_s",
          tr("box.turnMax"),
          TURN_LIMITS.map((seconds) => ({
            value: String(seconds),
            label: tr("box.minutes", { count: seconds / 60 }),
          })),
          true,
        )}
      {/if}
      {#if hasDesign}
        {@render chips(
          Monitor,
          "display",
          "design",
          tr("box.design"),
          options.design.map((o) => ({
            value: o,
            label: optionLabel(o, true),
          })),
        )}
      {/if}
    {/snippet}
    {@render group(tr("box.group.dialog"), dialogRows)}
  </fieldset>

  <p class="px-1 text-xs text-muted-foreground">{tr("box.pollHint")}</p>

  {#if hasFirmware}
    <details class="group rounded-xl border border-border/60 bg-card shadow-xs">
      <summary
        class="flex cursor-pointer list-none items-center justify-between gap-3 px-3 py-2.5 text-sm"
      >
        <span class="font-medium">{tr("box.firmware")}</span>
        <span class="flex min-w-0 items-center gap-2 text-muted-foreground">
          <span class="truncate"
            >{live.firmware_version} · {tr(
              `box.state.${live.firmware_update?.state ?? "idle"}`,
            )}</span
          >
          <ChevronDown
            class="size-4 shrink-0 transition-transform group-open:rotate-180"
          />
        </span>
      </summary>
      <fieldset
        disabled={locked}
        class="min-w-0 space-y-3 border-t border-border/50 px-3 py-3 text-sm"
      >
        {#if supports("firmware.update_request")}
          <div class="flex items-center justify-between gap-3">
            <span
              >{tr("box.installed", { version: live.firmware_version })}</span
            >
            <Button
              size="sm"
              disabled={locked || updatePending || updating}
              onclick={() => void updateNow()}>{tr("box.update")}</Button
            >
          </div>
          {#if updatePending}<p role="status">
              {tr("box.updateQueued")}
              {tr("box.lastCheckIn", {
                time: formatDateTime(live.last_seen_at),
              })}
            </p>{/if}
          {#if live.firmware_update?.progress_percent !== undefined && updating}
            <div class="flex items-center gap-2">
              <progress
                class="w-full"
                aria-label={tr("box.progress")}
                max="100"
                value={live.firmware_update.progress_percent}
              ></progress>
              <span class="tabular-nums"
                >{formatPercent(live.firmware_update.progress_percent)}</span
              >
            </div>
          {/if}
          {#if live.firmware_update?.detail}<p class="text-muted-foreground">
              {live.firmware_update.detail}
            </p>{/if}
        {/if}
        {#if supports("firmware.auto_update")}
          <div class="flex items-center justify-between gap-3">
            <span>{tr("box.autoUpdate")}</span>
            <Switch
              checked={value("firmware", "auto_update") === true}
              label={tr("box.autoUpdate")}
              disabled={locked}
              onText={tr("box.on")}
              offText={tr("box.off")}
              onchange={(next) => void save("firmware", "auto_update", next)}
            />
          </div>
        {/if}
        {#if supports("firmware.target_version")}
          <div class="flex items-center justify-between gap-3">
            <span>{tr("box.target")}</span>
            <input
              type="text"
              maxlength="37"
              placeholder="1.2.3"
              aria-invalid={invalidPin}
              aria-describedby={invalidPin ? "box-pin-error" : "box-pin-hint"}
              aria-label={tr("box.target")}
              class="h-9 w-36 min-w-0 rounded-md border border-input bg-background px-2 text-sm"
              value={text("firmware", "target_version")}
              disabled={locked}
              onchange={(event) =>
                void save(
                  "firmware",
                  "target_version",
                  event.currentTarget.value.trim() || null,
                )}
            />
          </div>
          <p id="box-pin-hint" class="text-xs text-muted-foreground">
            {tr("box.targetHint")}
          </p>
          {#if invalidPin}<p
              id="box-pin-error"
              role="alert"
              class="text-sm text-warning"
            >
              {tr("box.invalidPin")}
            </p>{/if}
        {/if}
      </fieldset>
    </details>
  {/if}

  <div
    class="flex flex-wrap items-center justify-between gap-2 border-t border-border/50 pt-3"
  >
    <p class="min-w-0 text-xs text-muted-foreground">
      {confirming ? tr("box.confirmRemove") : tr("box.removeHint")}
    </p>
    <div class="flex gap-2">
      {#if confirming}
        <Button
          size="sm"
          variant="ghost"
          disabled={busy}
          onclick={() => (confirming = false)}>{tr("box.cancel")}</Button
        >
        <Button
          size="sm"
          variant="destructive"
          disabled={busy}
          onclick={() => void remove()}>{tr("box.remove")}</Button
        >
      {:else}
        <Button
          size="sm"
          variant="ghost"
          class="text-destructive"
          disabled={busy}
          onclick={() => (confirming = true)}>{tr("box.remove")}</Button
        >
      {/if}
    </div>
  </div>
</div>

<style>
  /* An edge device sheet holds real controls, so it is wider than the
     default 28rem detail sheet (element + three classes beats the Sheet's
     own 0,2,1 placement rule). On a phone it still fills the screen. */
  :global(dialog.kx-dialog.kx-sheet:has(.box-settings)) {
    width: min(42rem, calc(100vw - 1rem));
  }
</style>
