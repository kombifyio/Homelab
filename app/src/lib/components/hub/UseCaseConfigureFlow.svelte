<script lang="ts">
  import { onMount, tick } from "svelte";
  import { ArrowLeft } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { addressParam, keepInAddress } from "#lib/adoption/address-state.js";
  import {
    addSmartHomeHref,
    ANSWER_PARAM,
    parseExistingAnswer,
    SMART_HOME,
    type ExistingHomeAssistantAnswer,
  } from "#lib/adoption/existing-home-assistant.js";
  import ExistingHomeAssistantChoice from "#lib/components/ExistingHomeAssistantChoice.svelte";
  import HomeChangeNote from "#lib/components/plan/HomeChangeNote.svelte";
  import { homeChangesRefused } from "#lib/stores/features.js";
  import { homeChangeRefusal } from "#lib/support/plan.js";
  import { homeChangeRefusalText, parseApiError } from "#lib/api/errors.js";
  import { recheckPageAccount } from "#lib/auth/account-change.svelte.js";
  import {
    configureInstalledWorkload,
    getUseCaseConfiguration,
    type ConfigureInstalledWorkloadAccepted,
    type ConfigureInstalledWorkloadRequest,
    type PublicSettingValue,
    type UseCaseConfigurationView,
  } from "#lib/api/useCaseConfiguration.js";
  import {
    clearExtendWizardIdempotencyKey,
    mintExtendWizardIdempotencyKey,
  } from "#lib/wizard/idempotency-keys.js";
  import {
    appName,
    productName,
  } from "#lib/components/wizard/blueprint/names.js";
  import Button from "#lib/components/ui/Button.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import {
    noSettingsReason,
    settingProblem,
  } from "#lib/services/use-case-settings.js";
  import UseCaseRunProgress from "./UseCaseRunProgress.svelte";
  import UseCaseSettingField from "./UseCaseSettingField.svelte";

  let {
    stackId,
    preferredWorkload = "",
  }: { stackId: string; preferredWorkload?: string } = $props();
  type Profile = "compute" | "storage" | "accelerator";
  const profileKeys: Profile[] = ["compute", "storage", "accelerator"];
  let view = $state<UseCaseConfigurationView | null>(null);
  let loading = $state(true);
  let loadFailed = $state(false);
  /** Set when this account may not configure the homelab; trying again is no way on. */
  let forbidden = $state<string | null>(null);
  let useCaseId = $state("");
  let workloadRef = $state("");
  let profiles = $state<Partial<Record<Profile, string>>>({});
  let settings = $state<Record<string, PublicSettingValue>>({});
  let secretRefs = $state<Record<string, string>>({});
  let submitting = $state(false);
  let result = $state<ConfigureInstalledWorkloadAccepted | null>(null);
  let failure = $state<string | null>(null);
  let failureDetails = $state<string | null>(null);
  let refused = $state<ReturnType<typeof homeChangeRefusal>>(null);
  let stale = $state(false);
  let unfinished = $state(false);
  let controller: AbortController | undefined;
  const useCase = $derived(
    view?.use_cases.find((entry) => entry.id === useCaseId),
  );
  const workload = $derived(
    useCase?.workloads.find((entry) => entry.workload_ref === workloadRef),
  );
  const backHref = "/services?tab=use-cases";

  // The same question creation asks. The answer stays in the address, so
  // looking at an existing installation, or signing in, returns to it here.
  /** What the route reads its application from; signing in returns to it. */
  const WORKLOAD_PARAM = "workload";
  let answer = $state<ExistingHomeAssistantAnswer>(
    parseExistingAnswer(addressParam(ANSWER_PARAM)),
  );
  let asking = $state(false);
  let choiceHost = $state<HTMLElement>();
  const smartHome = $derived(
    view?.use_cases.find((entry) => entry.id === SMART_HOME),
  );
  function answerWith(next: ExistingHomeAssistantAnswer) {
    answer = next;
    keepInAddress(ANSWER_PARAM, next);
  }
  async function openChoice() {
    asking = true;
    await tick();
    choiceHost?.querySelector<HTMLElement>('input[type="radio"]')?.focus();
  }
  const request = $derived.by((): ConfigureInstalledWorkloadRequest | null => {
    if (!view?.expected_spec_hash || !workload) return null;
    const changed: ConfigureInstalledWorkloadRequest = {
      expected_spec_hash: view.expected_spec_hash,
    };
    for (const key of profileKeys) {
      const value = profiles[key];
      if (
        value &&
        value !== workload.profiles[key]?.current &&
        workload.profiles[key]?.options.includes(value)
      )
        changed[`${key}_profile`] = value;
    }
    const changedSettings: Record<string, PublicSettingValue> = {};
    for (const field of workload.settings) {
      const value = settings[field.key];
      if (
        value !== undefined &&
        typeof value === field.type &&
        (typeof value !== "number" || Number.isFinite(value)) &&
        (!field.options?.length ||
          field.options.some((option) => Object.is(option, value))) &&
        !Object.is(value, field.current)
      )
        changedSettings[field.key] = value;
    }
    if (Object.keys(changedSettings).length) changed.settings = changedSettings;
    // The field said what it opens up when the person turned it on.
    if (
      workload.settings.some(
        (field) => field.widens && changedSettings[field.key] === true,
      )
    )
      changed.owner_approved = true;
    const changedRefs: Record<string, string> = {};
    for (const field of workload.secret_refs) {
      const value = secretRefs[field.key];
      if (
        value &&
        value !== field.current &&
        field.options.includes(value) &&
        value.startsWith("secret://")
      )
        changedRefs[field.key] = value;
    }
    if (Object.keys(changedRefs).length) changed.secret_refs = changedRefs;
    return changed;
  });
  const hasChanges = $derived(
    request !== null && Object.keys(request).length > 1,
  );
  const editableSettings = $derived(
    workload?.settings.filter((field) =>
      ["string", "number", "boolean"].includes(field.type),
    ) ?? [],
  );
  // A value the person left alone never blocks the form, only a changed one.
  const invalid = $derived(
    editableSettings.some(
      (field) =>
        !Object.is(settings[field.key], field.current) &&
        settingProblem(field, settings[field.key]) !== undefined,
    ),
  );
  const hasFields = $derived(
    Boolean(
      workload &&
      (profileKeys.some((key) => workload.profiles[key]?.options.length) ||
        editableSettings.length ||
        workload.secret_refs.some((field) =>
          field.options.some((value) => value.startsWith("secret://")),
        )),
    ),
  );

  $effect(() => {
    const current = workload;
    profiles = current
      ? Object.fromEntries(
          profileKeys.flatMap((key) =>
            current.profiles[key]?.current
              ? [[key, current.profiles[key].current]]
              : [],
          ),
        )
      : {};
    settings = Object.fromEntries(
      (current?.settings ?? []).flatMap((field) =>
        field.current !== undefined ? [[field.key, field.current]] : [],
      ),
    );
    secretRefs = Object.fromEntries(
      (current?.secret_refs ?? []).flatMap((field) =>
        field.current ? [[field.key, field.current]] : [],
      ),
    );
    failure = null;
    failureDetails = null;
    unfinished = false;
    stale = false;
  });

  onMount(() => {
    void load();
    return () => controller?.abort();
  });

  async function load() {
    controller?.abort();
    const attempt = new AbortController();
    controller = attempt;
    loading = true;
    loadFailed = false;
    forbidden = null;
    try {
      const next = await getUseCaseConfiguration(stackId, attempt.signal);
      if (attempt.signal.aborted) return;
      await recheckPageAccount();
      if (attempt.signal.aborted) return;
      const requestedWorkload = workloadRef || preferredWorkload;
      if (
        requestedWorkload &&
        !next.use_cases.some((entry) =>
          entry.workloads.some(
            (member) => member.workload_ref === requestedWorkload,
          ),
        )
      ) {
        throw new Error("Selected workload is no longer installed");
      }
      const preferred = next.use_cases.find((entry) =>
        entry.workloads.some(
          (member) => member.workload_ref === requestedWorkload,
        ),
      );
      // A kept answer about Home Assistant belongs to Smart Home, wherever that
      // stands in the list; a named application still comes first.
      const answered = answer
        ? next.use_cases.find((entry) => entry.id === SMART_HOME)
        : undefined;
      const first = preferred ?? answered ?? next.use_cases[0];
      const member =
        first?.workloads.find(
          (entry) => entry.workload_ref === requestedWorkload,
        ) ?? first?.workloads[0];
      view = next;
      useCaseId = first?.id ?? "";
      workloadRef = member?.workload_ref ?? "";
      result = null;
    } catch (cause) {
      if (attempt.signal.aborted) return;
      view = null;
      const problem = parseApiError(cause);
      if (problem.isForbidden || problem.isNotFound) {
        await recheckPageAccount().catch(() => {});
        if (attempt.signal.aborted) return;
      }
      if (problem.isForbidden)
        forbidden = homeChangeRefusalText(cause) ?? tr("configure.refused");
      else loadFailed = true;
    } finally {
      if (!attempt.signal.aborted) loading = false;
    }
  }

  function chooseUseCase(id: string) {
    useCaseId = id;
    workloadRef =
      view?.use_cases.find((entry) => entry.id === id)?.workloads[0]
        ?.workload_ref ?? "";
    keepInAddress(WORKLOAD_PARAM, workloadRef);
  }

  function chooseWorkload(ref: string) {
    workloadRef = ref;
    keepInAddress(WORKLOAD_PARAM, ref);
  }

  async function apply() {
    if (
      !request ||
      !workload?.eligible ||
      !hasChanges ||
      invalid ||
      submitting ||
      stale
    )
      return;
    const submitted = request;
    const selected = workload.workload_ref;
    const scope = `configure:${stackId}:${selected}`;
    const key = mintExtendWizardIdempotencyKey(
      scope,
      JSON.stringify(submitted),
    );
    submitting = true;
    failure = null;
    failureDetails = null;
    refused = null;
    unfinished = false;
    try {
      result = await configureInstalledWorkload(
        stackId,
        selected,
        submitted,
        key,
      );
      clearExtendWizardIdempotencyKey(scope);
    } catch (cause) {
      const error = parseApiError(cause);
      refused = homeChangeRefusal(error);
      if (refused) return;
      const details =
        error.details && typeof error.details === "object"
          ? (error.details as { reason_code?: unknown })
          : undefined;
      stale =
        error.status === 409 &&
        details?.reason_code === "configuration_baseline_changed";
      // A failed change of a Modern Homelab is finished by its retry on the
      // dashboard before another change starts.
      unfinished =
        error.status === 409 &&
        details?.reason_code === "modern_change_unfinished";
      failure = tr(
        unfinished
          ? "modernChange.unfinished.body"
          : stale
            ? "configure.stale"
            : "configure.failed",
      );
      failureDetails = error.message;
    } finally {
      submitting = false;
    }
  }
</script>

{#snippet existingChoice()}
  {#if smartHome || answer || asking}
    <div bind:this={choiceHost} class="rounded-xl border border-border p-5">
      <ExistingHomeAssistantChoice
        selected={answer}
        onSelect={answerWith}
        context={{
          from: "configure",
          stack: stackId,
          workload: workload?.workload_ref,
        }}
        newNote={tr(
          smartHome
            ? "ui.existingHomeAssistant.choice.installed"
            : "ui.existingHomeAssistant.choice.add",
        )}
        newHref={smartHome ? undefined : addSmartHomeHref(stackId)}
        disabled={submitting}
      />
    </div>
  {:else}
    <Button
      variant="ghost"
      onclick={() => void openChoice()}
      testId="configure-ask-existing"
      >{tr("ui.existingHomeAssistant.choice.title")}</Button
    >
  {/if}
{/snippet}

<section
  class="mx-auto w-full max-w-4xl space-y-6 p-6 md:p-8"
  data-testid="configure-use-case-page"
  data-stack-id={stackId}
>
  <a
    href={backHref}
    class="inline-flex items-center gap-2 text-sm text-primary hover:underline"
    ><ArrowLeft size={16} class="rtl:rotate-180" aria-hidden="true" />{tr(
      "configure.back",
    )}</a
  >
  <header class="space-y-2">
    <h1 class="text-2xl font-semibold tracking-tight text-foreground">
      {tr("configure.title")}
    </h1>
    <p class="max-w-prose text-sm text-muted-foreground">
      {tr("configure.body")}
    </p>
  </header>
  {#if $homeChangesRefused && !result}
    <HomeChangeNote />
  {:else if loading}
    <LoadingNote label={tr("common.loading")} />
  {:else if forbidden}
    <ErrorCallout
      tone="info"
      message={forbidden}
      testId="configure-forbidden"
    />
  {:else if loadFailed}
    <ErrorCallout
      message={tr("configure.loadFailed")}
      onRetry={load}
      testId="configure-load-error"
    />
  {:else if !view?.use_cases.length}
    <p
      class="rounded-xl border border-dashed border-border p-5 text-sm text-muted-foreground"
      data-testid="configure-empty"
    >
      {tr("configure.empty")}
    </p>
    {@render existingChoice()}
  {:else if result}
    <section
      class="space-y-4 rounded-xl border border-border bg-card p-5"
      data-testid="configure-result"
      data-run-id={result.run_id}
    >
      <h2 class="text-lg font-semibold text-foreground">
        {useCase?.name} · {workloadRef}
      </h2>
      <p class="text-sm text-muted-foreground">{tr("configure.accepted")}</p>
      <UseCaseRunProgress {stackId} jobIds={result.job_ids} />
      <Button variant="secondary" onclick={load} testId="configure-review"
        >{tr("configure.review")}</Button
      >
    </section>
  {:else}
    <form
      onsubmit={(event) => {
        event.preventDefault();
        void apply();
      }}
      class="space-y-6"
      data-testid="configure-form"
    >
      <fieldset disabled={submitting} class="grid gap-4 sm:grid-cols-2">
        <label class="space-y-1.5 text-sm font-medium text-foreground">
          <span class="block">{tr("configure.useCase")}</span>
          <select
            class="w-full rounded-lg border border-border bg-background px-3 py-2"
            value={useCaseId}
            onchange={(event) => chooseUseCase(event.currentTarget.value)}
            data-testid="configure-use-case"
          >
            {#each view.use_cases as entry (entry.id)}<option value={entry.id}
                >{entry.name}</option
              >{/each}
          </select>
        </label>
        {#if useCase}
          <label class="space-y-1.5 text-sm font-medium text-foreground">
            <span class="block">{tr("configure.workload")}</span>
            <select
              class="w-full rounded-lg border border-border bg-background px-3 py-2"
              value={workloadRef}
              onchange={(event) => chooseWorkload(event.currentTarget.value)}
              data-testid="configure-workload"
            >
              {#each useCase.workloads as member (member.workload_ref)}<option
                  value={member.workload_ref}
                  >{appName(member.workload_ref, useCase.id)} · {productName(
                    member.alternative,
                  )}</option
                >{/each}
            </select>
          </label>
        {/if}
      </fieldset>
      {#if useCaseId === SMART_HOME}{@render existingChoice()}{/if}
      {#if workload}
        {#if !workload.eligible}
          <ErrorCallout
            tone="info"
            message={tr("configure.unavailable")}
            details={workload.reason_code ?? null}
            testId="configure-unavailable"
          />
        {/if}
        {#if !hasFields}
          <p
            class="text-sm text-muted-foreground"
            data-testid="configure-no-fields"
          >
            {noSettingsReason(workload)}
          </p>
        {:else}
          <fieldset
            disabled={submitting || !workload.eligible || stale}
            class="space-y-6"
          >
            {#if profileKeys.some((key) => workload.profiles[key]?.options.length)}
              <div
                class="grid gap-4 rounded-xl border border-border bg-card p-5 sm:grid-cols-3"
              >
                {#each profileKeys as key (key)}
                  {#if workload.profiles[key]?.options.length}
                    <label
                      class="space-y-1.5 text-sm font-medium text-foreground"
                    >
                      <span class="block">{tr(`configure.${key}`)}</span>
                      <select
                        class="w-full rounded-lg border border-border bg-background px-3 py-2"
                        value={profiles[key] ?? ""}
                        onchange={(event) => {
                          profiles[key] = event.currentTarget.value;
                        }}
                        data-testid={`configure-profile-${key}`}
                      >
                        <option value={workload.profiles[key].current ?? ""}
                          >{tr("configure.keep")}{workload.profiles[key].current
                            ? ` (${workload.profiles[key].current})`
                            : ""}</option
                        >
                        {#each workload.profiles[key].options.filter((value) => value !== workload.profiles[key].current) as option (option)}<option
                            value={option}>{option}</option
                          >{/each}
                      </select>
                    </label>
                  {/if}
                {/each}
              </div>
            {/if}
            {#if editableSettings.length}
              <section
                class="space-y-4 rounded-xl border border-border bg-card p-5"
                aria-labelledby="configure-settings-title"
              >
                <h2
                  id="configure-settings-title"
                  class="text-lg font-semibold text-foreground"
                >
                  {tr("configure.settings")}
                </h2>
                {#each editableSettings as field (field.key)}
                  <UseCaseSettingField
                    {field}
                    value={settings[field.key]}
                    onchange={(next) => {
                      settings[field.key] = next;
                    }}
                  />
                {/each}
              </section>
            {/if}
            {#if workload.secret_refs.some( (field) => field.options.some( (value) => value.startsWith("secret://") ) )}
              <section
                class="space-y-4 rounded-xl border border-border bg-card p-5"
                aria-labelledby="configure-secrets-title"
              >
                <h2
                  id="configure-secrets-title"
                  class="text-lg font-semibold text-foreground"
                >
                  {tr("configure.secrets")}
                </h2>
                {#each workload.secret_refs as field (field.key)}
                  {#if field.options.some( (value) => value.startsWith("secret://") )}
                    <label
                      class="block space-y-1.5 text-sm font-medium text-foreground"
                      ><span class="block">{field.key}</span>
                      <select
                        class="w-full rounded-lg border border-border bg-background px-3 py-2"
                        value={secretRefs[field.key] ?? ""}
                        onchange={(event) => {
                          secretRefs[field.key] = event.currentTarget.value;
                        }}
                        data-testid={`configure-secret-${field.key}`}
                      >
                        <option value={field.current ?? ""}
                          >{tr("configure.keep")}</option
                        >
                        {#each field.options.filter((value) => value !== field.current && value.startsWith("secret://")) as option (option)}<option
                            value={option}>{option}</option
                          >{/each}
                      </select>
                    </label>
                  {/if}
                {/each}
              </section>
            {/if}
          </fieldset>
        {/if}
        <p class="max-w-prose text-sm text-muted-foreground">
          {tr("configure.retain")}
          {#if editableSettings.length}{tr("configure.restart")}{/if}
        </p>
        {#if refused}<ErrorCallout
            tone="info"
            {...refused}
            testId="configure-refused"
          />{:else if failure && unfinished}<ErrorCallout
            title={tr("modernChange.unfinished.title")}
            message={failure}
            details={failureDetails}
            action={{
              href: "/dashboard",
              label: tr("modernChange.unfinished.open"),
            }}
            testId="configure-change-unfinished"
          />{:else if failure}<ErrorCallout
            message={failure}
            details={failureDetails}
            onRetry={stale ? load : null}
            testId="configure-error"
          />{/if}
        <div class="flex flex-wrap items-center gap-3">
          <Button
            type="submit"
            variant="primary"
            disabled={!hasChanges ||
              invalid ||
              !workload.eligible ||
              submitting ||
              stale}
            testId="configure-submit"
            >{tr(
              submitting ? "configure.submitting" : "configure.submit",
            )}</Button
          >
          {#if !hasChanges}<span class="text-sm text-muted-foreground"
              >{tr("configure.noChanges")}</span
            >{/if}
        </div>
      {/if}
    </form>
    {#if !smartHome}{@render existingChoice()}{/if}
  {/if}
</section>
