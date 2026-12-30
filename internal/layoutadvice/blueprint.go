package layoutadvice

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// BlueprintRequest contains only owner choices. The service supplies the
// existing intent and measured inventory from the authenticated deployment.
type BlueprintRequest struct {
	StackID           string                            `json:"stack_id,omitempty"`
	ServerID          string                            `json:"server_id,omitempty"`
	Blueprint         json.RawMessage                   `json:"blueprint,omitempty"`
	Profile           *specv2.BlueprintProfileSelection `json:"profile,omitempty"`
	PublicationDigest string                            `json:"publication_digest,omitempty"`
	Binding           json.RawMessage                   `json:"binding,omitempty"`
}

// UnmarshalJSON keeps names case-sensitive and rejects duplicate, unknown or
// null inputs before any target lookup. Keep the uploaded document as data.
func (r *BlueprintRequest) UnmarshalJSON(data []byte) error {
	type wire BlueprintRequest
	var request wire
	var fields map[string]json.RawMessage
	if jsonv2.Unmarshal(data, &request, jsonv2.RejectUnknownMembers(true)) != nil ||
		json.Unmarshal(data, &fields) != nil || len(fields) == 0 {
		return specv2.ErrBlueprintInput
	}
	for _, value := range fields {
		if string(value) == "null" {
			return specv2.ErrBlueprintInput
		}
	}
	*r = BlueprintRequest(request)
	return nil
}

type blueprintChecker interface {
	PreviewBlueprint(context.Context, specv2.BlueprintPreviewRequest) (specv2.BlueprintPreview, error)
}

type blueprintGalleryChecker interface {
	InspectBlueprintGallery(context.Context) (specv2.BlueprintGalleryReport, error)
}

type blueprintForkChecker interface {
	PrepareBlueprintFork(context.Context, specv2.BlueprintForkRequest) (specv2.BlueprintForkResult, error)
}

// BlueprintGalleryEntry adds deterministic fork lineage to one signed listing.
type BlueprintGalleryEntry struct {
	specv2.BlueprintGalleryListing
	Ancestors []specv2.BlueprintPublication `json:"ancestors,omitempty"`
}

// BlueprintGalleryView separates community gallery trust from official profiles
// and private file exchange so unavailability never disables the rest.
type BlueprintGalleryView struct {
	Available    bool                               `json:"available"`
	Reason       string                             `json:"reason,omitempty"`
	CLIVersion   string                             `json:"cli_version,omitempty"`
	Trust        *specv2.BlueprintGalleryTrust      `json:"trust,omitempty"`
	Entries      []BlueprintGalleryEntry            `json:"entries"`
	AffectedHome *specv2.BlueprintPublicationNotice `json:"affected_home,omitempty"`
	Warning      string                             `json:"warning,omitempty"`
	Profiles     []stackkitrelease.BlueprintProfile `json:"profiles"`
}

// BlueprintForkInput accepts only portable blueprint or profile inputs plus
// attribution metadata. Hardware inventory and local bindings are rejected.
type BlueprintForkInput struct {
	Blueprint json.RawMessage                   `json:"blueprint,omitempty"`
	Profile   *specv2.BlueprintProfileSelection `json:"profile,omitempty"`
	Publisher string                            `json:"publisher"`
	ID        string                            `json:"id"`
	Version   string                            `json:"version"`
	License   string                            `json:"license"`
	ForkOf    string                            `json:"fork_of,omitempty"`
}

// UnmarshalJSON keeps names case-sensitive and rejects unknown or null inputs.
func (r *BlueprintForkInput) UnmarshalJSON(data []byte) error {
	type wire BlueprintForkInput
	var request wire
	var fields map[string]json.RawMessage
	if jsonv2.Unmarshal(data, &request, jsonv2.RejectUnknownMembers(true)) != nil ||
		json.Unmarshal(data, &fields) != nil || len(fields) == 0 {
		return specv2.ErrBlueprintInput
	}
	for _, value := range fields {
		if string(value) == "null" {
			return specv2.ErrBlueprintInput
		}
	}
	*r = BlueprintForkInput(request)
	return nil
}

// BlueprintGallery reads the operator's signed community index alongside the
// pinned release's official profiles. Missing gallery trust degrades cleanly.
func (s *Service) BlueprintGallery(ctx context.Context, scope Scope) (BlueprintGalleryView, error) {
	if s == nil {
		return BlueprintGalleryView{}, ErrUnavailable
	}
	if strings.TrimSpace(scope.OwnerID) == "" || strings.TrimSpace(scope.TenantID) == "" {
		return BlueprintGalleryView{}, ErrStackNotFound
	}
	view := BlueprintGalleryView{
		Entries:  []BlueprintGalleryEntry{},
		Profiles: []stackkitrelease.BlueprintProfile{},
	}
	if s.Catalog != nil {
		if catalog, err := s.Catalog(); err == nil {
			view.CLIVersion = catalog.Release.Version
			if len(catalog.BlueprintProfiles) > 0 {
				view.Profiles = catalog.BlueprintProfiles
			}
		}
	}
	checker, ok := s.Checker.(blueprintGalleryChecker)
	if !ok {
		view.Reason = "gallery_unavailable"
		return view, nil
	}
	report, err := checker.InspectBlueprintGallery(ctx)
	if err != nil {
		if errors.Is(err, specv2.ErrBlueprintGalleryUnavailable) ||
			errors.Is(err, specv2.ErrBlueprintUnsupported) ||
			errors.Is(err, context.DeadlineExceeded) {
			view.Reason = "gallery_unavailable"
			return view, nil
		}
		return BlueprintGalleryView{}, err
	}
	trust := report.BlueprintGalleryTrust
	view.Available = true
	view.Trust = &trust
	view.AffectedHome = report.AffectedHome
	view.Warning = report.Warning
	view.Entries = resolveGalleryAncestors(report.Entries)
	return view, nil
}

func resolveGalleryAncestors(listings []specv2.BlueprintGalleryListing) []BlueprintGalleryEntry {
	entries := make([]BlueprintGalleryEntry, 0, len(listings))
	byDigest := make(map[string]specv2.BlueprintPublication, len(listings))
	for _, listing := range listings {
		byDigest[listing.Digest] = listing.Publication
		entry := BlueprintGalleryEntry{BlueprintGalleryListing: listing}
		parent := listing.Publication.ForkOf
		visited := map[string]bool{listing.Digest: true}
		for parent != "" && !visited[parent] {
			visited[parent] = true
			ancestor, found := byDigest[parent]
			if !found {
				break
			}
			entry.Ancestors = append(entry.Ancestors, ancestor)
			parent = ancestor.ForkOf
		}
		entries = append(entries, entry)
	}
	return entries
}

// ForkBlueprint prepares canonical data-only publication metadata for review.
// It never signs, uploads or touches local inventory or private bindings.
func (s *Service) ForkBlueprint(ctx context.Context, scope Scope, input BlueprintForkInput) (specv2.BlueprintForkResult, error) {
	var none specv2.BlueprintForkResult
	if s == nil {
		return none, ErrUnavailable
	}
	checker, ok := s.Checker.(blueprintForkChecker)
	if !ok {
		return none, ErrUnavailable
	}
	if strings.TrimSpace(scope.OwnerID) == "" || strings.TrimSpace(scope.TenantID) == "" {
		return none, ErrStackNotFound
	}
	input.Publisher = strings.TrimSpace(input.Publisher)
	input.ID = strings.TrimSpace(input.ID)
	input.Version = strings.TrimSpace(input.Version)
	input.License = strings.TrimSpace(input.License)
	input.ForkOf = strings.TrimSpace(input.ForkOf)
	if _, err := s.blueprintSource(BlueprintRequest{Blueprint: input.Blueprint, Profile: input.Profile}); err != nil {
		return none, err
	}
	if input.Publisher == "" || input.ID == "" || input.Version == "" || input.License == "" {
		return none, specv2.ErrBlueprintInput
	}
	if input.ForkOf != "" && !specv2.IsBlueprintDigest(input.ForkOf) {
		return none, specv2.ErrBlueprintInput
	}
	result, err := checker.PrepareBlueprintFork(ctx, specv2.BlueprintForkRequest{
		Blueprint: input.Blueprint,
		Profile:   input.Profile,
		Publisher: input.Publisher,
		ID:        input.ID,
		Version:   input.Version,
		License:   input.License,
		ForkOf:    input.ForkOf,
	})
	if errors.Is(err, specv2.ErrBlueprintUnsupported) || errors.Is(err, context.DeadlineExceeded) {
		return none, ErrUnavailable
	}
	return result, err
}

// PreviewBlueprint is read-only. A preview never accepts or dispatches a change.
func (s *Service) PreviewBlueprint(ctx context.Context, scope Scope, request BlueprintRequest) (specv2.BlueprintPreview, error) {
	var none specv2.BlueprintPreview
	if s == nil || s.Stacks == nil || s.Servers == nil || s.Workers == nil {
		return none, ErrUnavailable
	}
	checker, ok := s.Checker.(blueprintChecker)
	if !ok {
		return none, ErrUnavailable
	}
	if strings.TrimSpace(scope.OwnerID) == "" || strings.TrimSpace(scope.TenantID) == "" {
		return none, ErrStackNotFound
	}
	request.StackID, request.ServerID = strings.TrimSpace(request.StackID), strings.TrimSpace(request.ServerID)
	if (request.StackID == "") == (request.ServerID == "") {
		return none, specv2.ErrBlueprintInput
	}
	version, err := s.blueprintSource(request)
	if err != nil {
		return none, err
	}
	input, spec, kit, err := s.blueprintTarget(ctx, scope, request)
	if err != nil {
		return none, err
	}
	binding, err := request.localBinding(kit)
	if err != nil {
		return none, err
	}
	snapshot := unifier.LayoutSnapshot(input)
	seen := map[string]bool{}
	for _, node := range snapshot.Nodes {
		if node.SpecNodeRef == "" || seen[node.SpecNodeRef] {
			return none, ErrSelectionMismatch
		}
		seen[node.SpecNodeRef] = true
		if node.State != layout.NodeConnected {
			return none, ErrUnavailable
		}
	}
	preview, err := checker.PreviewBlueprint(ctx, specv2.BlueprintPreviewRequest{
		Blueprint: request.Blueprint, Profile: request.Profile, PublicationDigest: strings.TrimSpace(request.PublicationDigest),
		Binding: binding, Current: spec, Inventory: blueprintInventory(snapshot),
	})
	if errors.Is(err, specv2.ErrBlueprintUnsupported) || errors.Is(err, context.DeadlineExceeded) {
		return none, ErrUnavailable
	}
	if err != nil {
		return none, err
	}
	if preview.Kit != kit || preview.NewHome != (spec == nil) || (version != "" && strings.TrimPrefix(preview.CLIVersion, "v") != strings.TrimPrefix(version, "v")) {
		return none, ErrUnavailable
	}
	if preview.Candidate != nil && !scope.WikiAdmitted {
		before, err := json.Marshal(spec)
		if err != nil {
			return none, err
		}
		after, err := json.Marshal(preview.Candidate)
		if err != nil {
			return none, err
		}
		if same, err := jobs.SameManagedWikiSelection(before, after); err != nil || !same {
			return none, jobs.ErrManagedWikiInstallNotAdmitted
		}
	}
	if !scope.CloudPlacement && kit == specv2.KitSlugModern {
		placements := map[string]string{}
		for _, choice := range preview.Choices {
			if choice.Disposition == "add" && choice.NodeRef != "" {
				placements[choice.Workload] = choice.NodeRef
			}
		}
		if sites, err := specv2.LayoutWorkloadSites(spec, placements); err != nil || len(sites) > 0 {
			return none, ErrSelectionMismatch
		}
	}
	return preview, nil
}

// blueprintTarget binds local evidence exclusively from the authenticated
// server registry. No server measurements can be supplied by an import.
func (s *Service) blueprintTarget(ctx context.Context, scope Scope, request BlueprintRequest) (unifier.LayoutInput, map[string]any, string, error) {
	input := s.newInput(scope, request.StackID, Selection{StackID: request.StackID})
	if request.StackID != "" {
		stack, spec, err := s.ownedSpec(ctx, scope, request.StackID)
		if err != nil {
			return input, nil, "", err
		}
		if stack.TenantID != scope.TenantID || stack.ID != request.StackID {
			return input, nil, "", ErrStackNotFound
		}
		home, err := s.loadHomelab(ctx, scope, stack, spec, false)
		if err != nil {
			return input, nil, "", err
		}
		bound, _ := addDeploymentServers(&input, home, home.origin(), true)
		if len(bound) == 0 || len(bound) != len(nodeRoles(spec)) {
			return input, nil, "", ErrUnavailable
		}
		seen := map[string]bool{}
		for _, node := range input.Workers {
			if seen[node.ID] || !home.blueprintWorker(node.ID, node.ServerID, stack.ID) {
				return input, nil, "", ErrUnavailable
			}
			seen[node.ID] = true
		}
		return input, spec, deploymentKit(home.origin()), nil
	}

	home, servers, err := s.ownedInventory(ctx, scope)
	if err != nil {
		return input, nil, "", err
	}
	for _, server := range servers {
		if server.ID != request.ServerID || strings.TrimSpace(server.StackID) != "" ||
			strings.TrimSpace(server.WorkerID) == "" || !joinableBare(home, server) {
			continue
		}
		worker := home.workers[server.WorkerID]
		if !home.blueprintWorker(server.WorkerID, server.ID, "") || strings.TrimSpace(worker.Tags["lease_id"]) != "" || len(input.Workers) != 0 {
			return input, nil, "", ErrPinServer
		}
		input.Workers = append(input.Workers, serverWorker(home, server, ""))
		input.SpecNodeRefs[server.ID] = blueprintHomeNode
		input.NodeRoles[server.ID] = []string{specv2.RoleController, specv2.RoleWorker}
		input.PrimaryServerID = server.ID
	}
	if len(input.Workers) != 1 {
		return input, nil, "", ErrPinServer
	}
	return input, nil, specv2.KitSlugBasement, nil
}

// Inspect the registry identity before serverWorker projects it onto the
// selected server. A pending enrollment cannot supply local measurements.
func (h homelab) blueprintWorker(workerID, serverID, stackID string) bool {
	worker, found := h.workers[workerID]
	if !found || workerID == "" || serverID == "" || (worker.ServerID != "" && worker.ServerID != serverID) ||
		(worker.StackID != "" && worker.StackID != stackID) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(worker.Status)) {
	case "connected", "online":
		return true
	default:
		return false
	}
}

const blueprintHomeNode = "home"

// Only initial local facts are supplied here. Follow-up requests carry
// exactly the binding from the previous report plus the owner's decisions.
func (request BlueprintRequest) localBinding(kit string) (json.RawMessage, error) {
	if len(request.Binding) == 0 {
		binding := map[string]any{"apiVersion": "stackkit.binding/v1", "kind": "DeploymentBinding", "kit": kit}
		if request.ServerID != "" {
			binding["nodes"] = map[string]any{blueprintHomeNode: map[string]any{"roles": []string{specv2.RoleController, specv2.RoleWorker}}}
		}
		return json.Marshal(binding)
	}
	var selected struct {
		Kit   string `json:"kit"`
		Nodes map[string]struct {
			Roles []string `json:"roles"`
		} `json:"nodes"`
	}
	if len(request.Binding) > specv2.MaxBlueprintBytes || json.Unmarshal(request.Binding, &selected) != nil || selected.Kit != kit {
		return nil, specv2.ErrBlueprintInput
	}
	if request.ServerID != "" {
		roles := selected.Nodes[blueprintHomeNode].Roles
		if len(selected.Nodes) != 1 || len(roles) != 2 || !slices.Contains(roles, specv2.RoleController) || !slices.Contains(roles, specv2.RoleWorker) {
			return nil, specv2.ErrBlueprintInput
		}
	}
	return request.Binding, nil
}

// An official profile must be offered by the same release as the preview.
func (s *Service) blueprintSource(request BlueprintRequest) (string, error) {
	if (request.Profile != nil) == (len(request.Blueprint) != 0) || len(request.Blueprint) > specv2.MaxBlueprintBytes {
		return "", specv2.ErrBlueprintInput
	}
	if digest := strings.TrimSpace(request.PublicationDigest); digest != "" && !specv2.IsBlueprintDigest(digest) {
		return "", specv2.ErrBlueprintInput
	}
	if request.Profile == nil {
		return "", nil
	}
	switch request.Profile.SetupLevel {
	case "clean", "identity", "tailored":
	default:
		return "", specv2.ErrBlueprintInput
	}
	if s.Catalog == nil {
		return "", ErrUnavailable
	}
	catalog, err := s.Catalog()
	if err != nil || catalog.Release.Version == "" || len(catalog.BlueprintProfiles) == 0 {
		return "", ErrUnavailable
	}
	profile, ok := catalog.FindBlueprintProfile(request.Profile.ID)
	if !ok {
		return "", specv2.ErrBlueprintInput
	}
	seen := map[string]bool{}
	for _, ref := range request.Profile.With {
		if seen[ref] || !slices.Contains(profile.OptionalWorkloads, ref) {
			return "", specv2.ErrBlueprintInput
		}
		seen[ref] = true
	}
	return catalog.Release.Version, nil
}

// blueprintInventory states what was measured on the connected servers. A
// planned offering or an owner's size estimate is never an observation, and a
// server with a missing measurement stays in with the facts it has.
func blueprintInventory(snapshot layout.Snapshot) specv2.InventoryDocument {
	doc := specv2.InventoryDocument{SchemaVersion: "stackkit.inventory/v1", Nodes: map[string]specv2.InventoryNodeFact{}}
	for _, node := range snapshot.Nodes {
		if node.SpecNodeRef == "" || node.State != layout.NodeConnected || node.CapacitySource != "inventory" {
			continue
		}
		fact := inventoryNodeFact(node)
		// The kernel reports less than the installed memory. StackKits rounds
		// its own measurement of the node to the nearest GiB as well.
		fact.RAMGB = int(math.Floor(node.Capacity.RAMGB + 0.5))
		if system := node.ObservedOS; system != nil {
			fact.ObservedOS = &specv2.InventoryOS{Family: system.Family, Distribution: system.Distribution, Version: system.Version}
		}
		if node.UsageObserved && node.Usage != nil {
			usage := specv2.InventoryUsage(*node.Usage)
			fact.ObservedUsage = &usage
		}
		doc.Nodes[node.SpecNodeRef] = fact
	}
	return doc
}
