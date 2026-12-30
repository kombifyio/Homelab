<script lang="ts">
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import { stateLabel, tr } from "#lib/i18n.svelte.js";
  import { SettingsRow, SettingsSection } from "@kombiverselabs/ui/settings";
  import type { Component } from "svelte";
  import { isBeingRemoved } from "./deletion-helpers.js";
  import type { DeploymentsController } from "./deployments-controller.svelte.js";
  import SettingsRetainedCopies from "./SettingsRetainedCopies.svelte";

  let {
    controller,
    loadHomelabSettings,
  }: {
    controller: DeploymentsController;
    loadHomelabSettings: () => Promise<{ default: Component }>;
  } = $props();
</script>

<SettingsSection id="homelab-settings" title={tr("wizard.settings.title")}>
  <LazyView load={loadHomelabSettings} />
</SettingsSection>

<SettingsSection id="homelab-transfer" title={tr("ui.common.importExport")}>
  <div data-testid="stack-transfer-settings">
    {#each controller.deployments as deployment (deployment.id)}
      <SettingsRow label={deployment.name}>
        <Button
          variant="secondary"
          testId="stack-export-button"
          onclick={() =>
            controller.openTransfer({
              mode: "export",
              deploymentId: deployment.id,
            })}
        >
          {tr("ui.homelab.export")}
        </Button>
      </SettingsRow>
    {/each}
    <SettingsRow label={tr("ui.homelab.importSpec")}>
      <Button
        variant="secondary"
        testId="stack-import-button"
        onclick={() => controller.openTransfer({ mode: "import" })}
      >
        {tr("ui.importExportModal.import")}
      </Button>
    </SettingsRow>
  </div>
</SettingsSection>

{#key controller.listedDeployments.length}
  <SettingsRetainedCopies />
{/key}

{#if controller.deploymentsLoading || controller.deploymentsError || controller.listedDeployments.length > 0}
  <SettingsSection
    id="danger-zone"
    title={tr("ui.settings.dangerZone")}
    tone="danger"
  >
    <div data-testid="settings-delete-deployment-card">
      {#if controller.deploymentsLoading}
        <p class="text-sm text-muted-foreground">
          {tr("ui.settings.loadingDeployments")}
        </p>
      {:else if controller.deploymentsError}
        <ErrorCallout
          message={controller.deploymentsError}
          onRetry={() => void controller.loadDeployments()}
        />
      {:else}
        {#each controller.listedDeployments as deployment (deployment.id)}
          <SettingsRow
            label={deployment.name}
            description={isBeingRemoved(deployment)
              ? tr("ui.settings.removingDeployment")
              : stateLabel(deployment.state || deployment.status || "unknown")}
          >
            <Button
              variant="destructive"
              testId="settings-delete-deployment-button"
              onclick={() => controller.openDeleteConfirm(deployment)}
              disabled={deployment.demo_anchor ||
                controller.deletingDeployment ||
                isBeingRemoved(deployment)}
              ariaLabel={deployment.demo_anchor
                ? tr("ui.settings.theDemoDeploymentIsProtected")
                : tr("ui.settings.deleteThisDeployment")}
            >
              {tr("settings.remove")}
            </Button>
          </SettingsRow>
        {/each}
      {/if}
    </div>
  </SettingsSection>
{/if}
