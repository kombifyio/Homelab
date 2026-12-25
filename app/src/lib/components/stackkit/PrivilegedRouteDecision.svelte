<script module lang="ts">
  import type {
    PrivilegedRouteDecision as Decision,
    PrivilegedRouteOption as Option,
  } from "#lib/api/stacks.js";
  import { authStore as session } from "#lib/stores/auth.svelte.js";

  /**
   * Preselected is the choice that keeps the owner's way in from wherever they
   * are; a self-hosted control plane cannot confirm that one. Only what the
   * installed release confirmed counts, if there is any.
   */
  export function preselectedOption(decision?: Decision): Option | undefined {
    const all = decision?.options ?? [];
    const ready = all.filter((item) => item.correction === "ready");
    const notApplied = all.filter((item) => item.correction === "not_applied");
    const candidates = ready.length
      ? ready
      : notApplied.length
        ? notApplied
        : all;
    const choice =
      session.deploymentMode === "saas" ? "keep-remote" : "local-only";
    return candidates.find((item) => item.choice === choice) ?? candidates[0];
  }
</script>

<script lang="ts">
  /**
   * A server whose saved settings its current release no longer accepts refuses
   * every change to its apps until the owner accepts corrected values. The page
   * says so in one line with one button. The dialog behind it names the pages
   * concerned with their addresses and submits one choice for all of them: the
   * exact corrected StackSpec Homelab prepared (server details
   * `privileged_route_decision`), through the exact rollout retry. Without a
   * correction the installed release confirmed, the line says why instead.
   * While the server works on a choice, only the line shows; after a failed
   * attempt the owner can repeat or change it. Keeping a page reachable from outside needs a fresh second
   * factor: the Gateway sign-in runs once and the dialog submits again on
   * return. An agent sees the same preparation and is refused when it submits.
   */
  import { onMount } from "svelte";
  import { goto, replaceState } from "$app/navigation";
  import { page } from "$app/state";
  import { TriangleAlert } from "@lucide/svelte";
  import { Dialog, SegmentedControl } from "@kombiverselabs/ui/primitives";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { startGatewayStepUp } from "#lib/auth/gateway-auth.js";
  import {
    getOrCreateStackActionIdempotency,
    settleStackActionIdempotency,
  } from "#lib/idempotency/managed-runtime.js";
  import {
    deployStack,
    retryStackRollout,
    type PrivilegedRouteDecision,
    type PrivilegedRouteOption,
  } from "#lib/api/stacks.js";

  interface Props {
    stackId: string;
    stackName?: string;
    stackStatus?: string;
    leaseId: string;
    /** Absent when only the server itself reported the refusal. */
    decision?: PrivilegedRouteDecision;
    onChanged?: () => void | Promise<void>;
  }

  let {
    stackId,
    stackName = "",
    stackStatus = "",
    leaseId,
    decision,
    onChanged,
  }: Props = $props();

  const RESUME_PARAM = "route_decision";
  const RESUME_MARKER = "kombify.homelab.route-decision-resume";

  let open = $state(false);
  let selected = $state<string>("");
  let submitting = $state(false);
  let started = $state(false);
  let error = $state<string | null>(null);

  /** Only what the installed release confirmed for an applied server. */
  const readyOptions = $derived(
    leaseId && decision?.attempt !== "running"
      ? (decision?.options ?? []).filter((item) => item.correction === "ready")
      : [],
  );
  /**
   * A stack without an applied StackSpec can repeat its set-up with the
   * owner's chosen candidate only when it is neither already running nor
   * waiting on a failed settlement attempt.
   */
  const canRepeatSetup = $derived(
    Boolean(stackId) &&
      decision?.attempt !== "running" &&
      decision?.attempt !== "failed" &&
      !["running", "provisioning"].includes(stackStatus.trim().toLowerCase()),
  );
  const repeatOptions = $derived(
    !readyOptions.length && canRepeatSetup
      ? (decision?.options ?? []).filter(
          (item) => item.correction === "not_applied",
        )
      : [],
  );
  const options = $derived(
    readyOptions.length ? readyOptions : repeatOptions,
  );
  const option = $derived<PrivilegedRouteOption | undefined>(
    options.length
      ? (options.find((item) => item.choice === selected) ??
          preselectedOption(decision))
      : undefined,
  );
  const corrections = $derived(
    (decision?.options ?? []).map((item) => item.correction),
  );
  /** Homelab holds no applied StackSpec yet; repeating the set-up writes one. */
  const notApplied = $derived(!readyOptions.length && repeatOptions.length > 0);
  /** Offered nowhere here: the owner takes it on the server itself. */
  const elsewhere = $derived(
    (decision?.options ?? []).some((item) => item.correction === "on_server"),
  );
  const pages = $derived(option ? affectedPages(option) : []);

  const notice = $derived.by(() => {
    if (decision?.attempt === "running") {
      return tr("ui.privilegedRoute.started");
    }
    const lead = tr("ui.privilegedRoute.notice");
    if (readyOptions.length) {
      return decision?.attempt === "failed"
        ? `${lead} ${tr("ui.privilegedRoute.attemptFailed")}`
        : lead;
    }
    if (notApplied) {
      return `${lead} ${tr("ui.privilegedRoute.repeatSetupHint")}`;
    }
    if (
      !leaseId ||
      !corrections.length ||
      corrections.includes("not_applied")
    ) {
      return `${lead} ${tr("ui.privilegedRoute.noCorrection")}`;
    }
    if (corrections.includes("unverified")) {
      return `${lead} ${tr("ui.privilegedRoute.unverified")}`;
    }
    return corrections.includes("not_supported")
      ? `${lead} ${tr("ui.privilegedRoute.updateFirst")}`
      : `${lead} ${tr("ui.privilegedRoute.onServerOnly")}`;
  });

  function record(value: unknown): Record<string, unknown> {
    return value && typeof value === "object"
      ? (value as Record<string, unknown>)
      : {};
  }

  function pageName(privilege: unknown): string {
    switch (privilege) {
      case "vault":
        return tr("ui.privilegedRoute.page.vault");
      case "secrets":
        return tr("ui.privilegedRoute.page.secrets");
      case "recovery":
        return tr("ui.privilegedRoute.page.recovery");
      case "identity":
      case "sign-in":
        return tr("ui.privilegedRoute.page.accounts");
      default:
        return tr("ui.privilegedRoute.page.administration");
    }
  }

  /**
   * The pages one choice decides about, each with its addresses: the ones the
   * release refused and any other the same correction opens from outside.
   */
  function affectedPages(chosen: PrivilegedRouteOption) {
    const access = record(chosen.candidate_spec.access);
    const refs = new Set(chosen.notices.map((item) => item.access_policy_ref));
    for (const ref of Object.keys(access)) {
      const field = `access.${ref}.ownerRemoteOptIn`;
      if (
        chosen.changes?.some(
          (change) => change.field === field && change.proposed === true,
        )
      ) {
        refs.add(ref);
      }
    }
    const routes = Object.values(record(chosen.candidate_spec.routes)).map(
      record,
    );
    const named: Record<string, string[]> = {};
    for (const ref of refs) {
      const hosts = (named[pageName(record(access[ref]).privilege)] ??= []);
      const answered = [
        ...routes
          .filter((route) => route.accessPolicyRef === ref)
          .map((route) => route.host),
        ...chosen.notices
          .filter((item) => item.access_policy_ref === ref)
          .flatMap((item) => (item.routes ?? []).map((route) => route.host)),
      ];
      for (const host of answered) {
        if (typeof host === "string" && host && !hosts.includes(host)) {
          hosts.push(host);
        }
      }
    }
    return Object.entries(named);
  }

  function reasonCode(details: unknown): string {
    return details &&
      typeof details === "object" &&
      typeof (details as { reason_code?: unknown }).reason_code === "string"
      ? (details as { reason_code: string }).reason_code
      : "";
  }

  function choiceLabel(choice: string): string {
    return choice === "local-only"
      ? tr("ui.privilegedRoute.choice.localOnly")
      : tr("ui.privilegedRoute.choice.keepRemote");
  }

  /** A resume reopens at most ten minutes after the sign-in started. */
  const RESUME_MAX_AGE_MS = 10 * 60 * 1000;

  /** The exact submission a step-up was started for: stack, lease, choice
   * and the prepared candidate, so a changed candidate or lease after the
   * sign-in is only preselected, never submitted. */
  function marker(chosen: PrivilegedRouteOption): string {
    return JSON.stringify({
      stack: stackId,
      lease: leaseId,
      choice: chosen.choice,
      candidate: JSON.stringify(chosen.candidate_spec),
    });
  }

  function storage(): Storage | null {
    try {
      return typeof sessionStorage === "undefined" ? null : sessionStorage;
    } catch {
      return null;
    }
  }

  /** Sign in again with the second factor; the return reopens the dialog. */
  async function stepUp(chosen: PrivilegedRouteOption): Promise<boolean> {
    const params = new URLSearchParams(window.location.search);
    params.set(RESUME_PARAM, chosen.choice);
    try {
      storage()?.setItem(
        RESUME_MARKER,
        JSON.stringify({ submission: marker(chosen), at: Date.now() }),
      );
    } catch {
      // Without storage the owner confirms again after the sign-in.
    }
    let ok = false;
    try {
      ok = await startGatewayStepUp({
        returnTo: `${window.location.pathname}?${params.toString()}`,
      });
    } catch {
      ok = false;
    }
    if (!ok) {
      try {
        storage()?.removeItem(RESUME_MARKER);
      } catch {
        // Nothing stored.
      }
    }
    return ok;
  }

  async function submit(allowStepUp = true) {
    const chosen = option;
    if (!chosen || submitting || started) return;
    submitting = true;
    error = null;
    const isRepeat = notApplied;
    const store = isRepeat ? storage() : null;
    let attempt: ReturnType<typeof getOrCreateStackActionIdempotency> | null =
      null;
    try {
      if (isRepeat) {
        if (store) {
          try {
            attempt = getOrCreateStackActionIdempotency(
              store,
              stackId,
              "deploy",
            );
          } catch {
            // Storage quota or private mode must not block repeating set-up.
            attempt = null;
          }
        }
        const result = await deployStack(stackId, attempt?.key, {
          candidate_spec: chosen.candidate_spec,
          owner_approved: true,
        });
        if (store && attempt) {
          try {
            settleStackActionIdempotency(store, attempt, { status: 202 });
          } catch {
            // Best-effort cleanup.
          }
        }
        open = false;
        const params = new URLSearchParams();
        if (stackName) params.set("name", stackName);
        params.set("stack_id", stackId);
        if (result.job_id) params.set("job_id", result.job_id);
        params.set("phase", "rollout");
        await goto(`/stacks/creating?${params.toString()}`);
        return;
      }
      await retryStackRollout(stackId, {
        lease_id: leaseId,
        candidate_spec: chosen.candidate_spec,
        owner_approved: true,
      });
      started = true;
      open = false;
      await onChanged?.();
      // From here on the server details say how the choice fares.
      if (decision?.attempt) started = false;
    } catch (cause) {
      const parsed = parseApiError(cause);
      if (store && attempt) {
        try {
          settleStackActionIdempotency(store, attempt, parsed);
        } catch {
          // Best-effort cleanup.
        }
      }
      const reason = reasonCode(parsed.details);
      if (reason === "privileged_route_owner_step_up_required" && allowStepUp) {
        if (await stepUp(chosen)) return;
        error = tr("ui.privilegedRoute.stepUpUnavailable");
      } else if (reason === "privileged_route_owner_decision_person_only") {
        error = tr("ui.privilegedRoute.personOnly");
      } else if (reason === "privileged_route_owner_step_up_unavailable") {
        error = tr("ui.privilegedRoute.onServerOnly");
      } else {
        error = parsed.message;
      }
    } finally {
      submitting = false;
    }
  }

  onMount(() => {
    const url = new URL(window.location.href);
    const choice = url.searchParams.get(RESUME_PARAM);
    if (!choice) return;
    url.searchParams.delete(RESUME_PARAM);
    void replaceState(url, page.state).catch(() => undefined);
    let stored: { submission?: unknown; at?: unknown } | null = null;
    try {
      stored = JSON.parse(storage()?.getItem(RESUME_MARKER) ?? "null");
      storage()?.removeItem(RESUME_MARKER);
    } catch {
      stored = null;
    }
    const chosen = options.find((candidate) => candidate.choice === choice);
    if (!chosen) return;
    selected = choice;
    open = true;
    // Only a sign-in this browser started, minutes ago, for exactly this
    // stack, lease and prepared candidate submits again; anything else, a
    // crafted link included, only preselects the choice.
    const fresh =
      typeof stored?.at === "number" &&
      Date.now() - stored.at >= 0 &&
      Date.now() - stored.at < RESUME_MAX_AGE_MS;
    if (fresh && stored?.submission === marker(chosen)) void submit(false);
  });
</script>

{#if started}
  <ErrorCallout
    tone="success"
    message={tr("ui.privilegedRoute.started")}
    testId="privileged-route-started"
  />
{:else}
  <ErrorCallout
    class="flex-wrap items-center"
    tone={decision?.attempt === "running" ? "info" : "warning"}
    testId="privileged-route-decision"
  >
    <TriangleAlert class="size-4 shrink-0" aria-hidden="true" />
    <p
      class="min-w-0 flex-1 basis-56 text-sm text-foreground"
      data-testid="privileged-route-notice"
    >
      {notice}
    </p>
    {#if option}
      <Button
        variant="primary"
        onclick={() => (open = true)}
        testId={notApplied
          ? "privileged-route-repeat-setup"
          : "privileged-route-open"}
      >
        {notApplied
          ? tr("ui.privilegedRoute.repeatSetup")
          : tr("ui.privilegedRoute.open")}
      </Button>
    {/if}
  </ErrorCallout>
{/if}

{#if option}
  <Dialog
    {open}
    title={tr("ui.privilegedRoute.title")}
    closeLabel={tr("ui.common.close")}
    onclose={() => (open = false)}
  >
    <ul class="flex flex-col gap-3" data-testid="privileged-route-pages">
      {#each pages as [name, hosts] (name)}
        <li class="min-w-0">
          <p class="text-sm font-semibold text-foreground">{name}</p>
          {#each hosts as host (host)}
            <p class="text-xs break-words text-muted-foreground">
              <span dir="ltr">{host}</span>
            </p>
          {/each}
        </li>
      {/each}
    </ul>
    {#if options.length > 1}
      <SegmentedControl
        class="mt-5 w-fit flex-wrap rounded-lg border border-border"
        items={options.map((item) => ({
          value: item.choice,
          label: choiceLabel(item.choice),
          disabled: submitting,
        }))}
        value={option.choice}
        label={tr("ui.privilegedRoute.title")}
        onchange={(next) => (selected = next)}
      />
    {:else}
      <p class="mt-5 text-sm font-semibold text-foreground">
        {choiceLabel(option.choice)}
      </p>
    {/if}
    <p
      class="mt-2 text-sm text-foreground"
      aria-live="polite"
      data-testid="privileged-route-effect"
    >
      {option.choice === "local-only"
        ? tr("ui.privilegedRoute.effect.localOnly")
        : tr("ui.privilegedRoute.effect.keepRemote")}
    </p>
    {#if elsewhere}
      <p
        class="mt-2 text-xs text-muted-foreground"
        data-testid="privileged-route-elsewhere"
      >
        {tr("ui.privilegedRoute.onServerOnly")}
      </p>
    {/if}
    {#if error}
      <ErrorCallout class="mt-4" message={error} />
    {/if}
    {#snippet footer()}
      <Button
        variant="primary"
        disabled={submitting}
        onclick={() => void submit()}
        testId="privileged-route-confirm"
      >
        {submitting
          ? tr("ui.privilegedRoute.working")
          : tr("ui.privilegedRoute.confirm")}
      </Button>
    {/snippet}
  </Dialog>
{/if}
