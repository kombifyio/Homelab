package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

const (
	stackKitLifecycleJournal    = ".stackkit/lifecycle-mutations"
	maxStackKitLifecycleRecord  = 1 << 20
	maxStackKitLifecycleRecords = 4096
)

var stackKitUpgradeOperationPattern = regexp.MustCompile(`^upgrade-[0-9a-f]+-[0-9a-f]+$`)

// stackKitLifecycleRecord is the part of the CLI's lifecycle journal that
// selects how an interrupted upgrade is settled. The CLI verifies the signed
// journal itself before it acts; nothing here is taken as proof.
type stackKitLifecycleRecord struct {
	OperationID string `json:"operationId"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Phase       string `json:"phase"`
	Target      struct {
		Version string `json:"version"`
	} `json:"target"`
	Prior struct {
		Version string `json:"version"`
	} `json:"prior"`
}

// stackKitUpgradeResume is how an approved upgrade continues over one that was
// interrupted: a fresh `stackkit upgrade` is refused until that is settled.
type stackKitUpgradeResume struct {
	// settle first returns the home to its previous release; the approved
	// upgrade runs afterwards.
	settle []string
	// forward completes the interrupted upgrade instead of starting another.
	forward []string
	// release is the one forward completes with.
	release string
}

// interruptedStackKitUpgrade reads what the owner-approved upgrade has to
// settle first. Once the target Apply was admitted the CLI only completes the
// operation forward, with the approved release when that is newer; before that
// it returns the home to its previous release. An interrupted change set
// (same release on both sides) is not an upgrade: the CLI takes it back itself
// when an upgrade, a repair or a change set starts.
func interruptedStackKitUpgrade(workDir string, command *agentpb.StackKitCommand) (stackKitUpgradeResume, error) {
	if !command.GetOwnerApproved() || command.GetRilExecutionProof() != nil {
		// The arguments of a governed update are bound to its proof. The CLI
		// settles the interrupted one itself then, by the same rule.
		return stackKitUpgradeResume{}, nil
	}
	return approvedStackKitUpgradeResume(workDir, command)
}

// approvedStackKitUpgradeResume is interruptedStackKitUpgrade for every approved
// upgrade, also one a RIL proof approves.
func approvedStackKitUpgradeResume(workDir string, command *agentpb.StackKitCommand) (stackKitUpgradeResume, error) {
	var resume stackKitUpgradeResume
	if command.GetOperation() != agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE || command.GetDryRun() ||
		!command.GetOwnerApproved() && command.GetRilExecutionProof() == nil {
		return resume, nil
	}
	// The folder can belong to a person while the Guard runs as root: the
	// journal is read without following a link out of it.
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return resume, fmt.Errorf("open the StackKits workspace: %w", err)
	}
	defer func() { _ = root.Close() }()
	record, err := readStackKitLifecycleRecord(root, stackKitLifecycleJournal+"/active.json")
	if errors.Is(err, os.ErrNotExist) {
		return resume, nil
	}
	if err != nil {
		return resume, fmt.Errorf("read the StackKits lifecycle journal: %w", err)
	}
	if record.Kind != "upgrade" || record.Status != "active" || record.Target.Version == record.Prior.Version ||
		!stackKitUpgradeOperationPattern.MatchString(record.OperationID) {
		return resume, nil
	}
	applied, err := stackKitTargetApplyAdmitted(root, record)
	if err != nil {
		return resume, fmt.Errorf("read the interrupted StackKits upgrade: %w", err)
	}
	args := []string{"upgrade", "--recover", record.OperationID, "--json"}
	if !applied {
		resume.settle = args
		return resume, nil
	}
	resume.forward = append(args, "--forward")
	resume.release = "v" + strings.TrimPrefix(record.Target.Version, "v")
	approved := "v" + strings.TrimPrefix(strings.TrimSpace(command.TargetRelease), "v")
	if semver.IsValid(approved) && semver.Compare(approved, resume.release) > 0 {
		resume.release = approved
		resume.forward = append(resume.forward, "--to", approved)
	}
	return resume, nil
}

var errStackKitDataReturned = errors.New("the interrupted return is complete: the previous StackKits release runs again with the data saved before the update; the update was not started again")

// stackKitDataReturned reports whether a settled upgrade ended with the data
// from before it back in place. Only then had its target already been applied.
func stackKitDataReturned(answer []byte) bool {
	var result struct {
		Data struct {
			Rollback struct {
				DataRestored bool `json:"dataRestored"`
			} `json:"rollback"`
		} `json:"data"`
	}
	return json.Unmarshal(answer, &result) == nil && result.Data.Rollback.DataRestored
}

// stackKitTargetApplyAdmitted reports whether the operation ever reached its
// target Apply. A retarget returns to the Generate phases, so those are decided
// by the operation's history.
func stackKitTargetApplyAdmitted(root *os.Root, record stackKitLifecycleRecord) (bool, error) {
	switch record.Phase {
	case "target-apply-started", "target-apply-succeeded", "target-verify-started", "target-verify-succeeded",
		"commit-started", "commit-succeeded":
		return true, nil
	case "target-generate-started", "target-generate-succeeded":
	default:
		return false, nil
	}
	folder := stackKitLifecycleJournal + "/operations/" + record.OperationID
	directory, err := root.Open(folder)
	if err != nil {
		return false, err
	}
	names, err := directory.Readdirnames(maxStackKitLifecycleRecords + 1)
	_ = directory.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if len(names) > maxStackKitLifecycleRecords {
		return false, errors.New("the operation has too many records")
	}
	for _, name := range names {
		if filepath.Ext(name) != ".json" {
			continue
		}
		past, err := readStackKitLifecycleRecord(root, folder+"/"+name)
		if err != nil {
			return false, err
		}
		if past.OperationID == record.OperationID && past.Phase == "target-apply-started" {
			return true, nil
		}
	}
	return false, nil
}

func readStackKitLifecycleRecord(root *os.Root, name string) (stackKitLifecycleRecord, error) {
	var record stackKitLifecycleRecord
	info, err := root.Lstat(name)
	if err != nil {
		return record, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxStackKitLifecycleRecord {
		return record, fmt.Errorf("%s is not a lifecycle record", filepath.Base(name))
	}
	file, err := root.Open(name)
	if err != nil {
		return record, err
	}
	defer func() { _ = file.Close() }()
	return record, json.NewDecoder(io.LimitReader(file, maxStackKitLifecycleRecord)).Decode(&record)
}

// withStackKitOperationArgs replaces the operation part of prepared arguments,
// keeping the workspace and progress arguments before it.
func withStackKitOperationArgs(prepared, operation []string) ([]string, error) {
	at := slices.Index(prepared, "upgrade")
	if at < 0 {
		return nil, errors.New("the prepared StackKits arguments carry no upgrade")
	}
	return append(slices.Clone(prepared[:at]), operation...), nil
}
