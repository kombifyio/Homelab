package routes

import (
	"cmp"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/wikibaseline"
	"github.com/kombifyio/homelab/internal/wikisource"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

func composeWikiBaseline(inventory []controlplane.ServerRuntime, services []wikisource.Service) (*wikibaseline.Bundle, error) {
	config := wikibaseline.Config{UseCases: map[string]string{}, Vars: map[string]string{}}
	active := make(map[string]bool, len(inventory))
	var selected controlplane.ServerRuntime
	for _, server := range inventory {
		if server.ID == "" || serverregistry.HasDecommissionIntent(serverregistry.LifecycleState(server.LifecycleState)) {
			continue
		}
		active[server.ID] = true
		if selected.ID != "" && server.ID >= selected.ID {
			continue
		}
		deployment := safeAnyMap(server.Metadata["deployment"])
		kitID := strings.ToLower(firstNonEmptyString(stringFromAnyMap(server.Metadata, "stackkit"), stringFromAnyMap(deployment, "stackkit")))
		if kitID == "" {
			continue
		}
		supported, err := wikibaseline.SupportedKitID(kitID)
		if err != nil {
			return nil, err
		}
		if supported {
			selected, config.KitID = server, kitID
		}
	}
	if config.KitID == "" {
		return nil, nil
	}
	deployment := safeAnyMap(selected.Metadata["deployment"])
	setWikiBaselineVar(config.Vars, "server_name", firstNonEmptyString(selected.DisplayName, selected.Name))
	setWikiBaselineVar(config.Vars, "domain", firstNonEmptyString(stringFromAnyMap(selected.Metadata, "domain"), stringFromAnyMap(deployment, "domain")))

	sorted := slices.Clone(services)
	slices.SortFunc(sorted, func(left, right wikisource.Service) int {
		return cmp.Or(cmp.Compare(left.ServerID, right.ServerID), cmp.Compare(left.ID, right.ID),
			cmp.Compare(left.BaselineSelection, right.BaselineSelection), cmp.Compare(left.BaselineOrigin, right.BaselineOrigin))
	})
	for _, service := range sorted {
		if !active[service.ServerID] || service.BaselineUseCase == "" {
			continue
		}
		if prior, exists := config.UseCases[service.BaselineUseCase]; !exists || prior == "" {
			config.UseCases[service.BaselineUseCase] = service.BaselineSelection
		}
		if service.ServerID == selected.ID && config.Vars["service_url"] == "" {
			setWikiBaselineVar(config.Vars, "service_url", service.BaselineOrigin)
		}
	}
	bundle, err := wikibaseline.Compose(config)
	if err != nil {
		return nil, err
	}
	return &bundle, nil
}

func projectWikiBaselineService(projected *wikisource.Service, service controlplane.ServiceRuntime, accessURL string) {
	if serviceregistry.CanonicalManagementState(service.ManagementState) != serviceregistry.ManagementManaged {
		return
	}
	runtimeIdentity := stringMapFromAny(service.Metadata["runtime_identity"])
	projected.BaselineUseCase, projected.BaselineSelection = wikibaseline.MatchUseCaseSelection(
		runtimeIdentity["runtime_ref"], service.ServiceKey, stringFromAnyMap(service.Metadata, "application_key"),
	)
	if parsed, ok := parseServiceURL(accessURL); ok && projected.BaselineUseCase != "" {
		projected.BaselineOrigin = parsed.Scheme + "://" + parsed.Host
	}
}

func setWikiBaselineVar(vars map[string]string, name, value string) {
	if value = strings.TrimSpace(value); wikibaseline.ValidVariable(name, value) {
		vars[name] = value
	}
}
