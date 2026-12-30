<script lang="ts">
  import { onMount } from "svelte";
  import { goto } from "$app/navigation";
  import { ArrowLeft } from "@lucide/svelte";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import {
    fetchBlueprintGallery,
    type BlueprintGalleryView,
  } from "#lib/api/blueprint.js";
  import { listCanonicalServers } from "#lib/api/registry.js";
  import { listKitDeployments } from "#lib/api/stacks/deploy.js";
  import Button from "#lib/components/ui/Button.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import BlueprintGallery, {
    type GalleryTargetOption,
  } from "#lib/components/wizard/blueprint/BlueprintGallery.svelte";
  import {
    wizardConfigFromHandoff,
    type ApprovedBlueprintHandoff,
  } from "#lib/components/wizard/blueprint/gallery-model.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { creationHref } from "#lib/server-links.js";
  import { saveWizardDraft } from "#lib/wizard/draft-storage.js";

  let loading = $state(true);
  let gallery = $state<BlueprintGalleryView>({
    available: false,
    reason: "gallery_unavailable",
    entries: [],
    profiles: [],
  });
  let targets = $state<GalleryTargetOption[]>([]);

  onMount(() => {
    const controller = new AbortController();
    void (async () => {
      try {
        const [galleryData, stacks, servers] = await Promise.all([
          fetchBlueprintGallery(controller.signal).catch(
            (): BlueprintGalleryView => ({
              available: false,
              reason: "gallery_unavailable",
              entries: [],
              profiles: [],
            }),
          ),
          listKitDeployments().catch(() => []),
          listCanonicalServers().catch(() => []),
        ]);
        gallery = galleryData;
        const options: GalleryTargetOption[] = [];
        for (const stack of stacks) {
          options.push({
            id: `stack:${stack.id}`,
            label: stack.name || stack.id,
            target: { stack_id: stack.id },
          });
        }
        for (const server of servers) {
          if (!server.kit_deployment_id) {
            options.push({
              id: `server:${server.id}`,
              label: server.name || server.id,
              target: { server_id: server.id },
            });
          }
        }
        targets = options;
      } finally {
        loading = false;
      }
    })();
    return () => controller.abort();
  });

  async function handleHandoff(handoff: ApprovedBlueprintHandoff) {
    const session = crypto.randomUUID();
    await saveWizardDraft(`blueprint-handoff-${session}`, "stack", {
      step: "goals",
      furthest: "goals",
      config: wizardConfigFromHandoff(handoff),
    });
    const params = new URLSearchParams({
      "blueprint-handoff": session,
      "blueprint-name": handoff.sourceLabel,
    });
    await goto(`/stacks/new?${params.toString()}`);
  }
</script>

<svelte:head>
  <title>{tr("wizard.blueprint.gallery.title")}</title>
</svelte:head>

<div class="mx-auto max-w-6xl space-y-6 p-4 md:p-6" data-testid="configurations-page">
  <PageHeader title={tr("wizard.blueprint.gallery.title")}>
    {#snippet actions()}
      <Button
        variant="secondary"
        onclick={() => goto(creationHref("start"))}
      >
        <ArrowLeft size={15} aria-hidden="true" />
        {tr("wizard.blueprint.gallery.backToWizard")}
      </Button>
    {/snippet}
  </PageHeader>
  <p class="max-w-3xl text-sm text-muted-foreground">
    {tr("wizard.blueprint.gallery.subtitle")}
  </p>

  {#if loading}
    <LoadingNote label={tr("wizard.blueprint.checking")} />
  {:else}
    <BlueprintGallery {gallery} {targets} onhandoff={handleHandoff} />
  {/if}
</div>
