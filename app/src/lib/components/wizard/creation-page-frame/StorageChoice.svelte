<script lang="ts">
  import Button from "#lib/components/ui/Button.svelte";
  import type { CreationFrame } from "#lib/creation/frame.svelte.js";
  import type { StorageHold } from "#lib/creation/frame/storage.js";
  import { formatNumber, tr } from "#lib/i18n.svelte.js";

  let {
    frame,
    hold,
    onOpenServerStep,
  }: {
    frame: CreationFrame;
    hold: StorageHold;
    onOpenServerStep: () => void;
  } = $props();

  let saving = $state(false);
  let failed = $state(false);
  async function save() {
    saving = true;
    failed = false;
    try {
      failed = !(await frame.saveStorageDraft());
    } catch {
      failed = true;
    } finally {
      saving = false;
    }
  }
</script>

<section
  data-kx="plate"
  class="my-4 space-y-3 p-4 text-sm"
  aria-label={tr("wizard.server.fit.reason.storage")}
>
  <p role="status" class="font-medium">{tr(`wizard.storage.${hold.reason}`)}</p>
  {#if hold.reason !== "checking"}
    {#if hold.draft && frame.options.draftKey}
      <Button variant="primary" disabled={saving} onclick={save}
        >{tr("wizard.storage.save")}</Button
      >
      <p role="status">
        {frame.storageDraftSaved ? tr("wizard.storage.saved") : ""}
      </p>
      {#if failed}<p role="alert">{tr("wizard.storage.failed")}</p>{/if}
    {/if}
    <p>{tr("wizard.storage.alternatives")}</p>
    <div class="flex flex-wrap gap-2">
      {#if frame.current !== "server" && !frame.process.inactive.server}
        <Button onclick={onOpenServerStep}
          >{tr("wizard.server.choice.change")}</Button
        >
      {/if}
      <Button onclick={frame.recheckServerFit}
        >{tr("wizard.server.fit.recovery.refreshInventory")}</Button
      >
    </div>
    {#if hold.amounts}
      <details>
        <summary class="cursor-pointer py-2 focus-visible:ring-2"
          >{tr("wizard.error.technicalDetails")}</summary
        >
        <p>
          {tr("wizard.server.fit.amounts", {
            required: formatNumber(hold.amounts.required, {
              maximumFractionDigits: 2,
            }),
            available: formatNumber(hold.amounts.available, {
              maximumFractionDigits: 2,
            }),
            unit: hold.amounts.unit,
          })}
        </p>
      </details>
    {/if}
  {/if}
</section>
