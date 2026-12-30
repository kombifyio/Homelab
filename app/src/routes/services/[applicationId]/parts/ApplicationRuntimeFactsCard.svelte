<script lang="ts">
  import type { ServiceRegistryPayload } from "#lib/api/registry.js";
  import type { ServiceApplication } from "#lib/api/services.js";
  import { appLogoKey } from "#lib/app-logo-overrides.svelte.js";
  import AppLogoControl from "#lib/components/dashboard/AppLogoControl.svelte";
  import { stateLabel, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import type { applicationOwnership } from "#lib/services/application-card.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import {
    checkApplicationSetup,
    setupComponent,
    setupSettingNames,
    type SetupStep,
  } from "#lib/services/application-setup.js";
  import { KfCardShell } from "@kombiverselabs/ui/card";
  import type { ServicePlacement } from "@kombiverselabs/ui/service";
  import { Server } from "@lucide/svelte";
  import { when } from "./detail-helpers.js";

  interface Props {
    application: ServiceApplication;
    server?: ServiceRegistryPayload["servers"][number];
    stack?: ServiceRegistryPayload["kit_deployments"][number];
    placement: ServicePlacement;
    ownership: ReturnType<typeof applicationOwnership>;
    onReload: () => Promise<void>;
  }

  let { application, server, stack, placement, ownership, onReload }: Props =
    $props();

  let setupStep = $state<SetupStep>(null);
  let setupError = $state<string | null>(null);

  async function checkSetup() {
    setupError = null;
    setupError = await checkApplicationSetup(application, (step) => {
      setupStep = step;
    });
    await onReload();
  }

  const setup = $derived.by(() => {
    if (!application.setup) return undefined;
    const names = (...states: string[]) =>
      setupSettingNames(application.setup!, states);
    return {
      done: names("set", "current"),
      kept: names("kept"),
      unmatched: names("no-source"),
      unfinished: names("planned"),
      complete: application.setup.complete,
    };
  });
</script>

<KfCardShell
  tag="section"
  accent="muted"
  class="h-fit p-4"
  role="complementary"
  aria-labelledby="facts-title"
>
  <div class="flex items-center gap-2">
    <Server class="h-4 w-4 text-primary" />
    <h2 id="facts-title" class="text-base font-semibold">
      {tr("ui.servicesApplicationId.runtimeAssignment")}
    </h2>
  </div>
  <dl class="mt-4 space-y-3 text-sm">
    <div>
      <dt class="text-muted-foreground">
        {tr("ui.servicesApplicationId.server")}
      </dt>
      <dd class="break-all">
        {server?.name || application.server_id}
        {#if server?.hostname && server.hostname !== server.name}
          <span class="block font-mono text-xs text-muted-foreground"
            >{server.hostname}</span
          >
        {/if}
      </dd>
    </div>
    <div>
      <dt class="text-muted-foreground">
        {tr("ui.serviceDetail.facts.stack")}
      </dt>
      <dd class="break-all">
        {stack?.name || application.kit_deployment_id}
      </dd>
    </div>
    <div>
      <dt class="text-muted-foreground">
        {tr("ui.serviceDetail.facts.placement")}
      </dt>
      <dd>
        {tr(
          (
            {
              cloud: "ui.services.placement.cloud",
              local: "ui.services.placement.local",
              managed: "ui.services.placement.managed",
              serverless: "ui.services.placement.managed",
              unknown: "ui.services.placement.unknown",
            } satisfies Record<ServicePlacement, MessageKey>
          )[placement],
        )}
      </dd>
    </div>
    <div>
      <dt class="text-muted-foreground">
        {tr("ui.servicesApplicationId.management")}
      </dt>
      <dd>
        {ownership === "managed"
          ? tr("ui.services.stacked")
          : ownership === "observed"
            ? tr("ui.services.unstacked")
            : ownership === "mixed"
              ? tr("ui.serviceCards.ownershipMixed")
              : tr("ui.common.unknown")}
      </dd>
    </div>
    {#if setup}
      {#if setup.done}
        <div data-testid="application-setup-done">
          <dt class="text-muted-foreground">
            {tr("ui.serviceDetail.setup.done")}
          </dt>
          <dd>{setup.done}</dd>
        </div>
      {/if}
      {#if setup.kept}
        <div data-testid="application-setup-kept">
          <dt class="text-muted-foreground">
            {tr("ui.serviceDetail.setup.kept")}
          </dt>
          <dd>{setup.kept}</dd>
        </div>
      {/if}
      {#if setup.unmatched}
        <div data-testid="application-setup-unmatched">
          <dt class="text-muted-foreground">
            {tr("ui.serviceDetail.setup.unmatched")}
          </dt>
          <dd>
            {setup.unmatched}
            <span class="block text-xs text-muted-foreground"
              >{tr("ui.serviceDetail.setup.unmatchedHint", {
                app: application.display_name,
              })}</span
            >
          </dd>
        </div>
      {/if}
      {#if !setup.complete || setup.unfinished}
        <div data-testid="application-setup-unfinished">
          <dt class="text-muted-foreground">
            {tr("ui.serviceDetail.setup.unfinished")}
          </dt>
          <dd>
            {setup.unfinished}
            <span class="block text-xs text-muted-foreground"
              >{tr("ui.serviceDetail.setup.unfinishedHint", {
                app: application.display_name,
                time: when(application.setup?.reported_at),
              })}</span
            >
          </dd>
        </div>
      {/if}
      {#if setupComponent(application)}
        <div data-testid="application-setup-check">
          <dt class="sr-only">{tr("ui.serviceDetail.setup.done")}</dt>
          <dd class="flex flex-col items-start gap-2">
            <Button
              size="sm"
              disabled={setupStep !== null}
              onclick={() => void checkSetup()}
            >
              {setupStep === "checking"
                ? tr("ui.serviceDetail.setup.checking")
                : setupStep === "running"
                  ? tr("ui.serviceDetail.setup.running")
                  : tr("ui.serviceDetail.setup.check")}
            </Button>
            {#if setupError}
              <ErrorCallout
                testId="application-setup-error"
                message={setupError}
              />
            {/if}
          </dd>
        </div>
      {/if}
    {/if}
    {#if application.catalog?.category}
      <div>
        <dt class="text-muted-foreground">
          {tr("ui.serviceDetail.facts.category")}
        </dt>
        <dd>{stateLabel(application.catalog.category)}</dd>
      </div>
    {/if}
    <div>
      <dt class="text-muted-foreground">
        {tr("ui.servicesApplicationId.applicationKey")}
      </dt>
      <dd class="font-mono text-xs">{application.application_key}</dd>
    </div>
    <div>
      <dt class="text-muted-foreground">
        {tr("ui.servicesApplicationId.freshness")}
      </dt>
      <dd>{when(application.observed_at)}</dd>
    </div>
  </dl>
  <div class="mt-4 border-t border-border pt-4">
    <AppLogoControl applicationKey={appLogoKey(application.application_key)} />
  </div>
</KfCardShell>
