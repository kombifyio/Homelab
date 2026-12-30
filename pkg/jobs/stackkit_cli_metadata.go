package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func (g *StackKitCLIGenerator) stackKitCLIMetadata(
	executedSpecPath string,
	outputDir string,
	stackKit string,
	managedAddress managedAddressBinding,
	derivedCanonicalSpec bool,
) (map[string]string, string, error) {
	metadata := map[string]string{
		"artifact_generator": "stackkit-cli",
		"stackkit":           stackKit,
	}
	if strings.HasSuffix(executedSpecPath, "stack-spec.address-bound.v2.json") {
		metadata[metadataKeyAddressMode] = addressModeKombifyMe
		metadata[metadataKeyRequestedAddressMode] = addressModeKombifyMe
		metadata[metadataKeyKombifyMeAddressStatus] = "registered"
		if managedAddress.Zone != "" {
			// The bound spec already names the zone as its domain, so the node
			// initializes it like an own domain and runs no prefix bind.
			metadata[metadataKeyKombifyMeAddressPrefix] = ""
			metadata[metadataKeyKombifyMeAddressLayout] = managedAddressLayoutZone
			metadata[metadataKeyKombifyMeAddressZone] = managedAddress.Zone
		} else {
			metadata[metadataKeyKombifyMeAddressPrefix] = managedAddress.Prefix
		}
		if host := managedAddress.Hosts[managedLoginGatewayServiceKey]; host != "" {
			metadata[metadataKeyKombifyMeLoginHost] = host
		}
		if host := managedAddress.Hosts[managedHubServiceKey]; host != "" {
			metadata[metadataKeyKombifyMeHubHost] = host
		}
		if len(managedAddress.Hosts) > 0 {
			routeHosts := make([]string, 0, len(managedAddress.Hosts))
			for _, host := range managedAddress.Hosts {
				routeHosts = append(routeHosts, host)
			}
			sort.Strings(routeHosts)
			metadata[metadataKeyKombifyMeRouteHosts] = strings.Join(routeHosts, ",")
		}
	}
	resolvedPlanPath := filepath.Join(outputDir, ".stackkit", "resolved-plan.json")
	resolvedPlanInfo, statErr := os.Lstat(resolvedPlanPath)
	if statErr != nil {
		return nil, "", fmt.Errorf("StackKits CLI did not persist its canonical ResolvedPlan: %w", statErr)
	}
	if !resolvedPlanInfo.Mode().IsRegular() ||
		resolvedPlanInfo.Mode()&os.ModeSymlink != 0 ||
		resolvedPlanInfo.Size() <= 0 ||
		resolvedPlanInfo.Size() > 32<<20 {
		return nil, "", fmt.Errorf("StackKits canonical ResolvedPlan must be a non-empty regular file")
	}
	resolvedKit, planHash, identityErr := readStackKitResolvedPlanIdentity(resolvedPlanPath)
	if identityErr != nil {
		return nil, "", identityErr
	}
	metadata["stackkit"] = resolvedKit
	metadata["resolved_plan_hash"] = planHash
	metadata["executed_stack_spec_path"] = executedSpecPath
	if g.release != nil {
		receipt := g.release.Receipt()
		metadata["validation_authority"] = "pinned-stackkit-cli"
		metadata["generation_authority"] = "pinned-stackkit-cli"
		metadata["release_version"] = receipt.Version
		metadata["release_archive_sha256"] = receipt.ArchiveSHA256
		metadata["release_receipt"] = g.release.ReceiptPath()
	} else {
		metadata["validation_authority"] = "bundled-stackkit-cli"
		metadata["generation_authority"] = "bundled-stackkit-cli"
	}
	if derivedCanonicalSpec {
		metadata["stack_spec_authority"] = "pinned-stackkit-init-template"
	}
	return metadata, resolvedPlanPath, nil
}

func readStackKitResolvedPlanIdentity(path string) (string, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("read StackKits canonical ResolvedPlan: %w", err)
	}
	var identity struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		PlanHash   string `json:"planHash"`
		Kit        struct {
			Slug string `json:"slug"`
		} `json:"kit"`
	}
	if err := json.Unmarshal(data, &identity); err != nil {
		return "", "", fmt.Errorf("decode StackKits canonical ResolvedPlan identity: %w", err)
	}
	if identity.APIVersion != "stackkit.resolved-plan/v1" ||
		identity.Kind != "ResolvedPlan" ||
		strings.TrimSpace(identity.Kit.Slug) == "" ||
		!isSHA256Digest(identity.PlanHash) {
		return "", "", fmt.Errorf("StackKits canonical ResolvedPlan identity is incomplete")
	}
	return strings.TrimSpace(identity.Kit.Slug), identity.PlanHash, nil
}

func isSHA256Digest(value string) bool {
	if len(value) != len("sha256:")+64 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	for _, char := range value[len("sha256:"):] {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}
