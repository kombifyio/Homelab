<script lang="ts">
  /**
   * "Add an app": the way for everything no use case offers. The person
   * finds the application or pastes its Compose text, answers what is open,
   * confirms the plan the server reviewed and lands on the application's page.
   * An application that does not fit says why and leads to the wish. It renders
   * nothing while own applications are switched off for the person.
   */
  import { onDestroy, tick, untrack } from "svelte";
  import { goto } from "$app/navigation";
  import { PackagePlus } from "@lucide/svelte";
  import AppWishes from "#lib/components/services/AppWishes.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import HomeChangeNote from "#lib/components/plan/HomeChangeNote.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import Modal from "#lib/components/Modal.svelte";
  import { features, homeChangesRefused } from "#lib/stores/features.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { creationHref } from "#lib/server-links.js";
  import {
    blockingReasons,
    missingSecrets,
  } from "#lib/services/own-application-creation.js";
  import {
    OwnApplicationSetup,
    serverReachable,
  } from "#lib/services/own-application-setup.svelte.js";
  import ApplicationAnswers from "./own-application/ApplicationAnswers.svelte";
  import ApplicationPlan from "./own-application/ApplicationPlan.svelte";
  import FindApplication from "./own-application/FindApplication.svelte";

  let { onAdded }: { onAdded?: () => void } = $props();

  const setup = new OwnApplicationSetup();
  let open = $state(false);
  let query = $state("");
  let compose = $state<string | null>(null);
  let body = $state<HTMLElement | null>(null);
  /** The form of the shown step; its button stands in the footer. */
  let form = $state<HTMLFormElement | null>(null);

  const enabled = $derived(
    $features.ready && features.isEnabled("own_application_creation"),
  );
  const title = $derived(
    setup.stage === "find" || !setup.appName
      ? tr("ui.ownApp.create.entry")
      : setup.appName,
  );
  const noServer = $derived(setup.servers?.length === 0);
  const offline = $derived(
    setup.server && !serverReachable(setup.server) ? setup.server.name : "",
  );
  const verdict = $derived(
    setup.trial && "found" in setup.trial ? setup.trial.found.verdict : null,
  );
  /** A trial that showed the application works needs no second one. */
  const triable = $derived(setup.reviewed?.triable && verdict !== "works");
  const secrets = $derived(
    setup.draft ? missingSecrets(setup.draft.recipe) : [],
  );

  function show() {
    if (!setup.kept) {
      query = "";
      compose = null;
    }
    open = true;
    setup.begin();
  }

  function close() {
    open = false;
    setup.leave();
  }

  function searchAgain() {
    compose = null;
    setup.search();
  }

  // Every step replaces the one before, so the focus goes to the first thing
  // of the new one instead of falling out of the dialog.
  let shown = $state("");
  $effect(() => {
    const step = `${setup.stage}/${compose === null}`;
    if (!open || step === shown) return;
    const first = shown === "";
    shown = step;
    if (first) return;
    void tick().then(() => {
      const target = body?.querySelector<HTMLElement>("[data-step-focus]");
      (target ?? body)?.focus({ preventScroll: true });
      body?.parentElement?.scrollTo({ top: 0 });
    });
  });
  $effect(() => {
    if (!open) shown = "";
  });

  // The page of the application is where the setup ends; who closed the dialog
  // before finds the application in the list instead.
  $effect(() => {
    const href = setup.pageHref;
    if (!href) return;
    untrack(() => {
      if (!open) return onAdded?.();
      open = false;
      void goto(href);
    });
  });

  onDestroy(() => setup.dispose());
</script>

{#if enabled}
  <Button variant="secondary" testId="own-app-open" onclick={show}>
    <PackagePlus class="h-4 w-4" aria-hidden="true" />
    {tr("ui.ownApp.create.entry")}
  </Button>
{/if}

{#if open}
  <Modal
    {title}
    description={setup.stage === "find"
      ? tr("ui.ownApp.create.intro")
      : undefined}
    maxWidth="2xl"
    testId="own-app-dialog"
    onClose={close}
    {footer}
  >
    <div
      bind:this={body}
      tabindex="-1"
      class="outline-none"
      data-stage={setup.stage}
    >
      {#if setup.stage === "find"}
        {#if noServer}
          <ErrorCallout
            class="mb-4"
            tone="info"
            testId="own-app-no-server"
            message={tr("ui.ownApp.create.noServer")}
            action={{
              href: creationHref("add-use-cases"),
              label: tr("layout.addUseCases.entry"),
            }}
          />
        {/if}
        <FindApplication
          busy={setup.busy}
          bind:query
          bind:compose
          bind:form
          onChoose={(source) => void setup.choose(source)}
        />
        {#if setup.busy}
          <LoadingNote class="mt-3" label={tr("ui.ownApp.create.reading")} />
        {/if}
      {:else if setup.stage === "blocked" && setup.draft}
        <div class="space-y-3 text-sm" data-testid="own-app-blocked">
          <p class="font-medium">
            {tr(
              setup.draft.fit === "does_not_fit"
                ? "ui.ownApp.create.blocked.never"
                : "ui.ownApp.create.blocked.notYet",
              { name: setup.appName },
            )}
          </p>
          <ul class="list-disc space-y-1 ps-5">
            {#each blockingReasons(setup.draft) as reason (reason)}
              <li>{reason}</li>
            {/each}
            {#if secrets.length > 0}
              <li>
                {tr("ui.ownApp.create.reason.secrets")}
                <span
                  class="block break-all font-mono text-xs text-muted-foreground"
                  data-testid="own-app-secrets"
                  ><bdi dir="ltr">{secrets.join(", ")}</bdi></span
                >
              </li>
            {/if}
          </ul>
        </div>
      {:else if setup.stage === "answers"}
        <ApplicationAnswers
          {setup}
          bind:form
          pasted={compose !== null}
          onSubmit={() => void setup.plan()}
        />
        {#if $homeChangesRefused}<HomeChangeNote class="mt-4" />{/if}
        {#if offline}
          <ErrorCallout
            class="mt-4"
            tone="warning"
            testId="own-app-offline"
            message={tr("ui.ownApp.create.serverOffline", { server: offline })}
          />
        {:else if setup.serversFailed}
          <ErrorCallout
            class="mt-4"
            message={tr("ui.ownApp.create.reason.unavailable")}
            onRetry={() => void setup.loadServers()}
          />
        {:else if noServer}
          <ErrorCallout
            class="mt-4"
            tone="info"
            message={tr("ui.ownApp.create.noServer")}
          />
        {/if}
      {:else if setup.stage === "checking"}
        <LoadingNote
          testid="own-app-checking"
          label={tr("ui.ownApp.create.checking", {
            server: setup.server?.name ?? "",
          })}
        />
      {:else if setup.stage === "plan"}
        <ApplicationPlan {setup} />
        {#if $homeChangesRefused}<HomeChangeNote class="mt-4" />{/if}
      {:else if setup.stage === "trying" && !setup.connectionLost}
        <div class="space-y-2 text-sm" data-testid="own-app-trying">
          <LoadingNote
            label={tr("ui.ownApp.create.trial.running", {
              server: setup.server?.name ?? "",
            })}
          />
          <p class="text-muted-foreground">
            {tr("ui.ownApp.create.trial.running.hint")}
          </p>
        </div>
        {#if setup.trialOffline}
          <ErrorCallout
            class="mt-4"
            tone="warning"
            testId="own-app-trial-offline"
            message={tr("ui.ownApp.create.trial.offline", {
              server: setup.server?.name ?? "",
            })}
          />
        {/if}
      {:else if setup.stage === "creating" && !setup.connectionLost}
        <div class="space-y-2 text-sm" data-testid="own-app-creating">
          <LoadingNote
            label={tr("ui.ownApp.create.creating", { name: setup.appName })}
          />
          <p class="text-muted-foreground">
            {tr("ui.ownApp.create.creating.hint")}
          </p>
        </div>
      {:else if setup.stage === "done"}
        <div class="space-y-2 text-sm" data-testid="own-app-done">
          <p class="font-medium" role="status">
            {tr("ui.ownApp.create.done", { name: setup.appName })}
          </p>
          <p class="text-muted-foreground">
            {tr("ui.ownApp.create.done.hint")}
          </p>
        </div>
      {/if}

      {#if setup.connectionLost}
        <ErrorCallout
          tone="warning"
          testId="own-app-lost"
          message={tr("ui.ownApp.create.lost")}
          onRetry={() => void setup.watchAgain()}
        />
      {/if}
      {#if setup.problem}
        <ErrorCallout
          class={setup.stage === "failed" ? "" : "mt-4"}
          testId="own-app-problem"
          message={setup.problem}
          details={setup.detail}
        />
      {/if}
      {#if setup.problem && setup.wishHelps}
        <div class="mt-3"><AppWishes suggestion={setup.appName} /></div>
      {/if}
    </div>
  </Modal>
{/if}

{#snippet footer()}
  {#if setup.stage === "find"}
    <div class="me-auto flex flex-wrap gap-2">
      <Button
        variant="ghost"
        disabled={setup.busy}
        testId="own-app-compose-switch"
        onclick={() => {
          setup.search();
          compose = compose === null ? "" : null;
        }}
        >{tr(
          compose === null
            ? "ui.ownApp.create.compose.entry"
            : "ui.ownApp.create.compose.back",
        )}</Button
      >
    </div>
    <AppWishes suggestion={query.trim()} />
    {#if compose !== null}
      <Button
        variant="primary"
        disabled={setup.busy || !compose.trim()}
        testId="own-app-compose-next"
        onclick={() => form?.requestSubmit()}>{tr("common.next")}</Button
      >
    {/if}
  {:else if setup.stage === "blocked"}
    <Button variant="secondary" testId="own-app-other" onclick={searchAgain}
      >{tr("ui.ownApp.create.other")}</Button
    >
    <AppWishes suggestion={setup.appName} />
  {:else if setup.stage === "answers"}
    <Button variant="secondary" disabled={setup.busy} onclick={searchAgain}
      >{tr("common.back")}</Button
    >
    <Button
      variant="primary"
      disabled={setup.busy ||
        noServer ||
        setup.serversFailed ||
        Boolean(offline) ||
        Boolean($homeChangesRefused)}
      testId="own-app-review"
      onclick={() => form?.requestSubmit()}
      >{tr("ui.ownApp.create.review")}</Button
    >
  {:else if setup.stage === "plan"}
    <Button
      variant={verdict === "fails" ? "primary" : "secondary"}
      testId="own-app-change"
      onclick={() => setup.change()}>{tr("ui.ownApp.create.change")}</Button
    >
    {#if triable}
      <Button
        variant="secondary"
        disabled={Boolean($homeChangesRefused)}
        testId="own-app-try"
        onclick={() => void setup.tryFirst()}
        >{tr(
          setup.trial
            ? "ui.ownApp.create.trial.again"
            : "ui.ownApp.create.trial.start",
        )}</Button
      >
    {/if}
    {#if setup.expired}
      <Button
        variant="primary"
        testId="own-app-recheck"
        onclick={() => void setup.recheck()}
        >{tr("ui.ownApp.create.recheck")}</Button
      >
    {:else}
      <Button
        variant={verdict === "fails" ? "secondary" : "primary"}
        disabled={Boolean($homeChangesRefused)}
        testId="own-app-approve"
        onclick={() => void setup.approve()}
        >{tr("ui.ownApp.create.approve")}</Button
      >
    {/if}
  {:else if setup.stage === "failed"}
    <Button
      variant="secondary"
      testId="own-app-change"
      onclick={() => setup.change()}>{tr("ui.ownApp.create.change")}</Button
    >
    <Button
      variant="primary"
      testId="own-app-recheck"
      onclick={() => void setup.recheck()}
      >{tr("ui.ownApp.create.recheck")}</Button
    >
  {:else}
    {#if setup.stage === "trying"}
      <Button
        variant="ghost"
        testId="own-app-trial-leave"
        onclick={() => setup.leaveTrial()}>{tr("common.back")}</Button
      >
    {/if}
    <Button variant="secondary" testId="own-app-close" onclick={close}
      >{tr("ui.common.close")}</Button
    >
  {/if}
{/snippet}
