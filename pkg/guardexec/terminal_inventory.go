package guardexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/moby/moby/client"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// DockerProbeTerminal is the closed probe.docker kind that answers, per
// running container, whether the terminal rule (design section 6) admits it
// (design 9.5). It takes no other parameter and runs no docker command: the
// executor reads the engine API itself, as the terminal executor does at open.
const DockerProbeTerminal = "terminal"

// terminalInventoryEngine is what the inventory needs from the engine: the
// running containers, and the same facts and socket holders the open uses.
type terminalInventoryEngine interface {
	RunningContainers(ctx context.Context) ([]terminalRunningContainer, error)
	Facts(ctx context.Context, id string) (TerminalContainerFacts, int, error)
	SocketHolders(ctx context.Context) (map[string][]string, error)
}

// terminalRunningContainer is one entry of the engine's running list: the
// full ID and the container's own name.
type terminalRunningContainer struct{ ID, Name string }

// RunningContainers lists the running containers by full ID and name. The
// engine lists paused containers too; the rule refuses them as not_running.
func (e *mobyTerminalEngine) RunningContainers(ctx context.Context) ([]terminalRunningContainer, error) {
	list, err := e.cli.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return nil, err
	}
	running := make([]terminalRunningContainer, 0, len(list.Items))
	for _, item := range list.Items {
		running = append(running, terminalRunningContainer{ID: item.ID, Name: terminalCanonicalName(item.Names)})
	}
	return running, nil
}

// terminalCanonicalName is the container's own name among the names the
// engine lists: a legacy --link alias reads "/<parent>/<alias>" and is never
// the container's name.
func terminalCanonicalName(names []string) string {
	for _, name := range names {
		if trimmed := strings.TrimPrefix(name, "/"); trimmed != "" && !strings.Contains(trimmed, "/") {
			return trimmed
		}
	}
	return ""
}

// terminalInventory applies the rule of section 6 to every running container
// with the host facts read once. A container that disappears between the list
// and its inspection is left out; a bind source or device that cannot be
// resolved refuses the container as host_equivalent, as at open. Any other
// failure fails the whole answer, so a partial list is never reported as
// complete.
func terminalInventory(ctx context.Context, engine terminalInventoryEngine, procs terminalProcs, workspaces []string, dockerGroupID string) ([]guardbinding.TerminalEligibility, error) {
	call := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, terminalEngineCallTimeout)
	}
	listCtx, cancel := call()
	running, err := engine.RunningContainers(listCtx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("list running containers: %w", err)
	}
	if len(running) > guardbinding.MaxTerminalEligibility {
		return nil, deny(CodeProbeTruncated, "more than %d running containers", guardbinding.MaxTerminalEligibility)
	}
	host := TerminalHostFacts{Workspaces: workspaces, DockerGroupID: dockerGroupID}
	if host.UnixSockets, err = procs.UnixSockets(); err != nil {
		return nil, fmt.Errorf("read the host socket table: %w", err)
	}
	holdersCtx, cancel := call()
	host.SocketHolderNetworks, err = engine.SocketHolders(holdersCtx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("list engine-socket holders: %w", err)
	}
	items := make([]guardbinding.TerminalEligibility, 0, len(running))
	for _, entry := range running {
		factsCtx, cancel := call()
		facts, _, err := engine.Facts(factsCtx, entry.ID)
		cancel()
		var unresolved *terminalUnresolvedError
		var notFound interface{ NotFound() }
		switch {
		case errors.As(err, &unresolved):
			items = append(items, guardbinding.TerminalEligibility{ID: entry.ID, Name: entry.Name, Reason: TerminalReasonHostEquivalent})
			continue
		case errors.As(err, &notFound):
			continue
		case err != nil:
			return nil, fmt.Errorf("inspect container %s: %w", shortID(entry.ID), err)
		}
		reason, _ := TerminalEligibility(facts, host)
		items = append(items, guardbinding.TerminalEligibility{ID: facts.ID, Name: facts.Name, Eligible: reason == "", Reason: reason})
	}
	slices.SortFunc(items, func(a, b guardbinding.TerminalEligibility) int { return strings.Compare(a.Name, b.Name) })
	return items, nil
}

// probeTerminal answers probe.docker kind terminal on this host.
func (h *Host) probeTerminal(ctx context.Context) ([]byte, error) {
	// A host without the engine's socket has no containers to report: a
	// normal state, answered like the docker CLI's absence (not_found, logged
	// at debug), never as a failure.
	if _, err := os.Stat(terminalEngineSocketPath); errors.Is(err, os.ErrNotExist) {
		return nil, deny(CodeNotFound, "the container engine socket is absent")
	}
	engine, err := newMobyTerminalEngine(ctx)
	if err != nil {
		return nil, fmt.Errorf("container engine client: %w", err)
	}
	defer func() { _ = engine.Close() }()
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	items, err := terminalInventory(ctx, engine, newHostProcs(), TerminalWorkspaces, dockerGroupID())
	if err != nil {
		return nil, err
	}
	if err := guardbinding.ValidateTerminalEligibility(items); err != nil {
		return nil, err
	}
	return json.Marshal(items)
}
