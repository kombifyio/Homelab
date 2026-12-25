package jobs

import (
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func stackKitLifecycleCommand(commandID string, req StackKitLifecycleRequest, release stackkitrelease.Release) (*agentpb.StackKitCommand, error) {
	return stackKitCommandForPin(commandID, req, grpcserver.StackKitReleasePinFor(release))
}

// stackKitCommandForPin builds the one typed command of a request. The fields
// every command carries are set here; an operation's own inputs are added by
// addLifecycleCommandInputs.
func stackKitCommandForPin(commandID string, req StackKitLifecycleRequest, pin *agentpb.StackKitReleasePin) (*agentpb.StackKitCommand, error) {
	operation, err := stackKitLifecycleAgentOperation(req.Operation)
	if err != nil {
		return nil, err
	}
	binding, err := lifecycleExecutionBinding(req)
	if err != nil {
		return nil, err
	}
	specPath := req.SpecPath
	if specPath == "" {
		specPath = defaultStackKitSpecPath
	}
	command := &agentpb.StackKitCommand{
		CommandId:                  commandID,
		Operation:                  operation,
		WorkingDirectory:           req.WorkingDirectory,
		SpecPath:                   specPath,
		OutputDirectory:            "deploy",
		TimeoutSeconds:             stackKitLifecycleTimeout(operation),
		Release:                    pin,
		Offline:                    req.Offline,
		DryRun:                     req.DryRun,
		TargetRelease:              req.TargetRelease,
		OwnerApproved:              req.OwnerApproved,
		LocalSiteRef:               binding.SiteRef,
		LocalNodeRef:               binding.NodeRef,
		LocalExecutionChannelRef:   binding.ExecutionChannelRef,
		Stackkit:                   req.StackKit,
		StackName:                  req.StackName,
		Domain:                     req.Domain,
		ExpectedSpecHash:           req.ExpectedSpecHash,
		ServiceKey:                 req.ServiceKey,
		LogTail:                    req.LogTail,
		LogCursor:                  req.LogCursor,
		StackkitInstanceId:         req.StackKitInstanceID,
		WorkloadRef:                req.WorkloadRef,
		AddressPrefix:              req.AddressPrefix,
		BoundSpecPath:              req.BoundSpecPath,
		SourceGenerationInspection: inspectsSourceGeneration(req, operation),
	}
	if err := addLifecycleCommandInputs(command, req); err != nil {
		return nil, err
	}
	return command, nil
}

// lifecycleExecutionBinding is the Site, node and channel the command runs on.
func lifecycleExecutionBinding(req StackKitLifecycleRequest) (localExecutionBinding, error) {
	if req.WizardExtend != nil && req.Operation == StackKitLifecyclePlan {
		// The canonical read inspects the enrolled node's own workspace and
		// needs no local execution tuple, including on an arbitrary joined host.
		return localExecutionBinding{}, nil
	}
	if req.WizardExtend != nil && req.WizardExtend.ExecutionBinding != nil {
		admitted := req.WizardExtend.ExecutionBinding
		if err := admitted.Validate(); err != nil || admitted.NodeRef != req.NodeRef {
			return localExecutionBinding{}, fmt.Errorf("wizard lifecycle execution binding is invalid")
		}
		return localExecutionBinding{SiteRef: admitted.SiteRef, NodeRef: admitted.NodeRef, ExecutionChannelRef: admitted.ExecutionChannelRef}, nil
	}
	return localExecutionBindingForNode(req.StackKit, req.NodeRef)
}

// addLifecycleCommandInputs adds what only the command's own operation takes.
// Observed Inventory goes only to the operations addOperationInputs gives it
// to; the delivery, relocation and transfer commands carry none.
func addLifecycleCommandInputs(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) error {
	operation := command.Operation
	switch {
	case stackkitcommand.IsWalletItemDeliveryOperation(operation):
		addWalletItemDelivery(command, req)
	case stackkitcommand.IsWorkloadRelocationOperation(operation):
		addRelocationInputs(command, req)
	case operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER:
		// Signed public documents and the step's capability only; the archive
		// travels node to node and no secret crosses Core.
		command.ApplicationTransferJson = append([]byte(nil), req.ApplicationTransferJSON...)
		command.AdvancedCapability = append([]byte(nil), req.ApplicationTransferCapability...)
		command.TimeoutSeconds = int32(stackKitRelocationTransferTimeout / time.Second)
	case stackkitcommand.IsBackupTargetDeliveryOperation(operation) || stackkitcommand.IsHomeRestoreOperation(operation):
		// The node issues its own binding: no Inventory, only the sealed
		// ciphertext (import, rebind) or the public challenge (recipient).
		command.SealedDelivery = append([]byte(nil), req.SealedDelivery...)
		command.DeliveryTenantRef = req.DeliveryTenantRef
		command.RecipientChallenge = req.RecipientChallenge
	default:
		return addOperationInputs(command, req)
	}
	return nil
}

// addWalletItemDelivery carries public values and ciphertext only: the Wallet
// sealed the item to the node's recipient key.
func addWalletItemDelivery(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) {
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT:
		command.RecipientChallenge = req.RecipientChallenge
		command.DeliveryAuthorityKey, command.DeliveryAuthorityKeyId = req.DeliveryAuthorityKey, req.DeliveryAuthorityKeyID
	case agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT:
		addSealedDelivery(command, req)
		addImportedWalletItem(command, req)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
		addSealedDelivery(command, req)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP:
		command.AiProviderDisable = req.AIProviderDisable
		if !req.AIProviderDisable {
			command.AiProviderBaseUrl, command.WalletItemRef = req.AIProviderBaseURL, req.WalletItemID
			command.DeliveryTenantRef = stackkitcommand.DeliveryTenantRef(req.TenantID)
		}
	}
}

func addSealedDelivery(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) {
	command.SealedDelivery = append([]byte(nil), req.SealedDelivery...)
	command.DeliveryTenantRef = req.DeliveryTenantRef
}

// addImportedWalletItem names the item an import opens and the workload it is
// for.
func addImportedWalletItem(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) {
	command.WalletItemRef = req.registryItem
	if req.Operation == StackKitLifecyclePaperworkMove {
		command.WalletItemRef = req.WalletItemID
		command.WorkloadRef = "paperwork-move"
		command.TimeoutSeconds = 12 * 60
	}
	if req.registryProduct == paperworkUseCase || req.registryProduct == stackkitcommand.MeRegistrationWorkload {
		command.WorkloadRef = req.registryProduct
	}
}

// addRelocationInputs: the plan is public; the transfer secret stays in the
// node's Wallet item custody, so only the item and its tenant are named.
func addRelocationInputs(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) {
	command.RelocationProjects = append([]string(nil), req.RelocationProjects...)
	command.RelocationResourceUuids = append([]string(nil), req.RelocationResourceUUIDs...)
	command.RelocationTransferId = req.RelocationTransferID
	command.RelocationPlanJson = append([]byte(nil), req.RelocationPlanJSON...)
	command.RelocationSourceAddress = req.RelocationSourceAddress
	command.RelocationSetDomains = append([]string(nil), req.RelocationSetDomains...)
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_SEND, agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_RECEIVE:
		command.WalletItemRef = req.WalletItemID
		command.DeliveryTenantRef = stackkitcommand.DeliveryTenantRef(req.TenantID)
	}
}

func addOperationInputs(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) error {
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_REQUEST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_INSTALL:
		// The origin certificate operations take only the capability and their
		// own public inputs (hostnames, certificate); no Inventory.
	case agentpb.StackKitOperation_STACKKIT_OPERATION_INIT:
		// Init admits desired intent without Inventory. Deliver observed facts
		// with the following operation, keeping the two bounded documents out
		// of the same transport frame.
		command.CandidateSpecJson = append([]byte(nil), req.CandidateSpecJSON...)
		command.OwnerEmail = strings.TrimSpace(req.OwnerEmail)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF:
		addHandoffInputs(command, req)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE:
		addApplicationUpdateInputs(command, req)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE:
		// Only the name of the step; the home knows its own address.
		command.HomeReach = req.homeReachStep
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT:
		// Trust import reads only the bundle; it needs no Inventory.
		if len(req.AdvancedTrustBundle) == 0 {
			return advancedissuer.ErrUnavailable
		}
		command.AdvancedTrustBundle = append([]byte(nil), req.AdvancedTrustBundle...)
	default:
		addInventoryOperationInputs(command, req)
	}
	return nil
}

// addInventoryOperationInputs serves the operations that read the observed
// Inventory.
func addInventoryOperationInputs(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) {
	command.InventoryJson = append([]byte(nil), req.InventoryJSON...)
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE:
		command.CandidateSpecJson = append([]byte(nil), req.CandidateSpecJSON...)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ROLLBACK:
		command.RollbackTargetRef = req.RollbackTargetRef
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
		command.SnapshotAnchorId = req.SnapshotAnchorID
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON:
		command.RestoreOperationId = req.RestoreOperationID
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED:
		command.PilotSeedId = req.PilotSeedID
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
		command.RestoreResultId = req.RestoreResultID
		command.ActivationOperationId = req.ActivationOperationID
	}
}

// addHandoffInputs: a hand-off moves one public document and takes no
// Inventory.
func addHandoffInputs(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) {
	command.HandoffStep = req.HandoffStep
	command.HandoffRef = req.HandoffRef
	command.HandoffRef2 = req.HandoffRef2
	command.HandoffDocument = append([]byte(nil), req.HandoffDocument...)
	if waitsForOwnerStepUp(req.HandoffStep) {
		command.TimeoutSeconds = int32(identityJoinStepUpTimeout / time.Second)
	}
}

// addApplicationUpdateInputs: the node reads its own applied plan; no
// Inventory, no service key.
func addApplicationUpdateInputs(command *agentpb.StackKitCommand, req StackKitLifecycleRequest) {
	command.ServiceKey = ""
	command.UseCase, command.ApplicationVersion, command.ApplicationDigest = req.UseCase, req.ApplicationVersion, req.ApplicationDigest
	command.AcceptUntested = req.AcceptUntested
	if command.ApplicationComponentRef = req.ApplicationComponentRef; command.ApplicationComponentRef != "" {
		command.TimeoutSeconds = int32(stackkitcommand.DatabaseMoveCommandTimeout / time.Second)
	}
	command.AutomaticPolicyAuthorized = req.AutomaticPolicyAuthorized
	command.ApplicationReleaseStep, command.ApplicationReleaseOperationId = req.ApplicationReleaseStep, req.ApplicationOperationID
	command.AdvancedCapability = append([]byte(nil), req.applicationReleaseCapability...)
}

// inspectsSourceGeneration: only these two reads may inspect a retained
// generation.
func inspectsSourceGeneration(req StackKitLifecycleRequest, operation agentpb.StackKitOperation) bool {
	return req.sourceGenerationInspection &&
		(operation == agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN || operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT)
}

// stackKitLifecycleAgentOperation is the Guard operation of a lifecycle
// operation or of one of its internal steps.
func stackKitLifecycleAgentOperation(operation string) (agentpb.StackKitOperation, error) {
	if op, ok := lifecycleAgentOperations[operation]; ok {
		return op, nil
	}
	if op, ok := applicationAgentOperation(operation); ok {
		return op, nil
	}
	return agentpb.StackKitOperation_STACKKIT_OPERATION_UNSPECIFIED, fmt.Errorf("unsupported StackKits lifecycle operation %q", operation)
}

var lifecycleAgentOperations = map[string]agentpb.StackKitOperation{
	StackKitLifecycleApplicationConnector:             agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR,
	StackKitLifecycleApplicationConnectorVerify:       agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY,
	StackKitLifecycleApplicationHomeGraphAdopt:        agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_HOME_GRAPH_ADOPT,
	StackKitLifecycleApplicationHomeGraphSync:         agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_HOME_GRAPH_SYNC,
	StackKitLifecycleApplicationHomeGraphLoxoneImport: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_HOME_GRAPH_LOXONE_IMPORT,
	StackKitLifecycleInit:                             agentpb.StackKitOperation_STACKKIT_OPERATION_INIT,
	StackKitLifecycleGenerate:                         agentpb.StackKitOperation_STACKKIT_OPERATION_GENERATE,
	StackKitLifecyclePlan:                             agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN,
	stackKitStepPrepareSourceGeneration:               agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION,
	StackKitLifecycleApply:                            agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY,
	StackKitLifecycleVerify:                           agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY,
	StackKitLifecycleUpgrade:                          agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE,
	StackKitLifecycleApplicationUpdate:                agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE,
	StackKitLifecycleOwnApplication:                   agentpb.StackKitOperation_STACKKIT_OPERATION_OWN_APPLICATION,
	StackKitLifecycleDriftDetect:                      agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_DETECT,
	stackKitStepChangeSetCreate:                       agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE,
	stackKitStepChangeSetApply:                        agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
	stackKitStepDriftReconcile:                        agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE,
	stackKitStepRollback:                              agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ROLLBACK,
	stackKitStepRestoreDrill:                          agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL,
	stackKitStepOriginCertificateRequest:              agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_REQUEST,
	stackKitStepOriginCertificateInstall:              agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_INSTALL,
	StackKitLifecycleServiceStart:                     agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
	StackKitLifecycleServiceStop:                      agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
	StackKitLifecycleServiceRestart:                   agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART,
	StackKitLifecycleServiceLogs:                      agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS,
	StackKitLifecycleServicePilotLogSeed:              agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED,
	StackKitLifecycleServicePilotLogClear:             agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_CLEAR,
	StackKitLifecycleRemove:                           agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE,
	StackKitLifecycleAddressBind:                      agentpb.StackKitOperation_STACKKIT_OPERATION_ADDRESS_BIND,
	StackKitLifecycleAdvancedTrustImport:              agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT,
	StackKitLifecycleFederationHandoff:                agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF,
	StackKitLifecycleBackupRun:                        agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN,
	StackKitLifecycleBackupStatus:                     agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS,
	StackKitLifecycleNetworkRebind:                    agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_REBIND,
	StackKitLifecycleNetworkStatus:                    agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_STATUS,
	StackKitLifecycleMonitoringReconcile:              agentpb.StackKitOperation_STACKKIT_OPERATION_MONITORING_RECONCILE,
	StackKitLifecycleBackupConfigure:                  agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE,
	StackKitLifecycleBackupRestore:                    agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE,
	StackKitLifecycleHomeReach:                        agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE,
	StackKitLifecycleBackupRestoreAbandon:             agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON,
	StackKitLifecycleBackupRestoreActivate:            agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
	StackKitLifecycleBackupRestoreRecover:             agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER,
	StackKitLifecycleBackupTargetRecipient:            agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT,
	StackKitLifecycleBackupTargetImport:               agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_IMPORT,
	StackKitLifecycleBackupTargetRebind:               agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_REBIND,
	stackKitStepHomeRestoreRecipient:                  agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT,
	stackKitStepHomeRestore:                           agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE,
	stackKitStepHostDeliveryRecipient:                 agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT,
	stackKitStepWalletItemImport:                      agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT,
	StackKitLifecyclePaperworkMove:                    agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT,
	stackKitStepAIProviderSetup:                       agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP,
	stackKitStepHostSSHApply:                          agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY,
	stackKitStepRelocatePlan:                          agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_PLAN,
	stackKitStepRelocateCheck:                         agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_CHECK,
	stackKitStepRelocateDrain:                         agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_DRAIN,
	stackKitStepRelocateUndrain:                       agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_UNDRAIN,
	stackKitStepRelocateSend:                          agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_SEND,
	stackKitStepRelocateReceive:                       agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_RECEIVE,
	stackKitStepRelocateStatus:                        agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_STATUS,
	stackKitStepRelocateAbort:                         agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_ABORT,
	stackKitStepApplicationTransfer:                   agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER,
}
