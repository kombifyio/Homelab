package cleanstart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/kombifyio/homelab/pkg/privatechannel"
)

const (
	newRoot = "/new"
	// beforeErase bounds everything up to the first write. When it ends, the old
	// system comes back.
	beforeErase = 90 * time.Minute
	// spareMemory stays free when the whole image is held in memory.
	spareMemory = 700 << 20
)

// enrollmentTrees hold what `homelab agent enroll` writes. In the memory system
// they are in memory; afterwards they move to the new disk.
var enrollmentTrees = []string{"/etc/homelab", "/var/lib/homelab", "/var/lib/homelab-guard-executor"}

// Memory is the memory stage. It runs as the first process of the memory
// system and never returns: it restarts the machine into the new system, or
// into the untouched old one when anything fails before the first write.
func Memory(ctx context.Context) {
	// Nothing else can be killed here, so running out of memory ends the kernel.
	// By default the heap may grow to twice what is in use, and that includes the
	// whole image.
	debug.SetGCPercent(10)
	m := &memory{console: os.Stdout}
	// The kernel log reaches every console, a screen as well as a serial port.
	if log, err := os.OpenFile("/dev/kmsg", os.O_WRONLY, 0); err == nil {
		m.console = log
	}
	err := m.run(ctx)
	switch {
	case err == nil:
		m.say("The new system is in place. Restarting.")
	case m.erasing:
		m.say("The clean start failed after the erase began: %v", err)
		m.say("This machine has no system now. Install it with the kombify USB installer.")
		time.Sleep(10 * time.Minute)
	default:
		m.say("The clean start stopped before it changed anything: %v", err)
		m.tell("error", "Clean start stopped before it changed anything; the old system comes back: "+err.Error())
		m.say("Restarting the old system.")
		time.Sleep(20 * time.Second)
	}
	unix.Sync()
	_ = unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART)
	select {}
}

type memory struct {
	console io.Writer
	plan    plan
	online  bool
	erasing bool
}

func (m *memory) say(format string, args ...any) {
	fmt.Fprintf(m.console, "clean start: "+format+"\n", args...)
}

// tell reports a step to the control plane, as the installer does. The pairing
// capability authorizes it, so nothing is reported after the enrollment.
func (m *memory) tell(level, message string) {
	if !m.online {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.plan.Server+"/api/v1/workers/bootstrap/logs", strings.NewReader(message))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+m.plan.Token)
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("X-Kombify-Log-Level", level)
	req.Header.Set("X-Kombify-Log-Phase", "clean-start")
	if resp, err := httpClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

func (m *memory) run(ctx context.Context) error {
	bounded, cancel := context.WithTimeout(ctx, beforeErase)
	defer cancel()
	raw, err := os.ReadFile("/" + payloadRoot + "/plan.json")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &m.plan); err != nil {
		return errors.New("the handed-over plan is damaged")
	}
	manifest, err := parseManifest(m.plan.Manifest, m.plan.Release)
	if err != nil {
		return err
	}
	if err := unix.Sethostname([]byte(m.plan.Hostname)); err != nil {
		return err
	}
	if m.plan.ClockOffset != 0 {
		// The kernel started from the hardware clock, which may run in local time.
		if err := unix.Settimeofday(&unix.Timeval{Sec: time.Now().Unix() + m.plan.ClockOffset}); err != nil {
			return fmt.Errorf("set the clock: %w", err)
		}
	}
	disk, err := m.findDisk(bounded)
	if err != nil {
		return err
	}
	m.say("found the confirmed disk as %s", disk)
	if err := m.connect(bounded); err != nil {
		return err
	}
	if m.plan.LANPin != "" {
		if err := privatechannel.InstallProcessPin(m.plan.Server, m.plan.LANPin); err != nil {
			return err
		}
	}
	m.online = true

	source := newChunkSource(bounded, manifest, func(text string) { m.say("%s", text) })
	image, err := openQcow2(source, manifest.Image.VirtualSize)
	if err != nil {
		return err
	}
	m.say("the image of kombify %s is reachable", m.plan.Release)
	m.tell("info", "The clean start runs in memory. It connects this machine, checks the whole image and then erases the disk.")
	// The pairing capability is short-lived, so it is redeemed before the long
	// download and not in the finished system.
	if err := m.enroll(bounded); err != nil {
		return err
	}
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return err
	}
	// Every block is downloaded and checked before the erase. A machine that
	// cannot hold the image in memory downloads it a second time to write it.
	source.keep = int64(info.Freeram)*int64(info.Unit) > manifest.Image.Size+spareMemory // #nosec G115 -- a memory size.
	m.say("downloading and checking the whole image before the erase")
	for index := range manifest.Image.Chunks {
		if _, err := source.chunk(int64(index)); err != nil {
			return err
		}
		m.progress("checked", int64(index+1), int64(len(manifest.Image.Chunks)))
	}

	device, err := os.OpenFile("/dev/"+disk, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer device.Close()
	size, err := diskSize(disk)
	if err != nil {
		return err
	}
	source.ctx, source.patient = ctx, true
	m.erasing = true
	m.say("erasing %s and writing the new system", disk)
	out := &blockDevice{file: device}
	// Discarding is a hint for flash storage; the image is written in full.
	_ = out.ioctl(unix.BLKDISCARD, 0, size)
	// The old backup partition table and RAID labels sit at the end.
	if err := out.Zero(size-1<<20, 1<<20); err != nil {
		return fmt.Errorf("clear the end of the disk: %w", err)
	}
	err = image.writeTo(ctx, out, func(done int64) { m.progress("written", done, manifest.Image.VirtualSize) })
	if err != nil {
		return err
	}
	if err := device.Sync(); err != nil {
		return fmt.Errorf("finish writing the disk: %w", err)
	}
	if err := unix.IoctlSetInt(int(device.Fd()), unix.BLKRRPART, 0); err != nil {
		return fmt.Errorf("read the new partition table: %w", err)
	}
	return m.personalize(ctx, disk)
}

var lastProgress int64 = -1

func (m *memory) progress(what string, done, total int64) {
	if percent := done * 100 / total / 5 * 5; percent != lastProgress {
		lastProgress = percent
		m.say("%s %d%%", what, percent)
	}
}

// findDisk waits for the drivers and returns the one disk that carries the
// confirmed partition table, size and serial number.
func (m *memory) findDisk(ctx context.Context) (string, error) {
	want := m.plan.Disk
	for deadline := time.Now().Add(2 * time.Minute); ; {
		found := []string{}
		entries, _ := os.ReadDir("/sys/class/block")
		for _, entry := range entries {
			if !physicalDisk(entry.Name()) {
				continue
			}
			if _, err := os.Stat(filepath.Join("/sys/class/block", entry.Name(), "partition")); err == nil {
				continue
			}
			id, err := identifyDisk(entry.Name())
			if err == nil && want.is(&id) {
				found = append(found, entry.Name())
			}
		}
		if len(found) == 1 {
			return found[0], nil
		}
		if len(found) > 1 {
			return "", fmt.Errorf("the disks %s look identical, so the confirmed one is not certain", strings.Join(found, ", "))
		}
		if time.Now().After(deadline) {
			return "", errors.New("the confirmed disk did not appear in the memory system")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// connect gives the same network card the same address the old system had.
func (m *memory) connect(ctx context.Context) error {
	n := &m.plan.Network
	var card string
	for deadline := time.Now().Add(2 * time.Minute); card == ""; {
		entries, _ := os.ReadDir("/sys/class/net")
		for _, entry := range entries {
			raw, _ := os.ReadFile(filepath.Join("/sys/class/net", entry.Name(), "address"))
			if networkCard(entry.Name()) && strings.TrimSpace(string(raw)) == n.MAC {
				card = entry.Name()
			}
		}
		if card == "" {
			if time.Now().After(deadline) {
				return errors.New("the network card did not appear in the memory system")
			}
			time.Sleep(2 * time.Second)
		}
	}
	commands := [][]string{{"link", "set", "lo", "up"}, {"link", "set", card, "up"}}
	if n.MTU != 0 && n.MTU != 1500 {
		commands = append(commands, []string{"link", "set", card, "mtu", fmt.Sprint(n.MTU)})
	}
	for _, a := range n.Addresses {
		commands = append(commands, []string{"addr", "add", a.CIDR, "dev", card})
	}
	commands = append(commands, []string{"route", "add", "default", "via", n.Gateway, "dev", card, "onlink"})
	for _, args := range commands {
		if output, err := exec.CommandContext(ctx, "/sbin/ip", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("set up the network (ip %s): %w: %s", args[0], err, strings.TrimSpace(string(output)))
		}
	}
	resolv := ""
	for _, server := range n.DNS {
		resolv += "nameserver " + server + "\n"
	}
	if err := os.WriteFile("/etc/resolv.conf", []byte(resolv), 0o644); err != nil { // #nosec G306 -- not a secret.
		return err
	}
	m.say("network card %s has %s", card, n.Addresses[0].CIDR)
	return nil
}

func (m *memory) enroll(ctx context.Context) error {
	for _, dir := range []string{"/etc/homelab", "/var/lib/homelab"} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	if err := os.MkdirAll("/var/lib/homelab/guard", 0o700); err != nil {
		return err
	}
	const tokenFile = "/run/pairing" // #nosec G101 -- a path.
	if err := os.WriteFile(tokenFile, []byte(m.plan.Token), 0o600); err != nil {
		return err
	}
	args := []string{"agent", "enroll", "--server", m.plan.Server, "--token-file", tokenFile, "--hostname", m.plan.Hostname}
	if m.plan.LANPin != "" {
		args = append(args, "--lan-pin="+m.plan.LANPin)
	}
	for attempt := 1; ; attempt++ {
		output, err := exec.CommandContext(ctx, "/proc/self/exe", args...).CombinedOutput()
		if err == nil {
			m.say("connected to kombify")
			return nil
		}
		// The command deletes the capability once it can never be redeemed.
		_, gone := os.Stat(tokenFile)
		if gone != nil || attempt == 5 || ctx.Err() != nil {
			return fmt.Errorf("kombify did not accept this machine: %s", lastLine(output))
		}
		time.Sleep(10 * time.Second)
	}
}

func lastLine(output []byte) string {
	lines := bytes.Split(bytes.TrimSpace(output), []byte("\n"))
	return string(lines[len(lines)-1])
}

// personalize puts the login, the network and the enrollment into the new
// system, together with the Guard binary the connect command delivered.
func (m *memory) personalize(ctx context.Context, disk string) error {
	if err := m.mountNewRoot(ctx, disk); err != nil {
		return err
	}
	root, err := os.OpenRoot(newRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	files, err := m.plan.seed()
	if err != nil {
		return err
	}
	for path, text := range files {
		mode := os.FileMode(0o600)
		if path == cloudConfig || path == addressRequest {
			mode = 0o644 // read by every user and by the network service
		}
		if err := writeNew(root, path, []byte(text), mode); err != nil {
			return err
		}
	}
	binary, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return err
	}
	for _, path := range []string{"/usr/local/bin/homelab", "/usr/local/libexec/homelab-stackkit-operations"} {
		if err := writeNew(root, path, binary, 0o755); err != nil {
			return err
		}
	}
	for _, tree := range enrollmentTrees {
		err := filepath.WalkDir(tree, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) && path == tree {
				return fs.SkipAll
			}
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if _, err := root.Stat(path[1:]); err == nil {
					return nil // an existing directory keeps the owner the image gave it
				}
				if err := root.MkdirAll(path[1:], info.Mode().Perm()); err != nil {
					return err
				}
				return root.Chmod(path[1:], info.Mode().Perm())
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			data, err := os.ReadFile(path) // #nosec G122 -- the memory system has no other user or process.
			if err != nil {
				return err
			}
			return writeNew(root, path, data, info.Mode().Perm())
		})
		if err != nil {
			return fmt.Errorf("move the enrollment to the new system: %w", err)
		}
	}
	unix.Sync()
	root.Close()
	if err := unix.Unmount(newRoot, 0); err != nil {
		return fmt.Errorf("finish the new system: %w", err)
	}
	return nil
}

func writeNew(root *os.Root, path string, data []byte, mode os.FileMode) error {
	path = strings.TrimPrefix(path, "/")
	if err := root.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// A leftover link in the image must not redirect the write.
	if err := root.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Chmod(mode), file.Sync(), file.Close())
}

// mountNewRoot mounts the partition of the image that holds the system.
func (m *memory) mountNewRoot(ctx context.Context, disk string) error {
	if err := os.MkdirAll(newRoot, 0o755); err != nil {
		return err
	}
	for deadline := time.Now().Add(time.Minute); ; {
		partitions, _ := filepath.Glob(filepath.Join("/sys/class/block", disk, disk+"*"))
		for _, partition := range partitions {
			if unix.Mount("/dev/"+filepath.Base(partition), newRoot, "ext4", 0, "") != nil {
				continue
			}
			if _, err := os.Stat(newRoot + "/usr/lib/os-release"); err == nil {
				return nil
			}
			if err := unix.Unmount(newRoot, 0); err != nil {
				return err
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return errors.New("the new system was written but its root partition cannot be mounted")
		}
		time.Sleep(time.Second)
	}
}

// blockDevice is the disk as a write target.
type blockDevice struct {
	file    *os.File
	pending int
}

func (d *blockDevice) WriteAt(p []byte, off int64) (int, error) {
	n, err := d.file.WriteAt(p, off)
	// Flushing in steps keeps the page cache small on a 2 GB machine and
	// reports a failing disk early.
	if d.pending += n; err == nil && d.pending >= 128<<20 {
		d.pending = 0
		err = d.file.Sync()
	}
	return n, err
}

func (d *blockDevice) Zero(off, length int64) error {
	return d.ioctl(unix.BLKZEROOUT, off, length)
}

func (d *blockDevice) ioctl(request uintptr, off, length int64) error {
	span := [2]uint64{uint64(off), uint64(length)}                                                    // #nosec G115 -- offsets within the disk, never negative.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, d.file.Fd(), request, uintptr(unsafe.Pointer(&span))) // #nosec G103 -- the ioctl takes a pointer to two uint64.
	if errno != 0 {
		return errno
	}
	return nil
}
