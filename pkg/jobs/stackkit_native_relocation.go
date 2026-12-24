package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Workload relocation engines. The Coolify engine moves PaaS projects with
// `stackkit relocate`; the native engine moves an installed use case or
// individual applications with the StackKits application transfer.
const (
	RelocationEngineCoolify = "coolify"
	RelocationEngineNative  = "native"
)

// TransferConfigurationOperation is the source-side Advanced catalog entry
// that projects a selection's portable public configuration. A pinned release
// must list it, in addition to the receive operation, before a native move
// dispatches anything.
const TransferConfigurationOperation = "application-transfer.configuration"

// TransferReceiveIssuer issues the application-transfer.receive capability of
// one receiving step: the exact receiving desired intent and the one source
// Owner of the move. The installation's Advanced issuer provides it through the
// pinned StackKits contract that carries the receive scope.
type TransferReceiveIssuer interface {
	IssueTransferReceive(ctx context.Context, request advancedissuer.Request, scope wire.TransferReceive) (advancedissuer.Capability, error)
}

// TransferRelaySlot is one ciphertext relay slot of a native application
// transfer between nodes that cannot reach each other directly.
type TransferRelaySlot struct {
	// SlotID names a presigned relay slot to its relay.
	SlotID string
	// TransferID and ArchiveSHA256 name an in-process relay slot.
	TransferID    string
	ArchiveSHA256 string
	UploadURL     string
	DownloadURL   string
	// UploadToken and DownloadToken are the in-process relay's bearer
	// capabilities; a presigned slot has none.
	UploadToken   string
	DownloadToken string
	// Presigned marks URLs that carry their own authorization (SigV4 query).
	Presigned bool
	// MaxBytes is the largest archive a presigned slot carries.
	MaxBytes  int64
	ExpiresAt time.Time
}

// TransferRelay stages opaque age-encrypted transfer archives when source and
// destination cannot reach each other directly over TCP.
type TransferRelay interface {
	BaseURL() string
	// Presigned reports a relay that mints its slot without the archive
	// digest, so the move mints it before the source stops.
	Presigned() bool
	AllocateSlot(transferID, archiveSHA256 string, ttl time.Duration, maxBytes int64) (TransferRelaySlot, error)
	ReleaseSlot(slot TransferRelaySlot)
}

// Presigned relay windows. The upload runs to completion first; the download
// starts only after it succeeded, so no Guard ever sits in a long copy command
// while the other side of the same move has to stop or resume. Each command
// budget fits stackkitcommand.MaxCommandTimeout, which every transport and
// every Guard enforces. A presigned slot lives from just before the export
// until the download budget ends. The in-process bearer-token relay keeps
// stackKitRelocationTransferTimeout and its concurrent copy.
const (
	presignedPushBudget  = stackkitcommand.MaxCommandTimeout
	presignedFetchBudget = stackkitcommand.ApplicationTransferPresignedFetchWait + stackkitcommand.ApplicationTransferFetchBodyAllowance + 5*time.Minute
	// RelaySlotTTL covers the export, the upload and the download budgets
	// inside the Gateway's longest slot lifetime: 12 + 120 + 95 + 10 = 237 min.
	RelaySlotTTL = stackKitRelocationTransferTimeout + presignedPushBudget + presignedFetchBudget + 10*time.Minute
	// gatewayRelayMaxSlotTTL is the longest presigned URL lifetime the
	// Gateway mints (TRANSFER_RELAY_MAX_TTL_SECONDS).
	gatewayRelayMaxSlotTTL = 4 * time.Hour
)

// The CLI ends the upload and the download before the Guard's command timeout
// does, both budgets fit the command cap every Guard admits, and the slot is
// minted inside the Gateway's longest URL lifetime.
const (
	_ = uint64(presignedPushBudget - stackkitcommand.ApplicationTransferPresignedPushTTL - 5*time.Minute)
	_ = uint64(presignedFetchBudget - stackkitcommand.ApplicationTransferPresignedFetchWait - stackkitcommand.ApplicationTransferFetchBodyAllowance - 5*time.Minute)
	_ = uint64(stackkitcommand.MaxCommandTimeout - presignedPushBudget)
	_ = uint64(stackkitcommand.MaxCommandTimeout - presignedFetchBudget)
	_ = uint64(gatewayRelayMaxSlotTTL - RelaySlotTTL)
)

// relayCopyBudget is the command budget of one presigned relay copy step. A
// copy step only moves ciphertext the export already sealed. Its command
// authority admits the start (a terminal report whose effect began inside the
// window is accepted, guardbinding.AcceptRevision), and this budget, sent to
// the Guard as the command timeout, bounds the run on both sides. Every other
// transfer step, the in-process relay's included, keeps
// stackKitRelocationTransferTimeout inside the authority window.
func relayCopyBudget(command *agentpb.StackKitCommand) time.Duration {
	if command.GetOperation() != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER {
		return 0
	}
	request, err := stackkitcommand.DecodeApplicationTransferRequest(command.ApplicationTransferJson)
	if err != nil || !request.PresignedRelay {
		return 0
	}
	switch request.Step {
	case stackkitcommand.TransferStepPush:
		return presignedPushBudget
	case stackkitcommand.TransferStepFetch:
		return presignedFetchBudget
	default:
		return 0
	}
}

// transferArchiveUpperBound bounds the encrypted archive from the signed export
// manifest: the uncompressed archived bytes, one tar header and padding per
// entry, the manifest and runbook members, and gzip and age framing (below
// 0.1 %). The manifest names no compressed size, so a compressible export can
// be refused although its archive would fit.
func transferArchiveUpperBound(entryBytes []int64) int64 {
	var plain int64
	for _, n := range entryBytes {
		if n > 0 {
			plain += n
		}
	}
	plain += int64(len(entryBytes)+3)*1024 + 32<<20
	return plain + plain/1024 + 1<<20
}

// IsDirectlyRoutablePublicIP reports whether raw is a globally routable public
// IP another node can dial directly: node-to-node TCP:8124 transfer and the
// Modern Homelab inter-site link. The predicate lives with the inter-site
// link step table (stackkitcommand.DirectlyRoutablePublicIP); it trims
// whitespace, judges an IPv4-mapped IPv6 address as the IPv4 address it
// carries and never admits a zoned address.
func IsDirectlyRoutablePublicIP(raw string) bool {
	return stackkitcommand.DirectlyRoutablePublicIP(raw)
}

// ServerPublicIPv4 returns the first globally routable public IPv4 of a
// server runtime record: the lease addresses (runtime_public_ip,
// node_public_ip, public_ip) in that order, then the Guard-observed host
// public_ip, then host public_ips in order. Anything else, IPv6 included,
// is skipped; no candidate is false. It is an early filter only: on a
// self-enrolled server the address is what the server reports about itself,
// not proof of reachability, so the link slices must prove connectivity
// before they use it as a peer endpoint.
func ServerPublicIPv4(metadata map[string]any) (netip.Addr, bool) {
	lease := stringMapFromAny(metadata)
	candidates := []string{lease[metadataKeyRuntimePublicIP], lease["node_public_ip"], lease["public_ip"]}
	if host, ok := metadata["host"].(map[string]any); ok {
		if raw, ok := host["public_ip"].(string); ok {
			candidates = append(candidates, raw)
		}
		switch observed := host["public_ips"].(type) {
		case []any:
			for _, raw := range observed {
				if text, ok := raw.(string); ok {
					candidates = append(candidates, text)
				}
			}
		case []string:
			candidates = append(candidates, observed...)
		}
	}
	for _, candidate := range candidates {
		ip, err := netip.ParseAddr(strings.TrimSpace(candidate))
		if err != nil || ip.Zone() != "" {
			continue
		}
		ip = ip.Unmap()
		if ip.Is4() && IsDirectlyRoutablePublicIP(ip.String()) {
			return ip, true
		}
	}
	return netip.Addr{}, false
}

func isLoopbackRelayURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(parsed.Scheme, "http") {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// NativeMoveCommandChannelReasonCode is the reason a native move is refused
// before anything changes when the installation's StackKits command channel
// cannot carry the move protocol (homelab/docs/APPLICATION-MOVE-UNWIND.md,
// section 5.3): today the mTLS gRPC channel of a self-hosted installation.
const NativeMoveCommandChannelReasonCode = "command_channel_unfenced"

// ErrNativeMoveCommandChannelUnfenced refuses a native move on a command
// channel without the execution fence and the durable command reads.
var ErrNativeMoveCommandChannelUnfenced = errors.New("native application moves need a StackKits command channel that enforces the execution fence and keeps durable command records")

// NativeMoveCommandChannelSupported reports whether sender carries the move
// protocol: it enforces an execution fence bound to the context (section 6)
// and reads back, withdraws and lists its durable commands (section 7).
func NativeMoveCommandChannelSupported(sender StackKitCommandSender) bool {
	fenced, ok := sender.(agentcontrol.FencedSender)
	if !ok || !fenced.EnforcesExecutionFence() {
		return false
	}
	_, ok = sender.(unwindCommandStore)
	return ok
}

// Transports of a native move as the transferring checkpoint records them
// (section 5.1); the unwind's attempt deadline counts their budgets.
const (
	relocationTransportPresigned = "presigned"
	relocationTransportDirect    = "direct"
	relocationTransportInProcess = "in_process"
)

// Causes of an interrupted run (section 5.2) as the move records them in
// result.workload_relocation.interruption.
const (
	relocationInterruptedShutdown         = "shutdown"
	relocationInterruptedCancelled        = "cancelled"
	relocationInterruptedCheckpointFailed = "checkpoint_failed"
)

// Move outcome states a refused or self-unwound move ends in; neither leaves
// the source stack changed.
const (
	RelocationStatePreflightFailed = "preflight_failed"
	RelocationStateAborted         = "aborted"
	RelocationStateMoved           = "moved"
)

// unwindJobIDField is unwind.job_id, the job that owns the current attempt.
const unwindJobIDField = "job_id"

// inRunUnwindWindow is epoch 0's attempt deadline (section 5.3): a direct
// serve or an in-process push still running ends within its share window.
const inRunUnwindWindow = 30 * time.Minute

// errTransferStepUnanswered marks a step whose node answer never arrived: its
// effect is unknown and the step is never repeated.
var errTransferStepUnanswered = errors.New("the node's answer to the transfer step did not arrive")

// nativeRelocation carries one native move through its steps.
type nativeRelocation struct {
	cfg     StackKitLifecycleConfig
	job     *Job
	q       *Queue
	req     WorkloadRelocationRequest
	release stackkitrelease.Release
	receive TransferReceiveIssuer
	// modern is a move inside one Modern Homelab; nil for every move between
	// two deployments.
	modern  *modernRelocation
	outcome map[string]interface{}
	summary map[string]interface{}
	clock   unwindClock
	// keepSlot skips the deferred relay slot release (section 5.3): on a
	// fence, a shutdown, a cancellation and an epoch 0 that ends retryable.
	keepSlot bool
	// fenced marks a run that lost its execution: it writes nothing more.
	fenced bool
	// send replaces the typed dispatch (tests only).
	send func(ctx context.Context, name string, node WorkloadRelocationNode, request stackkitcommand.ApplicationTransferRequest, capability []byte) (json.RawMessage, error)
}

func validateApplicationTransferStepRequest(req *StackKitLifecycleRequest) error {
	if req.DryRun || req.Offline || len(req.CandidateSpecJSON) != 0 || len(req.InventoryJSON) != 0 || req.ExpectedSpecHash != "" {
		return fmt.Errorf("application transfer takes no dry run, offline mode, candidate, Inventory or spec hash")
	}
	request, err := stackkitcommand.DecodeApplicationTransferRequest(req.ApplicationTransferJSON)
	if err != nil {
		return err
	}
	if request.Mutating() != req.OwnerApproved {
		return fmt.Errorf("application transfer step %s requires Owner approval exactly when it changes the node", request.Step)
	}
	return nil
}

// transferStep is the lifecycle request of one native transfer step on node.
func (req WorkloadRelocationRequest) transferStep(node WorkloadRelocationNode, request stackkitcommand.ApplicationTransferRequest, capability []byte) (StackKitLifecycleRequest, error) {
	encoded, err := request.Encode()
	if err != nil {
		return StackKitLifecycleRequest{}, err
	}
	step := req.step(node, stackKitStepApplicationTransfer)
	step.OwnerApproved = request.Mutating()
	step.ApplicationTransferJSON, step.ApplicationTransferCapability = encoded, capability
	return step, nil
}

// dispatch runs one step and returns its document. A failed step still
// returns the document the CLI wrote (for example the scope a retirement
// awaits) together with the error.
func (m *nativeRelocation) dispatch(ctx context.Context, name string, node WorkloadRelocationNode, request stackkitcommand.ApplicationTransferRequest, capability []byte) (json.RawMessage, error) {
	request.APIVersion = stackkitcommand.ApplicationTransferRequestVersion
	if m.send != nil {
		return m.send(ctx, name, node, request, capability)
	}
	step, err := m.req.transferStep(node, request, capability)
	if err != nil {
		return nil, err
	}
	var command *agentpb.StackKitCommand
	result, commandID, dispatchErr := dispatchTypedStackKitOperation(ctx, m.cfg.Sender, m.job.ID+"-"+name, step, m.release, func(c *agentpb.StackKitCommand) { command = c })
	if result == nil || command == nil {
		return nil, errors.Join(errTransferStepUnanswered, dispatchErr)
	}
	evidence, parseErr := stackkitcommand.ParseApplicationTransferEvidence(command, result)
	if parseErr != nil {
		return nil, &typedStackKitOperationError{Operation: stackKitStepApplicationTransfer + "." + request.Step, CommandID: commandID, Err: errors.Join(dispatchErr, parseErr)}
	}
	if m.modern != nil && len(evidence.MemberKeyRequest) != 0 {
		m.modern.keyRequest = evidence.MemberKeyRequest
	}
	if dispatchErr != nil {
		return evidence.Document, &typedStackKitOperationError{Operation: stackKitStepApplicationTransfer + "." + request.Step, CommandID: commandID, Err: dispatchErr}
	}
	return evidence.Document, nil
}

func (m *nativeRelocation) checkpoint(ctx context.Context) error {
	if m.job.Snapshot().PersistenceSuppressed {
		detachLostExecution(m.q, m.job)
		return ErrExecutionSnapshotFenced
	}
	m.job.replaceResult(m.summary)
	syncer := m.q.executionSnapshotSyncer()
	if syncer == nil {
		return fmt.Errorf("durable relocation checkpoint is unavailable")
	}
	err := syncer(ctx, m.job.Snapshot())
	detachIfLost(m.q, m.job, err)
	return err
}

func (m *nativeRelocation) finish(err error, configuration bool) error {
	if m.fenced || (err != nil && lostExecution(err, m.job)) {
		// Cause 1, on every path of the move: a job that lost its execution
		// writes and releases nothing.
		m.fenced, m.keepSlot = true, true
		detachLostExecution(m.q, m.job)
		return NewPermanentError(err)
	}
	m.summary["success"] = err == nil
	m.job.replaceResult(m.summary)
	if err == nil {
		return nil
	}
	if configuration {
		return NewConfigError(err)
	}
	return NewPermanentError(err)
}

// issueReceive mints the receive capability of one step on the destination.
func (m *nativeRelocation) issueReceive(ctx context.Context, step, candidateSpecHash string) ([]byte, error) {
	dest, sourceOwner := m.req.Destination, m.req.Source.OwnerRef
	if m.modern != nil {
		// Only Home takes a capability, and it names Home's own Owner as the
		// source: the Cloud server has none.
		dest, sourceOwner = m.modern.home, m.modern.home.OwnerRef
	}
	capability, err := m.receive.IssueTransferReceive(ctx, advancedissuer.Request{
		TenantID: m.req.TenantID, DeploymentID: dest.StackID, StackID: dest.StackKitInstanceID, OwnerRef: dest.OwnerRef,
		Operations: []string{wire.OperationApplicationTransferReceive}, TTL: time.Duration(wire.TransferReceiveMaxLifetimeSeconds) * time.Second,
	}, wire.TransferReceive{CandidateSpecHash: candidateSpecHash, SourceOwnerRef: sourceOwner, Step: step})
	if err != nil {
		return nil, &AdvancedPrerequisiteError{Prerequisite: "the application-transfer.receive capability", Err: err}
	}
	return capability.Raw, nil
}

// issueRetirement mints the retire capability for the exact scope a node
// reported, after Core checked every field it can reconstruct itself.
func (m *nativeRelocation) issueRetirement(ctx context.Context, node WorkloadRelocationNode, scope wire.TransferRetirement) ([]byte, error) {
	if m.cfg.AdvancedIssuer == nil {
		return nil, advancedissuer.ErrUnavailable
	}
	capability, err := m.cfg.AdvancedIssuer.Issue(ctx, advancedissuer.Request{
		TransferRetirement: &scope, TenantID: m.req.TenantID, DeploymentID: node.StackID, StackID: node.StackKitInstanceID, OwnerRef: node.OwnerRef,
		Operations: []string{wire.OperationApplicationTransferRetire}, TTL: 15 * time.Minute,
	})
	if err != nil {
		return nil, err
	}
	return capability.Raw, nil
}

// transferDocuments are the signed documents a native move carries.
type transferDocuments struct {
	admission  json.RawMessage
	receipt    json.RawMessage
	outcome    json.RawMessage
	plan       string // receiving plan hash the destination admitted
	workloads  []string
	nonce      string
	destFP     string
	sourceFP   string
	transferID string
	archive    string
	operation  string
	// entryBytes are the archived member sizes the signed export manifest
	// names; they bound a presigned upload.
	entryBytes []int64
	// portableConfiguration is the source projection the receiving candidate
	// was authored from; its digest binds the destination admission and the
	// activated outcome.
	portableConfiguration       map[string]stackkitcommand.ApplicationTransferWorkloadConfiguration
	portableConfigurationDigest string
}

func runNativeWorkloadRelocation(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req WorkloadRelocationRequest, release stackkitrelease.Release) error {
	req.TransferID = job.ID
	m := &nativeRelocation{cfg: cfg, job: job, q: q, req: req, release: release, clock: systemUnwindClock{}}
	m.outcome = map[string]interface{}{
		"engine": RelocationEngineNative, "use_case": req.UseCase, "workloads": req.Workloads,
		"source_stack_id": req.Source.StackID, "destination_stack_id": req.Destination.StackID,
		"source_agent_id": req.Source.AgentID, "destination_agent_id": req.Destination.AgentID,
		"release_version": release.Receipt().Version, "release_archive_sha256": release.Receipt().ArchiveSHA256,
	}
	m.summary = map[string]interface{}{
		"schema_version": "homelab.workload-relocation-result/v1", WorkloadRelocationResultField: m.outcome,
		"relocation_request_sha256": job.Snapshot().Result["relocation_request_sha256"],
	}
	// A native move needs a sender that fences its commands to this execution
	// and keeps durable command records for the unwind (section 5.3); a
	// channel without them is refused before anything is sent.
	if !NativeMoveCommandChannelSupported(cfg.Sender) {
		m.outcome["reason_code"], m.outcome["state"] = NativeMoveCommandChannelReasonCode, RelocationStatePreflightFailed
		return m.finish(ErrNativeMoveCommandChannelUnfenced, true)
	}
	// Every send of the move, epoch 0's included, detaches the job the
	// moment the Hub reports the fence.
	cfg.Sender = newExecutionLossSender(cfg.Sender, job, q)
	m.cfg = cfg
	// The pinned release must list the configuration projection and this
	// installation must issue the receive grant; otherwise nothing is dispatched.
	operation := TransferConfigurationOperation
	catalog, err := release.AdvancedOperations()
	if err == nil {
		if err = catalog.Dispatchable(TransferConfigurationOperation); err == nil {
			operation = wire.OperationApplicationTransferReceive
			err = catalog.Dispatchable(operation)
		}
	}
	if err != nil {
		m.outcome["reason_code"], m.outcome["state"] = "stackkits_release_too_old", "preflight_failed"
		return m.finish(&AdvancedOperationUnavailableError{Operation: operation, Err: err}, true)
	}
	if err := m.prepareModernRelocation(catalog); err != nil {
		m.outcome["reason_code"], m.outcome["state"] = "stackkits_release_too_old", "preflight_failed"
		return m.finish(err, true)
	}
	receive, ok := cfg.AdvancedIssuer.(TransferReceiveIssuer)
	if !ok || cfg.AdvancedIssuer == nil {
		m.outcome["reason_code"], m.outcome["state"] = "advanced_prerequisite_missing", "preflight_failed"
		return m.finish(&AdvancedPrerequisiteError{Prerequisite: "the application-transfer.receive issuer", Err: advancedissuer.ErrUnavailable}, true)
	}
	m.receive = receive

	directTransferOK := IsDirectlyRoutablePublicIP(req.SourceAddress) && IsDirectlyRoutablePublicIP(req.DestinationAddress)
	relayTransferOK := cfg.TransferRelay != nil && strings.TrimSpace(cfg.TransferRelay.BaseURL()) != ""
	if !directTransferOK && !relayTransferOK {
		m.outcome["reason_code"], m.outcome["state"] = "transfer_transport_unavailable", "preflight_failed"
		return m.finish(fmt.Errorf("neither direct node-to-node public IP reachability nor the encrypted transfer relay is available"), true)
	}
	// A presigned relay needs Guards that pass no bearer token: the first
	// step on each node carries the marker, so the dispatch refuses an older
	// Guard before anything changes.
	presignedRelay := !directTransferOK && cfg.TransferRelay.Presigned()
	transport := relocationTransportInProcess
	switch {
	case directTransferOK:
		transport = relocationTransportDirect
	case presignedRelay:
		transport = relocationTransportPresigned
	}
	// Invariant B (section 6): every command of this move is enqueued only
	// while this job holds its execution.
	ctx = agentcontrol.WithExecutionFence(ctx, agentcontrol.ExecutionFence{TenantID: req.TenantID, JobID: job.ID, OwnerID: controlplane.ProcessExecutionOwnerID()})

	// 1. The source projects its selected applications' portable public
	// configuration: public settings and effective module profiles only. Secret
	// material moves solely inside the existing sealed archive custody.
	job.setStep("stackkit_transfer_configuration")
	q.UpdateProgress(job.ID, 5, "Reading the settings of the applications to move")
	exported, err := m.dispatch(ctx, "configuration", req.Source, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepConfiguration, UseCase: req.UseCase, Workloads: req.Workloads, PresignedRelay: presignedRelay}, nil)
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(err, false)
	}
	configuration, err := stackkitcommand.DecodeApplicationTransferConfiguration(exported)
	if err == nil && len(req.Workloads) != 0 && !sameWorkloads(configuration.Workloads, req.Workloads) {
		err = fmt.Errorf("the source portable configuration names other applications than the selection")
	}
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(err, false)
	}
	m.outcome["portable_configuration_digest"], m.outcome["configured_workloads"] = configuration.PortableConfigurationDigest, configuration.Workloads
	if err := m.checkpoint(ctx); err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(err, false)
	}

	// 2. The destination authors the receiving candidate from that
	// configuration (nothing changes). Inside one Modern Homelab Home authors
	// the same StackSpec with the new placement instead.
	job.setStep("stackkit_transfer_candidate")
	q.UpdateProgress(job.ID, 10, "Preparing the destination server for the move")
	author := m.authorReceiving
	if m.modern != nil {
		author = m.authorRelocation
	}
	candidate, added, err := author(ctx, configuration, exported, presignedRelay)
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(err, false)
	}
	m.outcome["received_workloads"] = added

	// 3. The destination persists and generates the candidate under its admit
	// grant and issues the signed destination admission.
	docs := transferDocuments{operation: job.ID, portableConfiguration: configuration.Configuration, portableConfigurationDigest: configuration.PortableConfigurationDigest}
	job.setStep("stackkit_transfer_admit")
	var missing *AdvancedPrerequisiteError
	docs.admission, err = m.admitDestination(ctx, candidate, configuration.PortableConfigurationDigest)
	if errors.As(err, &missing) {
		m.outcome["state"], m.outcome["reason_code"] = "preflight_failed", "advanced_prerequisite_missing"
		return m.finish(err, true)
	}
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(err, m.withdraw(ctx, "")), false)
	}
	var admission struct {
		APIVersion  string `json:"apiVersion"`
		Destination struct {
			OwnerRef                    string `json:"ownerRef"`
			SigningFingerprint          string `json:"signingFingerprint"`
			StackID                     string `json:"stackId"`
			NodeRef                     string `json:"nodeRef"`
			PlanHash                    string `json:"planHash"`
			Nonce                       string `json:"nonce"`
			PortableConfigurationDigest string `json:"portableConfigurationDigest"`
		} `json:"destination"`
	}
	if json.Unmarshal(docs.admission, &admission) != nil || admission.APIVersion != "stackkit.application-transfer-destination/v1" ||
		admission.Destination.OwnerRef != req.Destination.OwnerRef || admission.Destination.StackID != req.Destination.StackKitInstanceID ||
		admission.Destination.NodeRef != req.Destination.NodeRef || admission.Destination.PortableConfigurationDigest != configuration.PortableConfigurationDigest {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(fmt.Errorf("the destination admission differs from the admitted destination custody"), m.withdraw(ctx, admission.Destination.Nonce)), false)
	}
	docs.plan, docs.nonce, docs.destFP = admission.Destination.PlanHash, admission.Destination.Nonce, admission.Destination.SigningFingerprint
	m.outcome["destination_plan_hash"], m.outcome["admission_nonce"], m.outcome["destination_fingerprint"] = docs.plan, docs.nonce, docs.destFP
	if err := m.checkpoint(ctx); err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(err, m.withdraw(ctx, docs.nonce)), false)
	}

	// 3. The source exports the selection to the admitted destination and
	// holds it (migrate): from here on the source stays stopped with its data
	// retained until the destination outcome is verified.
	sourcePlan, err := planStackKitLifecycleApply(ctx, cfg.Sender, job.ID+"-source", req.step(req.Source, StackKitLifecyclePlan), release)
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(err, m.withdraw(ctx, docs.nonce)), false)
	}
	// A presigned relay slot is minted while the source still runs: a relay
	// that cannot carry the move refuses here, never after the stop.
	var slot TransferRelaySlot
	if presignedRelay {
		if err = ctx.Err(); err != nil {
			m.outcome["state"] = "preflight_failed"
			return m.finish(errors.Join(err, m.withdraw(ctx, docs.nonce)), false)
		}
		slot, err = cfg.TransferRelay.AllocateSlot(job.ID, "", RelaySlotTTL, 0)
		if err == nil && (!slot.Presigned || slot.MaxBytes <= 0 || slot.UploadURL == "" || slot.DownloadURL == "") {
			err = fmt.Errorf("the relay answered an incomplete slot")
		}
		if err != nil {
			m.outcome["state"], m.outcome["reason_code"] = "preflight_failed", "transfer_relay_unavailable"
			return m.finish(errors.Join(fmt.Errorf("the encrypted transfer relay cannot take this move; nothing was stopped: %w", err), m.withdraw(ctx, docs.nonce)), false)
		}
		defer m.releaseSlot(slot)
		m.outcome["relay_max_bytes"], m.outcome["relay_slot_id"] = slot.MaxBytes, slot.SlotID
	}
	job.setStep("stackkit_transfer_export")
	q.UpdateProgress(job.ID, 30, "Stopping and exporting the applications on the source server")
	export := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepExport, UseCase: req.UseCase, Workloads: req.Workloads, OperationID: docs.operation,
		DestinationAdmission: docs.admission, DestinationOwner: req.Destination.OwnerRef, DestinationFingerprint: docs.destFP, ExpectedPlanHash: sourcePlan}
	m.outcome["state"], m.outcome["unwind_protocol"] = "exporting", 1
	if err := m.checkpoint(ctx); err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(err, m.withdraw(ctx, docs.nonce)), false)
	}
	docs.receipt, err = m.dispatch(ctx, "export", req.Source, export, nil)
	if err != nil {
		// An export may have held the source before it failed. The source
		// keeps its data; its existing journal answers a later readback.
		m.outcome["state"], m.outcome["source_retained"] = "source_verification_required", true
		return m.finish(errors.Join(fmt.Errorf("the source export did not complete; the source keeps its data: %w", err), m.withdraw(ctx, docs.nonce)), false)
	}
	if err := docs.readReceipt(req.Source.OwnerRef); err != nil {
		m.outcome["state"], m.outcome["source_retained"] = "source_verification_required", true
		return m.finish(err, false)
	}
	// The receipt is durable before anything else is sent (section 5.1):
	// from here on a failure is unwound from the move row.
	m.outcome["transfer_id"], m.outcome["archive_sha256"], m.outcome["state"] = docs.transferID, docs.archive, "transferring"
	m.outcome["source_receipt"] = string(docs.receipt)
	m.outcome["source_retained"], m.outcome["source_state"] = true, "held"
	m.outcome["transferring_at"], m.outcome["transport"] = m.clock.Now().UTC().Format(time.RFC3339), transport
	if err := m.checkpoint(ctx); err != nil {
		return m.transferringCommitFailed(err)
	}
	// The destination must receive exactly the applications the source
	// exported; otherwise the move stops before any data leaves the source.
	if !sameWorkloads(added, docs.workloads) {
		return m.finish(m.unwindInRun(ctx, fmt.Errorf("the destination adds other applications than the source exported")), false)
	}

	// 4. Transfer ciphertext: use direct TCP:8124 when both nodes have directly
	// routable public IPs; otherwise use the single-use HTTPS ciphertext relay.
	job.setStep("stackkit_transfer_copy")
	q.UpdateProgress(job.ID, 45, "Copying the encrypted data to the destination server")
	if !directTransferOK {
		m.outcome["transfer_transport"] = "relay"
		if !presignedRelay {
			var slotErr error
			slot, slotErr = cfg.TransferRelay.AllocateSlot(job.ID, docs.archive, 30*time.Minute, 0)
			if slotErr != nil {
				return m.finish(m.unwindInRun(ctx, fmt.Errorf("allocate encrypted transfer relay slot: %w", slotErr)), false)
			}
			defer m.releaseSlot(slot)
		}
	}
	if err = m.copyPhase(ctx, docs, directTransferOK, slot); err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}

	// 5. The destination adopts the transferred credentials before its first
	// Apply, applies its admitted plan, then imports and reads back the data.
	job.setStep("stackkit_transfer_prepare")
	q.UpdateProgress(job.ID, 60, "Preparing the applications on the destination server")
	received := m.receivedRequest(docs)
	capability, err := m.receiveGrant(ctx, "prepare", candidate.SpecHash)
	if err == nil {
		received.Step = stackkitcommand.TransferStepPrepare
		_, err = m.dispatch(ctx, "prepare", req.Destination, received, capability)
	}
	if err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	job.setStep("stackkit_transfer_apply")
	q.UpdateProgress(job.ID, 70, "Starting the applications on the destination server")
	if err = m.applyNode(ctx, unwindSideDestination, req.Destination, docs.plan); err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	job.setStep("stackkit_transfer_import")
	q.UpdateProgress(job.ID, 80, "Moving the data into the destination applications")
	if capability, err = m.receiveGrant(ctx, "import", candidate.SpecHash); err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	// The import is never repeated. Its dispatch is durable first, so an
	// unwind that finds the destination's journal open knows the import may
	// hold it (section 7.3).
	m.outcome["import_dispatched"] = true
	if err = m.checkpoint(ctx); err != nil {
		delete(m.outcome, "import_dispatched")
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	received.Step = stackkitcommand.TransferStepImport
	docs.outcome, err = m.dispatch(ctx, "import", req.Destination, received, capability)
	if err != nil {
		// Unanswered or refused, the import may have committed: the abort is
		// the safe probe and refuses a committed destination.
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	readback, err := docs.verifyOutcome("activated")
	if err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	m.outcome["destination_readback"] = readback
	m.outcome["destination_outcome"] = string(docs.outcome)
	m.outcome["state"] = "destination_verified"
	if err := m.checkpoint(ctx); err != nil {
		return m.finish(err, false)
	}

	// Inside one Modern Homelab the saved setup follows the application now:
	// it runs on the destination whatever the source still has to do.
	recordErr := m.recordPlacement(ctx)

	// 6. Only now is the source retired: its selection leaves the desired
	// intent, it stays stopped and its data is retained.
	job.setStep("stackkit_transfer_finish")
	q.UpdateProgress(job.ID, 90, "Retiring the applications on the source server; their data is kept")
	finished, err := m.retireSource(ctx, docs)
	if err != nil {
		m.outcome["state"] = "moved_source_retirement_pending"
		return m.finish(errors.Join(fmt.Errorf("the applications run on the destination; the source stays stopped with its data until it is retired: %w", err), recordErr), false)
	}
	var source struct {
		SourceState string `json:"sourceState"`
	}
	_ = json.Unmarshal(finished, &source)
	m.outcome["state"], m.outcome["source_state"] = "moved", source.SourceState
	if err := m.settlePlacement(ctx, recordErr); err != nil {
		return m.finish(err, false)
	}
	q.UpdateProgress(job.ID, 100, "The applications run on the destination server")
	return m.finish(nil, false)
}

// receivingCandidate is the StackSpec the destination receives the
// applications under and the one it replaces.
type receivingCandidate struct {
	SpecHash         string
	PreviousSpecHash string
	Spec             json.RawMessage
}

// authorReceiving has the destination of a move between two deployments
// author its own StackSpec with the applications added.
func (m *nativeRelocation) authorReceiving(ctx context.Context, configuration stackkitcommand.ApplicationTransferConfiguration, exported json.RawMessage, presignedRelay bool) (receivingCandidate, []string, error) {
	req := m.req
	refuse := func(err error) (receivingCandidate, []string, error) { return receivingCandidate{}, nil, err }
	request := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepCandidate, PortableConfiguration: exported, PresignedRelay: presignedRelay}
	if req.UseCase != "" {
		request.UseCase = req.UseCase
	} else {
		request.Workloads = req.Workloads
	}
	authored, err := m.dispatch(ctx, "candidate", req.Destination, request, nil)
	if err != nil {
		return refuse(err)
	}
	var candidate struct {
		APIVersion       string          `json:"apiVersion"`
		SpecHash         string          `json:"specHash"`
		PreviousSpecHash string          `json:"previousSpecHash"`
		Outcome          string          `json:"outcome"`
		RuntimeApplied   bool            `json:"runtimeApplied"`
		PreviousSpec     json.RawMessage `json:"previousCanonicalSpec"`
		CandidateSpec    json.RawMessage `json:"candidate_spec"`
	}
	if json.Unmarshal(authored, &candidate) != nil || candidate.APIVersion != "stackkit.intent-change/v1" || candidate.Outcome != "candidate" || candidate.RuntimeApplied ||
		!strings.HasPrefix(candidate.SpecHash, "sha256:") || !strings.HasPrefix(candidate.PreviousSpecHash, "sha256:") || len(candidate.CandidateSpec) == 0 {
		return refuse(fmt.Errorf("the destination did not author a receiving candidate"))
	}
	added, err := addedTransferWorkloads(candidate.PreviousSpec, candidate.CandidateSpec)
	if err == nil && len(req.Workloads) != 0 && !sameWorkloads(added, req.Workloads) {
		err = fmt.Errorf("the application belongs to a use case with other applications; move the whole use case")
	}
	if err == nil && !sameWorkloads(added, configuration.Workloads) {
		err = fmt.Errorf("the receiving candidate adds other applications than the source portable configuration names")
	}
	if err != nil {
		return refuse(err)
	}
	return receivingCandidate{SpecHash: candidate.SpecHash, PreviousSpecHash: candidate.PreviousSpecHash, Spec: candidate.CandidateSpec}, added, nil
}

// admitDestination has the destination persist and generate the candidate
// and issue its signed admission. A managed destination does so under its
// admit grant.
func (m *nativeRelocation) admitDestination(ctx context.Context, candidate receivingCandidate, configurationDigest string) (json.RawMessage, error) {
	request := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepTarget, CandidateSpec: candidate.Spec, ExpectedSpecHash: candidate.PreviousSpecHash,
		SourceOwner: m.req.Source.OwnerRef, PortableConfigurationDigest: configurationDigest}
	if m.modern != nil {
		request.Step, request.Member = stackkitcommand.TransferStepRelocateTarget, m.modern.toCloud
		if m.modern.toCloud {
			if err := m.admitCloudCandidate(ctx, candidate); err != nil {
				return nil, err
			}
		}
	}
	capability, err := m.receiveGrant(ctx, "admit", candidate.SpecHash)
	if err != nil {
		return nil, err
	}
	return m.dispatch(ctx, "admit", m.req.Destination, request, capability)
}

// receiveGrant is the capability of one receiving step, or nil on the joined
// Cloud server of a Modern Homelab, which takes none.
func (m *nativeRelocation) receiveGrant(ctx context.Context, step, candidateSpecHash string) ([]byte, error) {
	if m.modern != nil && m.modern.toCloud {
		return nil, nil
	}
	return m.issueReceive(ctx, step, candidateSpecHash)
}

// applyNode applies the plan a node already generated, and only that plan.
func (m *nativeRelocation) applyNode(ctx context.Context, name string, node WorkloadRelocationNode, plan string) error {
	return relocationApply(ctx, m.cfg.Sender, m.job.ID+"-"+name, m.req, node, m.release, plan)
}

// retireSource ends the move on its source.
func (m *nativeRelocation) retireSource(ctx context.Context, docs transferDocuments) (json.RawMessage, error) {
	if m.modern != nil {
		return m.retireRelocated(ctx, docs)
	}
	return m.retire(ctx, m.req.Source, "finish", stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFinish, SourceReceipt: docs.receipt, TargetOutcome: docs.outcome, DestinationFingerprint: docs.destFP}, docs)
}

// receivedRequest is the common admission of the receiving steps.
func (m *nativeRelocation) receivedRequest(docs transferDocuments) stackkitcommand.ApplicationTransferRequest {
	return stackkitcommand.ApplicationTransferRequest{SourceReceipt: docs.receipt, SourceOwner: m.req.Source.OwnerRef, SourceFingerprint: docs.sourceFP,
		TransferID: docs.transferID, ArchiveSHA256: docs.archive, ExpectedPlanHash: docs.plan, Member: m.modern != nil && m.modern.toCloud}
}

// retire runs the source's finish step. A managed node first names the exact
// retirement scope it awaits; Core checks every field it can reconstruct,
// issues the retire capability for exactly that scope and runs the same step
// once more with it. The destination's abort is the unwind's (section 7).
func (m *nativeRelocation) retire(ctx context.Context, node WorkloadRelocationNode, name string, request stackkitcommand.ApplicationTransferRequest, docs transferDocuments) (json.RawMessage, error) {
	document, err := m.dispatch(ctx, name, node, request, nil)
	if err == nil {
		return document, nil
	}
	var denial struct {
		ReasonCode         string                   `json:"reasonCode"`
		Status             string                   `json:"status"`
		TransferRetirement *wire.TransferRetirement `json:"transferRetirement"`
	}
	if json.Unmarshal(document, &denial) != nil || denial.Status != "awaiting-capability" || denial.TransferRetirement == nil {
		return document, err
	}
	scope := *denial.TransferRetirement
	if scope.TransferID != docs.transferID || scope.Role != unwindSideSource || scope.OperationID != docs.receiptOperation() {
		return nil, fmt.Errorf("the node asked to retire another transfer")
	}
	if m.modern != nil && scope.CandidateSpecHash != m.modern.candidate.SpecHash {
		return nil, fmt.Errorf("the node asked to adopt another StackSpec than this move's")
	}
	digest := sha256.Sum256(docs.outcome)
	if scope.OutcomeDigest != "sha256:"+hex.EncodeToString(digest[:]) {
		return nil, fmt.Errorf("the source retirement names another destination outcome")
	}
	capability, err := m.issueRetirement(ctx, node, scope)
	if err != nil {
		return nil, err
	}
	return m.dispatch(ctx, name+"-granted", node, request, capability)
}

// releaseSlot is the deferred release of the move's relay slot. It is skipped
// when the run keeps the slot (section 5.3).
func (m *nativeRelocation) releaseSlot(slot TransferRelaySlot) {
	if !m.keepSlot {
		m.cfg.TransferRelay.ReleaseSlot(slot)
	}
}

// interruptedBy decides the first three causes of section 5.2 for a failure
// after the transferring commit. It returns false for a command's own
// failure in a live job (cause 4).
func (m *nativeRelocation) interruptedBy(err error) (string, bool) {
	switch {
	case errors.Is(err, agentcontrol.ErrExecutionFenced) || errors.Is(err, ErrExecutionSnapshotFenced) || m.job.Snapshot().PersistenceSuppressed:
		return "fence", true
	case m.q.ShuttingDown():
		return relocationInterruptedShutdown, true
	}
	if requested, _ := m.job.CancellationInfo(); requested {
		return relocationInterruptedCancelled, true
	}
	return "", false
}

// interrupt ends the run without an unwind ending. A fence writes and
// releases nothing; a shutdown or a cancellation records its cause and keeps
// the slot; a failed checkpoint records checkpoint_failed. Nothing is sent.
func (m *nativeRelocation) interrupt(cause string, err error) error {
	if cause == "fence" {
		m.fenced, m.keepSlot = true, true
		// Nothing of this process reaches the row again, its terminal state
		// least of all: the reclaim owns that write and the withdrawal of the
		// move's queued commands.
		detachLostExecution(m.q, m.job)
		return fmt.Errorf("the move lost its execution; nothing more was sent: %w", err)
	}
	if cause != relocationInterruptedCheckpointFailed {
		m.keepSlot = true
	}
	m.outcome["interruption"] = map[string]interface{}{"cause": cause, "step": m.job.Snapshot().Step}
	m.job.replaceResult(m.summary)
	return fmt.Errorf("the move was interrupted (%s); the source stays stopped with its data: %w", cause, err)
}

// transferringCommitFailed ends a move whose transferring checkpoint did not
// commit (section 5.3): no unwind, nothing sent.
func (m *nativeRelocation) transferringCommitFailed(err error) error {
	cause, interrupted := m.interruptedBy(err)
	if cause != "fence" {
		if interrupted {
			m.keepSlot = true
		}
		cause = relocationInterruptedCheckpointFailed
	}
	return m.finish(m.interrupt(cause, err), false)
}

// unwindInRun handles a failure after the transferring commit and before the
// destination is verified: a fence, a shutdown or a cancellation interrupts
// the run; a command's own failure runs epoch 0 of the unwind (section 5.3),
// which replaces the earlier in-run abort and sends only through records the
// move's checkpoint committed first.
func (m *nativeRelocation) unwindInRun(ctx context.Context, cause error) error {
	if interruption, interrupted := m.interruptedBy(cause); interrupted {
		return m.interrupt(interruption, cause)
	}
	commands, ok := m.cfg.Sender.(unwindCommandStore)
	if !ok {
		return fmt.Errorf("%w; the unwind cannot read its commands back, the source stays stopped with its data", cause)
	}
	now := m.clock.Now().UTC()
	deadline := now.Add(inRunUnwindWindow)
	m.outcome["unwind"] = map[string]interface{}{
		"epoch": 0, unwindJobIDField: m.job.ID, "first_attempt_at": now.Format(time.RFC3339), "attempt_deadline": deadline.Format(time.RFC3339),
	}
	m.q.UpdateProgress(m.job.ID, 90, "Stopping the move; the source keeps its data")
	// The move's deferred release governs its slot, so the attempt releases none.
	cfg := m.cfg
	cfg.TransferRelay = nil
	attempt := &unwindAttempt{cfg: cfg, commands: commands, clock: m.clock, req: m.req, release: m.release, moveID: m.job.ID, host: m.job.ID,
		deadline: deadline, outcome: m.outcome, touched: map[string]bool{"unwind": true}}
	attempt.commit = func(ctx context.Context, _ map[string]any) error { return m.checkpoint(ctx) }
	state, err := attempt.run(ctx)
	if err != nil {
		return m.interruptedUnwind(err, cause)
	}
	reason, _ := attempt.unwind()["reason_code"].(string)
	switch state {
	case unwindStateDone:
		return fmt.Errorf("%w; the move was stopped and the source runs again with its data", cause)
	case unwindStateRetryable:
		m.keepSlot = true
		return fmt.Errorf("%w; the destination stop or the source resume did not run yet (%s), the source stays stopped with its data", cause, reason)
	default:
		return fmt.Errorf("%w; the move could not be unwound (%s %s), the source stays stopped with its data", cause, state, reason)
	}
}

// interruptedUnwind ends an epoch 0 that stopped without an ending. Its
// records and a recorded stopped outcome stay; the move is
// source_resume_required once the destination's stop is recorded, otherwise
// transferring (section 5.3).
func (m *nativeRelocation) interruptedUnwind(err, cause error) error {
	interruption, interrupted := m.interruptedBy(err)
	if !interrupted {
		interruption = relocationInterruptedCheckpointFailed
	}
	if interruption != "fence" {
		// The move stays unwindable, so a later attempt needs the same slot
		// (5.3), whatever interrupted this one.
		m.keepSlot = true
		unwind, _ := m.outcome["unwind"].(map[string]interface{})
		state, inProgress := "transferring", unwindStateStopping
		if stopped, _ := m.outcome["destination_outcome"].(string); stopped != "" {
			state, inProgress = "source_resume_required", unwindStateResuming
		}
		m.outcome["state"] = state
		// An ending whose commit did not land is not the move's ending: its
		// state, reason, error and the resumed source state go with it.
		if current, _ := unwind["state"].(string); current != unwindStateStopping && current != unwindStateResuming && unwind != nil {
			unwind["state"] = inProgress
			delete(unwind, "reason_code")
			delete(unwind, "last_error")
			m.outcome["source_state"] = "held"
		}
	}
	return m.interrupt(interruption, errors.Join(cause, err))
}

// withdraw returns an unused destination admission and the intent it
// replaced. It never touches a consumed admission. A Cloud server that took
// Home's admission of the move's StackSpec returns to the prior one.
func (m *nativeRelocation) withdraw(ctx context.Context, nonce string) error {
	err := m.withdrawAdmission(ctx, nonce)
	if m.modern == nil || !m.modern.cloudChanged {
		return err
	}
	return errors.Join(err, m.returnCloud(ctx))
}

func (m *nativeRelocation) withdrawAdmission(ctx context.Context, nonce string) error {
	if nonce == "" {
		return nil
	}
	_, err := m.dispatch(ctx, "withdraw", m.req.Destination, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepWithdraw, Nonce: nonce}, nil)
	if err != nil {
		return fmt.Errorf("withdraw the destination admission: %w", err)
	}
	return nil
}

// readReceipt admits the source's signed export receipt: its Owner must be
// the source's trust-bound Owner and it names the transfer and ciphertext.
// The source signing fingerprint comes from that receipt, received over the
// source node's authenticated channel.
func (docs *transferDocuments) readReceipt(sourceOwner string) error {
	var receipt struct {
		APIVersion string `json:"apiVersion"`
		Export     struct {
			ArchiveSHA256 string `json:"archiveSHA256"`
			Manifest      struct {
				Entries []struct {
					Bytes int64 `json:"bytes"`
				} `json:"entries"`
				ApplicationTransfer *struct {
					ID                    string                                                              `json:"id"`
					Mode                  string                                                              `json:"mode"`
					PortableConfiguration map[string]stackkitcommand.ApplicationTransferWorkloadConfiguration `json:"portableConfiguration"`
					Runtimes              []struct {
						WorkloadRef string `json:"workloadRef"`
					} `json:"runtimes"`
				} `json:"applicationTransfer"`
			} `json:"manifest"`
		} `json:"export"`
		SourceOperationID string `json:"sourceOperationId"`
		State             string `json:"state"`
		Signature         struct {
			OwnerRef  string `json:"ownerRef"`
			PublicKey string `json:"publicKey"`
		} `json:"signature"`
	}
	if json.Unmarshal(docs.receipt, &receipt) != nil || receipt.APIVersion != "stackkit.application-transfer-export-receipt/v1" ||
		receipt.Export.Manifest.ApplicationTransfer == nil || receipt.Export.Manifest.ApplicationTransfer.Mode != "migrate" ||
		receipt.Signature.OwnerRef != sourceOwner || receipt.SourceOperationID != docs.operation || len(receipt.Export.ArchiveSHA256) != 64 {
		return fmt.Errorf("the source export receipt differs from the admitted source custody")
	}
	if !reflect.DeepEqual(receipt.Export.Manifest.ApplicationTransfer.PortableConfiguration, docs.portableConfiguration) {
		return fmt.Errorf("the source export carries another portable application configuration than the receiving candidate admitted")
	}
	public, err := base64.RawStdEncoding.DecodeString(receipt.Signature.PublicKey)
	if err != nil || len(public) != 32 {
		return fmt.Errorf("the source export receipt has no signing key")
	}
	fingerprint := sha256.Sum256(public)
	docs.sourceFP = "sha256:" + hex.EncodeToString(fingerprint[:])
	docs.transferID = receipt.Export.Manifest.ApplicationTransfer.ID
	docs.workloads = docs.workloads[:0]
	for _, runtime := range receipt.Export.Manifest.ApplicationTransfer.Runtimes {
		docs.workloads = append(docs.workloads, runtime.WorkloadRef)
	}
	docs.archive = "sha256:" + receipt.Export.ArchiveSHA256
	docs.entryBytes = docs.entryBytes[:0]
	for _, entry := range receipt.Export.Manifest.Entries {
		docs.entryBytes = append(docs.entryBytes, entry.Bytes)
	}
	return nil
}

func (docs transferDocuments) receiptOperation() string { return docs.operation }

// addedTransferWorkloads names the workloads the receiving candidate adds to
// the destination's previous intent.
func addedTransferWorkloads(previous, candidate json.RawMessage) ([]string, error) {
	var before, after struct {
		Workloads map[string]json.RawMessage `json:"workloads"`
	}
	if json.Unmarshal(previous, &before) != nil || json.Unmarshal(candidate, &after) != nil {
		return nil, fmt.Errorf("the receiving candidate lacks its previous and new intent")
	}
	added := []string{}
	for workload := range after.Workloads {
		if _, ok := before.Workloads[workload]; !ok {
			added = append(added, workload)
		}
	}
	if len(added) == 0 || len(after.Workloads) != len(before.Workloads)+len(added) {
		return nil, fmt.Errorf("the receiving candidate must only add applications")
	}
	slices.Sort(added)
	return added, nil
}

func sameWorkloads(a, b []string) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

// verifyOutcome admits the destination's signed outcome of this transfer.
func (docs transferDocuments) verifyOutcome(state string) (map[string]interface{}, error) {
	var outcome struct {
		APIVersion                  string `json:"apiVersion"`
		TransferID                  string `json:"transferId"`
		State                       string `json:"state"`
		ActivationID                string `json:"activationId"`
		ReadbackDigest              string `json:"readbackDigest"`
		PortableConfigurationDigest string `json:"portableConfigurationDigest"`
		Destination                 struct {
			SigningFingerprint string `json:"signingFingerprint"`
			PlanHash           string `json:"planHash"`
		} `json:"destination"`
	}
	if json.Unmarshal(docs.outcome, &outcome) != nil || outcome.APIVersion != "stackkit.application-transfer-outcome/v1" || outcome.TransferID != docs.transferID ||
		outcome.State != state || outcome.Destination.SigningFingerprint != docs.destFP || outcome.Destination.PlanHash != docs.plan {
		return nil, fmt.Errorf("the destination outcome differs from this transfer")
	}
	if state == "activated" && (outcome.ActivationID == "" || !strings.HasPrefix(outcome.ReadbackDigest, "sha256:")) {
		return nil, fmt.Errorf("the destination activation lacks its data readback")
	}
	if state == "activated" && outcome.PortableConfigurationDigest != docs.portableConfigurationDigest {
		return nil, fmt.Errorf("the destination activation did not verify the source portable application configuration")
	}
	return map[string]interface{}{"activation_id": outcome.ActivationID, "readback_digest": outcome.ReadbackDigest, "state": outcome.State,
		"portable_configuration_digest": outcome.PortableConfigurationDigest}, nil
}

// formatTransferBytes names a size in GiB for the move's refusal reason.
func formatTransferBytes(n int64) string {
	return fmt.Sprintf("%.2f GiB", float64(n)/float64(1<<30))
}

// copyPhase moves the sealed archive to the destination: direct TCP:8124 when
// both nodes have routable public IPs, otherwise the relay. The direct path
// and the in-process relay are unchanged: both sides run at once. A presigned
// relay runs the upload to completion and the download only after it, so a
// failed side never leaves the other Guard busy in a copy that would fence the
// abort or the resume.
func (m *nativeRelocation) copyPhase(ctx context.Context, docs transferDocuments, direct bool, slot TransferRelaySlot) error {
	req := m.req
	var sendErr, fetchErr error
	var wg sync.WaitGroup
	if direct {
		m.outcome["transfer_transport"] = "direct"
		// A side that learns the move lost its execution stops the other
		// one; any other failure keeps origin/main's wait for both sides.
		serveCtx, cancelServe := context.WithCancel(ctx)
		fetchCtx, cancelFetch := context.WithCancel(ctx)
		defer cancelServe()
		defer cancelFetch()
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, sendErr = m.dispatch(serveCtx, "serve", req.Source, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepServe, OperationID: docs.operation, Peer: req.DestinationAddress}, nil)
			if lostExecution(sendErr, m.job) {
				cancelFetch()
			}
		}()
		go func() {
			defer wg.Done()
			_, fetchErr = m.dispatch(fetchCtx, "fetch", req.Destination, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFetch, Peer: req.SourceAddress, ArchiveSHA256: docs.archive}, nil)
			if lostExecution(fetchErr, m.job) {
				cancelServe()
			}
		}()
		wg.Wait()
		if fetchErr != nil {
			return errors.Join(fetchErr, sendErr)
		}
		return nil
	}
	if slot.Presigned {
		// The signed manifest bounds the upload before a byte is copied.
		if bound := transferArchiveUpperBound(docs.entryBytes); bound > slot.MaxBytes {
			m.outcome["reason_code"] = "transfer_archive_too_large"
			return fmt.Errorf("the exported data measures up to %s uncompressed, more than the %s the transfer relay carries in one upload (an estimate: the encrypted archive is compressed and may be smaller)",
				formatTransferBytes(bound), formatTransferBytes(slot.MaxBytes))
		}
		push := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepPush, OperationID: docs.operation, RelayURL: slot.UploadURL, PresignedRelay: true}
		if _, err := m.dispatch(ctx, "push", req.Source, push, nil); err != nil {
			return fmt.Errorf("the upload to the transfer relay did not complete: %w", err)
		}
		fetch := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFetch, RelayURL: slot.DownloadURL, PresignedRelay: true, ArchiveSHA256: docs.archive}
		if _, err := m.dispatch(ctx, "fetch", req.Destination, fetch, nil); err != nil {
			return fmt.Errorf("the download from the transfer relay did not complete: %w", err)
		}
		return nil
	}
	loopback := isLoopbackRelayURL(slot.UploadURL)
	pushCtx, cancelPush := context.WithCancel(ctx)
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelPush()
	defer cancelFetch()
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, sendErr = m.dispatch(pushCtx, "push", req.Source, stackkitcommand.ApplicationTransferRequest{
			Step:                  stackkitcommand.TransferStepPush,
			OperationID:           docs.operation,
			RelayURL:              slot.UploadURL,
			RelayToken:            slot.UploadToken,
			AllowInsecureLoopback: loopback,
		}, nil)
		if sendErr != nil {
			cancelFetch()
		}
	}()
	go func() {
		defer wg.Done()
		_, fetchErr = m.dispatch(fetchCtx, "fetch", req.Destination, stackkitcommand.ApplicationTransferRequest{
			Step:                  stackkitcommand.TransferStepFetch,
			RelayURL:              slot.DownloadURL,
			RelayToken:            slot.DownloadToken,
			AllowInsecureLoopback: loopback,
			ArchiveSHA256:         docs.archive,
		}, nil)
		if fetchErr != nil {
			cancelPush()
		}
	}()
	wg.Wait()
	if fetchErr != nil {
		return errors.Join(fetchErr, sendErr)
	}
	return nil
}
