<!--
  Homelab's parts of the shared first-steps list (`UseCaseFirstSteps` from
  `@kombiverselabs/ui/usecase`): the ready head above it, the controls of an
  open step (Kubi, QR code, Later) and the QR panel under a phone step. The
  completion screens render them into the list's `head`, `action` and
  `detail` snippets; the list itself, its marks and its states are the
  package's.
-->
<script module lang="ts">
  import { CircleCheck } from "@lucide/svelte";
  import type { UseCaseFirstStepItem } from "@kombiverselabs/ui/usecase";
  import { companion } from "#lib/companion/ask.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    phoneStep,
    platformLabel,
    qrPath,
    storeClients,
    type FirstStepChoices,
    type ReadyUseCase,
  } from "./readyFirstSteps.svelte.js";

  export { readyHead, stepAction, stepDetail };
</script>

{#snippet readyHead(useCase: ReadyUseCase, stackName: string)}
  <header class="ready-head">
    <CircleCheck size={22} aria-hidden="true" />
    <div>
      <h3>{tr("useCaseFirstSteps.ready", { useCase: useCase.title })}</h3>
      <p>
        {#if useCase.app && stackName}
          {tr("useCaseFirstSteps.runsOn", {
            app: useCase.app,
            server: stackName,
          })}
        {/if}
        {tr("useCaseFirstSteps.fewSteps")}
      </p>
    </div>
  </header>
{/snippet}

{#snippet stepAction(
  choices: FirstStepChoices,
  useCase: ReadyUseCase,
  step: UseCaseFirstStepItem,
)}
  {@const id = choices.key(useCase, step)}
  {@const clients = phoneStep(step) ? storeClients(useCase.clients) : []}
  {#if choices.handed[id]}
    <span class="step-state">{tr("useCaseFirstSteps.withKubi")}</span>
  {:else if step.agent && companion.available}
    <button
      type="button"
      data-kx="control"
      data-variant="primary"
      data-testid="first-step-kubi"
      onclick={() => choices.handToKubi(useCase, [step])}
    >
      {tr("useCaseFirstSteps.kubiDoes")}
    </button>
  {:else if clients.length > 0}
    <button
      type="button"
      data-kx="control"
      aria-expanded={choices.openQr === id}
      data-testid="first-step-qr"
      onclick={() => choices.toggleQr(useCase, step)}
    >
      {tr("useCaseFirstSteps.qr")}
    </button>
  {:else if step.agent}
    <span class="step-state">{tr("useCaseFirstSteps.kubiOffers")}</span>
  {/if}
  {#if !choices.handed[id]}
    <button
      type="button"
      data-kx="control"
      class="later"
      aria-pressed={Boolean(step.later)}
      data-testid="first-step-later"
      onclick={() => choices.toggleLater(useCase, step)}
    >
      {tr("useCaseFirstSteps.later")}
    </button>
  {/if}
{/snippet}

{#snippet stepDetail(
  choices: FirstStepChoices,
  useCase: ReadyUseCase,
  step: UseCaseFirstStepItem,
)}
  {@const clients = phoneStep(step) ? storeClients(useCase.clients) : []}
  {#if choices.openQr === choices.key(useCase, step) && clients.length > 0}
    <div class="qr-panel" data-testid="first-step-qr-panel">
      {#each clients as client (client.url)}
        {@const qr = qrPath(client.url)}
        <a href={client.url} target="_blank" rel="noreferrer">
          <svg
            viewBox="0 0 {qr.size} {qr.size}"
            shape-rendering="crispEdges"
            role="img"
            aria-label={tr("useCaseFirstSteps.qrFor", {
              app: useCase.app,
              platform: platformLabel(client),
            })}
          >
            <path d={qr.path} fill="#000" />
          </svg>
          <span>{platformLabel(client)}</span>
        </a>
      {/each}
      <p>{tr("useCaseFirstSteps.qrHint")}</p>
    </div>
  {/if}
{/snippet}

<style>
  .ready-head {
    display: flex;
    gap: 12px;
    align-items: flex-start;
    padding: 14px;
    border-radius: 14px;
    background: color-mix(in oklab, var(--success, #16a34a) 10%, transparent);
    box-shadow: inset 0 0 0 1px
      color-mix(in oklab, var(--success, #16a34a) 32%, transparent);
  }
  .ready-head :global(svg) {
    flex: none;
    color: var(--success, #16a34a);
  }
  .ready-head h3 {
    margin: 0;
    font-size: 17px;
    font-weight: 700;
  }
  .ready-head p {
    margin: 2px 0 0;
    font-size: 13px;
    color: var(--muted-foreground);
  }
  .later[aria-pressed="true"] {
    box-shadow: inset 0 0 0 1px var(--border);
  }
  .step-state {
    align-self: center;
    font-size: 12px;
    font-weight: 600;
    color: var(--muted-foreground);
  }
  .qr-panel {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-end;
    gap: 14px;
  }
  .qr-panel a {
    display: grid;
    justify-items: center;
    gap: 4px;
    font-size: 12px;
    color: var(--foreground);
    text-decoration: none;
  }
  .qr-panel svg {
    width: 112px;
    height: 112px;
    border-radius: 8px;
    background: #fff;
    border: 1px solid var(--border);
  }
  .qr-panel p {
    flex-basis: 100%;
    margin: 0;
    font-size: 12px;
    color: var(--muted-foreground);
  }
</style>
