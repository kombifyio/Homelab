<script lang="ts">
  import { listCanonicalServices } from "#lib/api/services.js";
  import {
    applicationOpenUrl,
    foldApplications,
    serviceDisplayName,
  } from "#lib/dashboard/homelab-model.js";
  import { tr } from "#lib/i18n.svelte.js";

  let { stackId, serverId }: { stackId: string; serverId: string } = $props();
  let open = $state(false);

  // The drive endpoint has no import operation. Open the photo app on this
  // server so its own uploader handles the selected files and authentication.
  async function photoApps(stack: string, server: string) {
    const services = await listCanonicalServices(stack);
    const { apps, members } = foldApplications(
      services.filter(
        (service) =>
          service.server_id === server && service.kit_deployment_id === stack,
      ),
    );
    return apps.flatMap((app) => {
      const group = members[app.id];
      if (
        !group ||
        !group.some(
          (item) =>
            item.catalog?.id === "immich" || item.application_key === "immich",
        )
      )
        return [];
      const url = applicationOpenUrl(group);
      return url ? [{ name: serviceDisplayName(app), url }] : [];
    });
  }
</script>

<details class="mt-3 text-sm" bind:open>
  <summary class="cursor-pointer py-2 font-medium focus-visible:ring-2"
    >{tr("drives.guide.import")}</summary
  >
  {#if open}
    <p>{tr("drives.guide.importHow")}</p>
    {#await photoApps(stackId, serverId)}
      <p role="status">{tr("common.loading")}</p>
    {:then apps}
      {#each apps as app}
        <a
          class="inline-block py-2 underline focus-visible:ring-2"
          href={app.url}
          target="_blank"
          rel="noopener noreferrer"
          >{tr("drives.guide.open", { app: app.name })}</a
        >
      {:else}
        <p role="status">{tr("drives.guide.noApp")}</p>
      {/each}
    {:catch}
      <p role="alert">{tr("drives.loadFailed")}</p>
    {/await}
  {/if}
</details>
