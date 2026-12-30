<script lang="ts">
  /**
   * Additional custom domains served beside the homelab's primary sign-in
   * address (`GET/PUT /api/v1/stacks/{id}/routing`,
   * `DELETE /api/v1/stacks/{id}/routing/additional-domains/{domain}`,
   * `GET /api/v1/stacks/{id}/routing/targets`, plus per-domain TLS status from
   * `GET /api/v1/monitor/domains`).
   *
   * Feature-gated (403) or unsupported (404 without a routable target) states
   * hide gracefully without errors.
   */
  import { onDestroy, untrack } from "svelte";
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import {
    Globe,
    Plus,
    ShieldAlert,
    ShieldCheck,
    Trash2,
  } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import {
    getDomainMonitoring,
    type DomainMonitoringRow,
  } from "#lib/api/domain-monitoring.js";
  import { homeChangeRefusalText, parseApiError } from "#lib/api/errors.js";
  import {
    getStackRouting,
    isValidCustomDomain,
    listStackRoutingTargets,
    MAX_ADDITIONAL_DOMAINS,
    normalizeCustomDomainInput,
    putStackRouting,
    removeStackRoutingAdditionalDomain,
    STACK_ROUTING_MODE_CUSTOM_DOMAIN,
    type StackRoutingTarget,
    type StackRoutingView,
  } from "#lib/api/stack-routing.js";
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";

  interface Props {
    stackId: string;
    serverId: string;
    leaseId?: string;
    primaryDomainHint?: string;
    onChanged?: () => void;
  }

  let {
    stackId,
    serverId,
    leaseId = "",
    primaryDomainHint = "",
    onChanged,
  }: Props = $props();

  const POLL_INTERVAL_MS = 5_000;

  let view = $state<StackRoutingView | null>(null);
  let targets = $state<StackRoutingTarget[]>([]);
  let tlsByDomain = $state<Record<string, DomainMonitoringRow>>({});
  let loading = $state(true);
  let hidden = $state(false);
  let unreadable = $state<MessageKey | null>(null);
  let domainInput = $state("");
  let adding = $state(false);
  let removingDomain = $state<string | null>(null);
  let problem = $state("");
  let generation = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;

  const inputId = $derived(`additional-custom-domain-${serverId}`);
  const primaryDomain = $derived(
    (view?.desired.domain || primaryDomainHint || "").trim().toLowerCase(),
  );
  const additionalDomains = $derived(view?.desired.additional_domains ?? []);
  const pendingRemovals = $derived(
    view?.rollout.status === "pending"
      ? (view.desired.removed_additional_domains ?? [])
      : [],
  );
  const rolloutPending = $derived(
    view?.rollout.status === "pending" ||
      view?.desired.rollout_status === "pending",
  );
  const rolloutFailed = $derived(
    !rolloutPending &&
      (view?.rollout.status === "failed" ||
        view?.desired.rollout_status === "failed"),
  );
  const atLimit = $derived(additionalDomains.length >= MAX_ADDITIONAL_DOMAINS);
  const busy = $derived(adding || removingDomain !== null || rolloutPending);

  const resolvedTarget = $derived.by(() => {
    const exact = targets.find((item) => item.server_id === serverId);
    if (exact) return exact;
    if (targets.length === 1) return targets[0];
    return null;
  });

  function isLocalOnlyHint(domain: string): boolean {
    const clean = domain.trim().toLowerCase();
    return (
      !clean ||
      clean === "lab.home" ||
      clean.endsWith(".lab.home") ||
      clean === "invalid" ||
      clean.endsWith(".invalid")
    );
  }

  function reasonOf(cause: unknown): string | undefined {
    const details = parseApiError(cause).details as
      { reason_code?: string } | null | undefined;
    return details?.reason_code;
  }

  function schedulePoll(): void {
    clearTimeout(timer);
    if (rolloutPending) {
      timer = setTimeout(() => void refresh(true), POLL_INTERVAL_MS);
    }
  }

  async function loadMonitoring(
    mine: number,
    scopeServerId: string,
  ): Promise<void> {
    if (!scopeServerId) return;
    try {
      const report = await getDomainMonitoring(scopeServerId);
      if (mine !== generation) return;
      const nextMap: Record<string, DomainMonitoringRow> = {};
      for (const row of report.domains) {
        const key = row.domain.trim().toLowerCase();
        if (key) nextMap[key] = row;
      }
      tlsByDomain = nextMap;
    } catch {
      // TLS evidence is additive; unavailability must not block domain controls.
    }
  }

  async function refresh(fromPoll = false): Promise<void> {
    const mine = fromPoll ? generation : ++generation;
    const wasPending = rolloutPending;
    if (!fromPoll) {
      loading = true;
      unreadable = null;
    }

    const [routingResult, targetsResult] = await Promise.allSettled([
      getStackRouting(stackId),
      listStackRoutingTargets(stackId),
    ]);
    if (mine !== generation) return;

    if (targetsResult.status === "fulfilled") {
      targets = targetsResult.value;
    } else if (!fromPoll) {
      targets = [];
    }

    if (routingResult.status === "fulfilled") {
      view = routingResult.value;
      hidden = false;
      unreadable = null;
      loading = false;
      void loadMonitoring(mine, view.desired.server_id || serverId);
      if (wasPending && !rolloutPending) {
        onChanged?.();
      }
      schedulePoll();
      return;
    }

    const parsedRouting = parseApiError(routingResult.reason);
    if (parsedRouting.isForbidden) {
      view = null;
      hidden = true;
      unreadable = null;
      loading = false;
      return;
    }

    if (parsedRouting.isNotFound) {
      // No desired routing row exists yet for this stack. Keep the control
      // visible when routing targets are reachable (managed target or an
      // already-bound non-local primary address); otherwise hide gracefully.
      const targetsAvailable = targetsResult.status === "fulfilled";
      const hasManagedTarget = targetsAvailable && targets.length > 0;
      const hasPublicPrimary =
        targetsAvailable && !isLocalOnlyHint(primaryDomainHint);

      view = null;
      if (hasManagedTarget || hasPublicPrimary) {
        hidden = false;
        unreadable = null;
        void loadMonitoring(mine, serverId);
      } else {
        hidden = true;
        unreadable = null;
      }
      loading = false;
      return;
    }

    if (!fromPoll) {
      view = null;
      hidden = false;
      unreadable = "serverHome.domains.unreadable";
    }
    loading = false;
  }

  function mapMutationError(cause: unknown): string {
    const homeRefusal = homeChangeRefusalText(cause);
    if (homeRefusal) return homeRefusal;
    const parsed = parseApiError(cause);
    switch (reasonOf(cause)) {
      case "home_address_fixed":
        return tr("serverHome.domains.error.homeAddressFixed");
      case "routing_revision_conflict":
      case "routing_revision_mismatch":
        return tr("serverHome.domains.error.revisionConflict");
      case "routing_rollout_in_progress":
        return tr("serverHome.domains.error.rolloutInProgress");
      case "routing_unavailable":
        return tr("serverHome.domains.error.unavailable");
      case "routing_validation_failed":
        return parsed.message || tr("serverHome.domains.error.invalidDomain");
      default:
        if (parsed.isForbidden) return tr("serverHome.domains.error.forbidden");
        if (parsed.isNotFound) return tr("serverHome.domains.error.notFound");
        return parsed.message;
    }
  }

  async function addDomain(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (busy || atLimit) return;
    problem = "";

    const normalized = normalizeCustomDomainInput(domainInput);
    if (!isValidCustomDomain(normalized)) {
      problem = tr("serverHome.domains.error.invalidDomain");
      return;
    }
    if (
      normalized === primaryDomain ||
      additionalDomains.some(
        (entry) => entry.domain.trim().toLowerCase() === normalized,
      )
    ) {
      problem = tr("serverHome.domains.error.duplicate");
      return;
    }

    const targetServerId =
      view?.desired.server_id || resolvedTarget?.server_id || serverId;
    const targetLeaseId =
      view?.desired.lease_id || resolvedTarget?.lease_id || leaseId || "";
    if (!targetServerId) {
      problem = tr("serverHome.domains.error.notFound");
      return;
    }

    const mine = ++generation;
    clearTimeout(timer);
    adding = true;
    try {
      const next = await putStackRouting(
        stackId,
        {
          server_id: targetServerId,
          ...(targetLeaseId ? { lease_id: targetLeaseId } : {}),
          mode: STACK_ROUTING_MODE_CUSTOM_DOMAIN,
          domain: normalized,
          provenance: {
            source: "owner_ui",
            dns_provider: "external",
          },
          ensure_rollout: true,
        },
        {
          expectedRevision: view?.desired.revision,
        },
      );
      if (mine !== generation) return;
      view = next;
      domainInput = "";
      unreadable = null;
      void loadMonitoring(mine, next.desired.server_id || targetServerId);
      onChanged?.();
      schedulePoll();
    } catch (cause) {
      if (mine !== generation) return;
      const reason = reasonOf(cause);
      problem = mapMutationError(cause);
      if (
        reason === "routing_revision_conflict" ||
        reason === "routing_revision_mismatch" ||
        reason === "routing_rollout_in_progress"
      ) {
        await refresh(false);
      }
    } finally {
      if (mine === generation) adding = false;
    }
  }

  async function removeDomain(domain: string): Promise<void> {
    if (busy || !view) return;
    const confirmed = await confirmInApp({
      title: tr("serverHome.domains.confirmRemoveTitle", { domain }),
      message: tr("serverHome.domains.confirmRemoveBody", { domain }),
      confirmText: tr("serverHome.domains.confirmRemoveAction"),
      tone: "danger",
    });
    if (!confirmed) return;

    const mine = ++generation;
    clearTimeout(timer);
    removingDomain = domain;
    problem = "";
    try {
      const next = await removeStackRoutingAdditionalDomain(stackId, domain, {
        expectedRevision: view.desired.revision,
        ensureRollout: true,
      });
      if (mine !== generation) return;
      view = next;
      unreadable = null;
      void loadMonitoring(mine, next.desired.server_id || serverId);
      onChanged?.();
      schedulePoll();
    } catch (cause) {
      if (mine !== generation) return;
      const reason = reasonOf(cause);
      problem = mapMutationError(cause);
      if (
        reason === "routing_revision_conflict" ||
        reason === "routing_revision_mismatch" ||
        reason === "routing_rollout_in_progress"
      ) {
        await refresh(false);
      }
    } finally {
      if (mine === generation) removingDomain = null;
    }
  }

  type TlsBadge = {
    tone: "ok" | "warning" | "error" | "muted";
    label: string;
  };

  function tlsStatusFor(domain: string): TlsBadge {
    const row = tlsByDomain[domain.trim().toLowerCase()];
    if (!row || row.tls.state !== "known") {
      return { tone: "muted", label: tr("serverHome.domains.tlsPending") };
    }
    const expiresAt = row.tls.expires_at ? Date.parse(row.tls.expires_at) : NaN;
    if (Number.isFinite(expiresAt) && expiresAt <= Date.now()) {
      return { tone: "error", label: tr("serverHome.domains.tlsExpired") };
    }
    if (row.tls.valid === false) {
      return { tone: "error", label: tr("serverHome.domains.tlsInvalid") };
    }
    if (row.tls_drift.state === "drifted") {
      return { tone: "warning", label: tr("serverHome.domains.tlsDrift") };
    }
    if (row.tls.freshness === "stale") {
      return { tone: "warning", label: tr("serverHome.domains.tlsStale") };
    }
    if (row.tls.expires_at && Number.isFinite(expiresAt)) {
      return {
        tone: "ok",
        label: tr("serverHome.domains.tlsActiveUntil", {
          when: formatDateTime(row.tls.expires_at, { dateStyle: "medium" }),
        }),
      };
    }
    return { tone: "ok", label: tr("serverHome.domains.tlsActive") };
  }

  $effect(() => {
    void stackId;
    void serverId;
    untrack(() => {
      clearTimeout(timer);
      view = null;
      targets = [];
      tlsByDomain = {};
      hidden = false;
      unreadable = null;
      problem = "";
      domainInput = "";
      adding = false;
      removingDomain = null;
      void refresh(false);
    });
  });

  onDestroy(() => {
    generation += 1;
    clearTimeout(timer);
  });
</script>

{#if !hidden}
  <SettingsRow
    label={tr("serverHome.domains.label")}
    description={tr(unreadable ?? "serverHome.domains.description")}
    align="start"
    narrow="below"
  >
    <div class="grid w-full gap-3" data-testid="additional-domains-setting">
      {#if loading}
        <span class="text-sm text-muted-foreground" role="status">
          {tr("common.loading")}
        </span>
      {:else if unreadable}
        <div class="flex flex-wrap items-center gap-2">
          <span
            class="text-sm text-muted-foreground"
            role="status"
            data-testid="additional-domains-unreadable"
          >
            {tr(unreadable)}
          </span>
          <Button
            variant="secondary"
            size="sm"
            onclick={() => void refresh(false)}
          >
            {tr("common.retry")}
          </Button>
        </div>
      {:else}
        {#if primaryDomain}
          {@const primaryTls = tlsStatusFor(primaryDomain)}
          <div
            class="rounded-lg border border-border bg-card/50 p-3"
            data-testid="additional-domains-primary"
          >
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="flex min-w-0 items-center gap-2">
                <Globe
                  class="h-4 w-4 shrink-0 text-muted-foreground"
                  aria-hidden="true"
                />
                <a
                  class="truncate text-sm font-medium text-primary underline underline-offset-4"
                  href={`https://${primaryDomain}`}
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  {primaryDomain}
                </a>
                <span
                  class="rounded-full border border-border bg-muted px-2 py-0.5 text-xs font-medium text-muted-foreground"
                >
                  {tr("serverHome.domains.primaryBadge")}
                </span>
              </div>
              <span
                class="inline-flex items-center gap-1 text-xs {primaryTls.tone ===
                'ok'
                  ? 'text-success'
                  : primaryTls.tone === 'error'
                    ? 'text-destructive'
                    : primaryTls.tone === 'warning'
                      ? 'text-warning'
                      : 'text-muted-foreground'}"
                data-testid="additional-domains-primary-tls"
              >
                {#if primaryTls.tone === "ok"}
                  <ShieldCheck class="h-3.5 w-3.5" aria-hidden="true" />
                {:else if primaryTls.tone === "error" || primaryTls.tone === "warning"}
                  <ShieldAlert class="h-3.5 w-3.5" aria-hidden="true" />
                {/if}
                {primaryTls.label}
              </span>
            </div>
            <p class="mt-1 text-xs text-muted-foreground">
              {tr("serverHome.domains.primaryHint")}
            </p>
          </div>
        {/if}

        <div class="grid gap-2">
          <p class="text-xs font-medium text-muted-foreground">
            {tr("serverHome.domains.additionalHeading")}
          </p>
          {#if additionalDomains.length === 0}
            <p
              class="text-sm text-muted-foreground"
              data-testid="additional-domains-empty"
            >
              {tr("serverHome.domains.empty")}
            </p>
          {:else}
            <ul
              class="divide-y divide-border rounded-lg border border-border"
              data-testid="additional-domains-list"
            >
              {#each additionalDomains as item (item.domain)}
                {@const tls = tlsStatusFor(item.domain)}
                <li
                  class="flex flex-wrap items-center justify-between gap-2 p-3"
                  data-testid="additional-domain-row"
                >
                  <div class="min-w-0 flex-1">
                    <a
                      class="block truncate text-sm font-medium text-primary underline underline-offset-4"
                      href={`https://${item.domain}`}
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      {item.domain}
                    </a>
                    <span
                      class="mt-0.5 inline-flex items-center gap-1 text-xs {tls.tone ===
                      'ok'
                        ? 'text-success'
                        : tls.tone === 'error'
                          ? 'text-destructive'
                          : tls.tone === 'warning'
                            ? 'text-warning'
                            : 'text-muted-foreground'}"
                      data-testid="additional-domain-tls"
                    >
                      {#if tls.tone === "ok"}
                        <ShieldCheck class="h-3.5 w-3.5" aria-hidden="true" />
                      {:else if tls.tone === "error" || tls.tone === "warning"}
                        <ShieldAlert class="h-3.5 w-3.5" aria-hidden="true" />
                      {/if}
                      {tls.label}
                    </span>
                  </div>
                  <Button
                    variant="secondary"
                    size="sm"
                    disabled={busy}
                    testId={`additional-domain-remove-${item.domain}`}
                    onclick={() => void removeDomain(item.domain)}
                  >
                    <Trash2 class="h-3.5 w-3.5" aria-hidden="true" />
                    {removingDomain === item.domain
                      ? tr("serverHome.domains.removing")
                      : tr("serverHome.domains.remove")}
                  </Button>
                </li>
              {/each}
            </ul>
          {/if}
        </div>

        {#if pendingRemovals.length > 0}
          <p class="text-xs text-muted-foreground" role="status">
            {tr("serverHome.domains.removingPending", {
              domains: pendingRemovals.join(", "),
            })}
          </p>
        {/if}

        {#if rolloutPending}
          <LoadingNote
            label={tr("serverHome.domains.rolloutPending")}
            testid="additional-domains-rollout-pending"
          />
        {:else if rolloutFailed}
          <p
            class="text-sm text-destructive"
            role="alert"
            data-testid="additional-domains-rollout-failed"
          >
            {tr("serverHome.domains.rolloutFailed")}
          </p>
        {/if}

        {#if atLimit}
          <p class="text-xs text-muted-foreground">
            {tr("serverHome.domains.limitReached", {
              max: MAX_ADDITIONAL_DOMAINS,
            })}
          </p>
        {:else}
          <form
            class="flex flex-wrap items-center gap-2"
            onsubmit={(event) => void addDomain(event)}
            data-testid="additional-domains-add-form"
          >
            <label for={inputId} class="sr-only">
              {tr("serverHome.domains.inputLabel")}
            </label>
            <input
              id={inputId}
              type="text"
              autocomplete="off"
              autocapitalize="none"
              spellcheck={false}
              bind:value={domainInput}
              disabled={busy}
              placeholder={tr("serverHome.domains.inputPlaceholder")}
              data-testid="additional-domains-input"
              class="min-w-[14rem] flex-1 rounded-md border border-input bg-background px-3 py-1.5 text-sm text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring disabled:cursor-not-allowed disabled:opacity-50"
            />
            <Button
              type="submit"
              variant="secondary"
              size="sm"
              disabled={busy || domainInput.trim() === ""}
              testId="additional-domains-add-button"
            >
              <Plus class="h-4 w-4" aria-hidden="true" />
              {adding
                ? tr("serverHome.domains.adding")
                : tr("serverHome.domains.add")}
            </Button>
          </form>
        {/if}

        {#if problem}
          <p
            class="text-sm text-destructive"
            role="alert"
            data-testid="additional-domains-error"
          >
            {problem}
          </p>
        {/if}
      {/if}
    </div>
  </SettingsRow>
{/if}
