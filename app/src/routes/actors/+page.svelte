<script lang="ts">
  /**
   * Team (route `/actors`): everyone who acts in the homelab, people and the
   * homelab's own agents, and the Offices and Factories agents work in
   * (entity-cards concept §5: Offices and Factories belong to Actors). One
   * compact toolbar switches between the two views (`?tab=team|workplaces`);
   * the Team view fits one desktop viewport: people on the left, one flat
   * list of agents on the right. Three sources, each with its own honest
   * state; one outage never empties the others. A row opens the one detail
   * sheet of the card family, deep-linked as `?actor=` or `?workplace=` so a
   * WorkplaceCard elsewhere can link straight here.
   */
  import { onMount } from "svelte";
  import { MediaQuery } from "svelte/reactivity";
  import { goto } from "$app/navigation";
  import { page } from "$app/state";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import {
    ActorCard,
    EntityDetailSheet,
    WorkplaceCard,
    DEFAULT_ENTITY_LABELS,
    type EntityCardSize,
    type EntityFact,
    type EntityLabels,
  } from "@kombiverselabs/ui/entity";
  import { Sparkles } from "@lucide/svelte";
  import { isMessageKey, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import SignInStatusNotice from "#lib/components/ui/SignInStatusNotice.svelte";
  import {
    pageBanner,
    usePageBanner,
  } from "#lib/stores/pageBanner.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { getHomelab } from "#lib/api/homelab.js";
  import { listAgents, listOffices } from "#lib/api/actors.js";
  import { loadPeople, type SectionState } from "#lib/dashboard/people.js";
  import {
    agentActors,
    agentsAt,
    factoryGroups,
    personActors,
    teamAgents,
    workplaceHref,
    workplaces,
    type Actor,
    type AgentActor,
    type Workplace,
  } from "#lib/actors/model.js";

  type Section<T> = SectionState<T>;
  type Tab = "team" | "workplaces";
  const TABS: readonly Tab[] = ["team", "workplaces"];

  let people = $state<Section<Actor>>({ state: "loading" });
  // Every agent the catalogue lists: the Team shows the homelab's own
  // (`teamAgents`), a Factory's sheet shows whoever works in it.
  let agents = $state<Section<AgentActor>>({ state: "loading" });
  let places = $state<Section<Workplace>>({ state: "loading" });

  // Below the shell's phone breakpoint (48rem) the title moves to the top
  // bar; the view switch stays on the page.
  const wide = new MediaQuery("min-width: 48rem");
  const bannerHosted = $derived(pageBanner.hosted && !wide.current);
  usePageBanner(() => ({ title: tr("nav.actors") }));

  const tab = $derived.by<Tab>(() => {
    const value = page.url.searchParams.get("tab");
    return TABS.includes(value as Tab) ? (value as Tab) : "team";
  });

  const D = DEFAULT_ENTITY_LABELS;
  const labels = $derived<Partial<EntityLabels>>({
    kind: {
      ...D.kind,
      person: tr("actors.kind.person"),
      agent: tr("actors.kind.agent"),
      office: tr("actors.kind.office"),
      factory: tr("actors.kind.factory"),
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
    agentType: {
      ...D.agentType,
      permanent: tr("actors.agentType.permanent"),
      expert: tr("actors.agentType.expert"),
    },
    facts: {
      ...D.facts,
      office: tr("actors.kind.office"),
      factory: tr("actors.fact.factory"),
      model: tr("actors.fact.model"),
      owner: tr("actors.role.owner"),
      agents: tr("actors.fact.agents"),
      members: tr("actors.people"),
      resource: tr("actors.fact.resource"),
    },
    detail: { ...D.detail, facts: tr("actors.detail.facts") },
  });

  // The Team's agents section shares the agent read's state; its list is
  // only the homelab's own agents.
  const team = $derived<Section<AgentActor>>(
    agents.state === "ready"
      ? { state: "ready", items: teamAgents(agents.items) }
      : agents,
  );
  const placeGroups = $derived(
    places.state === "ready" ? factoryGroups(places.items) : [],
  );
  const counts = $derived({
    team:
      (people.state === "ready" ? people.items.length : 0) +
      (team.state === "ready" ? team.items.length : 0),
    workplaces: placeGroups.length,
  });
  const tabItems = $derived(
    TABS.map((value) => ({
      value,
      label: `${tr(value === "team" ? "nav.actors" : "actors.workplaces")} · ${counts[value]}`,
    })),
  );

  const AGENT_GROUP_KEYS: Record<string, MessageKey> = {
    ai: "actors.group.ai",
    server: "actors.group.server",
  };

  /** The group tag of an agent; groups outside the Team carry none. */
  function agentGroupLabel(group: string | undefined): string | undefined {
    const key = group ? AGENT_GROUP_KEYS[group] : undefined;
    return key ? tr(key) : undefined;
  }

  function tierLabel(tier: string | undefined): string | undefined {
    if (!tier) return undefined;
    const key = `actors.tier.${tier}`;
    return isMessageKey(key) ? tr(key) : tier;
  }

  function agentStatus(agent: AgentActor): string | undefined {
    return agent.status ? tr(`actors.status.${agent.status}`) : undefined;
  }

  // --- selection, deep-linked ---------------------------------------------
  const selectedActorKey = $derived(page.url.searchParams.get("actor"));
  const selectedPlaceKey = $derived(page.url.searchParams.get("workplace"));
  const allActors = $derived<Actor[]>([
    ...(people.state === "ready" ? people.items : []),
    ...(agents.state === "ready" ? agents.items : []),
  ]);
  const selectedActor = $derived(
    allActors.find((actor) => actor.key === selectedActorKey) ?? null,
  );
  const selectedPlace = $derived(
    places.state === "ready"
      ? (places.items.find((place) => place.key === selectedPlaceKey) ?? null)
      : null,
  );
  const placeAgents = $derived(
    selectedPlace && agents.state === "ready"
      ? agentsAt(selectedPlace, agents.items)
      : [],
  );
  const placeOffices = $derived(
    selectedPlace?.kind === "factory"
      ? (placeGroups.find((group) => group.factory.key === selectedPlace.key)
          ?.offices ?? [])
      : [],
  );

  function setTab(value: string) {
    const url = new URL(page.url.href);
    if (value === "team") url.searchParams.delete("tab");
    else url.searchParams.set("tab", value);
    void goto(`${url.pathname}${url.search}`, {
      replaceState: true,
      reset: false,
    });
  }

  function select(param: "actor" | "workplace", key: string | null) {
    const url = new URL(page.url.href);
    url.searchParams.delete("actor");
    url.searchParams.delete("workplace");
    if (key) url.searchParams.set(param, key);
    void goto(`${url.pathname}${url.search}`, {
      reset: false,
    });
  }

  function actorFacts(actor: Actor): EntityFact[] {
    if (actor.kind === "person") return [];
    return [
      actor.factory && { label: tr("actors.fact.factory"), value: actor.factory },
      actor.tier && {
        label: tr("actors.fact.tier"),
        value: tierLabel(actor.tier) ?? actor.tier,
      },
    ].filter((fact): fact is EntityFact => Boolean(fact));
  }

  function placeFacts(place: Workplace): EntityFact[] {
    if (place.kind === "factory")
      return [
        // The catalogue does not always say which agents a Factory has; an
        // unknown count is left out instead of shown as zero.
        ...(place.agentCount
          ? [{ label: tr("actors.fact.agents"), value: String(place.agentCount) }]
          : []),
        { label: tr("actors.fact.offices"), value: String(place.officeCount) },
      ];
    return [
      { label: tr("actors.fact.factory"), value: place.factory },
      ...(place.resource
        ? [{ label: tr("actors.fact.resource"), value: place.resource }]
        : []),
    ];
  }

  let peopleLoading = $state(false);
  let peopleRetryTimer: ReturnType<typeof setTimeout> | undefined;
  let peopleRetryCount = 0;
  let mounted = false;
  const maxPeopleRetries = 6;

  async function loadPeopleSection(automatic = false) {
    if (peopleLoading || !mounted) return;
    if (peopleRetryTimer) clearTimeout(peopleRetryTimer);
    if (!automatic) peopleRetryCount = 0;
    peopleLoading = true;
    if (people.state !== "ready") people = { state: "loading" };
    try {
      const homelab = await getHomelab();
      const ids = (homelab?.kit_deployments ?? []).map((item) => item.id);
      const ownerName =
        authStore.cloudUser?.name ||
        authStore.cloudUser?.email ||
        tr("ui.homelabDashboardPage.you");
      const result = await loadPeople(
        ids,
        ownerName,
        homelab?.homelab?.identity_authority,
      );
      if (!mounted) return;
      people =
        result.state === "ready"
          ? { ...result, items: personActors(result.items) }
          : result;
      if (
        result.state === "ready" &&
        result.refreshNeeded &&
        peopleRetryCount < maxPeopleRetries
      ) {
        peopleRetryCount += 1;
        peopleRetryTimer = setTimeout(
          () => void loadPeopleSection(true),
          5_000,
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

  async function loadAgentSections() {
    agents = { state: "loading" };
    places = { state: "loading" };
    const [agentRead, officeRead] = await Promise.all([
      listAgents(),
      listOffices(),
    ]);
    if (agentRead.state === "ready") {
      agents = { state: "ready", items: agentActors(agentRead.items) };
    } else {
      agents = {
        state: agentRead.state,
        message: tr(
          agentRead.state === "unavailable"
            ? "actors.agentsUnavailable"
            : "actors.agentsError",
        ),
      };
    }
    // Factories need the agent list for their names and staff; Offices alone
    // still name their Factory, so either list is enough to draw places.
    if (agentRead.state !== "ready" && officeRead.state !== "ready") {
      const state = officeRead.state === "error" ? "error" : agentRead.state;
      places = {
        state,
        message: tr(
          state === "unavailable"
            ? "actors.workplacesUnavailable"
            : "actors.workplacesError",
        ),
      };
      return;
    }
    places = {
      state: "ready",
      items: workplaces(
        agentRead.state === "ready" ? agentRead.items : [],
        officeRead.state === "ready" ? officeRead.items : [],
      ),
    };
  }

  onMount(() => {
    mounted = true;
    void loadPeopleSection();
    void loadAgentSections();
    return () => {
      mounted = false;
      if (peopleRetryTimer) clearTimeout(peopleRetryTimer);
    };
  });
</script>

{#snippet sectionState(
  state: Section<unknown>,
  empty: string,
  onRetry: () => void,
)}
  {#if state.state === "loading"}
    <div class="px-4 py-3"><LoadingNote label={tr("actors.loading")} /></div>
  {:else if state.state === "unavailable"}
    <p class="px-4 py-3 text-sm text-muted-foreground">{state.message}</p>
  {:else if state.state === "error"}
    <div class="p-2"><ErrorCallout message={state.message} {onRetry} /></div>
  {:else if state.items.length === 0}
    <p class="px-4 py-3 text-sm text-muted-foreground">{empty}</p>
  {/if}
{/snippet}

{#snippet sectionLabel(id: string, label: string)}
  <h2
    {id}
    class="border-b border-border/60 px-4 pt-3 pb-1 text-[11px] font-semibold tracking-wider text-muted-foreground uppercase"
  >
    {label}
  </h2>
{/snippet}

{#snippet actorCard(actor: Actor, size: EntityCardSize)}
  {#if actor.kind === "person"}
    <ActorCard
      kind="person"
      {size}
      name={actor.name}
      role={actor.role}
      handle={actor.handle}
      statusLabel={actor.statusLabel}
      selected={actor.key === selectedActorKey}
      onselect={() => select("actor", actor.key)}
      {labels}
    />
  {:else}
    <ActorCard
      kind="agent"
      {size}
      name={actor.name}
      agentType={actor.agentType}
      factory={actor.factory}
      presence={actor.presence}
      role={actor.description}
      statusLabel={agentStatus(actor)}
      selected={actor.key === selectedActorKey}
      onselect={() => select("actor", actor.key)}
      {labels}
    />
  {/if}
{/snippet}

<div class="flex flex-col gap-4 p-4 md:p-6" data-testid="actors-page">
  <!-- One compact toolbar: the title (in the top bar on a phone) and the
       view switch. -->
  <div
    class="flex min-h-9 flex-wrap items-center gap-x-4 gap-y-2 {bannerHosted
      ? 'justify-end'
      : 'justify-between'}"
    data-testid="actors-toolbar"
  >
    {#if bannerHosted}
      <h1 class="sr-only">{tr("nav.actors")}</h1>
    {:else}
      <h1 class="text-base font-semibold text-foreground">
        {tr("nav.actors")}
      </h1>
    {/if}
    <SegmentedControl
      items={tabItems}
      value={tab}
      label={tr("nav.actors")}
      onchange={setTab}
    />
  </div>

  {#if tab === "team"}
    <div
      class="grid items-start gap-4 lg:grid-cols-[minmax(0,1fr)_minmax(0,1.6fr)]"
      data-testid="actors-team"
    >
      <section
        data-kx="plate"
        class="min-w-0 lg:max-h-[calc(100dvh-11rem)] lg:overflow-y-auto"
        aria-labelledby="actors-people"
        data-testid="actors-people"
      >
        {@render sectionLabel("actors-people", tr("actors.people"))}
        {@render sectionState(people, tr("actors.peopleEmpty"), loadPeopleSection)}
        {#if people.state === "ready"}
          <SignInStatusNotice
            notices={people.notices ?? []}
            tone={people.noticeTone}
            onRetry={() => void loadPeopleSection()}
            retrying={peopleLoading}
          />
          {#if people.items.length}
            <ul class="flex flex-col gap-2 p-2">
              {#each people.items as actor (actor.key)}
                <li>{@render actorCard(actor, "row")}</li>
              {/each}
            </ul>
          {/if}
        {/if}
      </section>

      <section
        data-kx="plate"
        class="min-w-0 lg:max-h-[calc(100dvh-11rem)] lg:overflow-y-auto"
        aria-labelledby="actors-agents"
        data-testid="actors-agents"
      >
        {@render sectionLabel("actors-agents", tr("actors.agents"))}
        {@render sectionState(team, tr("actors.agentsEmpty"), loadAgentSections)}
        {#if team.state === "ready" && team.items.length}
          <ul class="grid gap-2 p-2 xl:grid-cols-2">
            {#each team.items as agent (agent.key)}
              <li class="min-w-0">{@render actorCard(agent, "row")}</li>
            {/each}
          </ul>
        {/if}
      </section>
    </div>
  {:else}
    <section
      data-kx="plate"
      class="min-w-0"
      aria-labelledby="actors-workplaces"
      data-testid="actors-workplaces"
    >
      {@render sectionLabel("actors-workplaces", tr("actors.workplaces"))}
      {@render sectionState(places, tr("actors.workplacesEmpty"), loadAgentSections)}
      {#if placeGroups.length}
        <ul class="grid gap-2 p-2 lg:grid-cols-2 2xl:grid-cols-3">
          {#each placeGroups as group (group.factory.key)}
            <li class="min-w-0" data-testid="actors-factory">
              <WorkplaceCard
                kind="factory"
                size="row"
                name={group.factory.name}
                meta={tr("actors.officeCount", { count: group.factory.officeCount })}
                agentCount={group.factory.agentCount || undefined}
                members={group.factory.members}
                onselect={() => select("workplace", group.factory.key)}
                selected={group.factory.key === selectedPlaceKey}
                {labels}
              />
            </li>
          {/each}
        </ul>
      {/if}
    </section>
  {/if}
</div>

{#if selectedActor}
  <EntityDetailSheet
    open
    onclose={() => select("actor", null)}
    kind={selectedActor.kind}
    name={selectedActor.name}
    meta={selectedActor.kind === "person"
      ? selectedActor.handle
      : selectedActor.description}
    badge={selectedActor.kind === "agent" ? Sparkles : undefined}
    presence={selectedActor.kind === "agent" ? selectedActor.presence : undefined}
    statusLabel={selectedActor.kind === "person"
      ? selectedActor.statusLabel
      : agentStatus(selectedActor)}
    tags={selectedActor.kind === "person"
      ? [tr(`actors.role.${selectedActor.role}`)]
      : [
          selectedActor.agentType &&
            tr(`actors.agentType.${selectedActor.agentType}`),
          agentGroupLabel(selectedActor.group),
        ].filter((tag): tag is string => Boolean(tag))}
    facts={actorFacts(selectedActor)}
    {labels}
  />
{:else if selectedPlace}
  <EntityDetailSheet
    open
    onclose={() => select("workplace", null)}
    kind={selectedPlace.kind}
    name={selectedPlace.name}
    meta={selectedPlace.kind === "office" ? selectedPlace.factory : undefined}
    facts={placeFacts(selectedPlace)}
    {labels}
  >
    {#if selectedPlace.kind === "factory"}
      {#if placeAgents.length}
        <div class="space-y-2" data-testid="actors-workplace-agents">
          <h3 class="text-sm font-semibold">{tr("actors.agentsHere")}</h3>
          {#each placeAgents as agent (agent.key)}
            {@render actorCard(agent, "row")}
          {/each}
        </div>
      {/if}
      {#if placeOffices.length}
        <div class="space-y-2">
          <h3 class="text-sm font-semibold">{tr("actors.officesHere")}</h3>
          {#each placeOffices as office (office.key)}
            <WorkplaceCard
              kind="office"
              size="row"
              name={office.name}
              meta={office.resource}
              onselect={() => select("workplace", office.key)}
              {labels}
            />
          {/each}
        </div>
      {/if}
    {:else}
      <div class="space-y-2">
        <p class="text-sm text-muted-foreground">
          {tr("actors.officeAgentsNote")}
        </p>
        <a
          class="text-sm font-medium underline"
          href={workplaceHref({
            key: `factory:${selectedPlace.factoryId}`,
          } as Workplace)}
        >
          {tr("actors.openFactory")}
        </a>
      </div>
    {/if}
  </EntityDetailSheet>
{/if}
