<script lang="ts">
  import Modal from "#lib/components/Modal.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr, trParts } from "#lib/i18n.svelte.js";
  import {
    modernDoneBody,
    modernRoleLabel,
    modernStepLabel,
    modernTeardownSteps,
  } from "./deletion-helpers.js";
  import type { DeploymentsController } from "./deployments-controller.svelte.js";

  let { controller }: { controller: DeploymentsController } = $props();
</script>

{#if controller.deleteCandidate}
  <Modal
    title={controller.modernJobState === "completed"
      ? tr("settings.homelabRemoved", { name: controller.deleteCandidate.name })
      : controller.modernJobState === "failed"
        ? tr("ui.settings.modernDelete.failedTitle", {
            name: controller.deleteCandidate.name,
          })
        : controller.modernJobState === "running"
          ? tr("ui.settings.modernDelete.runningTitle", {
              name: controller.deleteCandidate.name,
            })
          : tr("ui.settings.deleteNamed", {
              name: controller.deleteCandidate.name,
            })}
    description={controller.modernJobState === "completed"
      ? modernDoneBody(controller.modernTeardown)
      : controller.deleteDescription(controller.deleteCandidate)}
    onClose={controller.cancelDelete}
    maxWidth="md"
    role="alertdialog"
    tone={controller.modernJobState === "completed" ? "default" : "danger"}
    testId="settings-delete-deployment-modal"
  >
    {#if !controller.deleteCandidate.legacy && (controller.modernJobState === null || controller.modernJobState === "failed")}
      <div
        class="mb-4 rounded-lg border border-border bg-muted/40 p-3 text-sm"
        data-testid="settings-delete-home-assistant-copies"
      >
        <p
          id="settings-delete-home-assistant-copies-notice"
          class="text-muted-foreground"
        >
          {tr("ui.settings.deleteBody.homeAssistantCopies")}
          <a class="text-primary hover:underline" href="/services/existing"
            >{tr("ui.homeAssistantConnections.copies.settingsLink")}</a
          >
        </p>
        <label
          class="mt-3 flex cursor-pointer items-start gap-2 text-foreground"
          for="settings-delete-home-assistant-copies-ack"
        >
          <input
            id="settings-delete-home-assistant-copies-ack"
            type="checkbox"
            class="mt-0.5"
            data-testid="settings-delete-home-assistant-copies-ack"
            aria-describedby="settings-delete-home-assistant-copies-notice"
            checked={controller.copiesWarningAcknowledged}
            onchange={(event) =>
              controller.setCopiesWarningAcknowledged(
                event.currentTarget.checked,
              )}
            disabled={controller.deletingDeployment}
          />
          <span>
            {tr("ui.settings.deleteBody.homeAssistantCopiesAck", {
              name: controller.deleteCandidate.name,
            })}
          </span>
        </label>
      </div>
    {/if}

    {#if controller.modernJobState === null}
      <label
        class="mb-1 block text-sm text-muted-foreground"
        for="settings-delete-deployment-name"
      >
        {trParts("ui.settings.typeToConfirm")[0]}<span
          class="font-medium text-foreground"
          >{controller.deleteCandidate.name}</span
        >{trParts("ui.settings.typeToConfirm")[1]}
      </label>
      <input
        id="settings-delete-deployment-name"
        class="mb-4 w-full rounded-lg border border-border bg-input px-3 py-2 text-foreground"
        data-testid="settings-delete-deployment-input"
        bind:value={controller.deleteConfirmName}
        autocomplete="off"
        data-autofocus
      />
    {/if}

    {#if controller.modernJobState === "running" && controller.modernWaiting}
      <p
        class="mb-3 text-sm text-muted-foreground"
        data-testid="settings-delete-modern-waiting"
      >
        {tr("ui.settings.modernDelete.waiting")}
      </p>
    {/if}

    {#if controller.modernTeardown.length > 0}
      <div
        class="mb-4 rounded-lg border border-border bg-muted/40 p-3"
        data-testid="settings-delete-modern-servers"
      >
        <p class="text-sm font-medium text-foreground">
          {tr("ui.settings.modernDelete.heading")}
        </p>
        {#each controller.modernTeardown as server (server.role)}
          <div class="mt-3" data-testid={`settings-delete-modern-${server.role}`}>
            <p class="text-sm font-medium text-foreground">
              {modernRoleLabel(server.role)}
            </p>
            <dl
              class="mt-1 grid grid-cols-[minmax(0,1fr)_auto] gap-x-3 gap-y-1 text-sm"
            >
              {#each modernTeardownSteps(server) as step (step.id)}
                <dt class="text-muted-foreground">{step.label}</dt>
                <dd
                  class="text-end {step.state === 'removed'
                    ? 'text-success'
                    : step.state === 'failed'
                      ? 'text-destructive'
                      : step.state === 'gone' || step.state === 'not_bound'
                        ? 'text-warning'
                        : 'text-muted-foreground'}"
                  data-state={step.state}
                >
                  {modernStepLabel(step.state, controller.modernJobState)}
                </dd>
              {/each}
            </dl>
          </div>
        {/each}
      </div>
    {/if}

    {#if controller.modernJobState === "completed" && controller.modernAddressKept}
      <p
        class="mb-4 text-sm text-muted-foreground"
        data-testid="settings-delete-address-kept"
      >
        {tr("ui.settings.serverDetachedAddressKept")}
      </p>
    {/if}

    {#if controller.offlineServers.length > 0}
      <div
        class="mb-4 rounded-lg border border-border bg-muted/40 p-3"
        data-testid="settings-delete-offline-servers"
      >
        <p class="text-sm font-medium text-foreground">
          {controller.detachedHome
            ? tr("ui.settings.serverDetachedTitle")
            : tr("ui.settings.serverGoneTitle")}
        </p>
        {#if !controller.detachedHome}
          <p class="mt-1 text-sm text-muted-foreground">
            {tr("ui.settings.serverGoneBody", {
              servers: controller.offlineServers
                .map((server) => server.name)
                .join(", "),
            })}
          </p>
        {/if}
        {#if controller.keptAddress.kept}
          <p
            class="mt-1 text-sm text-muted-foreground"
            data-testid="settings-delete-address-kept"
          >
            {tr("ui.settings.serverDetachedAddressKept")}
          </p>
          {#if controller.keptAddress.releasable}
            <label class="mt-3 flex items-start gap-2 text-sm text-foreground">
              <input
                type="checkbox"
                class="mt-0.5"
                data-testid="settings-delete-release-address"
                bind:checked={controller.releaseAddress}
                disabled={controller.deletingDeployment}
              />
              <span>
                {tr("ui.settings.serverDetachedReleaseAddress")}
                <span class="block text-muted-foreground">
                  {tr("ui.settings.serverDetachedReleaseAddressHint")}
                </span>
              </span>
            </label>
          {/if}
        {/if}
      </div>
    {/if}

    {#if controller.deleteError}
      <ErrorCallout message={controller.deleteError} />
    {/if}

    {#snippet footer()}
      <Button
        variant="secondary"
        testId="settings-delete-deployment-close"
        onclick={controller.cancelDelete}
        disabled={controller.deletingDeployment}
      >
        {controller.modernJobState === null
          ? tr("ui.importExportModal.cancel")
          : tr("ui.common.close")}
      </Button>
      {#if controller.modernJobState !== "completed"}
        <Button
          variant="destructive"
          testId="settings-delete-deployment-confirm"
          onclick={controller.confirmDelete}
          disabled={controller.deletingDeployment ||
            controller.modernJobState === "running" ||
            !controller.deleteConfirmed}
        >
          {controller.deletingDeployment ||
          controller.modernJobState === "running"
            ? tr("ui.settings.deleting")
            : controller.offlineServers.length > 0 && !controller.detachedHome
              ? tr("ui.settings.removeWithoutServer")
              : controller.modernJobState === "failed"
                ? tr("common.retry")
                : tr("settings.remove")}
        </Button>
      {/if}
    {/snippet}
  </Modal>
{/if}
