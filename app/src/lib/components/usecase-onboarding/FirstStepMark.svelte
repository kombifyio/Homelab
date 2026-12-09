<script lang="ts">
  /**
   * The icon of one first step, by its kind. A step Kubi can do carries
   * `data-kubi`, which the creation card turns into the "Kubi" chip beside
   * the step's name; the guided setup renders this as the choice icon.
   */
  import {
    CloudDownload,
    Download,
    MonitorPlay,
    Smartphone,
    Users,
  } from "@lucide/svelte";
  import type { UseCaseFirstStepKind } from "#lib/wizard/useCaseOnboarding.js";

  let {
    size = 16,
    kind,
    agent = false,
  }: { size?: number; kind: UseCaseFirstStepKind; agent?: boolean } = $props();

  const icons = {
    install_client: Download,
    connect_backup: Smartphone,
    import_from: CloudDownload,
    invite_household: Users,
    show_on_screen: MonitorPlay,
  } as const;
  const Icon = $derived(icons[kind] ?? Smartphone);
</script>

<span
  class="first-step-mark"
  data-kind={kind}
  data-kubi={agent ? "true" : undefined}
>
  <Icon {size} aria-hidden="true" />
</span>
