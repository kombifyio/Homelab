package agent

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// maxHandoffSourceBytes bounds a file the Agent reads for a step; a ResolvedPlan
// is larger than the document extracted from it.
const maxHandoffSourceBytes = 32 << 20

// stackKitHandoffArgs renders one FEDERATION_HANDOFF step as a pinned-CLI
// argv. The command is validated first, on every execution path, before any
// file of the step is touched: the closed step set, Owner approval, the
// references and document of the step, the link release gate and the
// Inventory prohibition. The incoming public document is written to a 0600
// file inside the workspace's .stackkit directory, which the caller removes
// after the command through removeStackKitHandoffFiles. Every file operation
// of the step is confined to the workspace (handoffWorkspace).
func stackKitHandoffArgs(workDir string, command *agentpb.StackKitCommand) ([]string, []string, error) {
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, nil, err
	}
	step, ok := stackkitcommand.LookupHandoffStep(command.HandoffStep)
	if !ok {
		return nil, nil, fmt.Errorf("StackKit federation hand-off step is not recognized")
	}
	workspace, err := openHandoffWorkspace(workDir)
	if err != nil {
		return nil, nil, err
	}
	defer workspace.close()
	var files []string
	fail := func(err error) ([]string, []string, error) {
		workspace.removeAll(files)
		return nil, nil, err
	}
	file := ""
	if step.NeedsDocument {
		path, err := workspace.writePrivate(".stackkit", ".homelab-handoff-", ".json", command.HandoffDocument)
		if err != nil {
			return nil, nil, fmt.Errorf("write federation hand-off document: %w", err)
		}
		files = append(files, path)
		file = relativeStackKitPath(workDir, path)
	}
	ref, aux := command.HandoffRef, command.HandoffRef2
	if stackkitcommand.IsFederationLinkStep(step.Name) {
		args, linkFiles, err := federationLinkStepArgs(workspace, command, file)
		if err != nil {
			return fail(err)
		}
		return args, append(files, linkFiles...), nil
	}
	if stackkitcommand.IsIdentityJoinStep(step.Name) {
		// The step's output file is fresh for this command and removed with
		// the input after its document was collected.
		out := identityJoinOutputPath(command)
		if out != "" {
			absolute, err := workspace.removeStale(out)
			if err != nil {
				return fail(err)
			}
			files = append(files, absolute)
		}
		args, err := stackkitcommand.IdentityJoinArgs(command, file, filepath.ToSlash(out))
		if err != nil {
			return fail(err)
		}
		return args, files, nil
	}
	if stackkitcommand.IsMemberWorkloadRemovalStep(step.Name) {
		if step.ProducesDocument {
			absolute, err := workspace.removeStale(filepath.FromSlash(stackkitcommand.MemberRemovalGrantPath(ref, aux)))
			if err != nil {
				return fail(err)
			}
			files = append(files, absolute)
		}
		args, err := stackkitcommand.MemberWorkloadRemovalArgs(command, file)
		if err != nil {
			return fail(err)
		}
		return args, files, nil
	}
	var args []string
	switch step.Name {
	case stackkitcommand.HandoffMemberRestoreDrillAuthorize:
		approval, err := workspace.removeStale(filepath.FromSlash(stackkitcommand.MemberRestoreDrillPath(ref)))
		if err != nil {
			return fail(err)
		}
		capability, err := workspace.writePrivate(".stackkit", ".homelab-capability-", ".json", command.AdvancedCapability)
		if err != nil {
			return fail(fmt.Errorf("write the capability of a restore test: %w", err))
		}
		files = append(files, approval, capability)
		args = stackkitcommand.MemberRestoreDrillAuthorizeArgs(command, relativeStackKitPath(workDir, capability))
	case stackkitcommand.HandoffMemberAdmit:
		args = []string{"fleet", "admit-member", "--node", ref}
	case stackkitcommand.HandoffMemberJoin:
		args = []string{"fleet", "join", file, "--home-key-id", ref}
	case stackkitcommand.HandoffMemberCertify:
		args = []string{"fleet", "certify-member-key", file}
	case stackkitcommand.HandoffMemberImport:
		args = []string{"fleet", "import-member-key", file}
	case stackkitcommand.HandoffMemberSignRecipient:
		// The countersigned statement is the data of the CLI's result envelope
		// on stdout; collectStackKitHandoff extracts it as the document.
		args = []string{"fleet", "sign-member-recipient", file, "--challenge", ref}
	case stackkitcommand.HandoffBindingAdopt:
		args = []string{"federation", "binding", "adopt", "--binding", file}
	case stackkitcommand.HandoffLinkRequirement:
		// A read-only plan refreshes the node's ResolvedPlan; the requirement
		// is read from it afterwards.
		args = []string{"plan", "--json"}
	case stackkitcommand.HandoffPeerRequest:
		args = []string{"identity", "workload-peer", "request", "--peer-ref", ref, "--owner-approve"}
	case stackkitcommand.HandoffPeerEnroll:
		args = []string{"identity", "workload-peer", "enroll", "--peer-ref", ref, "--file", file, "--server-name", aux, "--owner-approve"}
	case stackkitcommand.HandoffPeerInstall:
		args = []string{"identity", "workload-peer", "install", "--file", file, "--home-root-sha256", aux, "--owner-approve"}
	default:
		return fail(fmt.Errorf("StackKit federation hand-off step %q has no command", step.Name))
	}
	return args, files, nil
}

// federationLinkStepArgs renders one inter-site link step. Its output file is
// removed before the command, so a stale file is never collected; the
// link-key and lease-sign outputs are removed again with the input after
// collection. The member-update-plan request stays after collection, as the
// one `fleet join` writes does.
func federationLinkStepArgs(workspace *handoffWorkspace, command *agentpb.StackKitCommand, file string) ([]string, []string, error) {
	var files []string
	out := stackkitcommand.FederationLinkOutputPath(command.HandoffStep)
	if out != "" {
		absolute, err := workspace.removeStale(filepath.FromSlash(out))
		if err != nil {
			return nil, nil, err
		}
		if command.HandoffStep != stackkitcommand.HandoffMemberUpdatePlan {
			files = append(files, absolute)
		}
	}
	args, err := stackkitcommand.FederationLinkArgs(command, file, out)
	if err != nil {
		workspace.removeAll(files)
		return nil, nil, err
	}
	return args, files, nil
}

// handoffWorkspace confines the file operations of one hand-off step to its
// workspace. os.Root refuses any path that resolves outside the workspace,
// and every directory on a path must be a real directory: a symlinked
// .stackkit or output directory is refused before anything is created, read
// or removed, also inside the workspace.
type handoffWorkspace struct {
	dir  string
	root *os.Root
}

// openHandoffWorkspace descends to workDir from the node's workspace root
// one real directory at a time, so every opening (before the command, at
// collection and at cleanup) stays below the trusted root whatever replaced a
// component meanwhile. The CLI itself resolves workDir by path.
func openHandoffWorkspace(workDir string) (*handoffWorkspace, error) {
	fail := func(err error) (*handoffWorkspace, error) {
		return nil, fmt.Errorf("open the StackKit workspace: %w", err)
	}
	base, err := filepath.Abs(filepath.Clean(commandWorkspaceRoot(workDir)))
	if err != nil {
		return fail(err)
	}
	relative, err := filepath.Rel(base, workDir)
	if err != nil || !insideFolder(base, workDir) {
		return fail(errors.New("working_directory is not inside the StackKits workspace"))
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return fail(err)
	}
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		if part == "." {
			continue
		}
		next, err := openRealDirectory(root, part)
		_ = root.Close()
		if err != nil {
			return fail(err)
		}
		root = next
	}
	return &handoffWorkspace{dir: workDir, root: root}, nil
}

// openRealDirectory opens the child directory name of root and refuses a
// symlink, also one swapped in between the check and the opening.
func openRealDirectory(root *os.Root, name string) (*os.Root, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	child, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil || !info.IsDir() || !os.SameFile(info, opened) {
		_ = child.Close()
		return nil, fmt.Errorf("%s is not a real directory", name)
	}
	return child, nil
}

func (w *handoffWorkspace) close() { _ = w.root.Close() }

// directory checks each directory of the workspace-relative path rel; with
// create, a missing one is created with mode.
func (w *handoffWorkspace) directory(rel string, create bool, mode os.FileMode) error {
	current := ""
	for _, part := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
		switch part {
		case "", ".":
			continue
		case "..":
			return errors.New("StackKit hand-off path leaves the workspace")
		}
		current = filepath.Join(current, part)
		info, err := w.root.Lstat(current)
		if create && errors.Is(err, fs.ErrNotExist) {
			if err = w.root.Mkdir(current, mode); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			info, err = w.root.Lstat(current)
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("StackKit hand-off directory %s must be a real directory inside the workspace", filepath.ToSlash(current))
		}
	}
	return nil
}

// relative maps an absolute path inside the workspace to its relative path.
func (w *handoffWorkspace) relative(path string) (string, bool) {
	rel, err := filepath.Rel(w.dir, path)
	if err != nil || filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// writePrivate writes data to a new 0600 file prefix<random>suffix in dir.
func (w *handoffWorkspace) writePrivate(dir, prefix, suffix string, data []byte) (string, error) {
	if err := w.directory(dir, true, 0o750); err != nil {
		return "", err
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	rel := filepath.Join(dir, prefix+hex.EncodeToString(random[:])+suffix)
	file, err := w.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err = file.Write(data); err == nil {
		err = file.Close()
	} else {
		_ = file.Close()
	}
	if err != nil {
		_ = w.root.Remove(rel)
		return "", err
	}
	return filepath.Join(w.dir, rel), nil
}

// removeStale makes the 0700 directory of rel and removes a stale rel; it
// returns rel's absolute path.
func (w *handoffWorkspace) removeStale(rel string) (string, error) {
	if err := w.directory(filepath.Dir(rel), true, 0o700); err != nil {
		return "", err
	}
	if err := w.root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return filepath.Join(w.dir, rel), nil
}

// removeAll removes files (absolute paths inside the workspace) whose
// directories are still real directories; anything else is left alone.
func (w *handoffWorkspace) removeAll(files []string) {
	for _, file := range files {
		rel, ok := w.relative(file)
		if !ok || w.directory(filepath.Dir(rel), false, 0) != nil {
			continue
		}
		_ = w.root.Remove(rel)
	}
}

// read reads the regular file rel, at most limit bytes.
func (w *handoffWorkspace) read(rel string, limit int64) ([]byte, error) {
	if err := w.directory(filepath.Dir(rel), false, 0); err != nil {
		return nil, err
	}
	info, err := w.root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("StackKit hand-off output is not a regular file")
	}
	file, err := w.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, limit))
}

// removeStackKitHandoffFiles removes a hand-off step's files after the
// command through the confined workspace; when the workspace no longer
// passes confinement nothing is removed.
func removeStackKitHandoffFiles(workingDirectory string, files []string) {
	if len(files) == 0 {
		return
	}
	workDir, err := confineStackKitWorkDir(workingDirectory)
	if err != nil {
		return
	}
	workspace, err := openHandoffWorkspace(workDir)
	if err != nil {
		return
	}
	defer workspace.close()
	workspace.removeAll(files)
}

// handoffOutputPath is the file the pinned CLI writes a step's document to;
// empty when the document is the command's own stdout.
func handoffOutputPath(command *agentpb.StackKitCommand) string {
	if stackkitcommand.IsIdentityJoinStep(command.HandoffStep) {
		return identityJoinOutputPath(command)
	}
	if stackkitcommand.IsFederationLinkStep(command.HandoffStep) {
		return filepath.FromSlash(stackkitcommand.FederationLinkOutputPath(command.HandoffStep))
	}
	switch command.HandoffStep {
	case stackkitcommand.HandoffMemberRestoreDrillAuthorize:
		return filepath.FromSlash(stackkitcommand.MemberRestoreDrillPath(command.HandoffRef))
	case stackkitcommand.HandoffMemberRemovalAuthorize:
		return filepath.FromSlash(stackkitcommand.MemberRemovalGrantPath(command.HandoffRef, command.HandoffRef2))
	case stackkitcommand.HandoffMemberAdmit:
		return filepath.Join(".stackkit", "fleet", "member-admissions", command.HandoffRef+".json")
	case stackkitcommand.HandoffMemberJoin:
		return filepath.Join(".stackkit", "fleet", "member-evidence-key-request.json")
	case stackkitcommand.HandoffMemberCertify:
		return filepath.Join(".stackkit", "fleet", "member-evidence-keys", command.HandoffRef+".json")
	case stackkitcommand.HandoffLinkRequirement:
		return filepath.Join("deploy", ".stackkit", "resolved-plan.json")
	}
	return ""
}

// identityJoinOutputPath is the fixed file an identity join step writes its
// document to inside the workspace's .stackkit directory; empty when the CLI
// prints it.
func identityJoinOutputPath(command *agentpb.StackKitCommand) string {
	if !stackkitcommand.IdentityJoinWritesFile(command.HandoffStep) {
		return ""
	}
	return filepath.Join(".stackkit", "identity-join", command.HandoffStep+".json")
}

// linkRequirementCapability is the one capability the Modern plan binds its
// inter-site link to.
const linkRequirementCapability = "inter-site-link"

// extractLinkRequirement returns the inter-site link requirement of a
// ResolvedPlan.
func extractLinkRequirement(plan []byte) ([]byte, error) {
	var document struct {
		Requirements map[string]json.RawMessage `json:"federationLinkRequirements"`
	}
	if err := json.Unmarshal(plan, &document); err != nil {
		return nil, fmt.Errorf("decode ResolvedPlan: %w", err)
	}
	requirement, ok := document.Requirements[linkRequirementCapability]
	if !ok {
		return nil, errors.New("ResolvedPlan declares no inter-site link requirement")
	}
	return requirement, nil
}

// collectStackKitHandoff reads the public document a successful step produced
// and returns it with the closed command-result envelope that pins its digest.
func collectStackKitHandoff(workDir string, command *agentpb.StackKitCommand, stdout []byte) ([]byte, []byte, error) {
	step, ok := stackkitcommand.LookupHandoffStep(command.HandoffStep)
	if !ok {
		return nil, nil, fmt.Errorf("StackKit federation hand-off step is not recognized")
	}
	data := map[string]any{"schemaVersion": stackkitcommand.HandoffResultVersion, "step": step.Name}
	var document []byte
	if step.ProducesDocument {
		var err error
		if path := handoffOutputPath(command); path != "" {
			document, err = readHandoffDocument(workDir, path)
			if err != nil {
				return nil, nil, err
			}
			if step.Name == stackkitcommand.HandoffLinkRequirement {
				if document, err = extractLinkRequirement(document); err != nil {
					return nil, nil, err
				}
			}
		} else if step.Name == stackkitcommand.HandoffMemberSignRecipient {
			// `fleet sign-member-recipient` prints its result envelope; the
			// countersigned host statement is its data.
			document, err = extractCountersignedStatement(stdout)
			if err != nil {
				return nil, nil, err
			}
		} else {
			document = []byte(strings.TrimSpace(string(stdout)))
		}
		if len(document) == 0 || len(document) > stackkitcommand.MaxHandoffDocumentBytes || !json.Valid(document) {
			return nil, nil, errors.New("StackKit federation hand-off produced no bounded public JSON document")
		}
		digest := sha256.Sum256(document)
		data["documentSha256"] = "sha256:" + hex.EncodeToString(digest[:])
	}
	if stackkitcommand.IsFederationLinkStep(step.Name) {
		facts, err := collectFederationLinkFacts(command, stdout, document)
		if err != nil {
			return nil, nil, err
		}
		data["linkFacts"] = facts
	}
	if step.Name == stackkitcommand.HandoffMemberJoin {
		// Homelab renews the identity of every member that had joined before
		// (design 4.3), so the CLI's own outcome travels with the document.
		var cli struct {
			Data struct {
				Outcome string `json:"outcome"`
			} `json:"data"`
		}
		if err := json.Unmarshal(stdout, &cli); err != nil ||
			(cli.Data.Outcome != stackkitcommand.MemberJoined && cli.Data.Outcome != stackkitcommand.MemberAlreadyJoined) {
			return nil, nil, errors.New("StackKit member join did not report whether the host joined now")
		}
		data["memberOutcome"] = cli.Data.Outcome
	}
	if step.Name == stackkitcommand.HandoffMemberAdmit {
		var cli struct {
			Data struct {
				HomeKeyID string `json:"homeKeyId"`
			} `json:"data"`
		}
		if err := json.Unmarshal(stdout, &cli); err != nil || cli.Data.HomeKeyID == "" {
			return nil, nil, errors.New("StackKit member admission did not report the Home owner key id")
		}
		data["homeKeyId"] = cli.Data.HomeKeyID
	}
	envelope, err := json.Marshal(map[string]any{
		"schemaVersion": stackKitCommandResultVersion,
		"command":       stackkitcommand.ResultCommandName(command.Operation),
		"status":        "success",
		"data":          data,
	})
	if err != nil {
		return nil, nil, err
	}
	return document, envelope, nil
}

// extractCountersignedStatement reads the countersigned host recipient
// statement from the `fleet sign-member-recipient` result envelope on stdout.
// The envelope must name that command and carry the statement as its data;
// the bytes returned are exactly the data object the CLI printed.
func extractCountersignedStatement(stdout []byte) ([]byte, error) {
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if json.Unmarshal(stdout, &envelope) != nil || envelope.SchemaVersion != stackkitcommand.CommandResultVersion ||
		envelope.Command != "stackkit fleet sign-member-recipient" || envelope.Status != "success" || len(envelope.Data) == 0 {
		return nil, errors.New("StackKit member recipient countersign did not report the countersigned statement")
	}
	return envelope.Data, nil
}

// collectFederationLinkFacts decodes the CLI result of a link step strictly,
// checks it against the step, its references and its output document, and
// returns the projected public facts.
func collectFederationLinkFacts(command *agentpb.StackKitCommand, stdout, document []byte) (json.RawMessage, error) {
	var cli struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(stdout, &cli); err != nil || cli.Status != "success" {
		return nil, errors.New("StackKit inter-site link step did not report a successful result")
	}
	facts, err := stackkitcommand.DecodeLinkStepData(command.HandoffStep,
		stackkitcommand.HandoffRefs{Ref: command.HandoffRef, Ref2: command.HandoffRef2}, cli.Data, document)
	if err != nil {
		return nil, err
	}
	return stackkitcommand.EncodeLinkFacts(facts)
}

func readHandoffDocument(workDir, relative string) ([]byte, error) {
	workspace, err := openHandoffWorkspace(workDir)
	if err != nil {
		return nil, fmt.Errorf("read federation hand-off document: %w", err)
	}
	defer workspace.close()
	document, err := workspace.read(relative, maxHandoffSourceBytes)
	if err != nil {
		return nil, fmt.Errorf("read federation hand-off document: %w", err)
	}
	return document, nil
}
