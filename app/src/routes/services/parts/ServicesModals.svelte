<script lang="ts">
  import type {
    RegistryServer,
    RegistryService,
    ServiceRegistryPayload,
  } from "#lib/api/registry.js";
  import type { CanonicalService } from "#lib/api/services.js";
  import ServiceAdoptionDialog from "#lib/components/inventory/ServiceAdoptionDialog.svelte";
  import ServiceMoveDialog from "#lib/components/inventory/ServiceMoveDialog.svelte";
  import StackItDialog from "#lib/components/inventory/StackItDialog.svelte";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import type { MessageKey } from "#lib/i18n.svelte.js";
  import {
    blockedMoveTargetsFor as blockedMoveTargetsAmong,
    moveTargetsFor as moveTargetsAmong,
    placementServerKey,
  } from "#lib/services/placement.js";
  import { applicationLabel, moveTargetLabel } from "./move-helpers.js";
  import type { ContainerTerminalState, StackItModalState } from "./types.js";

  interface Props {
    registry: ServiceRegistryPayload;
    stackIt: StackItModalState | null;
    containerTerminal: ContainerTerminalState | null;
    adoptionService: CanonicalService | null;
    releaseAdoption: boolean;
    moveSource: RegistryService | null;
    moveTarget: RegistryServer | null;
    moveSubmitting: boolean;
    moveFailure: string | null;
    moveFailureKey: MessageKey;
    onCloseStackIt: () => void;
    onCloseTerminal: () => void;
    onCloseAdoption: () => void;
    onRefreshRegistry: () => Promise<void>;
    onCancelMove: () => void;
    onConfirmMove: (target: RegistryServer) => void;
  }

  let {
    registry,
    stackIt,
    containerTerminal,
    adoptionService,
    releaseAdoption,
    moveSource,
    moveTarget,
    moveSubmitting,
    moveFailure,
    moveFailureKey,
    onCloseStackIt,
    onCloseTerminal,
    onCloseAdoption,
    onRefreshRegistry,
    onCancelMove,
    onConfirmMove,
  }: Props = $props();

  // The container terminal is a chunk of its own, fetched when first opened.
  const loadTerminalModal = () =>
    import("#lib/components/server-access/ServerTerminalModal.svelte");
</script>

{#if stackIt}{#key `${stackIt.service.id}:${stackIt.mode}`}<StackItDialog
      service={stackIt.service}
      mode={stackIt.mode}
      onClose={onCloseStackIt}
      onComplete={onRefreshRegistry}
    />{/key}{/if}

{#if containerTerminal}
  <LazyView
    quiet
    load={loadTerminalModal}
    props={{
      serverId: containerTerminal.serverId,
      serverName: containerTerminal.serverName,
      container: containerTerminal.container,
      onClose: onCloseTerminal,
    }}
    onAbort={onCloseTerminal}
  />
{/if}

{#if adoptionService}{#key `${adoptionService.id}:${releaseAdoption}`}<ServiceAdoptionDialog
      service={adoptionService}
      release={releaseAdoption}
      onClose={onCloseAdoption}
      onComplete={onRefreshRegistry}
    />{/key}{/if}

{#if moveSource && moveTarget}
  <ServiceMoveDialog
    applicationName={applicationLabel(moveSource)}
    useCase={moveSource.move?.use_case}
    memberApplications={moveSource.move?.use_case_service_names ??
      moveSource.move?.use_case_workloads ??
      []}
    sourceNodeName={moveSource.server_name ?? ""}
    targets={moveTargetsAmong(registry.servers, moveSource).map((server) => ({
      server,
      label: moveTargetLabel(registry, server),
    }))}
    initialTargetKey={placementServerKey(moveTarget)}
    warnings={moveSource.move?.warnings ?? []}
    blockedTargets={blockedMoveTargetsAmong(registry.servers, moveSource).map(
      ({ server, entry }) => ({
        server,
        label: moveTargetLabel(registry, server),
        code: entry.code,
      }),
    )}
    submitting={moveSubmitting}
    failure={moveFailure}
    failureKey={moveFailureKey}
    oncancel={onCancelMove}
    onconfirm={onConfirmMove}
  />
{/if}
