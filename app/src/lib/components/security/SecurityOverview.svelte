<script lang="ts">
  /**
   * Security overview (platform-d298i3; the route shows it only with the
   * flag `homelab.security.advisories`, default off): the known advisories across the homelab's applications, from the
   * verified StackKits application release feed the service pages already
   * read, and the organisation's security-update authorization. An
   * application kombify cannot verify, or one on a server without a live
   * connection, is `unknown`, never clear. The authorization starts nothing:
   * no tier acts on a server until its Terms text is legally approved.
   */
  import { onMount } from "svelte";
  import { ExternalLink, ShieldCheck } from "@lucide/svelte";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import { KfCardShell } from "@kombiverselabs/ui/card";
  import { isMessageKey, tr } from "#lib/i18n.svelte.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    listServiceApplicationsReport,
    type ApplicationAdvisory,
    type ServiceApplication,
  } from "#lib/api/services.js";
  import { listCanonicalServers, type CanonicalServer } from "#lib/api/registry.js";
  import {
    getSecurityUpdatePolicy,
    setSecurityUpdatePolicy,
    type SecurityUpdatePolicy,
    type SelectableSecurityUpdateTier,
  } from "#lib/api/securityUpdates.js";

  interface AdvisoryRow {
    key: string;
    application: ServiceApplication;
    server: string;
    advisory: ApplicationAdvisory;
    fix?: { version: string; tested: boolean };
  }

  interface UnknownRow {
    key: string;
    application: ServiceApplication;
    server: string;
  }

  const SEVERITY_ORDER = ["critical", "high", "medium", "low", "unknown"];
  const SELECTABLE_TIERS: readonly string[] = [
    "off",
    "advisory_only",
    "automatic_checked_fixes",
  ] satisfies SelectableSecurityUpdateTier[];

  let applications = $state<ServiceApplication[]>([]);
  let servers = $state<CanonicalServer[]>([]);
  let policy = $state<SecurityUpdatePolicy | null>(null);
  let loading = $state(true);
  let loadError = $state<string | null>(null);
  let saving = $state(false);
  let saveError = $state<string | null>(null);

  const tierItems = $derived(
    (policy?.tiers ?? [])
      .filter(
        (tier): tier is typeof tier & { tier: SelectableSecurityUpdateTier } =>
          tier.selectable && SELECTABLE_TIERS.includes(tier.tier),
      )
      .map((tier) => ({
        value: tier.tier,
        label: tr(`security.policy.${tier.tier}`),
        disabled: saving,
      })),
  );
  // A tier that would act on a server but is not admitted yet says so.
  const notActive = $derived(
    Boolean(
      policy &&
        policy.tiers.find((tier) => tier.tier === policy?.effective)
          ?.remote_action &&
        !policy.remote_action.admitted,
    ),
  );

  function serverOf(application: ServiceApplication): CanonicalServer | undefined {
    return servers.find(
      (server) =>
        server.id === application.server_id ||
        server.node_id === application.server_id ||
        server.worker_id === application.server_id,
    );
  }

  /** Verified release evidence on a connected server. */
  function evaluated(application: ServiceApplication): boolean {
    return (
      application.version?.evidence_status === "verified" &&
      serverOf(application)?.connection?.state === "connected"
    );
  }

  /**
   * Evaluated, and every advisory checked against the installed version;
   * anything else is listed as unknown, never as clear.
   */
  function observed(application: ServiceApplication): boolean {
    return (
      evaluated(application) &&
      (application.version?.advisories ?? []).every(
        (advisory) => advisory.affects === "installed",
      )
    );
  }

  const managed = $derived(applications.filter((application) => !application.system));

  const advisories = $derived.by((): AdvisoryRow[] => {
    const rows: AdvisoryRow[] = [];
    for (const application of managed) {
      if (!evaluated(application)) continue;
      const version = application.version;
      for (const advisory of version?.advisories ?? []) {
        if (advisory.affects !== "installed") continue;
        const fix = version?.security_fix?.advisories.includes(advisory.id)
          ? {
              version: version.security_fix.version,
              tested: version.security_fix.tested,
            }
          : advisory.fixed_version
            ? { version: advisory.fixed_version, tested: false }
            : undefined;
        rows.push({
          key: `${application.application_id}:${advisory.id}`,
          application,
          server: serverOf(application)?.name ?? "",
          advisory,
          fix,
        });
      }
    }
    const rank = (severity: string) => {
      const index = SEVERITY_ORDER.indexOf(severity);
      return index < 0 ? SEVERITY_ORDER.length : index;
    };
    return rows.sort(
      (a, b) =>
        rank(a.advisory.severity) - rank(b.advisory.severity) ||
        (b.advisory.cvss ?? 0) - (a.advisory.cvss ?? 0),
    );
  });

  const unknown = $derived(
    managed
      .filter((application) => !observed(application))
      .map(
        (application): UnknownRow => ({
          key: application.application_id,
          application,
          server: serverOf(application)?.name ?? "",
        }),
      ),
  );

  function severityLabel(severity: string): string {
    const key = `security.severity.${severity}`;
    return isMessageKey(key) ? tr(key) : tr("security.severity.unknown");
  }

  function severityClass(severity: string): string {
    switch (severity) {
      case "critical":
        return "bg-destructive/15 text-destructive";
      case "high":
        return "bg-warning/15 text-warning";
      default:
        return "bg-muted text-muted-foreground";
    }
  }

  // Advisories never wait on the policy: an unavailable policy only hides
  // its control.
  async function loadPolicy() {
    try {
      policy = await getSecurityUpdatePolicy();
    } catch {
      policy = null;
    }
  }

  async function load() {
    loading = true;
    void loadPolicy();
    try {
      const [report, serverList] = await Promise.all([
        listServiceApplicationsReport(),
        listCanonicalServers(),
      ]);
      applications = report.items;
      servers = serverList;
      loadError = null;
    } catch (cause) {
      loadError = parseApiError(cause).message || tr("security.advisories.loadFailed");
    } finally {
      loading = false;
    }
  }

  async function chooseTier(next: string) {
    if (!policy || saving || next === policy.tenant_default.tier) return;
    saving = true;
    saveError = null;
    try {
      policy = await setSecurityUpdatePolicy(next as SelectableSecurityUpdateTier);
    } catch (cause) {
      saveError = parseApiError(cause).message || tr("security.policy.saveFailed");
    } finally {
      saving = false;
    }
  }

  onMount(() => {
    void load();
  });
</script>

<div class="mx-auto max-w-5xl p-4 md:p-6" data-testid="security-page">
    <PageHeader title={tr("security.title")} />

    {#if loadError}
      <ErrorCallout
        class="mb-6"
        testId="security-error"
        message={loadError}
        onRetry={() => void load()}
        retrying={loading}
      />
    {/if}

    {#if policy}
      <KfCardShell
        tag="section"
        accent="muted"
        density="compact"
        class="mb-6"
        data-testid="security-policy"
        data-tier={policy.tenant_default.tier}
        data-remote-action={policy.remote_action.admitted ? "admitted" : "refused"}
      >
        <div class="flex flex-wrap items-center justify-between gap-3 p-4">
          <div class="flex items-center gap-2">
            <p class="text-sm font-medium text-foreground">
              {tr("security.policy.label")}
            </p>
            {#if notActive}
              <span
                class="rounded bg-muted px-1.5 py-px text-[11px] font-medium text-muted-foreground"
                data-testid="security-policy-not-active"
                >{tr("security.policy.notActive")}</span
              >
            {/if}
          </div>
          <SegmentedControl
            items={tierItems}
            value={policy.tenant_default.tier}
            label={tr("security.policy.label")}
            onchange={(next) => void chooseTier(next)}
          />
        </div>
        {#if saveError}
          <p class="px-4 pb-3 text-xs text-destructive" role="alert">{saveError}</p>
        {/if}
      </KfCardShell>
    {/if}

    {#if !loading && !loadError}
      <section aria-labelledby="security-advisories-title" data-testid="security-advisories">
        <div class="mb-3 flex items-baseline gap-2">
          <h2 id="security-advisories-title" class="text-base font-semibold text-foreground">
            {tr("security.advisories.title")}
          </h2>
          {#if advisories.length > 0}
            <span class="text-sm text-muted-foreground" data-testid="security-advisories-count"
              >{advisories.length}</span
            >
          {/if}
        </div>

        {#if advisories.length === 0 && unknown.length === 0}
          <div
            class="flex items-center gap-2 rounded-lg border border-border bg-muted/20 p-4 text-sm text-muted-foreground"
            data-testid="security-advisories-none"
          >
            <ShieldCheck class="h-4 w-4 text-success" aria-hidden="true" />
            {tr("security.advisories.none")}
          </div>
        {:else}
          <ul class="divide-y divide-border overflow-hidden rounded-lg border border-border">
            {#each advisories as row (row.key)}
              <li
                class="flex flex-wrap items-center gap-x-4 gap-y-2 bg-background px-4 py-3"
                data-testid="security-advisory"
                data-severity={row.advisory.severity}
              >
                <span
                  class="w-20 shrink-0 rounded px-1.5 py-px text-center text-[11px] font-semibold uppercase tracking-wide {severityClass(
                    row.advisory.severity,
                  )}">{severityLabel(row.advisory.severity)}</span
                >
                <div class="min-w-0 flex-1">
                  <a
                    class="text-sm font-medium text-foreground hover:underline"
                    href={`/services/${encodeURIComponent(row.application.application_id)}`}
                    >{row.application.display_name}</a
                  >
                  <p class="truncate text-xs text-muted-foreground">
                    {#if row.server}{row.server} · {/if}<span class="font-mono"
                      >{row.application.version?.current ?? ""}</span
                    >
                  </p>
                </div>
                {#if row.advisory.url}
                  <a
                    class="inline-flex items-center gap-1 font-mono text-xs text-primary hover:underline"
                    href={row.advisory.url}
                    target="_blank"
                    rel="noopener noreferrer"
                    >{row.advisory.id}{#if row.advisory.cvss !== undefined}
                      <span class="text-muted-foreground">{row.advisory.cvss.toFixed(1)}</span>
                    {/if}<ExternalLink class="h-3 w-3" aria-hidden="true" /></a
                  >
                {:else}
                  <span class="inline-flex items-center gap-1 font-mono text-xs text-foreground"
                    >{row.advisory.id}{#if row.advisory.cvss !== undefined}
                      <span class="text-muted-foreground">{row.advisory.cvss.toFixed(1)}</span>
                    {/if}</span
                  >
                {/if}
                <span class="w-36 shrink-0 text-right text-xs" data-testid="security-advisory-fix">
                  {#if row.fix}
                    <span class="font-medium text-foreground"
                      >{tr("security.advisories.fix", { version: row.fix.version })}</span
                    >
                    {#if row.fix.tested}
                      <span class="text-success"> · {tr("security.advisories.checked")}</span>
                    {/if}
                  {:else}
                    <span class="text-muted-foreground">{tr("security.advisories.noFix")}</span>
                  {/if}
                </span>
              </li>
            {/each}
            {#each unknown as row (row.key)}
              <li
                class="flex flex-wrap items-center gap-x-4 gap-y-2 bg-muted/20 px-4 py-3"
                data-testid="security-advisory-unknown"
              >
                <span
                  class="w-20 shrink-0 rounded bg-muted px-1.5 py-px text-center text-[11px] font-semibold uppercase tracking-wide text-muted-foreground"
                  >{tr("security.advisories.unknown")}</span
                >
                <div class="min-w-0 flex-1">
                  <a
                    class="text-sm font-medium text-foreground hover:underline"
                    href={`/services/${encodeURIComponent(row.application.application_id)}`}
                    >{row.application.display_name}</a
                  >
                  {#if row.server}
                    <p class="truncate text-xs text-muted-foreground">{row.server}</p>
                  {/if}
                </div>
              </li>
            {/each}
          </ul>
        {/if}
      </section>
    {/if}
  </div>
