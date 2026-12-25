package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// The restore test of a Modern Homelab's Cloud server (StackKits
// docs/BACKUP-RESILIENCE.md "Restore drill"). That server holds neither the
// Owner key nor Advanced trust. Home checks the capability and signs one
// approval for exactly one test of one backup there
// (member-restore-drill-authorize); the Cloud server then runs
// ADVANCED_RESTORE_DRILL with that approval instead of a capability. Homelab
// relays the public approval and signs nothing.
const (
	// MemberRestoreDrillCapability marks an agent that maps both.
	MemberRestoreDrillCapability = "stackkit.member-restore-drill.v1"

	HandoffMemberRestoreDrillAuthorize = "member-restore-drill-authorize"

	// The entries of the pinned release's catalog.
	memberRestoreDrillOperation          = "restore-drill.member"
	memberRestoreDrillAuthorizeOperation = "restore-drill.authorize-member"

	// MemberRestoreDrillPlaceholder is the approval's file in the argv there.
	MemberRestoreDrillPlaceholder = "memberRestoreDrillFile"

	memberRestoreDrillAPIVersion = "stackkit.member-restore-drill/v1"
	memberRestoreDrillKind       = "MemberRestoreDrill"
)

// MemberRestoreDrillOperations are the catalog operations the test of a Cloud
// server needs from the pinned release.
func MemberRestoreDrillOperations() []string {
	return []string{memberRestoreDrillAuthorizeOperation, memberRestoreDrillOperation}
}

var restoreDrillIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{7,99}$`)

func init() {
	handoffSteps = append(handoffSteps, HandoffStep{Name: HandoffMemberRestoreDrillAuthorize, Authority: true,
		RefPattern: handoffNodePattern, AuxPattern: restoreDrillIDPattern, ProducesDocument: true})
}

// IsMemberRestoreDrillStep reports Home's approval of one restore test on the
// Cloud server.
func IsMemberRestoreDrillStep(step string) bool { return step == HandoffMemberRestoreDrillAuthorize }

// IsMemberRestoreDrill reports the restore test of a Cloud server, which runs on
// Home's approval.
func IsMemberRestoreDrill(command *agentpb.StackKitCommand) bool {
	return command != nil && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL && len(command.HandoffDocument) != 0
}

// memberRestoreDrillFields: the Cloud server's test carries Home's approval as
// the only field of a hand-off.
func memberRestoreDrillFields(command *agentpb.StackKitCommand) bool {
	return IsMemberRestoreDrill(command) && command.HandoffStep == "" && command.HandoffRef == "" && command.HandoffRef2 == ""
}

// MemberRestoreDrillPath is the workspace file Home writes its approval to.
func MemberRestoreDrillPath(node string) string {
	return ".stackkit/fleet/member-restore-drills/" + node + ".json"
}

// MemberRestoreDrillAuthorizeArgs renders Home's step; capabilityFile holds the
// capability of the command.
func MemberRestoreDrillAuthorizeArgs(command *agentpb.StackKitCommand, capabilityFile string) []string {
	return []string{"fleet", "authorize-member-restore-drill", "--node", command.HandoffRef, "--capability", capabilityFile,
		"--anchor", command.SnapshotAnchorId, "--operation-id", command.HandoffRef2, "--owner-approve", "--output", MemberRestoreDrillPath(command.HandoffRef)}
}

func validateMemberRestoreDrillAuthorize(command *agentpb.StackKitCommand) error {
	if len(command.AdvancedCapability) == 0 || len(command.AdvancedCapability) > MaxAdvancedCapabilityBytes {
		return fmt.Errorf("StackKit approval of a restore test requires one capability within %d bytes", MaxAdvancedCapabilityBytes)
	}
	if !specHashPattern.MatchString(command.SnapshotAnchorId) {
		return fmt.Errorf("StackKit approval of a restore test requires the backup it is for")
	}
	return nil
}

// CheckMemberRestoreDrill reads the public claims of Home's approval. The Cloud
// server verifies the signature; Homelab checks that the approval is the one it
// asked for: this server, this test, this backup.
func CheckMemberRestoreDrill(document []byte, node, drillID, anchorID string) error {
	var approval struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Member     struct {
			NodeRef string `json:"nodeRef"`
		} `json:"member"`
		DrillID          string `json:"drillId"`
		SnapshotAnchorID string `json:"snapshotAnchorId"`
	}
	if len(document) > MaxHandoffDocumentBytes || json.Unmarshal(document, &approval) != nil ||
		approval.APIVersion != memberRestoreDrillAPIVersion || approval.Kind != memberRestoreDrillKind {
		return fmt.Errorf("the approval of the restore test is not a %s document", memberRestoreDrillAPIVersion)
	}
	if node == "" || approval.Member.NodeRef != node || approval.DrillID != drillID || approval.SnapshotAnchorID != anchorID {
		return fmt.Errorf("the approval of the restore test is for another server, test or backup")
	}
	return nil
}

func validateMemberRestoreDrill(command *agentpb.StackKitCommand) error {
	if len(command.AdvancedCapability) != 0 {
		return fmt.Errorf("StackKit restore test of a Cloud server takes Home's approval and no capability")
	}
	return CheckMemberRestoreDrill(command.HandoffDocument, strings.TrimSpace(command.LocalNodeRef), command.CommandId, command.SnapshotAnchorId)
}

// AdvancedCommandOperation is the catalog operation of one Advanced command.
func AdvancedCommandOperation(command *agentpb.StackKitCommand) string {
	if IsMemberRestoreDrill(command) {
		return memberRestoreDrillOperation
	}
	return AdvancedCatalogOperation(command.GetOperation())
}
