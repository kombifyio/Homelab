<!--
  A view whose code is fetched when it is first shown: a secondary settings tab,
  or a dialog nobody has opened yet. The chunk is not part of the page that
  hosts it.

  - While the chunk arrives a tab shows the quiet loading line; a dialog
    (`quiet`) shows nothing, so a closed-looking page never gains a stray line.
  - A chunk that fails is forgotten, never cached: a tab offers "Try again", a
    dialog (`quiet`) calls `onAbort` so its owner closes it and the next open
    asks the network again. Nothing stays half open.
  - Escape (not already handled) before a dialog has arrived also calls
    `onAbort`: the person asked to close it, so it does not appear afterwards.
  - Leaving before the chunk arrives (the dialog was closed, the tab changed)
    drops the result; the view is never mounted late.
  - A failure a tab shows is announced to assistive technology (`role="alert"`).
  - A stale-build failure is handled by the client hooks (`stale-build.ts`),
    exactly as for a route chunk.
-->
<script lang="ts" generics="P extends Record<string, any> = Record<string, never>">
  import type { Component } from "svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { tr } from "#lib/i18n.svelte.js";

  interface Props {
    /** Dynamic import of the view; its default export is the view. A new function loads the new view. */
    load: () => Promise<{ default: Component<P> }>;
    /** Props handed to the view. */
    props?: P;
    /** A dialog: show nothing while loading; a failure or Escape reports through `onAbort`. */
    quiet?: boolean;
    /** The owner closes the dialog (it did not load, or Escape came before it did). */
    onAbort?: () => void;
    /** The view has arrived and is mounted (not called for a result that came too late). */
    onLoaded?: () => void;
  }

  let { load, props, quiet = false, onAbort, onLoaded }: Props = $props();

  let view = $state.raw<Component<P> | null>(null);
  let failed = $state(false);
  // "Try again" asks the effect below for a fresh attempt.
  let retryCount = $state(0);
  // Escape came first: a result that arrives afterwards must not mount, and a
  // second Escape must not report again. Bookkeeping, not rendered state.
  let aborted = false;

  $effect(() => {
    void retryCount;
    const loader = load;
    let cancelled = false;
    view = null;
    failed = false;
    aborted = false;
    loader()
      .then((module) => {
        if (cancelled || aborted) return;
        view = module.default;
        onLoaded?.();
      })
      .catch(() => {
        if (cancelled || aborted) return;
        if (quiet) onAbort?.();
        else failed = true;
      });
    return () => {
      cancelled = true;
    };
  });

  // Listening only while a dialog is still on its way: once it has arrived,
  // Escape belongs to the dialog.
  $effect(() => {
    if (!quiet || view) return;
    const onKeydown = (event: KeyboardEvent) => {
      if (aborted || event.key !== "Escape" || event.defaultPrevented) return;
      event.preventDefault();
      aborted = true;
      onAbort?.();
    };
    window.addEventListener("keydown", onKeydown);
    return () => window.removeEventListener("keydown", onKeydown);
  });
</script>

{#if view}
  {@const View = view}
  <View {...props ?? ({} as P)} />
{:else if failed}
  <div role="alert">
    <Button variant="secondary" onclick={() => retryCount++}>
      {tr("common.retry")}
    </Button>
  </div>
{:else if !quiet}
  <LoadingNote label={tr("common.loadingShort")} />
{/if}
