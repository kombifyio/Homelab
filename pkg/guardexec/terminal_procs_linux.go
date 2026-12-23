//go:build linux

package guardexec

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// hostProcs reads the host's /proc. The terminal executor runs in the host PID
// and network namespaces, so PIDs and socket paths are the host's.
type hostProcs struct{ root string }

func newHostProcs() terminalProcs { return hostProcs{root: "/proc"} }

type linuxPidfd struct{ fd int }

func (h hostProcs) Open(pid int) (terminalPidfd, error) {
	if pid <= 0 {
		return nil, errProcessGone
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil, errProcessGone
	}
	if err != nil {
		return nil, err
	}
	return &linuxPidfd{fd: fd}, nil
}

func (p *linuxPidfd) Signal(sig syscall.Signal) error {
	err := unix.PidfdSendSignal(p.fd, sig, nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return errProcessGone
	}
	return err
}

func (p *linuxPidfd) WaitExit(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining < 0 {
			remaining = 0
		}
		fds := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}} // #nosec G115 -- a file descriptor fits int32.
		n, err := unix.Poll(fds, int(remaining.Milliseconds()))
		if err == nil {
			return n > 0
		}
		if !errors.Is(err, unix.EINTR) || remaining == 0 {
			return false
		}
	}
}

func (p *linuxPidfd) Close() error { return unix.Close(p.fd) }

func (h hostProcs) Stat(pid int) (procStat, error) {
	raw, err := os.ReadFile(filepath.Join(h.root, strconv.Itoa(pid), "stat")) // #nosec G304 -- procfs with a numeric PID.
	if errors.Is(err, os.ErrNotExist) {
		return procStat{}, errProcessGone
	}
	if err != nil {
		return procStat{}, err
	}
	return parseProcStat(string(raw))
}

// parseProcStat reads the session (field 6) and starttime (field 22). comm is
// parenthesized and may contain spaces and parentheses, so fields resume
// after the last ')'.
func parseProcStat(stat string) (procStat, error) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return procStat{}, errors.New("unreadable /proc stat")
	}
	fields := strings.Fields(stat[end+1:])
	// fields[0] is field 3 (state).
	if len(fields) < 20 {
		return procStat{}, errors.New("short /proc stat")
	}
	session, err := strconv.Atoi(fields[3])
	if err != nil {
		return procStat{}, err
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return procStat{}, err
	}
	return procStat{StartTicks: ticks, Session: session}, nil
}

func (h hostProcs) Cgroup(pid int) (string, error) {
	raw, err := os.ReadFile(filepath.Join(h.root, strconv.Itoa(pid), "cgroup")) // #nosec G304 -- procfs with a numeric PID.
	if errors.Is(err, os.ErrNotExist) {
		return "", errProcessGone
	}
	if err != nil {
		return "", err
	}
	return parseProcCgroup(string(raw))
}

// parseProcCgroup returns the cgroup v2 path ("0::<path>"), or the first v1
// path when the host has no unified hierarchy.
func parseProcCgroup(raw string) (string, error) {
	first := ""
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			return parts[2], nil
		}
		if first == "" {
			first = parts[2]
		}
	}
	if first == "" {
		return "", errors.New("unreadable /proc cgroup")
	}
	return first, nil
}

func (h hostProcs) PIDs() ([]int, error) {
	entries, err := os.ReadDir(h.root)
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(entries))
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func (h hostProcs) UnixSockets() ([]string, error) {
	f, err := os.Open(filepath.Join(h.root, "net", "unix")) // #nosec G304 -- a fixed procfs path.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return parseProcNetUnix(f)
}

// parseProcNetUnix returns the path of every pathname socket, of any type and
// state. Abstract sockets (path starting with "@") and unnamed ones have no
// host path. Each path's directory is resolved through symlinks so that a
// socket bound as /var/run/x.sock compares as /run/x.sock.
func parseProcNetUnix(f io.Reader) ([]string, error) {
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	var out []string
	first := true
	for scanner.Scan() {
		if first {
			first = false
			continue
		}
		path, ok := procNetUnixPath(scanner.Text())
		if !ok {
			continue
		}
		if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
			path = filepath.Join(dir, filepath.Base(path))
		}
		out = append(out, path)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read /proc/net/unix: %w", err)
	}
	return out, nil
}

// procNetUnixPath returns the path column of one /proc/net/unix line: all
// that follows the seventh field, which may contain spaces.
func procNetUnixPath(line string) (string, bool) {
	rest := line
	for range 7 {
		rest = strings.TrimLeft(rest, " \t")
		end := strings.IndexAny(rest, " \t")
		if end < 0 {
			return "", false
		}
		rest = rest[end:]
	}
	path := strings.TrimLeft(rest, " \t")
	return path, strings.HasPrefix(path, "/")
}

// QuietStdio points standard input and output at /dev/null. The terminal
// unit's StandardInput/Output=socket apply to its ExecStopPost hook too; the
// reaper must never write a byte to the daemon's connection.
func QuietStdio() error {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = null.Close() }()
	for _, fd := range []int{0, 1} {
		if err := unix.Dup3(int(null.Fd()), fd, 0); err != nil { // #nosec G115 -- a file descriptor fits int.
			return err
		}
	}
	return nil
}
