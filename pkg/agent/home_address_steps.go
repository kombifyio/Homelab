package agent

import (
	"context"
	"os"
	"slices"
	"time"

	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// open makes the home reachable from the internet once the sign-in in front of
// it is proven, and closes it when that proof fails, also for a home that was
// open before: an app may have been added since.
func (s homeAddressStep) open(ctx context.Context, before stackkitcommand.HomeAddress) (stackkitcommand.HomeAddress, error) {
	if before.Domain == "" {
		before.Reason = stackkitcommand.HomeAddressReasonOtherAddress
		return before, nil
	}
	if reason := homeAddressReady(ctx, s.workDir, before.Domain); reason != "" {
		return s.close(ctx, before, reason)
	}
	message := s.runPrepared(ctx, homeAddressOpenLimit)
	after, err := s.answer(ctx, message)
	if err != nil {
		return after, err
	}
	if message != "" && before.State != stackkitcommand.HomeAddressOpen {
		// The connector may run already although the step failed later.
		return s.close(ctx, after, homeAddressFailure(message))
	}
	// A home that was open and proved its sign-in again stays open when
	// kombify.me does not answer right now.
	return after, nil
}

// close stops the way in and answers with reason. When that fails the answer
// says that the home is still open.
func (s homeAddressStep) close(ctx context.Context, before stackkitcommand.HomeAddress, reason string) (stackkitcommand.HomeAddress, error) {
	if before.State != stackkitcommand.HomeAddressOpen {
		before.Reason = reason
		return before, nil
	}
	_ = s.run(ctx, "reach", "disable")
	after, err := readHomeAddress(ctx, s.workDir)
	if err != nil {
		return stackkitcommand.HomeAddress{}, err
	}
	after.Reason = reason
	if after.State == stackkitcommand.HomeAddressOpen {
		after.Reason = stackkitcommand.HomeAddressReasonNotClosed
	}
	return after, nil
}

// giveBack closes the way in first and then returns the address to kombify.me.
// done tells that nothing of it is left on this server.
func (s homeAddressStep) giveBack(ctx context.Context, before stackkitcommand.HomeAddress) (answer stackkitcommand.HomeAddress, done bool, err error) {
	if before.State == stackkitcommand.HomeAddressOpen {
		// What the command says does not matter, only whether the way in is closed:
		// kombify.me may have taken the address back already, and then it complains
		// about a key that is gone.
		_ = s.run(ctx, "reach", "disable")
		if before, err = readHomeAddress(ctx, s.workDir); err != nil {
			return stackkitcommand.HomeAddress{}, false, err
		}
		if before.State == stackkitcommand.HomeAddressOpen {
			before.Reason = stackkitcommand.HomeAddressReasonNotClosed
			return before, false, nil
		}
	}
	answer, err = s.answer(ctx, s.run(ctx, "reach", "registration", "remove"))
	return answer, err == nil && answer.State == stackkitcommand.HomeAddressNone, err
}

// answer reads what the home holds after a step. An open address carries no
// reason: it is open, and what else the CLI said is not this answer's subject.
func (s homeAddressStep) answer(ctx context.Context, message string) (stackkitcommand.HomeAddress, error) {
	after, err := readHomeAddress(ctx, s.workDir)
	if err != nil {
		return stackkitcommand.HomeAddress{}, err
	}
	if message != "" && after.State != stackkitcommand.HomeAddressOpen {
		after.Reason = stackkitcommand.HomeAddressReason(message)
		if after.Reason == "" && after.State == stackkitcommand.HomeAddressNone {
			after.Reason = stackkitcommand.HomeAddressReasonRefused
		}
	}
	return after, nil
}

func homeAddressFailure(message string) string {
	if reason := stackkitcommand.HomeAddressReason(message); reason != "" {
		return reason
	}
	return stackkitcommand.HomeAddressReasonRefused
}

type homeAddressStep struct {
	binary, workDir string
	args            []string
	// language of the confirmation mail, one of a closed list or empty.
	language string
	// observes marks a question that never wakes a stopped engine.
	observes bool
}

// run runs another fixed subcommand with the prepared global arguments.
func (s homeAddressStep) run(ctx context.Context, operation ...string) string {
	at := slices.Index(s.args, "reach")
	if at < 0 {
		return "the prepared StackKits arguments carry no address step"
	}
	return s.execute(ctx, append(slices.Clone(s.args[:at]), operation...), homeAddressStepLimit)
}

func (s homeAddressStep) runPrepared(ctx context.Context, limit time.Duration) string {
	return s.execute(ctx, s.args, limit)
}

// execute returns "" for a success and else what the CLI said. The text stays
// on this server: only its closed reason leaves it.
func (s homeAddressStep) execute(ctx context.Context, args []string, limit time.Duration) string {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	output := newBoundedStackKitBuffer(homeAddressOutputLimit)
	process := newStackKitProcess(ctx, s.binary, args...)
	process.Dir, process.Env = s.workDir, stackKitChildEnvironment(os.Environ())
	if s.language != "" {
		process.Env = append(process.Env, "KOMBIFY_LANG="+s.language)
	}
	process.Stdout, process.Stderr = output, output
	if s.observes {
		if err := containerruntime.KeepEngineAsleep(ctx, process); err != nil {
			return err.Error()
		}
	}
	err := process.Run()
	if err == nil {
		return ""
	}
	if ctx.Err() != nil {
		return ctx.Err().Error()
	}
	return output.String() + "\n" + err.Error()
}
