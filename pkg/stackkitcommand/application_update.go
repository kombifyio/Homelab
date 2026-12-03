package stackkitcommand

import (
	"fmt"
	"regexp"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// ApplicationUpdateOperation is the catalog operation of the single-application
// update on a Homelab-managed node (StackKits #3262): `stackkit use-cases
// upgrade <slug> --to <tag> --digest sha256:... --capability <file> --apply
// --owner-approve --json`. Homelab advertises and dispatches the update only
// when the pinned release's catalog lists it as dispatchable; the node admits
// it only under the exact application-release.update capability of the
// approved use case, release, digest and tested or untested kind.
const ApplicationUpdateOperation = "application-release.update"

// ApplicationUpdateAutomaticOperation is the catalog operation the pinned
// StackKits release must dispatch before Homelab dispatches an application
// update its tenant's automatic update policy authorized: the node runs it on
// the signed capability's fence (executeBefore, expectedOldPlatformManifestDigest)
// instead of an Owner's --owner-approve.
const ApplicationUpdateAutomaticOperation = "application-release.update.automatic"

// ApplicationUpdateResultAPIVersion names the CLI's `--apply --json` result.
const ApplicationUpdateResultAPIVersion = "stackkit.application-update-result/v1"

// The two catalog operations that close the release operation an update left
// open (platform-bw2gnw): a rollback runs `use-cases upgrade <slug> --rollback
// <operation-id> --apply --owner-approve --json` (result
// stackkit.application-update-result/v1, outcome rolled_back or
// rollback_failed), a finalize `use-cases upgrade <slug> --finalize
// <operation-id> --owner-approve --json` (result
// stackkit.application-release-result/v1, state finalized). Both act only
// inside the owner-signed record of that operation, refuse a record of
// another use case and take no capability.
const (
	ApplicationReleaseRollbackOperation = "application-release.rollback"
	ApplicationReleaseFinalizeOperation = "application-release.finalize"
	ApplicationReleaseResultAPIVersion  = "stackkit.application-release-result/v1"
	ApplicationReleaseStepRollback      = "rollback"
	ApplicationReleaseStepFinalize      = "finalize"
	// ApplicationReleaseFinalizedState is the record state a finalize returns.
	ApplicationReleaseFinalizedState = "finalized"
)

var (
	applicationUpdateUseCasePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// An OCI tag: the CLI resolves it inside the module's release track.
	applicationUpdateVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	applicationUpdateDigestPattern  = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	// The CLI's release operation identity (applicationrelease.ValidOperationID).
	applicationReleaseOperationPattern = regexp.MustCompile(`^release\.[a-z0-9][a-z0-9-]{0,62}\.[0-9]{8}T[0-9]{6}Z$`)
)

// ValidApplicationReleaseOperationID reports whether id names one release
// operation an application update returned.
func ValidApplicationReleaseOperationID(id string) bool {
	return applicationReleaseOperationPattern.MatchString(id)
}

// ValidApplicationUseCase reports whether slug is an admissible use case.
func ValidApplicationUseCase(slug string) bool {
	return applicationUpdateUseCasePattern.MatchString(slug)
}

// ValidApplicationReleaseStep reports whether step names a release step: ""
// is the update.
func ValidApplicationReleaseStep(step string) bool {
	return step == "" || step == ApplicationReleaseStepRollback || step == ApplicationReleaseStepFinalize
}

// ApplicationReleaseCatalogOperation is the pinned release catalog operation
// of one release step.
func ApplicationReleaseCatalogOperation(step string) string {
	switch step {
	case ApplicationReleaseStepRollback:
		return ApplicationReleaseRollbackOperation
	case ApplicationReleaseStepFinalize:
		return ApplicationReleaseFinalizeOperation
	}
	return ApplicationUpdateOperation
}

// ValidApplicationUpdateTarget reports whether a use case slug, release tag
// and manifest digest are admissible CLI inputs (and capability scope fields).
func ValidApplicationUpdateTarget(useCase, version, digest string) bool {
	return applicationUpdateUseCasePattern.MatchString(useCase) && applicationUpdateVersionPattern.MatchString(version) &&
		applicationUpdateDigestPattern.MatchString(digest)
}

// ApplicationUpdateReleaseKind is the capability scope's releaseKind.
func ApplicationUpdateReleaseKind(acceptUntested bool) string {
	if acceptUntested {
		return "untested"
	}
	return "tested"
}

func applicationUpdateFieldsPresent(command *agentpb.StackKitCommand) bool {
	return command.UseCase != "" || command.ApplicationVersion != "" || command.ApplicationDigest != "" || command.AcceptUntested ||
		command.ApplicationReleaseStep != "" || command.ApplicationReleaseOperationId != ""
}

// validateApplicationUpdateFields keeps the update inputs on USE_CASE_UPGRADE.
func validateApplicationUpdateFields(command *agentpb.StackKitCommand) error {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE && applicationUpdateFieldsPresent(command) {
		return fmt.Errorf("StackKit application update fields are only valid for a use case upgrade")
	}
	return nil
}

func validateApplicationUpdateCommand(command *agentpb.StackKitCommand) error {
	if command.Release == nil {
		return fmt.Errorf("StackKit application update requires its pinned StackKits release")
	}
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit application update requires explicit Owner approval")
	}
	if !ValidApplicationReleaseStep(command.ApplicationReleaseStep) {
		return fmt.Errorf("StackKit application release step must be empty, rollback or finalize")
	}
	if command.ApplicationReleaseStep != "" {
		return validateApplicationReleaseCloseCommand(command)
	}
	if command.ApplicationReleaseOperationId != "" {
		return fmt.Errorf("StackKit application update names no release operation")
	}
	if len(command.AdvancedCapability) == 0 || len(command.AdvancedCapability) > MaxAdvancedCapabilityBytes {
		return fmt.Errorf("StackKit application update requires its application-release.update capability within %d bytes", MaxAdvancedCapabilityBytes)
	}
	if command.DryRun || command.Offline || command.TargetRelease != "" || len(command.InventoryJson) != 0 || len(command.CandidateSpecJson) != 0 ||
		command.RilExecutionProof != nil || command.ServiceKey != "" || command.ExpectedPlanHash != "" {
		return fmt.Errorf("StackKit application update takes only its use case, release, digest, acknowledgement and capability")
	}
	if !ValidApplicationUpdateTarget(command.UseCase, command.ApplicationVersion, command.ApplicationDigest) {
		return fmt.Errorf("StackKit application update needs a use case slug, a release tag and a sha256 digest")
	}
	return nil
}

// validateApplicationReleaseCloseCommand admits a rollback or finalize: the
// use case and release operation only, Owner-approved, without a capability.
func validateApplicationReleaseCloseCommand(command *agentpb.StackKitCommand) error {
	if len(command.AdvancedCapability) != 0 || command.ApplicationVersion != "" || command.ApplicationDigest != "" || command.AcceptUntested {
		return fmt.Errorf("StackKit application %s takes no capability, release or digest", command.ApplicationReleaseStep)
	}
	if command.DryRun || command.Offline || command.TargetRelease != "" || len(command.InventoryJson) != 0 || len(command.CandidateSpecJson) != 0 ||
		command.RilExecutionProof != nil || command.ServiceKey != "" || command.ExpectedPlanHash != "" {
		return fmt.Errorf("StackKit application %s takes only its use case, release operation and acknowledgement", command.ApplicationReleaseStep)
	}
	if !ValidApplicationUseCase(command.UseCase) || !ValidApplicationReleaseOperationID(command.ApplicationReleaseOperationId) {
		return fmt.Errorf("StackKit application %s needs a use case slug and a release operation ID", command.ApplicationReleaseStep)
	}
	return nil
}

// ApplicationUpdateArgValues are the catalog placeholder values of one
// update, rollback or finalize; the Guard adds the private capability file
// it wrote for an update.
func ApplicationUpdateArgValues(command *agentpb.StackKitCommand, capabilityFile string) (map[string]string, error) {
	if command == nil || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE {
		return nil, fmt.Errorf("StackKit application update command is required")
	}
	if err := validateApplicationUpdateCommand(command); err != nil {
		return nil, err
	}
	if command.ApplicationReleaseStep != "" {
		return map[string]string{"useCase": command.UseCase, "releaseOperationId": command.ApplicationReleaseOperationId}, nil
	}
	return map[string]string{
		"useCase": command.UseCase, "releaseTag": command.ApplicationVersion, "imageDigest": command.ApplicationDigest, "capabilityFile": capabilityFile,
	}, nil
}
