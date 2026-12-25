<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import type { Snippet } from "svelte";
  import { MediaQuery } from "svelte/reactivity";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";

  import NodeAppTile from "#lib/components/dashboard/NodeAppTile.svelte";
  import NodeMessageLine from "#lib/components/dashboard/NodeMessageLine.svelte";
  import NodeRow from "#lib/components/dashboard/NodeRow.svelte";
  import PeoplePanel from "#lib/components/dashboard/PeoplePanel.svelte";
  import ServerIdentity from "#lib/components/ui/ServerIdentity.svelte";
  import {
    groupNodesByDeployment,
    serviceDisplayName,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";
  import {
    dashboardAppView,
    type DashboardAppView,
  } from "#lib/stores/dashboardPreset.svelte.js";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";
  import type {
    DeviceEntry,
    PersonEntry,
    SectionState,
  } from "#lib/dashboard/people.js";

  interface Props {
    nodes: NodeView[];
    deploymentName: (deploymentId: string) => string;
    nodeHref: (node: NodeView) => string;
    onOpenService: (serviceId: string) => void;
    people: SectionState<PersonEntry>;
    devices: SectionState<DeviceEntry>;
    canonicalInventoryUnavailable?: boolean;
    /** What one Node has to say; shown as its fixed status line. */
    nodeMessages?: (node: NodeView) => NodeMessage[];
    /** The details of one Node message; they open as an overlay on click. */
    nodeMessageDetails?: Snippet<[NodeView, NodeMessage]>;
    /** Node-scoped controls; opened from the Node's actions menu. */
    nodeActions?: Snippet<[NodeView]>;
    /** Messages about the list itself, shown in the status line below it. */
    listMessages?: NodeMessage[];
    listMessageDetails?: Snippet<[NodeMessage]>;
  }

  let {
    nodes,
    deploymentName,
    nodeHref,
    onOpenService,
    people,
    devices,
    canonicalInventoryUnavailable = false,
    nodeMessages,
    nodeMessageDetails,
    nodeActions,
    listMessages = [],
    listMessageDetails,
  }: Props = $props();

  // Below the shell's phone breakpoint (48rem) the page head (title, add
  // server) sits in the top bar, so the cards start at the top; the list's
  // heading line is head too and stays for screen readers, its "All
  // services" link follows the cards. The cards and the devices column are
  // the same as on the desktop, in one column.
  const wide = new MediaQuery("min-width: 48rem");
  const groups = $derived(groupNodesByDeployment(nodes, deploymentName));
  // With a single server the Dashboard is the desktop app launcher: its card
  // lists every app instead of folding the rest into an overflow overlay.
  const tileRows = $derived(nodes.length === 1 ? Infinity : undefined);
  // Several servers on a wide screen may list every app at once instead of
  // per server; a single-server homelab already lists every app.
  const canSwitchView = $derived(wide.current && nodes.length > 1);
  const view = $derived<DashboardAppView>(
    canSwitchView ? dashboardAppView.current : "servers",
  );
  const viewItems = $derived([
    { value: "servers", label: tr("ui.completeDashboard.viewServers") },
    { value: "apps", label: tr("ui.completeDashboard.viewApps") },
  ]);
  const allApps = $derived(
    view === "apps"
      ? nodes
          .flatMap((node) => node.apps.map((service) => ({ node, service })))
          .sort((left, right) =>
            serviceDisplayName(left.service).localeCompare(
              serviceDisplayName(right.service),
              undefined,
              { sensitivity: "base" },
            ),
          )
      : [],
  );
  // Without the server cards their status lines join the list's own line.
  // Per-Node ids repeat across Nodes (`rollout`, `precheck`), so each is keyed
  // by its Node and resolves back to that Node's details.
  const nodeListMessages = $derived.by(() => {
    const byId = new Map<string, { node: NodeView; message: NodeMessage }>();
    if (view !== "apps" || !nodeMessages) return byId;
    for (const node of nodes) {
      for (const message of nodeMessages(node)) {
        byId.set(`${node.key}:${message.id}`, { node, message });
      }
    }
    return byId;
  });
  const allListMessages = $derived<NodeMessage[]>([
    ...(canonicalInventoryUnavailable
      ? [
          {
            id: "inventory-unavailable",
            kind: "inventory-unavailable",
            tone: "warning" as const,
            summary: tr("ui.dashboard.inventoryUnavailable"),
          },
        ]
      : []),
    ...listMessages,
    ...[...nodeListMessages].map(([id, { node, message }]) => ({
      ...message,
      id,
      summary: `${node.name}: ${message.summary}`,
    })),
  ]);
</script>

{#snippet listDetails(message: NodeMessage)}
  {@const fromNode = nodeListMessages.get(message.id)}
  {#if message.kind === "inventory-unavailable"}
    <p class="text-sm text-foreground/90" data-testid="dashboard-inventory-unavailable">
      {tr("ui.dashboard.inventoryUnavailable")}
    </p>
  {:else if fromNode}
    {@render nodeMessageDetails?.(fromNode.node, fromNode.message)}
  {:else}
    {@render listMessageDetails?.(message)}
  {/if}
{/snippet}

<!-- One surface: servers with their apps on the left, devices and people on the
     right. The desktop host bounds the page, so on a wide screen this surface
     is the one scroller (its left padding reaches into the page gutter so a
     federation bundle can sit there without pushing any line); narrow screens
     flow with the page. -->
<div
  class="flex flex-1 flex-col gap-3 lg:min-h-0 lg:overflow-y-auto -ms-3.5 ps-3.5 lg:pe-1 md:-ms-[22px] md:ps-[22px]"
  data-testid="dashboard-complete"
>
  <div
    class="grid gap-x-10 gap-y-8 lg:grid-cols-[minmax(0,2fr)_minmax(0,1fr)] lg:items-start"
  >
    <section
      class="flex min-w-0 flex-col gap-3"
      aria-labelledby="dashboard-nodes-title"
      data-testid="server-inventory-panel"
    >
      <div
        class="flex flex-wrap items-center justify-between gap-2 {wide.current
          ? ''
          : 'sr-only'}"
      >
        <h2
          id="dashboard-nodes-title"
          class="text-base font-semibold text-foreground"
        >
          {tr("ui.completeDashboard.nodesApps")}
        </h2>
        {#if wide.current}
          <div class="flex min-w-0 items-center gap-3">
            {#if canSwitchView}
              <div data-testid="dashboard-app-view">
                <SegmentedControl
                  items={viewItems}
                  value={view}
                  label={tr("ui.completeDashboard.viewLabel")}
                  onchange={(next) =>
                    dashboardAppView.set(next === "apps" ? "apps" : "servers")}
                />
              </div>
            {/if}
            <a class="text-sm text-primary hover:underline" href="/services"
              >{tr("ui.completeDashboard.allServices")}</a
            >
          </div>
        {/if}
      </div>

      <div class="relative flex flex-col" data-testid="dashboard-node-list">
        {#if nodes.length === 0}
          <p class="text-sm text-muted-foreground">
            {tr("ui.dashboard.noNodes")}
          </p>
        {/if}

        {#if view === "apps"}
          <section
            class="flex shrink-0 flex-col gap-2"
            data-testid="dashboard-all-apps"
          >
            <ul
              class="flex flex-wrap items-center gap-x-5 gap-y-1 border-b border-border/60 pb-2"
              aria-label={tr("ui.completeDashboard.nodesApps")}
            >
              {#each nodes as node (node.key)}
                <li
                  class="relative inline-flex max-w-full min-w-0 items-center"
                  data-testid="dashboard-server-chip"
                  data-node-id={node.nodeId}
                >
                  <ServerIdentity
                    size="sm"
                    status="lamp"
                    stretch
                    name={node.name}
                    href={nodeHref(node)}
                    axes={node.axes}
                    testId="dashboard-server-chip"
                  />
                </li>
              {/each}
            </ul>
            {#if allApps.length === 0}
              <p class="py-3 text-sm text-muted-foreground">
                {tr("ui.node.noApps")}
              </p>
            {:else}
              <div
                class="grid grid-cols-[repeat(auto-fill,minmax(15rem,1fr))] gap-x-6"
              >
                {#each allApps as entry (`${entry.node.key}:${entry.service.id}`)}
                  <NodeAppTile
                    node={entry.node}
                    service={entry.service}
                    captionPlacement
                    {onOpenService}
                  />
                {/each}
              </div>
            {/if}
          </section>
        {:else}
          {#each groups as group (group.key)}
            <div
              class="relative flex shrink-0 flex-col gap-4 pb-4"
              data-testid="node-group"
            >
              {#if group.federated}
                <!-- A federated deployment: its Nodes stay together, bundled by
                     a thin line in the left gutter carrying the deployment's
                     name. Peripheral context only: it never indents a line. -->
                <div
                  class="federation-bundle absolute inset-y-0 -start-3.5 flex w-3.5 flex-col items-center gap-1.5 py-1.5 md:-start-[22px] md:w-[22px]"
                  data-testid="federation-bundle"
                >
                  <span class="w-0.5 flex-1 rounded-sm"></span>
                  <span
                    class="federation-label font-mono text-[10px] tracking-[0.12em] uppercase"
                    >{group.label}</span
                  >
                  <span class="w-0.5 flex-1 rounded-sm"></span>
                </div>
              {/if}
              {#each group.nodes as node (node.key)}
                <NodeRow
                  {node}
                  detailsHref={nodeHref(node)}
                  {onOpenService}
                  messages={nodeMessages?.(node) ?? []}
                  {tileRows}
                >
                  {#snippet messageDetails(message)}
                    {@render nodeMessageDetails?.(node, message)}
                  {/snippet}
                  {#snippet actions()}
                    {@render nodeActions?.(node)}
                  {/snippet}
                </NodeRow>
              {/each}
            </div>
          {/each}
        {/if}
      </div>

      {#if !wide.current}
        <a
          class="inline-flex min-h-11 shrink-0 items-center self-start text-sm text-primary hover:underline"
          href="/services"
          data-testid="dashboard-all-services">{tr("ui.completeDashboard.allServices")}</a
        >
      {/if}

      <!-- Messages about the list itself stay as one line at the bottom edge
           of the scrolling surface, where there is room anyway. -->
      {#if allListMessages.length > 0}
        <NodeMessageLine
          class="sticky bottom-1 z-10 rounded-lg border bg-card shadow-md"
          messages={allListMessages}
          details={listDetails}
          label={tr("ui.nodeMessage.listPanel")}
        />
      {/if}
    </section>

    <div class="flex min-w-0" data-testid="dashboard-device-list">
      <PeoplePanel {people} {devices} />
    </div>
  </div>
</div>

<style>
  /* Federation is a relation, not a status, so it gets its own hue instead
     of borrowing a semantic token that already means something. */
  .federation-bundle {
    --federation: oklch(0.66 0.17 290);
  }
  .federation-bundle span:not(.federation-label) {
    background: var(--federation);
  }
  .federation-label {
    writing-mode: vertical-rl;
    transform: rotate(180deg);
    color: color-mix(in oklab, var(--federation) 70%, var(--color-foreground));
    text-decoration: none;
  }
</style>
