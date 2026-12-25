package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"gopkg.in/yaml.v3"
)

// homeReachAnswer turns the end of one home reach step into its closed answer.
// A change that failed is an answer too: the home's own setup, which goes with
// it, is what Homelab has to know then.
func homeReachAnswer(workDir string, command *agentpb.StackKitCommand, stdout []byte, stderr string, runErr error) ([]byte, error) {
	answer := stackkitcommand.HomeReach{Step: command.HomeReach, State: stackkitcommand.HomeReachStateDone}
	domain, err := homeReachDomain(workDir, command.SpecPath)
	if err != nil {
		return nil, err
	}
	switch {
	case command.HomeReach == stackkitcommand.HomeReachCheck:
		answer.State = stackkitcommand.HomeReachStateRead
	case runErr != nil:
		answer.State, answer.Reason = stackkitcommand.HomeReachFailure(command.HomeReach, stderr+"\n"+string(stdout)+"\n"+runErr.Error(), domain)
		if answer.State == stackkitcommand.HomeReachStateNotChanged && homeReachChangeOpen(workDir) {
			// What stopped this command is not what the change is about: a change
			// from before is still on record, and StackKits refuses all else.
			answer.State = stackkitcommand.HomeReachStateUnfinished
		}
	case command.HomeReach == stackkitcommand.HomeReachAbort && stackkitcommand.HomeReachDomain(stackkitcommand.HomeReachAway, domain) &&
		stackkitcommand.HomeReachWayInStaysClosed(stderr+"\n"+string(stdout)):
		answer.State, answer.Reason = stackkitcommand.HomeReachStateWayInMissing, stackkitcommand.HomeReachReasonChangeFailed
	case command.HomeReach != stackkitcommand.HomeReachAbort && !stackkitcommand.HomeReachDomain(command.HomeReach, domain):
		return nil, errors.New("the change of the home's address ended without its new address in the setup")
	}
	return stackkitcommand.HomeReachEnvelope(answer)
}

// homeReachChangePath is where StackKits keeps a change of the home's address
// (internal/localowner).
const homeReachChangePath = ".stackkit/custody/identity-domain-migration.json"

// homeReachChangeOpen reports a change of the address that StackKits has on
// record and that has not reached its end. A record nobody can read counts as
// one: StackKits infers it again when the change goes on or is given up.
func homeReachChangeOpen(workDir string) bool {
	raw, err := os.ReadFile(filepath.Join(workDir, filepath.FromSlash(homeReachChangePath))) // #nosec G304 -- fixed path in the confined workspace.
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	var record struct {
		Finished bool `json:"finished"`
	}
	return json.Unmarshal(raw, &record) != nil || !record.Finished
}

// homeReachDomain is the address the home's setup names.
func homeReachDomain(workDir, specPath string) (string, error) {
	specPath, err := cleanStackKitRelativePath(specPath, nodehome.SpecPath, "spec_path")
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(filepath.Join(workDir, filepath.FromSlash(specPath))) // #nosec G304 -- confined workspace and cleaned relative spec path.
	if err != nil {
		return "", fmt.Errorf("read the home's setup: %w", err)
	}
	var spec struct {
		Network struct {
			Domain struct {
				Base string `yaml:"base"`
			} `yaml:"domain"`
		} `yaml:"network"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		return "", fmt.Errorf("read the home's setup: %w", err)
	}
	return spec.Network.Domain.Base, nil
}

// attachHomeReachSetup adds the home's setup to the answer. Without it Homelab
// would go on with the setup from before, so an answer without it is a failure.
func attachHomeReachSetup(workDir string, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	if !json.Valid(result.CommandResultJson) {
		return errors.New("the home reach answer is not a document")
	}
	result.WorkspaceRevision = stackKitWorkspaceRevision(workDir, command)
	if err := attachCommittedStackSpecSnapshot(workDir, command, result); err != nil {
		return fmt.Errorf("read the home's setup: %w", err)
	}
	return nil
}
