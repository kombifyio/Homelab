package jobs

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A later desired-state change of a Modern Homelab (adding, configuring or
// removing an application) runs as one Modern rollout of the saved candidate,
// as the founding did (design 6.6, StackKits brief
// modern-homelab-brief-cloud-app-removal.md "Part 2"). An Advanced change set
// cannot run on the Cloud member: it holds no Owner key and no Advanced
// trust. The rollout's first phase retires the applications the change
// removes, on the node each ran on, keeping their data.
const (
	// ModernChangeField is the deploy job payload's record of the change.
	ModernChangeField = "modern_change"

	modernPhaseRetire     = "retire"
	modernLinkPhaseRetire = "retire"
)

var modernRetirementWorkloadPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// ModernRetirement is one application the change removes and the node it ran on.
type ModernRetirement struct {
	WorkloadRef string `json:"workload_ref"`
	NodeRef     string `json:"node_ref"`
}

// ModernChange binds a Modern rollout to the accepted wizard change.
type ModernChange struct {
	RunID         string `json:"run_id"`
	RequestDigest string `json:"request_digest"`
	Operation     string `json:"operation"`
	// CandidateDigest is the hex SHA-256 of the accepted candidate StackSpec
	// as the wizard saved it; the job's wizard receipt carries it.
	CandidateDigest string             `json:"candidate_digest,omitempty"`
	Retirements     []ModernRetirement `json:"retirements,omitempty"`
}

// Validate admits only the three wizard changes and retirements on the two
// Modern nodes, each named once.
func (c ModernChange) Validate() error {
	if strings.TrimSpace(c.RunID) == "" || strings.TrimSpace(c.RequestDigest) == "" {
		return errors.New("a Modern change names its wizard run and request")
	}
	if !slices.Contains([]string{"use_case_add", "use_case_configure", "use_case_remove"}, c.Operation) {
		return fmt.Errorf("a Modern change is not %q", c.Operation)
	}
	if c.Operation != "use_case_remove" && len(c.Retirements) > 0 {
		return errors.New("only a removal retires applications")
	}
	seen := map[string]bool{}
	for _, retirement := range c.Retirements {
		if !modernRetirementWorkloadPattern.MatchString(retirement.WorkloadRef) ||
			(retirement.NodeRef != modernHomeNodeRef && retirement.NodeRef != modernCloudNodeRef) {
			return fmt.Errorf("a Modern retirement names %q on %q", retirement.WorkloadRef, retirement.NodeRef)
		}
		key := retirement.key()
		if seen[key] {
			return fmt.Errorf("a Modern retirement names %s twice", key)
		}
		seen[key] = true
	}
	return nil
}

// RetiresOnCloud reports a change that removes an application from the Cloud.
func (c ModernChange) RetiresOnCloud() bool {
	return slices.ContainsFunc(c.Retirements, func(r ModernRetirement) bool { return r.NodeRef == modernCloudNodeRef })
}

func (r ModernRetirement) key() string { return r.NodeRef + "/" + r.WorkloadRef }

// PayloadValue is the change as the deploy job payload carries it.
func (c ModernChange) PayloadValue() map[string]interface{} {
	retirements := make([]interface{}, 0, len(c.Retirements))
	for _, r := range c.Retirements {
		retirements = append(retirements, map[string]interface{}{"workload_ref": r.WorkloadRef, "node_ref": r.NodeRef})
	}
	value := map[string]interface{}{"run_id": c.RunID, "request_digest": c.RequestDigest, "operation": c.Operation, "retirements": retirements}
	if c.CandidateDigest != "" {
		value["candidate_digest"] = c.CandidateDigest
	}
	return value
}

// ModernChangeReceipt is the wizard receipt of a Modern change job, under
// WizardExtendReceiptKey: the active wizard notice, the ready notification and
// the profile expansion read the same keys an Advanced extension job carries.
// The group is the change's first job; a retry carries the same receipt and
// the readers follow its supersession.
func ModernChangeReceipt(change ModernChange, tenantID, ownerID, stackID, groupJobID string) map[string]any {
	return map[string]any{
		"schema_version": "homelab.wizard-extend-receipt/v1", "operation": change.Operation,
		"run_id": change.RunID, "request_digest": change.RequestDigest, "candidate_digest": change.CandidateDigest,
		"group_job_ids": groupJobID, "tenant_id": tenantID, "owner_id": ownerID, "stack_id": stackID,
		"node_ref": modernHomeNodeRef,
	}
}

// ModernChangeFromPayload reads the change of a deploy job; nil when the job
// is not a later change.
func ModernChangeFromPayload(payload map[string]interface{}) (*ModernChange, error) {
	value, ok := payload[ModernChangeField]
	if !ok || value == nil {
		return nil, nil
	}
	raw := mapFromInterface(value)
	if raw == nil {
		return nil, errors.New("the Modern change of this job is not a record")
	}
	change := ModernChange{RunID: stringFromInterface(raw["run_id"]), RequestDigest: stringFromInterface(raw["request_digest"]), Operation: stringFromInterface(raw["operation"]),
		CandidateDigest: stringFromInterface(raw["candidate_digest"])}
	if list, ok := raw["retirements"].([]interface{}); ok {
		for _, item := range list {
			entry := mapFromInterface(item)
			change.Retirements = append(change.Retirements, ModernRetirement{WorkloadRef: stringFromInterface(entry["workload_ref"]), NodeRef: stringFromInterface(entry["node_ref"])})
		}
	}
	if err := change.Validate(); err != nil {
		return nil, err
	}
	return &change, nil
}

// bindModernChangeHomeIntent addresses the StackSpec Home already holds. A
// later change replaces that document, and StackKits replaces one only by its
// current hash, which PLAN reads from the node before INIT. The controller's
// own file name says nothing about the node's: it differs between a public
// and a local-only StackSpec and between a change and its retry.
func (r *deployRollout) bindModernChangeHomeIntent(ctx context.Context, request *StackKitLifecycleRequest) error {
	if !isModernRollout(r.unifiedSpec) {
		return nil
	}
	change, err := ModernChangeFromPayload(r.job.Snapshot().Payload)
	if err != nil || change == nil {
		return err
	}
	request.inspectCurrentIntent = true
	if request.AddressPrefix != "" || r.cfg.FederationLinks == nil {
		// With an address prefix INIT always writes the same file.
		return nil
	}
	link, err := r.cfg.FederationLinks.GetFederationLink(ctx, request.TenantID, request.StackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read which StackSpec the home server holds: %w", err)
	}
	if held := strings.TrimSpace(link.HomeSpecPath); held != "" {
		request.SpecPath = held
	}
	return nil
}

// retireModernWorkloads is the rollout's first phase. On Home an ordinary
// typed removal runs under Home's own Owner key; on the Cloud Home signs a
// grant for exactly that application and the member removes with it. One
// command id per application and node; data is kept.
//
// Every rollout retires before any node takes a later plan: Home's init and
// generate, the Cloud's plan update and its generate all follow this phase.
// After a failed change no other change starts (the routes answer 409) and
// every retry carries the change and its record (RetryRollout), so the change
// finishes only through its own rollout (StackKits brief, Part 2 "Stop
// points"). A retirement counts as finished only on proof from the node:
//   - StackKits removed the application, or the Cloud answers absent;
//   - Home's last Apply has no placement of the application on Home;
//   - Home never admitted the Cloud, so the Cloud runs nothing.
//
// A retry skips the retirements its record names, also under a repaired
// candidate; the record is stored after each one. A node that holds a plan
// without a matching Apply is a failure here, never a finished retirement.
// A Cloud stopped between its plan update and its key import first finishes
// that import under Home's current plan, then removes.
func retireModernWorkloads(ctx context.Context, sender StackKitCommandSender, jobID string, home StackKitLifecycleRequest, release stackkitrelease.Release, attempt *modernAttempt) error {
	seam := home.modern
	if seam == nil || seam.Change == nil || len(seam.Change.Retirements) == 0 {
		return nil
	}
	change := seam.Change
	if seam.Home.AgentID == "" || seam.Cloud.AgentID == "" {
		return errors.New("the Modern change has no enrolled Home and Cloud agent")
	}
	attempt.begin(modernPhaseRetire)
	if err := persistModernRecord(seam, modernLinkPhaseRetire); err != nil {
		return err
	}
	// A finished retirement belongs to the change, not to one candidate: the
	// node already ran its removal against its last Apply, and a repaired
	// candidate does not undo that. A retry keeps every finished retirement
	// the change still names.
	finished := map[string]bool{}
	if carried := seam.Resume; carried != nil {
		named := map[string]bool{}
		for _, retirement := range change.Retirements {
			named[retirement.key()] = true
		}
		var kept []string
		for _, key := range carried.Retired {
			if named[key] && !finished[key] {
				finished[key] = true
				kept = append(kept, key)
			}
		}
		attempt.note(func(record *ModernRolloutCheckpoint) { record.Retired = kept })
	}
	base := home
	base.modern, base.CandidateSpecJSON, base.InventoryJSON, base.AdvancedTrustBundle, base.ExpectedSpecHash = nil, nil, nil, nil, ""
	base.OwnerApproved = true
	keyRepairs := 0
	step := func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
		request.AgentID, request.NodeRef = node.AgentID, node.NodeRef
		request.Operation = StackKitLifecycleFederationHandoff
		request.HandoffStep, request.HandoffRef, request.HandoffRef2, request.HandoffDocument = name, ref, ref2, document
		if node.NodeRef == modernCloudNodeRef {
			request.SpecPath, request.BoundSpecPath = defaultStackKitSpecPath, ""
		}
		workload := ref2
		if workload == "" {
			workload = ref
		}
		if keyRepairs > 0 {
			// The steps after a key repair are new commands.
			workload += fmt.Sprintf("-k%d", keyRepairs)
		}
		result, err := dispatchModernHandoff(ctx, sender, modernHandoffCommandID(jobID, seam, node, name)+"-"+workload, request, release)
		return result, modernNodeFailure(err, modernLinkPhaseRetire, name, node, modernFailureLinkStep)
	}
	for _, retirement := range change.Retirements {
		key := retirement.key()
		if finished[key] {
			continue
		}
		var err error
		if retirement.NodeRef == modernCloudNodeRef {
			err = retireModernCloudWorkload(seam, base, retirement.WorkloadRef, step)
			if err != nil && strings.Contains(err.Error(), memberRemovalKeyNotImported) && keyRepairs == 0 {
				keyRepairs++
				if err = repairModernMemberKey(ctx, sender, jobID, seam, home, base, release, step); err == nil {
					err = retireModernCloudWorkload(seam, base, retirement.WorkloadRef, step)
				}
			}
		} else {
			err = retireModernHomeWorkload(ctx, sender, jobID, seam, base, release, retirement.WorkloadRef)
			if err != nil && strings.Contains(err.Error(), modernHomeRunsNoPlacement) {
				err = nil
			}
		}
		if err != nil {
			return err
		}
		attempt.note(func(record *ModernRolloutCheckpoint) { record.Retired = append(record.Retired, key) })
		// Stored before the next step: a stop from here on must not run this
		// removal again against a plan the node generates later.
		if err := persistModernRecord(seam, modernLinkPhaseRetire); err != nil {
			return err
		}
	}
	attempt.complete(modernPhaseRetire, nil)
	// Stored before Home's init and generate take the new plan.
	return persistModernRecord(seam, modernLinkPhaseRetire)
}

// retireModernHomeWorkload removes one application from Home with the typed
// removal every kit uses, keeping its data.
func retireModernHomeWorkload(ctx context.Context, sender StackKitCommandSender, jobID string, seam *modernRolloutSeam, base StackKitLifecycleRequest, release stackkitrelease.Release, workload string) error {
	// The removal reads the plan Home generated and its last Apply; nothing
	// is generated first, which would replace the generation that Apply
	// binds to. Before this change's Home phase that plan runs the
	// application.
	request := base
	request.AgentID, request.NodeRef = seam.Home.AgentID, modernHomeNodeRef
	request.Operation, request.WorkloadRef = StackKitLifecycleRemove, workload
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return err
	}
	command, err := stackKitLifecycleCommand(jobID+"-retire-"+modernHomeNodeRef+"-"+workload, request, release)
	if err != nil {
		return err
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, sender, request.TenantID, request.AgentID, command)
	if err != nil {
		return modernNodeFailure(err, modernLinkPhaseRetire, "remove", seam.Home, modernFailureCapability)
	}
	if result == nil || !result.Success {
		detail := ""
		if result != nil {
			detail = ": " + strings.TrimSpace(result.Stderr)
		}
		return &typedStackKitOperationError{Operation: StackKitLifecycleRemove, CommandID: command.CommandId,
			Err: fmt.Errorf("remove %s from Home failed%s", workload, detail)}
	}
	return nil
}

// retireModernCloudWorkload removes the application of a changed homelab from
// the Cloud. A Cloud that Home never admitted or certified runs nothing.
func retireModernCloudWorkload(seam *modernRolloutSeam, base StackKitLifecycleRequest, workload string, step modernHandoffStep) error {
	err := removeModernCloudWorkload(seam, base, workload, step)
	if err != nil && strings.Contains(err.Error(), "member_removal_not_admitted") {
		return nil
	}
	return err
}

// removeModernCloudWorkload asks Home for the grant and has the Cloud remove
// the workload with it (part 1 of the brief).
func removeModernCloudWorkload(seam *modernRolloutSeam, base StackKitLifecycleRequest, workload string, step modernHandoffStep) error {
	grant, err := step(seam.Home, base, stackkitcommand.HandoffMemberRemovalAuthorize, modernCloudNodeRef, workload, nil)
	if err != nil {
		return err
	}
	parsed, err := stackkitcommand.ParseMemberRemovalGrant(grant.Document)
	if err != nil {
		return err
	}
	if parsed.NodeRef != modernCloudNodeRef || parsed.WorkloadRef != workload || parsed.DataDisposition != "retain" {
		return errors.New("the member removal grant Home signed is not the one requested")
	}
	if _, err := step(seam.Cloud, base, stackkitcommand.HandoffMemberWorkloadRemove, workload, "", grant.Document); err != nil {
		return fmt.Errorf("remove %s from the Cloud server: %w", workload, err)
	}
	return nil
}

// The StackKits refusals the retire phase reads: a member that took a plan
// update without the key import that follows it, and a Home whose last Apply
// has no placement of the application there (`stackkit remove --workload`
// reads the Apply of Home's generated plan).
const (
	memberRemovalKeyNotImported = "member_removal_key_not_imported"
	modernHomeRunsNoPlacement   = "has 0 exact local placements"
)

// repairModernMemberKey finishes the key import of a Cloud that stopped
// between its plan update and that import, under Home's current plan: Home
// admits the member again, the member updates to that admission and imports
// the key Home certifies for it. Home's plan changes only after this phase,
// so it still names every application this change has not retired yet, and
// the repair moves the Cloud past none of them.
func repairModernMemberKey(ctx context.Context, sender StackKitCommandSender, jobID string, seam *modernRolloutSeam, home, base StackKitLifecycleRequest, release stackkitrelease.Release, step modernHandoffStep) error {
	stackID, err := committedSpecStackID(home.CandidateSpecJSON)
	if err != nil {
		return err
	}
	homePlanHash, _, err := inspectModernHomePlan(ctx, sender, jobID+"-retire", base, release)
	if err != nil {
		return modernNodeFailure(err, modernLinkPhaseRetire, StackKitLifecyclePlan, seam.Home, modernFailureCapability)
	}
	admission, err := step(seam.Home, base, stackkitcommand.HandoffMemberAdmit, modernCloudNodeRef, "", nil)
	if err != nil {
		return err
	}
	name := stackkitcommand.HandoffMemberUpdatePlan
	updated, err := step(seam.Cloud, base, name, "", "", admission.Document)
	if err != nil {
		return err
	}
	if updated.Link == nil {
		return fmt.Errorf("%s: the %s result carries no link facts", stackkitcommand.LinkReasonFabricMismatch, name)
	}
	if err := stackkitcommand.CheckLinkStepFacts(name, *updated.Link, stackkitcommand.LinkAttempt{
		AdmissionHomeKeyID: admission.HomeKeyID, HomePlanHash: homePlanHash, StackID: stackID, CloudNodeRef: modernCloudNodeRef}); err != nil {
		return err
	}
	certificate, err := step(seam.Home, base, stackkitcommand.HandoffMemberCertify, modernCloudNodeRef, "", updated.Document)
	if err != nil {
		return err
	}
	_, err = step(seam.Cloud, base, stackkitcommand.HandoffMemberImport, "", "", certificate.Document)
	return err
}

// ModernRetirementsFromSpec names, for each retired workload of the installed
// StackSpec, the Modern node its placement put it on: its nodeRefs, else the
// one node of each of its siteRefs. A placement that names no node or a site
// without exactly one node is refused, never read as Home. Each retired
// workload must be absent from the candidate.
func ModernRetirementsFromSpec(before, candidate map[string]interface{}, retired []string) ([]ModernRetirement, error) {
	workloads, _ := before["workloads"].(map[string]interface{})
	kept, _ := candidate["workloads"].(map[string]interface{})
	siteNodes := map[string][]string{}
	nodes, _ := before["nodes"].([]interface{})
	for _, raw := range nodes {
		node, _ := raw.(map[string]interface{})
		id, _ := node["id"].(string)
		site, _ := node["siteRef"].(string)
		if enabled, set := node["enabled"].(bool); id != "" && site != "" && (!set || enabled) {
			siteNodes[site] = append(siteNodes[site], strings.TrimSpace(id))
		}
	}
	retirements := make([]ModernRetirement, 0, len(retired))
	for _, workload := range retired {
		entry, ok := workloads[workload].(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("retired workload %s is not installed", workload)
		}
		if _, stays := kept[workload]; stays {
			return nil, fmt.Errorf("retired workload %s is still in the new setup", workload)
		}
		placement, _ := entry["placement"].(map[string]interface{})
		var refs []string
		nodeRefs, _ := placement["nodeRefs"].([]interface{})
		for _, raw := range nodeRefs {
			node, _ := raw.(string)
			refs = append(refs, strings.TrimSpace(node))
		}
		if len(refs) == 0 {
			siteRefs, _ := placement["siteRefs"].([]interface{})
			for _, raw := range siteRefs {
				site, _ := raw.(string)
				if len(siteNodes[site]) != 1 {
					return nil, fmt.Errorf("retired workload %s is placed on site %q, which does not name exactly one server", workload, site)
				}
				refs = append(refs, siteNodes[site][0])
			}
		}
		if len(refs) == 0 {
			return nil, fmt.Errorf("retired workload %s names no server it runs on", workload)
		}
		for _, node := range refs {
			retirements = append(retirements, ModernRetirement{WorkloadRef: workload, NodeRef: node})
		}
	}
	return retirements, nil
}
