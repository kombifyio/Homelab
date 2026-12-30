<!--
  The name, description, icon and links kombify shows for an own application.
  Fields left empty keep what the catalog knows about the app; saving changes
  nothing on the server. Homelab checks every value again and names the part it
  does not accept.
-->
<script lang="ts">
  import { Select } from "@kombiverselabs/ui/primitives";
  import { tr } from "#lib/i18n.svelte.js";
  import Modal from "#lib/components/Modal.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import type {
    ApplicationLink,
    ApplicationLinkKind,
    CanonicalService,
    OwnApplicationProfile,
  } from "#lib/api/services.js";
  import { appIconUrl, isAppIconSlug } from "#lib/brand-logo.js";
  import { platformDisplayName } from "#lib/services/application-access.js";
  import { saveOwnApplicationProfile } from "#lib/services/own-application.js";

  let {
    component,
    onClose,
    onSaved,
  }: {
    component: CanonicalService;
    onClose: () => void;
    onSaved: () => Promise<void>;
  } = $props();

  type LinkDraft = {
    id: number;
    kind: ApplicationLinkKind;
    platform: NonNullable<ApplicationLink["platform"]>;
    label: string;
    url: string;
  };

  const MAX_LINKS = 12;
  const PLATFORMS = [
    "web",
    "ios",
    "android",
    "windows",
    "macos",
    "linux",
  ] as const;
  const FIELD =
    "w-full rounded-md border border-border bg-background px-2.5 py-1.5 text-sm text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none";

  let nextId = 0;
  function drafts(links?: ApplicationLink[]): LinkDraft[] {
    return (links ?? []).map((link) => ({
      id: nextId++,
      kind: link.kind,
      platform: link.platform ?? "web",
      label: link.label,
      url: link.url,
    }));
  }

  // The dialog edits what was stored when it opened; a refresh of the page
  // behind it never overwrites what somebody is typing.
  // svelte-ignore state_referenced_locally
  const stored = component.own_application?.profile ?? {};
  // svelte-ignore state_referenced_locally
  const known = component.own_application?.profile_defaults ?? {};
  let displayName = $state(stored.display_name ?? "");
  let summary = $state(stored.summary ?? "");
  let icon = $state(stored.icon ?? "");
  let links = $state(drafts(stored.links));
  let busy = $state(false);
  let failed = $state<{ field?: string; message: string } | null>(null);
  let failedIcon = $state("");
  let form = $state<HTMLFormElement | null>(null);

  const slug = $derived(icon.trim().toLowerCase());
  const shownIcon = $derived(slug || known.icon || "");
  const kinds = $derived(
    (["guide", "client", "source", "support"] as const).map((value) => ({
      value,
      label: tr(`ui.ownApp.profile.kind.${value}`),
    })),
  );
  const platforms = PLATFORMS.map((value) => ({
    value,
    label: platformDisplayName(value),
  }));

  function addLink() {
    links.push({
      id: nextId++,
      kind: "guide",
      platform: "web",
      label: "",
      url: "",
    });
  }

  function profile(): OwnApplicationProfile {
    const out: OwnApplicationProfile = {};
    if (displayName.trim()) out.display_name = displayName.trim();
    if (summary.trim()) out.summary = summary.trim();
    if (slug) out.icon = slug;
    if (links.length > 0) {
      out.links = links.map(({ kind, platform, label, url }) => ({
        kind,
        ...(kind === "client" ? { platform } : {}),
        label: label.trim(),
        url: url.trim(),
      }));
    }
    return out;
  }

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    failed = null;
    try {
      failed = await saveOwnApplicationProfile(component, profile());
      if (!failed) {
        await onSaved();
        onClose();
      }
    } finally {
      busy = false;
    }
  }
</script>

<Modal
  title={tr("ui.ownApp.profile.title", {
    name: component.own_application?.name || component.name,
  })}
  description={tr("ui.ownApp.profile.intro")}
  {onClose}
  maxWidth="xl"
  testId="own-app-profile-dialog"
>
  <form bind:this={form} class="space-y-4 text-sm" onsubmit={save}>
    <label class="block space-y-1">
      <span class="text-xs font-medium text-foreground"
        >{tr("ui.services.stackItName")}</span
      >
      <input
        type="text"
        class={FIELD}
        bind:value={displayName}
        maxlength="80"
        autocomplete="off"
        placeholder={known.display_name ??
          component.own_application?.name ??
          ""}
        disabled={busy}
        aria-invalid={failed?.field === "display_name"}
        data-testid="own-app-profile-name"
      />
    </label>
    <label class="block space-y-1">
      <span class="text-xs font-medium text-foreground"
        >{tr("ui.ownApp.profile.summary")}</span
      >
      <input
        type="text"
        class={FIELD}
        bind:value={summary}
        maxlength="280"
        autocomplete="off"
        disabled={busy}
        aria-invalid={failed?.field === "summary"}
        data-testid="own-app-profile-summary"
      />
    </label>
    <label class="block space-y-1">
      <span class="text-xs font-medium text-foreground"
        >{tr("ui.appLogo.iconName")}</span
      >
      <span class="flex items-center gap-2">
        {#if isAppIconSlug(shownIcon) && failedIcon !== shownIcon}
          <img
            src={appIconUrl(shownIcon)}
            alt=""
            class="h-8 w-8 shrink-0 rounded-md object-contain"
            onerror={() => (failedIcon = shownIcon)}
          />
        {/if}
        <input
          type="text"
          class={FIELD}
          bind:value={icon}
          maxlength="80"
          autocomplete="off"
          autocapitalize="off"
          spellcheck="false"
          placeholder={known.icon || tr("ui.appLogo.iconPlaceholder")}
          disabled={busy}
          aria-invalid={failed?.field === "icon"}
          data-testid="own-app-profile-icon"
        />
      </span>
      <span class="block text-xs text-muted-foreground"
        >{tr("ui.ownApp.profile.iconHint")}</span
      >
    </label>

    <fieldset class="space-y-2" disabled={busy}>
      <legend class="text-xs font-medium text-foreground"
        >{tr("ui.appSheet.guidesTitle")}</legend
      >
      {#if links.length === 0 && known.links?.length}
        <p class="text-xs text-muted-foreground">
          {tr("ui.ownApp.profile.linksKnown")}
        </p>
      {/if}
      {#each links as link, index (link.id)}
        <div
          class="space-y-2 rounded-lg border border-border/70 p-3"
          data-testid="own-app-profile-link"
          data-invalid={failed?.field?.startsWith(`links[${index}]`) ||
            undefined}
        >
          <div class="flex flex-wrap items-end gap-2">
            <Select
              label={tr("ui.ownApp.profile.kind")}
              options={kinds}
              value={link.kind}
              onchange={(next) => (link.kind = next as LinkDraft["kind"])}
            />
            {#if link.kind === "client"}
              <Select
                label={tr("ui.ownApp.profile.platform")}
                options={platforms}
                value={link.platform}
                onchange={(next) =>
                  (link.platform = next as LinkDraft["platform"])}
              />
            {/if}
            <Button
              size="sm"
              variant="ghost"
              class="ms-auto"
              onclick={() => links.splice(index, 1)}
              testId="own-app-profile-link-remove"
              >{tr("ui.ownApp.remove.button")}</Button
            >
          </div>
          <label class="block space-y-1">
            <span class="text-xs text-muted-foreground"
              >{tr("ui.ownApp.profile.label")}</span
            >
            <input
              type="text"
              class={FIELD}
              bind:value={link.label}
              maxlength="60"
              required
              autocomplete="off"
            />
          </label>
          <label class="block space-y-1">
            <span class="text-xs text-muted-foreground"
              >{tr("ui.ownApp.profile.url")}</span
            >
            <input
              type="url"
              class={FIELD}
              bind:value={link.url}
              maxlength="512"
              required
              autocomplete="off"
              spellcheck="false"
              placeholder="https://"
            />
          </label>
        </div>
      {/each}
      <div class="flex flex-wrap gap-2">
        {#if links.length < MAX_LINKS}
          <Button
            size="sm"
            variant="secondary"
            onclick={addLink}
            testId="own-app-profile-link-add">{tr("nav.edit.addLink")}</Button
          >
        {/if}
        {#if links.length === 0 && known.links?.length}
          <Button
            size="sm"
            variant="ghost"
            onclick={() => (links = drafts(known.links))}
            testId="own-app-profile-links-known"
            >{tr("ui.ownApp.profile.linksCopy")}</Button
          >
        {/if}
      </div>
    </fieldset>
    {#if failed}<ErrorCallout message={failed.message} />{/if}
  </form>
  {#snippet footer()}
    <Button variant="secondary" onclick={onClose}
      >{tr("ui.importExportModal.cancel")}</Button
    >
    <Button
      variant="primary"
      disabled={busy}
      onclick={() => form?.requestSubmit()}
      testId="own-app-profile-save">{tr("common.save")}</Button
    >
  {/snippet}
</Modal>
