package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

func prepareCanonicalStackKitCLI(
	runCtx context.Context,
	binary string,
	workDir string,
	executedSpecPath string,
	commonArgs []string,
	timeout time.Duration,
	req StackKitArtifactGenerateRequest,
	additionalDomains []string,
	removedAdditionalDomains []string,
) (string, []string, managedAddressBinding, error) {
	var migrateErr error
	executedSpecPath, commonArgs, migrateErr = ensureExecutedStackSpecBootstrapLevel(
		runCtx, binary, workDir, executedSpecPath, commonArgs, timeout,
	)
	if migrateErr != nil {
		return "", nil, managedAddressBinding{}, migrateErr
	}

	validateArgs := append(append([]string(nil), commonArgs...), "validate")
	validate := exec.CommandContext(runCtx, binary, validateArgs...) // #nosec G204 -- binary is admitted from the pinned release; args are fixed.
	validate.Dir = workDir
	validate.Env = firstPartyStackKitProcessEnv()
	validateOutput, validateErr := validate.CombinedOutput()
	if validateErr != nil {
		if runCtx.Err() != nil {
			return "", nil, managedAddressBinding{}, fmt.Errorf("StackKits CLI validate timed out after %s: %w", timeout, runCtx.Err())
		}
		return "", nil, managedAddressBinding{}, fmt.Errorf("StackKits CLI validate failed: %w: %s", validateErr, tailText(string(validateOutput), 4000))
	}

	// Only public routes need a managed address. The pinned CLI refuses to
	// plan a StackSpec without any (and exits without a message), which made
	// every local-access rollout from the Windows client fail here.
	managed, managedErr := stackSpecNeedsManagedAddress(executedSpecPath)
	if managedErr != nil {
		return "", nil, managedAddressBinding{}, managedErr
	}
	if !managed {
		return executedSpecPath, commonArgs, managedAddressBinding{}, nil
	}

	addressPlanArgs := append(append([]string(nil), commonArgs...), "address", "plan")
	addressPlanCommand := exec.CommandContext(runCtx, binary, addressPlanArgs...) // #nosec G204 -- binary and fixed command contract come from the pinned release.
	addressPlanCommand.Dir = workDir
	addressPlanCommand.Env = firstPartyStackKitProcessEnv()
	addressPlanOutput, addressPlanErr := addressPlanCommand.CombinedOutput()
	if addressPlanErr != nil {
		return "", nil, managedAddressBinding{}, fmt.Errorf("StackKits CLI address plan failed: %w: %s", addressPlanErr, tailText(string(addressPlanOutput), 4000))
	}
	var addressPlan stackKitAddressPlan
	if err := json.Unmarshal(addressPlanOutput, &addressPlan); err != nil {
		return "", nil, managedAddressBinding{}, fmt.Errorf("decode StackKits address plan: %w", err)
	}
	zone := ""
	if addressPlan.Provider == "external" && strings.HasSuffix(addressPlan.Domain, "."+addressModeKombifyMeDomain) {
		zone = addressPlan.Domain
		var zoneErr error
		addressPlan, zoneErr = normalizeRegisteredZonePlan(addressPlan, zone)
		if zoneErr != nil {
			return "", nil, managedAddressBinding{}, zoneErr
		}
	}
	if addressPlan.Provider != addressModeKombifyMe {
		return executedSpecPath, commonArgs, managedAddressBinding{}, nil
	}
	address, identityErr := kombifyme.NewManagedAddress(req.TenantID, req.OwnerID, req.StackID)
	if identityErr != nil {
		return "", nil, managedAddressBinding{}, identityErr
	}
	if zone != "" {
		origin, err := managedAddressOrigin(req.RuntimeTarget)
		if err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		if err := verifyExistingManagedAddress(runCtx, addressPlan, address, origin); err != nil {
			return "", nil, managedAddressBinding{}, err
		}
	}
	binding, bindErr := allocateManagedAddressPlan(runCtx, addressPlan, req.RuntimeTarget, address)
	if bindErr != nil {
		return "", nil, managedAddressBinding{}, bindErr
	}
	if zone != "" && (binding.Zone != zone || binding.Prefix != addressPlan.SubdomainPrefix) {
		return "", nil, managedAddressBinding{}, fmt.Errorf("recovery changed its installation address binding")
	}
	unlockBoundSpec, lockErr := lockBoundSpecWorkspace(workDir)
	if lockErr != nil {
		return "", nil, managedAddressBinding{}, lockErr
	}
	defer unlockBoundSpec()
	if zone != "" {
		// The released BindZone operation allocates a zone beneath the input
		// domain. This candidate already names that exact owned zone; binding
		// again would change PocketID's immutable origin to a nested zone.
		for _, service := range addressPlan.Services {
			if binding.Hosts[service.ServiceKey] != service.Host {
				return "", nil, managedAddressBinding{}, fmt.Errorf("registered service differs from its bound candidate host")
			}
		}
		raw, err := os.ReadFile(executedSpecPath) // #nosec G304 -- validated candidate is confined to the renderer workspace.
		if err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		persister, err := unifier.NewSpecPersisterWithPath(workDir)
		if err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		boundSpecPath, err := persister.SaveBoundStackSpecSnapshotBytes(raw)
		if err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		if err := reconcileAdditionalDomainsInSpecFile(boundSpecPath, additionalDomains, removedAdditionalDomains); err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		return boundSpecPath, []string{"--no-log", "--chdir", workDir, "--spec", filepath.Base(boundSpecPath)}, binding, nil
	}
	boundSpecPath := filepath.Join(workDir, "stack-spec.address-bound.v2.json")
	bindFlag := "--prefix"
	if binding.Zone != "" {
		bindFlag = "--zone"
	}
	bindArgs := append(append([]string(nil), commonArgs...), "address", "bind", bindFlag, binding.Prefix, "--output", filepath.Base(boundSpecPath))
	// An earlier rollout left its own bound document here. The setup may have
	// changed since, and StackKits replaces a document only by its current hash.
	boundHash, hashErr := currentBoundSpecHashLocked(runCtx, binary, boundSpecPath)
	if hashErr != nil {
		return "", nil, managedAddressBinding{}, hashErr
	}
	if boundHash != "" {
		bindArgs = append(bindArgs, "--expected-spec-hash", boundHash)
	}
	bindCommand := exec.CommandContext(runCtx, binary, bindArgs...) // #nosec G204 -- binary and fixed command contract come from the pinned release.
	bindCommand.Dir = workDir
	bindCommand.Env = firstPartyStackKitProcessEnv()
	bindOutput, bindErr := bindCommand.CombinedOutput()
	if bindErr != nil {
		return "", nil, managedAddressBinding{}, fmt.Errorf("StackKits CLI address bind failed: %w: %s", bindErr, tailText(string(bindOutput), 4000))
	}
	// Reconcile additional custom domains after address bind so every route's
	// primary address equals its newly bound <service>.<zone>.kombify.me host
	// even on pinned StackKits releases that predate BindZone address sync.
	if err := reconcileAdditionalDomainsInSpecFile(boundSpecPath, additionalDomains, removedAdditionalDomains); err != nil {
		return "", nil, managedAddressBinding{}, err
	}
	return boundSpecPath, []string{"--no-log", "--chdir", workDir, "--spec", filepath.Base(boundSpecPath)}, binding, nil
}

// stackSpecNeedsManagedAddress reports whether the canonical StackSpec
// publishes a route, the precondition of `stackkit address plan`, that no home
// registers itself.
func stackSpecNeedsManagedAddress(path string) (bool, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the executed spec lives in the job's validated work directory.
	if err != nil {
		return false, fmt.Errorf("read canonical StackSpec: %w", err)
	}
	document, err := decodeStackSpecDocument(data)
	if err != nil {
		return false, err
	}
	kit := stringFromInterface(mapFromInterface(document["kit"])["slug"])
	domain := stringFromInterface(mapFromInterface(mapFromInterface(document["network"])["domain"])["base"])
	if homeRegistersItsNames(kit, domain) {
		return false, nil
	}
	for _, raw := range mapFromInterface(document["routes"]) {
		if strings.TrimSpace(stringFromInterface(mapFromInterface(raw)["exposure"])) == "public" {
			return true, nil
		}
	}
	return false, nil
}

// homeRegistersItsNames reports a Modern Homelab at a kombify.me address of its
// own. Its home holds the registration of that address and gives the names of
// the applications on the Cloud server that server's address when it applies,
// so Homelab registers none of them with its platform identity.
func homeRegistersItsNames(kit, domain string) bool {
	return NormalizeStackKitRef(kit) == specv2.KitSlugModern && specv2.IsInstallZone(domain)
}
