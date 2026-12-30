package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

var ErrHomeGraphAdoptionStale = errors.New("adoption graph changed; inventory again")

type HomeGraphAdoption struct {
	ServiceID string
	JobID     string
	Status    string
	ErrorCode string
	Result    json.RawMessage
}

func (o *Orchestrator) EnqueueHomeGraphAdoption(ctx context.Context, tenantID, ownerID, spaceID, serviceID string, document json.RawMessage) (string, error) {
	if o == nil || o.jobStore == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	store := o.homeGraphStore()
	if store == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	request, header, err := stackkitcommand.DecodeHomeGraphAdoptionRequest(document)
	if err != nil || header.SpaceID != spaceID {
		return "", controlplane.ErrConflict
	}
	state, err := store.GetHomeGraph(ctx, tenantID, ownerID, spaceID)
	if err != nil {
		if !errors.Is(err, controlplane.ErrNotFound) {
			return "", err
		}
		if !request.BeforeFirstProjection(header) {
			return "", ErrHomeGraphAdoptionStale
		}
	} else if state.GraphRevision != header.Revision || request.Installation != stackkitcommand.GraphInstallation(state.Installation) || request.AdoptionDigest != state.AdoptionDigest || !stackkitcommand.SameHomeGraphContent(state.Graph, request.Graph) {
		return "", ErrHomeGraphAdoptionStale
	}
	if serviceID == "" && state != nil {
		serviceID = state.ServiceID
	}
	if request.Mode == "network" && state != nil && state.ServiceID != "" && serviceID != state.ServiceID {
		return "", ErrHomeGraphAdoptionStale
	}
	target, err := o.homeGraphAdoptionTarget(ctx, tenantID, ownerID, serviceID)
	if err != nil {
		return "", err
	}
	if target == nil {
		return "", ErrHomeGraphNoConnector
	}
	if target.MutationLock.Locked() {
		return "", fmt.Errorf("%w: %w", ErrHomeGraphFenced, controlplane.ErrConflict)
	}
	runtimeStore, ok := o.cfg.StackStore.(interface {
		controlplane.ServiceRuntimeStore
		controlplane.ServiceEventReader
	})
	serviceJobs, okJobs := o.jobStore.(controlplane.ServiceOperationJobStore)
	if !ok || !okJobs {
		return "", ErrStackKitLifecycleUnavailable
	}
	head, err := runtimeStore.ReadServiceEventHead(ctx, tenantID, target.ID)
	if err != nil {
		return "", err
	}
	originalID, _ := head.Service.Metadata["application_connector_job_id"].(string)
	original, err := serviceJobs.GetServiceOperationJob(ctx, tenantID, head.Service.StackID, target.ID, originalID)
	if err != nil {
		return "", err
	}
	req, err := jobs.ApplicationHomeGraphAdoptionRequestForStack(ctx, original, head.Service, spaceID, header.Revision, document, time.Now())
	if err != nil {
		return "", err
	}
	if req.TenantID != tenantID || req.OwnerID != ownerID {
		return "", controlplane.ErrNotFound
	}
	if err = o.authorizeApplicationConnector(ctx, req); err != nil {
		return "", err
	}
	if request.Mode == "apply" {
		reader, ok := o.jobStore.(controlplane.ServiceActionReader)
		if !ok {
			return "", ErrStackKitLifecycleUnavailable
		}
		latest, readErr := reader.LatestServiceAction(ctx, tenantID, req.StackID, req.ServiceID, req.ServiceActionDigest)
		if readErr != nil && !errors.Is(readErr, controlplane.ErrNotFound) {
			return "", readErr
		}
		if readErr == nil {
			id, replay, matchErr := adoptionAttempt(req, latest)
			if matchErr != nil || replay {
				return id, matchErr
			}
			attempt, err := controlplane.ServiceActionAttempt(latest)
			if err != nil {
				return "", err
			}
			if id != latest.ID {
				if attempt == math.MaxInt32 {
					return "", controlplane.ErrConflict
				}
				attempt++
			}
			req.ServiceActionAttempt = attempt
			req.DurableJobID = id
		}
	}
	competing, err := serviceJobs.FindUnresolvedServiceJob(ctx, tenantID, req.StackID, target.ID, req.DurableJobID)
	if err != nil {
		return "", err
	}
	if competing != "" {
		return "", fmt.Errorf("%w: %w", ErrHomeGraphFenced, controlplane.ErrConflict)
	}
	if err = jobs.ApplicationHomeGraphAdoptionReleaseAvailable(ctx, tenantID, req.StackID); err != nil {
		return "", err
	}
	id, err := o.EnqueueStackKitLifecycle(ctx, req)
	if err == nil || request.Mode != "apply" {
		return id, err
	}
	// A racing confirmation may have started the exact reservation in
	// between the queue check and dispatch. Only return the job we can
	// prove is already admitted. A reservation alone can still be stranded.
	existing, readErr := serviceJobs.GetServiceOperationJob(ctx, tenantID, req.StackID, req.ServiceID, req.DurableJobID)
	if readErr == nil && existing != nil && existing.ID == req.DurableJobID &&
		(existing.State != persistentStatePending || o.StackKitLifecycleJobQueued(existing.ID)) &&
		jobs.MatchesStackKitServiceActionReceipt(existing.Result, req) {
		if _, _, matchErr := adoptionAttempt(req, existing); matchErr == nil {
			return existing.ID, nil
		}
	}
	return "", err
}

// A second confirmation may continue a backup that never reached a room
// write. The request, digest and node's reservation stay identical. Only
// the queue attempt changes. Racing confirmations of the same predecessor
// reserve the same ID under the normal service fence.
func adoptionAttempt(req jobs.StackKitLifecycleRequest, previous *controlplane.Job) (string, bool, error) {
	if previous == nil || previous.ID == "" || req.Connector == nil || previous.StackID != req.StackID ||
		previous.Payload["service_id"] != req.ServiceID || previous.Payload["service_action_digest"] != req.ServiceActionDigest ||
		previous.Payload["durable_job_id"] != previous.ID {
		return "", false, controlplane.ErrConflict
	}
	binding, ok := adoptionBinding(previous, req.TenantID, req.OwnerID, req.Connector.HomeGraphSpaceID)
	if !ok || binding.OriginalOperationID == "" || binding.OriginalOperationID != req.Connector.OriginalOperationID {
		return "", false, controlplane.ErrConflict
	}
	if unresolved := previous.Result["connector_outcome_unresolved"]; unresolved != nil && unresolved != false {
		return "", false, fmt.Errorf("%w: %w", ErrHomeGraphFenced, controlplane.ErrConflict)
	}
	if previous.Result[jobs.HomeGraphAdoptionErrorCodeResultField] == controlplane.HomeGraphBackupPendingCode &&
		verifiedBackupRefusal(previous, binding, req.OwnerID, req.ServiceID) &&
		jobs.MatchesStackKitServiceActionReceipt(previous.Result, req) {
		next := "home-graph-adoption:after:" + previous.ID + ":" + req.ServiceActionDigest
		return jobs.StackKitServiceActionJobID(req.TenantID, req.OwnerID, next), false, nil
	}
	// Only the normal reservation path can recover a pending job after
	// a restart. Never re-dispatch an uncertain, completed or cancelled run.
	return previous.ID, previous.State != persistentStatePending, nil
}

func (o *Orchestrator) homeGraphAdoptionTarget(ctx context.Context, tenantID, ownerID, serviceID string) (*controlplane.ServiceRuntime, error) {
	if serviceID == "" {
		return o.homeGraphTargetService(ctx, tenantID, ownerID)
	}
	stacks, ok := o.cfg.StackStore, o.cfg.StackStore != nil
	services, okServices := o.cfg.StackStore.(controlplane.ServiceRuntimeStore)
	if !ok || !okServices {
		return nil, ErrStackKitLifecycleUnavailable
	}
	all, err := stacks.ListStacksByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, stack := range all {
		if stack.OwnerSubjectID != ownerID {
			continue
		}
		rows, err := services.ListServiceRuntimes(ctx, tenantID, stack.ID, "")
		if err != nil {
			return nil, err
		}
		for i := range rows {
			projection, _ := rows[i].Metadata["application_connector"].(map[string]any)
			if rows[i].ID == serviceID && rows[i].ServiceKey == "smart-home" && projection["status"] == "active" {
				return &rows[i], nil
			}
		}
	}
	return nil, controlplane.ErrNotFound
}

// Bind every status, including pending and failed, to its original household.
// The recovery payload is internal. Only the adoption result leaves this package.
func adoptionBinding(job *controlplane.Job, tenantID, ownerID, spaceID string) (jobs.ApplicationConnectorBinding, bool) {
	var binding jobs.ApplicationConnectorBinding
	if job == nil || job.TenantID != tenantID || job.Type != string(jobs.JobTypeStackKitLifecycle) ||
		job.Payload["operation"] != jobs.StackKitLifecycleApplicationHomeGraphAdopt || job.Payload["owner_id"] != ownerID {
		return binding, false
	}
	raw, err := json.Marshal(job.Payload["connector_binding"])
	if err != nil || json.Unmarshal(raw, &binding) != nil || binding.HomeGraphSpaceID != spaceID {
		return binding, false
	}
	return binding, true
}

func (o *Orchestrator) HomeGraphAdoptionStatus(ctx context.Context, tenantID, ownerID, spaceID, jobID string) (*HomeGraphAdoption, error) {
	if o == nil || o.jobStore == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	job, err := o.jobWithPayload(ctx, tenantID, jobID)
	if err != nil {
		return nil, err
	}
	binding, ok := adoptionBinding(job, tenantID, ownerID, spaceID)
	if !ok || job.ID != jobID {
		return nil, controlplane.ErrNotFound
	}
	serviceID, ok := job.Payload["service_id"].(string)
	if !ok || serviceID == "" {
		return nil, controlplane.ErrNotFound
	}
	out := &HomeGraphAdoption{ServiceID: serviceID, JobID: job.ID, Status: "pending"}
	switch canonicalEnrollmentJobState(job.State) {
	case string(jobs.JobStateCompleted):
		if job.Result[jobs.HomeGraphAdoptionSpaceResultField] != spaceID ||
			job.Result[jobs.HomeGraphAdoptionOwnerResultField] != ownerID {
			return nil, fmt.Errorf("adoption result binding incomplete")
		}
		out.Result, err = json.Marshal(job.Result[jobs.HomeGraphAdoptionResultField])
		if err != nil || string(out.Result) == "null" {
			return nil, fmt.Errorf("adoption result incomplete")
		}
		out.Status = "completed"
	case string(jobs.JobStateFailed):
		out.Status = "failed"
		out.ErrorCode, _ = job.Result[jobs.HomeGraphAdoptionErrorCodeResultField].(string)
		switch out.ErrorCode {
		case controlplane.HomeGraphBackupPendingCode, controlplane.HomeGraphBackupFailedCode:
			// A pending backup invites reconfirmation and both codes promise
			// that no room was touched. Require the admission receipt for that.
			if !verifiedBackupRefusal(job, binding, ownerID, serviceID) {
				out.ErrorCode = "home_graph_adoption_failed"
			}
		case "":
			out.ErrorCode = "home_graph_adoption_failed"
		}
	case string(jobs.JobStateRunning):
		out.Status = "running"
	case string(jobs.JobStatePending), string(jobs.JobStateWaiting):
		out.Status = "pending"
	default: // canceled, cancelled, or an unrecognised terminal state
		out.Status = "failed"
		out.ErrorCode = "home_graph_adoption_failed"
	}
	return out, nil
}

func verifiedBackupRefusal(job *controlplane.Job, binding jobs.ApplicationConnectorBinding, ownerID, serviceID string) bool {
	digest, _ := job.Payload["service_action_digest"].(string)
	instance, _ := job.Payload["stackkit_instance_id"].(string)
	serviceKey, _ := job.Payload["service_key"].(string)
	if job.State != string(jobs.JobStateFailed) || digest == "" || instance == "" || serviceKey != "smart-home" ||
		binding.OriginalOperationID == "" || job.Payload["durable_job_id"] != job.ID ||
		job.Result[jobs.HomeGraphAdoptionSpaceResultField] != binding.HomeGraphSpaceID ||
		job.Result[jobs.HomeGraphAdoptionOwnerResultField] != ownerID ||
		job.Result[jobs.HomeGraphAdoptionResultField] != nil {
		return false
	}
	if unresolved := job.Result["connector_outcome_unresolved"]; unresolved != nil && unresolved != false {
		return false
	}
	return jobs.MatchesStackKitServiceActionReceipt(job.Result, jobs.StackKitLifecycleRequest{
		StackID: job.StackID, StackKitInstanceID: instance, ServiceID: serviceID, ServiceKey: serviceKey,
		ServiceActionDigest: digest, Operation: jobs.StackKitLifecycleApplicationHomeGraphAdopt,
	})
}
