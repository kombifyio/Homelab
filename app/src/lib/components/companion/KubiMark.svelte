<script lang="ts">
  /**
   * Kubi, the default Companion face, drawn by `@kombiverselabs/embed/kubi`
   * through the one launcher mascot every host shares. This component names no
   * design of its own: it mounts the package default (Kubi 3D with frame since
   * D-2026-12-16-11) at `size` pixels, at rest and without pointer tracking.
   * Decorative: the control around it carries the name.
   */
  import {
    DEFAULT_LAUNCHER_AVATAR,
    createLauncherMascot,
  } from "@kombiverselabs/embed/kubi";

  let { size = 20, class: className = "" }: { size?: number; class?: string } =
    $props();

  const face = (pixels: number) =>
    createLauncherMascot(DEFAULT_LAUNCHER_AVATAR, {
      size: pixels,
      interactive: false,
    });

  /** The package owns Kubi's element; the host span only holds it. */
  function kubi(host: HTMLSpanElement, pixels: number) {
    let mascot = face(pixels);
    host.append(mascot.element);
    return {
      update(next: number) {
        mascot.destroy();
        mascot.element.remove();
        mascot = face(next);
        host.append(mascot.element);
      },
      destroy() {
        mascot.destroy();
        mascot.element.remove();
      },
    };
  }
</script>

<span
  use:kubi={size}
  aria-hidden="true"
  class="inline-flex shrink-0 items-center justify-center {className}"
></span>
