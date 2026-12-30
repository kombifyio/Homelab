<!--
  Step 1 of adding an own application: search by name or paste a Docker
  Compose text. What kombify offers as a use case stands first and leads into
  its own creation; everything else is set up as an own application.
-->
<script lang="ts">
  import { onMount } from "svelte";
  import { ChevronRight } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { appIconUrl, isAppIconSlug } from "#lib/brand-logo.js";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import {
    listOfferedUseCases,
    listRecipes,
    type OfferedUseCase,
    type RecipeSource,
    type RecipeSummary,
  } from "#lib/api/ownApplicationCreation.js";
  import {
    isOffered,
    matchingOffers,
    MAX_COMPOSE_BYTES,
    offeredNames,
  } from "#lib/services/own-application-creation.js";

  let {
    busy,
    query = $bindable(""),
    compose = $bindable(null),
    form = $bindable(null),
    onChoose,
  }: {
    busy: boolean;
    query?: string;
    /** The pasted text; null while the person searches by name. */
    compose?: string | null;
    form?: HTMLFormElement | null;
    onChoose: (source: RecipeSource) => void;
  } = $props();

  const PAGE = 20;
  const FIELD =
    "block w-full rounded-md border border-border bg-background px-2.5 py-1.5 font-normal text-foreground focus:border-primary focus:outline-none";
  const ROW =
    "flex w-full items-center gap-3 rounded-lg px-2 py-2 text-start text-sm hover:bg-muted focus-visible:outline-2 focus-visible:outline-ring disabled:opacity-60";

  let useCases = $state.raw<OfferedUseCase[]>([]);
  let recipes = $state.raw<RecipeSummary[] | null>(null);
  let total = $state(0);
  let limit = $state(PAGE);
  let failed = $state(false);
  let asked = 0;

  const offers = $derived(matchingOffers(useCases, query));
  const offered = $derived(offeredNames(useCases));
  const others = $derived(
    recipes?.filter((recipe) => !isOffered(offered, recipe)) ?? null,
  );
  /** The use-case catalog names no logo; the recipe of the same app does. */
  const iconOf = (application: string) =>
    recipes?.find((recipe) => recipe.display_name === application)?.icon;
  const tooLong = $derived(
    compose !== null &&
      new TextEncoder().encode(compose).length > MAX_COMPOSE_BYTES,
  );

  async function search(text: string, size: number) {
    const turn = ++asked;
    failed = false;
    try {
      const found = await listRecipes(text.trim(), size);
      if (turn !== asked) return;
      recipes = found.recipes;
      total = found.total;
    } catch {
      if (turn === asked) failed = true;
    }
  }

  // Typing asks once it pauses; the list shown before stays until the answer.
  $effect(() => {
    const [text, size] = [query, limit];
    const wait = setTimeout(() => void search(text, size), recipes ? 250 : 0);
    return () => clearTimeout(wait);
  });

  onMount(async () => {
    try {
      useCases = await listOfferedUseCases();
    } catch {
      // Without the offer every application is still found by its recipe.
    }
  });

  function submit(event: SubmitEvent) {
    event.preventDefault();
    if (compose?.trim() && !tooLong && !busy) onChoose({ compose });
  }
</script>

{#snippet logo(name: string, icon?: string)}
  <span class="inline-flex h-8 w-8 shrink-0" aria-hidden="true">
    <BrandLogoScope
      logoUrl={isAppIconSlug(icon) ? appIconUrl(icon) : undefined}
    >
      <BrandLogoIcon
        class="h-full w-full object-contain"
        fallbackLabel={name}
      />
    </BrandLogoScope>
  </span>
{/snippet}

{#if compose !== null}
  <form bind:this={form} class="space-y-2 text-sm" onsubmit={submit}>
    <label class="block space-y-1.5 font-medium">
      <span class="block">{tr("ui.ownApp.create.compose.label")}</span>
      <textarea
        class="{FIELD} h-64 resize-y font-mono text-xs"
        dir="ltr"
        bind:value={compose}
        spellcheck="false"
        autocomplete="off"
        autocapitalize="off"
        disabled={busy}
        aria-invalid={tooLong}
        aria-describedby="own-app-compose-hint"
        data-autofocus
        data-step-focus
        data-testid="own-app-compose"></textarea>
    </label>
    <p
      id="own-app-compose-hint"
      class={tooLong ? "text-destructive" : "text-muted-foreground"}
    >
      {tr(
        tooLong
          ? "ui.ownApp.create.compose.tooLong"
          : "ui.ownApp.create.compose.hint",
      )}
    </p>
  </form>
{:else}
  <label class="block space-y-1.5 text-sm font-medium">
    <span class="block">{tr("ui.appWishes.name")}</span>
    <input
      type="search"
      class={FIELD}
      bind:value={query}
      oninput={() => (limit = PAGE)}
      maxlength="60"
      autocomplete="off"
      disabled={busy}
      data-autofocus
      data-step-focus
      data-testid="own-app-search"
    />
  </label>

  {#if offers.length > 0}
    <ul class="mt-3" data-testid="own-app-offers">
      {#each offers as offer (`${offer.id}/${offer.application}`)}
        <li>
          <a
            class={ROW}
            href={`/use-cases/new?use-case=${encodeURIComponent(offer.id)}`}
          >
            {@render logo(offer.application, iconOf(offer.application))}
            <span class="min-w-0 flex-1">
              <span class="block break-words font-medium"
                ><bdi>{offer.application}</bdi></span
              >
              <span class="block text-xs text-muted-foreground"
                >{tr("ui.ownApp.create.offered", {
                  useCase: offer.useCase,
                })}</span
              >
            </span>
            <ChevronRight
              class="h-4 w-4 shrink-0 text-muted-foreground rtl:rotate-180"
              aria-hidden="true"
            />
          </a>
        </li>
      {/each}
    </ul>
  {/if}

  {#if failed}
    <ErrorCallout
      class="mt-3"
      testId="own-app-search-error"
      message={tr("ui.ownApp.create.searchFailed")}
      onRetry={() => search(query, limit)}
    />
  {:else if !others}
    <LoadingNote class="mt-4" label={tr("ui.apps.loading")} />
  {:else if others.length > 0}
    <ul class="mt-3" data-testid="own-app-recipes">
      {#each others as recipe (recipe.key)}
        <li>
          <button
            type="button"
            class={ROW}
            disabled={busy}
            onclick={() => onChoose({ app: recipe.key })}
            data-testid="own-app-recipe"
            data-key={recipe.key}
          >
            {@render logo(recipe.display_name, recipe.icon)}
            <span class="min-w-0 flex-1">
              <span class="block break-words font-medium"
                ><bdi>{recipe.display_name}</bdi></span
              >
              {#if recipe.evidence.state === "proven"}
                <span class="block text-xs text-muted-foreground"
                  >{tr("ui.ownApp.create.proven")}</span
                >
              {/if}
            </span>
            <ChevronRight
              class="h-4 w-4 shrink-0 text-muted-foreground rtl:rotate-180"
              aria-hidden="true"
            />
          </button>
        </li>
      {/each}
    </ul>
    {#if recipes && total > recipes.length && limit < 200}
      <Button
        class="mt-2"
        variant="ghost"
        size="sm"
        testId="own-app-more"
        onclick={() => (limit = Math.min(limit + 40, 200))}
        >{tr("ui.ownApp.create.more")}</Button
      >
    {/if}
  {:else if offers.length === 0}
    <p
      class="mt-4 text-sm text-muted-foreground"
      role="status"
      data-testid="own-app-none"
    >
      {tr("ui.ownApp.create.none", { query: query.trim() })}
    </p>
  {/if}
{/if}
