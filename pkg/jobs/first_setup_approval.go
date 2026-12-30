package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/containerruntime"
)

// The first setup of a home on a server that already runs a Home Assistant
// changes a machine a household depends on. It starts only with the household
// owner's approval of exactly these changes and a proven way into the server
// that does not depend on kombify. A server without one is set up as before.

const (
	FirstSetupApprovalSchema = "homelab.first-setup-approval/v1"
	// FirstSetupApprovalWindow bounds how long the shown document may be
	// approved and its setup started.
	FirstSetupApprovalWindow = 30 * time.Minute
	// FirstSetupApprovalField holds the approved document in a deploy job.
	FirstSetupApprovalField = "first_setup_approval"
	// FirstSetupRefusalField holds the refusal in a deploy job's result.
	FirstSetupRefusalField = "first_setup_refusal"
	// FirstSetupApprovalWithdrawnReason is recorded on a first-setup deploy job
	// whose approval was withdrawn before any command left for the server.
	FirstSetupApprovalWithdrawnReason = "the approval of this setup was withdrawn; nothing was sent to the server"
)

// Reasons of a FirstSetupRefusal.
const (
	FirstSetupInventoryUnverified = "first_setup_inventory_unverified"
	FirstSetupApprovalMissing     = "first_setup_approval_required"
	FirstSetupApprovalChanged     = "first_setup_approval_changed"
	FirstSetupApprovalExpired     = "first_setup_approval_expired"
	FirstSetupApprovalUsed        = "first_setup_approval_used"
	FirstSetupApprovalWithdrawn   = "first_setup_approval_withdrawn"
	FirstSetupAccessUnproven      = "first_setup_independent_access_unproven"
	// FirstSetupApprovalUnavailable: the approval could not be read, bound or
	// stored. Nobody looked at the server for it.
	FirstSetupApprovalUnavailable = "first_setup_approval_unavailable"
)

// firstSetupAccessWaitBudget bounds the wait for the Guard's answer about the
// owner's own login. The Guard learns of the question when it checks in.
var firstSetupAccessWaitBudget, firstSetupPollInterval = 3 * time.Minute, 3 * time.Second

// How a change of the first setup is taken back. These are the facts of the
// StackKits release Homelab pins, so a new pin has to be read against them.
const (
	// One file of kombify's own: without it, and after a restart, the setting
	// from before applies again.
	firstSetupReturnOwnFile = "own_file"
	// A service of kombify's own that loads its rules at boot. The setup enables
	// it without starting it, so only a restart surely drops the rules.
	firstSetupReturnOwnService = "own_service"
	// A service the setup switches on and nothing switches off again; whether it
	// ran before is not recorded.
	firstSetupReturnServiceStays = "service_stays"
	// The setup replaces this file and keeps no copy of it. Other files of
	// kombify's in the same folder stay in effect beside a restored one.
	firstSetupReturnReplaced = "replaced"
	// No way back is proven.
	firstSetupReturnUnproven = "unproven"
)

// FirstSetupInstallation is one installation that ran on the server before
// kombify set anything up there. Binding names the exact container, so a
// replaced one is another installation.
type FirstSetupInstallation struct {
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name,omitempty"`
	App        string `json:"app"`
	// Name is what the owner knows it by, as the server reported it.
	Name    string `json:"name,omitempty"`
	Ref     string `json:"ref"`
	Binding string `json:"binding,omitempty"`
}

// FirstSetupState is what the control plane knows about one target server.
type FirstSetupState struct {
	// Unaffected: kombify created the server, or its home already runs there.
	Unaffected bool
	// Searched: Installations comes from a finished search of the current
	// inventory. Without it a missing entry proves nothing.
	Searched      bool
	Installations []FirstSetupInstallation
	// Reported: the server still reports and its last look is recent, also when
	// that look could not see into Docker.
	Reported bool
	// ServerName is what the owner calls the server.
	ServerName string
	Runtime    containerruntime.Observation
	// Prepares: the server's Guard can prepare Docker. One paired before that
	// existed names no household to its root side and needs pairing again.
	Prepares bool
	// Contents names everything visible on the server that is not kombify's,
	// as opaque references.
	Contents []string
	// MeasuredAfter names the changing commands the server had finished before
	// it began this look. The Guard says so itself, so no clock decides it.
	MeasuredAfter []string
}

// IndependentAccess is the Guard's answer for one approval on one server.
type IndependentAccess struct {
	Proven bool
	// CloudReady: the login also passes what StackKits sets up on a Cloud
	// server. Its firewall and SSH rules make no exception for the owner.
	CloudReady bool
	// Reason says why it is not proven. It never names an account or address.
	Reason string
}

// FirstSetupAuthority reads the server side of a first setup.
type FirstSetupAuthority interface {
	FirstSetupState(ctx context.Context, tenantID, ownerID, stackID, serverID string) (FirstSetupState, error)
	// AskIndependentAccess asks the Guard to look at the server again.
	AskIndependentAccess(ctx context.Context, tenantID, ownerID, serverID string) error
	// IndependentAccess reads the newest look the Guard started after asked.
	IndependentAccess(ctx context.Context, tenantID, ownerID, serverID, approval string, asked time.Time) (IndependentAccess, error)
	// FirstSetupApprovalTaken reports whether a durable job other than jobID
	// carries this approval. One approval belongs to one job, however it ended:
	// a preparation that changed nothing leaves the server's state, and with it
	// a repeated document, as it was.
	FirstSetupApprovalTaken(ctx context.Context, tenantID, stackID, digest, jobID string) (bool, error)
}

// FirstSetupApproval is what the household owner agrees to before the first
// setup changes a server that already runs a Home Assistant. The server writes
// it; the person's answer only names its digest.
type FirstSetupApproval struct {
	Schema        string                   `json:"schema"`
	HouseholdID   string                   `json:"household_id"`
	DecidedBy     string                   `json:"decided_by"`
	StackID       string                   `json:"stack_id"`
	ServerIDs     []string                 `json:"server_ids"`
	Installations []FirstSetupInstallation `json:"installations"`
	// PlanDigest is the digest of the StackSpec this setup applies.
	PlanDigest       string                  `json:"plan_digest"`
	StackKitsRelease string                  `json:"stackkits_release"`
	HostChanges      []ApplicationHostChange `json:"host_changes"`
	Unchanged        []string                `json:"unchanged"`
	// ContainerRuntime makes this the approval of preparing Docker on these
	// servers, and of nothing else. ContainerRuntimeState is what was measured.
	ContainerRuntime      []containerruntime.Approved `json:"container_runtime,omitempty"`
	ContainerRuntimeState []FirstSetupRuntime         `json:"container_runtime_state,omitempty"`
	ApproveBy             time.Time                   `json:"approve_by"`
	Digest                string                      `json:"digest"`
	// DecidedAt is set by the approval and no part of the digest.
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// firstSetupHostChanges are the changes the setup makes to these servers
// themselves and what takes each back; packages stay.
// Who may still get in differs between a server at home and a Cloud server.
func firstSetupHostChanges(target FirstSetupTarget, servers []string) []ApplicationHostChange {
	changes := []ApplicationHostChange{{ID: "packages", Return: "stays"}}
	if slices.ContainsFunc(servers, func(id string) bool { return !target.isCloud(id) }) {
		changes = append(changes,
			ApplicationHostChange{ID: "firewall", Return: firstSetupReturnOwnService, Where: "stackkit-host-firewall.service"},
			ApplicationHostChange{ID: "ssh_login_rules", Return: firstSetupReturnOwnFile, Where: "/etc/ssh/sshd_config.d/00-stackkits-host-security.conf"})
	}
	if slices.ContainsFunc(servers, target.isCloud) {
		changes = append(changes, ApplicationHostChange{ID: "cloud_access", Return: firstSetupReturnUnproven})
	}
	return append(changes,
		ApplicationHostChange{ID: "login_protection", Return: firstSetupReturnServiceStays, Where: "fail2ban.service"},
		ApplicationHostChange{ID: "kernel_settings", Return: firstSetupReturnOwnFile, Where: "/etc/sysctl.d/99-stackkit-foundation-hardening.conf"},
		ApplicationHostChange{ID: "security_updates", Return: firstSetupReturnReplaced, Where: "/etc/apt/apt.conf.d/20auto-upgrades"},
		ApplicationHostChange{ID: "home_services", Return: "home_removal"})
}

// FirstSetupTarget names the setup an approval is for.
type FirstSetupTarget struct {
	TenantID, OwnerID, StackID string
	ServerIDs                  []string
	// CloudServerID is the Cloud server of a Modern Homelab. With cloudOnly
	// every server of the plan is one.
	CloudServerID       string
	cloudOnly           bool
	PlanDigest, Release string
}

func (t FirstSetupTarget) isCloud(serverID string) bool {
	return t.cloudOnly || (t.CloudServerID != "" && serverID == t.CloudServerID)
}

// BindPlan names the plan of a deploy job and the kind of its sites.
func (t *FirstSetupTarget) BindPlan(payload map[string]any) error {
	raw, err := firstSetupPlan(payload)
	if err != nil {
		return err
	}
	var plan struct {
		Sites []struct {
			Kind string `json:"kind"`
		} `json:"sites"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil {
		return err
	}
	cloud := 0
	for _, site := range plan.Sites {
		if strings.EqualFold(strings.TrimSpace(site.Kind), "cloud") {
			cloud++
		}
	}
	t.cloudOnly = cloud > 0 && cloud == len(plan.Sites)
	sum := sha256.Sum256(raw)
	t.PlanDigest = "sha256:" + hex.EncodeToString(sum[:])
	return nil
}

// NewFirstSetupApproval is the document for the installations found, nil when
// there is none.
func NewFirstSetupApproval(target FirstSetupTarget, found []FirstSetupInstallation, approveBy time.Time) *FirstSetupApproval {
	if len(found) == 0 {
		return nil
	}
	servers := make([]string, 0, len(found))
	for _, installation := range found {
		servers = append(servers, installation.ServerID)
	}
	approval := newFirstSetupDocument(target, servers, found, approveBy)
	approval.HostChanges = firstSetupHostChanges(target, approval.ServerIDs)
	approval.Unchanged = []string{"existing_home_assistant", "existing_home_assistant_data", "accounts", "ssh_keys"}
	approval.Digest = approval.digest()
	return approval
}

func newFirstSetupDocument(target FirstSetupTarget, servers []string, found []FirstSetupInstallation, approveBy time.Time) *FirstSetupApproval {
	found = append([]FirstSetupInstallation{}, found...)
	slices.SortFunc(found, func(a, b FirstSetupInstallation) int {
		return strings.Compare(a.ServerID+"\x00"+a.Ref+"\x00"+a.Binding, b.ServerID+"\x00"+b.Ref+"\x00"+b.Binding)
	})
	servers = slices.Clone(servers)
	slices.Sort(servers)
	// Whole seconds would give two documents of the same second one digest, and
	// the second one would count as used.
	return &FirstSetupApproval{
		Schema: FirstSetupApprovalSchema, HouseholdID: target.TenantID, DecidedBy: target.OwnerID, StackID: target.StackID,
		ServerIDs: slices.Compact(servers), Installations: slices.Compact(found), PlanDigest: target.PlanDigest, StackKitsRelease: target.Release,
		ApproveBy: approveBy.UTC().Truncate(time.Microsecond),
	}
}

func (a FirstSetupApproval) digest() string {
	a.Digest, a.DecidedAt = "", nil
	raw, _ := json.Marshal(a)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// firstSetupPlan is the StackSpec a deploy job carries.
func firstSetupPlan(payload map[string]any) ([]byte, error) {
	spec, ok := payload[payloadKeyStackSpecV2].(map[string]any)
	if !ok || len(spec) == 0 {
		return nil, errors.New("the setup carries no StackSpec an approval could name")
	}
	return json.Marshal(spec)
}

// FirstSetupRefusal stops a first setup before anything reached the server.
type FirstSetupRefusal struct {
	Reason    string
	Retryable bool
	// Changed is empty while nothing reached the server, "yes" after a change
	// it confirmed and "unknown" when nobody can say.
	Changed string
	// Offer is the document the owner can approve, when there is one.
	Offer *FirstSetupApproval
	Cause error
}

func (e *FirstSetupRefusal) Error() string {
	text := e.text()
	if e.Cause != nil {
		text += " (" + e.Cause.Error() + ")"
	}
	return text
}

func (e *FirstSetupRefusal) Unwrap() error { return e.Cause }

func (e *FirstSetupRefusal) text() string {
	return firstSetupRefusalText[e.Reason] + " " + map[string]string{
		"":                       "Nothing on the server was changed.",
		firstSetupChangedYes:     "Docker on the server was changed. Your homelab has not been set up.",
		firstSetupChangedUnknown: "It is not certain whether Docker on the server was changed. Your homelab has not been set up.",
	}[e.Changed]
}

// Guidance tells the owner how to go on safely.
func (e *FirstSetupRefusal) Guidance() string { return firstSetupGuidance[e.Reason] }

var firstSetupRefusalText = map[string]string{
	FirstSetupInventoryUnverified: "It is not certain what already runs on this server.",
	FirstSetupApprovalMissing:     "This server already runs a Home Assistant. The household owner approves the changes to it first.",
	FirstSetupApprovalChanged:     "The server or the plan is no longer what was approved.",
	FirstSetupApprovalExpired:     "The time to start this setup has run out.",
	FirstSetupApprovalUsed:        "This approval already belongs to another start of the setup.",
	FirstSetupApprovalWithdrawn:   "The approval of this setup was withdrawn.",
	FirstSetupRuntimeUnknown:      "kombify cannot tell for certain which Docker runs on this server.",
	FirstSetupRuntimeApproval:     "Docker on this server has to be prepared. The household owner approves that first.",
	FirstSetupRuntimeFailed:       "Docker on the server could not be prepared completely.",
	FirstSetupContentsChanged:     "Now that Docker runs, the server shows applications that were not visible before.",
	FirstSetupContentsUnread:      "Docker is prepared, but the server has not reported yet what runs there.",
	FirstSetupToolsPending:        "The server is still loading the tools for the setup.",
	FirstSetupRuntimeUnsupported:  "kombify cannot use the Docker setup on this server.",
	FirstSetupRuntimeMasked:       "Docker is deliberately blocked on this server.",
	FirstSetupRuntimeBusy:         "Docker is being prepared on this server right now.",
	FirstSetupRuntimeNotStarted:   "The preparation of Docker did not start on the server.",
	FirstSetupPackagesInterrupted: "A package installation on this server is not finished.",
	FirstSetupRuntimeReconnect:    "This server was connected with an earlier version of kombify, which cannot prepare Docker.",
	FirstSetupApprovalUnavailable: "kombify cannot check or store your approval right now.",
	FirstSetupAccessUnproven:      "It is not proven that you can still sign in to this server without kombify.",
}

var firstSetupGuidance = map[string]string{
	FirstSetupInventoryUnverified: "Check that the server is on and its kombify service is connected, then start the setup again.",
	FirstSetupApprovalMissing:     "Read what changes on the server and approve it with your own sign-in. Your Home Assistant keeps running either way.",
	FirstSetupApprovalChanged:     "Read what changes on the server again and approve it anew.",
	FirstSetupApprovalExpired:     "Read what changes on the server again and approve it anew.",
	FirstSetupApprovalUsed:        "Read what changes on the server again and approve it anew.",
	FirstSetupApprovalWithdrawn:   "Start the setup again only if you want it.",
	FirstSetupRuntimeUnknown:      "Check that the server is on and connected, then try again.",
	FirstSetupRuntimeUnsupported:  "Choose another server. Podman, Docker from Snap, rootless Docker, Proxmox hosts, systems without apt and remains of an earlier Docker are not supported.",
	FirstSetupRuntimeMasked:       "Unblock the Docker service on the server yourself if you want to use it, then try again.",
	FirstSetupRuntimeBusy:         "Wait until it is finished, then try again.",
	FirstSetupRuntimeNotStarted:   "Check that the server is on and connected, then start the setup again.",
	FirstSetupPackagesInterrupted: "If one is running there, wait until it is done. Otherwise sign in there and finish it with \"sudo dpkg --configure -a\". Services such as Docker can start when you do. Start the setup again a few minutes later.",
	FirstSetupRuntimeApproval:     "Read what changes about Docker and approve it with your own sign-in.",
	FirstSetupRuntimeFailed:       "Look at Docker on the server before you start again. kombify removes nothing by itself and measures the server anew.",
	FirstSetupContentsChanged:     "Look at what runs on the server now. Start the setup again if you want it beside that.",
	FirstSetupContentsUnread:      "Check that the server is on and connected, then start the setup again.",
	FirstSetupToolsPending:        "Try again in a few minutes.",
	FirstSetupRuntimeReconnect:    "Connect the server with kombify again, then start the setup again.",
	FirstSetupApprovalUnavailable: "Try again in a few minutes.",
	FirstSetupAccessUnproven:      "Sign in to the server over SSH with your own key, run the shown command there, then approve again. Without it, keep your Home Assistant as it is and leave this server out of the setup.",
}

// readFirstSetupApproval reads the approved document of a deploy job.
func readFirstSetupApproval(payload map[string]any) (*FirstSetupApproval, error) {
	stored := payload[FirstSetupApprovalField]
	if stored == nil {
		return nil, nil
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return nil, err
	}
	var approval FirstSetupApproval
	if err := json.Unmarshal(raw, &approval); err != nil {
		return nil, err
	}
	return &approval, nil
}

// CheckFirstSetupApproval compares the approved document with the one the
// current server, plan and release give. nil means it is approved, or that
// there is nothing to approve.
func CheckFirstSetupApproval(target FirstSetupTarget, found []FirstSetupInstallation, approved *FirstSetupApproval, now time.Time) *FirstSetupRefusal {
	if approved != nil && len(approved.ContainerRuntime) > 0 {
		approved = nil // Preparing Docker was approved, not this.
	}
	return checkFirstSetupDocument(func(by time.Time) *FirstSetupApproval { return NewFirstSetupApproval(target, found, by) }, approved, FirstSetupApprovalMissing, now)
}

func checkFirstSetupDocument(document func(approveBy time.Time) *FirstSetupApproval, approved *FirstSetupApproval, missing string, now time.Time) *FirstSetupRefusal {
	offer := document(now.Add(FirstSetupApprovalWindow))
	if offer == nil {
		return nil
	}
	if approved == nil || approved.DecidedAt == nil {
		return &FirstSetupRefusal{Reason: missing, Offer: offer}
	}
	current := document(approved.ApproveBy)
	if approved.Digest != current.Digest || approved.digest() != current.Digest {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalChanged, Offer: offer}
	}
	if now.After(approved.ApproveBy) || approved.DecidedAt.After(approved.ApproveBy) || approved.ApproveBy.After(approved.DecidedAt.Add(FirstSetupApprovalWindow)) {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalExpired, Offer: offer}
	}
	return nil
}

// admitFirstSetup is the last stop before the first command that changes the
// server. Every deploy path runs through it, whoever started the job.
func (r *deployRollout) admitFirstSetup(ctx context.Context) error {
	if used, withdrawn := ApplicationConsentJobMarks(r.job.Snapshot().Result); withdrawn {
		return r.refuseFirstSetup(ctx, &FirstSetupRefusal{Reason: FirstSetupApprovalWithdrawn})
	} else if used {
		// This very setup already began under its approval; a restarted job
		// finishes it instead of leaving half a home behind.
		return nil
	}
	return r.refuseFirstSetup(ctx, r.checkFirstSetup(ctx))
}

// refuseFirstSetup records why the setup stops and what it already did.
func (r *deployRollout) refuseFirstSetup(ctx context.Context, refusal *FirstSetupRefusal) error {
	if refusal == nil {
		return nil
	}
	if ctx.Err() != nil {
		if _, withdrawn := ApplicationConsentJobMarks(r.job.Snapshot().Result); !withdrawn {
			return ctx.Err()
		}
		refusal = &FirstSetupRefusal{Reason: FirstSetupApprovalWithdrawn}
	}
	if refusal.Changed == "" && r.job.Snapshot().Result[containerRuntimePreparedKey] != nil {
		refusal.Changed = firstSetupChangedYes
	}
	changed := refusal.Changed
	if changed == "" {
		changed = "no"
	}
	r.job.mutateResult(func(result map[string]interface{}) {
		result[FirstSetupRefusalField] = map[string]any{
			advancedReasonCodeField: refusal.Reason, "retryable": refusal.Retryable, "guidance": refusal.Guidance(), "changed": changed,
			// Only its own retry finishes a refused Modern rollout.
			"modern": r.modernSeam != nil,
		}
	})
	return wrapProvisionCause(StepPortAdmission, refusal, refusal.Guidance())
}

func (r *deployRollout) checkFirstSetup(ctx context.Context) *FirstSetupRefusal {
	unverified := func(cause error) *FirstSetupRefusal {
		return &FirstSetupRefusal{Reason: FirstSetupInventoryUnverified, Retryable: true, Cause: cause}
	}
	target, ok := r.firstSetupTarget()
	if !ok || r.cfg.FirstSetup == nil {
		return unverified(errors.New("the server record is unavailable"))
	}
	view, err := r.awaitFirstSetupView(ctx, target, func(view FirstSetupView) bool { return view.Searched })
	if err == nil && !view.Searched {
		err = errFirstSetupNotSearched
	}
	if err != nil {
		return unverified(err)
	}
	approved, err := readFirstSetupApproval(r.job.Snapshot().Payload)
	if err != nil {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalChanged, Retryable: true, Cause: err}
	}
	if len(view.Installations) == 0 {
		if approved != nil && !ContainerRuntimeApprovalUsed(r.job.Snapshot().Result) {
			// What was approved is no longer there. An approval that is neither
			// spent nor refused could still be withdrawn after the first command.
			return &FirstSetupRefusal{Reason: FirstSetupApprovalChanged, Retryable: true}
		}
		return nil
	}
	if refusal := r.bindFirstSetupTarget(ctx, &target); refusal != nil {
		return refusal
	}
	if refusal := CheckFirstSetupApproval(target, view.Installations, approved, time.Now().UTC()); refusal != nil {
		return refusal
	}
	if refusal := r.awaitIndependentAccess(ctx, r.cfg.FirstSetup, target, approved); refusal != nil {
		return refusal
	}
	// The wait took time: what stands on the server is read once more.
	if view, err = ViewFirstSetup(ctx, r.cfg.FirstSetup, target); err == nil && !view.Searched {
		err = errFirstSetupNotSearched
	}
	if err != nil {
		return unverified(err)
	}
	if len(view.Installations) == 0 {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalChanged, Retryable: true}
	}
	if refusal := CheckFirstSetupApproval(target, view.Installations, approved, time.Now().UTC()); refusal != nil {
		return refusal
	}
	return r.spendFirstSetupApproval(ctx, approved, applicationConsentUsedKey, nil)
}

var (
	errFirstSetupNotSearched      = errors.New("the server's current inventory is not complete")
	firstSetupInventoryWaitBudget = hostBaselineWaitBudget
)

// firstSetupTarget names every server this job changes.
func (r *deployRollout) firstSetupTarget() (FirstSetupTarget, bool) {
	enrollment := r.actionReq.HomelabEnrollment
	if enrollment == nil || strings.TrimSpace(enrollment.ServerID) == "" {
		return FirstSetupTarget{}, false
	}
	target := FirstSetupTarget{TenantID: r.actionReq.TenantID, OwnerID: r.actionReq.OwnerID, StackID: r.job.TargetID, ServerIDs: []string{enrollment.ServerID}}
	if r.modernSeam != nil {
		target.CloudServerID = strings.TrimSpace(r.modernSeam.Cloud.ServerID)
		target.ServerIDs = append(target.ServerIDs, r.modernSeam.Home.ServerID, target.CloudServerID)
	}
	return target, true
}

// bindFirstSetupTarget adds the plan and the release an approval names.
func (r *deployRollout) bindFirstSetupTarget(ctx context.Context, target *FirstSetupTarget) *FirstSetupRefusal {
	if err := target.BindPlan(r.job.Snapshot().Payload); err != nil {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalUnavailable, Cause: err}
	}
	release, err := TargetStackKitReleaseForStack(ctx, target.TenantID, target.StackID)
	if err != nil || release == nil {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalUnavailable, Retryable: true, Cause: errors.Join(errors.New("the StackKits release is unavailable"), err)}
	}
	target.Release = release.Receipt().Version
	return nil
}

// awaitIndependentAccess waits until the Guard has proven, for exactly this
// approval, the owner's own login on every server that would be changed.
func (r *deployRollout) awaitIndependentAccess(ctx context.Context, authority FirstSetupAuthority, target FirstSetupTarget, approved *FirstSetupApproval) *FirstSetupRefusal {
	unproven := func(cause error) *FirstSetupRefusal {
		return &FirstSetupRefusal{Reason: FirstSetupAccessUnproven, Retryable: true, Cause: cause}
	}
	asked, deadline := time.Now().UTC(), time.Now().Add(firstSetupAccessWaitBudget)
	for _, serverID := range approved.ServerIDs {
		if err := authority.AskIndependentAccess(ctx, target.TenantID, target.OwnerID, serverID); err != nil {
			return unproven(err)
		}
	}
	step, progress := r.job.stepProgress()
	r.updateJobStepProgress(step, progress, "Checking that you can still sign in to this server without kombify")
	for {
		var open error
		for _, serverID := range approved.ServerIDs {
			access, err := authority.IndependentAccess(ctx, target.TenantID, target.OwnerID, serverID, approved.Digest, asked)
			switch {
			case err != nil:
			case !access.Proven:
				err = errors.New(access.Reason)
			case target.isCloud(serverID) && !access.CloudReady:
				err = errors.New("the confirmed login would not get past the rules of a Cloud server: SSH on port 22 over IPv4, and not as root")
			}
			open = errors.Join(open, err)
		}
		if open == nil {
			return nil
		}
		if !time.Now().Before(deadline) || !waitFirstSetup(ctx) {
			return unproven(open)
		}
	}
}

func waitFirstSetup(ctx context.Context) bool {
	timer := time.NewTimer(firstSetupPollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// spendFirstSetupApproval spends the approval on this one job. The mark is
// durable before the first command, so a confirmed withdrawal means that the
// server got nothing.
func (r *deployRollout) spendFirstSetupApproval(ctx context.Context, approved *FirstSetupApproval, key string, with map[string]any) *FirstSetupRefusal {
	if r.q == nil || r.q.executionSnapshotSyncer() == nil {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalUnavailable, Retryable: true, Cause: errors.New("the approval could not be recorded")}
	}
	taken, err := r.cfg.FirstSetup.FirstSetupApprovalTaken(ctx, r.actionReq.TenantID, r.actionReq.StackID, approved.Digest, r.job.ID)
	switch {
	case err != nil:
		return &FirstSetupRefusal{Reason: FirstSetupApprovalUnavailable, Retryable: true, Cause: err}
	case taken:
		return &FirstSetupRefusal{Reason: FirstSetupApprovalUsed, Retryable: true}
	}
	r.job.consentMu.Lock()
	defer r.job.consentMu.Unlock()

	candidate := r.job.Snapshot()
	if _, withdrawn := ApplicationConsentJobMarks(candidate.Result); withdrawn {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalWithdrawn}
	}
	now := time.Now().UTC()
	if now.After(approved.ApproveBy) {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalExpired}
	}
	if err := r.job.persistConsentMark(ctx, r.q.executionSnapshotSyncer(), candidate, key, now, with); err != nil {
		return &FirstSetupRefusal{Reason: FirstSetupApprovalUnavailable, Retryable: !errors.Is(err, ErrExecutionSnapshotFenced), Cause: err}
	}
	return nil
}

// Map is the retained form of an approved document.
func (a *FirstSetupApproval) Map() map[string]any {
	raw, _ := json.Marshal(a)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}
