package stackkitcommand

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Removing an application from a Modern Homelab Cloud member (StackKits
// docs/plans/modern-homelab-brief-cloud-app-removal.md). The member holds no
// Owner key, so Home signs one removal grant for exactly that application,
// member and plan (member-removal-authorize) and the member removes the
// application with it (member-workload-remove). Homelab relays the public
// grant and signs nothing. The steps ship with the inter-site link steps:
// the link release gate applies to them.
const (
	// MemberWorkloadRemovalCapability marks an agent that maps both steps.
	MemberWorkloadRemovalCapability = "stackkit.member-workload-removal.v2"

	HandoffMemberRemovalAuthorize = "member-removal-authorize"
	HandoffMemberWorkloadRemove   = "member-workload-remove"

	// memberRemovalGrantAPIVersion is StackKits fleetmember
	// WorkloadRemovalAPIVersion.
	memberRemovalGrantAPIVersion = "stackkit.member-workload-removal/v1"
	memberRemovalGrantKind       = "MemberWorkloadRemoval"
)

var memberRemovalWorkloadPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func init() {
	handoffSteps = append(handoffSteps,
		HandoffStep{Name: HandoffMemberRemovalAuthorize, Authority: true, RefPattern: handoffNodePattern, AuxPattern: memberRemovalWorkloadPattern, ProducesDocument: true},
		HandoffStep{Name: HandoffMemberWorkloadRemove, RefPattern: memberRemovalWorkloadPattern, NeedsDocument: true},
	)
	// A fresh grant ends a stale or changed-plan refusal, and the rollout
	// finishes an interrupted key import before it asks again; a member Home
	// never admitted or certified runs nothing to remove.
	linkRefusalCodes["member_removal_plan_changed"] = LinkClassRetry
	linkRefusalCodes["member_removal_authorization"] = LinkClassRetry
	linkRefusalCodes["member_removal_key_not_imported"] = LinkClassRetry
	linkRefusalCodes["member_removal_authorization_required"] = LinkClassContract
	linkRefusalCodes["member_removal_not_admitted"] = LinkClassAbsent
}

// IsMemberWorkloadRemovalStep reports one of the two removal steps.
func IsMemberWorkloadRemovalStep(step string) bool {
	return step == HandoffMemberRemovalAuthorize || step == HandoffMemberWorkloadRemove
}

// MemberRemovalGrantPath is the workspace file member-removal-authorize
// writes Home's grant to.
func MemberRemovalGrantPath(node, workload string) string {
	return ".stackkit/fleet/member-removals/" + node + "-" + workload + ".json"
}

// MemberWorkloadRemovalArgs renders one removal step as the pinned CLI argv.
// Homelab removes an application keeping its data on every kit, so the grant
// it asks for keeps the data too.
func MemberWorkloadRemovalArgs(command *agentpb.StackKitCommand, file string) ([]string, error) {
	switch command.HandoffStep {
	case HandoffMemberRemovalAuthorize:
		return []string{"fleet", "authorize-member-removal", "--node", command.HandoffRef, "--workload", command.HandoffRef2,
			"--output", MemberRemovalGrantPath(command.HandoffRef, command.HandoffRef2)}, nil
	case HandoffMemberWorkloadRemove:
		return []string{"remove", "--workload", command.HandoffRef, "--home-authorization", file, "--auto-approve"}, nil
	}
	return nil, fmt.Errorf("StackKit member workload removal step %q has no command", command.HandoffStep)
}

// MemberRemovalGrant is what Homelab reads from Home's grant before relaying
// it: the member and application it names and the data choice.
type MemberRemovalGrant struct {
	NodeRef         string
	WorkloadRef     string
	DataDisposition string
}

// ParseMemberRemovalGrant reads the public claims of a grant. The member
// verifies Home's signature; Homelab checks that the grant is the one it
// asked for: this member, this application, data kept.
func ParseMemberRemovalGrant(document []byte) (MemberRemovalGrant, error) {
	var wire struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Member     struct {
			NodeRef string `json:"nodeRef"`
		} `json:"member"`
		WorkloadRef     string `json:"workloadRef"`
		DataDisposition string `json:"dataDisposition"`
	}
	if err := json.NewDecoder(bytes.NewReader(document)).Decode(&wire); err != nil ||
		wire.APIVersion != memberRemovalGrantAPIVersion || wire.Kind != memberRemovalGrantKind ||
		!handoffNodePattern.MatchString(wire.Member.NodeRef) || !memberRemovalWorkloadPattern.MatchString(wire.WorkloadRef) ||
		!slices.Contains([]string{"retain", "delete"}, wire.DataDisposition) {
		return MemberRemovalGrant{}, fmt.Errorf("the member removal grant is not a %s document", memberRemovalGrantAPIVersion)
	}
	return MemberRemovalGrant{NodeRef: wire.Member.NodeRef, WorkloadRef: wire.WorkloadRef, DataDisposition: wire.DataDisposition}, nil
}

func validateMemberWorkloadRemovalCommand(command *agentpb.StackKitCommand) error {
	release := ""
	if command.Release != nil {
		release = command.Release.Version
	}
	if err := federationLinkReleaseGate(MinFederationLinkKeyRelease, release); err != nil {
		return err
	}
	if command.HandoffStep != HandoffMemberWorkloadRemove {
		return nil
	}
	grant, err := ParseMemberRemovalGrant(command.HandoffDocument)
	if err != nil {
		return err
	}
	if grant.WorkloadRef != command.HandoffRef || grant.DataDisposition != "retain" {
		return fmt.Errorf("the member removal grant is for %s with data %s, not %s keeping its data", grant.WorkloadRef, grant.DataDisposition, command.HandoffRef)
	}
	return nil
}
