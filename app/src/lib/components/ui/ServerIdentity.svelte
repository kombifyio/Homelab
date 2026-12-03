<!--
  One server's identity line, the same on every surface that names a server
  (Dashboard card, Monitoring, the Placement board): its name, its status
  from the design system's one tone table, and its facts in a fixed order
  (role, StackKit, placement), then its address.

  `status` picks how much of the status shows: `summary` is the Node's one
  compact line, `axes` spells out lifecycle, connection and health, `lamp` is
  the dot alone. With `stretch` the name link covers the nearest positioned
  ancestor, so a whole card opens the server; controls on that card sit above
  it with `relative z-10`.
-->
<script lang="ts">
  import type { Snippet } from "svelte";
  import {
    serverStatusAxes,
    type ServerStatusAxes,
  } from "@kombiverselabs/ui/server";
  import { stateLabel } from "#lib/i18n.svelte.js";
  import {
    nodeStatusSummary,
    type NodeStatusTone,
  } from "#lib/dashboard/homelab-model.js";

  interface Props {
    name: string;
    href?: string;
    axes?: ServerStatusAxes;
    status?: "summary" | "axes" | "lamp";
    /** Fixed order: role, StackKit, placement. Empty entries drop out. */
    facts?: readonly string[];
    /** Shown in mono after the facts. */
    address?: string;
    /** `md` is the Dashboard card, `sm` a compact card or column head. */
    size?: "sm" | "md";
    /** The name link covers the positioned card it sits in. */
    stretch?: boolean;
    /** Controls at the end of the name line, e.g. a "…" menu or a chevron. */
    trailing?: Snippet;
    /** Emits `<testId>-name`, `-status`, `-facts` and `-axis`. */
    testId?: string;
  }

  let {
    name,
    href,
    axes,
    status = "summary",
    facts = [],
    address = "",
    size = "md",
    stretch = false,
    trailing,
    testId,
  }: Props = $props();

  const LAMP: Record<NodeStatusTone, string> = {
    ok: "bg-success",
    warn: "bg-warning",
    error: "bg-destructive",
    info: "bg-info",
    off: "bg-muted-foreground/40",
  };
  const TEXT: Record<NodeStatusTone, string> = {
    ok: "text-success",
    warn: "text-warning",
    error: "text-destructive",
    info: "text-info",
    off: "text-muted-foreground",
  };
  /** The design system's axis tones; `primary` is the steady, fine state. */
  const AXIS_LAMP: Record<string, string> = {
    success: "bg-success",
    primary: "bg-success",
    warning: "bg-warning",
    destructive: "bg-destructive",
    info: "bg-info",
    muted: "bg-muted-foreground/50",
  };

  const summary = $derived(axes ? nodeStatusSummary(axes) : undefined);
  const axisRows = $derived(
    axes
      ? serverStatusAxes(axes).map((axis, index) => {
          const state = [axes.lifecycle, axes.connection, axes.health][index];
          const label = stateLabel(state);
          return {
            key: axis.key,
            tone: axis.tone,
            label: label.charAt(0).toUpperCase() + label.slice(1),
          };
        })
      : [],
  );
  const factLine = $derived(facts.filter(Boolean).join(" · "));
  const shownAddress = $derived(
    address && address !== "not reported" ? address : "",
  );
  const nameClass = $derived(
    size === "md"
      ? "text-[17px] font-bold tracking-tight"
      : "text-[13px] font-semibold",
  );
  const factsClass = $derived(size === "md" ? "text-[12px]" : "text-[10.5px]");
  const tid = (suffix: string) => (testId ? `${testId}-${suffix}` : undefined);
</script>

<div class="flex min-w-0 flex-col gap-1">
  <div class="flex min-w-0 items-center gap-2.5">
    {#if status === "lamp" && summary}
      <span
        class="h-2 w-2 shrink-0 rounded-full {LAMP[summary.tone]}"
        title={summary.detail}
        data-testid={tid("status")}
      ><span class="sr-only">{summary.detail}</span></span>
    {/if}
    {#if href}
      <a
        {href}
        draggable={false}
        class="min-w-0 truncate text-foreground hover:text-primary focus-visible:outline-2 focus-visible:outline-primary {nameClass} {stretch
          ? 'after:absolute after:inset-0'
          : ''}"
        data-testid={tid("name")}>{name}</a
      >
    {:else}
      <span
        class="min-w-0 truncate text-foreground {nameClass}"
        data-testid={tid("name")}>{name}</span
      >
    {/if}
    {#if status === "summary" && summary}
      <span
        class="ml-auto inline-flex shrink-0 items-center gap-1.5 text-[11px] font-medium {TEXT[
          summary.tone
        ]}"
        title={summary.detail}
        data-testid={tid("status")}
      >
        <span class="h-2 w-2 rounded-full {LAMP[summary.tone]}"></span>
        {summary.label}
        <span class="sr-only">({summary.detail})</span>
      </span>
    {/if}
    {#if trailing}
      <span
        class="relative z-10 shrink-0 {status === 'summary' && summary
          ? ''
          : 'ml-auto'}"
      >
        {@render trailing()}
      </span>
    {/if}
  </div>
  {#if factLine || shownAddress}
    <p
      class="truncate text-muted-foreground {factsClass} {size === 'md'
        ? '-mt-0.5'
        : ''}"
      title={[factLine, shownAddress].filter(Boolean).join(" · ")}
      data-testid={tid("facts")}
    >
      {factLine}{#if shownAddress}<span
          class="font-mono text-[11px] text-muted-foreground/80"
          >{factLine ? " · " : ""}{shownAddress}</span
        >{/if}
    </p>
  {/if}
  {#if status === "axes" && axes}
    <div
      class="flex flex-wrap gap-x-3.5 gap-y-1.5"
      title={summary?.detail}
      data-testid={tid("status")}
    >
      {#each axisRows as axis (axis.key)}
        <span
          class="inline-flex items-center gap-1.5 text-[10.5px] text-muted-foreground"
          data-testid={tid("axis")}
          data-axis={axis.key}
        >
          <span
            class="h-[7px] w-[7px] shrink-0 rounded-full {AXIS_LAMP[axis.tone] ??
              AXIS_LAMP.muted}"
          ></span>{axis.label}
        </span>
      {/each}
    </div>
  {/if}
</div>
