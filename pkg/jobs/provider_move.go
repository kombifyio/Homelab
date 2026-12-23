package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// managedProviderMoveResultKey holds, in the durable job result, which provider
// ended the order without a server and which one takes it over.
const managedProviderMoveResultKey = "managed_provider_move"

// managedServerGenerationResultKey holds the generation a set-up without an
// admitted request works on.
const managedServerGenerationResultKey = "managed_server_generation"

// managedMoveUndecidedSinceResultKey holds the refused generation and since when
// it is not known whether the next provider may get its order. The job gives up
// after managedMoveUndecidedLimit for each generation.
const managedMoveUndecidedSinceResultKey = "managed_provider_move_undecided_since"

const (
	managedProviderMoveResume  = 5 * time.Second
	managedMoveUndecidedResume = 30 * time.Second
	managedMoveUndecidedLimit  = time.Hour
)

// admittedProviderPackageField is the package the set-up admitted for a home.
const admittedProviderPackageField = "admitted_provider_package"

// ManagedProvisionRefusedError reports that a provider turned an order for a
// managed server down. Whatever it made for the order is on record at the lease,
// and releasing the lease removes it.
type ManagedProvisionRefusedError struct {
	LeaseID     string
	OperationID string
	ReasonCode  string
	Cause       error
}

func (e *ManagedProvisionRefusedError) Error() string { return e.Cause.Error() }
func (e *ManagedProvisionRefusedError) Unwrap() error { return e.Cause }

// managedProviderMove is one hand-over of an order. Generation is the attempt
// that failed; the next provider gets the following one.
type managedProviderMove struct {
	Generation  uint64   `json:"generation"`
	LeaseID     string   `json:"lease_id"`
	OperationID string   `json:"operation_id"`
	Failed      []string `json:"failed"`
	To          string   `json:"to"`
}

func managedProviderMoveFromResult(result map[string]interface{}) managedProviderMove {
	var move managedProviderMove
	if raw, err := json.Marshal(result[managedProviderMoveResultKey]); err == nil {
		_ = json.Unmarshal(raw, &move)
	}
	return move
}

// open reports whether the attempt of the request still has to be released.
func (m managedProviderMove) open(request ManagedLeaseRequest) bool {
	return m.LeaseID != "" && m.Generation == request.RuntimeSlotGeneration
}

// ledTo reports whether the move is the one that produced the request.
func (m managedProviderMove) ledTo(request ManagedLeaseRequest) bool {
	return m.LeaseID != "" && m.To != "" && m.To == request.Provider && m.Generation+1 == request.RuntimeSlotGeneration
}

// planManagedProviderMove picks the provider that takes over an order its
// provider ended without a server. It reports false when the failure is of
// another kind or no other provider can take a server now. Everything the
// admission at that provider will ask is asked here, while the refused attempt
// still stands. The error is what stops the move: the plan or a limit of the
// owner, or a wait while neither can be read.
func planManagedProviderMove(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, request ManagedLeaseRequest, cause error) (managedProviderMove, bool, error) {
	var failed *ManagedProvisionRefusedError
	preflight, asks := cfg.RuntimeActions.LeaseManager.(ManagedLeaseAdmissionPreflighter)
	if !errors.As(cause, &failed) || failed.LeaseID == "" || failed.OperationID == "" || !asks ||
		cfg.RuntimeActions.NextManagedProvider == nil || cfg.RuntimeActions.LeaseDecommissioner == nil ||
		cfg.RecordManagedProvider == nil || request.ReplayOnly {
		return managedProviderMove{}, false, nil
	}
	move := managedProviderMove{
		Generation: request.RuntimeSlotGeneration, LeaseID: failed.LeaseID, OperationID: failed.OperationID,
		Failed: slices.Clone(managedProviderMoveFromResult(job.Snapshot().Result).Failed),
	}
	if !slices.Contains(move.Failed, request.Provider) {
		move.Failed = append(move.Failed, request.Provider)
	}
	for skipped := slices.Clone(move.Failed); ; skipped = append(skipped, move.To) {
		if move.To = NextManagedProvider(ctx, cfg.RuntimeActions, request, skipped); move.To == "" {
			return managedProviderMove{}, false, nil
		}
		order := movedManagedRequest(request, move)
		order.OwnOrder, order.Replaces = true, move.LeaseID
		refusal := preflight.PreflightCreateOrBindLease(ctx, order)
		if refusal == nil {
			break
		}
		switch {
		case RefusedByPlan(refusal):
			return managedProviderMove{}, false, refusal
		case RefusedAtProvider(refusal):
			continue
		}
		if wait := waitForUndecidedMove(job, q, move, refusal); wait != nil {
			return managedProviderMove{}, false, wait
		}
		return managedProviderMove{}, false, refusal
	}
	// A home that could not take the next provider keeps the order where it is.
	err := cfg.RecordManagedProvider(ctx, request.TenantID, request.StackID, request.Provider)
	return move, err == nil, nil
}

// NextManagedProvider names the provider that can take the ordered server now,
// leaving out the ones that turned it down. It is empty when none can.
func NextManagedProvider(ctx context.Context, actions RuntimeActions, request ManagedLeaseRequest, failed []string) string {
	if actions.NextManagedProvider == nil {
		return ""
	}
	offeringID := string(monthlyruntime.OfferingIDFromMetadata(request.Metadata))
	ordered, err := monthlyruntime.PackageForRecordedSKU(
		request.Provider, offeringID, request.Metadata[monthlyruntime.MetadataKeyProviderPackage],
	)
	if err != nil {
		return ""
	}
	for skipped := slices.Clone(failed); ; {
		provider := actions.NextManagedProvider(ctx, request.TenantID, offeringID,
			request.Provider, request.Metadata[metadataKeyProviderRegion], skipped)
		if provider == "" || slices.Contains(skipped, provider) {
			return ""
		}
		// The apps of the home were chosen for the memory of the ordered server.
		if next, nextErr := monthlyruntime.PackageForProvider(provider, offeringID); nextErr == nil && next.MemoryMB >= ordered.MemoryMB {
			return provider
		}
		skipped = append(skipped, provider)
	}
}

// RefusedByPlan reports a refusal that every provider would give: the plan or a
// limit of the owner does not carry the order.
func RefusedByPlan(err error) bool {
	var denied *monthlyruntime.CapacityPolicyDenialError
	var abuse *providercontrol.ManagedRuntimeAbuseGuardrailError
	return errors.As(err, &denied) || errors.As(err, &abuse) || errors.Is(err, providercontrol.ErrManagedRuntimeCapacityExceeded)
}

// RefusedAtProvider reports a refusal that holds for this provider only.
func RefusedAtProvider(err error) bool {
	var paused providercontrol.CreateProtectionError
	return errors.As(err, &paused) || errors.Is(err, providercontrol.ErrProviderCreateBlocked) ||
		errors.Is(err, providercontrol.ErrProfileUnavailable)
}

// waitForUndecidedMove keeps a move while it cannot be read whether the next
// provider may get the order. It returns nil when that lasted
// managedMoveUndecidedLimit, which ends the order.
func waitForUndecidedMove(job *Job, q *Queue, move managedProviderMove, cause error) error {
	generation := fmt.Sprintf("%d ", move.Generation)
	noted, sameMove := strings.CutPrefix(stringFromMap(job.Snapshot().Result, managedMoveUndecidedSinceResultKey), generation)
	since, err := time.Parse(time.RFC3339, noted)
	switch {
	case !sameMove || err != nil:
		job.mutateResult(func(result map[string]interface{}) {
			result[managedMoveUndecidedSinceResultKey] = generation + time.Now().UTC().Format(time.RFC3339)
		})
	case time.Since(since) > managedMoveUndecidedLimit:
		return nil
	}
	return managedMoveWait(job, q, move, fmt.Sprintf("%s could not deliver the server. Homelab checks whether %s can take over the order.",
		managedProviderName(move.Failed[len(move.Failed)-1]), managedProviderName(move.To)), managedMoveUndecidedResume, cause)
}

// ownManagedOrder reports whether Homelab sends the order itself: it comes from
// a move of this job and no provider has admitted it yet. Every other order
// needs the request of a person, which the job only repeats.
func ownManagedOrder(job *Job, request ManagedLeaseRequest, move managedProviderMove) bool {
	leaseID := stringFromMap(job.Snapshot().Result, leaseIDField)
	return move.ledTo(request) && !request.ReplayOnly && (leaseID == "" || leaseID == move.LeaseID)
}

// beginManagedProviderMove writes the move down before anything else happens. A
// process that stops afterwards finds it and goes on with the release.
func beginManagedProviderMove(job *Job, q *Queue, move managedProviderMove) error {
	var record map[string]interface{}
	raw, err := json.Marshal(move)
	if err == nil {
		err = json.Unmarshal(raw, &record)
	}
	if err != nil {
		return wrapProvisionCause(StepCreateLease, err, "The order could not move to another provider.")
	}
	job.mutateResult(func(result map[string]interface{}) { result[managedProviderMoveResultKey] = record })
	return managedProviderMoveWait(job, q, move, time.Second, nil)
}

// releaseMovedProvider releases the refused attempt and addresses the order to
// the next provider. Both can be repeated.
func releaseMovedProvider(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, request ManagedLeaseRequest, move managedProviderMove) error {
	if cfg.RuntimeActions.LeaseDecommissioner == nil {
		return wrapProvisionError(StepCreateLease, "managed lease release is not configured", "The order could not move to another provider.")
	}
	_, err := cfg.RuntimeActions.LeaseDecommissioner.DecommissionManagedLeases(ctx, ManagedLeaseDecommissionRequest{
		StackID: request.StackID, TenantID: request.TenantID, OwnerID: request.OwnerID, LeaseID: move.LeaseID,
	})
	var pending *JobWaitError
	if errors.As(err, &pending) {
		return managedProviderMoveWait(job, q, move, managedProviderMoveResume, pending)
	}
	if err != nil {
		return wrapProvisionCause(StepCreateLease, err, "The order could not move to another provider because the first one has not released it.")
	}
	job.mutateResult(func(result map[string]interface{}) {
		result[PreparedManagedLeaseRequestResultKey] = ManagedLeaseRequestPayload(movedManagedRequest(request, move))
	})
	return managedProviderMoveWait(job, q, move, time.Second, nil)
}

// movedManagedRequest is the order of a move at the next provider.
func movedManagedRequest(request ManagedLeaseRequest, move managedProviderMove) ManagedLeaseRequest {
	next := MoveManagedOrder(request, move.To)
	next.RuntimeSlotGeneration = move.Generation + 1
	return next
}

// MoveManagedOrder is the same order at another provider: the same size for the
// same home in the same location, without what names a place or package at the
// first one.
func MoveManagedOrder(request ManagedLeaseRequest, provider string) ManagedLeaseRequest {
	next := request
	next.Provider = provider
	next.Metadata = make(map[string]string, len(request.Metadata))
	for key, value := range request.Metadata {
		if !slices.Contains(managedProviderPlacementKeys, key) {
			next.Metadata[key] = value
		}
	}
	if next.Metadata[metadataKeyProviderID] != "" {
		next.Metadata[metadataKeyProviderID] = provider
	}
	region, _ := monthlyruntime.RegionBesides(request.Provider, request.Metadata[metadataKeyProviderRegion], provider)
	if region != "" {
		next.Metadata[metadataKeyProviderRegion] = region
	}
	return next
}

// confirmManagedProviderMove runs before every create at the provider that took
// over. It refuses a generation this job did not move to itself. Until that
// provider has admitted the order it also records the provider in the home,
// which fails for a home that is being removed.
func confirmManagedProviderMove(ctx context.Context, cfg *ProvisionConfig, job *Job, request ManagedLeaseRequest, move managedProviderMove) error {
	if !move.ledTo(request) || cfg.RecordManagedProvider == nil {
		return wrapProvisionError(StepCreateLease, "prepared managed lease request names a generation this job did not move to", "The admitted managed server identity is inconsistent.")
	}
	if leaseID := stringFromMap(job.Snapshot().Result, leaseIDField); leaseID != "" && leaseID != move.LeaseID {
		return nil
	}
	if err := cfg.RecordManagedProvider(ctx, request.TenantID, request.StackID, request.Provider); err != nil {
		return wrapProvisionCause(StepCreateLease, err, "The order could not move to another provider because the home was changed or removed.")
	}
	return nil
}

// bindCurrentManagedGeneration addresses a repeated set-up to the server the
// home has, or to the next one when that is released: a home whose order moved
// is past generation 1. The job keeps the generation it started with.
func bindCurrentManagedGeneration(ctx context.Context, cfg *ProvisionConfig, job *Job, request *ManagedLeaseRequest) error {
	if bound, err := strconv.ParseUint(stringFromMap(job.Snapshot().Result, managedServerGenerationResultKey), 10, 64); err == nil {
		request.RuntimeSlotGeneration = bound
		return nil
	}
	resolver, ok := cfg.RuntimeActions.LeaseManager.(ManagedRuntimeSlotGenerationResolver)
	if !ok {
		return nil
	}
	current, err := resolver.ResolveManagedRuntimeSlotGeneration(ctx, ManagedRuntimeSlotGenerationRequest{
		TenantID: request.TenantID, StackID: request.StackID, RuntimeSlotKey: request.RuntimeSlotKey,
	})
	if err != nil {
		return wrapProvisionCause(StepCreateLease, err, "The managed server of this home could not be read.")
	}
	request.RuntimeSlotGeneration = current.GenerationOrdinal
	job.mutateResult(func(result map[string]interface{}) {
		result[managedServerGenerationResultKey] = strconv.FormatUint(current.GenerationOrdinal, 10)
	})
	return nil
}

func managedProviderMoveWait(job *Job, q *Queue, move managedProviderMove, resumeAfter time.Duration, cause error) error {
	return managedMoveWait(job, q, move, fmt.Sprintf("%s could not deliver the server. %s takes over the order.",
		managedProviderName(move.Failed[len(move.Failed)-1]), managedProviderName(move.To)), resumeAfter, cause)
}

func managedMoveWait(job *Job, q *Queue, move managedProviderMove, message string, resumeAfter time.Duration, cause error) error {
	job.mutateResult(func(result map[string]interface{}) {
		result["runtime_phase"] = string(RuntimePhaseLeasePending)
		result[leaseIDField] = move.LeaseID
		result[operationIDField] = move.OperationID
	})
	recordManagedProvisionWaitCheckpoint(job, WaitReasonManagedRuntimeProvider)
	q.UpdateProgress(job.ID, 82, message)
	return &JobWaitError{
		Reason: WaitReasonManagedRuntimeProvider, Message: message, ResumeAfter: resumeAfter, Cause: cause,
	}
}

// followManagedProviderMove points the job's own copy of the configuration to
// the provider the admitted request names. After a stop in the middle of a move
// the copy may name either of the two.
func followManagedProviderMove(job *Job, prepared *ManagedLeaseRequest) {
	if prepared == nil {
		return
	}
	move := managedProviderMoveFromResult(job.Snapshot().Result)
	if !move.open(*prepared) && !move.ledTo(*prepared) {
		return
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if spec, ok := job.Payload["spec"].(map[string]interface{}); ok {
		job.Payload = cloneJobMap(job.Payload)
		job.Payload["spec"], _ = RetargetManagedProvider(spec, prepared.Provider)
	}
}

// managedProviderPlacementKeys describe a place or package at one provider and
// mean nothing at another.
var managedProviderPlacementKeys = []string{
	metadataKeyProviderRegion, metadataKeyIONOSDatacenter,
	monthlyruntime.MetadataKeyProviderPackage, monthlyruntime.MetadataKeyProviderExecutionOfferingID,
	admittedProviderPackageField,
}

// managedProviderPlace is one map of a home's configuration the provider
// identity is read from.
type managedProviderPlace struct {
	fields  map[string]interface{}
	managed bool
}

// RetargetManagedProvider returns the stored configuration of a home with its
// managed provider replaced, and whether the configuration names one at all. It
// visits exactly the places the provider identity is read from, so a provider
// named elsewhere, such as a DNS provider, stays. The home keeps its location: a
// region outside the default one becomes the next provider's region there. A
// configuration that names the provider already comes back unchanged.
func RetargetManagedProvider(config map[string]interface{}, provider string) (map[string]interface{}, bool) {
	next := cloneJobMap(config)
	named, moved, region := false, false, ""
	places := managedProviderPlaces(next, false)
	for _, place := range places {
		for _, key := range managedProviderNameKeys {
			if current := rawStringExact(place.fields, key); providercatalog.IsCanonicalProviderID(current) {
				named = true
				if current != provider && region == "" {
					region = managedRegionBesides(places, current, provider)
				}
				moved = moved || current != provider
				place.fields[key] = provider
			}
		}
	}
	if !moved {
		return config, named
	}
	for _, place := range places {
		if place.managed {
			_, ordered := place.fields[metadataKeyProviderRegion]
			_, datacenter := place.fields[metadataKeyIONOSDatacenter]
			for _, key := range managedProviderPlacementKeys {
				delete(place.fields, key)
			}
			if region != "" && (ordered || datacenter) {
				place.fields[metadataKeyProviderRegion] = region
			}
		}
	}
	return next, named
}

// managedRegionBesides is the region at the next provider of the location the
// managed server is ordered in, empty for the default location.
func managedRegionBesides(places []managedProviderPlace, provider, nextProvider string) string {
	for _, place := range places {
		if !place.managed {
			continue
		}
		for _, key := range []string{metadataKeyIONOSDatacenter, metadataKeyProviderRegion} {
			if region, _ := monthlyruntime.RegionBesides(provider, rawStringExact(place.fields, key), nextProvider); region != "" {
				return region
			}
		}
	}
	return ""
}

var managedProviderNameKeys = []string{metadataKeyProviderID, providerField}

// managedProviderPlaces treats a map as the managed server's when the map, its
// options or the configuration around it say so.
func managedProviderPlaces(config map[string]interface{}, managed bool) []managedProviderPlace {
	if len(config) == 0 {
		return nil
	}
	own := []map[string]interface{}{config}
	for _, key := range []string{"metadata", "options"} {
		if nested := nestedPlace(config, key); len(nested) > 0 {
			own = append(own, nested)
		}
	}
	for _, fields := range own {
		managed = managed || rawUsesManagedRuntimeMode(fields)
		for _, key := range managedProviderNameKeys {
			managed = managed || providercatalog.IsCanonicalProviderID(rawStringExact(fields, key))
		}
	}
	places := make([]managedProviderPlace, 0, len(own))
	for _, fields := range own {
		places = append(places, managedProviderPlace{fields: fields, managed: managed})
	}
	for _, key := range []string{"user_config", "stack_spec"} {
		places = append(places, managedProviderPlaces(nestedPlace(config, key), managed)...)
	}
	if raw := interfaceSlice(config["nodes"]); len(raw) > 0 {
		nodes := slices.Clone(raw)
		config["nodes"] = nodes
		for i, item := range nodes {
			if node := mapFromInterface(item); len(node) > 0 {
				nodes[i] = node
				places = append(places, managedProviderPlaces(node, managed)...)
			}
		}
	}
	return places
}

// nestedPlace returns a nested map in the form its changes stay in config.
func nestedPlace(config map[string]interface{}, key string) map[string]interface{} {
	nested := mapFromInterface(config[key])
	if len(nested) > 0 {
		config[key] = nested
	}
	return nested
}

func managedProviderName(providerID string) string {
	switch strings.TrimSpace(providerID) {
	case providercatalog.ProviderIONOS:
		return "IONOS"
	case providercatalog.ProviderCentron:
		return "Centron"
	case providercatalog.ProviderGCP:
		return "Google Cloud"
	default:
		return providerID
	}
}
