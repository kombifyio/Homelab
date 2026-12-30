package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

var homeGraphSpacePattern = regexp.MustCompile(`^spc_[a-f0-9]{24}$`)

// ApplicationHomeGraphReleaseAvailable reports whether the pinned StackKits
// release of the stack lists catalog operation application.home-graph.sync as
// dispatchable. cached reads the release admission the per-inventory reconcile
// already holds; an enqueued run admits the release afresh.
func ApplicationHomeGraphReleaseAvailable(ctx context.Context, tenantID, stackID string, cached bool) error {
	var release *stackkitrelease.Release
	var err error
	if cached {
		release, err = CachedTargetStackKitReleaseForStack(ctx, tenantID, stackID)
	} else {
		release, err = TargetStackKitReleaseForStack(ctx, tenantID, stackID)
	}
	if err != nil {
		return err
	}
	if release == nil {
		return fmt.Errorf("published home graph release unavailable")
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return err
	}
	return catalog.Dispatchable(stackkitcommand.HomeGraphSyncOperationName)
}

// ApplicationHomeGraphSyncRequestForStack reuses the original connector setup
// binding exactly as the connector refresh does (completed setup, canonical
// projection, current node), and turns it into one distinct sync run. The
// graph is not carried: the run reads the latest stored state. A run is
// identified by its original setup, graph revision, waiting restore items and
// the minute, so a second enqueue in the same minute replays the first.
func ApplicationHomeGraphSyncRequestForStack(ctx context.Context, original *controlplane.Job, service *controlplane.ServiceRuntime, spaceID string, revision int64, restoreDigest string, now time.Time) (StackKitLifecycleRequest, error) {
	req, err := homeGraphConnectorRequestForStack(ctx, original, service)
	if err != nil {
		return StackKitLifecycleRequest{}, err
	}
	key := fmt.Sprintf("home-graph:%s:%s:%d:%s:%d", original.ID, spaceID, revision, restoreDigest, now.Unix()/60)
	fingerprint := sha256.Sum256([]byte(key))
	req.Operation, req.OwnerApproved = StackKitLifecycleApplicationHomeGraphSync, false
	req.Connector.HomeGraphSpaceID = spaceID
	req.DurableJobID = StackKitServiceActionJobID(req.TenantID, req.OwnerID, key)
	req.ServiceActionDigest = hex.EncodeToString(fingerprint[:])
	return NormalizeStackKitLifecycleRequest(req)
}

func homeGraphSyncCommand(id string, req StackKitLifecycleRequest, release stackkitrelease.Release, document []byte) (*agentpb.StackKitCommand, error) {
	c, err := stackKitLifecycleCommand(id, req, release)
	if err != nil {
		return nil, err
	}
	c.ApplicationOperationId = connectorOperationID(req)
	if c.ApplicationConnectorRequestJson, err = json.Marshal(req.Connector.Request); err != nil {
		return nil, err
	}
	c.HomeGraphSyncRequest = document
	return c, stackkitcommand.ValidateCommand(c)
}

// runApplicationHomeGraphJob sends the latest stored home graph to the node.
// The command is idempotent (the node converges Home Assistant to the graph and
// writes nothing for an unchanged one), so a re-run after a lost
// acknowledgement or a restart is safe and needs no outcome fence: the stored
// state keeps the restore items until a run with them succeeded.
func runApplicationHomeGraphJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	ctx = contextWithJobAuthorization(ctx, job)
	if cfg.HomeGraph == nil {
		return NewConfigError(fmt.Errorf("home graph store unavailable"))
	}
	if req.Connector == nil || req.Connector.ReleasePin == nil {
		return NewPermanentError(fmt.Errorf("home graph sync requires the original connector binding"))
	}
	spaceID := req.Connector.HomeGraphSpaceID
	state, err := cfg.HomeGraph.GetHomeGraph(ctx, req.TenantID, req.OwnerID, spaceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return NewPermanentError(fmt.Errorf("no home graph is stored for the space"))
	}
	if err != nil {
		return NewResourceError(err)
	}
	// Jobs can outlive a binding change. Never deliver the current graph via
	// a connector selected for an earlier installation.
	if state.ServiceID != "" && state.ServiceID != req.ServiceID {
		return NewPermanentError(fmt.Errorf("home graph job superseded by another service"))
	}
	// A failure is recorded against the revision and restore items this run
	// was built from, so a newer revision or restore stays pending.
	fail := func(code string) {
		if InterruptedByRestart(ctx) {
			return
		}
		_ = cfg.HomeGraph.FailHomeGraphSync(context.WithoutCancel(ctx), req.TenantID, req.OwnerID, spaceID, state.GraphRevision, state.Restore, state.RemoveAreaRefs, code, state.Target())
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		fail("home_graph_connector_unavailable")
		return NewConfigError(err)
	}
	if err = catalog.Dispatchable(stackkitcommand.HomeGraphSyncOperationName); err != nil {
		fail("home_graph_connector_unavailable")
		return NewConfigError(err)
	}
	if _, err = connectorHead(ctx, cfg, req); err != nil {
		fail("home_graph_connector_unavailable")
		return NewPermanentError(err)
	}
	var restore []stackkitcommand.HomeGraphRestoreItem
	if len(state.Restore) != 0 {
		if err = json.Unmarshal(state.Restore, &restore); err != nil {
			fail(controlplane.HomeGraphRequestInvalidCode)
			return NewPermanentError(fmt.Errorf("stored home graph restore list is invalid"))
		}
	}
	var removeAreaRefs []string
	if len(state.RemoveAreaRefs) != 0 {
		if err = json.Unmarshal(state.RemoveAreaRefs, &removeAreaRefs); err != nil {
			fail(controlplane.HomeGraphRequestInvalidCode)
			return NewPermanentError(fmt.Errorf("stored home graph removal list is invalid"))
		}
	}
	node, err := readNodeStackKitRelease(ctx, req.TenantID, req.AgentID)
	if err != nil {
		fail("home_graph_connector_unavailable")
		return NewResourceError(err)
	}
	if !node.HomeGraphInstallation {
		fail("home_graph_installation_unproven")
		return NewPermanentError(fmt.Errorf("home graph projection requires an installation-aware node"))
	}
	// A legacy queue proves no target or carries bare area ids. Consume
	// unsafe removals with a plain projection. Never turn ids into refs.
	consumedRestore, consumedAreas := restore, removeAreaRefs
	reportAreas := state.Installation != "" && node.HomeGraphAreaRemoval && stackkitcommand.SupportsHomeGraphAreaRemoval(catalog)
	if state.Installation == "" {
		restore, removeAreaRefs = nil, nil
	} else if !reportAreas || !state.OffersAreaRemoval(removeAreaRefs, time.Now()) {
		removeAreaRefs = nil
	}
	installation := stackkitcommand.GraphInstallation(state.Installation)
	document, err := stackkitcommand.EncodeHomeGraphSyncRequest(state.Graph, restore, reportAreas, removeAreaRefs, installation, state.AdoptionDigest)
	// A new report replaces every offer. If the selection will not
	// fit with the graph, project without it and account for all of it.
	if err != nil && len(removeAreaRefs) > 0 {
		removeAreaRefs = nil
		document, err = stackkitcommand.EncodeHomeGraphSyncRequest(state.Graph, restore, reportAreas, removeAreaRefs, installation, state.AdoptionDigest)
	}
	if err != nil {
		fail(controlplane.HomeGraphRequestInvalidCode)
		return NewPermanentError(err)
	}
	// The same document is one command, also after a restart.
	digest := sha256.Sum256(document)
	command, err := homeGraphSyncCommand(fmt.Sprintf("%s-sync-%x", job.ID, digest[:8]), req, release, document)
	if err != nil {
		fail("home_graph_apply_failed")
		return NewPermanentError(err)
	}
	response, sendErr := sendStackKitCommandBoundedForTenant(ctx, cfg.Sender, req.TenantID, req.AgentID, command)
	if sendErr != nil || response == nil {
		fail("home_graph_connector_unavailable")
		if sendErr == nil {
			sendErr = fmt.Errorf("home graph result unavailable")
		}
		return NewResourceError(sendErr)
	}
	var result agentpb.StackKitResult
	proto.Merge(&result, response)
	if err = stackkitcommand.ValidateResult(&result, command); err != nil {
		fail("home_graph_apply_failed")
		return NewPermanentError(err)
	}
	if !result.Success {
		code := stackkitcommand.HomeGraphRefusal(&result)
		if code == "" {
			code = "home_graph_apply_failed"
		}
		fail(code)
		return NewPermanentError(fmt.Errorf("home graph sync was refused: %s", code))
	}
	parsed, err := stackkitcommand.ParseHomeGraphSyncResult(command, &result)
	if err != nil {
		fail("home_graph_apply_failed")
		return NewPermanentError(err)
	}
	if len(consumedAreas) > 0 && len(removeAreaRefs) == 0 && len(consumedAreas) <= stackkitcommand.MaxHomeGraphRemoveAreaRefs &&
		parsed.LeadingSystem == "kombify" && state.Installation != "" {
		parsed.AreaRemoval = &stackkitcommand.HomeGraphAreaRemoval{Unconfirmed: len(consumedAreas)}
	}
	stored, err := stackkitcommand.MarshalHomeGraphSyncResult(parsed)
	if err != nil {
		return NewPermanentError(err)
	}
	sent, _ := json.Marshal(consumedRestore)
	consumed, _ := json.Marshal(consumedAreas)
	if err = cfg.HomeGraph.CompleteHomeGraphSync(ctx, req.TenantID, req.OwnerID, spaceID, parsed.Revision, sent, consumed, stored, req.ServiceID, state.Target()); err != nil {
		if errors.Is(err, controlplane.ErrConflict) {
			return NewPermanentError(fmt.Errorf("home graph result superseded"))
		}
		return NewResourceError(err)
	}
	job.replaceResult(map[string]interface{}{"home_graph_revision": parsed.Revision, "home_graph_status": parsed.Status, "home_graph_operations": parsed.Operations})
	q.UpdateProgress(job.ID, 100, "Home graph synchronized with the node")
	return nil
}
