<script lang="ts">
  import { tr, getLocale, localeDirection } from "#lib/i18n.svelte.js";
  import { formatRelative } from "#lib/dashboard/time.js";
  import {
    Download,
    Globe,
    History,
    KeyRound,
    Printer,
    RefreshCw,
    ShieldCheck,
    DatabaseBackup,
    TriangleAlert,
    Users,
    Wifi,
  } from "@lucide/svelte";
  import type { Component } from "svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import GuardBackupHistory from "./GuardBackupHistory.svelte";
  import GuardDiagnostics from "./GuardDiagnostics.svelte";
  import { formatTime } from "./guard-panel-format.js";
  import GuardStateMark from "./GuardStateMark.svelte";
  import GuardOutcomes from "./GuardOutcomes.svelte";
  import GuardReachControl from "./GuardReachControl.svelte";
  import GuardIdentityUpgrade from "./GuardIdentityUpgrade.svelte";
  import GuardReinstall from "./GuardReinstall.svelte";
  import GuardStackKitsUpdate from "./GuardStackKitsUpdate.svelte";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    collectGuardEvidence,
    newRotationKey,
    rotateGuardCredential,
    type GuardCredentialRotation,
  } from "#lib/api/guard.js";
  import {
    detachSelfOwnedServer,
    type CanonicalServer,
  } from "#lib/api/registry.js";
  import { runStackKitLifecycleOperation } from "#lib/api/stacks.js";
  import {
    protectionNotices,
    readGuardAssessment,
    type GuardFact,
    type GuardFactKey,
  } from "#lib/guard/facts.js";
  import { renderGuardMessage } from "#lib/guard/render.js";
  import {
    buildGuardReport,
    renderGuardReportHtml,
    reportFileName,
  } from "#lib/guard/report.js";

  interface Props {
    server: CanonicalServer | null;
    /** Worker capability map from the server detail payload, when held. */
    capabilities?: unknown;
    serverName: string;
    stackId?: string;
    agentId?: string;
    /** The page's own verdict that this server may be detached by its owner. */
    canDetach?: boolean;
    /** The page holds a correction for settings the server no longer accepts. */
    settingsRefused?: boolean;
    /** Reread the read model after an action changed something. */
    onChanged?: () => void | Promise<void>;
    onDetached?: () => void | Promise<void>;
  }

  let {
    server,
    capabilities,
    serverName,
    stackId,
    agentId,
    canDetach = false,
    onChanged,
    onDetached,
  }: Props = $props();

  // Keep relative observation timestamps fresh on screen.
  let now = $state(Date.now());
  $effect(() => {
    const timer = setInterval(() => (now = Date.now()), 30_000);
    return () => clearInterval(timer);
  });

  const evidence = $derived(collectGuardEvidence(server, capabilities));
  const assessment = $derived(readGuardAssessment(server));
  const notices = $derived(protectionNotices(assessment));

  const ICONS: Record<GuardFactKey, Component> = {
    bound: KeyRound,
    connected: Wifi,
    operations: History,
    configuration: ShieldCheck,
    updated: RefreshCw,
    recoverable: DatabaseBackup,
    reachable: Globe,
  };

  const say = (message: Parameters<typeof renderGuardMessage>[0]) =>
    renderGuardMessage(message, tr, formatTime);

  function observedLabel(fact: GuardFact): string {
    return fact.observedAt
      ? tr("guard.observed", { when: formatRelative(fact.observedAt, now) })
      : tr("guard.noObservation");
  }

  // ----- verify now ---------------------------------------------------------
  const verifyAvailable = $derived(
    Boolean(stackId && agentId && server?.stack_actions?.includes("verify")),
  );
  let verifyState = $state<
    | { kind: "idle" }
    | { kind: "running" }
    | { kind: "accepted"; job: string; at: string }
    | { kind: "error"; message: string }
  >({ kind: "idle" });

  async function verifyNow() {
    if (!stackId || !agentId || verifyState.kind === "running") return;
    verifyState = { kind: "running" };
    try {
      const accepted = await runStackKitLifecycleOperation(stackId, {
        operation: "verify",
        agent_id: agentId,
      });
      verifyState = {
        kind: "accepted",
        job: accepted.job_id,
        at: new Date().toISOString(),
      };
      await onChanged?.();
    } catch (cause) {
      verifyState = { kind: "error", message: parseApiError(cause).message };
    }
  }

  // ----- rotate credential --------------------------------------------------
  const rotateListed = $derived(
    server?.allowed_actions?.includes("rotate_credentials") === true,
  );
  const credentialGeneration = $derived(evidence.worker.credential_generation);
  let rotateStep = $state<"idle" | "confirming" | "running" | "done">("idle");
  let rotateError = $state<string | null>(null);
  let rotation = $state<GuardCredentialRotation | null>(null);
  let rotationKey = "";
  let tokenCopied = $state(false);

  function beginRotate() {
    rotateError = null;
    rotationKey = newRotationKey();
    rotateStep = "confirming";
  }

  async function confirmRotate() {
    if (!server || credentialGeneration === undefined) return;
    rotateStep = "running";
    rotateError = null;
    try {
      rotation = await rotateGuardCredential(
        server.id,
        credentialGeneration,
        rotationKey,
      );
      rotateStep = "done";
      await onChanged?.();
    } catch (cause) {
      rotateError = parseApiError(cause).message;
      rotateStep = "confirming";
    }
  }

  async function copyToken() {
    if (!rotation?.agent_token) return;
    try {
      await navigator.clipboard.writeText(rotation.agent_token);
      tokenCopied = true;
      setTimeout(() => (tokenCopied = false), 2000);
    } catch {
      rotateError = tr("guard.rotate.copyFailed");
    }
  }

  /** Drop the one-time credential from memory; it cannot be shown again. */
  function dismissRotation() {
    rotation = null;
    rotateStep = "idle";
    tokenCopied = false;
  }

  // ----- detach -------------------------------------------------------------
  let detachStep = $state<"idle" | "confirming" | "running">("idle");
  let detachError = $state<string | null>(null);

  async function confirmDetach() {
    if (!server) return;
    detachStep = "running";
    detachError = null;
    try {
      await detachSelfOwnedServer(server.id);
      await onDetached?.();
      detachStep = "idle";
    } catch (cause) {
      detachError = parseApiError(cause).message;
      detachStep = "confirming";
    }
  }

  // ----- evidence report ----------------------------------------------------
  let reportError = $state<string | null>(null);
  let reportBusy = $state(false);

  async function makeReport() {
    return buildGuardReport({
      server: { id: server?.id ?? "", name: serverName },
      evidence,
      assessment,
      generatedAt: new Date(),
      locale: getLocale(),
      translate: tr,
    });
  }

  async function downloadReport() {
    reportBusy = true;
    reportError = null;
    try {
      const report = await makeReport();
      const url = URL.createObjectURL(
        new Blob([JSON.stringify(report, null, 2)], {
          type: "application/json",
        }),
      );
      const link = document.createElement("a");
      link.href = url;
      link.download = reportFileName(report);
      document.body.appendChild(link);
      link.click();
      link.remove();
      setTimeout(() => URL.revokeObjectURL(url), 60_000);
    } catch {
      reportError = tr("guard.report.failed");
    } finally {
      reportBusy = false;
    }
  }

  async function openPrintable() {
    reportBusy = true;
    reportError = null;
    try {
      const report = await makeReport();
      const html = renderGuardReportHtml(
        report,
        tr,
        localeDirection(getLocale()),
      );
      const url = URL.createObjectURL(new Blob([html], { type: "text/html" }));
      window.open(url, "_blank");
      setTimeout(() => URL.revokeObjectURL(url), 60_000);
    } catch {
      reportError = tr("guard.report.failed");
    } finally {
      reportBusy = false;
    }
  }
</script>

<section
  class="mb-6 rounded-xl border border-border bg-card p-5"
  aria-labelledby="guard-panel-title"
  data-testid="guard-panel"
  data-overall={assessment.overall}
>
  <header class="flex flex-wrap items-start justify-between gap-3">
    <div class="min-w-0">
      <div class="flex items-center gap-2">
        <ShieldCheck class="h-5 w-5 shrink-0 text-primary" aria-hidden="true" />
        <h2
          id="guard-panel-title"
          class="text-lg font-semibold text-foreground"
        >
          {tr("guard.name")}
        </h2>
      </div>
      <p class="mt-1 max-w-2xl text-sm text-muted-foreground">
        {tr("guard.promise")}
      </p>
    </div>
    <div
      class="flex flex-col items-end gap-1 text-end"
      data-testid="guard-overall"
    >
      <span
        class="inline-flex items-center gap-1.5 text-sm font-semibold {assessment.overall ===
        'ready'
          ? 'text-success'
          : assessment.overall === 'attention'
            ? 'text-warning'
            : 'text-muted-foreground'}"
      >
        {#if assessment.overall === "attention"}
          <TriangleAlert class="h-4 w-4" aria-hidden="true" />
        {/if}
        {tr(`guard.overall.${assessment.overall}`)}
      </span>
      <span class="text-xs text-muted-foreground">
        {tr("guard.overall.count", {
          ok: assessment.okCount,
          total: assessment.facts.length,
        })}
      </span>
    </div>
  </header>

  {#if !server}
    <p class="mt-3 text-xs text-warning" role="status">
      {tr("guard.serverUnavailable")}
    </p>
  {/if}

  <ul class="mt-4 divide-y divide-border rounded-lg border border-border">
    {#each assessment.facts as fact (fact.key)}
      {@const Icon = ICONS[fact.key]}
      <li
        class="grid gap-x-4 gap-y-1 p-3 sm:grid-cols-[13rem_minmax(0,1fr)]"
        data-testid="guard-fact"
        data-fact={fact.key}
        data-state={fact.state}
      >
        <div class="flex min-w-0 flex-col gap-1">
          <span
            class="flex items-center gap-2 text-sm font-medium text-foreground"
          >
            <Icon
              class="h-4 w-4 shrink-0 text-muted-foreground"
              aria-hidden="true"
            />
            {tr(`guard.fact.${fact.key}.title`)}
          </span>
          <GuardStateMark state={fact.state} reduced={fact.reduced} />
        </div>
        <div class="min-w-0 text-sm">
          <p class="text-foreground">{say(fact.reason)}</p>
          {#if fact.details.length > 0}
            <ul class="mt-1 list-disc ps-5 text-xs text-muted-foreground">
              {#each fact.details as detail, index (index)}
                <li>{say(detail)}</li>
              {/each}
            </ul>
          {/if}
          {#if fact.next}
            <p class="mt-1 text-xs text-foreground">
              <span class="font-semibold">{tr("guard.next")}</span>
              {say(fact.next)}
            </p>
          {/if}
          <p class="mt-1 text-[11px] text-muted-foreground">
            {observedLabel(fact)}
          </p>
        </div>
      </li>
    {/each}
  </ul>

  <GuardBackupHistory
    {server}
    {stackId}
    {agentId}
    {serverName}
    {now}
    {onChanged}
  />

  {#if notices.length > 0}
    <div
      class="mt-3 rounded-md border border-warning/40 bg-warning/10 p-3 text-xs text-foreground"
      role="note"
      data-testid="guard-notices"
    >
      <p class="font-semibold">{tr("guard.reduced")}</p>
      <ul class="mt-1 list-disc ps-5">
        {#each notices as notice, index (index)}
          <li>{say(notice)}</li>
        {/each}
      </ul>
    </div>
  {/if}

  <GuardDiagnostics {evidence} />

  {#if evidence.worker_id}
    <div class="mt-5">
      <GuardOutcomes
        workerId={evidence.worker_id}
        reportedUnresolved={evidence.worker.guard_operations
          ?.unresolved_outcome_unknown ?? 0}
        onResolved={onChanged}
      />
    </div>
  {/if}

  {#if evidence.worker_id}
    <div class="mt-5">
      <GuardIdentityUpgrade
        workerId={evidence.worker_id}
        required={evidence.worker.identity_binding === "legacy_bearer"}
        {onChanged}
      />
    </div>
  {/if}

  {#if evidence.worker_id}
    <div class="mt-5">
      <GuardStackKitsUpdate
        workerId={evidence.worker_id}
        {stackId}
        {agentId}
        {onChanged}
      />
    </div>
  {/if}

  {#if evidence.extension.updates?.guard?.state === "reinstall_required"}
    <div class="mt-5">
      <GuardReinstall />
    </div>
  {/if}

  {#if server && evidence.reach}
    <div class="mt-5">
      <GuardReachControl
        serverId={server.id}
        reach={evidence.reach}
        {onChanged}
      />
    </div>
  {/if}

  <div
    class="mt-5 flex flex-wrap items-center gap-2"
    data-testid="guard-actions"
  >
    {#if verifyAvailable}
      <Button
        variant="secondary"
        size="sm"
        testId="guard-verify"
        disabled={verifyState.kind === "running"}
        onclick={() => void verifyNow()}
      >
        <RefreshCw
          class="h-4 w-4 {verifyState.kind === 'running' ? 'animate-spin' : ''}"
        />
        {verifyState.kind === "running"
          ? tr("guard.verify.running")
          : tr("guard.verify.action")}
      </Button>
    {/if}
    {#if rotateListed && rotateStep === "idle"}
      <Button
        variant="secondary"
        size="sm"
        testId="guard-rotate"
        disabled={credentialGeneration === undefined}
        onclick={beginRotate}
      >
        <KeyRound class="h-4 w-4" />
        {tr("guard.rotate.action")}
      </Button>
    {/if}
    {#if canDetach && detachStep === "idle"}
      <Button
        variant="destructive"
        size="sm"
        testId="guard-detach"
        onclick={() => (detachStep = "confirming")}
      >
        {tr("guard.detach.action")}
      </Button>
    {/if}
    <a
      href="/dashboard"
      data-kx="control"
      class="inline-flex items-center gap-2 rounded-lg px-3 py-1.5 text-sm font-medium"
      data-testid="guard-connect-link"
    >
      <Users class="h-4 w-4" aria-hidden="true" />
      {tr("guard.connect.link")}
    </a>
    <Button
      variant="secondary"
      size="sm"
      testId="guard-report-download"
      disabled={reportBusy || !server}
      onclick={() => void downloadReport()}
    >
      <Download class="h-4 w-4" />
      {tr("guard.report.download")}
    </Button>
    <Button
      variant="secondary"
      size="sm"
      testId="guard-report-print"
      disabled={reportBusy || !server}
      onclick={() => void openPrintable()}
    >
      <Printer class="h-4 w-4" />
      {tr("guard.report.print")}
    </Button>
  </div>

  {#if rotateListed && rotateStep === "idle" && credentialGeneration === undefined}
    <p class="mt-2 text-xs text-muted-foreground">
      {tr("guard.rotate.generationUnknown")}
    </p>
  {/if}

  <div aria-live="polite">
    {#if verifyState.kind === "accepted"}
      <p class="mt-3 text-xs text-foreground" data-testid="guard-verify-result">
        {tr("guard.verify.accepted", {
          job: verifyState.job,
          at: formatTime(verifyState.at),
        })}
      </p>
    {:else if verifyState.kind === "error"}
      <p class="mt-3 text-xs text-destructive" role="alert">
        {tr("guard.verify.failed", { message: verifyState.message })}
      </p>
    {/if}
    {#if reportError}
      <p class="mt-3 text-xs text-destructive" role="alert">{reportError}</p>
    {/if}
  </div>

  {#if rotateStep === "confirming" || rotateStep === "running"}
    <div
      class="mt-4 rounded-md border border-warning/50 bg-warning/10 p-3 text-xs text-foreground"
      role="alertdialog"
      aria-label={tr("guard.rotate.confirmTitle")}
      data-testid="guard-rotate-confirm"
    >
      <p class="font-semibold">{tr("guard.rotate.confirmTitle")}</p>
      <p class="mt-1">{tr("guard.rotate.confirmBody")}</p>
      {#if rotateError}
        <p class="mt-2 text-destructive" role="alert">{rotateError}</p>
      {/if}
      <div class="mt-3 flex flex-wrap gap-2">
        <Button
          variant="primary"
          size="sm"
          testId="guard-rotate-confirm-button"
          disabled={rotateStep === "running"}
          onclick={() => void confirmRotate()}
        >
          {rotateStep === "running"
            ? tr("guard.rotate.running")
            : tr("guard.rotate.confirm")}
        </Button>
        <Button
          variant="secondary"
          size="sm"
          disabled={rotateStep === "running"}
          onclick={() => {
            rotateStep = "idle";
            rotateError = null;
          }}
        >
          {tr("guard.cancel")}
        </Button>
      </div>
    </div>
  {/if}

  {#if rotateStep === "done" && rotation}
    <div
      class="mt-4 rounded-md border border-success/40 bg-success/10 p-3 text-xs text-foreground"
      role="status"
      data-testid="guard-rotate-result"
    >
      <p class="font-semibold">
        {tr("guard.rotate.done", {
          generation: rotation.credential_generation,
        })}
      </p>
      {#if rotation.agent_token}
        <p class="mt-1">{tr("guard.rotate.tokenOnce")}</p>
        <code
          class="mt-2 block break-all rounded bg-background p-2 font-mono text-[11px]"
          data-testid="guard-rotate-token">{rotation.agent_token}</code
        >
        <div class="mt-2 flex flex-wrap gap-2">
          <Button
            variant="secondary"
            size="sm"
            onclick={() => void copyToken()}
          >
            {tokenCopied ? tr("guard.rotate.copied") : tr("guard.rotate.copy")}
          </Button>
          <Button variant="primary" size="sm" onclick={dismissRotation}>
            {tr("guard.rotate.dismiss")}
          </Button>
        </div>
      {:else}
        <div class="mt-2">
          <Button variant="primary" size="sm" onclick={dismissRotation}>
            {tr("guard.rotate.dismiss")}
          </Button>
        </div>
      {/if}
    </div>
  {/if}

  {#if detachStep !== "idle"}
    <div
      class="mt-4 rounded-md border border-destructive/40 bg-destructive/10 p-3 text-xs text-foreground"
      role="alertdialog"
      aria-label={tr("guard.detach.confirmTitle", { name: serverName })}
      data-testid="guard-detach-confirm"
    >
      <p class="font-semibold">
        {tr("guard.detach.confirmTitle", { name: serverName })}
      </p>
      <p class="mt-1">{tr("guard.detach.confirmBody")}</p>
      <p class="mt-1">{tr("guard.detach.ownAddress")}</p>
      <p class="mt-1 text-muted-foreground">{tr("guard.detach.reverse")}</p>
      {#if detachError}
        <p class="mt-2 text-destructive" role="alert">{detachError}</p>
      {/if}
      <div class="mt-3 flex flex-wrap gap-2">
        <Button
          variant="destructive"
          size="sm"
          testId="guard-detach-confirm-button"
          disabled={detachStep === "running"}
          onclick={() => void confirmDetach()}
        >
          {detachStep === "running"
            ? tr("guard.detach.running")
            : tr("guard.detach.confirm")}
        </Button>
        <Button
          variant="secondary"
          size="sm"
          disabled={detachStep === "running"}
          onclick={() => {
            detachStep = "idle";
            detachError = null;
          }}
        >
          {tr("guard.cancel")}
        </Button>
      </div>
    </div>
  {/if}
</section>
