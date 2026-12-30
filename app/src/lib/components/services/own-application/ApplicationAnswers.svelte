<!--
  Step 2 of adding an own application: only what the recipe leaves open. What
  has a sensible default and matters to few people stays closed.
-->
<script lang="ts">
  import { SegmentedControl, Select } from "@kombiverselabs/ui/primitives";
  import { tr } from "#lib/i18n.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";
  import type { RecipeQuestion } from "#lib/api/ownApplicationCreation.js";
  import type { OwnApplicationSetup } from "#lib/services/own-application-setup.svelte.js";
  import {
    addressStart,
    asksForInternet,
    differences,
    internetReason,
    questionHint,
    questionLabel,
    shortNameOf,
    signInAddresses,
  } from "#lib/services/own-application-creation.js";

  let {
    setup,
    pasted,
    form = $bindable(null),
    onSubmit,
  }: {
    setup: OwnApplicationSetup;
    /** Read from a text the person pasted: they know the original. */
    pasted: boolean;
    form?: HTMLFormElement | null;
    onSubmit: () => void;
  } = $props();

  const FIELD =
    "block w-full rounded-md border border-border bg-background px-2.5 py-1.5 font-normal text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none";
  const CHECK = "mt-0.5 h-4 w-4 shrink-0 rounded border-border accent-primary";

  const draft = $derived(setup.draft);
  const answers = $derived(setup.answers);
  const servers = $derived(setup.servers ?? []);
  const needed = $derived(
    setup.questions.filter((question) => question.required),
  );
  const optional = $derived(
    setup.questions.filter((question) => !question.required),
  );
  const differs = $derived(draft ? differences(draft) : []);
  const addresses = $derived(
    draft && answers ? signInAddresses(answers, draft.recipe) : [],
  );
  // What has to be corrected can stand in the closed part.
  let advanced = $state(false);
  $effect(() => {
    if (setup.nameProblem) advanced = true;
  });

  function protect(id: string, on: boolean) {
    if (!answers) return;
    const others = answers.openAddresses.filter((open) => open !== id);
    answers.openAddresses = on ? others : [...others, id];
  }

  function submit(event: SubmitEvent) {
    event.preventDefault();
    onSubmit();
  }
</script>

{#snippet field(question: RecipeQuestion)}
  {#if answers}
    <label class="block space-y-1.5 font-medium">
      <span class="block {question.key ? 'font-mono text-xs' : ''}"
        ><bdi>{questionLabel(question)}</bdi></span
      >
      {#if question.options?.length}
        <select
          class={FIELD}
          value={answers.values[question.id] ?? question.default ?? ""}
          onchange={(event) =>
            (answers.values[question.id] = event.currentTarget.value)}
          disabled={setup.busy}
          data-testid="own-app-question"
          data-question={question.id}
        >
          {#each question.options as option (option)}
            <option value={option}>{option}</option>
          {/each}
        </select>
      {:else}
        <input
          class={FIELD}
          value={answers.values[question.id] ?? ""}
          oninput={(event) =>
            (answers.values[question.id] = event.currentTarget.value)}
          type={question.id === "web_port" ? "number" : "text"}
          min={question.id === "web_port" ? 1 : undefined}
          max={question.id === "web_port" ? 65535 : undefined}
          maxlength="2048"
          required={question.required}
          disabled={setup.busy}
          autocomplete="off"
          autocapitalize="off"
          spellcheck="false"
          dir="auto"
          data-testid="own-app-question"
          data-question={question.id}
        />
        <span class="block text-xs font-normal text-muted-foreground"
          >{questionHint(question)}</span
        >
      {/if}
    </label>
  {/if}
{/snippet}

{#snippet signIn(id: string)}
  <input
    type="checkbox"
    class={CHECK}
    checked={!answers?.openAddresses.includes(id)}
    onchange={(event) => protect(id, event.currentTarget.checked)}
    disabled={setup.busy}
    data-testid="own-app-sign-in"
    data-address={id}
  />
{/snippet}

{#snippet list(lines: string[])}
  <ul class="list-disc space-y-1 ps-5 text-muted-foreground">
    {#each lines as line (line)}<li>{line}</li>{/each}
  </ul>
{/snippet}

{#if draft && answers}
  <form
    bind:this={form}
    class="space-y-5 text-sm"
    onsubmit={submit}
    oninvalidcapture={() => (advanced = true)}
    data-testid="own-app-answers"
  >
    {#if draft.recipe.profile.summary}
      <p class="text-muted-foreground">
        <bdi>{draft.recipe.profile.summary}</bdi>
      </p>
    {/if}
    {#if pasted && differs.length > 0}
      <div class="space-y-1" data-testid="own-app-differences">
        <p class="font-medium">{tr("ui.ownApp.create.differs")}</p>
        {@render list(differs)}
      </div>
    {/if}

    <label class="block space-y-1.5 font-medium">
      <span class="block">{tr("ui.appWishes.name")}</span>
      <input
        class={FIELD}
        bind:value={answers.displayName}
        maxlength="80"
        required
        disabled={setup.busy}
        autocomplete="off"
        dir="auto"
        data-step-focus
        data-testid="own-app-name"
      />
      <span class="block text-xs font-normal text-muted-foreground"
        >{tr("ui.ownApp.create.addressStart", {
          start: addressStart(answers, draft.recipe),
        })}</span
      >
    </label>

    {#if servers.length > 1}
      <Select
        width="fill"
        label={tr("ui.services.node")}
        options={servers.map((server) => ({
          value: server.id,
          label: server.name,
        }))}
        value={setup.serverId}
        disabled={setup.busy}
        onchange={(next) => (setup.serverId = next)}
      />
    {/if}

    {#if asksForInternet(draft.recipe)}
      <div class="space-y-1.5" data-testid="own-app-internet">
        <p class="font-medium">{tr("ui.ownApp.create.internet")}</p>
        <SegmentedControl
          items={[
            { value: "no", label: tr("ui.ownApp.create.internet.no") },
            { value: "yes", label: tr("ui.ownApp.create.internet.yes") },
          ]}
          value={answers.outboundInternet ? "yes" : "no"}
          label={tr("ui.ownApp.create.internet")}
          onchange={(next) => (answers.outboundInternet = next === "yes")}
        />
        <div
          class="space-y-0.5 text-xs text-muted-foreground"
          data-testid="own-app-internet-reason"
        >
          {#each internetReason(draft.recipe) as line (line)}<p
              class="break-words"
            >
              {line}
            </p>{/each}
        </div>
      </div>
    {/if}

    {#each needed as question (question.id)}{@render field(question)}{/each}

    <details bind:open={advanced} data-testid="own-app-advanced">
      <summary class="cursor-pointer select-none font-medium"
        >{tr("wizard.goals.advanced.label")}</summary
      >
      <div class="mt-3 space-y-4 border-s border-border ps-4">
        <label class="block space-y-1.5 font-medium">
          <span class="block">{tr("ui.ownApp.create.shortName")}</span>
          <input
            class={FIELD}
            bind:value={answers.shortName}
            placeholder={shortNameOf(answers, draft.recipe)}
            maxlength="40"
            disabled={setup.busy}
            aria-invalid={setup.nameProblem}
            autocomplete="off"
            autocapitalize="off"
            spellcheck="false"
            dir="ltr"
            data-testid="own-app-short-name"
          />
        </label>
        {#if addresses.length > 1}
          <fieldset class="space-y-1.5" disabled={setup.busy}>
            <legend class="font-medium">{tr("ui.ownApp.create.signIn")}</legend>
            {#each addresses as address (address.id)}
              <label class="flex items-start gap-2">
                {@render signIn(address.id)}
                <bdi
                  dir="ltr"
                  class="min-w-0 break-all font-mono text-xs leading-5"
                  >{address.start}</bdi
                >
              </label>
            {/each}
            <p class="text-xs text-muted-foreground">
              {tr("ui.ownApp.create.signIn.several")}
            </p>
          </fieldset>
        {:else}
          <label class="flex items-start gap-2">
            {@render signIn("")}
            <span>
              <span class="block font-medium"
                >{tr("ui.ownApp.create.signIn")}</span
              >
              <span class="block text-xs text-muted-foreground"
                >{tr("ui.ownApp.create.signIn.hint")}</span
              >
            </span>
          </label>
        {/if}
        <label class="flex items-start gap-2">
          <input
            type="checkbox"
            class={CHECK}
            bind:checked={answers.securityCheck}
            disabled={setup.busy}
            data-testid="own-app-security"
          />
          <span>{tr("ui.ownApp.securityObservability")}</span>
        </label>
        <label class="flex items-start gap-2">
          <input
            type="checkbox"
            class={CHECK}
            bind:checked={answers.monitoring}
            disabled={setup.busy}
            data-testid="own-app-monitoring"
          />
          <span>{tr("ui.ownApp.monitoringIntegration")}</span>
        </label>
        {#each optional as question (question.id)}{@render field(
            question,
          )}{/each}
        {#if !pasted && differs.length > 0}
          <div class="space-y-1" data-testid="own-app-differences">
            <p class="font-medium">{tr("ui.ownApp.create.differs")}</p>
            {@render list(differs)}
          </div>
        {/if}
        {#if draft.recipe.evidence.state === "proven"}
          <div class="space-y-1.5">
            <p class="text-muted-foreground">{tr("ui.ownApp.create.proven")}</p>
            <Button
              variant="secondary"
              size="sm"
              disabled={setup.busy}
              testId="own-app-public-template"
              onclick={() => void setup.usePublicTemplate()}
              >{tr("ui.ownApp.create.publicTemplate")}</Button
            >
          </div>
        {/if}
      </div>
    </details>
    <!-- Enter in a field goes on; the visible button stands in the footer. -->
    <button type="submit" hidden aria-label={tr("ui.ownApp.create.review")}
    ></button>
  </form>
{/if}
