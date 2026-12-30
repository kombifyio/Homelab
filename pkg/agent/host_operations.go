package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Guard host operations run in the Guard itself with fixed argv: the caller
// supplies at most one validated container name or unit name and one action of
// a closed set, never an executable, argument, environment or shell fragment.
const (
	hostOperationOutputLimit = 4 << 20
	hostContainerStopSeconds = "20"
	// Exit codes of a refused or failed host operation, like the host
	// maintenance commands: 3 refused (nothing ran), 1 failed.
	hostOperationRefusedExit = 3
)

// Stable refusal and failure codes of the Guard host operations.
const (
	hostCodeContainerManaged   = "container_managed"
	hostCodeContainerProtected = "container_protected"
	hostCodeContainerNotFound  = "container_not_found"
	hostCodeContainerAutoClean = "container_autoremove"
	hostCodeUnitNotFound       = "unit_not_found"
	hostCodeUnitInstance       = "unit_instance_unknown"
	hostCodeUnitProtected      = "unit_protected"
	hostCodeEngineUnavailable  = "engine_unavailable"
	hostCodeActionFailed       = "action_failed"
	hostCodePrecheckFailed     = "precheck_failed"
	hostCodeReadbackFailed     = "readback_failed"
	hostCodeStateNotReached    = "state_not_reached"
	hostCodeJournalUnavailable = "journal_unavailable"
	hostCodeJournalReadFailed  = "journal_read_failed"
)

// hostOperationRefusal is a refusal before any change: the node is unchanged.
type hostOperationRefusal struct{ code, message string }

func (r *hostOperationRefusal) Error() string { return r.code + ": " + r.message }

// hostInspectAvailable reports whether this Guard can read the machine, which
// needs only the process table.
func hostInspectAvailable() bool { return runtime.GOOS == "linux" && installedTool("ps") }

func installedTool(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// executeHostOperation runs one Guard host operation and shapes its result as
// a stackkit.command-result/v1 document.
func executeHostOperation(ctx context.Context, command *agentpb.StackKitCommand, started time.Time) *agentpb.StackKitResult {
	result := &agentpb.StackKitResult{
		CommandId:                  command.CommandId,
		CommandResultSchemaVersion: stackKitCommandResultVersion,
		EventsSchemaVersion:        stackKitRolloutEventVersion,
		StartedAtUnix:              started.Unix(),
		Release:                    cloneStackKitReleasePin(command.Release),
	}
	timeout := 2 * time.Minute
	if command.TimeoutSeconds > 0 {
		timeout = time.Duration(command.TimeoutSeconds) * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var data stackkitcommand.HostOperationData
	var err error
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES:
		data, err = listHostProcesses(runCtx, command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS:
		data, err = listHostContainers(runCtx, command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION:
		data, err = runContainerAction(runCtx, command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION:
		data, err = runSystemdAction(runCtx, command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES:
		data, err = readContainerPackages(runCtx, command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL:
		data, err = readUnitJournal(runCtx, command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE:
		data, err = prepareContainerRuntime(runCtx, command)
	default:
		err = fmt.Errorf("unsupported Guard host operation %s", command.Operation.String())
	}
	result.FinishedAtUnix = time.Now().UTC().Unix()
	return finishHostOperationResult(result, command, data, err)
}

func finishHostOperationResult(result *agentpb.StackKitResult, command *agentpb.StackKitCommand, data stackkitcommand.HostOperationData, err error) *agentpb.StackKitResult {
	envelope := struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          any    `json:"data"`
	}{SchemaVersion: stackKitCommandResultVersion, Command: stackkitcommand.ResultCommandName(command.Operation), Status: "success"}
	data.SchemaVersion = stackkitcommand.HostOperationsSchema
	envelope.Data = data
	result.Success = err == nil
	var refusal *hostOperationRefusal
	switch {
	case err == nil:
	case errors.As(err, &refusal):
		envelope.Status, result.ExitCode = "denied", hostOperationRefusedExit
		envelope.Data = hostOperationProblem{SchemaVersion: stackkitcommand.HostOperationsSchema, Refusal: &hostOperationCode{Code: refusal.code, Message: refusal.message}}
		result.Stderr = secrets.Redact(refusal.Error())
	default:
		envelope.Status, result.ExitCode = "failed", 1
		code := hostCodePrecheckFailed
		var failure *hostOperationFailure
		if errors.As(err, &failure) {
			code = failure.code
		}
		envelope.Data = hostOperationProblem{SchemaVersion: stackkitcommand.HostOperationsSchema, Failure: &hostOperationCode{Code: code, Message: secrets.Redact(err.Error())}, ContainerRuntime: data.ContainerRuntime}
		result.Stderr = secrets.Redact(err.Error())
	}
	encoded, encodeErr := json.Marshal(envelope)
	if encodeErr != nil {
		result.Success, result.ExitCode = false, 1
		result.Stderr = secrets.Redact("encode Guard host operation result: " + encodeErr.Error())
		return result
	}
	result.CommandResultJson = encoded
	return result
}

type hostOperationCode struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type hostOperationProblem struct {
	SchemaVersion string             `json:"schema_version"`
	Refusal       *hostOperationCode `json:"refusal,omitempty"`
	Failure       *hostOperationCode `json:"failure,omitempty"`
	// ContainerRuntime is the receipt of a preparation that failed part-way.
	ContainerRuntime *containerruntime.Receipt `json:"container_runtime,omitempty"`
}

// hostOperationFailure is a failure after the Guard started work.
type hostOperationFailure struct {
	code string
	err  error
}

func (f *hostOperationFailure) Error() string { return f.err.Error() }
func (f *hostOperationFailure) Unwrap() error { return f.err }

// runHostTool runs one executable with fixed argv and a minimal environment. The
// locale is pinned so numbers and states parse the same on every node.
func runHostTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	stdout, _, err := runHostToolNotices(ctx, name, args...)
	return stdout, err
}

// runHostToolNotices also returns what a successful tool wrote to stderr.
func runHostToolNotices(ctx context.Context, name string, args ...string) ([]byte, string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return nil, "", &hostOperationFailure{code: hostCodeEngineUnavailable, err: fmt.Errorf("%s is not available on this node", name)}
	}
	if name == "docker" {
		if err := containerruntime.EngineMayBeAsked(ctx); err != nil {
			return nil, "", &hostOperationFailure{code: hostCodeEngineUnavailable, err: err}
		}
	}
	process := exec.CommandContext(ctx, path, args...) // #nosec G204 -- fixed executable names and validated, flag-free arguments.
	process.Env = []string{"LC_ALL=C", "LANG=C", "PATH=" + os.Getenv("PATH")}
	var stdout, stderr bytes.Buffer
	process.Stdout = &limitedWriter{buffer: &stdout, remaining: hostOperationOutputLimit}
	process.Stderr = &limitedWriter{buffer: &stderr, remaining: 64 << 10}
	if err := process.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return stdout.Bytes(), "", fmt.Errorf("%s %s failed: %s", name, args[0], message)
	}
	return stdout.Bytes(), stderr.String(), nil
}

type limitedWriter struct {
	buffer    *bytes.Buffer
	remaining int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.remaining > 0 {
		keep := p
		if len(keep) > w.remaining {
			keep = keep[:w.remaining]
		}
		w.buffer.Write(keep)
		w.remaining -= len(keep)
	}
	return len(p), nil
}

func hostListLimit(command *agentpb.StackKitCommand) int {
	if command.HostListLimit > 0 {
		return int(command.HostListLimit)
	}
	return stackkitcommand.HostListDefaultLimit
}

// listHostProcesses reads the process table, busiest first. Only the
// executable name is reported, never the command line.
func listHostProcesses(ctx context.Context, command *agentpb.StackKitCommand) (stackkitcommand.HostOperationData, error) {
	output, err := runHostTool(ctx, "ps", "-eo", "pid=,ppid=,user:32=,pcpu=,pmem=,etimes=,unit:64=,comm=", "--sort=-pcpu")
	if err != nil {
		return stackkitcommand.HostOperationData{}, err
	}
	processes := parseHostProcesses(string(output))
	data := stackkitcommand.HostOperationData{Total: len(processes)}
	if limit := hostListLimit(command); len(processes) > limit {
		processes, data.Truncated = processes[:limit], true
	}
	data.Processes = processes
	return data, nil
}

func parseHostProcesses(output string) []stackkitcommand.HostProcess {
	processes := make([]stackkitcommand.HostProcess, 0, 128)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		cpu, cpuErr := strconv.ParseFloat(fields[3], 64)
		memory, memoryErr := strconv.ParseFloat(fields[4], 64)
		elapsed, elapsedErr := strconv.ParseInt(fields[5], 10, 64)
		if pidErr != nil || ppidErr != nil || cpuErr != nil || memoryErr != nil || elapsedErr != nil {
			continue
		}
		unit := fields[6]
		if unit == "-" {
			unit = ""
		}
		processes = append(processes, stackkitcommand.HostProcess{
			PID: pid, ParentPID: ppid, User: fields[2], CPUPercent: cpu, MemoryPercent: memory, ElapsedSeconds: elapsed,
			Unit: unit, Command: strings.Join(fields[7:], " "),
		})
	}
	sort.SliceStable(processes, func(i, j int) bool { return processes[i].CPUPercent > processes[j].CPUPercent })
	return processes
}

const containerListFormat = "{{.ID}}\t{{.Names}}\t{{.Image}}\t{{.State}}\t{{.Status}}\t{{.Ports}}\t" +
	`{{.Label "com.docker.compose.project"}}` + "\t" + `{{.Labels}}`

// parseDockerLabels reads the `k=v,k2=v2` summary of `docker ps`. The format
// escapes nothing, so a segment that does not start like a label key continues
// the previous value.
func parseDockerLabels(raw string) map[string]string {
	labels := map[string]string{}
	last := ""
	for _, segment := range strings.Split(raw, ",") {
		if key, value, ok := strings.Cut(segment, "="); ok && dockerLabelKeyPattern.MatchString(strings.TrimSpace(key)) {
			last = strings.TrimSpace(key)
			labels[last] = value
			continue
		}
		if last != "" {
			labels[last] += "," + segment
		}
	}
	return labels
}

var dockerLabelKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// listHostContainers lists every container, running or not, and marks the
// StackKits-managed ones. Only the Compose project and that flag are reported
// from the labels; the rest of the label set stays on the host.
func listHostContainers(ctx context.Context, command *agentpb.StackKitCommand) (stackkitcommand.HostOperationData, error) {
	output, err := runHostTool(ctx, "docker", "ps", "--all", "--no-trunc", "--format", containerListFormat)
	if err != nil {
		return stackkitcommand.HostOperationData{}, err
	}
	containers := make([]stackkitcommand.HostContainer, 0, 32)
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(fields) != 8 || strings.TrimSpace(fields[0]) == "" {
			continue
		}
		containers = append(containers, stackkitcommand.HostContainer{
			ID: fields[0], Name: firstContainerName(fields[1]), Image: fields[2], State: fields[3], Status: fields[4],
			Ports: fields[5], Project: fields[6], Managed: stackkitcommand.IsManagedContainer(parseDockerLabels(fields[7])),
		})
	}
	data := stackkitcommand.HostOperationData{Total: len(containers)}
	if limit := hostListLimit(command); len(containers) > limit {
		containers, data.Truncated = containers[:limit], true
	}
	data.Containers = containers
	return data, nil
}

func firstContainerName(names string) string {
	name, _, _ := strings.Cut(names, ",")
	return strings.TrimPrefix(strings.TrimSpace(name), "/")
}

type containerFacts struct {
	id, name, state     string
	managed, autoRemove bool
}

func inspectContainer(ctx context.Context, ref string) (containerFacts, error) {
	output, err := runHostTool(ctx, "docker", "inspect", "--type", "container", "--format",
		`{{.Id}}`+"\t"+`{{.Name}}`+"\t"+`{{.State.Status}}`+"\t"+`{{.HostConfig.AutoRemove}}`+"\t"+`{{json .Config.Labels}}`, ref)
	if err != nil {
		if strings.Contains(err.Error(), "No such") {
			return containerFacts{}, &hostOperationRefusal{code: hostCodeContainerNotFound, message: "no container named " + ref + " exists on this node"}
		}
		return containerFacts{}, err
	}
	fields := strings.Split(strings.TrimSpace(string(output)), "\t")
	if len(fields) != 5 || fields[0] == "" {
		return containerFacts{}, fmt.Errorf("docker inspect returned an unreadable container record")
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(fields[4]), &labels); err != nil && fields[4] != "null" {
		return containerFacts{}, fmt.Errorf("docker inspect returned unreadable container labels")
	}
	return containerFacts{
		id: fields[0], name: strings.TrimPrefix(fields[1], "/"), state: fields[2],
		autoRemove: fields[3] == "true", managed: stackkitcommand.IsManagedContainer(labels),
	}, nil
}

// verifyHostMutation checks the proof again right before the change, because
// the reads before it can outlast the short claim.
func verifyHostMutation(ctx context.Context, command *agentpb.StackKitCommand) error {
	_, err := nodeproof.Verify(ctx, command, rilPurposeKeyFile(), time.Now().UTC())
	return err
}

// runContainerAction starts, stops or restarts one unmanaged container. A
// StackKits-managed container and the platform's own agents are refused: the
// former change only through managed service actions.
func runContainerAction(ctx context.Context, command *agentpb.StackKitCommand) (stackkitcommand.HostOperationData, error) {
	ref, action := strings.TrimSpace(command.HostTarget), strings.TrimSpace(command.HostAction)
	before, err := inspectContainer(ctx, ref)
	if err != nil {
		return stackkitcommand.HostOperationData{}, err
	}
	if before.managed {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeContainerManaged, message: "container " + before.name + " is managed by StackKits; use the managed service actions"}
	}
	if before.autoRemove {
		// Stopping such a container deletes it, and deleting is no host action.
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeContainerAutoClean, message: "container " + before.name + " is removed when it stops, which is a deletion and no host action"}
	}
	if stackkitcommand.ProtectedHostContainer(before.name) {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeContainerProtected, message: "container " + before.name + " belongs to the management path"}
	}
	// The resolved id, not the name, is acted on, so a rename between the
	// check and the action cannot redirect it.
	args := []string{action, before.id}
	if action != stackkitcommand.HostActionStart {
		args = []string{action, "--time", hostContainerStopSeconds, before.id}
	}
	if err := verifyHostMutation(ctx, command); err != nil {
		return stackkitcommand.HostOperationData{}, err
	}
	if _, err := runHostTool(ctx, "docker", args...); err != nil {
		return stackkitcommand.HostOperationData{}, &hostOperationFailure{code: hostCodeActionFailed, err: err}
	}
	after, err := inspectContainer(ctx, before.id)
	if err != nil {
		return stackkitcommand.HostOperationData{}, &hostOperationFailure{code: hostCodeReadbackFailed, err: err}
	}
	want := "running"
	if action == stackkitcommand.HostActionStop {
		want = "exited"
	}
	if after.state != want {
		return stackkitcommand.HostOperationData{}, &hostOperationFailure{code: hostCodeStateNotReached, err: fmt.Errorf("container %s is %s after %s, expected %s", before.name, after.state, action, want)}
	}
	return stackkitcommand.HostOperationData{Receipt: &stackkitcommand.HostActionReceipt{
		Target: ref, Action: action, StateBefore: before.state, StateAfter: after.state,
	}}, nil
}

type unitFacts struct {
	id, load, active string
	// names are the unit's id and aliases; related are the units that require
	// or are bound to it, which stop together with it, and the units it
	// conflicts with, which its start stops.
	names, related []string
	// wanted: another unit of this node pulls in exactly this unit.
	wanted bool
}

// unitNames splits a list systemctl prints. It quotes a name that holds a
// backslash and doubles the backslash.
func unitNames(value string) []string {
	names := strings.Fields(value)
	for i, name := range names {
		if plain, err := strconv.Unquote(name); err == nil && strings.HasPrefix(name, `"`) {
			names[i] = plain
		}
	}
	return names
}

func readUnit(ctx context.Context, unit string) (unitFacts, error) {
	output, err := runHostTool(ctx, "systemctl", "show", "--property=Id", "--property=Names", "--property=LoadState",
		"--property=ActiveState", "--property=WantedBy", "--property=RequiredBy", "--property=BoundBy", "--property=ConsistsOf", "--property=Conflicts", "--property=ConflictedBy", unit)
	if err != nil {
		return unitFacts{}, err
	}
	var facts unitFacts
	for _, line := range strings.Split(string(output), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "LoadState":
			facts.load = value
		case "ActiveState":
			facts.active = value
		case "Id":
			facts.id = value
			facts.names = append(facts.names, value)
		case "Names":
			facts.names = append(facts.names, unitNames(value)...)
		case "WantedBy":
			facts.wanted = facts.wanted || value != ""
		case "RequiredBy", "BoundBy", "ConsistsOf", "Conflicts", "ConflictedBy":
			facts.wanted = facts.wanted || (key == "RequiredBy" && value != "")
			facts.related = append(facts.related, unitNames(value)...)
		}
	}
	if facts.load == "" || facts.active == "" {
		return unitFacts{}, fmt.Errorf("systemctl returned no state for %s", unit)
	}
	return facts, nil
}

// protectedUnitReach names the protected unit a change of this unit would hit:
// one of its aliases, or one that requires it, is bound to it, consists of it or
// conflicts with it (a conflict stops either side when the other starts).
func protectedUnitReach(facts unitFacts) string {
	for _, name := range append(append([]string(nil), facts.names...), facts.related...) {
		if stackkitcommand.ProtectedHostUnit(name) {
			return name
		}
	}
	return ""
}

// Message ids systemd gives the end of a start job and of a stop job.
const (
	journalUnitStarted = "39f53479d3a045ac8e11786248231fbf"
	journalUnitStopped = "9d1aaa27d60140bd96365438aad20286"
)

// unitInstanceKnown reports a template instance this node itself knows. systemd
// reports any instance of an existing template as loaded, so a start could
// create an instance the caller made up. Known is one that is up or failed, one
// another unit pulls in, and one that systemd started or stopped before, as the
// node's journal says. Only systemd (process 1) writes those records, and
// loading a made-up instance writes none. A journal that cannot be read knows
// nothing.
func unitInstanceKnown(ctx context.Context, unit string, facts unitFacts) bool {
	if facts.active == "active" || facts.active == "activating" || facts.active == "failed" || facts.wanted {
		return true
	}
	id := unit
	if stackkitcommand.ValidHostUnit(facts.id) {
		id = facts.id
	}
	output, err := runHostTool(ctx, "journalctl", "--lines=1", "--no-pager", "--output=json", "--output-fields=UNIT",
		"_PID=1", "MESSAGE_ID="+journalUnitStarted, "MESSAGE_ID="+journalUnitStopped, "UNIT="+id)
	return err == nil && bytes.HasPrefix(bytes.TrimSpace(output), []byte("{"))
}

// runSystemdAction starts, stops or restarts one service unit. Units of the
// management path are refused again here: the node does not trust the caller.
func runSystemdAction(ctx context.Context, command *agentpb.StackKitCommand) (stackkitcommand.HostOperationData, error) {
	unit, action := strings.TrimSpace(command.HostTarget), strings.TrimSpace(command.HostAction)
	if stackkitcommand.ProtectedHostUnit(unit) {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeUnitProtected, message: "unit " + unit + " belongs to the management path"}
	}
	facts, err := readUnit(ctx, unit)
	if err != nil {
		return stackkitcommand.HostOperationData{}, err
	}
	if facts.load != "loaded" {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeUnitNotFound, message: "unit " + unit + " is " + facts.load}
	}
	if reach := protectedUnitReach(facts); reach != "" {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeUnitProtected, message: "unit " + unit + " is tied to " + reach + ", which belongs to the management path"}
	}
	if strings.Contains(unit, "@") && !unitInstanceKnown(ctx, unit, facts) {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeUnitInstance, message: "unit instance " + unit + " is not running, and this node has no record that it ran before"}
	}
	before := facts.active
	if err := verifyHostMutation(ctx, command); err != nil {
		return stackkitcommand.HostOperationData{}, err
	}
	if _, err := runHostTool(ctx, "systemctl", action, unit); err != nil {
		return stackkitcommand.HostOperationData{}, &hostOperationFailure{code: hostCodeActionFailed, err: err}
	}
	afterFacts, err := readUnit(ctx, unit)
	if err != nil {
		return stackkitcommand.HostOperationData{}, &hostOperationFailure{code: hostCodeReadbackFailed, err: err}
	}
	after := afterFacts.active
	ok := after == "active" || after == "activating"
	if action == stackkitcommand.HostActionStop {
		ok = after == "inactive" || after == "failed"
	}
	if !ok {
		return stackkitcommand.HostOperationData{}, &hostOperationFailure{code: hostCodeStateNotReached, err: fmt.Errorf("unit %s is %s after %s", unit, after, action)}
	}
	return stackkitcommand.HostOperationData{Receipt: &stackkitcommand.HostActionReceipt{
		Target: unit, Action: action, StateBefore: before, StateAfter: after,
	}}, nil
}

// readUnitJournal reads the recent journal of one service unit. The caller
// chooses the unit, an entry count and a look-back window; the argv is fixed.
// It never changes the node.
func readUnitJournal(ctx context.Context, command *agentpb.StackKitCommand) (stackkitcommand.HostOperationData, error) {
	unit := command.HostTarget
	if !installedTool("systemctl") || !installedTool("journalctl") {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeJournalUnavailable, message: "this node has no systemd journal"}
	}
	facts, err := readUnit(ctx, unit)
	if err != nil {
		if strings.Contains(err.Error(), "not been booted with systemd") {
			return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeJournalUnavailable, message: "this node does not run systemd"}
		}
		return stackkitcommand.HostOperationData{}, err
	}
	// Any other load state (masked, bad-setting, error) is a unit whose journal
	// explains it.
	if facts.load == "not-found" {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeUnitNotFound, message: "unit " + unit + " is not-found"}
	}
	// The journal knows a unit by its id only, never by an alias such as
	// sshd.service for ssh.service.
	id := unit
	if stackkitcommand.ValidHostUnit(facts.id) {
		id = facts.id
	}
	limit, sinceMinutes := stackkitcommand.HostJournalBounds(command)
	// Newest first, so the output bound cuts the oldest entries; one entry more
	// than asked tells whether older ones were left out.
	output, err := runHostTool(ctx, "journalctl", "--unit="+id, "--since=-"+strconv.Itoa(sinceMinutes)+"min",
		"--lines="+strconv.Itoa(limit+1), "--reverse", "--no-pager", "--output=json", "--output-fields=MESSAGE,PRIORITY,SYSLOG_IDENTIFIER,_PID")
	if err != nil {
		return stackkitcommand.HostOperationData{}, &hostOperationFailure{code: hostCodeJournalReadFailed, err: err}
	}
	if len(bytes.TrimSpace(output)) == 0 {
		// The JSON output says nothing about a node without any journal; this
		// read does, so a missing journal is never reported as a quiet unit.
		_, notices, err := runHostToolNotices(ctx, "journalctl", "--disk-usage", "--no-pager")
		if err != nil {
			return stackkitcommand.HostOperationData{}, &hostOperationFailure{code: hostCodeJournalReadFailed, err: err}
		}
		if strings.Contains(notices, "No journal files were found") {
			return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeJournalUnavailable, message: "this node keeps no systemd journal"}
		}
	}
	entries, truncated := parseUnitJournal(output, limit)
	return stackkitcommand.HostOperationData{
		Journal: &stackkitcommand.HostUnitJournal{
			Unit: unit, LoadState: facts.load, ActiveState: facts.active, SinceMinutes: sinceMinutes, Entries: entries,
		},
		Truncated: truncated || len(output) >= hostOperationOutputLimit,
	}, nil
}

// parseUnitJournal reads `journalctl --output=json --reverse` and returns at
// most limit redacted entries, oldest first. truncated reports entries left out.
func parseUnitJournal(output []byte, limit int) (entries []stackkitcommand.HostJournalEntry, truncated bool) {
	entries = make([]stackkitcommand.HostJournalEntry, 0, limit)
	for _, line := range bytes.Split(output, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) == 0 || line[0] != '{' {
			continue
		}
		var record struct {
			Realtime   string          `json:"__REALTIME_TIMESTAMP"`
			Message    json.RawMessage `json:"MESSAGE"`
			Priority   json.RawMessage `json:"PRIORITY"`
			Identifier json.RawMessage `json:"SYSLOG_IDENTIFIER"`
			PID        json.RawMessage `json:"_PID"`
		}
		micros := int64(0)
		err := json.Unmarshal(line, &record)
		if err == nil {
			micros, err = strconv.ParseInt(record.Realtime, 10, 64)
		}
		if err != nil || len(entries) == limit {
			truncated = true
			continue
		}
		entry := stackkitcommand.HostJournalEntry{Timestamp: time.UnixMicro(micros).UTC()}
		entry.Message, entry.Shortened = journalText(record.Message)
		entry.Identifier, _ = journalText(record.Identifier)
		if text, _ := journalText(record.Priority); len(text) == 1 && text[0] >= '0' && text[0] <= '7' {
			priority := int(text[0] - '0')
			entry.Priority = &priority
		}
		if text, _ := journalText(record.PID); text != "" {
			entry.PID, _ = strconv.Atoi(text)
		}
		entries = append(entries, entry)
	}
	slices.Reverse(entries)
	redactJournal(entries)
	total := 0
	for i := len(entries) - 1; i >= 0; i-- {
		if total += len(entries[i].Message); total > stackkitcommand.HostJournalTextMaxBytes {
			return entries[i+1:], true
		}
	}
	return entries, truncated
}

// journalText decodes one journal field: a string, a byte array when it holds
// unprintable bytes, an array of values when the field repeats, or null when it
// is larger than journalctl prints (withheld). Terminal sequences and control
// characters are removed first, so they cannot split a secret past the
// redaction.
func journalText(raw json.RawMessage) (text string, withheld bool) {
	if len(raw) == 0 {
		return "", false
	}
	var values []json.RawMessage
	var numbers []int
	switch {
	case string(raw) == "null":
		return "", true
	case json.Unmarshal(raw, &text) == nil:
	case json.Unmarshal(raw, &numbers) == nil:
		decoded := make([]byte, len(numbers))
		for i, number := range numbers {
			decoded[i] = byte(number)
		}
		text = string(decoded)
	case json.Unmarshal(raw, &values) == nil:
		parts := make([]string, 0, len(values))
		for _, value := range values {
			// A repeated field holds no further repetition.
			var part string
			if json.Unmarshal(value, &part) != nil {
				withheld = true
				continue
			}
			parts = append(parts, part)
		}
		text = strings.Join(parts, "\n")
	}
	text = terminalSequencePattern.ReplaceAllString(strings.ToValidUTF8(text, "\uFFFD"), "")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)), withheld
}

var (
	terminalSequencePattern = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?`)
	keyBlockBeginPattern    = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	keyBlockEndPattern      = regexp.MustCompile(`-----END [A-Z ]*PRIVATE KEY-----`)
	keyBlockBodyPattern     = regexp.MustCompile(`^(?:[A-Za-z0-9+/=\s]+|(?:Proc-Type|DEK-Info):.*)$`)
)

// redactJournal replaces the secrets of the messages in place and bounds them.
// The journal stores each printed line as its own entry, so a private key
// spreads over many; its body lines are redacted as well.
func redactJournal(entries []stackkitcommand.HostJournalEntry) {
	inKey := false
	for i := range entries {
		entry := &entries[i]
		message := entry.Message
		switch {
		case inKey && keyBlockEndPattern.MatchString(message):
			inKey = false
			message = "[REDACTED]" + message[keyBlockEndPattern.FindStringIndex(message)[0]:]
		case inKey && keyBlockBodyPattern.MatchString(message):
			entry.Message = "[REDACTED]"
			continue
		case keyBlockBeginPattern.MatchString(message) && !keyBlockEndPattern.MatchString(message):
			inKey = true
			message = message[:keyBlockBeginPattern.FindStringIndex(message)[1]] + "[REDACTED]"
		}
		var cut bool
		entry.Message, cut = boundedJournalText(secrets.Redact(message), stackkitcommand.HostJournalMessageMaxBytes)
		entry.Shortened = entry.Shortened || cut
		entry.Identifier, _ = boundedJournalText(secrets.Redact(entry.Identifier), 128)
	}
}

func boundedJournalText(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	return strings.ToValidUTF8(text[:limit], ""), true
}
