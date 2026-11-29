<script lang="ts">
  /**
   * The owner's decision for a stack saved before administration needed an
   * explicit owner opt-in: every plan of it is refused until the owner settles
   * the named privileged routes. Homelab prepares the exact settled StackSpec
   * per choice (server details `privileged_route_decision`); this card shows
   * what changes and submits the chosen one through the exact rollout retry.
   * Keeping administration reachable from outside needs a fresh second
   * factor: the Gateway sign-in runs once and the card submits again on
   * return. An agent sees the same preparation and is refused when it submits.
   */
  import { onMount } from "svelte";
  import { replaceState } from "$app/navigation";
  import { page } from "$app/state";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { startGatewayStepUp } from "#lib/auth/gateway-auth.js";
  import {
    retryStackRollout,
    type PrivilegedRouteDecision,
    type PrivilegedRouteNotice,
    type PrivilegedRouteOption,
  } from "#lib/api/stacks.js";

  interface Props {
    stackId: string;
    leaseId: string;
    decision: PrivilegedRouteDecision;
    onChanged?: () => void | Promise<void>;
  }

  let { stackId, leaseId, decision, onChanged }: Props = $props();

  const RESUME_PARAM = "route_decision";
  const RESUME_MARKER = "kombify.homelab.route-decision-resume";

  let selected = $state<string>("");
  let submitting = $state(false);
  let started = $state(false);
  let error = $state<string | null>(null);

  const options = $derived(decision.options ?? []);
  const option = $derived<PrivilegedRouteOption | undefined>(
    options.find((candidate) => candidate.choice === selected) ?? options[0],
  );

  function reasonCode(details: unknown): string {
    return details &&
      typeof details === "object" &&
      typeof (details as { reason_code?: unknown }).reason_code === "string"
      ? (details as { reason_code: string }).reason_code
      : "";
  }

  function noticeText(notice: PrivilegedRouteNotice): string {
    const hosts = (notice.routes ?? [])
      .map((route) => route.host)
      .filter((host): host is string => Boolean(host));
    const where = hosts.length
      ? hosts.join(", ")
      : tr("ui.privilegedRoute.routesFallback");
    return notice.ends_outside_reach
      ? tr("ui.privilegedRoute.notice.localOnly", { hosts: where })
      : tr("ui.privilegedRoute.notice.keepRemote", { hosts: where });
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

  /** Sign in again with the second factor; the return reopens this choice. */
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
    if (!chosen || submitting || started || !leaseId) return;
    submitting = true;
    error = null;
    try {
      await retryStackRollout(stackId, {
        lease_id: leaseId,
        candidate_spec: chosen.candidate_spec,
        owner_approved: true,
      });
      started = true;
      await onChanged?.();
    } catch (cause) {
      const parsed = parseApiError(cause);
      const reason = reasonCode(parsed.details);
      if (reason === "privileged_route_owner_step_up_required" && allowStepUp) {
        if (await stepUp(chosen)) return;
        error = tr("ui.privilegedRoute.stepUpUnavailable");
      } else if (reason === "privileged_route_owner_decision_person_only") {
        error = tr("ui.privilegedRoute.personOnly");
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

{#if option}
  <section
    data-kx="plate"
    class="p-5"
    aria-labelledby="privileged-route-title"
    data-testid="privileged-route-decision"
  >
    <h2
      id="privileged-route-title"
      class="text-lg font-semibold text-foreground"
    >
      {tr("ui.privilegedRoute.title")}
    </h2>
    <p class="mt-1 text-sm text-muted-foreground">
      {tr("ui.privilegedRoute.body")}
    </p>

    {#if options.length > 1}
      <div
        class="mt-4 inline-flex rounded-md border border-border bg-background p-0.5"
        role="radiogroup"
        aria-label={tr("ui.privilegedRoute.title")}
        data-testid="privileged-route-choices"
      >
        {#each options as candidate (candidate.choice)}
          <button
            type="button"
            role="radio"
            aria-checked={option.choice === candidate.choice}
            disabled={submitting || started}
            class="rounded px-3 py-1.5 text-xs font-medium transition-colors {option.choice ===
            candidate.choice
              ? 'bg-primary text-primary-foreground'
              : 'text-muted-foreground hover:text-foreground'}"
            data-testid="privileged-route-choice-{candidate.choice}"
            onclick={() => (selected = candidate.choice)}
          >
            {choiceLabel(candidate.choice)}
          </button>
        {/each}
      </div>
    {/if}

    <ul class="mt-4 flex flex-col gap-1.5" data-testid="privileged-route-notices">
      {#each option.notices as notice (notice.access_policy_ref)}
        <li class="text-sm text-foreground">{noticeText(notice)}</li>
      {/each}
    </ul>

    {#if error}
      <div class="mt-3"><ErrorCallout message={error} /></div>
    {/if}

    <div class="mt-4 flex justify-end">
      {#if started}
        <p
          data-kx="status"
          data-status="ok"
          class="text-sm"
          role="status"
          data-testid="privileged-route-started"
        >
          {tr("ui.privilegedRoute.started")}
        </p>
      {:else}
        <Button
          variant="primary"
          disabled={submitting || !leaseId}
          onclick={() => void submit()}
          testId="privileged-route-confirm"
        >
          {submitting
            ? tr("ui.privilegedRoute.working")
            : tr("ui.privilegedRoute.confirm")}
        </Button>
      {/if}
    </div>
  </section>
{/if}
