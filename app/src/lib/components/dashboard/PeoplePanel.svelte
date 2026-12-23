<!--
  The Dashboard's people and devices section: people, kombify clients and edge
  devices as plain rows on the surface, filtered by audience once a household exists.
  Rows and the detail sheet are the shared ones of the People & devices page
  (`#lib/components/people`), which "See all" opens.
-->
<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import SignInStatusNotice from "#lib/components/ui/SignInStatusNotice.svelte";
  import PeopleRow from "#lib/components/people/PeopleRow.svelte";
  import PeopleDetailSheet from "#lib/components/people/PeopleDetailSheet.svelte";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import {
    edgeLoadErrorMessage,
    loadDevices,
    sortDevices,
    type Audience,
    type DeviceEntry,
    type PeopleEntry,
    type PersonEntry,
    type SectionState,
  } from "#lib/dashboard/people.js";

  interface Props {
    people: SectionState<PersonEntry>;
    devices: SectionState<DeviceEntry>;
    /** Hide the heading when a surrounding tab already names the section. */
    showHeading?: boolean;
  }

  let { people, devices, showHeading = true }: Props = $props();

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
    { value: "all", label: `${tr("actors.filter.all")} · ${count("all")}` },
    { value: "owner", label: `${tr("actors.role.owner")} · ${count("owner")}` },
    {
      value: "household",
      label: `${tr("ui.peoplePanel.household")} · ${count("household")}`,
    },
  ]);
  // The audience filter only earns its line once there is a household to
  // tell apart; a chosen filter stays reachable until it is reset.
  const showFilter = $derived(count("household") > 0 || filter !== "all");
  const matches = (entry: PeopleEntry) =>
    filter === "all" || entry.audience === filter;
  const shownPeople = $derived(readyPeople.filter(matches));
  const shownDevices = $derived(sortDevices(readyDevices.filter(matches)));
  // Edge devices (kombify Box, kombify Watch) check in on their own and are
  // listed apart from the kombify apps on phones and computers.
  const shownClients = $derived(shownDevices.filter((entry) => !entry.edge));
  const shownEdges = $derived(shownDevices.filter((entry) => entry.edge));
  const onlineCount = (entries: DeviceEntry[]) =>
    entries.filter((entry) => entry.online === true).length;

  const deviceNotices = $derived(
    devices.state === "ready" ? (devices.notices ?? []) : [],
  );
  const clientNotices = $derived(
    deviceNotices.filter((notice) => notice !== edgeLoadErrorMessage()),
  );
  const edgeNotices = $derived(
    deviceNotices.filter((notice) => notice === edgeLoadErrorMessage()),
  );
</script>

{#snippet sectionNote(state: SectionState<unknown>, testId: string)}
  {#if state.state === "loading"}
    <p class="py-3 text-sm text-muted-foreground" aria-busy="true">
      {tr("common.loadingShort")}
    </p>
  {:else if state.state === "unavailable" || state.state === "error"}
    <p
      class="py-3 text-sm {state.state === 'error'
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
    class="flex items-baseline justify-between gap-2 border-b border-border/60 pb-2"
    data-testid={testId}
  >
    <h3 class="flex items-baseline gap-2 text-sm font-semibold text-foreground">
      {label}
      <span class="text-sm font-normal tabular-nums text-muted-foreground"
        >{total}</span
      >
    </h3>
    {#if online !== null && total > 0}
      <span
        class="inline-flex items-center gap-1.5 text-xs tabular-nums {online > 0
          ? 'text-success'
          : 'text-muted-foreground'}"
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

{#snippet rows(entries: PeopleEntry[], testId: string | undefined)}
  <ul class="flex flex-col divide-y divide-border/60" data-testid={testId}>
    {#each entries as entry (entry.id)}
      <PeopleRow
        {entry}
        density="comfortable"
        selected={selected?.id === entry.id}
        onselect={() => (selected = entry)}
      />
    {/each}
  </ul>
{/snippet}

<section
  class="flex min-w-0 w-full flex-col gap-6"
  aria-labelledby="dashboard-people-title"
  data-testid="dashboard-people"
>
  <div class="flex flex-col gap-3">
    {#if showHeading}
      <div class="flex items-baseline justify-between gap-2">
        <h2
          id="dashboard-people-title"
          class="text-base font-semibold text-foreground"
        >
          {tr("ui.dashboard.devicesPeople")}
        </h2>
        <a
          href="/actors"
          class="inline-flex min-h-11 items-center text-sm font-medium text-primary hover:underline md:min-h-0"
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
      <div data-testid="dashboard-people-filter">
        <SegmentedControl
          items={filterItems}
          value={filter}
          label={tr("ui.dashboard.filterDevicesPeople")}
          onchange={(value) => (filter = value as Filter)}
        />
      </div>
    {/if}
  </div>

  <div data-testid="dashboard-people-list" class="flex flex-col gap-6">
    <div>
      {@render sectionHeading(
        tr("ui.dashboard.people"),
        shownPeople.length,
        null,
        undefined,
      )}
      {@render sectionNote(people, "people-state")}
      {#if people.state === "ready"}
        <SignInStatusNotice
          class="mx-0"
          notices={people.notices ?? []}
          tone={people.noticeTone}
        />
        {#if shownPeople.length > 0}
          {@render rows(shownPeople, undefined)}
        {:else}
          <p class="py-3 text-sm text-muted-foreground">
            {filter === "household"
              ? tr("ui.peoplePanel.noHousehold")
              : tr("ui.peoplePanel.nobodyInThisFilter")}
          </p>
        {/if}
      {/if}
    </div>

    <div>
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
            class="py-2 text-sm text-muted-foreground"
          >
            {notice}
          </p>{/each}
        {#if shownClients.length > 0}
          {@render rows(shownClients, "client-devices")}
        {:else}
          <p class="py-3 text-sm text-muted-foreground">
            {filter === "household"
              ? tr("ui.peoplePanel.householdDevicesAreNotTracked")
              : tr("ui.peoplePanel.noClients")}
          </p>
        {/if}
      {/if}
    </div>

    {#if devices.state === "ready"}
      <div>
        {@render sectionHeading(
          tr("box.edgeDevices"),
          shownEdges.length,
          onlineCount(shownEdges),
          "edge-devices-heading",
        )}
        {#each edgeNotices as notice (notice)}<p
            role="status"
            class="py-2 text-sm text-warning"
          >
            {notice}
          </p>{/each}
        {#if shownEdges.length > 0}
          {@render rows(shownEdges, "edge-devices")}
        {:else if edgeNotices.length === 0}
          <p class="py-3 text-sm text-muted-foreground">
            {filter === "household"
              ? tr("ui.peoplePanel.householdDevicesAreNotTracked")
              : tr("ui.peoplePanel.noEdges")}
          </p>
        {/if}
      </div>
    {/if}
  </div>
</section>

<PeopleDetailSheet
  entry={selected}
  onclose={() => (selected = null)}
  onremoved={() => {
    selected = null;
    void loadDevices().then((result) => (devices = result));
  }}
/>
