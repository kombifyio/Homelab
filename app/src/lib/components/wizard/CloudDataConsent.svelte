<!--
  Consent to keep an app's data on the cloud server the recommended
  distribution places it on (Modern Homelab). One switch per such app, off by
  default; left off, the app goes to the home server when the person confirms.
-->
<script lang="ts">
  import Switch from "#lib/components/ui/Switch.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import type { CloudDataPlacement } from "#lib/wizard/cloud-data-consent.js";

  let {
    placements,
    consent,
    onchange,
  }: {
    placements: CloudDataPlacement[];
    /** Per placement key: whether the person keeps the data there. */
    consent: Record<string, boolean>;
    onchange: (key: string, keep: boolean) => void;
  } = $props();
</script>

{#if placements.length > 0}
  <section class="cloud-data" data-testid="cloud-data-consent">
    {#each placements as placement (placement.key)}
      {@const id = `cloud-data-${placement.workload}`}
      <div class="cloud-data-row">
        <label for={id}
          >{tr("placement.cloudData.consent", {
            app: placement.app,
            server: placement.server,
          })}</label
        >
        <Switch
          {id}
          testId={`cloud-data-consent-${placement.workload}`}
          checked={consent[placement.key] === true}
          onchange={(next) => onchange(placement.key, next)}
          onText={tr("switch.on")}
          offText={tr("switch.off")}
        />
      </div>
    {/each}
  </section>
{/if}

<style>
  .cloud-data {
    display: grid;
    gap: 10px;
    padding-top: 20px;
    border-top: 1px solid var(--border);
  }
  .cloud-data-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 6px 16px;
  }
  .cloud-data-row label {
    font-size: 14px;
    font-weight: 560;
  }
</style>
