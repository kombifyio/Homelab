package jobs

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The person's confirmation of a Modern Homelab's Cloud server at home (design
// docs/plans/modern-homelab-fabric-end-to-end.md 5.1 steps 7 to 12 and 5.2,
// brief docs/plans/modern-homelab-brief-s6a2-confirm-at-home.md). The Cloud
// writes its member join request, Home waits for the person's passkey in its
// Hub and signs the bundle, the Cloud installs it, and the Cloud's live Verify
// says whether it reads Home's sign-in state. Homelab carries three public
// documents and the code the person compares; it signs and opens nothing.
//
// It runs at the end of a Modern deploy whose Verify reports the member
// waiting, and as the member variant of homelab_identity_join, which the
// person starts from the homelab header. It never fails a deploy: the homelab
// is usable without it, and the person can start it again.
const (
	// ModernMemberConfirmationField is the job result's record of a
	// confirmation, read by the homelab header and the link row's writer.
	ModernMemberConfirmationField = "member_confirmation"
	modernMemberConfirmationVer   = "homelab.modern-member-confirmation/v1"
	// modernMemberInstalledWait covers the Cloud's first reads of Home's state
	// and a short link outage after the install.
	modernMemberInstalledWait = 10 * time.Minute

	// What the confirmation reached.
	ModernMemberAwaitingApproval = "awaiting_approval"
	ModernMemberJoined           = "joined"
	// ModernMemberInstalled: Home's bundle is installed, the Cloud's Verify
	// has not seen Home's state through the link yet (link down, first read
	// pending). The renewal's next check settles it.
	ModernMemberInstalled = "installed"
	// ModernMemberWaiting: not confirmed; ReasonCode says why.
	ModernMemberWaiting = "waiting"
	// ModernMemberSkipped: the homelab is being deleted; nothing was sent.
	ModernMemberSkipped = "skipped"

	MemberConfirmationNoPasskey    = "member_confirmation_no_passkey"
	MemberConfirmationNotApproved  = "member_confirmation_not_approved"
	MemberConfirmationUnreachable  = "member_confirmation_server_unreachable"
	MemberConfirmationFailed       = "member_confirmation_failed"
	MemberConfirmationInterrupted  = "member_confirmation_interrupted"
	memberConfirmationStepPhase    = "member_confirmation"
	stackKitNoHomeTrustText        = "no current Home trust"
	stackKitStepUpText             = "the Owner step-up for "
	stackKitNoOwnerDeviceText      = "no device credential issuer yet"
	stackKitStepUpNotAcceptedText  = " was not accepted"
	MemberConfirmationVerifyFailed = "member_confirmation_verify_failed"
)

// ModernMemberConfirmation is the secret-free record of one confirmation.
type ModernMemberConfirmation struct {
	Version   string `json:"version"`
	JobID     string `json:"job_id"`
	FabricRef string `json:"fabric_ref"`
	Status    string `json:"status"`
	// Code is the request code the Hub shows; set from the request on.
	Code           string `json:"code,omitempty"`
	ReasonCode     string `json:"reason_code,omitempty"`
	ReasonServerID string `json:"reason_server_id,omitempty"`
	// Installed is StackKits' install outcome: installed or already-installed.
	Installed       string `json:"installed,omitempty"`
	BundleExpiresAt string `json:"bundle_expires_at,omitempty"`
	// MemberIdentity is what the Cloud's Verify reported after the install.
	MemberIdentity string `json:"member_identity,omitempty"`
	UpdatedAt      string `json:"updated_at"`
}

// Map is the record as a job result value.
func (c ModernMemberConfirmation) Map() map[string]interface{} {
	out := map[string]interface{}{
		"version": c.Version, "job_id": c.JobID, "fabric_ref": c.FabricRef, "status": c.Status, "updated_at": c.UpdatedAt,
	}
	for key, value := range map[string]string{
		"code": c.Code, "reason_code": c.ReasonCode, "reason_server_id": c.ReasonServerID, "installed": c.Installed,
		"bundle_expires_at": c.BundleExpiresAt, "member_identity": c.MemberIdentity,
	} {
		if value != "" {
			out[key] = value
		}
	}
	return out
}

// QueuedModernMemberConfirmation is the record a member join job is created
// with, so the header shows the start before the job runs.
func QueuedModernMemberConfirmation(jobID, fabricRef string, now time.Time) map[string]interface{} {
	return ModernMemberConfirmation{Version: modernMemberConfirmationVer, JobID: jobID, FabricRef: fabricRef, Status: ModernMemberWaiting,
		UpdatedAt: now.UTC().Format(time.RFC3339)}.Map()
}

// Stalled reports an ended confirmation long after its bundle was installed.
// Asked while the link row still says waiting, it means the Cloud server has
// not read Home's state, or left it since: the person may start again.
func (c ModernMemberConfirmation) Stalled(now time.Time) bool {
	at := parseOptionalTime(c.UpdatedAt)
	return (c.Status == ModernMemberInstalled || c.Status == ModernMemberJoined) && (at == nil || now.Sub(*at) > modernMemberInstalledWait)
}

// ParseModernMemberConfirmation reads the record from a job result.
func ParseModernMemberConfirmation(result map[string]interface{}) (*ModernMemberConfirmation, bool) {
	raw, _ := result[ModernMemberConfirmationField].(map[string]interface{})
	if raw == nil || stringFromInterface(raw["version"]) != modernMemberConfirmationVer {
		return nil, false
	}
	record := &ModernMemberConfirmation{
		Version: modernMemberConfirmationVer, JobID: stringFromInterface(raw["job_id"]), FabricRef: stringFromInterface(raw["fabric_ref"]),
		Status: stringFromInterface(raw["status"]), Code: stringFromInterface(raw["code"]), ReasonCode: stringFromInterface(raw["reason_code"]),
		ReasonServerID: stringFromInterface(raw["reason_server_id"]), Installed: stringFromInterface(raw["installed"]),
		BundleExpiresAt: stringFromInterface(raw["bundle_expires_at"]), MemberIdentity: stringFromInterface(raw["member_identity"]),
		UpdatedAt: stringFromInterface(raw["updated_at"]),
	}
	if record.JobID == "" || record.Status == "" {
		return nil, false
	}
	return record, true
}

// modernMemberConfirm is one confirmation over resolved nodes.
type modernMemberConfirm struct {
	jobID       string
	seam        *modernRolloutSeam
	home, cloud StackKitLifecycleRequest
	binding     FederationBinding
	// capabilities are the stored Guard capabilities of each node.
	homeCapabilities, cloudCapabilities []string
	// step dispatches one hand-off step; the approval's budget comes from
	// waitsForOwnerStepUp.
	step modernHandoffStep
	// verifyCloud runs the Cloud's live Verify bound to the link's plan and
	// fabric and returns the member's sign-in state.
	verifyCloud func() (string, error)
	// stopped reports a homelab whose link row is removed or gone.
	stopped func() (bool, error)
	// publish writes the record into the job result and its progress.
	publish func(ModernMemberConfirmation, int, string)
	now     func() time.Time
}

func (c *modernMemberConfirm) emit(record *ModernMemberConfirmation, progress int, message string) {
	record.UpdatedAt = c.now().UTC().Format(time.RFC3339)
	if c.publish != nil {
		c.publish(*record, progress, message)
	}
}

// run confirms the member. It returns the record; a returned error is only
// the reason already in the record, for a job that reports it.
func (c *modernMemberConfirm) run() (ModernMemberConfirmation, error) {
	if c.now == nil {
		c.now = time.Now
	}
	record := ModernMemberConfirmation{Version: modernMemberConfirmationVer, JobID: c.jobID, FabricRef: c.binding.FabricRef, Status: ModernMemberWaiting}
	end := func(reason, serverID string, err error) (ModernMemberConfirmation, error) {
		record.Status, record.ReasonCode, record.ReasonServerID = ModernMemberWaiting, reason, serverID
		c.emit(&record, 100, "Not confirmed on your home server yet")
		if err == nil {
			err = errors.New(reason)
		}
		// The record names a closed reason only; what the server answered stays
		// here, or nobody could tell why the confirmation ended.
		slog.Warn("modern_member_confirmation_ended", "job_id", c.jobID, "reason", reason, "server_id", serverID,
			"error", boundedRedactedNodeStderr(modernFailureText(err), 2000))
		return record, err
	}
	stop := func() bool {
		if c.stopped == nil {
			return false
		}
		gone, err := c.stopped()
		return err == nil && gone
	}
	// A Guard that cannot run the steps is named before Home is asked.
	for _, node := range []struct {
		node         modernNode
		capabilities []string
	}{{c.seam.Home, c.homeCapabilities}, {c.seam.Cloud, c.cloudCapabilities}} {
		if node.capabilities != nil && (!slices.Contains(node.capabilities, stackkitcommand.IdentityMemberJoinCapability) ||
			!slices.Contains(node.capabilities, stackkitcommand.FederationLinkCapability)) {
			return end(stackkitcommand.LinkReasonGuardUpdateRequired, node.node.ServerID,
				fmt.Errorf("%s: the Guard on server %s must be updated to confirm the Cloud server", stackkitcommand.LinkReasonGuardUpdateRequired, node.node.ServerID))
		}
	}
	if stop() {
		record.Status = ModernMemberSkipped
		c.emit(&record, 100, "")
		return record, nil
	}
	sites, err := modernMemberRenewalSites()
	if err != nil {
		return end(stackkitcommand.LinkReasonFabricMismatch, "", err)
	}

	c.emit(&record, 10, "Preparing the confirmation on the cloud server")
	requested, err := c.step(c.seam.Cloud, c.cloud, stackkitcommand.HandoffIdentityMemberJoinRequest, "", "", nil)
	if err != nil {
		reason, server := memberConfirmationFailure(err, c.seam.Cloud)
		return end(reason, server, err)
	}
	request, err := stackkitcommand.ParseMemberJoinRequest(requested.Document, c.binding.StackID, c.seam.Cloud.NodeRef, sites)
	if err != nil {
		return end(stackkitcommand.LinkReasonFabricMismatch, c.seam.Cloud.ServerID, err)
	}
	record.Code = request.Code
	if stop() {
		record.Status = ModernMemberSkipped
		c.emit(&record, 100, "")
		return record, nil
	}

	record.Status = ModernMemberAwaitingApproval
	c.emit(&record, 20, "Confirm on your home server. Code "+request.Code)
	approved, err := c.step(c.seam.Home, c.home, stackkitcommand.HandoffIdentityMemberJoinApprove, "", "", requested.Document)
	if err != nil {
		reason, server := memberConfirmationFailure(err, c.seam.Home)
		return end(reason, server, err)
	}
	bundle, err := stackkitcommand.ParseMemberJoinBundle(approved.Document, request, sites)
	if err != nil {
		return end(stackkitcommand.LinkReasonFabricMismatch, c.seam.Home.ServerID, err)
	}
	// Approved: what follows needs no person. A deletion that began during
	// the wait still wins.
	if stop() {
		record.Status = ModernMemberSkipped
		c.emit(&record, 100, "")
		return record, nil
	}

	c.emit(&record, 70, "Installing your home server's sign-in on the cloud server")
	installed, err := c.step(c.seam.Cloud, c.cloud, stackkitcommand.HandoffIdentityMemberJoinInstall, "", "", approved.Document)
	if err != nil {
		reason, server := memberConfirmationFailure(err, c.seam.Cloud)
		return end(reason, server, err)
	}
	report, err := stackkitcommand.ParseMemberJoinInstalled(installed.Document, sites, bundle)
	if err != nil {
		return end(stackkitcommand.LinkReasonFabricMismatch, c.seam.Cloud.ServerID, err)
	}
	record.Installed, record.BundleExpiresAt = report.Outcome, report.ExpiresAt.Format(time.RFC3339Nano)
	record.Status, record.ReasonCode, record.ReasonServerID = ModernMemberInstalled, "", ""

	c.emit(&record, 85, "Verifying the cloud server")
	identity, err := c.verifyCloud()
	message := "Approved. The cloud server has not read your home server's sign-in yet"
	switch {
	case err != nil:
		// Installed, but the Cloud does not read Home's state yet: the
		// link's or the sign-in's own code says why; the renewal checks again.
		reason, server := memberConfirmationFailure(err, c.seam.Cloud)
		if reason == MemberConfirmationFailed {
			reason = MemberConfirmationVerifyFailed
		}
		record.ReasonCode, record.ReasonServerID = reason, server
	case identity == stackkitcommand.ModernMemberIdentityJoined:
		record.Status, record.MemberIdentity = ModernMemberJoined, identity
		message = "Home and cloud connected"
	default:
		record.MemberIdentity = identity
	}
	c.emit(&record, 100, message)
	return record, nil
}

// memberConfirmationFailure names why a confirmation step ended and which
// server it names.
func memberConfirmationFailure(err error, node modernNode) (string, string) {
	var linkErr *modernLinkError
	if errors.As(err, &linkErr) && linkErr.Reason == stackkitcommand.LinkReasonGuardUpdateRequired {
		return linkErr.Reason, firstNonEmpty(linkErr.ServerID, node.ServerID)
	}
	if missingCapability(err) {
		return stackkitcommand.LinkReasonGuardUpdateRequired, node.ServerID
	}
	text := modernFailureText(err)
	switch {
	case strings.Contains(text, stackKitNoHomeTrustText):
		return MemberConfirmationNoPasskey, node.ServerID
	case strings.Contains(text, stackKitNoOwnerDeviceText),
		// No device of the owner is connected at home yet, so nobody could
		// approve: the Hub at home is the next step here too.
		strings.Contains(text, stackKitStepUpText) && strings.Contains(text, stackKitStepUpNotAcceptedText):
		return MemberConfirmationNotApproved, node.ServerID
	}
	if code, _ := stackkitcommand.ClassifyLinkRefusal("", text); strings.HasPrefix(code, "member_") {
		return code, node.ServerID
	}
	if errors.As(err, &linkErr) && linkErr.Reason != "" && linkErr.Reason != stackkitcommand.LinkReasonStepFailed {
		return linkErr.Reason, firstNonEmpty(linkErr.ServerID, node.ServerID)
	}
	var operation *typedStackKitOperationError
	if errors.As(err, &operation) && operation.ExitCode == 0 &&
		(operation.TimedOut() || strings.Contains(text, "agent not connected: ") || strings.Contains(text, "agent is disconnected: ")) {
		return MemberConfirmationUnreachable, node.ServerID
	}
	return MemberConfirmationFailed, node.ServerID
}
