import { TRANSIENT_PANEL_DISMISS_EVENT } from "@kombiverselabs/ui/shell";

// Shared by app previews and option explanations. The native popover
// escapes clipped cards. Measure translated content and keep the button
// reachable on either side of the panel, including after scrolling.
export function positionWizardInfo(
  panel: HTMLElement,
  trigger: HTMLElement,
  close: () => void,
) {
  const gap = 8;
  const clamp = (value: number, max: number) =>
    Math.max(gap, Math.min(value, max - gap));
  function position() {
    const anchor = trigger.getBoundingClientRect();
    const { width } = panel.getBoundingClientRect();
    const vw = document.documentElement.clientWidth;
    const vh = document.documentElement.clientHeight;
    if (!anchor.width || anchor.bottom <= 0 || anchor.top >= vh) {
      close();
      return;
    }
    const spaceAbove = anchor.top - 2 * gap;
    const spaceBelow = vh - anchor.bottom - 2 * gap;
    const fitsBeside =
      Math.max(anchor.left, vw - anchor.right) >= width + gap * 2;
    // Keep the trigger reachable even when the viewport is too narrow
    // for a side placement.
    const limit = fitsBeside ? vh - 2 * gap : Math.max(spaceAbove, spaceBelow);
    panel.style.maxHeight = `${Math.max(1, limit)}px`;
    const { height } = panel.getBoundingClientRect();
    let x = anchor.left + (anchor.width - width) / 2;
    let y = anchor.bottom + gap;
    if (height > spaceBelow) {
      if (spaceAbove >= height) {
        y = anchor.top - height - gap;
      } else if (fitsBeside) {
        x =
          anchor.left >= width + gap * 2
            ? anchor.left - width - gap
            : anchor.right + gap;
        y = anchor.top + (anchor.height - height) / 2;
      }
    }
    panel.style.left = `${clamp(x, vw - width)}px`;
    panel.style.top = `${clamp(y, vh - height)}px`;
  }

  panel.showPopover?.();
  position();
  let frame = 0;
  const observer = new ResizeObserver(() => {
    cancelAnimationFrame(frame);
    frame = requestAnimationFrame(position);
  });
  observer.observe(panel);
  observer.observe(trigger);
  const keydown = (event: KeyboardEvent) => {
    if (event.key === "Escape") close();
  };
  const toggled = () => {
    if (!panel.matches(":popover-open")) close();
  };
  panel.addEventListener("toggle", toggled);
  window.addEventListener("resize", position);
  window.addEventListener("scroll", position, true);
  window.addEventListener("keydown", keydown);
  window.addEventListener(TRANSIENT_PANEL_DISMISS_EVENT, close);
  return {
    destroy() {
      observer.disconnect();
      cancelAnimationFrame(frame);
      panel.removeEventListener("toggle", toggled);
      window.removeEventListener("resize", position);
      window.removeEventListener("scroll", position, true);
      window.removeEventListener("keydown", keydown);
      window.removeEventListener(TRANSIENT_PANEL_DISMISS_EVENT, close);
    },
  };
}
