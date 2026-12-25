<!--
  One person or device as a list row: avatar or device glyph, name, a quiet
  second line, the role chip and the state. The Dashboard's people panel and
  the People & devices page draw the same row; the host renders it inside a
  `<ul>` and decides the separators.
  - person: second line = what they can access (falls back to the account);
    state = their sign-in status.
  - device: second line = what it is and runs, plus its owner where known;
    state = online, last seen, or explicitly unknown.
-->
<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import {
    EntityAvatar,
    type EntityIcon,
    type EntityPresence,
  } from "@kombiverselabs/ui/entity";
  import {
    deviceGlyph,
    deviceSummary,
    type PeopleEntry,
  } from "#lib/dashboard/people.js";
  import { formatRelative } from "#lib/dashboard/time.js";

  interface Props {
    entry: PeopleEntry;
    selected?: boolean;
    onselect: () => void;
    /** `comfortable` for a page list, `compact` for a dashboard panel. */
    density?: "compact" | "comfortable";
  }

  let { entry, selected = false, onselect, density = "compact" }: Props =
    $props();

  const comfortable = $derived(density === "comfortable");
  const avatarSize = $derived(comfortable ? 40 : 32);

  function presence(online: boolean | null): EntityPresence {
    if (online === null) return "unknown";
    return online ? "online" : "offline";
  }

  const secondary = $derived(
    entry.kind === "person"
      ? entry.access || entry.detail
      : [deviceSummary(entry), entry.owner].filter(Boolean).join(" · "),
  );
  const chip = $derived(
    entry.kind === "person"
      ? tr(entry.audience === "owner" ? "actors.role.owner" : "actors.role.member")
      : entry.audience === "household"
        ? tr("ui.peoplePanel.household")
        : "",
  );
</script>

<li
  data-testid="people-row"
  data-audience={entry.audience}
  data-kind={entry.kind}
  data-online={entry.kind === "device" ? String(entry.online) : undefined}
>
  <button
    type="button"
    class="group flex w-full min-w-0 items-center gap-3 rounded-lg text-start transition-colors hover:bg-muted/60 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary {comfortable
      ? 'min-h-14 px-2 py-2'
      : 'min-h-11 px-2 py-1.5'} {selected ? 'bg-muted' : ''}"
    aria-pressed={selected}
    title={[entry.name, entry.detail].filter(Boolean).join(" · ")}
    onclick={onselect}
  >
    <span
      class="shrink-0 {entry.kind === 'device' && entry.online !== true
        ? 'opacity-70 grayscale-[35%]'
        : ''}"
    >
      {#if entry.kind === "person"}
        <EntityAvatar name={entry.name} shape="circle" size={avatarSize} />
      {:else}
        <EntityAvatar
          name={entry.name}
          shape="tile"
          size={avatarSize}
          icon={deviceGlyph(entry) as unknown as EntityIcon}
          presence={presence(entry.online)}
        />
      {/if}
    </span>
    <span class="flex min-w-0 flex-1 flex-col">
      <span
        class="truncate font-semibold text-foreground {comfortable
          ? 'text-sm leading-5'
          : 'text-[13px] leading-5'}">{entry.name}</span
      >
      {#if secondary}
        <span
          class="truncate text-muted-foreground {comfortable
            ? 'text-xs leading-5'
            : 'text-[11px] leading-4'} {entry.kind === 'device' && entry.edge
            ? 'font-mono'
            : ''}">{secondary}</span
        >
      {/if}
    </span>
    <span class="flex max-w-[45%] shrink-0 flex-col items-end gap-0.5">
      {#if chip}
        <span
          class="rounded-full border border-border px-2 py-px text-[10px] font-medium text-muted-foreground"
          >{chip}</span
        >
      {/if}
      {#if entry.kind === "person"}
        <span
          class="max-w-full truncate text-[11px] text-muted-foreground"
          title={entry.status}>{entry.status}</span
        >
      {:else if entry.online === true}
        <span class="text-[11px] font-medium text-success"
          >{tr("actors.presence.online")}</span
        >
      {:else if entry.lastSeen}
        <span
          class="text-[11px] tabular-nums text-muted-foreground"
          title={tr("ui.stacksIdServersServerId.lastSeen")}
          >{formatRelative(entry.lastSeen)}</span
        >
      {:else}
        <span class="text-[11px] text-muted-foreground"
          >{tr(
            entry.online === false
              ? "actors.presence.offline"
              : "actors.presence.unknown",
          )}</span
        >
      {/if}
    </span>
  </button>
</li>
