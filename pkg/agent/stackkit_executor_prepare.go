package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"gopkg.in/yaml.v3"
)

func (executor *StackKitExecutor) prepare(ctx context.Context, command *agentpb.StackKitCommand) (
	stackkitrelease.Release,
	[]string,
	string,
	string,
	[]string,
	error,
) {
	if err := checkStackKitPrepareCommand(command); err != nil {
		return stackkitrelease.Release{}, nil, "", "", nil, err
	}
	release, err := executor.admitPreparedStackKitRelease(ctx, command)
	if err != nil {
		return stackkitrelease.Release{}, nil, "", "", nil, err
	}
	workDir, specPath, err := prepareStackKitWorkspace(ctx, command)
	if err != nil {
		return stackkitrelease.Release{}, nil, "", "", nil, err
	}
	eventPath, err := createStackKitEventSpool()
	if err != nil {
		return stackkitrelease.Release{}, nil, "", "", nil, err
	}
	operationArgs, tempFiles, err := executor.preparedStackKitOperationArgs(release, workDir, specPath, command)
	if err != nil {
		_ = os.Remove(eventPath)
		return stackkitrelease.Release{}, nil, "", "", tempFiles, err
	}
	if stackkitcommand.IsHostOperation(command.Operation) {
		args := []string{"--no-log", "--progress-jsonl", eventPath}
		return release, append(args, operationArgs...), workDir, eventPath, tempFiles, nil
	}
	if err := executor.materializeStackKitWorkspaceInputs(workDir, release.Receipt().Version, command); err != nil {
		_ = os.Remove(eventPath)
		return stackkitrelease.Release{}, nil, "", "", tempFiles, err
	}
	if err := publishStackKitOperationDocument(workDir, command); err != nil {
		_ = os.Remove(eventPath)
		return stackkitrelease.Release{}, nil, workDir, "", tempFiles, err
	}
	args := []string{
		"--no-log",
		"--chdir", workDir,
		"--spec", specPath,
		"--progress-jsonl", eventPath,
	}
	return release, append(args, operationArgs...), workDir, eventPath, tempFiles, nil
}

// checkStackKitPrepareCommand refuses a command that cannot be prepared at all
// and normalizes its command_id.
func checkStackKitPrepareCommand(command *agentpb.StackKitCommand) error {
	if command == nil {
		return fmt.Errorf("StackKit command is required")
	}
	if stackkitcommand.IsRestoreActivationOperation(command.Operation) {
		if err := stackkitcommand.ValidateCommand(command); err != nil {
			return err
		}
	}
	command.CommandId = strings.TrimSpace(command.CommandId)
	if command.CommandId == "" {
		return fmt.Errorf("StackKit command_id is required")
	}
	return nil
}

// admitPreparedStackKitRelease resolves the pinned release and admits the
// command against it.
func (executor *StackKitExecutor) admitPreparedStackKitRelease(ctx context.Context, command *agentpb.StackKitCommand) (stackkitrelease.Release, error) {
	if executor == nil || executor.pinPath == "" || executor.cacheRoot == "" {
		return stackkitrelease.Release{}, fmt.Errorf(
			"StackKit execution requires %s and %s",
			stackKitReleasePinEnv,
			stackKitReleaseCacheEnv,
		)
	}
	release, err := executor.releaseCache().ResolvePin(executor.pinPath)
	if err != nil {
		return stackkitrelease.Release{}, fmt.Errorf("resolve pinned StackKits release: %w", err)
	}
	if err := requireMatchingStackKitRelease(command.Release, release.Receipt()); err != nil {
		return stackkitrelease.Release{}, err
	}
	if err := requireInstalledRestartRelease(command, release); err != nil {
		return stackkitrelease.Release{}, err
	}
	// A heartbeat is only a hint. Recheck under the execution lock before
	// creating workspace files or rendering any arguments from the catalog.
	if command.AutomaticPolicyAuthorized || command.GetUpdateInspection() != nil {
		if err := executor.admitAutomaticUpdate(ctx, release, false); err != nil {
			return stackkitrelease.Release{}, err
		}
	}
	return release, nil
}

// stackKitNodeOwnedWorkspace reports an operation whose workspace and StackSpec
// the node names, never the caller.
func stackKitNodeOwnedWorkspace(operation agentpb.StackKitOperation) bool {
	return stackkitcommand.IsDriveOperation(operation) || stackkitcommand.IsHomeAddressOperation(operation)
}

func stackKitPrepareWorkDir(command *agentpb.StackKitCommand) (string, error) {
	switch {
	case stackkitcommand.IsHostOperation(command.Operation):
		// Host maintenance acts on the node's OS, not a stack: it takes no
		// workspace, StackSpec or workspace binding, only a neutral directory.
		return cleanStackKitWorkDir(os.TempDir())
	case stackKitNodeOwnedWorkspace(command.Operation):
		// The node's own workspace holds the drive record and the home's
		// address; no caller names it.
		return confineStackKitWorkDir(stackKitWorkspaceRoot())
	default:
		return confineStackKitWorkDir(command.WorkingDirectory)
	}
}

// prepareStackKitWorkspace confines the working directory and StackSpec path and
// admits the command for that workspace.
func prepareStackKitWorkspace(ctx context.Context, command *agentpb.StackKitCommand) (string, string, error) {
	workDir, err := stackKitPrepareWorkDir(command)
	if err != nil {
		return "", "", err
	}
	defaultSpec := nodehome.SpecPath
	if stackKitNodeOwnedWorkspace(command.Operation) {
		// Neither does it name the StackSpec, which has another name in a home
		// Homelab installed.
		defaultSpec = nodehome.AppliedSpecPath(workDir)
	}
	specPath, err := cleanStackKitRelativePath(command.SpecPath, defaultSpec, "spec_path")
	if err != nil {
		return "", "", err
	}
	if stackKitWorkspaceBindingRequired(command, workDir) {
		// A home in a person's own folder takes a command only under the
		// identity the owner confirmed: a home that was replaced in place since
		// then is another home.
		if err := requireStackKitWorkspaceInstance(workDir, specPath, command.StackkitInstanceId); err != nil {
			return "", "", err
		}
	}
	if err := requireNoOtherStackKitHome(ctx, command.Operation, workDir); err != nil {
		return "", "", err
	}
	if err := requireMediaDriveConnected(command, workDir, specPath); err != nil {
		return "", "", err
	}
	return workDir, specPath, nil
}

func stackKitWorkspaceBindingRequired(command *agentpb.StackKitCommand, workDir string) bool {
	return stackkitcommand.RequiresWorkspaceInstanceBinding(command) ||
		!stackkitcommand.IsHostOperation(command.Operation) && !stackKitNodeOwnedWorkspace(command.Operation) && !insideFolder(configuredWorkspaceRoot(), workDir)
}

func requireNoOtherStackKitHome(ctx context.Context, operation agentpb.StackKitOperation, workDir string) error {
	if operation != agentpb.StackKitOperation_STACKKIT_OPERATION_INIT && operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE {
		return nil
	}
	// A home removed a moment ago must not stand in the way.
	forgetStackKitHome()
	// Two homes on one server share ports and container names. A new one
	// never starts over one that is already installed in another folder.
	if home := ObserveStackKitHome(ctx); home.Reason == nodehome.ReasonSeveralHomes || home.Workspace != "" && home.Workspace != workDir {
		return fmt.Errorf("this server already runs a StackKits home in another folder; join that home or remove it before installing a new one")
	}
	return nil
}

// createStackKitEventSpool creates the owner-only file StackKits writes its
// progress events to.
func createStackKitEventSpool() (string, error) {
	eventFile, err := os.CreateTemp("", "homelab-stackkit-events-*.jsonl")
	if err != nil {
		return "", fmt.Errorf("create StackKits event spool: %w", err)
	}
	eventPath := eventFile.Name()
	if closeErr := eventFile.Close(); closeErr != nil {
		_ = os.Remove(eventPath)
		return "", fmt.Errorf("close StackKits event spool: %w", closeErr)
	}
	if chmodErr := os.Chmod(eventPath, 0600); chmodErr != nil && runtime.GOOS != "windows" {
		_ = os.Remove(eventPath)
		return "", fmt.Errorf("protect StackKits event spool: %w", chmodErr)
	}
	return eventPath, nil
}

// preparedStackKitOperationArgs renders the operation's argv. On failure it
// still returns the temporary files already written, so the caller removes them.
func (executor *StackKitExecutor) preparedStackKitOperationArgs(release stackkitrelease.Release, workDir, specPath string, command *agentpb.StackKitCommand) ([]string, []string, error) {
	operationArgs, tempFiles, err := stackKitDispatchedArgs(release, workDir, specPath, command)
	operationArgs, tempFiles, err = bindStackKitDecisionReceipt(workDir, command, operationArgs, tempFiles, err)
	if err != nil {
		return nil, tempFiles, err
	}
	operationArgs, err = executor.appendStackKitOriginalReleaseCache(release, command, operationArgs)
	if err != nil {
		return nil, tempFiles, err
	}
	operationArgs, err = executor.appendStackKitPreinstalledManifest(command, operationArgs)
	if err != nil {
		return nil, tempFiles, err
	}
	return operationArgs, tempFiles, nil
}

// stackKitDispatchedArgs selects the argument builder of the requested
// operation: dedicated payload operations first, then the operation families.
func stackKitDispatchedArgs(release stackkitrelease.Release, workDir, specPath string, command *agentpb.StackKitCommand) ([]string, []string, error) {
	switch {
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_REMOVE:
		return stackKitUseCaseRemoveArgs(workDir, command)
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_CONFIGURE:
		return stackKitUseCaseConfigureArgs(workDir, command)
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER:
		return stackKitApplicationTransferArgs(workDir, command)
	case stackkitcommand.IsHostOperation(command.Operation):
		operationArgs, err := stackKitHostArgs(command)
		return operationArgs, nil, err
	case stackkitcommand.IsHandoffOperation(command.Operation):
		return stackKitHandoffArgs(workDir, command)
	case stackkitcommand.IsApplicationConnectorOperation(command.Operation):
		return stackKitConnectorArgs(release, workDir, command)
	case stackkitcommand.IsHomeGraphAdoptionOperation(command.Operation):
		return stackKitHomeGraphAdoptionArgs(release, workDir, command)
	case stackkitcommand.IsHomeGraphSyncOperation(command.Operation):
		return stackKitHomeGraphArgs(release, workDir, command)
	default:
		return stackKitApplicationFamilyArgs(release, workDir, specPath, command)
	}
}

func stackKitApplicationFamilyArgs(release stackkitrelease.Release, workDir, specPath string, command *agentpb.StackKitCommand) ([]string, []string, error) {
	var operationArgs []string
	var err error
	switch {
	case stackkitcommand.IsApplicationOperation(command.Operation):
		operationArgs, err = stackKitApplicationArgs(release, command)
	case stackkitcommand.IsApplicationStackOperation(command.Operation):
		operationArgs, err = stackKitApplicationStackArgs(release, command)
	case stackkitcommand.IsOwnApplicationOperation(command.Operation):
		return stackKitOwnApplicationArgs(release, workDir, command)
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE:
		operationArgs, err = stackKitCatalogCommandArgs(release, command, stackkitcommand.ReleaseObservationArgs)
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE:
		operationArgs, err = stackKitCatalogCommandArgs(release, command, stackkitcommand.UpdateInspectionArgs)
	case stackkitcommand.IsApplicationTailoringOperation(command.Operation):
		operationArgs, err = stackKitCatalogCommandArgs(release, command, stackkitcommand.ApplicationTailoringArgs)
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_MONITORING_RECONCILE:
		operationArgs, err = stackKitMonitoringReconcileArgs(release)
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE:
		return stackKitApplicationUpdateArgs(release, workDir, command)
	case stackkitcommand.IsAdvancedOperation(command.Operation):
		return stackKitAdvancedOperationArgs(release, workDir, specPath, command)
	default:
		operationArgs, err = stackKitOperationArgs(command)
	}
	return operationArgs, nil, err
}

func stackKitCatalogCommandArgs(
	release stackkitrelease.Release,
	command *agentpb.StackKitCommand,
	render func(stackkitrelease.AdvancedOperationsCatalog, *agentpb.StackKitCommand) ([]string, error),
) ([]string, error) {
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, err
	}
	return render(catalog, command)
}

func stackKitMonitoringReconcileArgs(release stackkitrelease.Release) ([]string, error) {
	// The pinned release must list the operation; its argv is the catalog's
	// constant (no placeholder), so no request field reaches it.
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, err
	}
	if err := catalog.Dispatchable(stackkitcommand.MonitoringReconcileCatalogOperation); err != nil {
		return nil, err
	}
	return catalog.RenderRequiredArgv(stackkitcommand.MonitoringReconcileCatalogOperation, nil)
}

// bindStackKitDecisionReceipt adds the decision receipt to a successfully
// rendered stack operation; a host operation takes none.
func bindStackKitDecisionReceipt(workDir string, command *agentpb.StackKitCommand, operationArgs, tempFiles []string, argsErr error) ([]string, []string, error) {
	if argsErr != nil {
		return operationArgs, tempFiles, argsErr
	}
	if !stackkitcommand.IsHostOperation(command.Operation) {
		boundArgs, receiptFiles, err := stackKitDecisionReceiptArgs(workDir, command, operationArgs)
		return boundArgs, append(tempFiles, receiptFiles...), err
	}
	if command.GetDecisionReceipt() != "" || command.GetDecisionPrincipal() != "" {
		return operationArgs, tempFiles, fmt.Errorf("a decision receipt covers no host operation")
	}
	return operationArgs, tempFiles, nil
}

func (executor *StackKitExecutor) appendStackKitOriginalReleaseCache(release stackkitrelease.Release, command *agentpb.StackKitCommand, operationArgs []string) ([]string, error) {
	recovery := command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER && command.OriginalRecoveryRelease != nil
	candidateSource := release.Receipt().Candidate != nil && (command.SourceGenerationInspection || command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION)
	for _, needed := range []bool{recovery, candidateSource} {
		if !needed {
			continue
		}
		cache, err := executor.persistentReleaseCache()
		if err != nil {
			return nil, err
		}
		operationArgs = append(operationArgs, "--original-release-cache", cache)
	}
	return operationArgs, nil
}

func (executor *StackKitExecutor) appendStackKitPreinstalledManifest(command *agentpb.StackKitCommand, operationArgs []string) ([]string, error) {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_INIT {
		return operationArgs, nil
	}
	manifest, err := stackKitPreinstalledManifest(executor.preinstalledManifestPath)
	if err != nil {
		return nil, err
	}
	if manifest == "" {
		return operationArgs, nil
	}
	if len(command.InventoryJson) != 0 {
		return nil, fmt.Errorf("preinstalled image INIT requires Inventory to be handed off after native admission")
	}
	// StackKits owns content, profile, release and retry admission. Keep
	// the flag on every INIT, including an already activated workspace.
	return append(operationArgs, "--preinstalled-manifest", manifest), nil
}

// materializeStackKitWorkspaceInputs writes the dispatched Inventory, or settles
// the operations digest of the pinned release when none was dispatched.
func (executor *StackKitExecutor) materializeStackKitWorkspaceInputs(workDir, releaseVersion string, command *agentpb.StackKitCommand) error {
	if len(command.InventoryJson) != 0 {
		return materializeStackKitInventory(workDir, command.InventoryJson)
	}
	return executor.settleOperationsDigest(workDir, releaseVersion, command)
}

// publishStackKitOperationDocument writes the document an operation reads from
// the workspace state folder.
func publishStackKitOperationDocument(workDir string, command *agentpb.StackKitCommand) error {
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT:
		return publishStackKitStateFile(workDir, stackKitAdvancedTrustBundlePath, command.AdvancedTrustBundle)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL:
		return publishStackKitStateFile(workDir, stackKitAgentLinkRequestPath, command.AgentLinkRequest)
	}
	return nil
}

func requireStackKitWorkspaceInstance(workDir, specPath, expected string) error {
	actual, err := WorkspaceStackKitInstanceID(workDir, specPath)
	if err != nil {
		return err
	}
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return fmt.Errorf("StackKit workspace instance identity is required")
	}
	if actual != expected {
		return fmt.Errorf("StackKit workspace instance identity does not match the dispatched authority")
	}
	return nil
}

// WorkspaceStackKitInstanceID reads the StackSpec identity of the node's
// StackKits workspace. The Guard uses it to build a local typed command (the
// UPS application stop) with the same workspace binding a dispatched command
// carries; it is host-owned configuration, never a request field.
func WorkspaceStackKitInstanceID(workDir, specPath string) (string, error) {
	specPath, err := cleanStackKitRelativePath(specPath, "stack-spec.yaml", "spec_path")
	if err != nil {
		return "", err
	}
	data, err := nodehome.ReadFile(workDir, specPath, 2<<20)
	if err != nil {
		return "", fmt.Errorf("read StackKit workspace identity: %w", err)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return "", fmt.Errorf("decode StackKit workspace identity: %w", err)
	}
	actual := specv2.ResolvedStackKitInstanceID(spec)
	if actual == "" {
		return "", fmt.Errorf("StackKit workspace has no instance identity")
	}
	return actual, nil
}

func materializeStackKitInventory(workDir string, raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > maxStackKitInventoryBytes {
		return fmt.Errorf("StackKits Inventory exceeds %d bytes", maxStackKitInventoryBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var inventory map[string]any
	if err := decoder.Decode(&inventory); err != nil {
		return fmt.Errorf("decode StackKits Inventory: %w", err)
	}
	schemaVersion, _ := inventory["schemaVersion"].(string)
	if strings.TrimSpace(schemaVersion) != "stackkit.inventory/v1" {
		return fmt.Errorf("StackKits Inventory requires schemaVersion stackkit.inventory/v1")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("StackKits Inventory must contain exactly one JSON document")
		}
		return fmt.Errorf("decode trailing StackKits Inventory data: %w", err)
	}
	if err := preserveNodeIssuedBackupBinding(workDir, inventory); err != nil {
		return err
	}
	canonical, err := json.Marshal(inventory)
	if err != nil {
		return fmt.Errorf("encode StackKits Inventory: %w", err)
	}
	canonical = append(canonical, '\n')
	if err := publishStackKitStateFile(workDir, ".stackkit/inventory.json", canonical); err != nil {
		return fmt.Errorf("publish StackKits Inventory: %w", err)
	}
	return nil
}
