package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// LocalStackKitNodeApplyResultField holds, for each server of a destroy job,
// the Apply its node reported before the first removal was sent to it. The
// removal evidence is bound to that Apply.
const LocalStackKitNodeApplyResultField = "local_stackkit_node_apply"

// localTeardownNodeApply is one entry of LocalStackKitNodeApplyResultField.
// Admission is the digest of the recorded authority it was read for: an entry
// never serves a deletion that was admitted for another Apply. Without an
// Authority the node gave no usable report, and Unread says why.
type localTeardownNodeApply struct {
	Admission string                          `json:"admission"`
	Authority *LocalStackKitTeardownAuthority `json:"authority,omitempty"`
	Unread    string                          `json:"unread,omitempty"`
}

// onServer is the part of the authority that concerns one server.
func (authority LocalStackKitTeardownAuthority) onServer(server LocalStackKitTeardownServerAuthority) LocalStackKitTeardownAuthority {
	authority.Servers = []LocalStackKitTeardownServerAuthority{server}
	return authority
}

func localTeardownAuthorityDigest(authority LocalStackKitTeardownAuthority) (string, error) {
	data, err := json.Marshal(authority)
	if err != nil {
		return "", fmt.Errorf("encode local StackKits teardown authority: %w", err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data)), nil
}

// currentTeardownAuthority is the recorded authority of one server, bound to
// the Apply the server holds now.
//
// Every Apply seals a new request, also one that changes nothing: the request
// contains the time of its generation and of its authorization. A repair, an
// update, or the way back the Guard finishes by itself therefore replaces the
// Apply of the last rollout, and most of them report no applied workloads to
// Homelab. So the node is asked, read-only and before anything is removed,
// for its current Apply, which StackKits returns only after it checked the
// owner's signature on it. The removal evidence must then match that Apply.
//
// A node that gives no report keeps the last binding this job read, else the
// recorded one, and the evidence decides. A report that contradicts the
// recorded home ends the teardown.
func currentTeardownAuthority(ctx context.Context, cfg *ProvisionConfig, job *Job, recorded LocalStackKitTeardownAuthority, release stackkitrelease.Release, commandID string) (LocalStackKitTeardownAuthority, error) {
	none := LocalStackKitTeardownAuthority{}
	admission, err := localTeardownAuthorityDigest(recorded)
	if err != nil {
		return none, err
	}
	apply, unread, err := readTeardownNodeApply(ctx, cfg.StackKitCommander, recorded, release, commandID)
	if err != nil {
		return none, err
	}
	entry := localTeardownNodeApply{Admission: admission, Unread: unread}
	current := recorded
	if apply != nil {
		if current, err = recorded.boundToNodeApply(apply); err != nil {
			return none, err
		}
		entry.Authority = &current
	} else if stored, ok, err := storedTeardownAuthority(job, recorded); err != nil {
		return none, err
	} else if ok {
		return stored, nil
	}
	serverID := recorded.Servers[0].ServerID
	job.mutateResult(func(result map[string]interface{}) {
		entries := map[string]interface{}{}
		for key, value := range mapFromInterface(result[LocalStackKitNodeApplyResultField]) {
			entries[key] = value
		}
		entries[serverID] = entry
		result[LocalStackKitNodeApplyResultField] = entries
	})
	return current, nil
}

// readTeardownNodeApply asks the node for its current Apply. unread names why
// it holds none. An unfinished StackKits update and an unreadable release
// record stop this read before it is sent but not the removal
// (allowedOverUnknownPlan), so they count as unread. Any other error means the
// server could not be asked, so it cannot be sent a removal either.
func readTeardownNodeApply(ctx context.Context, sender StackKitCommandSender, authority LocalStackKitTeardownAuthority, release stackkitrelease.Release, commandID string) (apply map[string]interface{}, unread string, err error) {
	server := authority.Servers[0]
	// Offline: the removal does not need a healthy home, only its signed Apply.
	request, err := NormalizeStackKitLifecycleRequest(StackKitLifecycleRequest{
		StackID: authority.KitDeploymentID, StackKitInstanceID: authority.StackKitInstanceID,
		TenantID: authority.TenantID, OwnerID: authority.OwnerID, AgentID: server.AgentID,
		Operation: StackKitLifecycleVerify, Offline: true, StackKit: authority.StackKit,
		NodeRef: server.Workloads[0].NodeRef, SpecPath: authority.SpecPath, WorkingDirectory: authority.WorkingDirectory,
	})
	if err != nil {
		return nil, "", err
	}
	command, result, err := sendStackKitLifecycleCommand(ctx, sender, commandID, request, release, "")
	if errors.Is(err, ErrStackKitsUpgradeUnfinished) || errors.Is(err, errNodeStackKitsReleaseUnread) {
		return nil, boundedRedactedNodeStderr(err.Error(), localRemovalStderrBriefBound), nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read the server's current Apply before its removal: %w", err)
	}
	if err := stackkitcommand.ValidateResult(result, command); err != nil {
		return nil, boundedRedactedNodeStderr(err.Error(), localRemovalStderrBriefBound), nil
	}
	if !result.Success {
		return nil, fmt.Sprintf("exit code %d: %s", result.ExitCode, boundedRedactedNodeStderr(result.Stderr, localRemovalStderrBriefBound)), nil
	}
	normalized, err := normalizeStackKitLifecycleResult(request, result)
	if err != nil {
		return nil, boundedRedactedNodeStderr(err.Error(), localRemovalStderrBriefBound), nil
	}
	report := mapFromInterface(mapFromInterface(normalized["command_result"])["data"])
	apply = sanitizedStackKitApplySummary(normalized)
	if workloads, listed := apply["appliedWorkloads"].([]interface{}); !listed || len(workloads) == 0 ||
		stringFromInterface(report["schemaVersion"]) != "stackkit.verify-result/v1" ||
		stringFromInterface(report["planHash"]) != stringFromInterface(apply["planHash"]) {
		return nil, "the verify report names no applied workloads of its plan", nil
	}
	return apply, "", nil
}

// boundToNodeApply binds the recorded authority of one server to the Apply its
// node reported. The report changes neither the home, the server and its agent
// nor where its workloads run: each recorded node keeps a workload and no other
// Site, node or channel appears. The same plan renders the same workloads and
// artifacts (its hash covers the StackKits build that renders it); only another
// plan may change them.
func (authority LocalStackKitTeardownAuthority) boundToNodeApply(apply map[string]interface{}) (LocalStackKitTeardownAuthority, error) {
	none := LocalStackKitTeardownAuthority{}
	server := authority.Servers[0]
	type place struct{ site, node, channel string }
	placeOf := func(workload LocalStackKitTeardownWorkloadAuthority) place {
		return place{workload.SiteRef, workload.NodeRef, workload.ExecutionChannelRef}
	}
	bindings, covered := []LocalStackKitTeardownNodeBinding{}, map[place]bool{}
	for _, workload := range server.Workloads {
		bindings = append(bindings, LocalStackKitTeardownNodeBinding{NodeRef: workload.NodeRef, ServerID: server.ServerID, AgentID: server.AgentID})
		covered[placeOf(workload)] = false
	}
	servers, err := appliedWorkloadServers(apply["appliedWorkloads"], portinventory.TeardownSnapshot{}, bindings, authority.StackKit)
	if err != nil {
		return none, fmt.Errorf("the server's current Apply does not match this home: %w", err)
	}
	for _, workload := range servers[0].Workloads {
		if _, known := covered[placeOf(workload)]; !known {
			return none, errors.New("the server's current Apply places a workload where this home has none")
		}
		covered[placeOf(workload)] = true
	}
	for _, kept := range covered {
		if !kept {
			return none, errors.New("the server's current Apply does not cover every node of this home")
		}
	}
	current := authority
	current.Servers = servers
	current.PlanHash = stringFromInterface(apply["planHash"])
	current.AppliedRequestDigest = stringFromInterface(apply["appliedRequestDigest"])
	if err := current.Validate(); err != nil {
		return none, fmt.Errorf("the server's current Apply is invalid: %w", err)
	}
	identity := func(workload LocalStackKitTeardownWorkloadAuthority) string {
		return localTeardownWorkloadKey(workload) + "\x00" + workload.RuntimeOwnerRef
	}
	if current.PlanHash == authority.PlanHash && !slices.EqualFunc(server.Workloads, servers[0].Workloads,
		func(left, right LocalStackKitTeardownWorkloadAuthority) bool {
			return identity(left) == identity(right) && slices.Equal(left.ArtifactDigests, right.ArtifactDigests)
		}) {
		return none, errors.New("the server's current Apply names other workloads or artifacts under the plan of the recorded one")
	}
	return current, nil
}

// storedTeardownAuthority is the binding this job read for the server at the
// same admission; false when it holds none.
func storedTeardownAuthority(job *Job, recorded LocalStackKitTeardownAuthority) (LocalStackKitTeardownAuthority, bool, error) {
	none, server := LocalStackKitTeardownAuthority{}, recorded.Servers[0]
	raw, exists := mapFromInterface(job.Snapshot().Result[LocalStackKitNodeApplyResultField])[server.ServerID]
	if !exists {
		return none, false, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return none, false, fmt.Errorf("encode the server's recorded Apply: %w", err)
	}
	var entry localTeardownNodeApply
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entry); err != nil {
		return none, false, fmt.Errorf("decode the server's recorded Apply: %w", err)
	}
	admission, err := localTeardownAuthorityDigest(recorded)
	if err != nil {
		return none, false, err
	}
	if entry.Authority == nil || entry.Admission != admission {
		return none, false, nil
	}
	if err := entry.Authority.Validate(); err != nil {
		return none, false, err
	}
	stored := *entry.Authority
	if stored.KitDeploymentID != recorded.KitDeploymentID || stored.StackKitInstanceID != recorded.StackKitInstanceID ||
		stored.TenantID != recorded.TenantID || stored.OwnerID != recorded.OwnerID || stored.StackKit != recorded.StackKit ||
		len(stored.Servers) != 1 || stored.Servers[0].ServerID != server.ServerID || stored.Servers[0].AgentID != server.AgentID {
		return none, false, errors.New("the server's recorded Apply belongs to another home")
	}
	return stored, true, nil
}
