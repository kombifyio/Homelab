<script lang="ts">
  import { onMount, tick } from "svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import Modal from "#lib/components/Modal.svelte";
  import HomeChangeNote from "#lib/components/plan/HomeChangeNote.svelte";
  import { homeChangesRefused } from "#lib/stores/features.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ServiceAdoptionConsent from "#lib/components/inventory/ServiceAdoptionConsent.svelte";
  import ServiceAdoptionDraft from "#lib/components/inventory/ServiceAdoptionDraft.svelte";
  import {
    adoptionConsentErrorText,
    adoptionStarted,
    consentExpired,
  } from "#lib/adoption/consent.js";
  import {
    InstallationChanged,
    reviewChanged,
    forgetReview,
    isUncertainWrite,
    keepPreparedReview,
    keepReviewChoice,
    loadKeptAdoption,
    syncReviewDraft,
    checkInstallation,
    type KeptInstallation,
    type KeptReview,
  } from "#lib/adoption/existing-home-assistant.js";
  import { adoptionDialogFocusTarget } from "#lib/adoption/focus.js";
  import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
  import { isCreationAccountChanged, parseApiError } from "#lib/api/errors.js";
  import { getJob } from "#lib/api/jobs.js";
  import {
    prepareApplicationAdoption,
    readAdoptionDraft,
    readApplicationAdoption,
    executeApplicationAdoption,
    releaseApplicationAdoption,
    withdrawApplicationAdoption,
    type AdoptionDraft,
    type CanonicalService,
    type ApplicationAdoptionPlan,
  } from "#lib/api/services.js";
  let {
    service,
    release = false,
    selected,
    onClose,
    onInstallationChanged,
    onComplete,
  }: {
    service: CanonicalService;
    release?: boolean;
    selected?: KeptInstallation;
    onClose: () => void;
    onInstallationChanged?: () => void;
    onComplete: () => Promise<void>;
  } = $props();
  let plan = $state<ApplicationAdoptionPlan | null>(null);
  let draft = $state<AdoptionDraft | null>(null);
  // Choices belong to one draft digest: another draft starts undecided.
  let decided = $state<{ digest: string; choices: Record<string, string> }>({
    digest: "",
    choices: {},
  });
  // The consent is given on this visit, for exactly the document shown; it is
  // never kept, so decisions from an earlier visit count only with a new one.
  let agreedTo = $state("");
  let now = $state(Date.now());
  // Set while an accepted approval can still be taken back.
  let approved = $state(false);
  let withdrawing = $state(false);
  let withdrawn = $state(false);
  let withdrawal: Promise<void> | undefined;
  let withdrawalUnconfirmed = false;
  let saveNotice = $state("");
  let hasUnsavedChoices = $state(false);
  let savingChoices = $state(false);
  let installationStale = $state(false);
  let busy = $state(false);
  let error = $state<string | null>(null);
  let phase = $state("preview");
  let jobId = $state("");
  let executeKey = crypto.randomUUID();
  const consent = $derived(plan?.consent ?? null);
  const expired = $derived(consentExpired(consent, now));
  $effect(() => {
    if (expired) agreedTo = "";
  });
  const settled = $derived(
    draft?.state === "current" &&
      draft.adoptable &&
      draft.decisions.every((point) => {
        const choice = decided.choices[point.id];
        return choice !== undefined && choice !== "leave_unmanaged";
      }),
  );
  function show(next: AdoptionDraft | null) {
    draft = next;
    if (
      decided.digest !== next?.digest ||
      next.reason_code === "source_changed"
    ) {
      decided = { digest: next?.digest ?? "", choices: {} };
      resetChoiceSync();
    }
  }
  function failedToSave(cause: unknown) {
    saveNotice = isCreationAccountChanged(cause)
      ? tr("ui.homeAssistantMove.accountUnverified")
      : isSessionRenewalPending(cause)
        ? tr("sessionRenewal.pending")
        : tr("ui.existingHomeAssistant.notKept");
  }
  async function savedReview() {
    const kept = await loadKeptAdoption();
    if (selected) checkInstallation(kept.installation, selected);
    return kept.reviews.find((item) => item.service_id === service.id);
  }
  // The shared record stays intact until a replacement is ready. Remember
  // which read this window has already retired, including a failed refresh.
  let previousInspection = "";
  let rereadRequired = false;
  // After an ambiguous write the server may hold either the last confirmed
  // answer or the one just sent. A different answer belongs to another edit.
  let expectedChoices = new Map<string, (string | undefined)[]>();
  const pendingSaves = new Set<string>();
  const failedSaves = new Set<string>();
  let syncLoop: Promise<void> | null = null;
  let saveGeneration = 0;

  function expectedFor(id: string): (string | undefined)[] {
    return expectedChoices.get(id) ?? [undefined];
  }
  function resetChoiceSync(confirmed: Record<string, string> = {}) {
    saveGeneration++;
    expectedChoices = new Map(
      Object.entries(confirmed).map(([id, choice]) => [id, [choice]]),
    );
    pendingSaves.clear();
    failedSaves.clear();
    hasUnsavedChoices = false;
    saveNotice = "";
  }
  function changedElsewhere() {
    agreedTo = "";
    rereadRequired = true;
    resetChoiceSync();
    error = tr("ui.savedSetup.changed");
  }
  function accountChanged() {
    agreedTo = "";
    rereadRequired = true;
    resetChoiceSync();
    error = tr("ui.homeAssistantMove.accountUnverified");
  }
  class SelectedTargetReplaced extends InstallationChanged {}
  function draftServerId(next: AdoptionDraft): string {
    const row = next.values.find(
      (value) => value.id === "server" && value.status === "observed",
    );
    return typeof row?.value === "string" ? row.value : "";
  }
  function assertMatchesSelected(next: AdoptionDraft | null) {
    if (!selected) return;
    if (
      service.id !== selected.service_id ||
      (service.server_id && service.server_id !== selected.server_id)
    ) {
      throw new InstallationChanged("The selected installation changed");
    }
    if (!next) return;
    const serverId = draftServerId(next);
    if (serverId && serverId !== selected.server_id) {
      throw new InstallationChanged("The selected installation changed");
    }
    if (
      selected.binding &&
      ((next.source_binding && next.source_binding !== selected.binding) ||
        (next.state === "current" && next.source_binding !== selected.binding))
    ) {
      throw new SelectedTargetReplaced("The selected container was replaced");
    }
  }
  function installationChangedElsewhere(cause?: unknown) {
    installationStale = true;
    agreedTo = "";
    rereadRequired = true;
    resetChoiceSync();
    error =
      cause instanceof SelectedTargetReplaced
        ? tr("ui.existingHomeAssistant.replaced")
        : tr("ui.savedSetup.changed");
  }
  function close() {
    if (installationStale && onInstallationChanged) {
      onInstallationChanged();
      return;
    }
    onClose();
  }
  function isSpentOrWithdrawnAdoptionPlan(cause: unknown): boolean {
    const { status, details } = parseApiError(cause);
    const reason = (details as { reason_code?: unknown } | null | undefined)
      ?.reason_code;
    return (
      status === 409 &&
      (reason === "adoption_consent_withdrawn" ||
        reason === "adoption_plan_spent")
    );
  }
  function isRetiredAdoptionPlan(cause: unknown): boolean {
    return (
      !isSessionRenewalPending(cause) &&
      (parseApiError(cause).isNotFound || isSpentOrWithdrawnAdoptionPlan(cause))
    );
  }
  // A completed current adoptable plan without an offered consent has already
  // been withdrawn or carried out once (single-use plan).
  function isRetiredPlanResponse(next: ApplicationAdoptionPlan): boolean {
    return (
      next.draft?.state === "current" && next.draft.adoptable && !next.consent
    );
  }
  function retireSpentOrWithdrawnPlan(planId: string) {
    previousInspection = planId;
    if (jobId === planId) jobId = "";
    void forgetReview(service.id, planId).catch(() => undefined);
  }
  function showInventory(found: AdoptionDraft) {
    if (plan) previousInspection = plan.plan_id;
    plan = null;
    jobId = "";
    show(found);
    resetChoiceSync();
    phase = "inventory";
  }
  async function resume(kept: KeptReview) {
    jobId = kept.plan_id;
    plan = null;
    try {
      await waitJob(jobId, true);
      if (!active) return;
      const next = await readApplicationAdoption(service.id, kept.plan_id);
      if (!active) return;
      if (
        !next.draft ||
        next.plan_id !== kept.plan_id ||
        next.service_id !== service.id
      ) {
        previousInspection = kept.plan_id;
        throw new Error("Missing inspection draft");
      }
      assertMatchesSelected(next.draft);
      if (isRetiredPlanResponse(next)) {
        retireSpentOrWithdrawnPlan(kept.plan_id);
        throw new Error("Retired adoption plan");
      }
      let activeReview = kept;
      if (
        next.draft.state === "current" &&
        next.draft.digest &&
        kept.digest !== next.draft.digest
      ) {
        activeReview = await syncReviewDraft(
          service.id,
          kept.plan_id,
          kept.digest,
          next.draft.digest,
          selected,
        );
        if (!active) return;
      }
      now = Date.now();
      plan = next;
      previousInspection = "";
      agreedTo = "";
      executeKey = crypto.randomUUID();
      rereadRequired = false;
      decided = {
        digest: activeReview.digest,
        choices: { ...activeReview.choices },
      };
      show(next.draft);
      resetChoiceSync(decided.choices);
      phase = "review";
    } catch (cause) {
      // A timeout or session renewal says nothing about the running job.
      if (isSpentOrWithdrawnAdoptionPlan(cause)) {
        retireSpentOrWithdrawnPlan(kept.plan_id);
      } else if (isRetiredAdoptionPlan(cause)) {
        previousInspection = kept.plan_id;
      }
      throw cause;
    }
  }
  async function open() {
    if (installationStale) return;
    busy = true;
    agreedTo = "";
    error = null;
    try {
      const review = await savedReview();
      if (!active) return;
      if (review && review.plan_id !== previousInspection) {
        try {
          await resume(review);
          return;
        } catch (cause) {
          if (review.plan_id !== previousInspection) throw cause;
        }
      }
      if (!active) return;
      const found = await readAdoptionDraft(service.id);
      if (!active) return;
      assertMatchesSelected(found);
      showInventory(found);
      rereadRequired = false;
    } catch (cause) {
      if (cause instanceof InstallationChanged) {
        installationChangedElsewhere(cause);
      } else if (isCreationAccountChanged(cause)) {
        accountChanged();
      } else {
        if (reviewChanged(cause)) rereadRequired = true;
        error = failureText(cause);
      }
    } finally {
      busy = false;
    }
  }
  let active = true;
  // The pressed button or field may be disabled or removed on transition (for
  // example when consent expires), which would drop focus out of the dialog.
  // Move focus to the named element the person reads next without stealing
  // deliberate focus from an active control.
  let content = $state<HTMLElement>();
  $effect(() => {
    void [
      busy,
      phase,
      error,
      withdrawing,
      withdrawn,
      expired,
      draft?.state,
      installationStale,
      hasUnsavedChoices,
    ];
    void tick().then(() => {
      if (!active || !content) return;
      const dialog = content.closest("dialog");
      if (!dialog) return;
      adoptionDialogFocusTarget(
        dialog,
        content,
        document.activeElement,
      )?.focus();
    });
  });
  class AdoptionJobWithdrawn extends Error {}
  function isWithdrawnJob(result: unknown): boolean {
    return Boolean(
      result &&
        typeof result === "object" &&
        "application_consent_withdrawn_at" in result &&
        (result as Record<string, unknown>).application_consent_withdrawn_at,
    );
  }
  async function waitJob(id: string, inspection = false) {
    while (active) {
      const job = await getJob(id);
      phase = job.state;
      if (job.state === "completed") return;
      if (["failed", "canceled", "cancelled"].includes(job.state)) {
        if (inspection) previousInspection = id;
        if (!inspection && isWithdrawnJob(job.result)) {
          throw new AdoptionJobWithdrawn("Adoption approval was withdrawn");
        }
        throw new Error(job.error || tr("ui.services.adoptionFailed"));
      }
      await new Promise((resolve) => setTimeout(resolve, 1500));
    }
  }
  function failureText(cause: unknown): string {
    return reviewChanged(cause)
      ? tr("ui.savedSetup.changed")
      : adoptionConsentErrorText(cause);
  }
  // Inventory and inspected drafts have different digests. Recheck the
  // displayed plan against the same inventory before refreshing it in place.
  async function stillShown(found: AdoptionDraft): Promise<boolean> {
    if (
      !draft ||
      draft.state !== "current" ||
      found.state !== "current" ||
      !found.readable
    )
      return false;
    if (!plan)
      return (
        draft.consents.read_configuration === "required" &&
        draft.digest === found.digest
      );
    try {
      const current = await readApplicationAdoption(service.id, plan.plan_id);
      assertMatchesSelected(current.draft ?? null);
      if (isRetiredPlanResponse(current)) {
        retireSpentOrWithdrawnPlan(plan.plan_id);
        return false;
      }
      return (
        current.plan_id === plan.plan_id &&
        current.service_id === service.id &&
        current.draft?.state === "current" &&
        current.draft.digest === draft.digest &&
        current.draft.inventory_revision === found.inventory_revision
      );
    } catch (cause) {
      if (isSpentOrWithdrawnAdoptionPlan(cause)) {
        retireSpentOrWithdrawnPlan(plan.plan_id);
        return false;
      }
      if (isRetiredAdoptionPlan(cause)) {
        previousInspection = plan.plan_id;
        return false;
      }
      throw cause;
    }
  }
  async function prepare() {
    if (installationStale) return;
    if (!draft || rereadRequired) return open();
    busy = true;
    error = null;
    agreedTo = "";
    phase = "preview";
    try {
      const saved = await savedReview();
      if (!active) return;
      if (
        saved &&
        saved.plan_id !== plan?.plan_id &&
        saved.plan_id !== previousInspection
      ) {
        try {
          await resume(saved);
          return;
        } catch (cause) {
          if (saved.plan_id !== previousInspection) throw cause;
          if (!active) return;
          const found = await readAdoptionDraft(service.id);
          if (!active) return;
          assertMatchesSelected(found);
          showInventory(found);
          rereadRequired = false;
          return;
        }
      }
      const found = await readAdoptionDraft(service.id);
      if (!active) return;
      assertMatchesSelected(found);
      if (!(await stillShown(found))) {
        if (active) showInventory(found);
        return;
      }
      if (!active) return;
      // Two windows and a lost response name the same read. A deliberate
      // refresh includes the ID of the specific read being replaced.
      const previous = previousInspection || plan?.plan_id || "";
      const key = `inspect:${found.digest}:${previous}`;
      const job = await prepareApplicationAdoption(
        { ...service, inventory_revision: found.inventory_revision },
        key,
        "adopt_in_place",
        found.digest,
      );
      if (!active) return;
      const id = job.job_id;
      if (!id) throw new Error("Missing inspection job");
      showInventory(found);
      let kept: KeptReview;
      try {
        kept = await keepPreparedReview(
          service.id,
          id,
          saved?.plan_id ?? "",
          selected,
        );
      } catch (cause) {
        if (!active) return;
        if (cause instanceof InstallationChanged) {
          installationChangedElsewhere(cause);
          return;
        }
        // A competing review or a discard wins. Never present this
        // inspection as the current one after losing the comparison.
        if (reviewChanged(cause)) {
          await open();
          return;
        }
        // An unknown write outcome is not permission to use a private copy.
        throw cause;
      }
      if (active) await resume(kept);
    } catch (cause) {
      if (cause instanceof InstallationChanged) {
        installationChangedElsewhere(cause);
      } else if (isCreationAccountChanged(cause)) {
        accountChanged();
      } else {
        if (reviewChanged(cause)) rereadRequired = true;
        error = failureText(cause);
      }
    } finally {
      busy = false;
    }
  }
  async function execute() {
    now = Date.now();
    // Never write to an installation without live, matching owner consent.
    if (
      !release &&
      (!consent?.digest ||
        consentExpired(consent, now) ||
        agreedTo !== consent.digest ||
        !settled)
    )
      return;
    busy = true;
    error = null;
    try {
      if (!release && plan) {
        if (!(await flushChoices()) || !active) {
          agreedTo = "";
          return;
        }
        const current = await readApplicationAdoption(service.id, plan.plan_id);
        if (!active) return;
        assertMatchesSelected(current.draft ?? null);
        if (isRetiredPlanResponse(current)) {
          retireSpentOrWithdrawnPlan(plan.plan_id);
          agreedTo = "";
          rereadRequired = true;
          plan = null;
          show(current.draft ?? null);
          error = tr("ui.services.adoptionDraft.changed");
          return;
        }
        // A second tab may have changed an answer while the inspection loaded.
        const saved = await savedReview();
        if (!active) return;
        if (
          !saved ||
          saved.plan_id !== plan.plan_id ||
          saved.digest !== decided.digest ||
          Object.keys(saved.choices).length !== (draft?.decisions.length ?? 0) ||
          Object.keys(decided.choices).length !==
            (draft?.decisions.length ?? 0) ||
          draft?.decisions.some(
            ({ id }) => saved.choices[id] !== decided.choices[id],
          )
        ) {
          changedElsewhere();
          return;
        }
        now = Date.now();
        if (
          current.plan_id !== plan.plan_id ||
          current.service_id !== service.id ||
          !current.draft ||
          current.draft.state !== "current" ||
          current.draft.digest !== draft?.digest ||
          !agreedTo ||
          current.consent?.digest !== agreedTo ||
          consentExpired(current.consent, now)
        ) {
          const draftDigestChanged =
            current.draft?.state === "current" &&
            current.draft.digest !== draft?.digest;
          agreedTo = "";
          plan = current;
          show(current.draft ?? null);
          if (draftDigestChanged) rereadRequired = true;
          error = tr(
            consentExpired(current.consent, now)
              ? "ui.services.adoptionConsent.expired"
              : "ui.services.adoptionDraft.changed",
          );
          return;
        }
        plan = current;
        draft = current.draft;
      }
      const job = release
        ? await releaseApplicationAdoption(service, executeKey)
        : await executeApplicationAdoption(
            { ...service, inventory_revision: draft!.inventory_revision },
            plan!,
            executeKey,
            decided.choices,
          );
      jobId = job.job_id || "";
      if (!jobId) throw new Error("Missing execution job");
      // An approval is used once: nothing brings these decisions back.
      if (!release) {
        approved = true;
        agreedTo = "";
        phase = "executing";
        await forgetReview(service.id, plan!.plan_id).catch(failedToSave);
      }
      await waitJob(jobId);
      // The window for withdrawing ends when the job finishes, before
      // refreshing the page. A withdrawal already sent can still win.
      approved = false;
      if (withdrawal) await withdrawal;
      if (active && !withdrawn) {
        await onComplete();
        error = null;
        if (active) phase = "verified";
      }
    } catch (cause) {
      agreedTo = "";
      if (cause instanceof AdoptionJobWithdrawn && plan) {
        retireSpentOrWithdrawnPlan(plan.plan_id);
        approved = false;
        withdrawalUnconfirmed = false;
        saveNotice = "";
        error = null;
        withdrawn = true;
      } else if (!withdrawing && !withdrawn && !withdrawalUnconfirmed) {
        approved = false;
        if (cause instanceof InstallationChanged) {
          installationChangedElsewhere(cause);
        } else if (isCreationAccountChanged(cause)) {
          accountChanged();
        } else {
          if (plan && isSpentOrWithdrawnAdoptionPlan(cause)) {
            retireSpentOrWithdrawnPlan(plan.plan_id);
            rereadRequired = true;
          }
          error = failureText(cause);
        }
      }
    } finally {
      busy = false;
    }
  }
  async function withdraw() {
    withdrawing = true;
    error = null;
    try {
      await withdrawApplicationAdoption(service.id, plan!.plan_id);
      retireSpentOrWithdrawnPlan(plan!.plan_id);
      approved = false;
      agreedTo = "";
      withdrawalUnconfirmed = false;
      saveNotice = "";
      withdrawn = true;
    } catch (cause) {
      if (isCreationAccountChanged(cause)) {
        accountChanged();
      } else {
        error = failureText(cause);
      }
      withdrawalUnconfirmed = !adoptionStarted(cause);
      if (!withdrawalUnconfirmed) approved = false;
    } finally {
      withdrawing = false;
    }
  }
  async function runSync() {
    while (
      active &&
      plan &&
      !error &&
      !installationStale &&
      pendingSaves.size > 0
    ) {
      const id = pendingSaves.values().next().value;
      if (id === undefined) break;
      pendingSaves.delete(id);

      const planId = plan.plan_id;
      const digest = decided.digest;
      const target = decided.choices[id];
      const generation = saveGeneration;
      if (target === undefined) continue;

      const expected = expectedFor(id);
      if (expected.length === 1 && expected[0] === target) {
        failedSaves.delete(id);
        hasUnsavedChoices = failedSaves.size > 0;
        if (!hasUnsavedChoices && !pendingSaves.size) saveNotice = "";
        continue;
      }

      try {
        await keepReviewChoice(
          service.id,
          planId,
          digest,
          id,
          target,
          expected,
          selected,
        );
        if (
          !active ||
          generation !== saveGeneration ||
          plan?.plan_id !== planId
        )
          return;
        expectedChoices.set(id, [target]);
        failedSaves.delete(id);
        hasUnsavedChoices = failedSaves.size > 0;
        if (!hasUnsavedChoices && !pendingSaves.size) saveNotice = "";
      } catch (cause) {
        if (
          !active ||
          generation !== saveGeneration ||
          plan?.plan_id !== planId
        )
          return;
        if (cause instanceof InstallationChanged) {
          installationChangedElsewhere(cause);
          return;
        }
        if (reviewChanged(cause)) {
          changedElsewhere();
          return;
        }
        if (isCreationAccountChanged(cause)) {
          accountChanged();
          return;
        }
        if (isUncertainWrite(cause)) {
          expectedChoices.set(
            id,
            expected.includes(target) ? expected : [...expected, target],
          );
        }
        if (!pendingSaves.has(id)) {
          failedSaves.add(id);
          hasUnsavedChoices = true;
          failedToSave(cause);
        }
      }
    }
  }
  async function ensureSync() {
    if (!syncLoop) {
      savingChoices = true;
      syncLoop = runSync().finally(() => {
        syncLoop = null;
        savingChoices = false;
      });
    }
    await syncLoop;
    if (
      pendingSaves.size > 0 &&
      plan &&
      !error &&
      !installationStale &&
      active
    ) {
      await ensureSync();
    }
  }
  async function retrySaveChoices() {
    if (
      busy ||
      error !== null ||
      installationStale ||
      !plan ||
      !failedSaves.size
    )
      return;
    for (const id of failedSaves) pendingSaves.add(id);
    failedSaves.clear();
    hasUnsavedChoices = false;
    saveNotice = "";
    await ensureSync();
  }
  async function flushChoices(): Promise<boolean> {
    if (failedSaves.size > 0) {
      for (const id of failedSaves) pendingSaves.add(id);
      failedSaves.clear();
      hasUnsavedChoices = false;
      saveNotice = "";
    }
    if (pendingSaves.size > 0 || syncLoop) {
      await ensureSync();
    }
    return (
      !error &&
      !installationStale &&
      failedSaves.size === 0 &&
      pendingSaves.size === 0
    );
  }
  function choose(id: string, choice: string) {
    if (busy || expired || error !== null || installationStale) return;
    agreedTo = "";
    decided.choices[id] = choice;
    executeKey = crypto.randomUUID();
    if (!plan) return;
    failedSaves.delete(id);
    hasUnsavedChoices = failedSaves.size > 0;
    if (!hasUnsavedChoices) saveNotice = "";
    pendingSaves.add(id);
    void ensureSync();
  }
  onMount(() => {
    // Nothing is prepared for a change this account cannot make.
    if ($homeChangesRefused) return;
    if (!release) void open();
    else phase = "review";
    const clock = setInterval(() => (now = Date.now()), 5000);
    return () => {
      active = false;
      clearInterval(clock);
    };
  });
</script>

<Modal
  title={release ? tr("ui.services.releaseBinding") : tr("ui.services.stackIt")}
  onClose={close}
>
  <div
    class="space-y-4"
    data-testid="service-adoption-dialog"
    bind:this={content}
  >
    <p class="text-sm">{service.name}</p>
    {#if release || !draft || draft.adoptable}
      <p class="text-sm text-muted-foreground">
        {release
          ? tr("ui.services.releasePreservesRuntime")
          : tr("ui.services.adoptionScope")}
      </p>
    {/if}
    {#if draft && phase !== "verified" && !withdrawn}
      <ServiceAdoptionDraft
        {draft}
        choices={decided.choices}
        disabled={busy || expired || error !== null || installationStale}
        onChoose={choose}
      />
    {/if}
    {#if consent && draft?.adoptable && draft.state === "current" && phase === "review"}
      {#if expired}
        <p
          class="text-sm text-warning"
          role="status"
          tabindex="-1"
          data-testid="service-adoption-expired"
          data-adoption-focus="expired"
        >
          {tr("ui.services.adoptionConsent.expired")}
        </p>
      {:else if settled}
        <h3 class="text-sm font-medium">
          {tr("ui.services.adoptionConsent.title")}
        </h3>
        <ServiceAdoptionConsent
          {consent}
          disabled={busy || error !== null}
          bind:agreed={
            () => agreedTo === consent.digest,
            (value) => (agreedTo = value ? consent.digest : "")
          }
        />
      {/if}
    {/if}
    {#if saveNotice}<div
        class="flex flex-wrap items-center gap-2 text-sm text-muted-foreground"
      >
        <p role="status">{saveNotice}</p>
        {#if !error && hasUnsavedChoices && !installationStale && !approved && !expired && phase === "review" && draft?.state === "current"}<Button
            variant="secondary"
            size="sm"
            disabled={busy || savingChoices}
            onclick={() => void retrySaveChoices()}
            testId="retry-save-adoption-choices"
            >{tr("ui.login.tryAgain")}</Button
          >{/if}
      </div>{/if}
    {#if jobId}<a
        class="text-sm text-primary underline"
        href={`/jobs/${encodeURIComponent(jobId)}`}
        >{tr("ui.services.adoptionProgress")}</a
      >{/if}
    {#if busy && phase !== "verified" && !withdrawn}<p
        role="status"
        tabindex="-1"
        data-adoption-focus="checking"
      >
        {tr("ui.services.adoptionChecking")}
      </p>{/if}
    <HomeChangeNote />
    {#if error}<p
        class="text-sm text-destructive"
        role="alert"
        tabindex="-1"
        data-adoption-focus="error"
      >
        {error}
      </p>{/if}
    {#if phase === "verified"}<p
        role="status"
        tabindex="-1"
        data-adoption-focus="verified"
      >
        {release
          ? tr("ui.services.bindingReleased")
          : tr("ui.services.adoptionVerified")}
      </p>{/if}
    {#if withdrawn}<p
        role="status"
        tabindex="-1"
        data-adoption-focus="withdrawn"
      >
        {tr("ui.services.adoptionConsent.withdrawn")}
      </p>{/if}
  </div>
  {#snippet footer()}
    {#if installationStale}
      <Button variant="primary" onclick={close} testId="close-stale-adoption"
        >{tr("ui.common.close")}</Button
      >
    {:else}
      <Button variant="secondary" onclick={close}
        >{approved || withdrawn || phase === "verified"
          ? tr("ui.common.close")
          : tr("ui.importExportModal.cancel")}</Button
      >
      {#if approved && phase !== "verified" && !withdrawn}<Button
          variant="secondary"
          onclick={() => {
            withdrawal = withdraw();
          }}
          disabled={withdrawing}
          testId="withdraw-service-adoption"
          >{tr("ui.services.adoptionConsent.withdraw")}</Button
        >{:else if (draft ? draft.readable || draft.state === "stale" : error) && !release && phase !== "verified" && !withdrawn && !$homeChangesRefused && (!plan || draft?.state === "stale" || expired || error)}<Button
          variant="primary"
          onclick={prepare}
          disabled={busy}
          testId="read-service-configuration"
          >{!plan && !error && draft?.state === "current"
            ? tr("ui.services.adoptionDraft.read")
            : tr("ui.services.adoptionDraft.readAgain")}</Button
        >{:else if phase === "review" && (release || draft?.adoptable) && !error && !$homeChangesRefused}<Button
          variant="primary"
          onclick={execute}
          disabled={busy ||
            (!release &&
              (!settled || !consent || expired || agreedTo !== consent.digest))}
          testId="approve-service-adoption"
          >{release
            ? tr("ui.services.releaseBinding")
            : tr("ui.services.approveStackIt")}</Button
        >{/if}
    {/if}
  {/snippet}
</Modal>
