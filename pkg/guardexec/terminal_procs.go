package guardexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// TerminalRecordDir holds one root-only record per running terminal instance.
// It is tmpfs: neither a record nor an exec survives a reboot. It is created
// with MkdirAll and is never a systemd RuntimeDirectory, which systemd would
// delete whenever one instance stops.
const TerminalRecordDir = "/run/homelab-guard-terminal"

// terminalInstancePattern is one safe path segment; systemd's instance name of
// an Accept=yes socket fits it.
var terminalInstancePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidTerminalInstance reports a usable instance name.
func ValidTerminalInstance(instance string) bool {
	return terminalInstancePattern.MatchString(instance) && instance != "." && instance != ".."
}

// terminalRecord names everything the kill sequence needs to end one session's
// exec after the instance that started it is gone. The first part is written
// before attach, the leader fields once the leader is verified.
type terminalRecord struct {
	SessionID          string `json:"session_id"`
	ContainerID        string `json:"container_id"`
	ExecID             string `json:"exec_id"`
	ExecutorPID        int    `json:"executor_pid"`
	ExecutorStartTicks uint64 `json:"executor_start_ticks"`
	PID                int    `json:"pid,omitempty"`
	StartTicks         uint64 `json:"start_ticks,omitempty"`
	Cgroup             string `json:"cgroup,omitempty"`
}

// terminalRecords stores the records of one directory.
type terminalRecords struct{ dir string }

func (r terminalRecords) path(instance string) (string, error) {
	if !ValidTerminalInstance(instance) {
		return "", fmt.Errorf("terminal instance %q is not a safe name", instance)
	}
	return filepath.Join(r.dir, instance+".json"), nil
}

func (r terminalRecords) write(instance string, rec terminalRecord) error {
	path, err := r.path(instance)
	if err != nil {
		return err
	}
	if mkdirErr := os.MkdirAll(r.dir, 0o700); mkdirErr != nil {
		return mkdirErr
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, raw, 0o600)
}

// read returns the record, or os.ErrNotExist.
func (r terminalRecords) read(instance string) (terminalRecord, error) {
	var rec terminalRecord
	path, err := r.path(instance)
	if err != nil {
		return rec, err
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- a root-only directory and a validated instance name.
	if err != nil {
		return rec, err
	}
	err = json.Unmarshal(raw, &rec)
	return rec, err
}

func (r terminalRecords) remove(instance string) {
	if path, err := r.path(instance); err == nil {
		_ = os.Remove(path)
	}
}

// all returns every record with its instance name.
func (r terminalRecords) all() map[string]terminalRecord {
	out := map[string]terminalRecord{}
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return out
	}
	for _, entry := range entries {
		instance, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !ValidTerminalInstance(instance) {
			continue
		}
		if rec, err := r.read(instance); err == nil {
			out[instance] = rec
		}
	}
	return out
}

// procStat is the part of /proc/<pid>/stat the kill sequence reads.
type procStat struct {
	StartTicks uint64
	Session    int
}

// terminalPidfd signals one process by pidfd, so a PID reused after the check
// can never be hit.
type terminalPidfd interface {
	Signal(sig syscall.Signal) error
	// WaitExit waits up to timeout for the process to exit and reports
	// whether it did.
	WaitExit(timeout time.Duration) bool
	Close() error
}

// terminalProcs is the host process view of the kill sequence.
type terminalProcs interface {
	Open(pid int) (terminalPidfd, error)
	Stat(pid int) (procStat, error)
	Cgroup(pid int) (string, error)
	PIDs() ([]int, error)
	// UnixSockets returns the absolute path of every bound Unix socket in
	// the host network namespace, each directory resolved through symlinks.
	UnixSockets() ([]string, error)
}

// errProcessGone means the PID names no process.
var errProcessGone = errors.New("process is gone")

// terminalLeaderGrace is how long the leader gets after SIGHUP, and
// terminalKillWait how long the kill sequence waits for it to exit after
// SIGKILL, before anyone asks the engine whether the exec still runs.
const (
	terminalLeaderGrace = 2 * time.Second
	terminalKillWait    = 2 * time.Second
)

// openVerified opens a pidfd first and only then checks the process: its
// start ticks (when startTicks is not zero), its session (when wantSession is
// not zero) and its cgroup. The checked process is therefore the one the
// returned pidfd signals.
func openVerified(procs terminalProcs, pid int, startTicks uint64, cgroup string, wantSession int) (terminalPidfd, procStat, error) {
	handle, err := procs.Open(pid)
	if err != nil {
		return nil, procStat{}, err
	}
	stat, err := procs.Stat(pid)
	if err == nil {
		var group string
		if group, err = procs.Cgroup(pid); err == nil &&
			((startTicks != 0 && stat.StartTicks != startTicks) || group != cgroup || (wantSession != 0 && stat.Session != wantSession)) {
			err = errPIDReused
		}
	}
	if err != nil {
		_ = handle.Close()
		return nil, procStat{}, err
	}
	return handle, stat, nil
}

var errPIDReused = errors.New("the PID now names another process")

// killTerminalSession ends a session's process session inside the container:
// SIGHUP to the verified leader, a bounded wait for it to exit, then SIGKILL
// to every remaining member of its session in the same cgroup. A leader that
// ignores SIGHUP gets SIGKILL and a bounded wait for its exit. leader may be
// the pidfd the instance already holds; nil opens and verifies one. It
// reports false when it could not be sure the session is gone (a reused PID,
// a leader still alive after the wait, or an unreadable process table).
func killTerminalSession(procs terminalProcs, rec terminalRecord, leader terminalPidfd) bool {
	if rec.PID <= 0 {
		return false
	}
	if leader == nil {
		handle, _, err := openVerified(procs, rec.PID, rec.StartTicks, rec.Cgroup, rec.PID)
		switch {
		case errors.Is(err, errPIDReused):
			// The number names a new process; signal nothing and skip the
			// member scan, which would match that process's session.
			return false
		case err == nil:
			leader = handle
			defer func() { _ = leader.Close() }()
		}
	}
	complete := leader == nil || endTerminalLeader(leader)
	pids, err := procs.PIDs()
	if err != nil {
		return false
	}
	return killSessionMembers(procs, rec, pids) && complete
}

// endTerminalLeader sends SIGHUP, waits the grace, then SIGKILL and waits for
// the exit. It reports whether the leader is gone. Only errProcessGone means
// gone; any other SIGHUP failure continues to SIGKILL.
func endTerminalLeader(leader terminalPidfd) bool {
	if err := leader.Signal(syscall.SIGHUP); err != nil {
		if errors.Is(err, errProcessGone) {
			return true
		}
	} else if leader.WaitExit(terminalLeaderGrace) {
		return true
	}
	if err := leader.Signal(syscall.SIGKILL); err != nil {
		return errors.Is(err, errProcessGone)
	}
	return leader.WaitExit(terminalKillWait)
}

// killSessionMembers sends SIGKILL to every other member of the leader's
// session in its cgroup that started no earlier than the leader.
func killSessionMembers(procs terminalProcs, rec terminalRecord, pids []int) bool {
	complete := true
	for _, pid := range pids {
		if pid == rec.PID {
			continue
		}
		member, stat, err := openVerified(procs, pid, 0, rec.Cgroup, rec.PID)
		if err != nil {
			continue
		}
		if stat.StartTicks >= rec.StartTicks {
			if err := member.Signal(syscall.SIGKILL); err != nil && !errors.Is(err, errProcessGone) {
				complete = false
			}
		}
		_ = member.Close()
	}
	return complete
}

// sameContainerCgroup reports whether cgroup is the container's own cgroup:
// equal to its init process's cgroup, with a leaf of <id> (cgroupfs driver) or
// docker-<id>.scope (systemd driver).
func sameContainerCgroup(cgroup, initCgroup, containerID string) bool {
	if cgroup == "" || cgroup != initCgroup {
		return false
	}
	leaf := filepath.Base(cgroup)
	return leaf == containerID || leaf == "docker-"+containerID+".scope"
}
