package stackkitcommand

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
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

// ApplicationDatabaseMoveOperation is the catalog operation that moves the data
// of one database or cache of an application to another version: `stackkit
// use-cases upgrade <slug> --component <id> --to <tag> --digest sha256:...
// --capability <file> --apply --owner-approve --json`. The node exports the
// running version, imports into a new volume, compares every table and returns
// to the untouched old version when a step fails. Its result and its rollback
// and finalize are those of an application update.
const ApplicationDatabaseMoveOperation = "application-release.database-move"

// MinApplicationUpdateRelease is the first StackKits release that can move an
// application or its database on a managed home: every earlier one stops the
// app and then fails to generate its plan (platform-boxllx). Homelab compares it with
// the release installed on the server, because a Guard reports its capabilities
// whatever release its server runs.
const MinApplicationUpdateRelease = "v0.70.6"

// MinApplicationNameRelease is the first StackKits release that updates an
// added application of a use case (Navidrome next to Jellyfin) by its own name.
// An earlier one refuses every application of a use case that has several.
const MinApplicationNameRelease = "v0.70.14"

// MinAutomaticApplicationNameRelease is the first StackKits release where
// observe-release also resolves individual applications of a multi-app use case
// (matching inspect-update and upgrade), so automatic updates can recover from
// lost replies on multi-app use cases as well.
const MinAutomaticApplicationNameRelease = "v0.70.17"

// ApplicationDatabaseMoveCapability is reported by a Guard that knows
// application_component_ref and DatabaseMoveCommandTimeout. An older one would
// drop the field and update the application instead.
const ApplicationDatabaseMoveCapability = "stackkit.application-release.database-move.v1"

// DatabaseMoveCommandTimeout bounds the node command of a database move: the
// CLI bounds the whole move, its return to the old version included, at three
// hours. Only that command may exceed MaxCommandTimeout.
const DatabaseMoveCommandTimeout = 3*time.Hour + 5*time.Minute

// ApplicationUpdateAutomaticOperation is the catalog operation the pinned
// StackKits release must dispatch before Homelab dispatches an application
// update its tenant's automatic update policy authorized: the node runs it on
// the signed capability's fence (executeBefore, expectedOldPlatformManifestDigest)
// instead of an Owner's --owner-approve.
const ApplicationUpdateAutomaticOperation = "application-release.update.automatic"

// AutomaticApplicationUpdateCapability requires both the policy command and
// current signed installed-tree verification by the privileged executor.
const AutomaticApplicationUpdateCapability = "stackkit.application-update.automatic.v3"

// RequireAutomaticApplicationUpdate checks the installed operation before a
// policy claim is consumed, before advertisement and again before rendering.
// The catalog owns argv. A manual entry under the new ID is not sufficient.
func RequireAutomaticApplicationUpdate(catalog stackkitrelease.AdvancedOperationsCatalog) error {
	if err := catalog.Dispatchable(ApplicationUpdateAutomaticOperation); err != nil {
		return err
	}
	entry, _ := catalog.Lookup(ApplicationUpdateAutomaticOperation)
	if !entry.Mutates || entry.Modes.Standard != "denied" || entry.Modes.Advanced != "capability" ||
		!entry.Requires.TrustImported || !entry.Requires.Capability ||
		entry.Requires.CapabilityOperation != ApplicationUpdateOperation || entry.Requires.OwnerApproval ||
		entry.Command != "stackkit use-cases upgrade" {
		return fmt.Errorf("the installed automatic application operation lacks its policy requirements")
	}
	// Allow the catalog to order flags, but require one exact invocation.
	// An extra or duplicate flag could override the policy mode.
	if len(entry.Argv) != 13 || !slices.Equal(entry.Argv[:3], []string{"use-cases", "upgrade", "{useCase}"}) {
		return fmt.Errorf("installed automatic application operation has an unexpected command shape")
	}
	for _, arg := range []string{"--automatic", "--accept-untested", "--apply", "--json"} {
		if !slices.Contains(entry.Argv, arg) {
			return fmt.Errorf("installed automatic application operation lacks %s", arg)
		}
	}
	for flag, value := range map[string]string{"--to": "{releaseTag}", "--digest": "{imageDigest}", "--capability": "{capabilityFile}"} {
		i := slices.Index(entry.Argv, flag)
		if i < 0 || i+1 == len(entry.Argv) || entry.Argv[i+1] != value {
			return fmt.Errorf("installed automatic application operation needs %s %s", flag, value)
		}
	}
	return nil
}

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
	applicationComponentRefPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// componentRef in the canonical capability bytes: RFC 8785 sorts it first in
	// applicationRelease. Quotes inside values are escaped, so no value matches.
	capabilityComponentRefPattern = regexp.MustCompile(`"applicationRelease":\{("componentRef":"([a-z0-9][a-z0-9-]{0,62})",)`)
	// The CLI's release operation identity (applicationrelease.ValidOperationID).
	applicationReleaseOperationPattern = regexp.MustCompile(`^release\.[a-z0-9][a-z0-9-]{0,62}\.[0-9]{8}T[0-9]{6}Z$`)
)

// ValidApplicationReleaseOperationID reports whether id names one release
// operation an application update returned.
func ValidApplicationReleaseOperationID(id string) bool {
	return applicationReleaseOperationPattern.MatchString(id)
}

// How the Guard settles an application update that was cut off, after its one
// attempt to take it back: the word, the release operation, the release the
// server returned to and, after a failure, the reason.
const (
	applicationReleaseReturned    = "application_update_returned"
	applicationReleaseNotReturned = "application_update_not_returned"
)

// ReleaseReturn is that settlement.
type ReleaseReturn struct {
	OperationID, PriorRelease string
	// Failure is the reason the release was not taken back, or "".
	Failure string
}

var releaseReturnPattern = regexp.MustCompile(`\b(application_update_(?:not_)?returned) (release\.[a-z0-9-]+\.[0-9]{8}T[0-9]{6}Z) ([A-Za-z0-9][A-Za-z0-9._-]{0,127})(?: ([A-Za-z0-9][A-Za-z0-9._-]{0,127}))?$`)

// String is the reason in the Guard's result revision.
func (r ReleaseReturn) String() string {
	if r.Failure == "" {
		return applicationReleaseReturned + " " + r.OperationID + " " + r.PriorRelease
	}
	return applicationReleaseNotReturned + " " + r.OperationID + " " + r.PriorRelease + " " + r.Failure
}

// ParseReleaseReturn reads the settlement at the end of a command's error.
func ParseReleaseReturn(text string) (ReleaseReturn, bool) {
	match := releaseReturnPattern.FindStringSubmatch(text)
	if match == nil || !ValidApplicationReleaseOperationID(match[2]) || (match[1] == applicationReleaseNotReturned) != (match[4] != "") {
		return ReleaseReturn{}, false
	}
	return ReleaseReturn{OperationID: match[2], PriorRelease: match[3], Failure: match[4]}, true
}

// ValidApplicationUseCase reports whether slug is an admissible use case.
func ValidApplicationUseCase(slug string) bool {
	return applicationUpdateUseCasePattern.MatchString(slug)
}

// ValidApplicationComponentRef reports whether ref names one component of a use
// case, such as the database a move is for.
func ValidApplicationComponentRef(ref string) bool {
	return applicationComponentRefPattern.MatchString(ref)
}

// ValidApplicationReleaseStep reports whether step names a release step: ""
// is the update.
func ValidApplicationReleaseStep(step string) bool {
	return step == "" || step == ApplicationReleaseStepRollback || step == ApplicationReleaseStepFinalize
}

// ApplicationForwardCatalogOperation is the pinned release catalog operation of
// one release step, where the forward step of a component is a database move.
func ApplicationForwardCatalogOperation(step, componentRef string) string {
	if step == "" && componentRef != "" {
		return ApplicationDatabaseMoveOperation
	}
	return ApplicationReleaseCatalogOperation(step)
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
		command.ApplicationReleaseStep != "" || command.ApplicationReleaseOperationId != "" || command.AutomaticPolicyAuthorized ||
		command.ApplicationComponentRef != ""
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
	if command.OwnerApproved == command.AutomaticPolicyAuthorized {
		return fmt.Errorf("StackKit application update requires exactly one of Owner approval or automatic policy authorization")
	}
	if command.AutomaticPolicyAuthorized && command.ApplicationComponentRef != "" {
		return fmt.Errorf("StackKit database move requires Owner approval, never automatic policy authorization")
	}
	if command.AutomaticPolicyAuthorized && (!command.AcceptUntested || command.ApplicationReleaseStep != "") {
		return fmt.Errorf("StackKit automatic application update requires a forward update that accepts an unchecked release")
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
	if command.AutomaticPolicyAuthorized {
		_, err := AutomaticApplicationUpdateDeadline(command)
		return err
	}
	if command.ApplicationComponentRef != "" {
		return validateDatabaseMoveCommand(command)
	}
	if bytes.Contains(command.AdvancedCapability, []byte(capabilityComponentRefMember)) {
		return fmt.Errorf("StackKit application update cannot use the capability of a database move")
	}
	if grant, err := wire.DecodeCapability(command.AdvancedCapability); err == nil && grant.ApplicationRelease != nil &&
		(grant.ApplicationRelease.ExecuteBefore != "" || grant.ApplicationRelease.ExpectedOldPlatformManifestDigest != "") {
		return fmt.Errorf("an Owner-approved application update cannot use an automatic capability")
	}
	return nil
}

const capabilityComponentRefMember = `"componentRef":`

// decodeApplicationReleaseCapability strictly decodes a capability and returns
// its applicationRelease.componentRef next to it. The released contract package
// this module pins rejects that member as unknown, so it is taken out first and
// the package checks every other byte and claim. The bytes sent to the node stay
// as signed; the result is never re-encoded or verified.
func decodeApplicationReleaseCapability(raw []byte) (wire.Capability, string, error) {
	componentRef, rest := "", raw
	if at := capabilityComponentRefPattern.FindSubmatchIndex(raw); at != nil {
		componentRef, rest = string(raw[at[4]:at[5]]), slices.Concat(raw[:at[2]], raw[at[3]:])
	}
	if bytes.Contains(rest, []byte(capabilityComponentRefMember)) {
		return wire.Capability{}, "", fmt.Errorf("capability component is not canonical")
	}
	grant, err := wire.DecodeCapability(rest)
	return grant, componentRef, err
}

// validateDatabaseMoveCommand binds a move to a capability that names exactly
// its component and version. Only StackKits verifies the signature.
func validateDatabaseMoveCommand(command *agentpb.StackKitCommand) error {
	if !ValidApplicationComponentRef(command.ApplicationComponentRef) || !command.AcceptUntested {
		return fmt.Errorf("StackKit database move needs a component ID and the acknowledgement of an untested version")
	}
	grant, componentRef, err := decodeApplicationReleaseCapability(command.AdvancedCapability)
	if err != nil {
		return fmt.Errorf("StackKit database move requires a valid capability document")
	}
	scope := grant.ApplicationRelease
	if scope == nil || scope.UseCaseRef != command.UseCase || componentRef != command.ApplicationComponentRef ||
		scope.TargetRelease != command.ApplicationVersion || scope.TargetDigest != command.ApplicationDigest ||
		scope.ReleaseKind != ApplicationUpdateReleaseKind(true) || scope.ExecuteBefore != "" || scope.ExpectedOldPlatformManifestDigest != "" {
		return fmt.Errorf("StackKit database move does not match the capability scope")
	}
	return nil
}

// AutomaticApplicationUpdateDeadline checks the wire shape against the typed
// target. Only StackKits verifies the signature and installed image. Reading
// a completed result after the window closes must remain possible.
func AutomaticApplicationUpdateDeadline(command *agentpb.StackKitCommand) (time.Time, error) {
	grant, componentRef, err := decodeApplicationReleaseCapability(command.GetAdvancedCapability())
	if err != nil {
		return time.Time{}, fmt.Errorf("StackKit automatic application update requires a valid capability document")
	}
	scope := grant.ApplicationRelease
	if scope == nil || scope.UseCaseRef != command.UseCase || scope.TargetRelease != command.ApplicationVersion ||
		scope.TargetDigest != command.ApplicationDigest || scope.ReleaseKind != ApplicationUpdateReleaseKind(true) || scope.TestFault != nil ||
		scope.ExpectedOldPlatformManifestDigest == "" || componentRef != "" {
		return time.Time{}, fmt.Errorf("StackKit automatic application update does not match the capability scope")
	}
	deadline, err := time.Parse(time.RFC3339, scope.ExecuteBefore)
	if err != nil || grant.ExpiresAtTime().After(deadline) {
		return time.Time{}, fmt.Errorf("StackKit automatic application update lacks a bounded execution window")
	}
	return grant.ExpiresAtTime(), nil
}

// validateApplicationReleaseCloseCommand admits a rollback or finalize: the
// use case and release operation only, Owner-approved, without a capability.
func validateApplicationReleaseCloseCommand(command *agentpb.StackKitCommand) error {
	if len(command.AdvancedCapability) != 0 || command.ApplicationVersion != "" || command.ApplicationDigest != "" || command.AcceptUntested ||
		command.ApplicationComponentRef != "" {
		return fmt.Errorf("StackKit application %s takes no capability, release, digest or component", command.ApplicationReleaseStep)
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
	values := map[string]string{
		"useCase": command.UseCase, "releaseTag": command.ApplicationVersion, "imageDigest": command.ApplicationDigest, "capabilityFile": capabilityFile,
	}
	if command.ApplicationComponentRef != "" {
		values["componentRef"] = command.ApplicationComponentRef
	}
	return values, nil
}
