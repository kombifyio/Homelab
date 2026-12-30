<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import { EntityAvatar, type EntityIcon } from "@kombiverselabs/ui/entity";
  import {
    deviceGlyph,
    type DeviceEntry,
    type PersonEntry,
    type SectionState,
  } from "#lib/dashboard/people.js";
  import { formatRelative } from "#lib/dashboard/time.js";
  import {
    collectOrbitMessages,
    computeHorizon,
    ringDashArray,
    sortOrbitItems,
  } from "./strata-helpers.js";

  interface Props {
    people: SectionState<PersonEntry>;
    devices: SectionState<DeviceEntry>;
  }

  let { people, devices }: Props = $props();

  let horizonWidth = $state(0);
  let horizonHeight = $state(84);

  const orbitItems = $derived(sortOrbitItems(people, devices));
  const horizon = $derived(
    computeHorizon(horizonWidth, horizonHeight, orbitItems.length),
  );
  const peopleTotal = $derived(
    people.state === "ready" ? people.items.length : 0,
  );
  const devicesTotal = $derived(
    devices.state === "ready" ? devices.items.length : 0,
  );
  const devicesOnline = $derived(
    devices.state === "ready"
      ? devices.items.filter((item) => item.online === true).length
      : 0,
  );
  const orbitMessages = $derived(collectOrbitMessages(people, devices));
</script>

<!-- Devices and people on a shallow horizon, aligned with the server
     bands: the name column on the left, the arc where the lanes run, and
     a ring for how many devices are online where the load rings sit.
     Every entry has a slot of its own, so names never overlap; what
     does not fit becomes "+N". -->
<section
  id="strata-devices"
  class="grid shrink-0 items-stretch gap-2 md:max-h-[12rem] md:min-h-[5.25rem] md:flex-1 md:shrink @2xl:grid-cols-[11rem_minmax(0,1fr)_4.5rem] @2xl:gap-4 @5xl:grid-cols-[15.5rem_minmax(0,1fr)_4.5rem] @5xl:gap-6"
  aria-labelledby="strata-devices-title"
  data-testid="strata-devices"
>
  <div class="flex min-w-0 flex-col gap-1 self-center">
    <h2
      id="strata-devices-title"
      class="strata-title truncate text-xl font-bold text-foreground"
    >
      {tr("ui.dashboard.devicesPeople")}
    </h2>
    <span
      class="truncate font-mono text-[10.5px] text-muted-foreground"
      data-testid="strata-devices-summary"
    >
      {tr("ui.strata.presenceSummary", {
        people: peopleTotal,
        online: devicesOnline,
        devices: devicesTotal,
      })}
    </span>
    <a
      href="/actors"
      class="w-fit text-xs text-primary no-underline hover:underline"
      data-testid="strata-devices-all">{tr("actors.seeAll")} →</a
    >
  </div>

  <div
    class="relative min-h-[84px] min-w-0"
    bind:clientWidth={horizonWidth}
    bind:clientHeight={horizonHeight}
  >
    {#if horizonWidth > 0 && orbitItems.length > 0}
      <svg
        class="absolute inset-0 h-full w-full"
        viewBox={`0 0 ${horizonWidth} ${horizon.height}`}
        preserveAspectRatio="none"
        aria-hidden="true"
      >
        <defs>
          <linearGradient id="strata-horizon-fill" x1="0" x2="0" y1="0" y2="1">
            <stop
              offset="0"
              stop-color="var(--color-primary)"
              stop-opacity="0.07"
            />
            <stop
              offset="1"
              stop-color="var(--color-primary)"
              stop-opacity="0"
            />
          </linearGradient>
        </defs>
        <path
          d={`${horizon.arc} L${horizonWidth},${horizon.height} L0,${horizon.height} Z`}
          fill="url(#strata-horizon-fill)"
        />
        <path
          d={horizon.arc}
          fill="none"
          stroke="color-mix(in oklab, var(--color-muted-foreground) 45%, transparent)"
          stroke-width="1.25"
          stroke-dasharray="2 5"
          vector-effect="non-scaling-stroke"
        />
      </svg>
    {/if}
    <ul
      class="absolute inset-0"
      aria-label={tr("ui.dashboard.devicesPeople")}
      data-testid="strata-device-list"
    >
      {#each orbitItems.slice(0, horizon.shown) as entry, index (entry.id)}
        {@const point = horizon.at(index)}
        {@const online = entry.kind === "device" && entry.online === true}
        <li
          class="absolute flex -translate-x-1/2 flex-col items-center text-center"
          style={`left:${point.x.toFixed(1)}px;top:${(point.y - 14).toFixed(1)}px;width:${horizon.label}px`}
          title={[entry.name, entry.detail].filter(Boolean).join(" · ")}
          data-testid="strata-orbit-entry"
          data-kind={entry.kind}
          data-online={online ? "true" : "false"}
        >
          <span
            class="relative isolate flex {online
              ? 'strata-presence-live'
              : ''} {entry.kind === 'person' && entry.audience === 'owner'
              ? 'strata-presence-owner'
              : ''}"
          >
            {#if entry.kind === "person"}
              <EntityAvatar name={entry.name} shape="circle" size={28} />
            {:else}
              <EntityAvatar
                name={entry.name}
                shape="tile"
                size={28}
                icon={deviceGlyph(entry) as unknown as EntityIcon}
                presence={entry.online === null
                  ? "unknown"
                  : entry.online
                    ? "online"
                    : "offline"}
                muted={!online}
              />
            {/if}
          </span>
          <span
            class="mt-1.5 max-w-full truncate text-xs leading-4 font-semibold {entry.kind ===
              'device' && !online
              ? 'text-muted-foreground'
              : 'text-foreground'}">{entry.name}</span
          >
          <span
            class="max-w-full truncate font-mono text-[10px] leading-4 {online
              ? 'text-success'
              : 'text-muted-foreground'}"
          >
            {#if entry.kind === "device"}
              {online
                ? tr("actors.presence.online")
                : entry.lastSeen
                  ? formatRelative(entry.lastSeen)
                  : tr(
                      entry.online === false
                        ? "actors.presence.offline"
                        : "actors.presence.unknown",
                    )}
            {:else}
              {entry.status}
            {/if}
          </span>
        </li>
      {/each}
      {#if horizon.hidden > 0}
        {@const point = horizon.at(horizon.shown)}
        <li
          class="absolute flex -translate-x-1/2 flex-col items-center text-center"
          style={`left:${point.x.toFixed(1)}px;top:${(point.y - 14).toFixed(1)}px;width:${horizon.label}px`}
        >
          <a
            href="/actors"
            class="flex flex-col items-center no-underline"
            data-testid="strata-devices-more"
          >
            <span
              class="strata-presence-more flex h-7 w-7 items-center justify-center rounded-full font-mono text-[11px] font-semibold text-primary"
              >+{horizon.hidden}</span
            >
            <span class="mt-1.5 text-xs leading-4 font-semibold text-primary"
              >{tr("ui.strata.presenceAll")}</span
            >
          </a>
        </li>
      {/if}
    </ul>
    {#if people.state === "loading" || devices.state === "loading"}
      <p class="absolute top-6 left-0 text-sm text-muted-foreground">
        {tr("ui.dashboard.loadingDevicesPeople")}
      </p>
    {/if}
  </div>

  <a
    href="/actors"
    class="strata-gauge relative hidden self-center @2xl:block"
    aria-label={tr("ui.strata.presenceSummary", {
      people: peopleTotal,
      online: devicesOnline,
      devices: devicesTotal,
    })}
    data-testid="strata-devices-gauge"
  >
    <svg width="72" height="72" viewBox="0 0 96 96" aria-hidden="true">
      <circle
        cx="48"
        cy="48"
        r="40"
        fill="none"
        stroke="var(--color-muted)"
        stroke-width="5"
      />
      {#if devicesTotal > 0 && devicesOnline > 0}
        <circle
          cx="48"
          cy="48"
          r="40"
          fill="none"
          stroke="var(--color-success)"
          stroke-width="5"
          stroke-linecap="round"
          stroke-dasharray={ringDashArray(
            40,
            (devicesOnline / devicesTotal) * 100,
          )}
          transform="rotate(-90 48 48)"
        />
      {/if}
      <text
        x="48"
        y="52"
        text-anchor="middle"
        fill="var(--color-foreground)"
        font-size="18"
        font-weight="600"
        font-family="ui-monospace, monospace"
        >{devicesOnline}/{devicesTotal}</text
      >
      <text
        x="48"
        y="67"
        text-anchor="middle"
        fill="var(--color-muted-foreground)"
        font-size="9.5"
        letter-spacing="1"
        font-family="ui-monospace, monospace"
        >{tr("actors.presence.online").toUpperCase()}</text
      >
    </svg>
  </a>

  {#if orbitMessages.length > 0}
    <p
      class="truncate text-[11px] text-muted-foreground @2xl:col-start-2"
      role="status"
      title={orbitMessages.join(" · ")}
      data-testid="strata-orbit-state"
    >
      {orbitMessages.join(" · ")}
    </p>
  {/if}
</section>

<style>
  .strata-title {
    letter-spacing: -0.04em;
    /* Only the wrap style: the `text-wrap` shorthand would also reset the
       wrap mode and let a truncated server name break onto two lines. */
    text-wrap-style: balance;
  }
  /* Presence horizon: a soft breathing halo behind an online device, a
     primary ring around the owner, a dashed circle for "+N". */
  .strata-presence-live::before {
    content: "";
    position: absolute;
    inset: -3px;
    z-index: -1;
    border-radius: 32%;
    background: color-mix(in oklab, var(--color-success) 22%, transparent);
    animation: strata-breathe 3.2s ease-in-out infinite;
  }
  .strata-presence-owner {
    border-radius: 999px;
    box-shadow:
      0 0 0 2px var(--color-background),
      0 0 0 3.5px var(--color-primary);
  }
  .strata-presence-more {
    border: 1.25px dashed
      color-mix(in oklab, var(--color-primary) 55%, transparent);
    background: var(--color-background);
  }
  .strata-gauge {
    border-radius: 999px;
    cursor: help;
    outline: none;
  }
  .strata-gauge:focus-visible {
    box-shadow: 0 0 0 2px var(--color-ring);
  }
  @keyframes strata-breathe {
    0%,
    100% {
      opacity: 0.35;
      transform: scale(1);
    }
    50% {
      opacity: 0;
      transform: scale(2.2);
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .strata-presence-live::before {
      animation: none;
    }
  }
</style>
