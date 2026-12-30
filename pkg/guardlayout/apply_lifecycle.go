package guardlayout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

// StartLayoutTrial is called by the existing independent trial supervisor.
// It quiesces the old daemon before any custody inode changes owner.
func StartLayoutTrial(ctx context.Context, opts Options, id string) error {
	opts.defaults()
	return startLayoutTrial(ctx, &opts, id, true)
}

func startLayoutTrial(ctx context.Context, opts *Options, id string, activate bool) error {
	unlock, err := lockLayoutState(opts)
	if err != nil {
		return err
	}
	defer unlock()
	trial, err := readLayoutTrial(opts)
	if err != nil {
		return err
	}
	if trial.ID != id || trial.Phase != "prepared" {
		return errors.New("layout trial is not the prepared transition")
	}
	transition := func() error {
		// Reserve the transfer before stopping: a failed metadata write leaves
		// the current daemon running and original custody untouched.
		trial.Phase = "transferring"
		if err := writeLayoutTrial(opts, trial); err != nil {
			return err
		}
		if activate && trial.Legacy {
			if err := opts.Runner.Run(ctx, "systemctl", "stop", AgentUnit); err != nil {
				return err
			}
		}
		trial.CustodyStarted = true
		if err := writeLayoutTrial(opts, trial); err != nil {
			return err
		}
		if err := transferDaemonCustody(opts, trial.UID, trial.GID); err != nil {
			return err
		}
		if err := writeFile(filepath.Join(opts.path(systemdDir), AgentUnit), AgentUnitText(trial.Params), 0o644, true); err != nil {
			return err
		}
		if err := opts.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
			return err
		}
		if err := opts.Runner.Run(ctx, "systemctl", "enable", AgentUnit); err != nil {
			return err
		}
		if activate {
			trial.StartAttempted = true
			if err := writeLayoutTrial(opts, trial); err != nil {
				return err
			}
			if err := opts.Runner.Run(ctx, "systemctl", "start", AgentUnit); err != nil {
				return err
			}
		}
		trial.Phase = "trial"
		return writeLayoutTrial(opts, trial)
	}
	if err := transition(); err != nil {
		return errors.Join(err, rollbackLayoutLocked(ctx, opts))
	}
	return nil
}

// CommitLayoutTrial durably marks the acknowledged transition; the supervisor
// retains its metadata until terminal bookkeeping succeeds.
func CommitLayoutTrial(opts Options, id string) error {
	opts.defaults()
	unlock, err := lockLayoutState(&opts)
	if err != nil {
		return err
	}
	defer unlock()
	trial, err := readLayoutTrial(&opts)
	if err != nil {
		return err
	}
	if trial.ID != id || (trial.Phase != "trial" && trial.Phase != "committed") {
		return errors.New("layout trial is not ready to commit")
	}
	trial.Phase = "committed"
	return writeLayoutTrial(&opts, trial)
}

// LayoutTrialPhase reads only the protected lifecycle record, never handoff data.
func LayoutTrialPhase(opts Options, id string) (string, error) {
	opts.defaults()
	trial, err := readLayoutTrial(&opts)
	if err != nil {
		return "", err
	}
	if trial.ID != id {
		return "", errors.New("layout trial identity changed")
	}
	return trial.Phase, nil
}

// FinishLayoutTrial removes metadata only after terminal outcome bookkeeping.
func FinishLayoutTrial(opts Options, id string) error {
	opts.defaults()
	unlock, err := lockLayoutState(&opts)
	if err != nil {
		return err
	}
	defer unlock()
	return finishLayoutTrialLocked(&opts, id)
}

func finishLayoutTrialLocked(opts *Options, id string) error {
	trial, err := readLayoutTrial(opts)
	if err != nil {
		return err
	}
	if trial.ID != id || (trial.Phase != "committed" && trial.Phase != "rolled_back") {
		return errors.New("layout trial has no durable terminal disposition")
	}
	root, err := privatefs.Open(opts.path(ExecutorStateDir))
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(layoutTrialFile)
}

func rollbackLayout(ctx context.Context, opts *Options) error {
	unlock, err := lockLayoutState(opts)
	if err != nil {
		return err
	}
	defer unlock()
	return rollbackLayoutLocked(ctx, opts)
}

func rollbackLayoutLocked(ctx context.Context, opts *Options) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	trial, err := readLayoutTrial(opts)
	if err != nil {
		return fmt.Errorf("load original layout custody: %w", err)
	}
	if trial.Phase == "committed" {
		return errors.New("an acknowledged layout must be finalized, not rolled back")
	}
	if trial.Phase == "rolled_back" {
		return nil
	}
	if trial.StartAttempted {
		if err := opts.Runner.Run(ctx, "systemctl", "stop", AgentUnit); err != nil {
			return fmt.Errorf("stop split custody writers: %w", err)
		}
	}
	if trial.CustodyStarted {
		if err := restoreLayoutOwnership(opts, trial); err != nil {
			return fmt.Errorf("restore original layout custody: %w", err)
		}
	}
	agentUnit := filepath.Join(opts.path(systemdDir), AgentUnit)
	if trial.Legacy {
		legacy, err := os.ReadFile(agentUnit + LegacyUnitSuffix)
		if err != nil {
			return err
		}
		if err := writeFile(agentUnit, string(legacy), 0o644, true); err != nil {
			return err
		}
	} else if err := os.Remove(agentUnit); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := opts.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if trial.Legacy {
		// Start is harmless when the legacy daemon never stopped; restart would
		// terminate a failed migration's own root caller before compensation.
		if err := opts.Runner.Run(ctx, "systemctl", "start", AgentUnit); err != nil {
			return err
		}
	}
	trial.Phase = "rolled_back"
	return writeLayoutTrial(opts, trial)
}
