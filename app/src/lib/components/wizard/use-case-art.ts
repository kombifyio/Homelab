import { hasUseCaseArt } from "@kombiverselabs/ui/usecase";

// Paintings for use cases the pinned @kombiverselabs/ui release has none for
// yet (ai, marketplace, property, automation): `<id>-day.webp` and
// `<id>-night.webp`, 1280x720, in $lib/assets/use-case-art. The wizard and
// the installed overview lay one behind the shared art's glyph, so the orb
// keeps its ring, check mark, muted and unavailable states. Brand's own
// painting wins once a release ships one; then the files here can go.
const PAINTINGS = import.meta.glob<string>("../../assets/use-case-art/*.webp", {
  eager: true,
  query: "?url",
  import: "default",
});

function painting(id: string, variant: "day" | "night") {
  return PAINTINGS[`../../assets/use-case-art/${id}-${variant}.webp`];
}

/** The CSS `url()` of the local painting, or undefined where Brand has one or none exists. */
export function localUseCaseArt(id: string, dark: boolean) {
  if (hasUseCaseArt(id)) return undefined;
  const src = (dark && painting(id, "night")) || painting(id, "day");
  return src ? `url("${src}")` : undefined;
}
