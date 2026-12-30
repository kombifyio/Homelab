<script lang="ts">
  /**
   * After a rollback that kept the saved setup, that setup still contains the
   * undone change and Homelab applies it nowhere until the owner confirms it.
   * One line with one button says so; the dialog behind it confirms exactly the
   * setup the page was loaded with. An agent is refused.
   */
  import { TriangleAlert } from "@lucide/svelte";
  import { Dialog } from "@kombiverselabs/ui/primitives";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    confirmSavedSetup,
    type SavedSetupDecision,
  } from "#lib/api/stacks.js";

  interface Props {
    stackId: string;
    decision: SavedSetupDecision;
    onChanged?: () => void | Promise<void>;
  }

  let { stackId, decision, onChanged }: Props = $props();

  let open = $state(false);
  let submitting = $state(false);
  let error = $state<string | null>(null);

  /** For these a repeated rollback keeps the saved setup again. */
  const rollbackHelps = $derived(
    !["address_changed", "several_servers"].includes(decision.reason_code),
  );

  async function confirm() {
    if (submitting) return;
    submitting = true;
    error = null;
    try {
      await confirmSavedSetup(stackId, decision.spec_sha256);
      open = false;
      await onChanged?.();
    } catch (cause) {
      const parsed = parseApiError(cause);
      const reason = (parsed.details as { reason_code?: unknown } | undefined)
        ?.reason_code;
      if (reason === "saved_setup_changed") {
        error = tr("ui.savedSetup.changed");
        await onChanged?.();
      } else if (reason === "saved_setup_owner_person_only") {
        error = tr("ui.privilegedRoute.personOnly");
      } else {
        error = parsed.message;
      }
    } finally {
      submitting = false;
    }
  }
</script>

<ErrorCallout
  class="flex-wrap items-center"
  tone="warning"
  testId="saved-setup-decision"
>
  <TriangleAlert class="size-4 shrink-0" aria-hidden="true" />
  <p class="min-w-0 flex-1 basis-56 text-sm text-foreground">
    {tr("ui.savedSetup.notice")}
  </p>
  <Button
    variant="primary"
    onclick={() => (open = true)}
    testId="saved-setup-open"
  >
    {tr("ui.savedSetup.open")}
  </Button>
</ErrorCallout>

<Dialog
  {open}
  title={tr("ui.savedSetup.title")}
  closeLabel={tr("ui.common.close")}
  onclose={() => (open = false)}
>
  <p class="text-sm text-foreground">{tr("ui.savedSetup.effect")}</p>
  {#if rollbackHelps}
    <p class="mt-2 text-sm text-muted-foreground">
      {tr("ui.savedSetup.rollbackAgain")}
    </p>
  {/if}
  {#if error}
    <ErrorCallout class="mt-4" message={error} />
  {/if}
  {#snippet footer()}
    <Button
      variant="primary"
      disabled={submitting}
      onclick={() => void confirm()}
      testId="saved-setup-confirm"
    >
      {submitting ? tr("ui.savedSetup.working") : tr("ui.savedSetup.confirm")}
    </Button>
  {/snippet}
</Dialog>
