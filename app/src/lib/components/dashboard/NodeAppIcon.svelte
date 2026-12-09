<!-- One app of a server in the compact launcher grid: the app icon opens the
     application (its details when it has no address), the name below opens
     its details. A server card switches to this grid once its apps would need
     more than two rows of full tiles. -->
<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import ApplicationCard from "#lib/components/dashboard/ApplicationCard.svelte";
  import type { CanonicalService } from "#lib/api/services.js";
  import {
    offeringPlacement,
    serviceDisplayName,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";

  interface Props {
    node: NodeView;
    service: CanonicalService;
    onOpenService: (serviceId: string) => void;
  }

  let { node, service, onOpenService }: Props = $props();

  const members = $derived(node.members[service.id] ?? [service]);
  const name = $derived(serviceDisplayName(service));
</script>

<div class="app-icon flex min-w-0 flex-col items-center gap-1 rounded-lg px-1 pt-1.5 pb-1">
  <ApplicationCard
    {service}
    {members}
    size="s"
    testId="node-app-tile"
    placement={offeringPlacement(node.canonical?.offering)}
    onDetails={() => onOpenService(service.id)}
  />
  <button
    type="button"
    class="w-full truncate rounded px-0.5 text-center text-[11px] leading-tight font-medium text-foreground/85 hover:text-foreground focus-visible:outline-2 focus-visible:outline-primary"
    title={tr("ui.nodeRow.appDetails", { app: name })}
    data-testid="node-app-icon-name"
    onclick={() => onOpenService(service.id)}
  >
    {name}
  </button>
</div>

<style>
  .app-icon {
    --kf-app-mark-size: 2.5rem;
    transition: background-color 120ms ease;
  }
  .app-icon:hover {
    background: color-mix(in oklab, var(--color-muted) 55%, transparent);
  }
</style>
