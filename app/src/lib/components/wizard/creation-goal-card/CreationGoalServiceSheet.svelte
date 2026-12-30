<script lang="ts">
  import { ArrowUpRight } from "@lucide/svelte";
  import { KfDetailSheet } from "@kombiverselabs/ui/card";
  import type { UseCaseCatalogComponent } from "#lib/api/useCaseCatalog.js";
  import { installsService } from "#lib/api/useCaseCatalog.js";
  import ServiceComparison from "./ServiceComparison.svelte";
  import { serviceStatus } from "./service-preview.js";
  import { brandDomainForTool } from "#lib/brand-logo.js";
  import { tr } from "#lib/i18n.svelte.js";
  import BrandLogoIcon from "../../BrandLogoIcon.svelte";
  import BrandLogoScope from "../../BrandLogoScope.svelte";

  interface Props {
    useCase: string;
    service: UseCaseCatalogComponent;
    title: string;
    reviewMode: boolean;
    inspectOnly: boolean;
    status: string;
    canChooseService: boolean;
    appLock: string | undefined;
    notInRelease: boolean;
    onClose: () => void | Promise<void>;
    onChooseService: (id: string) => void;
  }

  let {
    useCase,
    service,
    title,
    reviewMode,
    inspectOnly,
    status,
    canChooseService,
    appLock,
    notInRelease,
    onClose,
    onChooseService,
  }: Props = $props();

  const domain = $derived(brandDomainForTool(service.id, service.name));
  const recorded = $derived(notInRelease || !installsService(service));
</script>

<KfDetailSheet
  open={true}
  onclose={onClose}
  closeLabel={tr("ui.common.close")}
  title={service.name}
  meta={title}
  tabs={[{ id: "overview", label: tr("wizard.preview.aboutService") }]}
>
  {#snippet leading()}
    <BrandLogoScope {domain}
      ><BrandLogoIcon
        class="h-12 w-12"
        fallbackLabel={service.name}
      /></BrandLogoScope
    >
  {/snippet}
  {#snippet titleAside()}
    <span class="role"
      >{inspectOnly
        ? status
        : serviceStatus(service, notInRelease || !canChooseService)}</span
    >
  {/snippet}
  {#snippet body()}
    <div class="service-dossier">
      <ServiceComparison {service} {useCase} />
      {#if inspectOnly}
        <p class="service-disclaimer">
          {tr(
            reviewMode ? "wizard.appInfo.previewOnly" : "wizard.result.confirm",
          )}
        </p>
      {:else if !canChooseService}
        <p class="service-disclaimer">{tr("wizard.goals.notInThisRelease")}</p>
      {:else if appLock}
        <p class="service-disclaimer">{appLock}</p>
      {:else if recorded && !reviewMode}
        <p class="service-disclaimer">{tr("wizard.appInfo.recordOnly")}</p>
      {:else if reviewMode}
        <p class="service-disclaimer">{tr("wizard.appInfo.previewOnly")}</p>
      {/if}
      {#if domain}<a href={`https://${domain}`} target="_blank" rel="noreferrer"
          >{tr("wizard.preview.website")}<ArrowUpRight
            size={16}
            aria-hidden="true"
          /></a
        >{/if}
    </div>
  {/snippet}
  {#snippet actionBar()}
    {#if !inspectOnly && (service.role === "primary" || service.role === "alternative")}<button
        type="button"
        class="use-service"
        data-kx="control"
        data-variant="primary"
        disabled={!canChooseService || !!appLock}
        onclick={() => onChooseService(service.id)}
        >{#if recorded && canChooseService && !reviewMode}{tr(
            "wizard.goals.saveInterest",
          )}{:else}{tr("wizard.preview.useService")} {service.name}{/if}</button
      >{/if}
  {/snippet}
</KfDetailSheet>

<style>
  a {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    color: var(--primary);
    font-size: 12px;
    text-underline-offset: 3px;
  }
  a:hover {
    text-decoration: underline;
  }
  .role {
    color: var(--muted-foreground);
    font-size: 12px;
  }
  .service-dossier {
    display: grid;
    gap: 14px;
    font-size: 14px;
    line-height: 1.75;
  }
  .service-disclaimer {
    padding: 14px;
    background: var(--muted);
    border-radius: var(--radius-lg, 12px);
    font-size: 12px;
  }
  .use-service {
    width: 100%;
    border-radius: var(--radius-control, 10px);
    padding: 12px 16px;
    font-size: 13px;
  }
  button:focus-visible,
  a:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
  }
</style>
