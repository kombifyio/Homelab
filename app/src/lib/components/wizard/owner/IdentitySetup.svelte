<script lang="ts">
  import { onMount, onDestroy } from "svelte";
  import {
    Fingerprint,
    Check,
    ArrowUpRight,
    RefreshCw,
    UsersRound,
    Copy,
  } from "@lucide/svelte";
  import {
    getHomelabIdentity,
    identityRereads,
    readHomelabIdentityNow,
    activateHomelabOwner,
    inviteHomelabMember,
    trustedIdentityActivationUrl,
    type HomelabIdentityStatus,
    type HouseholdPlannedPerson,
    type HouseholdApp,
    householdApps,
  } from "#lib/api/homelabIdentity.js";
  import {
    asOf,
    NoCurrentAnswerError,
    readUntilCurrent,
  } from "#lib/api/current-answer.js";
  import { type HomeAddressReach } from "#lib/api/server-home-address.js";
  import { ownerUsernameFromEmail } from "#lib/wizard/session-owner.js";
  import { tr, stateLabel, getLocale } from "#lib/i18n.svelte.js";
  import { cloudHref } from "#lib/cloud-links.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import OwnerReadiness from "./OwnerReadiness.svelte";
  import HouseholdAppPicker from "./HouseholdAppPicker.svelte";
  import { householdAppLabel } from "./household-app-label.js";
  /**
   * `all` is the post-creation card. The Homelab settings wizard shows the
   * owner sign-in (`owner`) and the household (`household`) as separate
   * modules over the same identity runtime. `address` is what the page knows
   * about the home's own address: the sign-in page is offered once it can open.
   */
  let {
    deploymentId,
    section = "all",
    address,
  }: {
    deploymentId: string;
    section?: "all" | "owner" | "household";
    address?: HomeAddressReach;
  } = $props();
  const showOwner = $derived(section !== "household");
  const showHousehold = $derived(section !== "owner");
  let status = $state<HomelabIdentityStatus | null>(null);
  const addressMissing = $derived(!!address && address !== "open");
  let loading = $state(true);
  let busy = $state(false);
  let error = $state("");
  let activationUrl = $state<string | null>(null);
  let invitations = $state<Record<string, { url: string; until: number }>>({});
  let expiration: ReturnType<typeof setTimeout> | undefined;
  let expired = $state<Record<string, boolean>>({});
  function expireLinks() {
    if (expiration) clearTimeout(expiration);
    let next = Infinity;
    const now = Date.now();
    for (const [ref, invite] of Object.entries(invitations)) {
      if (invite.until <= now) {
        delete invitations[ref];
        delete prepared[ref];
        expired[ref] = true;
        if (copied === ref) copied = "";
      } else next = Math.min(next, invite.until);
    }
    if (Number.isFinite(next)) expiration = setTimeout(expireLinks, Math.min(next - now, 2147483647));
  }
  let prepared = $state<Record<string, HouseholdApp[]>>({});
  let copied = $state("");
  let editUncertain = $state(false);
  let timer: ReturnType<typeof setInterval> | undefined;
  let polls = 0;
  let observingReturn = false;
  let lastReturnCheck = 0;
  let destroyed = false;

  let check = 0;
  let checkFailed = $state(false);
  const earlier = $derived(asOf(status, !loading && !checkFailed));

  function show(next: HomelabIdentityStatus) {
    // A fresh read takes precedence over a previously prepared invitation.
    for (const ref of Object.keys(invitations)) {
      const planned = next.household.planned_people?.find((person) => person.client_ref === ref);
      const current = next.household.members?.find((m) =>
        planned?.email && m.email?.toLowerCase() === planned.email.toLowerCase());
      if (next.owner.status !== "active" || next.owner.origin !== status?.owner.origin ||
          !planned || current?.status === "active" || (!current && !next.household.members_incomplete)) {
        delete invitations[ref];
        if (copied === ref) copied = "";
      }
    }
    prepared = {};
    expireLinks();
    status = next;
    if (next.owner.status === "active" || next.owner.status === "expired") {
      activationUrl = null;
      stopObservingActivation();
    }
  }

  async function refresh() {
    if (destroyed || busy) return;
    const mine = ++check;
    loading = true;
    try {
      const next = await readUntilCurrent(
        () => getHomelabIdentity(deploymentId),
        {
          ...identityRereads,
          wanted: () => mine === check && !destroyed,
          onEarlier: (answer) => {
            // What is on the page already stays until the current answer.
            if (!status && answer.owner.reason_code !== "identity_status_pending")
              show(answer);
          },
        },
      );
      if (!next) return;
      show(next);
      editUncertain = false;
      checkFailed = false;
      error = "";
      askAgainWhilePending(next);
    } catch (cause) {
      if (mine !== check || destroyed) return;
      const before = cause instanceof NoCurrentAnswerError
        ? (cause.earlier as HomelabIdentityStatus)
        : undefined;
      if (before && !status) show(before);
      askAgainWhilePending(before);
      if (checking) return;
      editUncertain = true;
      checkFailed = true;
      error = tr("wizard.identity.statusError");
    } finally {
      if (mine === check && !destroyed) loading = false;
    }
  }
  // The server's answer arrives after the first question, up to two minutes
  // later when Homelab has just started. The page asks again by itself and says
  // that it is checking instead of calling a running service not ready.
  const pendingLimitMs = 150_000;
  let pendingSince = 0;
  let pendingTimer: ReturnType<typeof setTimeout> | undefined;
  let checking = $state(false);
  function askAgainWhilePending(answer: HomelabIdentityStatus | undefined) {
    clearTimeout(pendingTimer);
    if (answer?.owner.reason_code !== "identity_status_pending") {
      pendingSince = 0;
      checking = false;
      return;
    }
    pendingSince ||= Date.now();
    checking = Date.now() - pendingSince < pendingLimitMs;
    if (checking) pendingTimer = setTimeout(askAgain, 5000);
  }
  function askAgain() {
    // An action of the person comes first; the question waits for it.
    if (busy) pendingTimer = setTimeout(askAgain, 5000);
    else void refresh();
  }
  function onActivationReturn() {
    if (destroyed || busy || loading || !activationUrl) return;
    if (document.visibilityState !== "visible") return;
    const now = Date.now();
    if (now - lastReturnCheck < 1500) return;
    lastReturnCheck = now;
    void refresh();
  }
  function stopObservingActivation() {
    if (timer) {
      clearInterval(timer);
      timer = undefined;
    }
    if (observingReturn) {
      document.removeEventListener("visibilitychange", onActivationReturn);
      window.removeEventListener("focus", onActivationReturn);
      observingReturn = false;
    }
  }
  function observeActivation() {
    stopObservingActivation();
    polls = 0;
    timer = setInterval(() => {
      if (++polls > 12 || destroyed) {
        if (timer) {
          clearInterval(timer);
          timer = undefined;
        }
        return;
      }
      if (document.visibilityState === "visible" && !loading) void refresh();
    }, 10_000);
    document.addEventListener("visibilitychange", onActivationReturn);
    window.addEventListener("focus", onActivationReturn);
    observingReturn = true;
  }
  async function activate() {
    // A check that began before this change must not answer after it.
    const interrupted = loading;
    check += 1;
    loading = false;
    busy = true;
    error = "";
    activationUrl = null;
    stopObservingActivation();
    // Open synchronously from the user gesture, so enrollment can continue
    // without replacing the wizard or depending on an unblocked async popup.
    const popup = window.open("about:blank", "_blank");
    if (popup) popup.opener = null;
    try {
      const result = await activateHomelabOwner(deploymentId);
      if (destroyed) {
        popup?.close();
        return;
      }
      if (status) {
        const { activation_url: _transient, ...owner } = result;
        status = { ...status, owner };
      }
      if (result.status === "active") {
        popup?.close();
        return;
      }
      const target = trustedIdentityActivationUrl(result);
      if (!target) {
        popup?.close();
        error = tr("wizard.identity.activationError");
        return;
      }
      activationUrl = target;
      lastReturnCheck = Date.now();
      if (popup) popup.location.replace(target);
      observeActivation();
    } catch {
      popup?.close();
      error = tr("wizard.identity.activationError");
    } finally {
      busy = false;
      if (interrupted) void refresh();
    }
  }
  function scopeLabel(apps?: string[] | null, allApps?: boolean) {
    if (allApps) return tr("wizard.identity.allApps");
    if (!apps) return tr("wizard.identity.unknownApps");
    if (!apps.length) return tr("wizard.identity.noApps");
    return new Intl.ListFormat(getLocale()).format(apps.map(householdAppLabel));
  }
  function editableMember(snapshot: HomelabIdentityStatus, person: HouseholdPlannedPerson) {
    if (snapshot.owner.status !== "active" || snapshot.household.members_incomplete || !person.email) return null;
    const matches = snapshot.household.members?.filter(
      (item) => item.email?.toLowerCase() === person.email?.toLowerCase(),
    );
    const member = matches?.length === 1 ? matches[0] : null;
    const apps = member?.apps;
    if (!member?.username || member.status !== "active" || member.all_apps ||
        !Array.isArray(apps) || new Set(apps).size !== apps.length ||
        !apps.every((app): app is HouseholdApp => householdApps.some((choice) => choice === app))) {
      return null;
    }
    return { username: member.username, apps };
  }

  async function invite(
    person: HouseholdPlannedPerson,
    apps: HouseholdApp[],
    previous?: { username: string; apps: HouseholdApp[] },
  ) {
    if (!person.email?.trim() || !apps.length || busy || loading ||
        status?.owner.status !== "active" || status.household.members_incomplete || editUncertain) return;
    busy = true;
    error = "";
    try {
      // Only replace an active member's reviewed selection. A stale, incomplete
      // or unrepresentable read needs a fresh review before another attempt.
      if (previous) {
        const next = await readHomelabIdentityNow(deploymentId);
        if (destroyed) return;
        const current = editableMember(next, person);
        if (!current || current.username !== previous.username ||
            next.owner.origin !== status.owner.origin ||
            current.apps.length !== previous.apps.length ||
            !previous.apps.every((app) => current.apps.includes(app))) {
          editUncertain = true;
          error = tr("wizard.identity.reviewApps");
          return;
        }
      }
      const username = previous?.username ?? ownerUsernameFromEmail(person.email);
      const result = await inviteHomelabMember(deploymentId, {
        ...person,
        username,
        apps,
      });
      if (destroyed) return;
      const target = trustedIdentityActivationUrl({
        ...result,
        origin: status?.owner.origin,
      });
      if (
        result.username !== username || result.client_ref !== person.client_ref ||
        result.email?.toLowerCase() !== person.email.toLowerCase() ||
        (previous && (result.status !== "active" || result.activation_url)) ||
        (!target && result.status !== "active") ||
        result.apps?.length !== apps.length ||
        !apps.every((app) => result.apps.includes(app))
      ) {
        if (previous) editUncertain = true;
        error = tr(previous ? "wizard.identity.reviewApps" : "wizard.identity.invitationError");
        return;
      }
      if (previous) {
        const member = status.household.members.find((item) => item.username === previous.username);
        if (member) member.apps = result.apps;
        delete prepared[person.client_ref];
        return;
      }
      const until = Date.parse(result.expires_at ?? "");
      if (target && (!Number.isFinite(until) || until <= Date.now())) {
        error = tr("wizard.identity.invitationError");
        return;
      }
      copied = "";
      delete expired[person.client_ref];
      prepared[person.client_ref] = result.apps;
      if (target) {
        invitations[person.client_ref] = { url: target, until };
        expireLinks();
      }
    } catch {
      if (previous) editUncertain = true;
      error = tr(previous ? "wizard.identity.reviewApps" : "wizard.identity.invitationError");
    } finally {
      busy = false;
    }
  }
  async function copyInvitation(person: HouseholdPlannedPerson) {
    expireLinks();
    const invitation = invitations[person.client_ref];
    if (!invitation) return;
    try {
      await navigator.clipboard.writeText(invitation.url);
      copied = person.client_ref;
    } catch {
      error = tr("wizard.identity.copyError");
    }
  }
  onMount(() => {
    void refresh();
  });
  onDestroy(() => {
    destroyed = true;
    clearTimeout(pendingTimer);
    stopObservingActivation();
    activationUrl = null;
    if (expiration) clearTimeout(expiration);
    invitations = {};
  });
</script>

<section
  class="identity-setup"
  aria-labelledby="identity-setup-title"
  data-testid="homelab-identity-setup"
>
  {#if showOwner}
  <div class="identity-heading">
    <Fingerprint size={31} aria-hidden="true" />
    <div>
      <p class="eyebrow">{tr("wizard.identity.eyebrow")}</p>
      <h3 id="identity-setup-title">
        {tr(
          status?.owner.status === "active"
            ? "wizard.identity.ready"
            : "wizard.identity.title",
        )}
      </h3>
    </div>
  </div>
  <div aria-live="polite">
    {#if (loading && !status) || checking || (addressMissing && address === "checking" && status?.owner.status !== "active")}<p>{tr("wizard.identity.loading")}</p>
    {:else if status?.owner.status === "active"}<p class="ready">
        <Check size={17} aria-hidden="true" />{tr("wizard.identity.active")}
      </p>
      <OwnerReadiness owner={status.owner} {deploymentId} onChanged={refresh} />
    {:else if addressMissing}<p data-testid="identity-address-missing">
        {tr(
          address === "device"
            ? "homeNames.passkeyWaits"
            : address === "setting_up"
              ? "wizard.identity.addressSettingUp"
              : address === "unavailable"
                ? "wizard.identity.addressUnavailable"
                : "wizard.identity.addressMissing",
        )}
      </p>
    {:else if activationUrl}<p data-testid="identity-activation-return-hint">
        {tr("wizard.identity.activationOpened")}
      </p>
    {:else}<p>
        {tr(
          status?.owner.status === "expired"
            ? "wizard.identity.expired"
            : status?.owner.status === "unavailable" ||
                status?.owner.status === "failed"
              ? "wizard.identity.unavailable"
              : "wizard.identity.pending",
        )}
      </p>{/if}
    {#if earlier}<p>{earlier}</p>{/if}
    {#if error}<p class="error" role="alert">{error}</p>{/if}
  </div>
  <div class="actions">
    {#if status && !addressMissing && ["pending", "expired"].includes(status.owner.status)}
      <button type="button" class="primary" disabled={busy} onclick={activate}
        ><Fingerprint size={16} aria-hidden="true" />{tr(
          status.owner.status === "expired"
            ? "wizard.identity.reissue"
            : "wizard.identity.activate",
        )}<ArrowUpRight size={14} aria-hidden="true" /></button
      >
    {/if}
    {#if activationUrl && !addressMissing}<a
        href={activationUrl}
        target="_blank"
        rel="noopener noreferrer"
        referrerpolicy="no-referrer"
        >{tr("wizard.identity.openActivation")}<ArrowUpRight
          size={14}
          aria-hidden="true"
        /></a
      >{/if}
    <button
      type="button"
      class="quiet"
      disabled={busy || loading}
      onclick={() => refresh()}
      ><RefreshCw size={14} aria-hidden="true" />{tr(
        "wizard.identity.check",
      )}</button
    >
  </div>
  {#if status?.owner.origin && !addressMissing}<p class="origin">
      {tr("wizard.identity.destination")} <span>{status.owner.origin}</span>
    </p>{/if}
  {:else}
    <button type="button" class="quiet" disabled={busy || loading} onclick={() => refresh()}>
      <RefreshCw size={14} aria-hidden="true" />{tr("wizard.identity.check")}
    </button>
    <div aria-live="polite">
      {#if (loading && !status) || checking}<p>{tr("wizard.identity.loading")}</p>{:else if earlier}<p>{earlier}</p>{/if}
      {#if error}<p class="error" role="alert">{error}</p>{/if}
    </div>
  {/if}
  {#if showHousehold && section === "household" && status}
    {#if !status.household.planned_people?.length && !status.household.members?.length && !status.household.members_incomplete}
      <p data-testid="homelab-identity-no-planned-people">
        {tr("wizard.settings.noPlannedPeople")}
      </p>
    {/if}
    <!-- People join through the household in kombify Cloud; without Cloud there is none. -->
    {#if authStore.deploymentMode === "saas"}
      <a
        class="quiet"
        href={cloudHref("/dashboard/household?tab=setup")}
        target="_blank"
        rel="noopener noreferrer"
        data-testid="homelab-identity-add-people"
        ><UsersRound size={14} aria-hidden="true" />{tr(
          "wizard.settings.addPeopleInCloud",
        )}</a
      >
    {/if}
  {/if}
  {#if showHousehold && section === "household" && status?.household.members?.length}
    <section class="household members" data-testid="homelab-identity-members">
      <h4>
        <UsersRound size={17} aria-hidden="true" />{tr(
          "wizard.settings.members",
        )}
      </h4>
      {#each status.household.members as member (member.username)}
        <div class="person">
          <div>
            <strong>{member.display_name || member.username}</strong><span
              >{member.email || member.username}</span
            >
            <span>{scopeLabel(member.apps, member.all_apps)}</span>
          </div>
          <span>{member.status ? stateLabel(member.status) : ""}</span>
        </div>
      {/each}
    </section>
  {/if}
  {#if showHousehold && status?.household.planned_people?.length}
    <section class="household">
      <h4>
        <UsersRound size={17} aria-hidden="true" />{tr(
          "wizard.identity.people",
        )}
      </h4>
      <p>
        {tr(
          status.owner.status === "active"
            ? "wizard.identity.peopleReady"
            : "wizard.identity.peopleWait",
        )}
      </p>
      {#each status.household.planned_people as person (person.client_ref)}
        {@const member = status.household.members?.find((item) => person.email && item.email?.toLowerCase() === person.email.toLowerCase())}
        {@const editable = editableMember(status, person)}
        {@const link = invitations[person.client_ref]}
        {@const confirmed = prepared[person.client_ref]}
        <div class="person">
          <div>
            <strong>{person.name || person.email}</strong><span
              >{person.email || tr("wizard.identity.emailNeeded")}</span
            >
            {#if member || prepared[person.client_ref]}
              <span>{scopeLabel(confirmed ?? member?.apps, !confirmed && member?.all_apps)}</span>
            {/if}
          </div>
          {#if link}
            <span>{tr("wizard.identity.linkUntil")} <time datetime={new Date(link.until).toISOString()}>{new Date(link.until).toLocaleString(getLocale())}</time></span>
            <button
              type="button"
              class="quiet"
              onclick={() => copyInvitation(person)}
              ><Copy size={14} aria-hidden="true" />{tr(
                copied === person.client_ref
                  ? "wizard.identity.copied"
                  : "wizard.identity.copy",
              )}</button
            >
          {:else if editable && !editUncertain}
            {#key editable.apps}
              <HouseholdAppPicker
                name={person.name || person.email || editable.username}
                current={editable.apps}
                disabled={busy || loading}
                oninvite={(apps) => invite(person, apps, editable)}
              />
            {/key}
          {:else if confirmed || member?.status === "active"}
            <span>{tr("wizard.identity.memberReady")}</span>
          {:else if member && member.status !== "pending" && member.status !== "reenrollment-required"}
            <span>{stateLabel(member.status || "unknown")}</span>
          {:else if person.email && status.owner.status === "active" && !status.household.members_incomplete && !editUncertain}
            {#if expired[person.client_ref]}<span role="status">{tr("wizard.identity.linkExpired")}</span>{/if}
            {#if member}
              <span>{tr(member.status === "pending" ? "wizard.identity.memberPending" : "wizard.identity.memberReenroll")}</span>
            {/if}
            {#key person.email}
              <HouseholdAppPicker
                name={person.name || person.email}
                disabled={busy || loading}
                oninvite={(apps) => invite(person, apps)}
              />
            {/key}
          {/if}
        </div>
      {/each}
    </section>
  {/if}
</section>

<style>
  .identity-setup {
    border-block: 1px solid var(--border);
    padding-block: 25px;
    margin-bottom: 25px;
  }
  .identity-heading {
    display: flex;
    align-items: center;
    gap: 14px;
    margin-bottom: 15px;
  }
  .identity-heading > :global(svg) {
    color: var(--primary);
  }
  .eyebrow {
    font-size: 10px;
    letter-spacing: 0.1em;
    text-transform: uppercase;
    color: var(--primary);
  }
  h3 {
    font-size: 22px;
    font-weight: 600;
    letter-spacing: -0.025em;
  }
  p,
  .person span {
    font-size: 13px;
    line-height: 1.7;
    color: var(--muted-foreground);
  }
  .actions,
  button,
  a,
  h4,
  .ready {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .actions {
    flex-wrap: wrap;
    gap: 12px;
    margin-top: 18px;
  }
  button,
  a {
    font-size: 12px;
    font-weight: 550;
    padding: 9px 12px;
    border-radius: var(--radius);
  }
  button:focus-visible,
  a:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 3px;
  }
  button:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
  .primary {
    background: var(--primary);
    color: var(--primary-foreground);
  }
  .quiet,
  a {
    color: var(--primary);
  }
  .origin {
    font-size: 11px;
    margin-top: 13px;
    overflow-wrap: anywhere;
  }
  .origin span {
    color: var(--foreground);
  }
  .error {
    color: var(--destructive);
    margin-top: 10px;
  }
  .ready {
    color: var(--success);
  }
  .household {
    border-top: 1px solid var(--border);
    padding-top: 22px;
    margin-top: 25px;
  }
  h4 {
    font-size: 15px;
    font-weight: 600;
    margin-bottom: 8px;
  }
  .person {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    overflow-wrap: anywhere;
    gap: 10px;
    padding-block: 13px;
    border-bottom: 1px solid var(--border);
  }
  .person > div {
    display: grid;
    gap: 2px;
  }
  .person strong {
    font-size: 13px;
  }
</style>
