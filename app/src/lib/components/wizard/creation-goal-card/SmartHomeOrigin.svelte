<!--
  "Do you already run Home Assistant?" for Smart Home while creating or
  extending a homelab. Only "new" and "existing" are answers. Looking on the
  servers takes an earlier answer back, so a search never leaves a new
  installation behind. Which installation the person picked is kept on its own
  page and stays apart from this answer.
-->
<script lang="ts">
  import { untrack } from "svelte";
  import { addressParam, keepInAddress } from "#lib/adoption/address-state.js";
  import {
    ANSWER_PARAM,
    type ExistingHomeAssistantAnswer,
    type KeptInstallation,
  } from "#lib/adoption/existing-home-assistant.js";
  import ExistingHomeAssistantChoice from "#lib/components/ExistingHomeAssistantChoice.svelte";
  import { useCreationContext } from "#lib/creation/context.js";
  import { ORIGIN_FIELD } from "#lib/creation/core/validation.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import WizardFieldError from "../WizardFieldError.svelte";

  let {
    origin,
    onanswer,
  }: {
    origin: "new" | "existing" | undefined;
    /** Undefined takes the answer back. */
    onanswer: (origin: "new" | "existing" | undefined) => void;
  } = $props();

  const creation = useCreationContext();
  const field = useWizardField(ORIGIN_FIELD);
  // Kept in the address, so looking at an installation, reloading or signing in
  // again returns to the same search.
  let searching = $state(addressParam(ANSWER_PARAM) === "search");
  function search(next: boolean) {
    searching = next;
    keepInAddress(ANSWER_PARAM, next ? "search" : "");
  }
  const selected = $derived<ExistingHomeAssistantAnswer>(
    origin ?? (searching ? "search" : ""),
  );

  // An answer given elsewhere also ends the search; taking it back later must
  // not start it again.
  $effect(() => {
    if (origin) untrack(() => search(false));
  });

  function choose(choice: "new" | "existing" | "search") {
    search(choice === "search");
    onanswer(choice === "search" ? undefined : choice);
  }

  /** Whether an installation was picked; undefined while that is not known. */
  let picked = $state<boolean>();
  function syncKeptInstallation(
    installation: KeptInstallation | null | undefined,
  ) {
    picked = installation === undefined ? undefined : installation !== null;
  }
</script>

<div
  class="min-w-0 space-y-3"
  role="group"
  aria-label={tr("ui.existingHomeAssistant.choice.title")}
  aria-describedby={field.describedBy()}
  data-testid="smart-home-origin"
>
  <ExistingHomeAssistantChoice
    {selected}
    onSelect={choose}
    context={creation.existingHomeAssistant}
    newNote={tr("wizard.goals.smartHome.newHere")}
    onKeptInstallation={syncKeptInstallation}
  />
  <WizardFieldError {field} />
  {#if origin === "existing" && picked !== undefined}
    <p class="text-sm text-muted-foreground" data-testid="smart-home-picked">
      {tr(
        picked
          ? "wizard.goals.smartHome.originPicked"
          : "wizard.goals.smartHome.originNotPicked",
      )}
    </p>
  {/if}
</div>
