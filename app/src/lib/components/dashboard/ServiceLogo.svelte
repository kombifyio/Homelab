<script lang="ts">
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import { canonicalServiceLogo } from "#lib/application-logo.js";
  import type { CanonicalService } from "#lib/api/services.js";

  let {
    service,
    class: className = "h-7 w-7",
    plate = true,
  }: {
    service: CanonicalService;
    class?: string;
    /** False when the logo stands on the page itself, without a light plate. */
    plate?: boolean;
  } = $props();

  // On a light plate the logo uses the light variant in every theme; on the
  // page it follows the theme. Viewer override first, then the recognition's
  // logo, then the mirrored icon of the vendor domain.
  const logo = $derived(
    canonicalServiceLogo(service, plate ? "light" : undefined),
  );
</script>

<span
  class="inline-flex shrink-0 items-center justify-center text-muted-foreground {className}"
  aria-hidden="true"
>
  <BrandLogoScope domain={logo.domain} logoUrl={logo.src}>
    <!-- No monogram: an unknown app gets the neutral app glyph. -->
    <BrandLogoIcon class="h-full w-full object-contain" />
  </BrandLogoScope>
</span>
