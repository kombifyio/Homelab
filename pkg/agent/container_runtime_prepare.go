package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Reasons of a refused or failed preparation.
const (
	runtimeCodeNotApproved   = "runtime_not_approved"
	runtimeCodeChanged       = "runtime_changed"
	runtimeCodeUnknown       = "runtime_unknown"
	runtimeCodeBusy          = "runtime_preparation_running"
	runtimeCodePackages      = "package_manager_interrupted"
	runtimeCodeReceipt       = "receipt_unavailable"
	runtimeCodePrepareFailed = "runtime_prepare_failed"
)

const runtimeReadyWait = time.Minute

// kombifyDockerFiles are the only files the preparation script adds itself.
var kombifyDockerFiles = []string{
	"/etc/apt/keyrings/kombify-docker.asc",
	"/etc/apt/preferences.d/kombify-docker-compose",
	"/etc/apt/sources.list.d/kombify-docker-compose.list",
}

func runtimePreparationAvailable() bool {
	return runtime.GOOS == "linux" && os.Geteuid() == 0 && os.Getenv("HOMELAB_GUARD_USER") != "" &&
		installedTool("systemctl") && containerruntime.Local().Preparable()
}

// prepareContainerRuntime makes exactly the approved changes, and only while the
// server still is in the state the owner saw. It takes nothing back on its own:
// the receipt names what was added.
func prepareContainerRuntime(ctx context.Context, command *agentpb.StackKitCommand) (stackkitcommand.HostOperationData, error) {
	refuse := func(code, message string) (stackkitcommand.HostOperationData, error) {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: code, message: message}
	}
	if admitted, _ := ctx.Value(runtimePrepareExecutorKey{}).(bool); !admitted || !runtimePreparationAvailable() {
		return refuse(runtimeCodeNotApproved, "only a signed command for this server prepares its container runtime")
	}
	lock, err := lockHostPreparation()
	if err != nil {
		return refuse(runtimeCodeBusy, "another preparation of this server runs")
	}
	defer releaseStackKitRuntimeLock(lock)

	host := containerruntime.Local()
	host.Preparing = nil
	before := host.Observe(ctx)
	approved := command.GetHostRuntimePrepare()
	switch {
	case before.Reason == containerruntime.ReasonPackagesUnfinished:
		return refuse(runtimeCodePackages, "a package installation is not finished; finishing it is not part of this approval")
	case before.State == containerruntime.StateUnknown:
		return refuse(runtimeCodeUnknown, "the container runtime of this server is not one kombify prepares: "+before.Reason)
	case before.Digest != approved.GetObservedDigest() || !slices.Equal(before.Changes(), approved.GetChanges()):
		return refuse(runtimeCodeChanged, "the container runtime is no longer in the approved state")
	}
	packages, err := installedPackages(ctx)
	if err != nil {
		return refuse(runtimeCodePackages, "the installed packages cannot be read")
	}
	files := existingFiles(kombifyDockerFiles)
	receipt := containerruntime.Receipt{
		Schema: containerruntime.ReceiptSchema, CommandID: command.CommandId, ApprovalDigest: approved.ApprovalDigest,
		Changes: slices.Clone(approved.Changes), Outcome: containerruntime.OutcomeStarted, StateBefore: before.State,
		StartedAt: time.Now().UTC().Truncate(time.Second),
	}
	if err := writeRuntimeReceipt(receipt); err != nil {
		return refuse(runtimeCodeReceipt, "the receipt cannot be written on this server")
	}

	runErr := runRuntimeChanges(ctx, host, approved.Changes)
	// What happened is recorded even when the command's own time ran out.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	receipt.StateAfter = host.Observe(readCtx).State
	if now, err := installedPackages(readCtx); err == nil {
		for name, version := range now {
			if _, had := packages[name]; !had {
				receipt.PackagesAdded = append(receipt.PackagesAdded, name+"="+version)
			}
		}
		slices.Sort(receipt.PackagesAdded)
	} else if runErr == nil {
		runErr = &hostOperationFailure{code: hostCodeReadbackFailed, err: err}
	}
	for _, file := range existingFiles(kombifyDockerFiles) {
		if !slices.Contains(files, file) {
			receipt.FilesAdded = append(receipt.FilesAdded, file)
		}
	}
	receipt.Outcome = containerruntime.OutcomeReady
	if runErr != nil {
		receipt.Outcome, receipt.Reason = containerruntime.OutcomeFailed, runtimeCodePrepareFailed
		var failure *hostOperationFailure
		if errors.As(runErr, &failure) {
			receipt.Reason = failure.code
		}
	}
	finished := time.Now().UTC().Truncate(time.Second)
	receipt.FinishedAt = &finished
	if err := writeRuntimeReceipt(receipt); err != nil && runErr == nil {
		runErr = &hostOperationFailure{code: runtimeCodeReceipt, err: err}
	}
	return stackkitcommand.HostOperationData{ContainerRuntime: &receipt}, runErr
}

func runRuntimeChanges(ctx context.Context, host containerruntime.Host, changes []string) error {
	fail := func(err error) error { return &hostOperationFailure{code: runtimeCodePrepareFailed, err: err} }
	if slices.Contains(changes, containerruntime.ChangeInstallEngine) || slices.Contains(changes, containerruntime.ChangeInstallCompose) {
		process := exec.CommandContext(ctx, "sh", "-s")
		process.Stdin = strings.NewReader(containerruntime.PrepareScript)
		// The server's other packages stay as they are, and no service of the
		// household is restarted along the way.
		process.Env = []string{"LC_ALL=C", "LANG=C", "HOME=/root", "PATH=" + os.Getenv("PATH"),
			"KOMBIFY_RUNTIME_KEEP_HOST=1", "NEEDRESTART_SUSPEND=1", "NEEDRESTART_MODE=l"}
		output := newBoundedStackKitBuffer(64 << 10)
		process.Stdout, process.Stderr = output, output
		configureStackKitProcess(process)
		if err := process.Run(); err != nil {
			return fail(fmt.Errorf("the package preparation ended with an error (%w): %s", err, lastLines(output.String(), 5)))
		}
	}
	for _, step := range []struct{ change, verb string }{{containerruntime.ChangeEnableEngine, "enable"}, {containerruntime.ChangeStartEngine, "start"}} {
		if !slices.Contains(changes, step.change) {
			continue
		}
		if _, err := runHostTool(ctx, "systemctl", step.verb, "docker.service"); err != nil {
			return fail(err)
		}
	}
	deadline := time.Now().Add(runtimeReadyWait)
	for {
		state := host.Observe(ctx).State
		if state == containerruntime.StateReady {
			return nil
		}
		// A Compose plugin alone never starts an engine that runs already.
		if time.Now().After(deadline) || ctx.Err() != nil {
			return &hostOperationFailure{code: hostCodeStateNotReached, err: fmt.Errorf("the container runtime is %s after its preparation", state)}
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

func lastLines(text string, count int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.Join(lines[max(0, len(lines)-count):], " | ")
}

func installedPackages(ctx context.Context) (map[string]string, error) {
	raw, err := runHostTool(ctx, "dpkg-query", "-W", "-f", "${db:Status-Abbrev}\t${Package}\t${Version}\n")
	if err != nil {
		return nil, err
	}
	packages := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if fields := strings.Split(line, "\t"); len(fields) == 3 && !strings.HasPrefix(fields[0], "un") && !strings.HasPrefix(fields[0], "rc") {
			packages[fields[1]] = fields[2]
		}
	}
	return packages, nil
}

func existingFiles(names []string) []string {
	var found []string
	for _, name := range names {
		if _, err := os.Lstat(name); err == nil {
			found = append(found, name)
		}
	}
	return found
}

// lockHostPreparation takes the lock that makes the Guard answer busy to every
// other change until the preparation ends.
func lockHostPreparation() (*os.File, error) {
	file, err := os.OpenFile(containerruntime.PreparationLock, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, err
	}
	// The unprivileged daemon reads the lock; without it, it cannot say busy.
	if account, lookupErr := user.Lookup(os.Getenv("HOMELAB_GUARD_USER")); lookupErr == nil {
		if group, parseErr := strconv.Atoi(account.Gid); parseErr == nil {
			_ = file.Chown(0, group)
		}
	}
	_ = file.Chmod(0o640)
	if free, err := tryStackKitRuntimeLock(file, true); err != nil || !free {
		_ = file.Close()
		return nil, errors.Join(errors.New("the preparation lock is held"), err)
	}
	return file, nil
}

func writeRuntimeReceipt(receipt containerruntime.Receipt) error {
	if !receipt.Valid() {
		return errors.New("the preparation receipt is not valid")
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	folder := filepath.Dir(containerruntime.ReceiptPath)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(folder, ".container-runtime-receipt-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, writeErr := file.Write(append(raw, '\n'))
	if err := errors.Join(writeErr, file.Chmod(0o644), file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), containerruntime.ReceiptPath)
}
