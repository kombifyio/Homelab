<!-- One app of a server: the package ApplicationCard as a plain line of the
     server's list (no box of its own; the list's hairlines separate it) with
     the members and quick actions of that server. Shared by the server lists
     and the all-apps launcher. The card is captioned only when it is the
     exception: not in the homelab yet, or running somewhere other than the
     server's own place. "In your homelab" is the rule, so it stays unsaid. -->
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
    /** Name where the app runs even when it is where its server is (the all-apps list). */
    captionPlacement?: boolean;
  }

  let { node, service, onOpenService, captionPlacement = false }: Props =
    $props();

  const quick = appQuickActions();
  const members = $derived(node.members[service.id] ?? [service]);
  const own = $derived(offeringPlacement(node.canonical?.offering));
  const reported = $derived(
    members.map((member) => member.placement_class).find(Boolean),
  );
  // Where the app runs is only news when it is not where its server is.
  const atServer = $derived(!captionPlacement && (!reported || reported === own));
</script>

<div
  class="app-line border-b border-border/50"
  class:at-server={atServer}
  data-testid="node-app-line"
>
  <ApplicationCard
    {service}
    {members}
    testId="node-app-tile"
    placement={offeringPlacement(node.canonical?.offering)}
    actions={quick?.actionsFor(members) ?? []}
    onDetails={() => onOpenService(service.id)}
  />
</div>

<style>
  /* The package card shell reads these tokens: here it carries no fill, edge,
     wash or shadow, so the app is a line on the surface and not a plate. */
  .app-line {
    --kf-card-bg: transparent;
    --kf-card-border-color: transparent;
    --kf-card-wash: none;
    --kf-card-shadow: none;
    --kf-card-rail-width: 0px;
    --kf-card-radius: 0.5rem;
  }
  /* "In your homelab" is the rule and stays unsaid; so does a place that is
     simply the server's own. Only a card that is not stacked, or runs
     somewhere else, keeps its caption. */
  .app-line :global(.kf-app[data-management="stacked"] .kf-app-tags > :not([data-placement])),
  .app-line :global(.kf-app[data-management="stacked"] .kf-app-tags > [data-placement="local"]),
  .app-line.at-server :global(.kf-app[data-management="stacked"] .kf-app-tags) {
    display: none;
  }
</style>
