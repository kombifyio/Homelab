<script lang="ts">
  import { onMount, tick } from "svelte";
  import { goto } from "$app/navigation";
  import { page } from "$app/state";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import {
    addressParam,
    keepParamsInAddress,
  } from "#lib/adoption/address-state.js";
  import {
    existingKeepErrorText,
    existingReadErrorText,
  } from "#lib/adoption/existing-errors.js";
  import {
    existingHomeAssistantHref,
    existingHomeAssistantReturnHref,
    existingHomeAssistantStack,
    forgetInstallation,
    installationCreationHref,
    installationMark,
    keepInstallation,
    listExistingHomeAssistant,
    loadKeptAdoption,
    searchComplete,
    type ExistingInstallation,
    type ExistingInstallations,
    type KeptAdoption,
    type KeptInstallation,
    reviewChanged,
    checkInstallation,
  } from "#lib/adoption/existing-home-assistant.js";
  import {
    existingListFocusTarget,
    type InstallationTarget,
  } from "#lib/adoption/focus.js";
  import { recheckPageAccount } from "#lib/auth/account-change.svelte.js";
  import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    listCanonicalServices,
    type CanonicalService,
  } from "#lib/api/services.js";
  import ServiceAdoptionDialog from "#lib/components/inventory/ServiceAdoptionDialog.svelte";
  import ExistingHomeAssistantAddress from "#lib/components/ExistingHomeAssistantAddress.svelte";
  import ExistingHomeAssistantSearchNote from "#lib/components/ExistingHomeAssistantSearchNote.svelte";
  import HouseholdRoomsLink from "#lib/components/HouseholdRoomsLink.svelte";
  import HomeAssistantMoves from "#lib/components/HomeAssistantMoves.svelte";
  import HomeAssistantConnections from "#lib/components/HomeAssistantConnections.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";

  const TYPES: Record<string, MessageKey> = {
    container: "ui.services.adoptionDraft.type.container",
    haos: "ui.services.adoptionDraft.type.haos",
    supervised: "ui.services.adoptionDraft.type.supervised",
  };
  const NEXT: Record<ExistingInstallation["next_step"], MessageKey> = {
    review: "ui.existingHomeAssistant.review",
    finish_homelab: "ui.existingHomeAssistant.finishHomelab",
    create_homelab: "ui.existingHomeAssistant.createHomelab",
  };

  let found = $state<ExistingInstallations | null>(null);
  let kept = $state<KeptAdoption>({ installation: null, reviews: [] });
  let choiceLoaded = $state(false);
  let reviewing = $state<CanonicalService | null>(null);
  let selected = $state<KeptInstallation>();
  let reviewTarget = $state<InstallationTarget | null>(null);
  let busy = $state(false);
  let error = $state("");
  // Trying again is no way on for an account that may not see this.
  let refused = $state(false);

  let loading = $state(false);
  // Connecting by address changes the list of connections below it.
  let linkedNow = $state(0);

  /** The installation whose review is open; it reopens after signing in again. */
  const REVIEW_PARAM = "review";
  const REVIEW_SERVER_PARAM = "review-server";
  const query = $derived(page.url.searchParams);
  const back = $derived(existingHomeAssistantReturnHref(query));
  /** The homelab the person came from; a review never leaves it. */
  const ownStack = $derived(existingHomeAssistantStack(query));
  const elsewhere = (item: ExistingInstallation) =>
    ownStack !== "" && item.kit_deployment_id !== ownStack;
  // The link names an installation to look at; only the person chooses one.
  // Match server as well so identical refs in two homes stay apart.
  const linked = $derived(query.get("installation"));
  const linkedServer = $derived(query.get("server"));
  const isLinked = (item: ExistingInstallation) =>
    Boolean(
      linked &&
      item.source.ref === linked &&
      (linkedServer
        ? item.source.server_id === linkedServer
        : (found?.items.filter((other) => other.source.ref === linked).length ??
            0) === 1),
    );
  const targetOf = (item: ExistingInstallation): InstallationTarget => ({
    serverId: item.source.server_id,
    ref: item.source.ref,
  });
  const same = (item: ExistingInstallation) =>
    choiceLoaded &&
    item.source.ref === kept.installation?.ref &&
    item.source.server_id === kept.installation?.server_id;
  const chosen = $derived(found?.items.find(same));
  const replaced = $derived(
    chosen !== undefined &&
      (chosen.service_id !== kept.installation?.service_id ||
        (chosen.source.binding ?? "") !== kept.installation?.binding),
  );

  // Only the latest reading counts: one begun before a change must not put the
  // state from before it back, whoever asked for it.
  let reading = 0;

  async function load() {
    const mine = ++reading;
    error = "";
    refused = false;
    loading = true;
    choiceLoaded = false;
    try {
      const [list, stored] = await Promise.all([
        listExistingHomeAssistant(),
        // Without the kept choice the page still shows what was found, unless
        // the session itself is renewing.
        loadKeptAdoption().catch((cause) => {
          if (
            isSessionRenewalPending(cause) ||
            parseApiError(cause).isForbidden
          )
            throw cause;
          return null;
        }),
      ]);
      if (mine !== reading) return;
      await recheckPageAccount();
      if (mine !== reading) return;
      found = list;
      if (!stored) {
        // No answer is different from an explicit discard. Keep the
        // return address and require a fresh read before another choice.
        error = tr("ui.existingHomeAssistant.choiceUnavailable");
        return;
      }
      kept = stored;
      choiceLoaded = true;
    } catch (cause) {
      if (mine !== reading) return;
      // An earlier answer says nothing about now.
      found = null;
      error = existingReadErrorText(cause);
      const problem = parseApiError(cause);
      refused = problem.isForbidden;
      // A refused reading can itself be the first sign of an account
      // switch. Discard the list even when the session cannot be checked.
      if (problem.isForbidden || problem.isNotFound)
        await recheckPageAccount().catch(() => {});
    } finally {
      if (mine === reading) loading = false;
    }
  }

  async function openReview(item: ExistingInstallation) {
    const selection = kept.installation;
    if (!selection) return;
    checkInstallation(selection, {
      ref: item.source.ref,
      server_id: item.source.server_id,
      binding: item.source.binding ?? "",
      service_id: item.service_id,
    });
    const service = (
      await listCanonicalServices(item.kit_deployment_id, "adoption")
    ).find(
      (candidate) =>
        candidate.id === item.service_id &&
        (!candidate.server_id ||
          candidate.server_id === item.source.server_id) &&
        (!item.kit_deployment_id ||
          candidate.kit_deployment_id === item.kit_deployment_id),
    );
    checkInstallation(kept.installation, selection);
    if (!service) {
      error = tr("ui.existingHomeAssistant.notListedYet");
      return;
    }
    selected = selection;
    reviewing = service;
    reviewTarget = targetOf(item);
    keepParamsInAddress({
      [REVIEW_PARAM]: item.source.ref,
      [REVIEW_SERVER_PARAM]: item.source.server_id,
    });
  }

  function closeReview(refresh = false) {
    const target = reviewTarget;
    reviewing = null;
    selected = undefined;
    reviewTarget = null;
    keepParamsInAddress({
      [REVIEW_PARAM]: "",
      [REVIEW_SERVER_PARAM]: "",
    });
    if (refresh) void load().then(() => focusOn(target));
    else void focusOn(target);
  }

  let content = $state<HTMLElement>();
  // The pressed button was disabled or is gone; without this the keyboard
  // starts over at the top of the page. Deliberate focus inside the page stays.
  async function focusOn(target: InstallationTarget | null | undefined) {
    await tick();
    if (!content) return;
    existingListFocusTarget(content, target, document.activeElement)?.focus();
  }

  /**
   * Reopens the review the person left, and only that one: the installation
   * they chose, unchanged and in the homelab they came from. The dialog brings
   * back the decisions; an approval is always given anew.
   */
  async function resumeReview() {
    const ref = addressParam(REVIEW_PARAM);
    const reviewServer = addressParam(REVIEW_SERVER_PARAM);
    if (!ref || !found || !choiceLoaded || reviewing || busy) return;
    const refUnique =
      found.items.filter((item) => item.source.ref === ref).length === 1;
    if (
      !chosen ||
      replaced ||
      chosen.source.ref !== ref ||
      (reviewServer ? chosen.source.server_id !== reviewServer : !refUnique) ||
      chosen.next_step !== "review" ||
      elsewhere(chosen)
    ) {
      keepParamsInAddress({
        [REVIEW_PARAM]: "",
        [REVIEW_SERVER_PARAM]: "",
      });
      return;
    }
    busy = true;
    try {
      await openReview(chosen);
    } catch (cause) {
      if (reviewChanged(cause)) choiceFailed(cause);
      else {
        error = existingReadErrorText(cause);
        refused = parseApiError(cause).isForbidden;
      }
    } finally {
      busy = false;
    }
  }

  function choiceFailed(cause: unknown) {
    const problem = parseApiError(cause);
    refused = problem.isForbidden;
    if (reviewChanged(cause)) {
      choiceLoaded = false;
      error = tr("ui.savedSetup.changed");
    } else error = existingKeepErrorText(cause);
  }

  async function proceed(item: ExistingInstallation) {
    if (!choiceLoaded || busy) return;
    const target = targetOf(item);
    busy = true;
    error = "";
    refused = false;
    try {
      const selection = await keepInstallation(
        item.service_id,
        item.source,
        kept.installation,
      );
      kept = await loadKeptAdoption();
      checkInstallation(kept.installation, selection);
    } catch (cause) {
      choiceFailed(cause);
      busy = false;
      void focusOn(target);
      return;
    }
    try {
      if (item.next_step === "create_homelab") {
        await goto(installationCreationHref(query, item.source.server_id));
      } else if (item.next_step === "finish_homelab") {
        await goto("/dashboard");
      } else {
        await openReview(item);
      }
    } catch (cause) {
      if (reviewChanged(cause)) choiceFailed(cause);
      else {
        error = existingReadErrorText(cause);
        refused = parseApiError(cause).isForbidden;
      }
    } finally {
      busy = false;
    }
    if (!reviewing) void focusOn(target);
  }

  async function discard() {
    if (!choiceLoaded || busy || !kept.installation) return;
    const target = {
      serverId: kept.installation.server_id,
      ref: kept.installation.ref,
    };
    busy = true;
    error = "";
    refused = false;
    try {
      await forgetInstallation(kept.installation, true);
      kept = await loadKeptAdoption();
    } catch (cause) {
      choiceFailed(cause);
    } finally {
      busy = false;
    }
    void focusOn(target);
  }

  async function adopted() {
    if (selected)
      await forgetInstallation(selected, false).catch(() => undefined);
    await load();
  }

  function retryRead() {
    void load().then(resumeReview);
  }

  onMount(() => {
    retryRead();
    const returned = () => {
      if (document.visibilityState === "visible") retryRead();
    };
    document.addEventListener("visibilitychange", returned);
    return () => {
      reading++;
      document.removeEventListener("visibilitychange", returned);
    };
  });
</script>

<svelte:head
  ><title>{tr("ui.existingHomeAssistant.title")} | Homelab Runtime</title
  ></svelte:head
>

{#if reviewing}
  {#key `${reviewing.id}:${selected?.binding ?? ""}`}
    <ServiceAdoptionDialog
      service={reviewing}
      {selected}
      onClose={() => closeReview()}
      onInstallationChanged={() => closeReview(true)}
      onComplete={adopted}
    />
  {/key}
{/if}

<div
  bind:this={content}
  role="region"
  aria-label={tr("ui.existingHomeAssistant.title")}
  class="mx-auto w-full max-w-4xl p-4 outline-none md:p-6"
  tabindex="-1"
  data-testid="existing-home-assistant"
>
  <PageHeader title={tr("ui.existingHomeAssistant.title")}>
    {#snippet actions()}
      <Button variant="ghost" onclick={() => goto(back)}
        >{tr("ui.importExportModal.back")}</Button
      >
    {/snippet}
  </PageHeader>
  {#if found && found.items.length > 0}
    <p class="mb-4 text-sm text-muted-foreground">
      {tr("ui.existingHomeAssistant.intro")}
    </p>
  {/if}

  {#if error}
    <ErrorCallout
      class="mb-4"
      testId="existing-home-assistant-error"
      message={error}
      onRetry={refused ? null : retryRead}
      retryLabel={tr("ui.login.tryAgain")}
    />
  {/if}

  <HomeAssistantMoves list={found} reading={loading} {refused} onRead={load} />

  {#if !found}
    {#if !error}<LoadingNote label={tr("ui.login.loading")} />{/if}
  {:else}
    {#if choiceLoaded && kept.installation && (!chosen || replaced)}
      <div
        class="mb-4 space-y-2 text-sm"
        role="status"
        data-testid="existing-choice-changed"
      >
        <p class="text-warning">
          {chosen
            ? tr("ui.existingHomeAssistant.replaced")
            : tr("ui.existingHomeAssistant.missing")}
        </p>
        {#if !chosen}<Button
            variant="secondary"
            disabled={busy}
            onclick={discard}>{tr("ui.existingHomeAssistant.discard")}</Button
          >{/if}
      </div>
    {/if}

    {#if found.items.length > 0}
      <ul class="space-y-3">
        {#each found.items as item (`${item.source.server_id}:${item.source.ref}`)}
          {@const type = TYPES[item.source.profile]}
          {@const mark = installationMark(item, found.items)}
          <li
            class="flex flex-wrap items-center justify-between gap-3 rounded-xl border bg-card p-4 {same(
              item,
            ) || isLinked(item)
              ? 'border-primary/50'
              : 'border-border'}"
            data-installation={item.source.ref}
            data-server={item.source.server_id}
            data-chosen={same(item)}
          >
            <div class="min-w-0 text-sm">
              <p class="font-medium">
                {type ? tr(type) : tr("ui.existingHomeAssistant.unknownType")}
              </p>
              <p class="break-words text-muted-foreground">
                {[item.server_name, item.source.version]
                  .filter(Boolean)
                  .join(", ")}
              </p>
              {#if mark}<p class="break-words" data-testid="installation-mark">
                  <bdi>{mark}</bdi>
                </p>{/if}
              {#if item.source.state === "stale"}<p class="text-warning">
                  {tr("ui.services.adoptionDraft.notCurrent")}
                </p>{/if}
              {#if elsewhere(item)}<p data-testid="existing-elsewhere">
                  {tr(
                    item.kit_deployment_id
                      ? "ui.existingHomeAssistant.otherHomelab"
                      : "ui.existingHomeAssistant.noHomelab",
                  )}
                </p>{/if}
              {#if same(item)}<p>
                  {tr("ui.existingHomeAssistant.chosen")}
                </p>{/if}
            </div>
            <div class="flex flex-wrap gap-2">
              {#if same(item)}<Button
                  variant="ghost"
                  disabled={busy}
                  onclick={discard}
                  >{tr("ui.existingHomeAssistant.discard")}</Button
                >{/if}
              {#if elsewhere(item) && item.kit_deployment_id}
                <Button
                  variant="secondary"
                  disabled={busy}
                  onclick={() =>
                    goto(
                      existingHomeAssistantHref({
                        installation: item.source.ref,
                        server: item.source.server_id,
                        from: "configure",
                        stack: item.kit_deployment_id,
                      }),
                    )}
                  testId="existing-other-homelab"
                  >{tr("ui.existingHomeAssistant.openOther")}</Button
                >
              {:else}<Button
                  variant={same(item) ? "primary" : "secondary"}
                  disabled={busy || !choiceLoaded}
                  onclick={() => void proceed(item)}
                  testId="existing-continue">{tr(NEXT[item.next_step])}</Button
                >{/if}
            </div>
          </li>
        {/each}
      </ul>
      <div class="mt-4"><HouseholdRoomsLink /></div>
      {#if !searchComplete(found)}
        <div
          class="mt-4 flex flex-wrap items-center gap-3 text-sm"
          data-testid="existing-maybe-more"
        >
          <p>{tr("ui.existingHomeAssistant.maybeMore")}</p>
          <Button
            variant="secondary"
            disabled={loading}
            onclick={() => void load()}
            >{tr("ui.existingHomeAssistant.checkAgain")}</Button
          >
        </div>
      {/if}
    {:else}
      <ExistingHomeAssistantSearchNote
        list={found}
        addressHref="#address"
        busy={loading}
        onRetry={() => void load()}
      />
    {/if}
  {/if}
  {#key ownStack}
    <ExistingHomeAssistantAddress
      stack={ownStack}
      onLinked={() => (linkedNow += 1)}
    />
  {/key}
  {#key linkedNow}<HomeAssistantConnections
      rooms={!found?.items.length}
    />{/key}
</div>
