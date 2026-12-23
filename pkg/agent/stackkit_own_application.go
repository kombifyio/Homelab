package agent

import (
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// writeCommandCapability writes the command's scoped capability to a private
// 0600 file in the workspace; the caller removes it after the command.
func writeCommandCapability(workDir string, command *agentpb.StackKitCommand) (string, []string, error) {
	if len(command.AdvancedCapability) == 0 {
		return "", nil, nil
	}
	if len(command.AdvancedCapability) > stackkitcommand.MaxAdvancedCapabilityBytes {
		return "", nil, fmt.Errorf("StackKit capability exceeds %d bytes", stackkitcommand.MaxAdvancedCapabilityBytes)
	}
	path, err := writeStackKitPrivateFile(workDir, ".homelab-capability-*.json", command.AdvancedCapability)
	if err != nil {
		return "", nil, fmt.Errorf("write StackKit capability: %w", err)
	}
	return relativeStackKitPath(workDir, path), []string{path}, nil
}

// stackKitApplicationUpdateArgs renders the single-application update from
// the pinned release's manual or automatic catalog entry, with the
// application-release.update capability in a private file, or the rollback or
// finalize of its release operation from application-release.rollback or
// application-release.finalize, which take no capability. A command that names
// a component renders application-release.database-move.
func stackKitApplicationUpdateArgs(release stackkitrelease.Release, workDir string, command *agentpb.StackKitCommand) ([]string, []string, error) {
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, nil, err
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, nil, err
	}
	operation := stackkitcommand.ApplicationForwardCatalogOperation(command.ApplicationReleaseStep, command.ApplicationComponentRef)
	if command.AutomaticPolicyAuthorized {
		if err := stackkitcommand.RequireAutomaticApplicationUpdate(catalog); err != nil {
			return nil, nil, err
		}
		deadline, err := stackkitcommand.AutomaticApplicationUpdateDeadline(command)
		if err != nil || !time.Now().Before(deadline) {
			return nil, nil, fmt.Errorf("automatic application update window is invalid or expired")
		}
		operation = stackkitcommand.ApplicationUpdateAutomaticOperation
	}
	if err := catalog.Dispatchable(operation); err != nil {
		return nil, nil, err
	}
	if command.ApplicationReleaseStep != "" {
		values, err := stackkitcommand.ApplicationUpdateArgValues(command, "")
		if err != nil {
			return nil, nil, err
		}
		args, err := catalog.RenderRequiredArgv(operation, values)
		return args, nil, err
	}
	capability, files, err := writeCommandCapability(workDir, command)
	if err != nil {
		return nil, nil, err
	}
	values, err := stackkitcommand.ApplicationUpdateArgValues(command, capability)
	if err == nil {
		var args []string
		if args, err = catalog.RenderRequiredArgv(operation, values); err == nil {
			// The catalog requires the flag whenever the capability names an
			// untested release; it is the Owner's acknowledgement. A database
			// move has no tested kind and takes no such flag.
			if command.AcceptUntested && command.ApplicationComponentRef == "" {
				args = append(args, "--accept-untested")
			}
			return args, files, nil
		}
	}
	removeStackKitTempFiles(files)
	return nil, nil, err
}

// stackKitOwnApplicationArgs renders one own-application operation from the
// pinned release catalog: the required argv, the capability file of an
// execution and, for a tag update the review admitted, --allow-major.
func stackKitOwnApplicationArgs(release stackkitrelease.Release, workDir string, command *agentpb.StackKitCommand) ([]string, []string, error) {
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, nil, err
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, nil, err
	}
	operation := stackkitcommand.OwnApplicationCatalogOperation(command)
	if err := catalog.Dispatchable(operation); err != nil {
		// Older StackKits releases (with own-application.review) already implement
		// `stackkit app own --action remove --review-digest ... --operation-id ...
		// --owner-approve --json` even when their catalog predates the
		// own-application.remove entry.
		if operation == "own-application."+stackkitcommand.OwnApplicationRemove && catalog.Dispatchable("own-application."+stackkitcommand.OwnApplicationReview) == nil {
			args := []string{
				"app", "own",
				"--name", command.OwnApplicationName,
				"--action", "remove",
				"--review-digest", command.OwnApplicationReviewDigest,
				"--operation-id", command.ApplicationOperationId,
				"--owner-approve",
				"--json",
			}
			return args, nil, nil
		}
		return nil, nil, err
	}
	capability, files, err := writeCommandCapability(workDir, command)
	if err != nil {
		return nil, nil, err
	}
	// The capability renders through the catalog's own optional
	// --capability {capabilityFile} group (an execution only: reads carry no
	// file); --allow-major only when the review admitted it.
	var literals []string
	if command.OwnApplicationAllowMajor {
		literals = append(literals, "--allow-major")
	}
	args, err := catalog.RenderSelectedArgv(operation, stackkitcommand.OwnApplicationArgValues(command, capability), literals...)
	if err != nil {
		removeStackKitTempFiles(files)
		return nil, nil, err
	}
	if command.OwnApplicationAllowMajor && !catalog.DeclaresOptional(operation, "--allow-major") {
		// The tag and --allow-major are part of the review digest, so the dry
		// run carries the flag its execution takes. The pinned catalog lists it
		// on own-application.update only; the review takes it only when that
		// execution declares it.
		if operation != "own-application.update.review" || !catalog.DeclaresOptional("own-application.update", "--allow-major") {
			removeStackKitTempFiles(files)
			return nil, nil, fmt.Errorf("the pinned StackKits release does not declare --allow-major for %s", operation)
		}
		args = append(args, "--allow-major")
	}
	return args, files, nil
}
