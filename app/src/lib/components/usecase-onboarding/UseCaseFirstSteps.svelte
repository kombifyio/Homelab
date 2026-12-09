<!--
  The first steps of the use cases a rollout just made ready (owner-approved
  concept "Anwendungsfall-Onboarding"). The run recorded, per use case, the
  backend it installed and the first steps the person chose
  (wizard.use_case_onboarding in the homelab intent); the pinned release
  catalog supplies their words and the app's official clients. A step Kubi
  can do is handed to Kubi; a phone step shows the app as a QR code; every
  step can wait. The same steps reach Cloud and Kubi through the
  homelab.on_use_case_ready event, so nothing here is the only way in.
-->
<script lang="ts">
  import { onMount } from "svelte";
  import { encode } from "uqr";
  import { CircleCheck } from "@lucide/svelte";
  import { getHomelab } from "#lib/api/homelab.js";
  import { loadUseCaseCatalog, type UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
  import type { ServiceClient } from "#lib/api/services.js";
  import { companion } from "#lib/companion/ask.svelte.js";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import { useCaseTitle } from "#lib/wizard/creationGoalText.js";
  import {
    copyText,
    useCaseOnboarding,
    type UseCaseFirstStep,
  } from "#lib/wizard/useCaseOnboarding.js";
  import FirstStepMark from "./FirstStepMark.svelte";
  import type { Snippet } from "svelte";

  let {
    stackId,
    runId = "",
    stackName = "",
    footer,
  }: {
    stackId: string;
    /** Only the use cases this run added; all of the deployment when empty. */
    runId?: string;
    stackName?: string;
    /** The way back to the homelab, beside "Leave all to Kubi". */
    footer?: Snippet;
  } = $props();

  interface ReadyUseCase {
    slug: string;
    title: string;
    app: string;
    steps: UseCaseFirstStep[];
    clients: ServiceClient[];
  }

  let ready = $state<ReadyUseCase[]>([]);
  let handed = $state<Record<string, boolean>>({});
  let later = $state<Record<string, boolean>>({});
  let openQr = $state("");
  const locale = $derived(getLocale());

  onMount(() => {
    void load();
  });

  async function load() {
    const [home, catalog] = await Promise.all([
      getHomelab().catch(() => null),
      loadUseCaseCatalog().catch(() => new Map<string, UseCaseCatalogView>()),
    ]);
    const wizard = (home?.homelab?.intent?.wizard ?? {}) as Record<string, unknown>;
    const recorded = (wizard.use_case_onboarding ?? {}) as Record<string, unknown>;
    const next: ReadyUseCase[] = [];
    for (const [slug, raw] of Object.entries(recorded).sort(([a], [b]) => a.localeCompare(b))) {
      const entry = (raw ?? {}) as Record<string, unknown>;
      if (entry.stack_id !== stackId || (runId && entry.run_id !== runId)) continue;
      const view = catalog.get(slug);
      const onboarding = useCaseOnboarding(view);
      const chosen = Array.isArray(entry.first_steps)
        ? entry.first_steps.map((step) => {
            const id = (step as { id?: unknown } | null)?.id;
            return typeof id === "string" ? id : "";
          })
        : [];
      const steps = onboarding.firstSteps.filter((step) => chosen.includes(step.id));
      if (steps.length === 0) continue;
      const alternative = typeof entry.alternative === "string" ? entry.alternative : "";
      next.push({
        slug,
        title: useCaseTitle(slug),
        app: view?.components.find((component) => component.id === alternative)?.name ?? "",
        steps,
        clients: onboarding.clients[alternative] ?? [],
      });
    }
    ready = next;
  }

  const kubi = $derived(companion.available);
  const key = (useCase: ReadyUseCase, step: UseCaseFirstStep) => `${useCase.slug}/${step.id}`;
  const phoneStep = (step: UseCaseFirstStep) =>
    step.kind === "connect_backup" || step.kind === "install_client";

  function handToKubi(useCase: ReadyUseCase, steps: UseCaseFirstStep[]) {
    const open = steps.filter((step) => step.agent && !handed[key(useCase, step)]);
    if (open.length === 0) return;
    const prompt =
      open.length === 1
        ? tr("useCaseFirstSteps.kubiPrompt", {
            useCase: useCase.title,
            step: copyText(open[0]!.label, locale),
            summary: copyText(open[0]!.summary, locale),
          })
        : tr("useCaseFirstSteps.kubiPromptAll", {
            useCase: useCase.title,
            steps: open.map((step) => copyText(step.label, locale)).join(", "),
          });
    if (!companion.ask(prompt)) return;
    for (const step of open) handed[key(useCase, step)] = true;
  }

  function qrPath(url: string) {
    const { data, size } = encode(url, { border: 2 });
    let path = "";
    data.forEach((row, y) =>
      row.forEach((dark, x) => {
        if (dark) path += `M${x} ${y}h1v1h-1z`;
      }),
    );
    return { size, path };
  }
  const storeClients = (clients: ServiceClient[]) =>
    ["android", "ios"].flatMap((platform) => {
      const client =
        clients.find((entry) => entry.platform === platform && entry.kind === "store") ??
        clients.find((entry) => entry.platform === platform);
      return client ? [client] : [];
    });
  const platformLabel = (client: ServiceClient) =>
    client.platform === "ios"
      ? tr("useCaseFirstSteps.platform.ios")
      : tr("useCaseFirstSteps.platform.android");
  const anyAgentOpen = $derived(
    kubi &&
      ready.some((useCase) =>
        useCase.steps.some((step) => step.agent && !handed[key(useCase, step)] && !later[key(useCase, step)]),
      ),
  );
</script>

{#if ready.length > 0}
  <div class="first-steps" data-testid="use-case-first-steps">
    {#each ready as useCase (useCase.slug)}
      <section class="ready-use-case" data-use-case={useCase.slug}>
        <header class="ready-head">
          <CircleCheck size={22} aria-hidden="true" />
          <div>
            <h3>{tr("useCaseFirstSteps.ready", { useCase: useCase.title })}</h3>
            <p>
              {#if useCase.app && stackName}
                {tr("useCaseFirstSteps.runsOn", { app: useCase.app, server: stackName })}
              {/if}
              {tr("useCaseFirstSteps.fewSteps")}
            </p>
          </div>
        </header>
        <p class="eyebrow">{tr("useCaseFirstSteps.title")}</p>
        <ul>
          {#each useCase.steps as step (step.id)}
            {@const id = key(useCase, step)}
            {@const clients = phoneStep(step) ? storeClients(useCase.clients) : []}
            <li data-step={step.id} data-later={later[id] ? "true" : undefined} data-handed={handed[id] ? "true" : undefined}>
              <span class="step-icon"><FirstStepMark kind={step.kind} agent={step.agent} size={17} /></span>
              <span class="step-copy">
                <strong>
                  {copyText(step.label, locale)}
                  {#if step.agent}<span class="kubi-chip">Kubi</span>{/if}
                </strong>
                <small>{copyText(step.summary, locale)}</small>
              </span>
              <span class="step-actions">
                {#if handed[id]}
                  <span class="step-state">{tr("useCaseFirstSteps.withKubi")}</span>
                {:else if step.agent && kubi}
                  <button type="button" data-kx="control" data-variant="primary" data-testid="first-step-kubi" onclick={() => handToKubi(useCase, [step])}>
                    {tr("useCaseFirstSteps.kubiDoes")}
                  </button>
                {:else if clients.length > 0}
                  <button type="button" data-kx="control" aria-expanded={openQr === id} data-testid="first-step-qr" onclick={() => (openQr = openQr === id ? "" : id)}>
                    {tr("useCaseFirstSteps.qr")}
                  </button>
                {:else if step.agent}
                  <span class="step-state">{tr("useCaseFirstSteps.kubiOffers")}</span>
                {/if}
                {#if !handed[id]}
                  <button type="button" data-kx="control" class="later" aria-pressed={Boolean(later[id])} data-testid="first-step-later" onclick={() => (later[id] = !later[id])}>
                    {tr("useCaseFirstSteps.later")}
                  </button>
                {/if}
              </span>
              {#if openQr === id && clients.length > 0}
                <div class="qr-panel" data-testid="first-step-qr-panel">
                  {#each clients as client (client.url)}
                    {@const qr = qrPath(client.url)}
                    <a href={client.url} target="_blank" rel="noreferrer">
                      <svg viewBox="0 0 {qr.size} {qr.size}" shape-rendering="crispEdges" role="img" aria-label={tr("useCaseFirstSteps.qrFor", { app: useCase.app, platform: platformLabel(client) })}>
                        <path d={qr.path} fill="#000" />
                      </svg>
                      <span>{platformLabel(client)}</span>
                    </a>
                  {/each}
                  <p>{tr("useCaseFirstSteps.qrHint")}</p>
                </div>
              {/if}
            </li>
          {/each}
        </ul>
      </section>
    {/each}
    <div class="first-steps-foot">
      {#if anyAgentOpen}
        <button type="button" data-kx="control" data-testid="first-steps-all-kubi" onclick={() => ready.forEach((useCase) => handToKubi(useCase, useCase.steps.filter((step) => !later[key(useCase, step)])))}>
          {tr("useCaseFirstSteps.allToKubi")}
        </button>
      {/if}
      {@render footer?.()}
    </div>
  </div>
{:else if footer}
  <div class="first-steps-foot">{@render footer()}</div>
{/if}

<style>
  .first-steps {
    display: grid;
    gap: 14px;
    margin-top: 16px;
  }
  .ready-use-case {
    display: grid;
    gap: 10px;
  }
  .ready-head {
    display: flex;
    gap: 12px;
    align-items: flex-start;
    padding: 14px;
    border-radius: 14px;
    background: color-mix(in oklab, var(--success, #16a34a) 10%, transparent);
    box-shadow: inset 0 0 0 1px color-mix(in oklab, var(--success, #16a34a) 32%, transparent);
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
  .eyebrow {
    margin: 4px 0 0;
    font-family: var(--font-mono, ui-monospace, monospace);
    font-size: 10px;
    font-weight: 600;
    letter-spacing: 0.04em;
    text-transform: uppercase;
    color: var(--muted-foreground);
  }
  ul {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  li {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: center;
    gap: 12px;
    padding: 11px 0;
    border-top: 1px solid color-mix(in oklab, var(--foreground) 8%, transparent);
  }
  li:first-child {
    border-top: 0;
  }
  li[data-later] .step-copy {
    opacity: 0.6;
  }
  .step-icon {
    display: grid;
    place-items: center;
    width: 34px;
    height: 34px;
    border-radius: 10px;
    background: color-mix(in oklab, var(--foreground) 7%, transparent);
  }
  .step-copy {
    display: grid;
    gap: 2px;
    min-width: 0;
  }
  .step-copy strong {
    display: inline-flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
    font-size: 14px;
    font-weight: 600;
  }
  .step-copy small {
    font-size: 12px;
    line-height: 1.4;
    color: var(--muted-foreground);
  }
  .kubi-chip {
    padding: 1px 6px;
    border-radius: 999px;
    font-size: 9.5px;
    font-weight: 650;
    letter-spacing: 0.03em;
    text-transform: uppercase;
    color: var(--primary-foreground, #fff);
    background: var(--primary);
  }
  .step-actions {
    display: inline-flex;
    flex-wrap: wrap;
    justify-content: flex-end;
    gap: 6px;
  }
  .step-actions button,
  .first-steps-foot button {
    min-height: 34px;
    padding: 0 12px;
    border-radius: 999px;
    font-size: 13px;
    font-weight: 600;
    white-space: nowrap;
  }
  .step-actions .later[aria-pressed="true"] {
    box-shadow: inset 0 0 0 1px var(--border);
  }
  .step-state {
    align-self: center;
    font-size: 12px;
    font-weight: 600;
    color: var(--muted-foreground);
  }
  .qr-panel {
    grid-column: 2 / -1;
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
  .first-steps-foot {
    display: flex;
    flex-wrap: wrap;
    justify-content: flex-end;
    gap: 8px;
    margin-top: 4px;
  }
  @media (max-width: 520px) {
    li {
      grid-template-columns: auto minmax(0, 1fr);
    }
    .step-actions {
      grid-column: 2;
      justify-content: flex-start;
    }
  }
</style>
