// Package nodehome is what a kombify Guard reports about the StackKits home it
// finds on its server: the folder it lives in, its identity and the StackKits
// version that installed it. A report is an observation. It never binds the
// home to an account; only the signed-in owner's confirmation does.
package nodehome

import (
	"path"
	"regexp"
	"strings"
)

// DefaultWorkspace is the folder Homelab installs a home in.
const DefaultWorkspace = "/opt/stackkit"

// SpecPath is the StackSpec the public installer writes into the folder.
const SpecPath = "stack-spec.yaml"

// The names a rollout by Homelab gives the StackSpec of a home on its server.
// The address-bound document replaces the one it was made from, which stays in
// the folder.
const (
	AddressBoundSpecPath = "stack-spec.address-bound.v2.json"
	CanonicalSpecPath    = "stack-spec.v2.json"
)

// AccessManifest is the record StackKits writes after a completed apply,
// relative to the folder.
const AccessManifest = ".stackkit/access.json"

// States of an observation.
const (
	// StateNone: no StackKits home is installed on this server.
	StateNone = "none"
	// StateFound: exactly one home is installed and its folder can be used.
	StateFound = "found"
	// StateBlocked: a home is installed and Guard may not manage it; Reason
	// says why.
	StateBlocked = "blocked"
)

// Reasons of a blocked observation.
const (
	// ReasonSeveralHomes: more than one home is installed on this server.
	ReasonSeveralHomes = "several_homes"
	// ReasonFolderUnreadable: the folder is missing, damaged, reached through a
	// link, or an account that does not administer the server can change it.
	ReasonFolderUnreadable = "folder_unreadable"
	// ReasonNotInstalled: the folder holds a plan that was never fully applied.
	ReasonNotInstalled = "not_installed"
)

// Observation is the wire form of one report.
type Observation struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Workspace is the absolute folder of the home.
	Workspace string `json:"workspace,omitempty"`
	// InstanceID is the identity its StackSpec carries.
	InstanceID string `json:"instance_id,omitempty"`
	// StackKit and Version are what the last completed apply recorded.
	StackKit string `json:"stackkit,omitempty"`
	Version  string `json:"version,omitempty"`
	// PlanHash is the plan that apply ran. It is empty when the Guard does not
	// report one a governed action could be approved for.
	PlanHash string `json:"plan_hash,omitempty"`
	// SpecPath names the StackSpec of a found home when it is not the one the
	// public installer writes. Only a rollout by Homelab leaves such a home.
	SpecPath string `json:"spec_path,omitempty"`
}

var (
	identifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	versionPattern    = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]{1,64})?$`)
	planHashPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

const maxWorkspaceBytes = 1024

// ValidWorkspace reports whether value names one absolute folder in its
// shortest form, with nothing a log, a page or a command line could misread.
func ValidWorkspace(value string) bool {
	if value == "" || value == "/" || len(value) > maxWorkspaceBytes || !strings.HasPrefix(value, "/") || path.Clean(value) != value {
		return false
	}
	return !strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\uFFFD' })
}

// Normalize returns the report with only what its state allows. ok is false
// for a report that names a state, a reason, a folder or an identity outside
// the contract; such a report is dropped, never repaired.
func (o Observation) Normalize() (Observation, bool) {
	switch o.State {
	case StateNone:
		return Observation{State: StateNone}, true
	case StateFound:
		if o.Reason != "" || !ValidWorkspace(o.Workspace) || !identifierPattern.MatchString(o.InstanceID) ||
			!identifierPattern.MatchString(o.StackKit) || !versionPattern.MatchString(o.Version) {
			return Observation{}, false
		}
		if !planHashPattern.MatchString(o.PlanHash) {
			o.PlanHash = ""
		}
		switch o.SpecPath {
		case "", AddressBoundSpecPath, CanonicalSpecPath:
		case SpecPath:
			o.SpecPath = ""
		default:
			return Observation{}, false
		}
		o.Version = "v" + strings.TrimPrefix(o.Version, "v")
		return o, true
	case StateBlocked:
		switch o.Reason {
		case ReasonSeveralHomes:
			return Observation{State: StateBlocked, Reason: o.Reason}, true
		case ReasonFolderUnreadable, ReasonNotInstalled:
		default:
			return Observation{}, false
		}
		out := Observation{State: StateBlocked, Reason: o.Reason}
		if ValidWorkspace(o.Workspace) {
			out.Workspace = o.Workspace
		}
		if versionPattern.MatchString(o.Version) {
			out.Version = "v" + strings.TrimPrefix(o.Version, "v")
		}
		return out, true
	default:
		return Observation{}, false
	}
}

// Same reports whether two reports name the same home: folder and identity.
func (o Observation) Same(workspace, instanceID string) bool {
	return o.State == StateFound && o.Workspace == workspace && o.InstanceID == instanceID
}
