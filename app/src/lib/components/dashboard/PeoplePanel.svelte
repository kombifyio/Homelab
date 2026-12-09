<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import SignInStatusNotice from "#lib/components/ui/SignInStatusNotice.svelte";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import { edgeLoadErrorMessage, loadDevices } from "#lib/dashboard/people.js";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import {
    DEFAULT_ENTITY_LABELS,
    EntityAvatar,
    EntityDetailSheet,
    type EntityFact,
    type EntityIcon,
    type EntityLabels,
    type EntityPresence,
  } from "@kombiverselabs/ui/entity";

  import {
    deviceGlyph,
    platformLabel,
    type Audience,
    type DeviceEntry,
    type PeopleEntry,
    type PersonEntry,
    type SectionState,
  } from "#lib/dashboard/people.js";
  import { formatRelative } from "#lib/dashboard/time.js";

  interface Props {
    people: SectionState<PersonEntry>;
    devices: SectionState<DeviceEntry>;
    /** Hide the heading when a surrounding tab already names the section. */
    showHeading?: boolean;
  }

  let { people, devices, showHeading = true }: Props = $props();

  // The device settings only open inside the detail sheet: their own chunk.
  const loadEdgeDeviceSettings = () => import("./EdgeDeviceSettings.svelte");

  type Filter = "all" | Audience;
  let filter = $state<Filter>("all");
  let selected = $state<PeopleEntry | null>(null);

  const readyPeople = $derived(people.state === "ready" ? people.items : []);
  const readyDevices = $derived(devices.state === "ready" ? devices.items : []);
  const everyone = $derived<PeopleEntry[]>([...readyPeople, ...readyDevices]);
  const count = (audience: Filter) =>
    audience === "all"
      ? everyone.length
      : everyone.filter((entry) => entry.audience === audience).length;
  const filterItems = $derived([
    { value: "all", label: `All · ${count("all")}` },
    { value: "owner", label: `Owner · ${count("owner")}` },
    { value: "household", label: `Household · ${count("household")}` },
  ]);
  // The audience filter only earns its line once there is a household to
  // tell apart; a chosen filter stays reachable until it is reset.
  const showFilter = $derived(count("household") > 0 || filter !== "all");
  const matches = (entry: PeopleEntry) =>
    filter === "all" || entry.audience === filter;
  const shownPeople = $derived(readyPeople.filter(matches));
  // Devices that answered recently come first, then the most recently seen.
  const seenAt = (entry: DeviceEntry) =>
    entry.lastSeen ? Date.parse(entry.lastSeen) || 0 : 0;
  const shownDevices = $derived(
    readyDevices
      .filter(matches)
      .sort(
        (left, right) =>
          Number(right.online === true) - Number(left.online === true) ||
          seenAt(right) - seenAt(left) ||
          left.name.localeCompare(right.name),
      ),
  );
  // Edge devices (kombify Box, kombify Watch) check in on their own and are
  // listed apart from the kombify apps on phones and computers.
  const shownClients = $derived(shownDevices.filter((entry) => !entry.edge));
  const shownEdges = $derived(shownDevices.filter((entry) => entry.edge));
  const onlineCount = (entries: DeviceEntry[]) =>
    entries.filter((entry) => entry.online === true).length;

  /** The quiet second line of a row: what the device is and runs. */
  function deviceSummary(entry: DeviceEntry): string {
    if (entry.edge) {
      const firmware = entry.edge.firmware_version;
      return [
        entry.edge.board,
        firmware && (/^v/i.test(firmware) ? firmware : `v${firmware}`),
      ]
        .filter(Boolean)
        .join(" · ");
    }
    return [platformLabel(entry.platform), entry.clients.join(", ")]
      .filter(Boolean)
      .join(" · ");
  }
  const deviceNotices = $derived(
    devices.state === "ready" ? (devices.notices ?? []) : [],
  );
  const clientNotices = $derived(
    deviceNotices.filter((notice) => notice !== edgeLoadErrorMessage()),
  );
  const edgeNotices = $derived(
    deviceNotices.filter((notice) => notice === edgeLoadErrorMessage()),
  );

  function presence(online: boolean | null): EntityPresence {
    if (online === null) return "unknown";
    return online ? "online" : "offline";
  }

  const audienceLabel = (entry: PeopleEntry) =>
    entry.audience === "owner"
      ? tr("ui.stacksCreatingCreationCompletion.owner")
      : tr("ui.peoplePanel.household");

  const D = DEFAULT_ENTITY_LABELS;
  const labels = $derived<Partial<EntityLabels>>({
    kind: {
      ...D.kind,
      person: tr("ui.peoplePanel.person"),
      device: tr("ui.peoplePanel.device"),
    },
    presence: {
      ...D.presence,
      online: tr("actors.presence.online"),
      offline: tr("actors.presence.offline"),
      unknown: tr("actors.presence.unknown"),
    },
    personRole: {
      ...D.personRole,
      owner: tr("actors.role.owner"),
      member: tr("actors.role.member"),
    },
    facts: {
      ...D.facts,
      lastSeen: tr("ui.stacksIdServersServerId.lastSeen"),
      clients: "kombify clients",
    },
    detail: { ...D.detail, facts: tr("actors.detail.facts") },
  });

  const facts = $derived.by<Array<{ k: string; v: string }>>(() => {
    const entry = selected;
    if (!entry) return [];
    if (entry.kind === "person") {
      return [
        {
          k: tr("ui.servicesApplicationId.role"),
          v:
            entry.audience === "owner"
              ? "Owner"
              : tr("ui.peoplePanel.householdMember"),
        },
        { k: tr("ui.settings.account"), v: entry.detail },
        { k: tr("ui.stacksId.status"), v: entry.status },
        {
          k: tr("ui.stacksCreatingCreationLease.access"),
          v:
            entry.audience === "owner"
              ? tr("ui.peoplePanel.canManageTheHomelab")
              : tr("ui.peoplePanel.usesTheHomelabSApps"),
        },
      ];
    }
    if (entry.edge)
      return [
        { k: tr("box.board"), v: entry.edge.board },
        { k: tr("box.firmware"), v: entry.edge.firmware_version },
        {
          k: tr("nodes.fact.address"),
          v: entry.edge.local_ip ?? tr("box.notReported"),
        },
        {
          k: tr("nodes.fact.lastSeen"),
          v: formatRelative(entry.edge.last_seen_at),
        },
      ];
    return [
      {
        k: tr("ui.peoplePanel.platform"),
        v: platformLabel(entry.platform) || "not reported",
      },
      { k: "kombify clients", v: entry.clients.join(" · ") || "none active" },
      {
        k: tr("ui.stacksIdServersServerId.lastSeen"),
        v: entry.lastSeen ? formatRelative(entry.lastSeen) : "not reported",
      },
      ...("installations" in entry.source
        ? entry.source.installations
        : []
      ).map((installation) => ({
        k: installation.display_name,
        v: [
          installation.status,
          installation.app_version && `v${installation.app_version}`,
          installation.environments.length > 0
            ? installation.environments.map((env) => env.label).join(", ")
            : "",
        ]
          .filter(Boolean)
          .join(" · "),
      })),
    ];
  });
</script>

{#snippet sectionNote(state: SectionState<unknown>, testId: string)}
  {#if state.state === "loading"}
    <p class="px-4 py-3 text-sm text-muted-foreground" aria-busy="true">
      {tr("common.loadingShort")}
    </p>
  {:else if state.state === "unavailable" || state.state === "error"}
    <p
      class="px-4 py-3 text-sm {state.state === 'error'
        ? 'text-warning'
        : 'text-muted-foreground'}"
      role="status"
      data-testid={testId}
      data-state={state.state}
    >
      {state.message}
    </p>
  {/if}
{/snippet}

{#snippet sectionHeading(
  label: string,
  total: number,
  online: number | null,
  testId: string | undefined,
)}
  <div
    class="flex items-center justify-between gap-2 px-3 pt-3 pb-1"
    data-testid={testId}
  >
    <h3 class="text-xs font-semibold text-muted-foreground">
      {label}
      <span class="ml-1 font-normal tabular-nums text-muted-foreground/70"
        >{total}</span
      >
    </h3>
    {#if online !== null && total > 0}
      <span
        class="inline-flex items-center gap-1.5 text-[11px] tabular-nums {online >
        0
          ? 'text-success'
          : 'text-muted-foreground/70'}"
        title={tr("actors.presence.online")}
      >
        <span
          class="h-1.5 w-1.5 rounded-full {online > 0
            ? 'bg-success'
            : 'bg-muted-foreground/40'}"
          aria-hidden="true"
        ></span>
        {online}/{total}
        <span class="sr-only">{tr("actors.presence.online")}</span>
      </span>
    {/if}
  </div>
{/snippet}

{#snippet row(entry: PeopleEntry)}
  {@const isSelected = selected?.id === entry.id}
  {@const secondary =
    entry.kind === "person" ? entry.status : deviceSummary(entry)}
  <li
    data-testid="people-row"
    data-audience={entry.audience}
    data-kind={entry.kind}
    data-online={entry.kind === "device" ? String(entry.online) : undefined}
  >
    <button
      type="button"
      class="group flex w-full min-w-0 items-center gap-3 rounded-lg px-2 py-1.5 text-left transition-colors hover:bg-muted/60 focus-visible:outline-2 focus-visible:outline-primary {isSelected
        ? 'bg-muted'
        : ''}"
      aria-pressed={isSelected}
      title={[entry.name, entry.detail].filter(Boolean).join(" · ")}
      onclick={() => (selected = entry)}
    >
      <span
        class="shrink-0 {entry.kind === 'device' && entry.online !== true
          ? 'opacity-70 grayscale-[35%]'
          : ''}"
      >
        {#if entry.kind === "person"}
          <EntityAvatar name={entry.name} shape="circle" size={32} />
        {:else}
          <EntityAvatar
            name={entry.name}
            shape="tile"
            size={32}
            icon={deviceGlyph(entry) as unknown as EntityIcon}
            presence={presence(entry.online)}
          />
        {/if}
      </span>
      <span class="flex min-w-0 flex-1 flex-col">
        <span class="truncate text-[13px] leading-5 font-semibold text-foreground"
          >{entry.name}</span
        >
        {#if secondary}
          <span
            class="truncate text-[11px] leading-4 text-muted-foreground {entry.kind ===
              'device' && entry.edge
              ? 'font-mono'
              : ''}">{secondary}</span
          >
        {/if}
      </span>
      <span class="flex shrink-0 flex-col items-end gap-0.5">
        {#if entry.kind === "person" || entry.audience === "household"}
          <span
            class="rounded-full border border-border px-2 py-px text-[10px] font-medium text-muted-foreground"
            >{entry.kind === "person" && entry.audience === "owner"
              ? tr("actors.role.owner")
              : audienceLabel(entry)}</span
          >
        {/if}
        {#if entry.kind === "device"}
          {#if entry.online === true}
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
        {/if}
      </span>
    </button>
  </li>
{/snippet}

<section
  class="flex min-h-0 min-w-0 w-full flex-col gap-2.5"
  aria-labelledby="dashboard-people-title"
  data-testid="dashboard-people"
>
  {#if showHeading}
    <div class="flex shrink-0 items-baseline justify-between gap-2">
      <h2
        id="dashboard-people-title"
        class="text-base font-semibold text-foreground"
      >
        {tr("ui.dashboard.devicesPeople")}
      </h2>
      <a
        href="/actors"
        class="text-sm font-medium text-muted-foreground hover:text-foreground"
        data-testid="dashboard-people-actors"
      >
        {tr("actors.seeAll")}
      </a>
    </div>
  {:else}
    <h2 id="dashboard-people-title" class="sr-only">
      {tr("ui.dashboard.devicesPeople")}
    </h2>
  {/if}
  {#if showFilter}
    <div class="shrink-0" data-testid="dashboard-people-filter">
      <SegmentedControl
        items={filterItems}
        value={filter}
        label={tr("ui.dashboard.filterDevicesPeople")}
        onchange={(value) => (filter = value as Filter)}
      />
    </div>
  {/if}

  <div
    data-kx="plate"
    class="min-h-0 pb-1.5 lg:flex-1 lg:overflow-y-auto"
    data-testid="dashboard-people-list"
  >
    {@render sectionHeading(tr("ui.dashboard.people"), shownPeople.length, null, undefined)}
    {@render sectionNote(people, "people-state")}
    {#if people.state === "ready"}
      <SignInStatusNotice notices={people.notices ?? []} tone={people.noticeTone} />
      {#if shownPeople.length > 0}
        <ul class="flex flex-col px-1.5">
          {#each shownPeople as entry (entry.id)}
            {@render row(entry)}
          {/each}
        </ul>
      {:else}
        <p class="px-3 py-2 text-sm text-muted-foreground">
          {filter === "household"
            ? tr("ui.peoplePanel.noHousehold")
            : tr("ui.peoplePanel.nobodyInThisFilter")}
        </p>
      {/if}
    {/if}

    <div class="mx-3 mt-1.5 border-t border-border/60"></div>
    {@render sectionHeading(
      tr("ui.peoplePanel.kombifyClients"),
      shownClients.length,
      onlineCount(shownClients),
      undefined,
    )}
    {@render sectionNote(devices, "devices-state")}
    {#if devices.state === "ready"}
      {#each clientNotices as notice (notice)}<p
          role="status"
          class="px-3 py-2 text-sm text-muted-foreground"
        >
          {notice}
        </p>{/each}
      {#if shownClients.length > 0}
        <ul class="flex flex-col px-1.5" data-testid="client-devices">
          {#each shownClients as entry (entry.id)}
            {@render row(entry)}
          {/each}
        </ul>
      {:else}
        <p class="px-3 py-2 text-sm text-muted-foreground">
          {filter === "household"
            ? tr("ui.peoplePanel.householdDevicesAreNotTracked")
            : tr("ui.peoplePanel.noClients")}
        </p>
      {/if}

      <div class="mx-3 mt-1.5 border-t border-border/60"></div>
      {@render sectionHeading(
        tr("box.edgeDevices"),
        shownEdges.length,
        onlineCount(shownEdges),
        "edge-devices-heading",
      )}
      {#each edgeNotices as notice (notice)}<p
          role="status"
          class="px-3 py-2 text-sm text-warning"
        >
          {notice}
        </p>{/each}
      {#if shownEdges.length > 0}
        <ul class="flex flex-col px-1.5" data-testid="edge-devices">
          {#each shownEdges as entry (entry.id)}
            {@render row(entry)}
          {/each}
        </ul>
      {:else if edgeNotices.length === 0}
        <p class="px-3 py-2 text-sm text-muted-foreground">
          {filter === "household"
            ? tr("ui.peoplePanel.householdDevicesAreNotTracked")
            : tr("ui.peoplePanel.noEdges")}
        </p>
      {/if}
    {/if}
  </div>
</section>

{#if selected}
  <EntityDetailSheet
    open
    onclose={() => (selected = null)}
    kind={selected.kind}
    name={selected.name}
    meta={selected.kind === "device"
      ? platformLabel(selected.platform) || undefined
      : selected.detail || undefined}
    icon={selected.kind === "device"
      ? (deviceGlyph(selected) as unknown as EntityIcon)
      : undefined}
    shape={selected.kind === "person" ? "circle" : undefined}
    presence={selected.kind === "device"
      ? presence(selected.online)
      : undefined}
    statusLabel={selected.kind === "person" ? selected.status : undefined}
    tags={[audienceLabel(selected)]}
    facts={facts.map<EntityFact>((fact) => ({ label: fact.k, value: fact.v }))}
    {labels}
  >
    {#if selected.kind === "device" && selected.edge}
      {#key selected.id}
        <LazyView
          load={loadEdgeDeviceSettings}
          props={{
            device: selected.edge,
            onremoved: () => {
              selected = null;
              void loadDevices().then((result) => (devices = result));
            },
          }}
        />
      {/key}
    {/if}
  </EntityDetailSheet>
{/if}
