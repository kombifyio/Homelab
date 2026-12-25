<script lang="ts">
  /**
   * People & devices (route `/actors`, the address Cloud's embedded navigation
   * links): who uses the homelab and every device the product knows, on one
   * surface. People come from the homelab's sign-in (Pocket ID through the
   * Guard); devices from kombify Connect (the caller's kombify apps) and the
   * Gateway's edge devices (kombify Box, kombify Watch). Each source keeps its
   * own honest state; one outage never empties the other. A row opens the
   * shared detail sheet, deep-linked as `?entry=<id>`; an edge device's sheet
   * carries its settings and Remove.
   */
  import { onMount } from "svelte";
  import { MediaQuery } from "svelte/reactivity";
  import { goto } from "$app/navigation";
  import { page } from "$app/state";
  import { Plus } from "@lucide/svelte";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import { Button as LinkButton } from "@kombiverselabs/ui/primitives";
  import { tr } from "#lib/i18n.svelte.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import SignInStatusNotice from "#lib/components/ui/SignInStatusNotice.svelte";
  import PeopleRow from "#lib/components/people/PeopleRow.svelte";
  import PeopleDetailSheet from "#lib/components/people/PeopleDetailSheet.svelte";
  import {
    pageBanner,
    usePageBanner,
  } from "#lib/stores/pageBanner.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { getHomelab, type HomelabView } from "#lib/api/homelab.js";
  import { creationHref } from "#lib/server-links.js";
  import {
    edgeLoadErrorMessage,
    loadDevices,
    loadPeople,
    PEOPLE_REREAD_MS,
    PEOPLE_REREADS,
    sortDevices,
    type DeviceEntry,
    type PeopleEntry,
    type PersonEntry,
    type SectionState,
  } from "#lib/dashboard/people.js";

  let homelab = $state<HomelabView | null>(null);
  let people = $state<SectionState<PersonEntry>>({ state: "loading" });
  let devices = $state<SectionState<DeviceEntry>>({ state: "loading" });

  // Below the shell's phone breakpoint (48rem) the title moves to the top bar.
  const wide = new MediaQuery("min-width: 48rem");
  const bannerHosted = $derived(pageBanner.hosted && !wide.current);
  usePageBanner(() => ({ title: tr("nav.actors") }));

  const deployments = $derived(homelab?.kit_deployments ?? []);
  const hasHomelab = $derived(deployments.length > 0);
  /**
   * Members are invited in the Homelab settings (Users), for the deployment
   * that runs the sign-in when one is known.
   */
  const addPersonHref = $derived.by(() => {
    const id =
      homelab?.homelab?.identity_authority?.kit_deployment_id ||
      (deployments.length === 1
        ? deployments[0]?.kit_deployment_id || deployments[0]?.id
        : "");
    return id
      ? `/settings?tab=homelab&kit_deployment_id=${encodeURIComponent(id)}`
      : "/settings?tab=homelab";
  });

  const personList = $derived(people.state === "ready" ? people.items : []);
  const deviceList = $derived(
    devices.state === "ready" ? sortDevices(devices.items) : [],
  );
  const devicesOnline = $derived(
    deviceList.filter((entry) => entry.online === true).length,
  );
  const deviceNotices = $derived(
    devices.state === "ready" ? (devices.notices ?? []) : [],
  );

  // --- selection, deep-linked -------------------------------------------
  const selectedId = $derived(page.url.searchParams.get("entry"));
  const selected = $derived<PeopleEntry | null>(
    selectedId
      ? ([...personList, ...deviceList].find(
          (entry) => entry.id === selectedId,
        ) ?? null)
      : null,
  );

  function select(id: string | null) {
    const url = new URL(page.url.href);
    if (id) url.searchParams.set("entry", id);
    else url.searchParams.delete("entry");
    void goto(`${url.pathname}${url.search}`, { reset: false });
  }

  // --- loading -------------------------------------------------------------
  let peopleLoading = $state(false);
  let devicesLoading = $state(false);
  let peopleRetryTimer: ReturnType<typeof setTimeout> | undefined;
  let peopleRetryCount = 0;
  let mounted = false;

  function ownerName(): string {
    return (
      authStore.cloudUser?.name ||
      authStore.cloudUser?.email ||
      tr("ui.homelabDashboardPage.you")
    );
  }

  async function loadPeopleSection(automatic = false) {
    if (peopleLoading || !mounted) return;
    if (peopleRetryTimer) clearTimeout(peopleRetryTimer);
    if (!automatic) peopleRetryCount = 0;
    peopleLoading = true;
    if (people.state !== "ready") people = { state: "loading" };
    try {
      homelab = await getHomelab();
      const ids = (homelab?.kit_deployments ?? []).map((item) => item.id);
      const result = await loadPeople(
        ids,
        ownerName(),
        homelab?.homelab?.identity_authority,
      );
      if (!mounted) return;
      people = result;
      // The sign-in service may still be starting: read again a few times.
      if (
        result.state === "ready" &&
        result.refreshNeeded &&
        peopleRetryCount < PEOPLE_REREADS
      ) {
        peopleRetryCount += 1;
        peopleRetryTimer = setTimeout(
          () => void loadPeopleSection(true),
          PEOPLE_REREAD_MS,
        );
      }
    } catch {
      if (mounted)
        people = {
          state: "error",
          message: tr("ui.people.householdListUnavailableTheHomelab"),
        };
    } finally {
      peopleLoading = false;
    }
  }

  async function loadDeviceSection() {
    if (devicesLoading || !mounted) return;
    devicesLoading = true;
    if (devices.state !== "ready") devices = { state: "loading" };
    try {
      const result = await loadDevices(ownerName());
      if (mounted) devices = result;
    } catch {
      // Both sources report their own failure; this is the read itself failing.
      if (mounted) devices = { state: "error", message: edgeLoadErrorMessage() };
    } finally {
      devicesLoading = false;
    }
  }

  onMount(() => {
    mounted = true;
    void loadPeopleSection();
    void loadDeviceSection();
    return () => {
      mounted = false;
      if (peopleRetryTimer) clearTimeout(peopleRetryTimer);
    };
  });
</script>

{#snippet heading(
  id: string,
  label: string,
  total: number | null,
  online: number | null,
)}
  <h2 {id} class="flex items-baseline gap-2 text-base font-semibold text-foreground">
    {label}
    {#if total !== null}
      <span class="text-sm font-normal tabular-nums text-muted-foreground"
        >{total}</span
      >
    {/if}
    {#if online !== null && total}
      <span
        class="inline-flex items-center gap-1.5 self-center text-xs font-normal tabular-nums {online >
        0
          ? 'text-success'
          : 'text-muted-foreground'}"
      >
        <span
          class="size-1.5 rounded-full {online > 0
            ? 'bg-success'
            : 'bg-muted-foreground/40'}"
          aria-hidden="true"
        ></span>
        {online}/{total}
        <span class="sr-only">{tr("actors.presence.online")}</span>
      </span>
    {/if}
  </h2>
{/snippet}

<!-- The same head as Services: the title on the left edge and the page's one
     primary action beside it. -->
<div class="p-4 md:p-6" data-testid="actors-page">
  {#if bannerHosted}
    <h1 class="sr-only">{tr("nav.actors")}</h1>
  {:else}
    <PageHeader title={tr("nav.actors")}>
      {#snippet actions()}
        {#if hasHomelab}
          <span class="contents" data-testid="actors-add-person">
            <LinkButton href={addPersonHref} variant="primary">
              <Plus class="h-4 w-4" aria-hidden="true" />
              {tr("actors.addPerson")}
            </LinkButton>
          </span>
        {/if}
      {/snippet}
    </PageHeader>
  {/if}

  <div class="flex w-full max-w-4xl flex-col gap-10">

  <section
    class="min-w-0"
    aria-labelledby="actors-people-title"
    data-testid="actors-people"
  >
    <div
      class="flex flex-wrap items-center justify-between gap-x-4 border-b border-border/60 pb-2"
    >
      {@render heading(
        "actors-people-title",
        tr("actors.people"),
        people.state === "ready" ? personList.length : null,
        null,
      )}
      {#if hasHomelab && bannerHosted}
        <a
          href={addPersonHref}
          class="inline-flex min-h-11 items-center gap-1.5 rounded-md text-sm font-medium text-primary hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary md:min-h-9"
          data-testid="actors-add-person"
        >
          <Plus class="size-4" aria-hidden="true" />
          {tr("actors.addPerson")}
        </a>
      {/if}
    </div>

    {#if people.state === "loading"}
      <div class="py-3"><LoadingNote label={tr("common.loadingShort")} /></div>
    {:else if people.state === "unavailable"}
      <p
        class="flex flex-wrap items-center gap-x-3 gap-y-1 py-3 text-sm text-muted-foreground"
        data-testid="actors-people-state"
      >
        <span>{people.message}</span>
        {#if !hasHomelab}
          <a
            href={creationHref("add-use-cases")}
            class="inline-flex min-h-11 items-center font-medium text-primary hover:underline md:min-h-0"
            >{tr("nav.addUseCases")}</a
          >
        {/if}
      </p>
    {:else if people.state === "error"}
      <div class="py-2">
        <ErrorCallout
          message={people.message}
          onRetry={() => void loadPeopleSection()}
          retrying={peopleLoading}
          testId="actors-people-state"
        />
      </div>
    {:else}
      <SignInStatusNotice
        class="mx-0"
        notices={people.notices ?? []}
        tone={people.noticeTone}
        onRetry={() => void loadPeopleSection()}
        retrying={peopleLoading}
      />
      <ul class="flex flex-col divide-y divide-border/60">
        {#each personList as entry (entry.id)}
          <PeopleRow
            {entry}
            density="comfortable"
            selected={entry.id === selectedId}
            onselect={() => select(entry.id)}
          />
        {/each}
      </ul>
    {/if}
  </section>

  <section
    class="min-w-0"
    aria-labelledby="actors-devices-title"
    data-testid="actors-devices"
  >
    <div class="border-b border-border/60 pb-2">
      {@render heading(
        "actors-devices-title",
        tr("actors.devices"),
        devices.state === "ready" ? deviceList.length : null,
        devices.state === "ready" ? devicesOnline : null,
      )}
      <p class="mt-1 text-sm text-muted-foreground" data-testid="actors-add-device">
        {tr("actors.addDeviceHint")}
      </p>
    </div>

    {#if devices.state === "loading"}
      <div class="py-3"><LoadingNote label={tr("common.loadingShort")} /></div>
    {:else if devices.state === "unavailable" || devices.state === "error"}
      <div class="py-2">
        <ErrorCallout
          message={devices.message}
          tone={devices.state === "unavailable" ? "info" : "warning"}
          onRetry={() => void loadDeviceSection()}
          retrying={devicesLoading}
          testId="actors-devices-state"
        />
      </div>
    {:else}
      {#each deviceNotices as notice (notice)}
        <p
          role="status"
          class="py-2 text-sm {notice === edgeLoadErrorMessage()
            ? 'text-warning'
            : 'text-muted-foreground'}"
        >
          {notice}
        </p>
      {/each}
      {#if deviceList.length > 0}
        <ul class="flex flex-col divide-y divide-border/60">
          {#each deviceList as entry (entry.id)}
            <PeopleRow
              {entry}
              density="comfortable"
              selected={entry.id === selectedId}
              onselect={() => select(entry.id)}
            />
          {/each}
        </ul>
      {:else}
        <p class="py-3 text-sm text-muted-foreground">
          {tr("actors.devicesEmpty")}
        </p>
      {/if}
    {/if}
  </section>
  </div>
</div>

<PeopleDetailSheet
  entry={selected}
  onclose={() => select(null)}
  onremoved={() => {
    select(null);
    void loadDeviceSection();
  }}
/>
