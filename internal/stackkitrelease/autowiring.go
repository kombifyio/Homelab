package stackkitrelease

// Post-deploy auto-wiring discovery. The plan is derived only from the exact
// release's use-case catalog and the server's applied use-case state, so any
// use-case pack the catalog declares is discovered dynamically instead of
// every deployment growing its own single-application assumption. The plan is
// pure and deterministic: the same catalog and state always produce the same
// entries, and an unknown slug or alternative is reported, never guessed.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// AutoWiringSchemaVersion is the schema of the plan document.
const AutoWiringSchemaVersion = "homelab.autowiring-plan/v1"

// Reason keys are message keys a surface translates; they are never raw prose.
const (
	// AutoWiringReasonUnsupported marks an applied use case or alternative the
	// release catalog does not declare.
	AutoWiringReasonUnsupported = "homelab.autowiring.unsupported"
	// AutoWiringReasonNotApplied marks a declared use case whose relay is not
	// ready yet.
	AutoWiringReasonNotApplied = "homelab.autowiring.not_applied"
	// AutoWiringReasonReady marks a declared use case that is admitted, relay
	// ready and custody bootstrapped.
	AutoWiringReasonReady = "homelab.autowiring.ready"
	// AutoWiringReasonPendingBootstrap marks a declared use case whose relay is
	// ready but whose custody has not been bootstrapped.
	AutoWiringReasonPendingBootstrap = "homelab.autowiring.pending_bootstrap"
)

// autoWiringIdentifierPattern is the admitted slug/alternative vocabulary.
var autoWiringIdentifierPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// AppliedUseCaseState is the server's applied state of one use case.
type AppliedUseCaseState struct {
	Slug          string
	Alternative   string
	EnabledAddOns []string
	// AddOn marks an add-on application beside the main one (Paperless-ngx
	// beside Nextcloud). It is planned in AddOnEntries.
	AddOn               bool
	RelayReady          bool
	CustodyBootstrapped bool
	ApplyGeneration     int64
}

// AutoWiringProductMCPTarget is the declared, non-secret reach metadata for one
// product MCP exposed by an applied use case. It tells the auto-wiring relay
// hook what it would reach (identity, endpoint, transport and Supply Dock
// dimension) and whether that reach is ready. AuthKind names the declared
// custody/auth kind only; no credential, pairing token or secret value is ever
// carried, minted or read.
type AutoWiringProductMCPTarget struct {
	ID        string `json:"id"`
	Owner     string `json:"owner,omitempty"`
	Endpoint  string `json:"endpoint"`
	Transport string `json:"transport"`
	AuthKind  string `json:"authKind,omitempty"`
	Dimension string `json:"dimension"`
	Ready     bool   `json:"ready"`
}

// AutoWiringEntry is one discovered use case in the plan.
type AutoWiringEntry struct {
	Slug                     string                       `json:"slug"`
	Alternative              string                       `json:"alternative"`
	Maturity                 string                       `json:"maturity,omitempty"`
	Components               []string                     `json:"components,omitempty"`
	RuntimeAdapterRef        string                       `json:"runtimeAdapterRef,omitempty"`
	SupplyDockLeaseDimension string                       `json:"supplyDockLeaseDimension,omitempty"`
	ProductMCPTargets        []AutoWiringProductMCPTarget `json:"productMcpTargets,omitempty"`
	RelayActivationDefault   bool                         `json:"relayActivationDefault"`
	CustodyBootstrapRequired bool                         `json:"custodyBootstrapRequired"`
	CustodyBootstrapPending  bool                         `json:"custodyBootstrapPending"`
	Ready                    bool                         `json:"ready"`
	ReasonKey                string                       `json:"reasonKey"`
}

// AutoWiringPlan is the deterministic post-deploy auto-wiring plan.
type AutoWiringPlan struct {
	SchemaVersion   string            `json:"schemaVersion"`
	ServerID        string            `json:"serverId"`
	ApplyGeneration int64             `json:"applyGeneration"`
	Entries         []AutoWiringEntry `json:"entries,omitempty"`
	ReadyCount      int               `json:"readyCount"`
	PendingCount    int               `json:"pendingCount"`
	// AddOnEntries names the add-on applications, outside Entries and the
	// counts: a reader that does not know the member skips it, while a slug
	// repeated in Entries makes it refuse the whole plan.
	AddOnEntries []AutoWiringEntry `json:"addOnEntries,omitempty"`
}

// BuildAutoWiringPlan discovers the auto-wiring entries for a server from the
// release catalog and the applied use-case state. It fails closed on a missing
// catalog or server id, a duplicate applied slug, an invalid or empty
// slug/alternative identifier, invalid add-on identifiers or a negative apply
// generation. Entries holds one application per slug, sorted by slug;
// AddOnEntries holds the add-on applications, sorted by slug and alternative,
// and fails closed on one named twice.
func BuildAutoWiringPlan(catalog *UseCaseCatalog, serverID string, applied []AppliedUseCaseState) (AutoWiringPlan, error) {
	if catalog == nil {
		return AutoWiringPlan{}, fmt.Errorf("stackkitrelease: use-case catalog is required to build an auto-wiring plan")
	}
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return AutoWiringPlan{}, fmt.Errorf("stackkitrelease: server id is required to build an auto-wiring plan")
	}

	plan := AutoWiringPlan{SchemaVersion: AutoWiringSchemaVersion, ServerID: serverID}
	seen := make(map[string]struct{}, len(applied))
	var entries, addOnEntries []AutoWiringEntry
	for _, state := range applied {
		if !autoWiringIdentifierPattern.MatchString(state.Slug) {
			return AutoWiringPlan{}, fmt.Errorf("stackkitrelease: invalid applied use-case slug %q", state.Slug)
		}
		if !autoWiringIdentifierPattern.MatchString(state.Alternative) {
			return AutoWiringPlan{}, fmt.Errorf("stackkitrelease: invalid applied use-case alternative %q for %q", state.Alternative, state.Slug)
		}
		for _, addonID := range state.EnabledAddOns {
			if !autoWiringIdentifierPattern.MatchString(addonID) {
				return AutoWiringPlan{}, fmt.Errorf("stackkitrelease: invalid enabled add-on %q for %q", addonID, state.Slug)
			}
		}
		// A slash is no identifier character, so an add-on never meets a slug.
		key := state.Slug
		if state.AddOn {
			key += "/" + state.Alternative
		}
		if _, duplicate := seen[key]; duplicate {
			return AutoWiringPlan{}, fmt.Errorf("stackkitrelease: duplicate applied use-case %q", key)
		}
		seen[key] = struct{}{}
		if state.ApplyGeneration < 0 {
			return AutoWiringPlan{}, fmt.Errorf("stackkitrelease: negative apply generation %d for use-case %q", state.ApplyGeneration, state.Slug)
		}
		if state.ApplyGeneration > plan.ApplyGeneration {
			plan.ApplyGeneration = state.ApplyGeneration
		}
		if state.AddOn {
			addOnEntries = append(addOnEntries, buildAutoWiringEntry(*catalog, state))
		} else {
			entries = append(entries, buildAutoWiringEntry(*catalog, state))
		}
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Slug < entries[j].Slug })
	plan.Entries = entries
	sort.Slice(addOnEntries, func(i, j int) bool {
		a, b := addOnEntries[i], addOnEntries[j]
		return a.Slug < b.Slug || (a.Slug == b.Slug && a.Alternative < b.Alternative)
	})
	plan.AddOnEntries = addOnEntries
	for _, entry := range entries {
		if entry.Ready {
			plan.ReadyCount++
		} else {
			plan.PendingCount++
		}
	}
	return plan, nil
}

// buildAutoWiringEntry resolves one applied use case against the catalog. An
// unknown, non-executable, draft or deprecated alternative stays reported as
// unsupported with no lease, no adapter, no relay activation and no
// components; an admitted one is resolved strictly from its own catalog facts.
func buildAutoWiringEntry(catalog UseCaseCatalog, state AppliedUseCaseState) AutoWiringEntry {
	entry := AutoWiringEntry{
		Slug:        state.Slug,
		Alternative: state.Alternative,
		ReasonKey:   AutoWiringReasonUnsupported,
	}
	useCase, ok := catalog.FindUseCase(state.Slug)
	if !ok {
		return entry
	}
	alternative, ok := lookupDeclaredAlternative(useCase, state.Alternative)
	if !ok || !alternativeIsExecutable(alternative) {
		return entry
	}

	maturity := alternativeMaturity(useCase, alternative)
	if maturity == "deprecated" || maturity == "draft" {
		entry.Maturity = maturity
		return entry
	}

	custodyRequired := alternativeNeedsCustodyBootstrap(alternative)
	custodyPending := custodyRequired && !state.CustodyBootstrapped

	entry.Maturity = maturity
	entry.Components = useCaseComponents(useCase, alternative.ID, state.EnabledAddOns)
	entry.RuntimeAdapterRef = alternative.ProvidesRuntimeAdapterRef
	entry.SupplyDockLeaseDimension = fmt.Sprintf("homelab.usecase.%s.%s", state.Slug, alternative.ID)
	if !state.AddOn {
		// The use case declares its product MCPs for the main application.
		entry.ProductMCPTargets = autoWiringProductMCPTargets(useCase.AgentSurface, state.Slug, state.RelayReady)
	}
	entry.CustodyBootstrapRequired = custodyRequired
	entry.CustodyBootstrapPending = custodyPending
	entry.RelayActivationDefault = state.RelayReady

	switch {
	case !state.RelayReady:
		entry.ReasonKey = AutoWiringReasonNotApplied
	case custodyPending:
		entry.ReasonKey = AutoWiringReasonPendingBootstrap
	default:
		entry.Ready = true
		entry.ReasonKey = AutoWiringReasonReady
	}
	return entry
}

// lookupDeclaredAlternative returns the declared top-level or add-on
// alternative with id, without falling back to the use case default.
func lookupDeclaredAlternative(useCase UseCase, id string) (UseCaseAlternative, bool) {
	for _, alternative := range useCase.Alternatives {
		if alternative.ID == id {
			return alternative, true
		}
	}
	for _, addon := range useCase.AddOns {
		for _, alternative := range addon.Alternatives {
			if alternative.ID == id {
				return alternative, true
			}
		}
	}
	return UseCaseAlternative{}, false
}

// alternativeNeedsCustodyBootstrap reports whether the alternative declares
// secrets custody must provision before the workload can run.
func alternativeNeedsCustodyBootstrap(alternative UseCaseAlternative) bool {
	if alternative.Configuration == nil {
		return false
	}
	for _, ref := range alternative.Configuration.SecretRefs {
		if strings.TrimSpace(ref) != "" {
			return true
		}
	}
	return false
}

// useCaseComponents returns the sorted component ids that are actually applied
// for the selected alternative: the selected workload itself (resolved from a
// matching catalog component or, when no component carries the alternative's
// id, the alternative id itself) plus only optional add-ons explicitly listed
// in enabledAddOns that are declared as installable add-ons in the catalog.
func useCaseComponents(useCase UseCase, alternative string, enabledAddOns []string) []string {
	seen := make(map[string]struct{}, 1+len(enabledAddOns))
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, duplicate := seen[id]; duplicate {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}

	matchedPrimary := false
	for _, component := range useCase.Components {
		id := strings.TrimSpace(component.ID)
		if id == alternative {
			add(id)
			matchedPrimary = true
		}
	}
	if !matchedPrimary {
		add(alternative)
	}

	if len(enabledAddOns) > 0 {
		installableAddOns := make(map[string]struct{}, len(useCase.AddOns))
		for _, addon := range useCase.AddOns {
			if addon.ID != "" && addonHasExecutableAlternative(useCase, addon) {
				installableAddOns[addon.ID] = struct{}{}
			}
		}
		for _, requested := range enabledAddOns {
			if _, ok := installableAddOns[requested]; ok {
				add(requested)
			}
		}
	}

	sort.Strings(ids)
	return ids
}

// addonHasExecutableAlternative reports whether an optional add-on workload is
// installable by the pinned release.
func addonHasExecutableAlternative(useCase UseCase, addon UseCaseAddOn) bool {
	for _, setting := range useCase.ConfigurationSettings() {
		if setting.WorkloadRef == addon.ID && setting.Realization != "" && setting.Realization != "install" {
			return false
		}
	}
	for _, alternative := range addon.Alternatives {
		if alternativeIsExecutable(alternative) {
			return true
		}
	}
	return false
}

// autoWiringProductMCPTargets projects the declared product MCP targets of one
// applied use case into relay-hook reach metadata. The dimension is rebuilt from
// declared catalog facts (use-case slug + declared MCP id), never copied from a
// request. Readiness is the relay reach signal only; custody/auth stays declared
// as AuthKind and no credential or pairing token is ever read.
func autoWiringProductMCPTargets(surface json.RawMessage, slug string, relayReady bool) []AutoWiringProductMCPTarget {
	declared := DecodeDeclaredProductMCPs(surface)
	if len(declared) == 0 {
		return nil
	}
	out := make([]AutoWiringProductMCPTarget, 0, len(declared))
	for _, mcp := range declared {
		out = append(out, AutoWiringProductMCPTarget{
			ID:        mcp.ID,
			Owner:     mcp.Owner,
			Endpoint:  mcp.Endpoint,
			Transport: mcp.Transport,
			AuthKind:  mcp.Auth,
			Dimension: fmt.Sprintf("homelab.usecase.%s.product-mcp.%s", slug, mcp.ID),
			Ready:     relayReady,
		})
	}
	return out
}

// DiscoverAutoWirableUseCases returns the sorted use-case slugs the catalog
// declares with at least one executable alternative (top-level or add-on). It
// is derived only from the catalog and names no application.
func DiscoverAutoWirableUseCases(catalog *UseCaseCatalog) []string {
	if catalog == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(catalog.UseCases))
	var slugs []string
	for _, useCase := range catalog.UseCases {
		if useCase.ID == "" || !useCaseHasExecutableAlternative(useCase) {
			continue
		}
		if _, duplicate := seen[useCase.ID]; duplicate {
			continue
		}
		seen[useCase.ID] = struct{}{}
		slugs = append(slugs, useCase.ID)
	}
	sort.Strings(slugs)
	return slugs
}

// useCaseHasExecutableAlternative reports whether at least one top-level or
// add-on alternative of the use case is executable by the pinned release.
func useCaseHasExecutableAlternative(useCase UseCase) bool {
	for _, alternative := range useCase.Alternatives {
		if alternativeIsExecutable(alternative) {
			return true
		}
	}
	for _, addon := range useCase.AddOns {
		if addonHasExecutableAlternative(useCase, addon) {
			return true
		}
	}
	return false
}

// alternativeMaturity resolves the maturity of a top-level or add-on
// alternative from the catalog without inventing defaults.
func alternativeMaturity(useCase UseCase, alternative UseCaseAlternative) string {
	if maturity := strings.TrimSpace(useCase.ApplicationMaturity(alternative.ID)); maturity != "" {
		return maturity
	}
	for _, module := range alternative.Modules {
		for _, facts := range module.ComputeProfileFacts {
			if maturity := strings.TrimSpace(facts.Maturity); maturity != "" {
				return maturity
			}
		}
	}
	return ""
}

// alternativeIsExecutable checks both module presence and compute-profile
// executability facts using StackKits' "apply-ready" realization vocabulary so
// missing or non-executable facts fail closed.
func alternativeIsExecutable(alternative UseCaseAlternative) bool {
	if strings.TrimSpace(alternative.ID) == "" {
		return false
	}
	for _, module := range alternative.Modules {
		if strings.TrimSpace(module.ID) == "" || len(module.ComputeProfileFacts) == 0 {
			continue
		}
		for _, facts := range module.ComputeProfileFacts {
			if facts.Executable && facts.Realization == "apply-ready" {
				return true
			}
		}
	}
	return false
}
