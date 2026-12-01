package routes

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/wikibaseline"
	"github.com/kombifyio/homelab/internal/wikisource"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// composeWikiBaselines composes one curated baseline per server, from that
// server's own kit, name, domain and services, so a Server Office Space never
// receives another server's guidance. A server without a supported kit gets
// core guidance; a failed composition leaves that server out and reports the error.
func composeWikiBaselines(inventory []controlplane.ServerRuntime, services []wikisource.Service) (map[string]*wikibaseline.Bundle, error) {
	byServer := make(map[string][]wikisource.Service, len(inventory))
	for _, service := range services {
		byServer[service.ServerID] = append(byServer[service.ServerID], service)
	}
	baselines := make(map[string]*wikibaseline.Bundle, len(inventory))
	var failed error
	for _, server := range inventory {
		if server.ID == "" {
			continue
		}
		bundle, err := composeWikiBaseline(server, byServer[server.ID])
		if err != nil {
			failed = err
			continue
		}
		if bundle != nil {
			baselines[server.ID] = bundle
		}
	}
	return baselines, failed
}

func composeWikiBaseline(server controlplane.ServerRuntime, services []wikisource.Service) (*wikibaseline.Bundle, error) {
	if server.ID == "" || serverregistry.HasDecommissionIntent(serverregistry.LifecycleState(server.LifecycleState)) {
		return nil, nil
	}
	config := wikibaseline.Config{UseCases: map[string]string{}, Vars: map[string]string{}}
	deployment := safeAnyMap(server.Metadata["deployment"])
	if kitID := strings.ToLower(firstNonEmptyString(stringFromAnyMap(server.Metadata, "stackkit"), stringFromAnyMap(deployment, "stackkit"))); kitID != "" {
		supported, err := wikibaseline.SupportedKitID(kitID)
		if err != nil {
			return nil, err
		}
		if supported {
			config.KitID = kitID
		}
	}
	setWikiBaselineVar(config.Vars, "server_name", firstNonEmptyString(server.DisplayName, server.Name))
	setWikiBaselineVar(config.Vars, "domain", firstNonEmptyString(stringFromAnyMap(server.Metadata, "domain"), stringFromAnyMap(deployment, "domain")))

	if config.KitID != "" {
		sorted := slices.Clone(services)
		slices.SortFunc(sorted, func(left, right wikisource.Service) int {
			return cmp.Or(cmp.Compare(left.ID, right.ID), cmp.Compare(left.BaselineSelection, right.BaselineSelection),
				cmp.Compare(left.BaselineOrigin, right.BaselineOrigin))
		})
		for _, service := range sorted {
			if service.ServerID != server.ID || service.ManagementState != string(serviceregistry.ManagementManaged) || service.BaselineUseCase == "" {
				continue
			}
			if prior, exists := config.UseCases[service.BaselineUseCase]; !exists || prior == "" {
				config.UseCases[service.BaselineUseCase] = service.BaselineSelection
			}
			if config.Vars["service_url"] == "" {
				setWikiBaselineVar(config.Vars, "service_url", service.BaselineOrigin)
			}
		}
	}
	bundle, err := wikibaseline.Compose(config)
	if errors.Is(err, wikibaseline.ErrCatalogUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &bundle, nil
}

func projectWikiBaselineService(projected *wikisource.Service, service controlplane.ServiceRuntime, accessURL string) {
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
