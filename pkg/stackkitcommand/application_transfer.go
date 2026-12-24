package stackkitcommand

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Native application transfer (STACKKIT_OPERATION_APPLICATION_TRANSFER) moves
// one installed use case or individual applications between two managed
// nodes of one Owner through the pinned StackKits `backup transfer-*`
// commands. Every step acts only on the node it runs on. Core carries the
// signed public documents between the nodes (destination admission, source
// export receipt, destination outcome) and never a secret: the archive is
// age-encrypted to the receiving node's own identity and travels node to node.
const (
	ApplicationTransferRequestVersion = "homelab.application-transfer-step/v1"
	// MaxApplicationTransferRequestBytes bounds the step request (documents
	// included).
	MaxApplicationTransferRequestBytes = 1 << 20
	// ApplicationTransferPort is the one-shot share port on the source.
	ApplicationTransferPort         = 8124
	maxApplicationTransferWorkloads = 32
	// ApplicationTransferPresignedRelayCapability marks a Guard that moves
	// relay ciphertext with presigned object-store URLs: it passes no bearer
	// token to the pinned CLI, because the object store refuses a second
	// authentication mechanism on a presigned request. A move through such a
	// relay requires it on both nodes from its first step, so an older Guard
	// is refused before the source stops.
	ApplicationTransferPresignedRelayCapability = "stackkit.application-transfer.presigned-relay.v1"
	// ApplicationRelocationCapability marks a Guard that maps the relocation
	// steps between Home and the joined Cloud server of one Modern Homelab,
	// on a server whose installed StackKits release has every one of them.
	ApplicationRelocationCapability = "stackkit.application-relocation.v1"
)

// ApplicationRelocationOperations are the Advanced catalog entries a release
// must dispatch before an application moves between Home and the joined Cloud
// server of one Modern Homelab, in either direction and back out of a failed
// move.
var ApplicationRelocationOperations = []string{
	"application-relocation.candidate", "application-relocation.admit", "application-relocation.retire-runtime", "application-relocation.abort",
	"application-relocation.admit-member", "application-relocation.certify-member",
	"application-relocation.member-admit", "application-relocation.member-prepare", "application-relocation.member-import",
	"application-relocation.member-retire-runtime", "application-relocation.member-abort",
}

// Relay copy windows, shared by the Guard argv and the control-plane command
// budget. A presigned move uploads first and downloads after the upload
// succeeded, each step inside MaxCommandTimeout: transfer-push --ttl ends
// before the two-hour command cap. The object exists when transfer-fetch
// starts, so its --wait only widens the download deadline (the CLI ends the
// whole fetch at --wait plus fifteen minutes); the pinned CLI cannot fail fast
// on a missing object, it polls a 404 until --wait ends.
// The in-process bearer-token relay keeps its original windows.
const (
	ApplicationTransferPresignedPushTTL   = 115 * time.Minute
	ApplicationTransferPresignedFetchWait = 75 * time.Minute
	ApplicationTransferBearerPushTTL      = 10 * time.Minute
	ApplicationTransferBearerFetchWait    = 5 * time.Minute
	// ApplicationTransferFetchBodyAllowance is what the pinned CLI adds to
	// --wait for the download itself (backupexec.LongOperationTimeout).
	ApplicationTransferFetchBodyAllowance = 15 * time.Minute
)

// Steps of a native application transfer.
const (
	TransferStepConfiguration = "configuration" // source: project the portable public configuration a receiving candidate is authored from
	TransferStepCandidate     = "candidate"     // destination: author the receiving candidate (transfer-candidate)
	TransferStepTarget        = "target"        // destination: persist and generate the candidate, issue the admission (receive admit)
	TransferStepExport        = "export"        // source: export the selection to the admitted destination and hold it
	TransferStepServe         = "serve"         // source: serve the exact ciphertext once to the destination address
	TransferStepPush          = "push"          // source: upload the exact ciphertext to the HTTPS ciphertext relay
	TransferStepFetch         = "fetch"         // destination: download and keep the ciphertext only when its digest matches
	TransferStepPrepare       = "prepare"       // destination: adopt the transferred credentials (receive prepare)
	TransferStepImport        = "import"        // destination: activate the data and sign the readback outcome (receive import)
	TransferStepRecover       = "recover"       // destination: recover an uncertain import through its original journal
	TransferStepFinish        = "finish"        // source: retire the held selection after the verified destination outcome
	TransferStepAbort         = "abort"         // destination: hold the receiving application stopped and sign the stopped outcome
	TransferStepResume        = "resume"        // source: resume the held selection after the verified stopped outcome
	TransferStepWithdraw      = "withdraw"      // destination: withdraw an unused admission and restore the replaced intent
)

// Steps of a move inside one Modern Homelab. Home and the Cloud server share
// one StackSpec, so the application keeps its place in it and only its
// placement changes. The Cloud server holds no Owner key: the steps it runs
// carry Member and take Home's signed documents instead of a capability.
const (
	TransferStepRelocateCandidate = "relocate-candidate" // Home: author the StackSpec with the new placement
	TransferStepAdmitMember       = "admit-member"       // Home: sign the Cloud server's admission under that candidate
	TransferStepCertifyMember     = "certify-member"     // Home: certify the Cloud server's key for that candidate's plan
	TransferStepRelocateTarget    = "relocate-target"    // destination: admit the candidate and issue the destination admission
	TransferStepRelocateFinish    = "relocate-finish"    // source: remove only its runtime and adopt the candidate
	TransferStepRelocateAbort     = "relocate-abort"     // destination: hold the received runtime stopped and restore the prior placement
)

var (
	transferWorkloadPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	transferOwnerPattern    = regexp.MustCompile(`^(owner/local/[0-9a-f]{32}|member:[a-z][a-z0-9-]{0,62}/[a-z][a-z0-9-]{0,62})$`)
	transferOperationID     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{7,99}$`)
	transferNoncePattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ApplicationTransferRequest is one closed step request. Documents are the
// exact signed JSON a node produced in an earlier step.
type ApplicationTransferRequest struct {
	APIVersion                  string          `json:"apiVersion"`
	Step                        string          `json:"step"`
	UseCase                     string          `json:"useCase,omitempty"`
	Workloads                   []string        `json:"workloads,omitempty"`
	OperationID                 string          `json:"operationId,omitempty"`
	SourceOwner                 string          `json:"sourceOwner,omitempty"`
	SourceFingerprint           string          `json:"sourceFingerprint,omitempty"`
	DestinationOwner            string          `json:"destinationOwner,omitempty"`
	DestinationFingerprint      string          `json:"destinationFingerprint,omitempty"`
	TransferID                  string          `json:"transferId,omitempty"`
	ArchiveSHA256               string          `json:"archiveSha256,omitempty"`
	ExpectedPlanHash            string          `json:"expectedPlanHash,omitempty"`
	ExpectedSpecHash            string          `json:"expectedSpecHash,omitempty"`
	Peer                        string          `json:"peer,omitempty"`
	RelayURL                    string          `json:"relayUrl,omitempty"`
	RelayToken                  string          `json:"relayToken,omitempty"`
	PresignedRelay              bool            `json:"presignedRelay,omitempty"`
	AllowInsecureLoopback       bool            `json:"allowInsecureLoopback,omitempty"`
	Nonce                       string          `json:"nonce,omitempty"`
	CandidateSpec               json.RawMessage `json:"candidateSpec,omitempty"`
	PortableConfiguration       json.RawMessage `json:"portableConfiguration,omitempty"`
	PortableConfigurationDigest string          `json:"portableConfigurationDigest,omitempty"`
	DestinationAdmission        json.RawMessage `json:"destinationAdmission,omitempty"`
	SourceReceipt               json.RawMessage `json:"sourceReceipt,omitempty"`
	TargetOutcome               json.RawMessage `json:"targetOutcome,omitempty"`
	// NodeRef is the node a relocation candidate moves onto, or the Cloud
	// server Home admits or certifies.
	NodeRef string `json:"nodeRef,omitempty"`
	// Member marks a step the joined Cloud server of a Modern Homelab runs.
	Member           bool              `json:"member,omitempty"`
	MemberKeyRequest json.RawMessage   `json:"memberKeyRequest,omitempty"`
	MemberAdmission  json.RawMessage   `json:"memberAdmission,omitempty"`
	RemovalGrants    []json.RawMessage `json:"removalGrants,omitempty"`
}

// DecodeApplicationTransferRequest strictly decodes and validates one step.
func DecodeApplicationTransferRequest(raw []byte) (ApplicationTransferRequest, error) {
	var request ApplicationTransferRequest
	if len(raw) == 0 || len(raw) > MaxApplicationTransferRequestBytes {
		return request, fmt.Errorf("application transfer request is not bounded")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return request, fmt.Errorf("application transfer request is invalid: %w", err)
	}
	if decoder.More() {
		return request, fmt.Errorf("application transfer request has trailing data")
	}
	return request, request.Validate()
}

// Encode returns the canonical request bytes.
func (r ApplicationTransferRequest) Encode() ([]byte, error) {
	r.APIVersion = ApplicationTransferRequestVersion
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

// ApplicationTransferConfiguration is the source-side portable public
// configuration document a receiving candidate is authored from. It never
// carries secret material, placement, routes or Foundation identities.
type ApplicationTransferConfiguration struct {
	APIVersion                  string                                              `json:"apiVersion"`
	Workloads                   []string                                            `json:"workloads"`
	Configuration               map[string]ApplicationTransferWorkloadConfiguration `json:"configuration"`
	PortableConfigurationDigest string                                              `json:"portableConfigurationDigest"`
}

type ApplicationTransferWorkloadConfiguration struct {
	AlternativeRef string         `json:"alternativeRef"`
	ModuleRef      string         `json:"moduleRef"`
	Settings       map[string]any `json:"settings"`
	Profiles       map[string]any `json:"profiles"`
}

// DecodeApplicationTransferConfiguration admits one source configuration
// document: one alternative per named workload and the canonical digest the
// destination admission and the activated outcome carry. Core carries the
// digest untouched: the destination's transfer-candidate recomputes it from the
// document, the destination admission recomputes it from the generated plan and
// the source export recomputes it from its own projection, each refusing a
// mismatch.
func DecodeApplicationTransferConfiguration(raw json.RawMessage) (ApplicationTransferConfiguration, error) {
	var document ApplicationTransferConfiguration
	if len(raw) == 0 || len(raw) > MaxApplicationTransferRequestBytes {
		return document, fmt.Errorf("portable application configuration is not bounded")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		return document, fmt.Errorf("portable application configuration is invalid: %w", err)
	}
	if decoder.More() {
		return document, fmt.Errorf("portable application configuration has trailing data")
	}
	if document.APIVersion != "stackkit.application-transfer-configuration/v1" || len(document.Configuration) == 0 || !specHashPattern.MatchString(document.PortableConfigurationDigest) {
		return document, fmt.Errorf("portable application configuration is incomplete")
	}
	if len(document.Workloads) != len(document.Configuration) {
		return document, fmt.Errorf("portable application configuration names another selection")
	}
	seen := map[string]bool{}
	for _, workload := range document.Workloads {
		configuration, ok := document.Configuration[workload]
		if !ok || seen[workload] || !transferWorkloadPattern.MatchString(workload) || configuration.AlternativeRef == "" {
			return document, fmt.Errorf("portable application configuration is invalid")
		}
		seen[workload] = true
	}
	return document, nil
}

// CapabilityStep names the StackKits receive step a capability must name,
// or "" when the step takes no receive capability.
func (r ApplicationTransferRequest) CapabilityStep() string {
	if r.Member {
		return ""
	}
	switch r.Step {
	case TransferStepTarget, TransferStepRelocateTarget, TransferStepAdmitMember:
		return "admit"
	case TransferStepPrepare:
		return "prepare"
	case TransferStepImport, TransferStepRecover:
		return "import"
	default:
		return ""
	}
}

// RetirementStep reports the steps that may carry an application-transfer.retire capability.
func (r ApplicationTransferRequest) RetirementStep() bool {
	switch r.Step {
	case TransferStepFinish, TransferStepAbort, TransferStepRelocateFinish, TransferStepRelocateAbort:
		return !r.Member
	default:
		return false
	}
}

// Relocation reports the steps of a move inside one Modern Homelab.
func (r ApplicationTransferRequest) Relocation() bool {
	switch r.Step {
	case TransferStepRelocateCandidate, TransferStepAdmitMember, TransferStepCertifyMember,
		TransferStepRelocateTarget, TransferStepRelocateFinish, TransferStepRelocateAbort:
		return true
	default:
		return r.Member
	}
}

// Mutating reports whether the step needs explicit Owner approval.
func (r ApplicationTransferRequest) Mutating() bool {
	return r.Step != TransferStepConfiguration && r.Step != TransferStepCandidate && r.Step != TransferStepRelocateCandidate
}

// Validate checks the step's required and forbidden inputs.
func (r ApplicationTransferRequest) Validate() error {
	if r.APIVersion != ApplicationTransferRequestVersion {
		return fmt.Errorf("application transfer request version is unsupported")
	}
	need := map[string]bool{}
	switch r.Step {
	case TransferStepConfiguration, TransferStepCandidate:
		need["useCase"] = true
		if r.Step == TransferStepCandidate {
			need["portableConfiguration"] = true
		}
		// The marker binds the presigned-relay capability to the steps
		// before the export.
		need["presignedRelay"] = r.PresignedRelay
	case TransferStepRelocateCandidate:
		need["useCase"], need["nodeRef"] = true, true
	case TransferStepAdmitMember:
		need["nodeRef"], need["candidateSpec"] = true, true
	case TransferStepCertifyMember:
		need["nodeRef"], need["candidateSpec"], need["memberKeyRequest"] = true, true, true
	case TransferStepTarget, TransferStepRelocateTarget:
		need["candidateSpec"], need["sourceOwner"], need["expectedSpecHash"], need["portableConfigurationDigest"] = true, true, true, true
	case TransferStepExport:
		need["destinationAdmission"], need["destinationOwner"], need["destinationFingerprint"], need["operationId"], need["expectedPlanHash"] = true, true, true, true, true
	case TransferStepServe:
		need["operationId"], need["peer"] = true, true
	case TransferStepPush:
		// A presigned relay URL carries its own authorization; a bearer
		// token is the in-process relay's.
		need["operationId"], need["relayUrl"] = true, true
		need["relayToken"], need["presignedRelay"] = !r.PresignedRelay, r.PresignedRelay
	case TransferStepFetch:
		need["archiveSha256"] = true
		if r.RelayURL != "" || r.RelayToken != "" || r.PresignedRelay {
			need["relayUrl"] = true
			need["relayToken"], need["presignedRelay"] = !r.PresignedRelay, r.PresignedRelay
		} else {
			need["peer"] = true
		}
	case TransferStepPrepare, TransferStepImport, TransferStepRecover, TransferStepAbort, TransferStepRelocateAbort:
		need["sourceReceipt"], need["sourceOwner"], need["sourceFingerprint"], need["transferId"], need["archiveSha256"], need["expectedPlanHash"] = true, true, true, true, true, true
	case TransferStepFinish, TransferStepResume, TransferStepRelocateFinish:
		need["sourceReceipt"], need["targetOutcome"], need["destinationFingerprint"] = true, true, true
		need["candidateSpec"] = r.Step == TransferStepRelocateFinish
		need["removalGrants"] = r.Step == TransferStepRelocateFinish && r.Member
	case TransferStepWithdraw:
		need["nonce"] = true
	default:
		return fmt.Errorf("application transfer step %q is unsupported", r.Step)
	}
	if r.Member {
		switch r.Step {
		case TransferStepRelocateFinish, TransferStepRelocateAbort:
			need["memberAdmission"] = true
		case TransferStepRelocateTarget, TransferStepPrepare, TransferStepImport, TransferStepRecover:
		default:
			return fmt.Errorf("application transfer step %s has no Cloud server form", r.Step)
		}
	}
	present := map[string]bool{
		"useCase": r.UseCase != "" || len(r.Workloads) != 0, "candidateSpec": len(r.CandidateSpec) != 0, "sourceOwner": r.SourceOwner != "",
		"sourceFingerprint": r.SourceFingerprint != "", "destinationOwner": r.DestinationOwner != "", "destinationFingerprint": r.DestinationFingerprint != "",
		"transferId": r.TransferID != "", "archiveSha256": r.ArchiveSHA256 != "", "expectedPlanHash": r.ExpectedPlanHash != "", "peer": r.Peer != "",
		"relayUrl": r.RelayURL != "", "relayToken": r.RelayToken != "", "presignedRelay": r.PresignedRelay,
		"nonce": r.Nonce != "", "destinationAdmission": len(r.DestinationAdmission) != 0, "sourceReceipt": len(r.SourceReceipt) != 0,
		"targetOutcome": len(r.TargetOutcome) != 0, "operationId": r.OperationID != "", "expectedSpecHash": r.ExpectedSpecHash != "",
		"portableConfiguration": len(r.PortableConfiguration) != 0, "portableConfigurationDigest": r.PortableConfigurationDigest != "",
		"nodeRef": r.NodeRef != "", "memberKeyRequest": len(r.MemberKeyRequest) != 0, "memberAdmission": len(r.MemberAdmission) != 0,
		"removalGrants": len(r.RemovalGrants) != 0,
	}
	// The export also names the selection it moves.
	if r.Step == TransferStepExport {
		need["useCase"] = true
	}
	for field, ok := range present {
		if ok && !need[field] {
			return fmt.Errorf("application transfer step %s does not take %s", r.Step, field)
		}
		if !ok && need[field] {
			return fmt.Errorf("application transfer step %s requires %s", r.Step, field)
		}
	}
	if err := ValidateApplicationTransferSelection(r.UseCase, r.Workloads); need["useCase"] && err != nil {
		return err
	}
	if r.NodeRef != "" && !handoffNodePattern.MatchString(r.NodeRef) {
		return fmt.Errorf("application transfer node is invalid")
	}
	if r.Step == TransferStepConfiguration || r.Step == TransferStepCandidate {
		if len(r.PortableConfiguration) != 0 && !json.Valid(r.PortableConfiguration) {
			return fmt.Errorf("portable application configuration is not JSON")
		}
		return nil
	}
	for _, owner := range []string{r.SourceOwner, r.DestinationOwner} {
		if owner != "" && !transferOwnerPattern.MatchString(owner) {
			return fmt.Errorf("application transfer Owner reference is invalid")
		}
	}
	for _, digest := range []string{r.SourceFingerprint, r.DestinationFingerprint, r.TransferID, r.ArchiveSHA256, r.ExpectedPlanHash, r.ExpectedSpecHash, r.PortableConfigurationDigest} {
		if digest != "" && !specHashPattern.MatchString(digest) {
			return fmt.Errorf("application transfer digest is invalid")
		}
	}
	if r.OperationID != "" && !transferOperationID.MatchString(r.OperationID) {
		return fmt.Errorf("application transfer operation id is invalid")
	}
	if r.Nonce != "" && !transferNoncePattern.MatchString(r.Nonce) {
		return fmt.Errorf("application transfer admission nonce is invalid")
	}
	if r.Peer != "" {
		if _, err := ApplicationTransferPeer(r.Peer); err != nil {
			return err
		}
	}
	if r.AllowInsecureLoopback && r.RelayURL == "" {
		return fmt.Errorf("application transfer allowInsecureLoopback requires relayUrl")
	}
	if r.RelayURL != "" {
		if err := ValidateApplicationTransferRelayURL(r.RelayURL, r.AllowInsecureLoopback); err != nil {
			return err
		}
		if r.PresignedRelay {
			if err := ValidateApplicationTransferPresignedURL(r.RelayURL); err != nil {
				return err
			}
			if r.AllowInsecureLoopback {
				return fmt.Errorf("a presigned transfer relay URL is never a loopback URL")
			}
		}
	}
	if r.RelayToken != "" {
		if err := ValidateApplicationTransferRelayToken(r.RelayToken); err != nil {
			return err
		}
	}
	if len(r.RemovalGrants) > maxApplicationTransferWorkloads {
		return fmt.Errorf("too many applications in one move")
	}
	for _, document := range append([]json.RawMessage{r.CandidateSpec, r.DestinationAdmission, r.SourceReceipt, r.TargetOutcome, r.MemberKeyRequest, r.MemberAdmission}, r.RemovalGrants...) {
		if len(document) != 0 && !json.Valid(document) {
			return fmt.Errorf("application transfer document is not JSON")
		}
	}
	return nil
}

// ValidateApplicationTransferSelection admits either one catalog use case or
// individual installed applications (workload refs), never both.
func ValidateApplicationTransferSelection(useCase string, workloads []string) error {
	if (useCase == "") == (len(workloads) == 0) {
		return fmt.Errorf("select either one use case or individual applications")
	}
	if useCase != "" && !transferWorkloadPattern.MatchString(useCase) {
		return fmt.Errorf("use case name is invalid")
	}
	if len(workloads) > maxApplicationTransferWorkloads {
		return fmt.Errorf("too many applications in one move")
	}
	seen := map[string]bool{}
	for _, workload := range workloads {
		if !transferWorkloadPattern.MatchString(workload) || seen[workload] {
			return fmt.Errorf("application %q is invalid or repeated", workload)
		}
		seen[workload] = true
	}
	return nil
}

// ApplicationTransferPeer admits one exact IP address (the other node), with
// an optional port only for fetch.
func ApplicationTransferPeer(peer string) (string, error) {
	host, port, err := net.SplitHostPort(peer)
	if err != nil {
		host, port = peer, ""
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLoopback() {
		return "", fmt.Errorf("the transfer peer must be one exact IP address")
	}
	if port != "" {
		if value, convErr := strconv.Atoi(port); convErr != nil || value < 1024 || value > 65535 {
			return "", fmt.Errorf("the transfer peer port is invalid")
		}
	}
	return ip.String(), nil
}

// ValidateApplicationTransferRelayURL admits only https:// relay URLs, or
// loopback http:// URLs when allowInsecureLoopback is explicitly set for local
// testing. Embedded credentials and fragments are always refused.
func ValidateApplicationTransferRelayURL(raw string, allowInsecureLoopback bool) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 2048 || strings.ContainsAny(trimmed, "\r\n\x00") {
		return fmt.Errorf("the transfer relay URL is invalid")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("the transfer relay URL must be an absolute URL without credentials")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return nil
	case "http":
		if !allowInsecureLoopback {
			return fmt.Errorf("the transfer relay URL must use https")
		}
		host := strings.ToLower(parsed.Hostname())
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("the transfer relay URL allows http only on loopback")
	default:
		return fmt.Errorf("the transfer relay URL must use https")
	}
}

// ValidateApplicationTransferPresignedURL admits one SigV4 presigned https
// object URL: the signature travels in the query, so the request carries no
// other credential.
func ValidateApplicationTransferPresignedURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("the presigned transfer relay URL must be an https URL")
	}
	query := parsed.Query()
	if query.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || query.Get("X-Amz-Signature") == "" || query.Get("X-Amz-Credential") == "" || query.Get("X-Amz-Expires") == "" {
		return fmt.Errorf("the presigned transfer relay URL carries no SigV4 query signature")
	}
	return nil
}

// ValidateApplicationTransferRelayToken bounds one single-use bearer relay token.
func ValidateApplicationTransferRelayToken(token string) error {
	if len(token) < 16 || len(token) > 512 || strings.TrimSpace(token) != token || strings.ContainsAny(token, " \t\r\n\x00") {
		return fmt.Errorf("the transfer relay token is invalid")
	}
	return nil
}

// ValidateApplicationTransferFields admits the typed request only on its
// operation and the command fields the operation may carry.
func ValidateApplicationTransferFields(c *agentpb.StackKitCommand) error {
	if c == nil {
		return fmt.Errorf("application transfer command is required")
	}
	if c.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER {
		if len(c.ApplicationTransferJson) != 0 {
			return fmt.Errorf("application transfer request belongs only to its typed operation")
		}
		return nil
	}
	if c.StackkitInstanceId == "" || c.SpecPath == "" || len(c.CandidateSpecJson) != 0 || len(c.InventoryJson) != 0 || c.DryRun || c.Offline || c.TargetRelease != "" || c.ExpectedPlanHash != "" {
		return fmt.Errorf("application transfer runs on its exact instance without generic candidate, Inventory or plan inputs")
	}
	request, err := DecodeApplicationTransferRequest(c.ApplicationTransferJson)
	if err != nil {
		return err
	}
	if request.Mutating() != c.OwnerApproved {
		return fmt.Errorf("application transfer step %s requires Owner approval exactly when it changes the node", request.Step)
	}
	capability := len(c.AdvancedCapability) != 0
	if len(c.AdvancedCapability) > MaxAdvancedCapabilityBytes {
		return fmt.Errorf("application transfer capability exceeds %d bytes", MaxAdvancedCapabilityBytes)
	}
	switch {
	case request.CapabilityStep() != "" && !capability:
		return fmt.Errorf("application transfer step %s requires its receive capability", request.Step)
	case request.CapabilityStep() == "" && !request.RetirementStep() && capability:
		return fmt.Errorf("application transfer step %s takes no capability", request.Step)
	}
	return nil
}

// ApplicationTransferEvidence is the normalized result of one step: the JSON
// document the pinned CLI produced (a signed admission, receipt or outcome,
// a transport report, an authored candidate or a denial naming the exact
// retirement scope it awaits).
type ApplicationTransferEvidence struct {
	Step     string          `json:"step"`
	Document json.RawMessage `json:"document,omitempty"`
	Error    string          `json:"error,omitempty"`
	// MemberKeyRequest is the key request the Cloud server wrote when it took
	// Home's admission in a relocate-finish or relocate-abort step. Home
	// certifies it for the plan the step ended in.
	MemberKeyRequest json.RawMessage `json:"memberKeyRequest,omitempty"`
}

// ParseApplicationTransferEvidence reads the Guard envelope of one step.
// A failed step still returns its document when the CLI wrote one.
func ParseApplicationTransferEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (ApplicationTransferEvidence, error) {
	var evidence ApplicationTransferEvidence
	if command == nil || result == nil || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER {
		return evidence, fmt.Errorf("application transfer evidence requires its command and result")
	}
	request, err := DecodeApplicationTransferRequest(command.ApplicationTransferJson)
	if err != nil {
		return evidence, err
	}
	var envelope struct {
		Command string                      `json:"command"`
		Data    ApplicationTransferEvidence `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil || envelope.Command != ResultCommandName(command.Operation) {
		return evidence, fmt.Errorf("application transfer result envelope is invalid")
	}
	evidence = envelope.Data
	if evidence.Step != request.Step {
		return evidence, fmt.Errorf("application transfer result names another step")
	}
	if len(evidence.Document) != 0 && !json.Valid(evidence.Document) {
		return evidence, fmt.Errorf("application transfer document is not JSON")
	}
	if result.Success && len(evidence.Document) == 0 {
		return evidence, fmt.Errorf("application transfer step %s returned no document", request.Step)
	}
	if result.Success && len(request.MemberAdmission) != 0 && (len(evidence.MemberKeyRequest) == 0 || !json.Valid(evidence.MemberKeyRequest)) {
		return evidence, fmt.Errorf("application transfer step %s returned no key request for the plan it ended in", request.Step)
	}
	return evidence, nil
}
