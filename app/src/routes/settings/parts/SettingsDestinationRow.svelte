<script lang="ts">
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import { ChevronRight, ExternalLink } from "@lucide/svelte";

  export interface DestinationProfileAttrs {
    testId: string;
    res: string;
    ret: string;
    loc: string;
  }

  let {
    label,
    href,
    readout = "",
    external = false,
    profile = null,
  }: {
    label: string;
    href: string;
    readout?: string;
    external?: boolean;
    profile?: DestinationProfileAttrs | null;
  } = $props();
</script>

<!-- A row that leads one step further: the link carries the readout and the
     chevron (or the external mark) at the row's end. -->
<SettingsRow {label}>
  <a
    {href}
    target={external ? "_blank" : undefined}
    rel={external ? "noopener noreferrer" : undefined}
    aria-label={label}
    class="inline-flex min-h-11 items-center gap-2 rounded-md text-sm text-muted-foreground hover:text-foreground focus-visible:text-foreground"
    data-testid={profile?.testId}
    data-profile-res={profile?.res}
    data-profile-ret={profile?.ret}
    data-profile-loc={profile?.loc}
  >
    {#if readout}<span class="text-foreground">{readout}</span>{/if}
    {#if external}<ExternalLink size={16} aria-hidden="true" />{:else}<ChevronRight
        size={18}
        class="rtl:rotate-180"
        aria-hidden="true"
      />{/if}
  </a>
</SettingsRow>
