<script lang="ts">
  import type {
    ApplicationVersionOffer,
    CanonicalService,
    ServiceApplication,
  } from "#lib/api/services.js";
  import ApplicationDatabase from "#lib/components/services/ApplicationDatabase.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    advisorySeverityLabel,
    homeUpdateFirstText,
    latestVersionUnknownText,
    recommendationText,
    serviceCardUpdateDetail,
    updatePathText,
    updatingTo,
    versionSourceText,
  } from "#lib/service-card-adapter.js";
  import { actionLabel } from "#lib/services/application-actions.js";
  import {
    componentGrants,
    type applicationVersion,
  } from "#lib/services/application-card.js";
  import type { applicationDatabases } from "#lib/services/database-move.js";
  import {
    isActionActive,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";
  import {
    ownApplicationImage,
    ownApplicationParts,
  } from "#lib/services/own-application.js";
  import { KfCardShell } from "@kombiverselabs/ui/card";
  import { when } from "./detail-helpers.js";

  interface Props {
    application: ServiceApplication;
    version?: ReturnType<typeof applicationVersion>;
    ownVersion?: string;
    ownApplicationOnly: boolean;
    databases: ReturnType<typeof applicationDatabases>;
    tracker: ServiceActionTracker;
    versionUpdatable: (offer: ApplicationVersionOffer) => boolean;
    onRequestVersionUpdate: (offer: ApplicationVersionOffer) => void;
    onUpdateComponent: (component: CanonicalService) => void;
  }

  let {
    application,
    version,
    ownVersion,
    ownApplicationOnly,
    databases,
    tracker,
    versionUpdatable,
    onRequestVersionUpdate,
    onUpdateComponent,
  }: Props = $props();

  // An own application of several containers has a version for each of them.
  const parts = $derived(ownApplicationParts(application.components));
</script>

{#if version || ownVersion || !ownApplicationOnly}
  <KfCardShell
    tag="section"
    accent="muted"
    class="p-4"
    aria-labelledby="version-title"
  >
    <h2 id="version-title" class="text-base font-semibold">
      {tr("ui.serviceDetail.version.title")}
    </h2>
    {#if !version && ownVersion}
      <dl class="mt-3 grid gap-3 text-sm sm:grid-cols-2">
        <div>
          <dt class="text-muted-foreground">
            {tr("ui.serviceDetail.version.installed")}
          </dt>
          <dd class="font-mono" data-testid="own-app-version">{ownVersion}</dd>
        </div>
      </dl>
    {:else if version}
      <dl class="mt-3 grid gap-3 text-sm sm:grid-cols-2">
        <div>
          <dt class="text-muted-foreground">
            {tr("ui.serviceDetail.version.installed")}
          </dt>
          <dd class="font-mono">
            {version.current ?? tr("ui.serviceDetail.version.notMeasured")}
          </dd>
        </div>
        <div>
          <dt class="text-muted-foreground">
            {tr("ui.serviceDetail.version.latest")}
          </dt>
          <dd class="font-mono">
            {#if version.latest}
              {version.latest}
              {#if homeUpdateFirstText(version)}
                <span
                  class="mt-1 block font-sans text-xs text-muted-foreground"
                  data-testid="application-home-update-first"
                  >{homeUpdateFirstText(version)}</span
                >
              {:else if !version.update_available && !updatingTo(version)}
                <span class="ml-1 font-sans text-xs text-success"
                  >{tr("ui.serviceDetail.version.upToDate")}</span
                >
              {:else if serviceCardUpdateDetail(version)}
                <span
                  class="ml-1 font-sans text-xs {version.security_fix
                    ? 'text-destructive'
                    : 'text-muted-foreground'}"
                  data-testid="application-update-detail"
                  >{serviceCardUpdateDetail(version)}</span
                >
              {/if}
            {:else}
              <span class="font-sans text-muted-foreground">
                {latestVersionUnknownText(version.reason_code)}
              </span>
            {/if}
          </dd>
        </div>
        {#if version.image}
          <div class="sm:col-span-2">
            <dt class="text-muted-foreground">
              {tr("ui.serviceDetail.version.image")}
            </dt>
            <dd class="break-all font-mono text-xs">{version.image}</dd>
          </div>
        {/if}
        {#if version.source}
          <div>
            <dt class="text-muted-foreground">
              {tr("ui.servicesApplicationId.source")}
            </dt>
            <dd>{versionSourceText(version.source)}</dd>
          </div>
        {/if}
        {#if version.update_mode && parts.length < 2}
          <div>
            <dt class="text-muted-foreground">
              {tr("ui.serviceDetail.version.updatePath")}
            </dt>
            <dd>{updatePathText(version.update_mode)}</dd>
          </div>
        {/if}
        {#if version.evidence_status}
          <div>
            <dt class="text-muted-foreground">
              {tr("ui.serviceDetail.version.evidence")}
            </dt>
            <dd data-testid="application-version-evidence">
              {version.evidence_status === "verified"
                ? tr("ui.serviceDetail.version.verified")
                : tr("ui.serviceCards.update.notVerified")}
            </dd>
          </div>
        {/if}
        <div>
          <dt class="text-muted-foreground">
            {tr("ui.serviceDetail.version.checked")}
          </dt>
          <dd>{when(version.observed_at ?? version.checked_at)}</dd>
        </div>
      </dl>
      {#if version.advisories?.length}
        <ul
          class="mt-3 flex flex-col gap-1.5"
          data-testid="application-advisories"
        >
          {#each version.advisories as advisory (advisory.id)}
            <li class="flex flex-wrap items-center gap-2 text-xs">
              <span
                class="rounded px-1.5 py-px text-[10px] font-semibold uppercase tracking-wide {advisory.severity ===
                'critical'
                  ? 'bg-destructive/15 text-destructive'
                  : advisory.high
                    ? 'bg-warning/15 text-warning'
                    : 'bg-muted text-muted-foreground'}"
                >{advisorySeverityLabel(advisory.severity)}</span
              >
              {#if advisory.url}
                <a
                  class="font-mono text-primary hover:underline"
                  href={advisory.url}
                  target="_blank"
                  rel="noopener noreferrer">{advisory.id}</a
                >
              {:else}
                <span class="font-mono">{advisory.id}</span>
              {/if}
              {#if advisory.affects !== "installed"}
                <span class="text-muted-foreground"
                  >{tr("ui.serviceDetail.version.mayAffect")}</span
                >
              {/if}
            </li>
          {/each}
        </ul>
      {/if}
      {#if version.newer_versions?.length}
        <details class="mt-3 text-xs" data-testid="application-newer-versions">
          <summary class="cursor-pointer text-muted-foreground">
            {tr("ui.serviceDetail.version.showNewer")}
          </summary>
          <ul class="mt-2 flex flex-col gap-1">
            {#each version.newer_versions as offer (offer.version)}
              <li class="flex flex-wrap items-center gap-2">
                <span class="font-mono">{offer.version}</span>
                <span
                  class="text-muted-foreground"
                  data-testid="application-version-recommendation"
                  >{recommendationText(offer.recommendation)}</span
                >
                {#if offer.release_notes_url}
                  <a
                    class="text-primary hover:underline"
                    href={offer.release_notes_url}
                    target="_blank"
                    rel="noopener noreferrer"
                    >{tr("ui.serviceDetail.version.releaseNotes")}</a
                  >
                {/if}
                {#if versionUpdatable(offer)}
                  <button
                    type="button"
                    class="ml-auto rounded-md border border-border px-2 py-0.5 font-medium text-foreground hover:bg-muted disabled:opacity-50"
                    disabled={application.components.some((component) =>
                      isActionActive(tracker.jobs[component.id]),
                    )}
                    data-testid="application-version-update"
                    onclick={() => onRequestVersionUpdate(offer)}
                    >{actionLabel("update")}</button
                  >
                {/if}
              </li>
            {/each}
          </ul>
        </details>
      {/if}
    {:else}
      <p class="mt-2 text-sm text-muted-foreground">
        {tr("ui.serviceDetail.version.none")}
      </p>
    {/if}
    {#if parts.length > 1}
      <div class="mt-4 text-sm" data-testid="own-app-parts">
        <h3 class="text-sm font-medium">{tr("ui.services.components")}</h3>
        {#if parts.some( ({ component }) => componentGrants(component, "update") )}
          <p class="text-xs text-muted-foreground">
            {tr("ui.ownApp.update.each")}
          </p>
        {/if}
        <ul class="mt-2 divide-y divide-border border-y border-border">
          {#each parts as { name, component } (component.id)}
            {@const offered = component.version}
            <li
              class="flex flex-wrap items-center gap-x-3 gap-y-1 py-2"
              data-testid="own-app-part"
              data-part={name}
            >
              <div class="min-w-0 flex-1 basis-48">
                <p class="break-all font-mono text-xs font-medium">
                  <bdi dir="ltr">{name}</bdi>
                </p>
                <p class="break-all font-mono text-xs text-muted-foreground">
                  <bdi dir="ltr">{ownApplicationImage(component)}</bdi>
                </p>
                {#if offered?.update_available && offered.latest_tag}
                  <p class="text-xs text-muted-foreground">
                    {tr("ui.serviceDetail.version.latest")}:
                    <bdi dir="ltr" class="font-mono text-foreground"
                      >{offered.latest_tag}</bdi
                    >
                  </p>
                {/if}
              </div>
              {#if componentGrants(component, "update")}
                <Button
                  variant="secondary"
                  size="sm"
                  ariaLabel={`${actionLabel("update")}: ${name}`}
                  testId="own-app-part-update"
                  onclick={() => onUpdateComponent(component)}
                  >{actionLabel("update")}</Button
                >
              {/if}
            </li>
          {/each}
        </ul>
      </div>
    {/if}
    {#each databases as entry (entry.component.id)}
      <div class="mt-4">
        <ApplicationDatabase
          {...entry}
          app={application.display_name}
          members={application.components}
          {tracker}
        />
      </div>
    {/each}
  </KfCardShell>
{/if}
