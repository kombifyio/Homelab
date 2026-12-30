<!--
  Step 3 of adding an own application: what the server will set up, line by
  line, and closed below it every container word for word. Every line takes
  several values, so more addresses or passwords are more values and not another
  layout.
-->
<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import { appIconUrl } from "#lib/brand-logo.js";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import TrialResult from "./TrialResult.svelte";
  import type { OwnApplicationSetup } from "#lib/services/own-application-setup.svelte.js";
  import {
    linkText,
    openToEveryone,
    planDetails,
    planRows,
  } from "#lib/services/own-application-creation.js";

  let { setup }: { setup: OwnApplicationSetup } = $props();

  const plan = $derived(setup.reviewed?.plan);
  const profile = $derived(setup.reviewed?.profile);
  const rows = $derived(
    plan && setup.document ? planRows(plan, setup.document) : [],
  );
  const details = $derived(
    plan && setup.document ? planDetails(plan, setup.document) : [],
  );
</script>

{#snippet words(text: string, technical = false)}
  <span
    class="block break-words {technical
      ? 'break-all font-mono text-xs leading-5'
      : ''}"
    >{#if technical}<bdi dir="ltr">{text}</bdi>{:else}{text}{/if}</span
  >
{/snippet}

{#if plan}
  <div class="space-y-4 text-sm" data-testid="own-app-plan">
    {#if setup.trial}<TrialResult trial={setup.trial} />{/if}
    {#if setup.expired}
      <ErrorCallout
        tone="warning"
        testId="own-app-plan-expired"
        message={tr("ui.ownApp.create.plan.expired")}
      />
    {:else if setup.notice}
      <ErrorCallout
        tone={setup.changed.length > 0 ? "warning" : "info"}
        testId="own-app-plan-notice"
        message={setup.notice}
      />
    {/if}
    {#if openToEveryone(plan)}
      <ErrorCallout
        tone="warning"
        testId="own-app-plan-open"
        message={tr("ui.ownApp.create.plan.openWarning")}
      />
    {/if}

    <div class="flex items-center gap-3">
      <span class="inline-flex h-10 w-10 shrink-0" aria-hidden="true">
        <BrandLogoScope
          logoUrl={profile?.icon ? appIconUrl(profile.icon) : undefined}
        >
          <BrandLogoIcon
            class="h-full w-full object-contain"
            fallbackLabel={setup.appName}
          />
        </BrandLogoScope>
      </span>
      <div class="min-w-0">
        <p class="break-words font-medium">
          <bdi>{profile?.display_name ?? plan.name}</bdi>
        </p>
        {#if profile?.summary}
          <p class="text-xs text-muted-foreground">
            <bdi>{profile.summary}</bdi>
          </p>
        {/if}
        {#if profile?.links?.length}
          <p class="flex flex-wrap gap-x-3 text-xs">
            {#each profile.links as link (`${link.kind}/${link.platform ?? ""}/${link.url}`)}
              <a
                class="text-primary underline-offset-4 hover:underline"
                href={link.url}
                target="_blank"
                rel="noopener noreferrer"
                dir="auto">{linkText(link)}</a
              >
            {/each}
          </p>
        {/if}
      </div>
    </div>

    <dl class="divide-y divide-border border-y border-border">
      {#if (setup.servers?.length ?? 0) > 1 && setup.server}
        <div
          class="grid gap-x-4 gap-y-0.5 py-2 sm:grid-cols-[11rem_minmax(0,1fr)]"
        >
          <dt class="text-muted-foreground">{tr("ui.services.node")}</dt>
          <dd class="break-words"><bdi>{setup.server.name}</bdi></dd>
        </div>
      {/if}
      {#each rows as row (row.id)}
        {@const changed = setup.changed.includes(row.id)}
        <div
          class="grid gap-x-4 gap-y-0.5 py-2 sm:grid-cols-[11rem_minmax(0,1fr)]"
          data-testid="own-app-plan-row"
          data-row={row.id}
          data-changed={changed || undefined}
        >
          <dt class="text-muted-foreground">
            {row.label}
            {#if changed}
              <span
                class="ms-1 rounded bg-warning/15 px-1.5 py-0.5 text-xs font-medium text-warning"
                >{tr("ui.services.stackItRow.changed")}</span
              >
            {/if}
          </dt>
          <dd class="min-w-0 space-y-0.5">
            {#each row.values as value, index (index)}
              <div class={value.notes?.length && index > 0 ? "pt-1.5" : ""}>
                {@render words(value.text, value.technical)}
                {#each value.notes ?? [] as note, line (line)}
                  <div class="text-muted-foreground">
                    {@render words(note.text, note.technical)}
                  </div>
                {/each}
              </div>
            {/each}
          </dd>
        </div>
      {/each}
    </dl>

    <p data-testid="own-app-support">{tr("ui.ownApp.support")}</p>

    {#if setup.reviewed?.triable && !setup.trial}
      <p class="text-muted-foreground" data-testid="own-app-trial-offer">
        {tr("ui.ownApp.create.trial.offer", {
          server: setup.server?.name ?? "",
        })}
      </p>
    {/if}

    <details
      open={setup.changed.includes("images") ||
        setup.changed.includes("backup_volumes")}
      data-testid="own-app-plan-details"
    >
      <summary class="cursor-pointer select-none text-muted-foreground"
        >{tr("errorCallout.details")}</summary
      >
      <div class="mt-2 space-y-4 border-s border-border ps-4 text-xs">
        {#each details as part, index (index)}
          <section class="space-y-2" data-part={part.of}>
            {#if part.of}
              <h3 class="font-mono text-xs font-medium">
                <bdi dir="ltr">{part.of}</bdi>
              </h3>
            {/if}
            <dl class="space-y-2">
              {#each part.facts as fact (fact.label)}
                <div>
                  <dt
                    class="text-muted-foreground {fact.technical
                      ? 'break-all font-mono'
                      : ''}"
                  >
                    <bdi>{fact.label}</bdi>
                  </dt>
                  <dd
                    dir="ltr"
                    class="max-h-60 overflow-y-auto whitespace-pre-wrap break-all text-start font-mono"
                  >
                    {fact.text}
                  </dd>
                </div>
              {/each}
            </dl>
          </section>
        {/each}
      </div>
    </details>
  </div>
{/if}
