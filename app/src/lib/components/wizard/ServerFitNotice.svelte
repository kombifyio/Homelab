<script lang="ts">
  import { Button } from "@kombiverselabs/ui/primitives";
  import type { ManagedServerLocation } from "#lib/api/stacks.js";
  import type { ServerFit, ServerFitRecovery } from "#lib/api/unifier.js";
  import type { WizardPreviewState } from "#lib/wizard/WizardPreviewController.js";
  import { formatNumber, getLocale, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import { getEasyGoalQuestions } from "#lib/wizard/index.js";
  import { managedLocationPlace } from "#lib/wizard/managed-locations.js";
  import { managedProviderLabel, managedProviderPlace } from "#lib/wizard/managed-providers.js";
  import { useCaseTitle } from "#lib/wizard/creationGoalText.js";

  export type ServerFitTarget =
    | { server_id: string }
    | { provider_id: string; offering_id: string }
    | { source: "guard" | "ssh" | "substrate" | "install-command" | "existing"; host?: string };

  let {
    state: previewState,
    target,
    location,
    onrecovery,
    onrecheck,
  }: {
    state?: WizardPreviewState;
    target?: ServerFitTarget;
    /** The chosen place of a managed server; without it the package names its own. */
    location?: ManagedServerLocation;
    onrecovery?: (recovery: ServerFitRecovery) => void;
    onrecheck?: () => void;
  } = $props();

  // Previous or differently scoped results never describe the current choice.
  const fit = $derived.by<ServerFit | undefined>(() => {
    if (!target || previewState?.phase !== "resolved") return undefined;
    const result = previewState.result.server_fit;
    if (!result) return undefined;
    if ("server_id" in target)
      return result.server_id === target.server_id ? result : undefined;
    if ("provider_id" in target)
      return result.provider_id === target.provider_id &&
        result.offering_id === target.offering_id
        ? result
        : undefined;
    return result.capacity_origin !== "catalog_sku" ? result : undefined;
  });

  // Nothing is asked about a server here: no choice yet, or a run that asks no rating.
  const asked = $derived(
    Boolean(target && previewState && previewState.phase !== "idle"),
  );
  // "unknown": the check brought no answer for this server. It never blocks.
  const status = $derived(
    previewState?.phase === "loading"
      ? "checking"
      : (fit?.status ?? "unknown"),
  );

  const originKey = $derived.by(() => {
    if (!fit) return "wizard.server.fit.estimate";
    if (fit.capacity_origin === "catalog_sku")
      return "wizard.server.fit.origin.catalogSku";
    if (fit.capacity_origin === "unmeasured")
      return "wizard.server.fit.origin.unmeasured";
    if (fit.inventory_source === "ssh")
      return "wizard.server.fit.origin.observedSsh";
    if (fit.inventory_source === "substrate")
      return "wizard.server.fit.origin.observedSubstrate";
    if (fit.evidence === "observed" || fit.capacity_origin === "observed_inventory")
      return "wizard.server.fit.origin.observedGuard";
    return "wizard.server.fit.estimate";
  });

  const pendingKeys: Record<string, MessageKey> = {
    inventory_stale: "wizard.server.fit.pending.inventory_stale",
    inventory_unavailable: "wizard.server.fit.pending.inventory_unavailable",
    host_offline: "wizard.server.fit.pending.host_offline",
    usage_unobserved: "wizard.server.fit.pending.usage_unobserved",
    host_unmeasured: "wizard.server.fit.pending.host_unmeasured",
    ssh_unmeasured: "wizard.server.fit.pending.ssh_unmeasured",
    substrate_unmeasured: "wizard.server.fit.pending.substrate_unmeasured",
    server_unavailable: "wizard.server.fit.pending.server_unavailable",
    provider_package_unavailable:
      "wizard.server.fit.pending.provider_package_unavailable",
  };

  const statusHeadingKey = $derived.by<MessageKey>(() => {
    if (status !== "pending") return `wizard.server.fit.${status}`;
    if (
      fit?.capacity_origin === "observed_inventory" ||
      fit?.pending_reason === "host_offline" ||
      fit?.pending_reason === "inventory_stale" ||
      fit?.pending_reason === "inventory_unavailable" ||
      fit?.pending_reason === "usage_unobserved"
    ) {
      return "wizard.server.fit.pending.incomplete";
    }
    if (
      fit?.pending_reason === "ssh_unmeasured" ||
      fit?.pending_reason === "host_unmeasured" ||
      fit?.pending_reason === "substrate_unmeasured"
    ) {
      return "wizard.server.fit.pending.hardware";
    }
    return "wizard.server.fit.pending";
  });

  const pendingMessage = $derived.by(() => {
    if (status !== "pending" || !fit) return undefined;
    const key: MessageKey = fit.pending_reason
      ? (pendingKeys[fit.pending_reason] ?? "wizard.server.fit.pending.default")
      : "wizard.server.fit.pending.default";
    return tr(key);
  });

  /** Not connected yet: there is nothing a new check could find. */
  const awaitsConnection = $derived(
    status === "pending" &&
      Boolean(target && "source" in target) &&
      (fit?.pending_reason === "host_unmeasured" ||
        fit?.pending_reason === "ssh_unmeasured"),
  );
  const ownServer = $derived(Boolean(target && !("provider_id" in target)));

  const questions = getEasyGoalQuestions();
  const reasonKeys: Record<string, MessageKey> = {
    cpu: "wizard.server.fit.reason.cpu",
    selection_cpu: "wizard.server.fit.reason.cpu",
    memory: "wizard.server.fit.reason.memory",
    selection_memory: "wizard.server.fit.reason.memory",
    storage: "wizard.server.fit.reason.storage",
    selection_storage: "wizard.server.fit.reason.storage",
    cpu_architecture: "wizard.server.fit.reason.architecture",
    cpu_microarchitecture: "wizard.server.fit.reason.architecture",
    cpu_reservation: "wizard.server.fit.reason.cpu",
    accelerator: "wizard.server.fit.reason.accelerator",
    accelerator_vendor: "wizard.server.fit.reason.accelerator",
    accelerator_driver: "wizard.server.fit.reason.accelerator",
    catalog_footprint_unavailable: "wizard.server.fit.reason.footprint",
    selected_services: "wizard.server.fit.reason.footprint",
    base_stack_capacity: "wizard.server.fit.reason.foundation",
    usage: "wizard.server.fit.reason.usage",
    server_unavailable: "wizard.server.fit.reason.observation",
    host_unmeasured: "wizard.server.fit.reason.observation",
    ssh_unmeasured: "wizard.server.fit.reason.observation",
    substrate_unmeasured: "wizard.server.fit.reason.observation",
    no_goals: "wizard.server.fit.reason.goals",
    provider_package_unavailable: "wizard.server.fit.reason.package",
    profile_unsupported: "wizard.server.fit.reason.profile",
    photo_backend_unavailable: "wizard.server.fit.reason.backend",
    entitlement_required: "wizard.server.fit.reason.entitlement",
  };

  const reasons = $derived.by(() => {
    const facts = fit
      ? [
          ...(fit.deficits ?? []).map((reason) => ({
            ...reason,
            kind: "deficit" as const,
          })),
          // The sentence of a pending check already names its reason.
          ...(fit.unknowns ?? [])
            .filter(
              (reason) =>
                status !== "pending" ||
                reason.code !== fit.pending_reason ||
                !(reason.code in pendingKeys),
            )
            .map((reason) => ({
              ...reason,
              kind: "unconfirmed" as const,
            })),
        ]
      : [];
    const seen: string[] = [];
    return facts.filter((reason) => {
      const key = JSON.stringify([
        reason.kind,
        reasonKeys[reason.code] ?? "wizard.server.fit.reason.other",
        reason.goal,
        reason.required,
        reason.available,
        reason.unit,
      ]);
      if (seen.includes(key)) return false;
      seen.push(key);
      return true;
    });
  });

  function fmt(value: number): string {
    return formatNumber(value, { maximumFractionDigits: 1 });
  }

  let confirmLostFunctions = $state(false);
  const recoveryResetKey = $derived(
    fit?.recovery
      ? `${fit.status}:${fit.provider_id ?? ""}:${fit.offering_id ?? ""}:${fit.server_id ?? ""}:${fit.recovery.action}:${fit.recovery.profile ?? ""}:${fit.recovery.goal ?? ""}`
      : "",
  );
  $effect(() => {
    void recoveryResetKey;
    confirmLostFunctions = false;
  });

  function recoveryLabel(recovery: ServerFitRecovery): string {
    switch (recovery.action) {
      case "use_owned_server":
        return tr("wizard.server.fit.recovery.useOwnedServer", {
          server: recovery.server_name || recovery.server_id || "",
        });
      case "switch_provider":
        return tr("wizard.server.fit.recovery.switchProvider", {
          provider: managedProviderLabel(recovery.provider_id),
          sku: recovery.offering_sku || recovery.offering_name || "",
        });
      case "switch_offering": {
        const offering = recovery.offering_name || recovery.offering_id || "";
        return recovery.offering_sku
          ? tr("wizard.server.fit.recovery.switchOffering", {
              offering,
              sku: recovery.offering_sku,
            })
          : tr("wizard.server.fit.recovery.switchOfferingNoSku", { offering });
      }
      case "switch_profile":
        return recovery.profile === "immich-lite"
          ? tr("wizard.server.fit.recovery.switchProfileLite")
          : recovery.profile === "ente-photos"
            ? tr("wizard.server.fit.recovery.switchProfileEnte")
            : tr("wizard.server.fit.recovery.switchProfileStandard");
      case "omit_use_case":
        return tr("wizard.server.fit.recovery.omitUseCase", {
          useCase: recovery.goal ? useCaseTitle(recovery.goal) : "",
        });
      case "refresh_inventory":
        return tr("wizard.server.fit.recovery.refreshInventory");
      default:
        return tr("wizard.server.fit.recovery.reviewSelection");
    }
  }

  function requiresLostFunctionConfirmation(recovery: ServerFitRecovery): boolean {
    return (
      recovery.action === "switch_profile" &&
      (recovery.profile === "immich-lite" || recovery.profile === "ente-photos")
    );
  }

  function triggerRecovery(recovery: ServerFitRecovery) {
    if (requiresLostFunctionConfirmation(recovery) && !confirmLostFunctions) {
      return;
    }
    if (recovery.action === "refresh_inventory" && onrecheck) {
      onrecheck();
      return;
    }
    confirmLostFunctions = false;
    onrecovery?.(recovery);
  }
</script>

{#if asked}
<section
  class="fit"
  data-testid="server-hardware-fit"
  data-fit-status={status}
  data-fit-origin={fit?.capacity_origin ?? ""}
  aria-live="polite"
>
  <header class="fit-header">
    <strong>{tr(statusHeadingKey)}</strong>
    {#if fit && status !== "checking" && fit.capacity_origin !== "unmeasured"}
      <span class="fit-origin">{tr(originKey)}</span>
    {/if}
  </header>

  {#if fit && status !== "checking"}
    {#if (fit.sku || fit.template) && fit.location}
      <p class="fit-package" data-testid="server-fit-package">
        {tr("wizard.server.fit.packageLine", {
          sku: fit.sku || fit.template || "",
          region: location
            ? managedLocationPlace(location, getLocale())
            : managedProviderPlace(fit.provider_id, getLocale(), fit.location),
        })}
      </p>
    {/if}
    {#if fit.specs && (fit.specs.cpu_cores || fit.specs.memory_mb || fit.specs.disk_gb)}
      <p>
        {tr("wizard.server.fit.specs", {
          cpu: fit.specs.cpu_cores,
          memory: fit.specs.memory_mb / 1024,
          disk: fit.specs.disk_gb,
        })}
      </p>
    {/if}
    {#if fit.budget}
      <p data-testid="server-fit-budget">
        {tr("wizard.server.fit.budget", {
          cpu: fmt(fit.budget.total_cpu_cores),
          ram: fmt(fit.budget.total_ram_gib),
          disk: fmt(fit.budget.total_storage_gb),
        })}
      </p>
      {#if fit.budget.external_data_mount && fit.budget.external_data_volume_gb}
        <p>
          {tr("wizard.server.fit.externalVolume", {
            mount: fit.budget.external_data_mount,
            size: fit.budget.external_data_volume_gb,
          })}
        </p>
      {/if}
    {/if}
    {#if pendingMessage}
      <p class="pending-note" data-testid="server-fit-pending-reason">
        {pendingMessage}
        {#if ownServer}{tr("wizard.server.fit.mayContinue")}{/if}
      </p>
    {/if}
    {#if fit.memory_peak?.status === "unknown" && status !== "pending"}
      <p>{tr("wizard.server.fit.peakUnknown")}</p>
    {:else if fit.memory_peak?.status === "available" && fit.memory_peak.warning}
      <p class="peak-warning" data-testid="server-memory-peak-warning">
        {tr("wizard.server.fit.peakWarning", {
          estimated: fit.memory_peak.estimated_gib,
          available: fit.memory_peak.available_gib,
        })}
        {tr("wizard.server.fit.peakAction")}
      </p>
    {/if}
    {#if reasons.length}
      <ul>
        {#each reasons as reason (reason)}
          {@const goalQuestion = reason.goal
            ? questions.find((question) => question.configKey === reason.goal)
            : undefined}
          <li>
            {#if goalQuestion}
              <strong>{tr(goalQuestion.titleKey)}:</strong>
            {/if}
            {tr(`wizard.server.fit.${reason.kind}`, {
              reason: tr(
                reasonKeys[reason.code] ?? "wizard.server.fit.reason.other",
              ),
            })}
            {#if reason.required != null && reason.available != null}
              ({tr("wizard.server.fit.amounts", {
                required: reason.required,
                available: reason.available,
                unit: reason.unit ?? "",
              })})
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  {/if}

  {#if status !== "checking"}
    {#if fit && status !== "pending"}
      <p class="scope-note">
        {tr(
          fit.scope === "whole_stack"
            ? "wizard.server.fit.wholeStackNote"
            : "wizard.server.fit.projected",
        )}
      </p>
    {/if}
    {#if awaitsConnection}
      <!-- Homelab checks it by itself once it is connected. -->
    {:else if fit?.recovery && status !== "fits" && (onrecovery || (fit.recovery.action === "refresh_inventory" && onrecheck))}
      {@const recovery = fit.recovery}
      {@const needsConfirm = requiresLostFunctionConfirmation(recovery)}
      <div class="fit-recovery" data-testid="server-fit-recovery">
        {#if needsConfirm}
          <p class="lost-functions-note">
            {tr("wizard.server.fit.recovery.lostFunctionsNote")}
          </p>
          <label class="confirm-change">
            <input
              type="checkbox"
              data-testid="server-fit-confirm-lost-functions"
              bind:checked={confirmLostFunctions}
            />
            <span>{tr("wizard.server.fit.recovery.confirmChange")}</span>
          </label>
        {/if}
        <Button
          size="sm"
          variant="secondary"
          disabled={needsConfirm && !confirmLostFunctions}
          onclick={() => triggerRecovery(recovery)}
        >
          {recoveryLabel(recovery)}
        </Button>
        <span class="retained-note">{tr("wizard.server.fit.choicesRetained")}</span>
      </div>
    {:else if status === "unknown"}
      <p>{tr("wizard.server.fit.unknownMeaning")}</p>
      {#if onrecheck}
        <div class="fit-recovery">
          <Button
            size="sm"
            variant="secondary"
            onclick={() => onrecheck?.()}
          >
            {tr("wizard.server.fit.recovery.refreshInventory")}
          </Button>
        </div>
      {/if}
    {:else if status !== "fits"}
      <p>
        {tr(
          status === "does_not_fit"
            ? "wizard.server.fit.actionChange"
            : "wizard.server.fit.actionCheck",
        )}
      </p>
    {/if}
  {/if}
</section>
{/if}

<style>
  .fit {
    border: 1px solid var(--border);
    border-radius: var(--radius-panel, 18px);
    padding: 16px 18px;
    background: var(--card);
    font-size: 13px;
    line-height: 1.6;
  }
  .fit[data-fit-status="does_not_fit"] {
    border-color: var(--destructive);
  }
  .fit[data-fit-status="tight"] {
    border-color: var(--warning, var(--primary));
  }
  .fit-header {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    justify-content: space-between;
    gap: 6px 12px;
  }
  .fit-origin {
    font-size: 11px;
    color: var(--muted-foreground);
  }
  .fit-package {
    color: var(--foreground);
    font-weight: 500;
  }
  .fit .peak-warning,
  .fit .pending-note {
    color: var(--foreground);
  }
  .fit p,
  .fit ul {
    color: var(--muted-foreground);
    margin-top: 6px;
  }
  .fit ul {
    padding-inline-start: 20px;
    list-style: disc;
  }
  .scope-note {
    font-size: 12px;
  }
  .fit-recovery {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 12px;
    margin-top: 12px;
  }
  .retained-note {
    font-size: 11px;
    color: var(--muted-foreground);
  }
  .lost-functions-note {
    width: 100%;
    font-size: 12px;
    color: var(--foreground);
  }
  .confirm-change {
    width: 100%;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12px;
    color: var(--foreground);
    cursor: pointer;
  }
</style>
