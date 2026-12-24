<!--
  The detail sheet of a person or device row, shared by the Dashboard's people
  panel and the People & devices page. A person shows role, account, status
  and access; a device shows what its source reports. An edge device (kombify
  Box, kombify Watch) also carries its settings and Remove, loaded only when
  the sheet opens.
-->
<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import {
    DEFAULT_ENTITY_LABELS,
    EntityDetailSheet,
    type EntityFact,
    type EntityIcon,
    type EntityLabels,
    type EntityPresence,
  } from "@kombiverselabs/ui/entity";
  import {
    accountStateLabel,
    deviceGlyph,
    platformLabel,
    type PeopleEntry,
  } from "#lib/dashboard/people.js";
  import { formatRelative } from "#lib/dashboard/time.js";

  interface Props {
    /** The open entry; `null` keeps the sheet closed. */
    entry: PeopleEntry | null;
    onclose: () => void;
    /** An edge device was removed; the host reloads its device list. */
    onremoved: () => void;
  }

  let { entry, onclose, onremoved }: Props = $props();

  // The device settings only open inside the sheet: their own chunk.
  const loadEdgeDeviceSettings = () =>
    import("#lib/components/dashboard/EdgeDeviceSettings.svelte");

  function presence(online: boolean | null): EntityPresence {
    if (online === null) return "unknown";
    return online ? "online" : "offline";
  }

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
      clients: tr("ui.peoplePanel.kombifyClients"),
    },
    detail: { ...D.detail, facts: tr("actors.detail.facts") },
  });

  const roleLabel = (entry: PeopleEntry) =>
    entry.kind === "person"
      ? tr(entry.audience === "owner" ? "actors.role.owner" : "actors.role.member")
      : entry.audience === "owner"
        ? tr("actors.role.owner")
        : tr("ui.peoplePanel.household");

  const facts = $derived.by<EntityFact[]>(() => {
    if (!entry) return [];
    if (entry.kind === "person") {
      return [
        { label: tr("ui.servicesApplicationId.role"), value: roleLabel(entry) },
        { label: tr("ui.settings.account"), value: entry.detail },
        { label: tr("ui.stacksId.status"), value: entry.status },
        ...(entry.access
          ? [
              {
                label: tr("ui.stacksCreatingCreationLease.access"),
                value: entry.access,
              },
            ]
          : []),
      ];
    }
    const owner = entry.owner
      ? [{ label: tr("actors.role.owner"), value: entry.owner }]
      : [];
    if (entry.edge)
      return [
        ...owner,
        { label: tr("box.board"), value: entry.edge.board },
        { label: tr("box.firmware"), value: entry.edge.firmware_version },
        {
          label: tr("nodes.fact.address"),
          value: entry.edge.local_ip ?? tr("box.notReported"),
        },
        {
          label: tr("nodes.fact.lastSeen"),
          value: formatRelative(entry.edge.last_seen_at),
        },
      ];
    return [
      ...owner,
      {
        label: tr("ui.peoplePanel.platform"),
        value: platformLabel(entry.platform) || tr("box.notReported"),
      },
      {
        label: tr("ui.peoplePanel.kombifyClients"),
        value: entry.clients.join(" · ") || tr("actors.noActiveApps"),
      },
      {
        label: tr("ui.stacksIdServersServerId.lastSeen"),
        value: entry.lastSeen
          ? formatRelative(entry.lastSeen)
          : tr("box.notReported"),
      },
      ...("installations" in entry.source
        ? entry.source.installations
        : []
      ).map((installation) => ({
        label: installation.display_name,
        value: [
          accountStateLabel(installation.status),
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

{#if entry}
  <EntityDetailSheet
    open
    {onclose}
    kind={entry.kind}
    name={entry.name}
    meta={entry.kind === "device"
      ? platformLabel(entry.platform) || undefined
      : entry.detail || undefined}
    icon={entry.kind === "device"
      ? (deviceGlyph(entry) as unknown as EntityIcon)
      : undefined}
    shape={entry.kind === "person" ? "circle" : undefined}
    presence={entry.kind === "device" ? presence(entry.online) : undefined}
    statusLabel={entry.kind === "person" ? entry.status : undefined}
    tags={[roleLabel(entry)]}
    {facts}
    {labels}
  >
    {#if entry.kind === "person" && entry.setupHref}
      <a
        href={entry.setupHref}
        data-kx="control"
        data-variant="primary"
        class="mt-4 inline-flex items-center justify-center rounded-lg px-4 py-2 text-sm font-medium"
        data-testid="person-finish-sign-in"
        onclick={onclose}>{tr("wizard.identity.activate")}</a
      >
    {/if}
    {#if entry.kind === "device" && entry.edge}
      {#key entry.id}
        <LazyView
          load={loadEdgeDeviceSettings}
          props={{ device: entry.edge, onremoved }}
        />
      {/key}
    {/if}
  </EntityDetailSheet>
{/if}
