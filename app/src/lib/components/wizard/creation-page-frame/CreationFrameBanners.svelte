<!-- Restored draft and profile status only. Validation belongs to each field. -->
<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";

  interface Props {
    profileStatus?: "applied" | "failed";
    draftRestored: boolean;
    profileChoicesChanged: boolean;
    onDismissDraftRestored: () => void;
  }

  let {
    profileStatus,
    draftRestored,
    profileChoicesChanged,
    onDismissDraftRestored,
  }: Props = $props();
</script>

{#if profileStatus}
  <p
    class="mb-4 rounded-lg border px-4 py-3 text-sm {profileStatus === 'failed'
      ? 'border-warning/30 bg-warning/10 text-foreground'
      : 'border-border bg-muted/40 text-muted-foreground'}"
    role="status"
    data-testid="self-disclosure-status"
    data-state={profileStatus}
  >
    {tr(`wizard.selfDisclosure.${profileStatus}`)}
  </p>
{/if}

{#if draftRestored || profileChoicesChanged}
  <p
    class="mb-6 flex items-start justify-between gap-3 rounded-lg border border-info/30 bg-info/10 px-4 py-3 text-sm text-foreground"
    role="status"
    data-testid="wizard-draft-restored"
  >
    <span>{profileChoicesChanged
      ? tr("wizard.catalog.changed")
      : tr("wizard.draft.restored")}</span>
    <button
      type="button"
      class="shrink-0 text-sm underline underline-offset-2"
      onclick={onDismissDraftRestored}
    >
      {tr("ui.common.dismiss")}
    </button>
  </p>
{/if}
