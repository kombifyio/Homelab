<script lang="ts">
  import { homeChangeStopped } from "#lib/support/plan.js";
  import { onMount, type ComponentProps } from "svelte";
  import { ApiRequestError } from "#lib/api/client.js";
  import { getJob } from "#lib/api/jobs.js";
  import {
    readLocalConnector,
    submitLocalConnectorReview,
    type CanonicalService,
    type LocalConnectorView,
  } from "#lib/api/services.js";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    isActionTerminal,
    normalizeJobState,
  } from "#lib/services/service-action-tracker.svelte.js";
  import HomeAssistantConnectorRow from "./HomeAssistantConnectorRow.svelte";

  type Row = ComponentProps<typeof HomeAssistantConnectorRow>;
  let {
    service,
    disabled,
    onsettled,
  }: {
    service: CanonicalService;
    disabled: boolean;
    onsettled: () => Promise<void>;
  } = $props();

  let view = $state<LocalConnectorView | null>(null);
  let status = $state<Row["status"]>("loading");
  let busy = $state(false);
  let previous = $state<Row["previous"]>(null);
  let refused = $state(false);
  let current = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const action = $derived<Row["action"]>(
    status === "locked" || status === "loading" || status === "working"
      ? null
      : (view?.change?.action ?? "refresh"),
  );

  onMount(() => {
    current = true;
    void read();
    return () => {
      current = false;
      clearTimeout(timer);
    };
  });

  function show(next: LocalConnectorView) {
    view = next;
    if (next.reason_code === "service_locked") {
      status = "locked";
    } else if (next.connector?.status === "withdrawal_required") {
      status = "replaced";
    } else if (next.dispatchable || next.connector?.last_handover_at) {
      status =
        next.connector?.mcp_setup === "setup_required"
          ? "checkSetup"
          : next.dispatchable
            ? "on"
            : "confirmed";
    } else if (next.connector && next.connector.status !== "revoked") {
      status = "stale";
    } else {
      status = next.change ? "off" : "unavailable";
    }
    previous =
      next.dispatchable || next.connector?.last_handover_at
        ? "on"
        : status === "off"
          ? "off"
          : null;
  }

  function recover(state: "uncertain" | "unreadable") {
    view = null;
    status = state;
    busy = false;
  }

  // Follow the acknowledged job through the existing job API. A lost
  // response, timeout or mismatching receipt leaves only a status read.
  async function read(
    jobId?: string,
    until = Date.now() + 120_000,
  ): Promise<void> {
    if (!current) return;
    busy = true;
    const again = () => {
      if (Date.now() >= until) {
        recover("uncertain");
        return;
      }
      status = "working";
      timer = setTimeout(() => void read(jobId, until), 3000);
    };
    try {
      if (jobId) {
        const job = await getJob(jobId);
        if (!current) return;
        if (job.id !== jobId) return recover("uncertain");
        if (!isActionTerminal(job.state)) return again();
        if (normalizeJobState(job.state) !== "completed") {
          refused = true;
          return read(undefined, until);
        }
      }
      const next = await readLocalConnector(service.id);
      if (!current) return;
      if (next.pending) return again();
      if (jobId && next.connector?.operation_id !== jobId)
        return recover("uncertain");
      show(next);
      busy = false;
      if (jobId) void onsettled();
    } catch {
      if (current) recover(jobId ? "uncertain" : "unreadable");
    }
  }

  async function act() {
    if (!current || busy || disabled) return;
    const change = view?.change;
    if (!change) {
      refused = false;
      status = "loading";
      await read();
      return;
    }
    const add = change.action === "ensure";
    if (
      await homeChangeStopped(
        tr(
          add
            ? "ui.serviceDetail.connector.reviewOn"
            : "ui.serviceDetail.connector.reviewOff",
          { name: service.name || service.service_key },
        ),
      )
    )
      return;
    busy = true;
    try {
      const confirmed = await confirmInApp({
        title: tr(
          add
            ? "ui.serviceDetail.connector.reviewOn"
            : "ui.serviceDetail.connector.reviewOff",
          {
            name: service.name || service.service_key,
          },
        ),
        message: tr(
          add
            ? "ui.serviceDetail.connector.reviewOnBody"
            : "ui.serviceDetail.connector.reviewOffBody",
        ),
        confirmText: tr(
          add
            ? "ui.serviceDetail.connector.ensure"
            : "ui.serviceDetail.connector.revoke",
        ),
        tone: add ? "primary" : "danger",
      });
      if (!current || !confirmed || disabled) {
        busy = false;
        return;
      }
      view = null;
      refused = false;
      status = "working";
      const job = await submitLocalConnectorReview(service.id, change);
      await read(job);
    } catch (error) {
      if (!current) return;
      // A refused review is final. A missing reply can still mean the job ran.
      if (
        error instanceof ApiRequestError &&
        [400, 403, 404, 409, 422].includes(error.status ?? 0)
      ) {
        // Only a new authorized status read can offer another review. The
        // original action, approval and idempotency key are never replayed.
        refused = true;
        await read();
      } else {
        recover("uncertain");
      }
    }
  }
</script>

<HomeAssistantConnectorRow
  {status}
  {action}
  {previous}
  confirmedAt={view?.connector?.last_handover_at}
  {refused}
  disabled={disabled || busy}
  onaction={() => void act()}
/>
