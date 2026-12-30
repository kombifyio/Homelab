<!--
  "Do you already run Home Assistant?", asked the same way in creation and in
  later configuration. Nothing is preselected, stored or started here: the
  caller keeps the answer, and an existing installation is only ever reviewed
  on its own page.
-->
<script lang="ts">
  import { untrack } from "svelte";
  import {
    existingHomeAssistantHref,
    forgetInstallation,
    installationMark,
    listExistingHomeAssistant,
    loadKeptAdoption,
    reviewChanged,
    searchComplete,
    type ExistingHomeAssistantAnswer,
    type ExistingHomeAssistantContext,
    type ExistingInstallations,
    type KeptInstallation,
  } from "#lib/adoption/existing-home-assistant.js";
  import {
    existingKeepErrorText,
    existingReadErrorText,
  } from "#lib/adoption/existing-errors.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { recheckPageAccount } from "#lib/auth/account-change.svelte.js";
  import ExistingHomeAssistantSearchNote from "#lib/components/ExistingHomeAssistantSearchNote.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";

  type Answer = Exclude<ExistingHomeAssistantAnswer, "">;

  let {
    selected,
    onSelect,
    context,
    newNote,
    newHref,
    disabled = false,
    onKeptInstallation,
  }: {
    selected: ExistingHomeAssistantAnswer;
    onSelect: (choice: Answer) => void;
    context: ExistingHomeAssistantContext;
    /** What "new" means where this is asked. */
    newNote: string;
    /** The way to set one up, when it is not on this page. */
    newHref?: string;
    disabled?: boolean;
    /** Reports the kept installation for "existing"; undefined when unknown or not active. */
    onKeptInstallation?: (installation: KeptInstallation | null | undefined) => void;
  } = $props();

  const uid = $props.id();
  const TYPES: Record<string, MessageKey> = {
    container: "ui.services.adoptionDraft.type.container",
    haos: "ui.services.adoptionDraft.type.haos",
    supervised: "ui.services.adoptionDraft.type.supervised",
  };
  const OPTIONS: { value: Answer; label: MessageKey }[] = [
    { value: "new", label: "ui.existingHomeAssistant.choice.new" },
    { value: "existing", label: "ui.existingHomeAssistant.choice.existing" },
    { value: "search", label: "ui.existingHomeAssistant.choice.search" },
  ];
  const note = (value: Answer) =>
    value === "new"
      ? newNote
      : tr(
          value === "existing"
            ? "ui.existingHomeAssistant.choice.existingNote"
            : "ui.existingHomeAssistant.choice.searchNote",
        );

  let list = $state<ExistingInstallations | null>(null);
  let searching = $state(false);
  let error = $state("");
  // Trying again is no way on for an account that may not see this.
  let refused = $state(false);
  let keptInstallation = $state<KeptInstallation | null>(null);
  let discarding = $state(false);
  let discardError = $state("");
  let searchToken = 0;

  const pageHref = $derived(
    existingHomeAssistantHref({
      ...context,
      ...(selected === "existing" && keptInstallation
        ? {
            installation: keptInstallation.ref,
            server: keptInstallation.server_id,
          }
        : {}),
      answer: selected,
    }),
  );

  $effect(() => {
    const report = untrack(() => onKeptInstallation);
    discardError = "";
    if (selected !== "existing") {
      keptInstallation = null;
      report?.(undefined);
      return;
    }
    let current = true;
    void loadKeptAdoption().then(
      (kept) => {
        if (!current) return;
        keptInstallation = kept.installation;
        report?.(kept.installation);
      },
      (cause) => {
        if (!current) return;
        keptInstallation = null;
        report?.(undefined);
        const problem = parseApiError(cause);
        if (problem.isForbidden || problem.isNotFound) {
          void recheckPageAccount().catch(() => {});
        }
      },
    );
    return () => {
      current = false;
    };
  });

  async function discardKept() {
    const target = keptInstallation;
    if (!target || discarding || disabled) return;
    discarding = true;
    discardError = "";
    try {
      await forgetInstallation(target, true);
      if (selected === "existing") {
        keptInstallation = null;
        onKeptInstallation?.(null);
      }
    } catch (cause) {
      if (selected !== "existing") return;
      discardError = reviewChanged(cause)
        ? tr("ui.savedSetup.changed")
        : existingKeepErrorText(cause);
      const problem = parseApiError(cause);
      if (problem.isForbidden || problem.isNotFound) {
        await recheckPageAccount().catch(() => {});
      } else if (reviewChanged(cause)) {
        const refreshed = await loadKeptAdoption().catch(() => null);
        if (refreshed && selected === "existing") {
          keptInstallation = refreshed.installation;
          onKeptInstallation?.(refreshed.installation);
        }
      }
    } finally {
      discarding = false;
    }
  }

  async function search() {
    if (searching) return;
    const mine = ++searchToken;
    searching = true;
    error = "";
    refused = false;
    try {
      const next = await listExistingHomeAssistant();
      if (mine !== searchToken) return;
      await recheckPageAccount();
      if (mine !== searchToken) return;
      list = next;
    } catch (cause) {
      if (mine !== searchToken) return;
      list = null;
      error = existingReadErrorText(cause);
      const problem = parseApiError(cause);
      refused = problem.isForbidden;
      if (problem.isForbidden || problem.isNotFound) {
        await recheckPageAccount().catch(() => {});
      }
    } finally {
      if (mine === searchToken) searching = false;
    }
  }

  // Reads what the servers already reported, once the person asked for it.
  let asked = false;
  $effect(() => {
    if (selected !== "search") {
      searchToken++;
      asked = false;
      searching = false;
      list = null;
      error = "";
      refused = false;
      return;
    }
    if (!asked) {
      asked = true;
      untrack(() => {
        void search();
      });
    }
    return () => {
      searchToken++;
    };
  });
</script>

<fieldset
  class="space-y-3"
  {disabled}
  data-testid="existing-home-assistant-choice"
  data-selected={selected}
>
  <legend class="mb-3 font-semibold text-foreground">
    {tr("ui.existingHomeAssistant.choice.title")}
  </legend>
  <div class="grid gap-3 sm:grid-cols-3">
    {#each OPTIONS as option (option.value)}
      <label
        class="flex items-start gap-3 rounded-xl border bg-card p-4 text-sm focus-within:ring-2 focus-within:ring-ring {selected ===
        option.value
          ? 'border-primary'
          : 'border-border'} {disabled ? 'opacity-60' : 'cursor-pointer'}"
      >
        <input
          class="mt-1 shrink-0"
          type="radio"
          name={`${uid}-existing-home-assistant`}
          value={option.value}
          checked={selected === option.value}
          onchange={() => onSelect(option.value)}
        />
        <span class="min-w-0 space-y-1">
          <span class="block font-medium text-foreground"
            >{tr(option.label)}</span
          >
          <span class="block text-muted-foreground">{note(option.value)}</span>
        </span>
      </label>
    {/each}
  </div>

  {#if selected === "new" && newHref}
    <a
      class="inline-block text-sm text-primary hover:underline"
      href={newHref}
      data-testid="existing-choice-new-link"
      >{tr("ui.existingHomeAssistant.choice.newOpen")}</a
    >
  {:else if selected === "existing"}
    <div class="flex flex-wrap items-center gap-3">
      <a
        class="inline-block text-sm text-primary hover:underline"
        href={pageHref}
        data-testid="existing-choice-link"
        >{tr("ui.existingHomeAssistant.choice.open")}</a
      >
      {#if keptInstallation}
        <Button
          variant="ghost"
          size="sm"
          disabled={disabled || discarding}
          onclick={() => void discardKept()}
          testId="existing-choice-discard"
          >{tr("ui.existingHomeAssistant.discard")}</Button
        >
      {/if}
    </div>
    {#if discardError}
      <p
        class="text-sm text-destructive"
        role="alert"
        data-testid="existing-choice-discard-error"
      >
        {discardError}
      </p>
    {/if}
  {:else if selected === "search"}
    {#if error}
      <ErrorCallout
        testId="existing-choice-error"
        message={error}
        onRetry={refused ? null : () => void search()}
        retryLabel={tr("ui.login.tryAgain")}
      />
    {:else if !list}
      <LoadingNote label={tr("ui.login.loading")} />
    {:else if list.items.length > 0}
      <ul class="space-y-2 text-sm" data-testid="existing-choice-found">
        {#each list.items as item (`${item.source.server_id}:${item.source.ref}`)}
          {@const type = TYPES[item.source.profile]}
          {@const mark = installationMark(item, list.items)}
          <li
            class="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border bg-card p-4"
          >
            <span class="min-w-0 break-words">
              {#if type}<span class="block font-medium">{tr(type)}</span>{/if}
              <bdi
                >{[item.server_name, item.source.version]
                  .filter(Boolean)
                  .join(", ")}</bdi
              >
              {#if mark}<bdi class="block" data-testid="installation-mark"
                  >{mark}</bdi
                >{/if}
              {#if context.from !== "creation" && item.kit_deployment_id !== context.stack}
                <span class="block text-muted-foreground"
                  >{tr(
                    item.kit_deployment_id
                      ? "ui.existingHomeAssistant.otherHomelab"
                      : "ui.existingHomeAssistant.noHomelab",
                  )}</span
                >
              {/if}
            </span>
            <a
              class="text-primary hover:underline"
              href={existingHomeAssistantHref({
                ...context,
                installation: item.source.ref,
                server: item.source.server_id,
                answer: selected,
              })}>{tr("ui.existingHomeAssistant.choice.view")}</a
            >
          </li>
        {/each}
      </ul>
      {#if !searchComplete(list)}
        <p class="text-sm text-muted-foreground">
          {tr("ui.existingHomeAssistant.maybeMore")}
        </p>
      {/if}
    {:else}
      <ExistingHomeAssistantSearchNote
        {list}
        addressHref={`${pageHref}#address`}
        busy={searching}
        onRetry={() => void search()}
      />
    {/if}
  {/if}
</fieldset>
