package stackkitcommand

import (
	"encoding/json"
	"time"
)

// HandoffRefs are a dispatched step's references.
type HandoffRefs struct {
	Ref, Ref2 string
}

// LinkFacts are the public facts one link step reports, projected from the
// StackKits result. Only the fields of the step's projection are set; the
// Document fields are read from the step's signed output document and never
// projected.
type LinkFacts struct {
	Step string

	FabricRef     string
	Interface     string
	SiteKind      string
	PublicKey     string
	KeyGeneration int

	PeerNodeRef   string
	PeerPublicKey string
	Bound         bool
	Unchanged     bool

	IssuedAt       string
	NotAfter       string
	Kernel         string
	TimeoutSeconds int64

	Removed       bool
	AlreadyAbsent bool

	Outcome             string
	Node                string
	KeyID               string
	PinState            string
	JoinedServerRemoved bool
	LinkFlushed         bool

	PlanHash      string
	AdmittedAt    string
	EvidenceKeyID string
	HomeKeyID     string

	// DocumentStackID, DocumentNodeRef and DocumentBindingHash are the
	// document's own stack, node and binding (node: statements and evidence-key
	// requests; binding: statements and leases), which the caller compares
	// with the binding of its attempt.
	DocumentStackID     string
	DocumentNodeRef     string
	DocumentBindingHash string
}

// linkFactFields addresses each projected fact by its JSON name.
var linkFactFields = map[string]func(*LinkFacts) any{
	"fabricRef":           func(f *LinkFacts) any { return &f.FabricRef },
	"interface":           func(f *LinkFacts) any { return &f.Interface },
	"siteKind":            func(f *LinkFacts) any { return &f.SiteKind },
	"publicKey":           func(f *LinkFacts) any { return &f.PublicKey },
	"keyGeneration":       func(f *LinkFacts) any { return &f.KeyGeneration },
	"peerNodeRef":         func(f *LinkFacts) any { return &f.PeerNodeRef },
	"peerPublicKey":       func(f *LinkFacts) any { return &f.PeerPublicKey },
	"bound":               func(f *LinkFacts) any { return &f.Bound },
	"unchanged":           func(f *LinkFacts) any { return &f.Unchanged },
	"issuedAt":            func(f *LinkFacts) any { return &f.IssuedAt },
	"notAfter":            func(f *LinkFacts) any { return &f.NotAfter },
	"kernel":              func(f *LinkFacts) any { return &f.Kernel },
	"timeoutSeconds":      func(f *LinkFacts) any { return &f.TimeoutSeconds },
	"removed":             func(f *LinkFacts) any { return &f.Removed },
	"alreadyAbsent":       func(f *LinkFacts) any { return &f.AlreadyAbsent },
	"outcome":             func(f *LinkFacts) any { return &f.Outcome },
	"node":                func(f *LinkFacts) any { return &f.Node },
	"keyId":               func(f *LinkFacts) any { return &f.KeyID },
	"pinState":            func(f *LinkFacts) any { return &f.PinState },
	"joinedServerRemoved": func(f *LinkFacts) any { return &f.JoinedServerRemoved },
	"linkFlushed":         func(f *LinkFacts) any { return &f.LinkFlushed },
	"planHash":            func(f *LinkFacts) any { return &f.PlanHash },
	"admittedAt":          func(f *LinkFacts) any { return &f.AdmittedAt },
	"evidenceKeyId":       func(f *LinkFacts) any { return &f.EvidenceKeyID },
	"homeKeyId":           func(f *LinkFacts) any { return &f.HomeKeyID },
}

// linkStepProjection names the facts each step projects into `linkFacts`.
// statement and lease are not facts: they travel as the hand-off document.
var linkStepProjection = map[string][]string{
	HandoffLinkKeyHome:      {"fabricRef", "interface", "siteKind", "publicKey", "keyGeneration"},
	HandoffLinkKeyCloud:     {"fabricRef", "interface", "siteKind", "publicKey", "keyGeneration"},
	HandoffLinkBindHome:     {"fabricRef", "interface", "siteKind", "peerNodeRef", "peerPublicKey", "bound", "unchanged"},
	HandoffLinkBindCloud:    {"fabricRef", "interface", "siteKind", "peerNodeRef", "peerPublicKey", "bound", "unchanged"},
	HandoffLinkLeaseSign:    {"fabricRef", "issuedAt", "notAfter"},
	HandoffLinkLeaseInstall: {"fabricRef", "issuedAt", "notAfter", "kernel", "timeoutSeconds"},
	HandoffLinkRemove:       {"fabricRef", "removed", "alreadyAbsent"},
	HandoffMemberRevoke:     {"outcome", "node", "keyId", "pinState", "joinedServerRemoved", "linkFlushed"},
	HandoffMemberUpdatePlan: {"planHash", "admittedAt", "evidenceKeyId", "homeKeyId"},
}

// The S1b wire `data` of each step, every field in StackKits' order. A field
// StackKits adds later is refused until this table names it.
type (
	linkKeyWire struct {
		FabricRef     string          `json:"fabricRef"`
		Interface     string          `json:"interface"`
		SiteKind      string          `json:"siteKind"`
		PublicKey     string          `json:"publicKey"`
		KeyGeneration int             `json:"keyGeneration"`
		Statement     json.RawMessage `json:"statement"`
	}
	linkBindWire struct {
		FabricRef     string `json:"fabricRef"`
		Interface     string `json:"interface"`
		SiteKind      string `json:"siteKind"`
		PeerNodeRef   string `json:"peerNodeRef"`
		PeerPublicKey string `json:"peerPublicKey"`
		Bound         bool   `json:"bound"`
		Unchanged     bool   `json:"unchanged"`
	}
	linkLeaseSignWire struct {
		FabricRef string          `json:"fabricRef"`
		IssuedAt  string          `json:"issuedAt"`
		NotAfter  string          `json:"notAfter"`
		Lease     json.RawMessage `json:"lease"`
	}
	linkLeaseInstallWire struct {
		FabricRef      string `json:"fabricRef"`
		IssuedAt       string `json:"issuedAt"`
		NotAfter       string `json:"notAfter"`
		Kernel         string `json:"kernel"`
		TimeoutSeconds int64  `json:"timeoutSeconds"`
	}
	linkRemoveWire struct {
		FabricRef     string `json:"fabricRef"`
		Interface     string `json:"interface"`
		Removed       bool   `json:"removed"`
		AlreadyAbsent bool   `json:"alreadyAbsent"`
	}
	memberRevokeWire struct {
		SchemaVersion       string `json:"schemaVersion"`
		Outcome             string `json:"outcome"`
		Node                string `json:"node"`
		StackID             string `json:"stackId"`
		KeyID               string `json:"keyId"`
		PinState            string `json:"pinState"`
		JoinedServerRemoved bool   `json:"joinedServerRemoved"`
		LinkFlushed         bool   `json:"linkFlushed"`
	}
	memberLocalBindingWire struct {
		SiteRef    string `json:"siteRef"`
		NodeRef    string `json:"nodeRef"`
		ChannelRef string `json:"executionChannelRef"`
	}
	memberUpdatePlanWire struct {
		SchemaVersion          string          `json:"schemaVersion"`
		StackID                string          `json:"stackId"`
		PlanHash               string          `json:"planHash"`
		LocalBinding           json.RawMessage `json:"localBinding"`
		HomeKeyID              string          `json:"homeKeyId"`
		AdmittedAt             string          `json:"admittedAt"`
		EvidenceKeyRequestPath string          `json:"evidenceKeyRequestPath"`
		EvidenceKeyID          string          `json:"evidenceKeyId"`
	}
)

var (
	linkKeyWireFields          = []string{"fabricRef", "interface", "siteKind", "publicKey", "keyGeneration", "statement"}
	linkBindWireFields         = []string{"fabricRef", "interface", "siteKind", "peerNodeRef", "peerPublicKey", "bound", "unchanged"}
	linkLeaseSignWireFields    = []string{"fabricRef", "issuedAt", "notAfter", "lease"}
	linkLeaseInstallWireFields = []string{"fabricRef", "issuedAt", "notAfter", "kernel", "timeoutSeconds"}
	linkRemoveWireFields       = []string{"fabricRef", "interface", "removed", "alreadyAbsent"}
	memberRevokeWireFields     = []string{"schemaVersion", "outcome", "node", "stackId", "keyId", "pinState", "joinedServerRemoved", "linkFlushed"}
	memberLocalBindingFields   = []string{"siteRef", "nodeRef", "executionChannelRef"}
	memberUpdatePlanWireFields = []string{"schemaVersion", "stackId", "planHash", "localBinding", "homeKeyId", "admittedAt", "evidenceKeyRequestPath", "evidenceKeyId"}
)

// The signed documents a link step returns (StackKits nativehost
// FederationLinkStatement and FederationLinkLease, fleetmember
// EvidenceKeyRequest). The Hub cannot verify their signatures (the nodes hold
// the keys and verify them); it checks that each names exactly what the
// step's facts say, so no inconsistent document is stored or relayed.
const (
	linkStatementSchema = "stackkit.federation-link-key/v1"
	linkLeaseSchema     = "stackkit.federation-link-lease/v1"
	// The identity of a member evidence-key request (StackKits fleetmember
	// EvidenceKeyRequestAPIVersion, EvidenceKeyRequestKind and localevidence
	// MemberEvidenceCapability).
	memberKeyRequestAPIVersion = "stackkit.member-evidence-key-request/v1"
	memberKeyRequestKind       = "MemberEvidenceKeyRequest"
	memberKeyRequestCapability = "evidence-attestation"
	// FederationLinkLeaseMin and FederationLinkLeaseMax bound a lease window
	// (StackKits nativehost FederationLinkLeaseMin and FederationLinkLeaseMax).
	FederationLinkLeaseMin = 2 * time.Minute
	FederationLinkLeaseMax = 24 * time.Hour
)

type (
	linkSignatureWire struct {
		OwnerRef string `json:"ownerRef,omitempty"`
		KeyID    string `json:"keyId"`
		Value    string `json:"value"`
	}
	linkStatementWire struct {
		Schema        string          `json:"schema"`
		StackID       string          `json:"stackId"`
		FabricRef     string          `json:"fabricRef"`
		BindingHash   string          `json:"bindingHash"`
		SiteRef       string          `json:"siteRef"`
		NodeRef       string          `json:"nodeRef"`
		SiteKind      string          `json:"siteKind"`
		PublicKey     string          `json:"publicKey"`
		KeyGeneration int             `json:"keyGeneration"`
		HomeAddress   string          `json:"homeAddress,omitempty"`
		CloudAddress  string          `json:"cloudAddress,omitempty"`
		ServicePort   int             `json:"servicePort,omitempty"`
		IssuedAt      string          `json:"issuedAt"`
		Signature     json.RawMessage `json:"signature"`
	}
	linkLeaseWire struct {
		Schema      string          `json:"schema"`
		StackID     string          `json:"stackId"`
		FabricRef   string          `json:"fabricRef"`
		BindingHash string          `json:"bindingHash"`
		IssuedAt    string          `json:"issuedAt"`
		NotAfter    string          `json:"notAfter"`
		Signature   json.RawMessage `json:"signature"`
	}
	memberEvidenceKeyRequestWire struct {
		APIVersion      string          `json:"apiVersion"`
		Kind            string          `json:"kind"`
		StackID         string          `json:"stackId"`
		PlanHash        string          `json:"planHash"`
		AdmissionDigest string          `json:"admissionDigest"`
		Authority       json.RawMessage `json:"authority"`
		Member          json.RawMessage `json:"member"`
		HomeKeyID       string          `json:"homeKeyId"`
		Capability      string          `json:"capability"`
		Key             json.RawMessage `json:"key"`
		RequestedAt     string          `json:"requestedAt"`
		Proof           json.RawMessage `json:"proof"`
	}
	memberExecutionBindingWire struct {
		SiteRef    string `json:"siteRef"`
		SiteKind   string `json:"siteKind"`
		NodeRef    string `json:"nodeRef"`
		ChannelRef string `json:"executionChannelRef"`
	}
	memberEvidenceKeyWire struct {
		KeyID     string `json:"keyId"`
		PublicKey string `json:"publicKey"`
	}
)

var (
	linkStatementFields         = []string{"schema", "stackId", "fabricRef", "bindingHash", "siteRef", "nodeRef", "siteKind", "publicKey", "keyGeneration", "issuedAt", "signature"}
	linkStatementHomeFields     = []string{"homeAddress", "cloudAddress", "servicePort"}
	linkLeaseFields             = []string{"schema", "stackId", "fabricRef", "bindingHash", "issuedAt", "notAfter", "signature"}
	linkSignatureFields         = []string{"keyId", "value"}
	memberKeyRequestFields      = []string{"apiVersion", "kind", "stackId", "planHash", "admissionDigest", "authority", "member", "homeKeyId", "capability", "key", "requestedAt", "proof"}
	memberExecutionFields       = []string{"siteRef", "siteKind", "nodeRef", "executionChannelRef"}
	memberEvidenceKeyFields     = []string{"keyId", "publicKey"}
	linkSignatureOwnedFields    = []string{"ownerRef", "keyId", "value"}
	linkStatementSiteKindOfStep = map[string]string{HandoffLinkKeyHome: "home", HandoffLinkKeyCloud: "cloud", HandoffLinkBindHome: "home", HandoffLinkBindCloud: "cloud"}
)
