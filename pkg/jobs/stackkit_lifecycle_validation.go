package jobs

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var stackKitSHA256Hex64Pattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

var stackKitSnapshotAnchorPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func NormalizeStackKitLifecycleRequest(req StackKitLifecycleRequest) (StackKitLifecycleRequest, error) {
	req = normalizeStackKitLifecycleFields(req)
	if req.WorkingDirectory == "" {
		req.WorkingDirectory = defaultStackKitNodeWorkspace
	}
	if req.StackID == "" || req.TenantID == "" || req.OwnerID == "" || req.AgentID == "" {
		return req, fmt.Errorf("stack, tenant, Owner, and agent are required")
	}
	if err := validateStackKitLifecycleOperation(&req); err != nil {
		return req, err
	}
	if err := validateDurableStackKitServiceAction(req); err != nil {
		return req, err
	}
	if err := validateChangeUndo(req); err != nil {
		return req, err
	}
	if err := validateServerRestore(req); err != nil {
		return req, err
	}
	return req, nil
}

func normalizeStackKitLifecycleFields(req StackKitLifecycleRequest) StackKitLifecycleRequest {
	req.StackID = strings.TrimSpace(req.StackID)
	req.StackKitInstanceID = strings.TrimSpace(req.StackKitInstanceID)
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OwnerID = strings.TrimSpace(req.OwnerID)
	req.AgentID = strings.TrimSpace(req.AgentID)
	req.NodeID = strings.TrimSpace(req.NodeID)
	req.NodeRef = strings.TrimSpace(req.NodeRef)
	req.Operation = strings.ToLower(strings.TrimSpace(req.Operation))
	req.TargetRelease = strings.TrimSpace(req.TargetRelease)
	req.WorkingDirectory = strings.TrimSpace(req.WorkingDirectory)
	req.SpecPath = strings.TrimSpace(req.SpecPath)
	req.StackName = strings.TrimSpace(req.StackName)
	req.Domain = strings.TrimSpace(req.Domain)
	req.ExpectedSpecHash = strings.TrimSpace(req.ExpectedSpecHash)
	req.ServiceKey = strings.TrimSpace(req.ServiceKey)
	req.LogCursor = strings.TrimSpace(req.LogCursor)
	req.PilotSeedID = strings.TrimSpace(req.PilotSeedID)
	req.ServiceID = strings.TrimSpace(req.ServiceID)
	req.DurableJobID = strings.TrimSpace(req.DurableJobID)
	req.ServiceActionDigest = strings.TrimSpace(req.ServiceActionDigest)
	req.WorkloadRef = strings.TrimSpace(req.WorkloadRef)
	req.AddressPrefix = strings.TrimSpace(req.AddressPrefix)
	req.BoundSpecPath = strings.TrimSpace(req.BoundSpecPath)
	req.SnapshotAnchorID = strings.TrimSpace(req.SnapshotAnchorID)
	req.RestoreResultID = strings.TrimSpace(req.RestoreResultID)
	req.ActivationOperationID = strings.TrimSpace(req.ActivationOperationID)
	req.RestorePlanHash = strings.TrimSpace(req.RestorePlanHash)
	req.RestoreIdempotencyKeySHA256 = strings.TrimSpace(req.RestoreIdempotencyKeySHA256)
	req.RollbackTargetRef = strings.TrimSpace(req.RollbackTargetRef)
	req.HandoffStep = strings.TrimSpace(req.HandoffStep)
	req.HandoffRef = strings.TrimSpace(req.HandoffRef)
	req.HandoffRef2 = strings.TrimSpace(req.HandoffRef2)
	req.AIProviderBaseURL = strings.TrimSpace(req.AIProviderBaseURL)
	req.WalletItemID = strings.TrimSpace(req.WalletItemID)
	req.UseCase = strings.TrimSpace(req.UseCase)
	req.ApplicationVersion = strings.TrimSpace(req.ApplicationVersion)
	req.ApplicationDigest = strings.TrimSpace(req.ApplicationDigest)
	req.ApplicationComponentRef = strings.TrimSpace(req.ApplicationComponentRef)
	req.ApplicationTestFault = strings.TrimSpace(req.ApplicationTestFault)
	req.ApplicationReleaseStep = strings.TrimSpace(req.ApplicationReleaseStep)
	req.ApplicationOperationID = strings.TrimSpace(req.ApplicationOperationID)
	req.AutomaticPolicyClaimID = strings.TrimSpace(req.AutomaticPolicyClaimID)
	req.ExpectedOldPlatformManifestDigest = strings.TrimSpace(req.ExpectedOldPlatformManifestDigest)
	req.AutomaticExecuteBefore = strings.TrimSpace(req.AutomaticExecuteBefore)
	return req
}

// lifecycleInputFamily is one group of request fields that belongs to certain
// operations. An operation that owns the family is checked by validate, which
// then decides alone. Without validate the check goes on. Any other operation
// is refused by refuse when it carries these fields.
type lifecycleInputFamily struct {
	owns     func(operation string) bool
	validate func(*StackKitLifecycleRequest) error
	refuse   func(StackKitLifecycleRequest) error
}

// lifecycleInputFamilies are the families in the order they are checked.
// The order decides which refusal a request with several faults gets.
var lifecycleInputFamilies = []lifecycleInputFamily{
	{owns: isLifecycleOperation(StackKitLifecycleServicePilotLogSeed), refuse: refusePilotSeed},
	{owns: isRestoreActivationLifecycle, refuse: refuseRestoreActivationIdentity},
	{owns: IsApplicationConnectorLifecycleOperation, validate: validateApplicationConnectorLifecycleRequest, refuse: refuseConnectorBinding},
	{owns: isLifecycleOperation(StackKitLifecycleOwnApplication), validate: validateOwnApplicationRequest, refuse: refuseOwnApplicationInputs},
	{owns: IsApplicationLifecycleOperation, validate: validateApplicationLifecycleRequest},
	{owns: isLifecycleOperation(StackKitLifecycleAIProvider, stackKitStepAIProviderSetup, StackKitLifecyclePaperworkMove), refuse: refuseAIProviderInputs},
	{owns: isRelocationStep, validate: validateRelocationStepRequest},
	{owns: isLifecycleOperation(stackKitStepApplicationTransfer), validate: validateApplicationTransferStepRequest, refuse: refuseApplicationTransferInputs},
	{owns: isRelocationStep, refuse: refuseRelocationInputs},
	{owns: isLifecycleOperation(StackKitLifecycleApplicationUpdate), validate: validateApplicationUpdateRequest, refuse: refuseApplicationUpdateInputs},
}

// validateStackKitLifecycleOperation refuses a request whose operation is
// unknown, misses one of its own inputs or carries another operation's. The
// rule of one operation is its entry in lifecycleOperationRules.
func validateStackKitLifecycleOperation(req *StackKitLifecycleRequest) error {
	if req.DryRun && !hasTrialRun(req.Operation) {
		return fmt.Errorf("%s has no dry run", req.Operation)
	}
	for _, family := range lifecycleInputFamilies {
		if family.owns(req.Operation) {
			if family.validate != nil {
				return family.validate(req)
			}
			continue
		}
		if family.refuse == nil {
			continue
		}
		if err := family.refuse(*req); err != nil {
			return err
		}
	}
	rule, known := lifecycleOperationRules[req.Operation]
	if !known {
		return fmt.Errorf("unsupported StackKit lifecycle operation %q", req.Operation)
	}
	return rule(req)
}

// hasTrialRun reports an operation that may carry dry_run: the Guard passes the
// flag on for an upgrade, and an observation changes nothing. For every other one
// the Guard ignores it, so the server would carry the operation out for real.
func hasTrialRun(operation string) bool {
	return operation == StackKitLifecycleUpgrade || IsStackKitObservationOperation(operation)
}

func isLifecycleOperation(operations ...string) func(string) bool {
	return func(operation string) bool { return slices.Contains(operations, operation) }
}

func isRestoreActivationLifecycle(operation string) bool {
	return operation == StackKitLifecycleBackupRestoreActivate || operation == StackKitLifecycleBackupRestoreRecover
}

func refusePilotSeed(req StackKitLifecycleRequest) error {
	if req.PilotSeedID != "" {
		return fmt.Errorf("pilot_seed_id is only valid for service_pilot_log_seed")
	}
	return nil
}

func refuseRestoreActivationIdentity(req StackKitLifecycleRequest) error {
	if req.RestoreResultID != "" || req.ActivationOperationID != "" || req.RestorePlanHash != "" {
		return fmt.Errorf("restore activation identity requires activation or recovery")
	}
	return nil
}

func refuseConnectorBinding(req StackKitLifecycleRequest) error {
	if req.Connector != nil {
		return fmt.Errorf("connector binding requires a connector operation")
	}
	return nil
}

func refuseOwnApplicationInputs(req StackKitLifecycleRequest) error {
	if req.OwnApplication != nil {
		return fmt.Errorf("own application inputs require own_application")
	}
	return nil
}

func refuseAIProviderInputs(req StackKitLifecycleRequest) error {
	// The two transfer steps of a relocation name a Wallet item as well.
	walletItem := (req.WalletItemID != "" || req.WalletItemRotate) && !isRelocationTransferStep(req.Operation)
	if walletItem || carriesAIProviderSetting(req) {
		return fmt.Errorf("AI provider inputs require ai_provider")
	}
	return nil
}

func carriesAIProviderSetting(req StackKitLifecycleRequest) bool {
	return req.AIProviderBaseURL != "" || req.AIProviderDisable
}

func refuseApplicationTransferInputs(req StackKitLifecycleRequest) error {
	if len(req.ApplicationTransferJSON) != 0 || len(req.ApplicationTransferCapability) != 0 {
		return fmt.Errorf("application transfer inputs require an application transfer step")
	}
	return nil
}

func refuseRelocationInputs(req StackKitLifecycleRequest) error {
	lists := len(req.RelocationProjects) + len(req.RelocationResourceUUIDs) + len(req.RelocationPlanJSON) + len(req.RelocationSetDomains)
	if lists != 0 || req.RelocationTransferID != "" || req.RelocationSourceAddress != "" {
		return fmt.Errorf("relocation inputs require a relocation step")
	}
	return nil
}

func refuseApplicationUpdateInputs(req StackKitLifecycleRequest) error {
	if applicationUpdateFieldsPresent(req) {
		return fmt.Errorf("application update inputs require application_update")
	}
	return nil
}

// validateDurableStackKitServiceAction checks the durable identity a request
// carries: the one of its Wizard run, its RIL operation, its restore
// activation, or its service action.
func validateDurableStackKitServiceAction(req StackKitLifecycleRequest) error {
	switch {
	case req.WizardExtend != nil:
		return validateWizardExtend(req)
	case req.RILOperation != nil:
		return ValidateRILStackKitBinding(req)
	case req.Operation == StackKitLifecycleBackupRestoreActivate && req.RestoreIdempotencyKeySHA256 != "":
		return validateDurableRestoreActivation(req)
	default:
		return validateServiceActionIdentity(req)
	}
}

func validateServiceActionIdentity(req StackKitLifecycleRequest) error {
	if req.DurableJobID == "" && req.ServiceActionDigest == "" && req.ServiceID == "" {
		return nil
	}
	if req.DurableJobID == "" || req.ServiceID == "" || len(req.ServiceActionDigest) != sha256.Size*2 {
		return fmt.Errorf("durable service action requires job ID, service ID, and SHA-256 request digest")
	}
	return nil
}

func validateDurableRestoreActivation(req StackKitLifecycleRequest) error {
	digests := stackKitSHA256Hex64Pattern.MatchString(req.RestoreIdempotencyKeySHA256) && stackKitSHA256Hex64Pattern.MatchString(req.ServiceActionDigest)
	if !digests || req.DurableJobID == "" || req.ServiceID != "" {
		return fmt.Errorf("restore activation requires its scoped idempotent identity and immutable request digest")
	}
	return nil
}
