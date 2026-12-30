<script lang="ts">
  /**
   * "Wish for an app": what a person does when no use case offers the
   * application they look for. The dialog records the wish and shows what
   * became of the earlier ones. It renders nothing while own applications are
   * switched off for the person. `suggestion` fills in the name of an
   * application that could not be set up.
   */
  import { Lightbulb } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import Modal from "#lib/components/Modal.svelte";
  import { features } from "#lib/stores/features.js";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    listAppWishes,
    wishForApp,
    withdrawAppWish,
    type AppWish,
  } from "#lib/api/appWishes.js";

  let { suggestion = "" }: { suggestion?: string } = $props();

  let open = $state(false);
  let wishes = $state<AppWish[] | null>(null);
  let name = $state("");
  let busy = $state(false);
  let problem = $state("");
  let recorded = $state("");

  const enabled = $derived(
    $features.ready && features.isEnabled("own_application_creation"),
  );
  // The names the platform accepts; the server checks them again.
  const valid = $derived(
    /^[A-Za-z0-9]([A-Za-z0-9 .+_-]{0,58}[A-Za-z0-9+])?$/.test(name.trim()),
  );

  async function load() {
    problem = "";
    wishes = null;
    try {
      wishes = await listAppWishes();
    } catch {
      problem = tr("ui.appWishes.unavailable");
    }
  }

  function show() {
    open = true;
    name = suggestion;
    recorded = "";
    void load();
  }

  async function change(work: () => Promise<void>) {
    if (busy) return;
    busy = true;
    problem = recorded = "";
    try {
      await work();
      wishes = await listAppWishes();
    } catch (error) {
      problem = tr(
        error instanceof Error && "status" in error && error.status === 409
          ? "ui.appWishes.limit"
          : "ui.appWishes.failed",
      );
    } finally {
      busy = false;
    }
  }

  function submit(event: SubmitEvent) {
    event.preventDefault();
    if (!valid) return;
    void change(async () => {
      recorded = (await wishForApp(name.trim())).app_name;
      name = "";
    });
  }

  function status(wish: AppWish): string {
    return wish.state === "declined"
      ? tr(`ui.appWishes.reason.${wish.reason ?? "effort"}`)
      : tr(`ui.appWishes.state.${wish.state}`);
  }
</script>

{#if enabled}
  <Button variant="secondary" testId="app-wishes-open" onclick={show}>
    <Lightbulb class="h-4 w-4" aria-hidden="true" />
    {tr("ui.appWishes.entry")}
  </Button>
{/if}

{#if open}
  <Modal
    title={tr("ui.appWishes.entry")}
    description={tr("ui.appWishes.description")}
    maxWidth="md"
    testId="app-wishes"
    onClose={() => (open = false)}
  >
    <form class="flex flex-wrap items-end gap-2" onsubmit={submit}>
      <label class="min-w-48 flex-1 text-sm font-medium">
        {tr("ui.appWishes.name")}
        <input
          class="mt-1 w-full rounded-lg border border-border bg-input p-2 font-normal"
          bind:value={name}
          maxlength="60"
          autocomplete="off"
          placeholder="Mealie"
          data-testid="app-wishes-name"
        />
      </label>
      <Button type="submit" variant="primary" disabled={busy || !valid}>
        {tr("ui.appWishes.submit")}
      </Button>
    </form>
    {#if name.trim() && !valid}
      <p class="mt-2 text-sm text-muted-foreground">
        {tr("ui.appWishes.nameHint")}
      </p>
    {/if}
    {#if recorded}
      <p class="mt-3 text-sm" role="status">
        {tr("ui.appWishes.recorded", { app: recorded })}
      </p>
    {/if}
    {#if problem}
      <ErrorCallout
        class="mt-3"
        testId="app-wishes-error"
        message={problem}
        onRetry={wishes ? undefined : load}
      />
    {/if}

    {#if wishes?.length}
      <h3 class="mt-5 text-sm font-semibold">{tr("ui.appWishes.yours")}</h3>
      <ul class="mt-1 divide-y divide-border" data-testid="app-wishes-list">
        {#each wishes as wish (wish.app_key)}
          <li class="flex items-center gap-3 py-2 text-sm">
            <span class="min-w-0 flex-1">
              <span class="block break-words font-medium">{wish.app_name}</span>
              <span class="block text-muted-foreground">{status(wish)}</span>
            </span>
            <Button
              variant="ghost"
              size="sm"
              disabled={busy}
              ariaLabel={tr("ui.appWishes.withdrawNamed", {
                app: wish.app_name,
              })}
              onclick={() => change(() => withdrawAppWish(wish.app_key))}
            >
              {tr("ui.appWishes.withdraw")}
            </Button>
          </li>
        {/each}
      </ul>
    {:else if !wishes && !problem}
      <LoadingNote class="mt-4" label={tr("ui.appWishes.loading")} />
    {/if}
  </Modal>
{/if}
