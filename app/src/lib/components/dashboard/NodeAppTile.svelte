<!-- One app tile of a server: its card with the members and quick actions of
     that server. Shared by the server cards and the all-apps launcher. -->
<script lang="ts">
  import ApplicationCard from "#lib/components/dashboard/ApplicationCard.svelte";
  import type { CanonicalService } from "#lib/api/services.js";
  import {
    offeringPlacement,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";
  import { appQuickActions } from "#lib/services/app-quick-actions.svelte.js";

  interface Props {
    node: NodeView;
    service: CanonicalService;
    onOpenService: (serviceId: string) => void;
  }

  let { node, service, onOpenService }: Props = $props();

  const quick = appQuickActions();
  const members = $derived(node.members[service.id] ?? [service]);
</script>

<ApplicationCard
  {service}
  {members}
  testId="node-app-tile"
  placement={offeringPlacement(node.canonical?.offering)}
  actions={quick?.actionsFor(members) ?? []}
  onDetails={() => onOpenService(service.id)}
/>
