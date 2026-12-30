package cleanstart

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kombifyio/homelab/pkg/privatechannel"
)

const (
	workDir = "/var/lib/kombify-clean-start"
	// minMemory is a 2 GB machine after firmware and kernel reservations. The
	// memory system holds its kernel, the drivers and the Guard binary.
	minMemory = 1700 << 20
	tableSize = 16 << 10
)

// Options are the inputs of the host stage.
type Options struct {
	Server    string
	TokenFile string
	LANPin    string
	// EraseDisk confirms the erase without a prompt; it must name the disk.
	EraseDisk string
	Release   string
	Out       io.Writer
}

// Run is the host stage. It returns nil once the machine is about to restart
// into the memory system. Every error means that nothing was changed.
func Run(ctx context.Context, opts Options) error {
	if err := checkMachine(ctx); err != nil {
		return err
	}
	token, err := os.ReadFile(opts.TokenFile)
	if err != nil {
		return fmt.Errorf("read the pairing capability: %w", err)
	}
	p := &plan{
		Server: strings.TrimRight(strings.TrimSpace(opts.Server), "/"),
		Token:  strings.TrimSpace(string(token)), LANPin: strings.TrimSpace(opts.LANPin),
	}
	if p.Server == "" || p.Token == "" {
		return errors.New("a clean start needs the server and the pairing capability of a connect command")
	}
	if p.LANPin != "" {
		if err := privatechannel.InstallProcessPin(p.Server, p.LANPin); err != nil {
			return fmt.Errorf("pin the private LAN bridge: %w", err)
		}
	}
	if p.Hostname, err = os.Hostname(); err != nil {
		return err
	}
	if p.Hostname, _, _ = strings.Cut(p.Hostname, "."); p.Hostname == "" {
		return errors.New("this machine has no host name to keep")
	}
	if zone, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if _, name, ok := strings.Cut(zone, "/zoneinfo/"); ok {
			p.Timezone = name
		}
	}
	if clock, err := os.ReadFile("/sys/class/rtc/rtc0/since_epoch"); err == nil {
		if seconds, err := strconv.ParseInt(strings.TrimSpace(string(clock)), 10, 64); err == nil {
			p.ClockOffset = time.Now().Unix() - seconds
		}
	}
	if p.Accounts, err = readAccounts(ctx); err != nil {
		return err
	}
	if p.Network, err = readNetwork(ctx); err != nil {
		return err
	}
	disk, err := findSystemDisk(ctx)
	if err != nil {
		return err
	}
	manifest, raw, err := loadManifest(ctx, opts.Release)
	if err != nil {
		return err
	}
	p.Manifest, p.Release = raw, manifest.Release
	if disk.identity.Size < manifest.Image.VirtualSize {
		return fmt.Errorf("the disk %s has %s; the new system needs at least %s", disk.identity.Name, gigabytes(disk.identity.Size), gigabytes(manifest.Image.VirtualSize))
	}
	p.Disk = disk.identity
	describe(opts.Out, p, disk)
	if err := confirm(opts, disk.identity.Name); err != nil {
		return err
	}
	return start(ctx, opts.Out, p, manifest)
}

func checkMachine(ctx context.Context) error {
	if os.Geteuid() != 0 {
		return errors.New("a clean start needs root")
	}
	if runtime.GOARCH != "amd64" {
		return errors.New("a clean start is available for 64-bit Intel and AMD machines only")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return errors.New("a clean start needs a Linux that runs systemd")
	}
	if exec.CommandContext(ctx, "systemd-detect-virt", "--quiet", "--container").Run() == nil {
		return errors.New("this is a container; a clean start needs a whole machine")
	}
	if _, err := os.Stat("/etc/pve/local"); err == nil {
		return errors.New("this is a Proxmox VE host with its own guests; a clean start does not replace it")
	}
	for _, tool := range []string{"ip", "findmnt", "lsblk", "systemd-run"} {
		if _, err := exec.LookPath(tool); err != nil {
			return fmt.Errorf("%s is missing on this system", tool)
		}
	}
	if value, _ := os.ReadFile("/proc/sys/kernel/kexec_load_disabled"); strings.TrimSpace(string(value)) == "1" {
		return errors.New("this system forbids starting another kernel (kernel.kexec_load_disabled); restart it and try again, or use the USB installer")
	}
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return err
	}
	if total := uint64(info.Totalram) * uint64(info.Unit); total < minMemory {
		return fmt.Errorf("this machine has %s of memory; a clean start needs 2 GB", gigabytes(int64(total)))
	}
	return nil
}

// readAccounts takes over the person's own login: the account that runs the
// command and every other administrator, with SSH keys and password hash.
func readAccounts(ctx context.Context) ([]account, error) {
	passwd, err := readColons("/etc/passwd", 7)
	if err != nil {
		return nil, err
	}
	shadow, err := readColons("/etc/shadow", 8)
	if err != nil {
		return nil, err
	}
	groups, err := readColons("/etc/group", 4)
	if err != nil {
		return nil, err
	}
	hashes, closed := map[string]string{}, map[string]bool{}
	today := time.Now().Unix() / 86400
	for _, row := range shadow {
		// An expired account, or one whose password an administrator locked. A
		// lone "!" only means that the account never had a password.
		expires, err := strconv.ParseInt(row[7], 10, 64)
		closed[row[0]] = (err == nil && expires >= 0 && expires <= today) || (strings.HasPrefix(row[1], "!$") && row[0] != os.Getenv("SUDO_USER"))
		if strings.HasPrefix(row[1], "$") {
			hashes[row[0]] = row[1]
		}
	}
	wanted := map[string]bool{"root": true}
	if user := os.Getenv("SUDO_USER"); user != "" {
		wanted[user] = true
	}
	for _, row := range groups {
		if row[0] == "sudo" || row[0] == "wheel" || row[0] == "admin" {
			for _, member := range strings.Split(row[3], ",") {
				wanted[member] = true
			}
		}
	}
	accounts, keys := []account{}, 0
	for _, row := range passwd {
		uid, err := strconv.Atoi(row[2])
		if err != nil || !wanted[row[0]] || closed[row[0]] || (uid != 0 && (uid < 1000 || uid >= 60000)) || (uid == 0 && row[0] != "root") {
			continue
		}
		if shell := filepath.Base(row[6]); shell == "nologin" || shell == "false" {
			continue
		}
		a := account{Name: row[0], PasswordHash: hashes[row[0]], Keys: readKeys(filepath.Join(row[5], ".ssh/authorized_keys"))}
		// A key with a forced command, such as the notice cloud images put on
		// root, opens no login.
		logins := 0
		for _, key := range a.Keys {
			if !strings.Contains(strings.ToLower(key), `command="`) {
				logins++
			}
		}
		if a.Name == "root" && (logins == 0 || rootLoginClosed(ctx)) {
			continue // the image keeps root closed unless it was in use over SSH
		}
		keys += logins
		if len(a.Keys) > 0 || a.PasswordHash != "" {
			a.FreeSudo = freeSudo(ctx, a.Name)
			accounts = append(accounts, a)
		}
	}
	if keys == 0 {
		return nil, errors.New("no administrator on this machine has an SSH key; the new system accepts SSH logins with a key only, so add your key first (ssh-copy-id) and run the command again")
	}
	return accounts, nil
}

// freeSudo reports whether sudo runs every command of an account without a
// password, which scripts on the machine can depend on.
func freeSudo(ctx context.Context, name string) bool {
	command := exec.CommandContext(ctx, "sudo", "-n", "-l", "-U", name) // #nosec G204 -- an account of this machine.
	command.Env = append(os.Environ(), "LC_ALL=C")
	output, err := command.Output()
	if err != nil {
		return false
	}
	// Sudo lists the rules in their order and the last match counts, so only the
	// last rule decides. One for another user, such as "(postgres) NOPASSWD: ALL",
	// is not free sudo.
	rules := strings.Split(strings.TrimSpace(string(output)), "\n")
	last := strings.TrimSpace(rules[len(rules)-1])
	return last == "(ALL) NOPASSWD: ALL" || last == "(ALL : ALL) NOPASSWD: ALL"
}

// rootLoginClosed asks the SSH server for its effective setting.
func rootLoginClosed(ctx context.Context) bool {
	for _, server := range []string{"/usr/sbin/sshd", "/usr/bin/sshd"} {
		if output, err := exec.CommandContext(ctx, server, "-T").Output(); err == nil { // #nosec G204 -- two fixed paths.
			return strings.Contains(string(output), "permitrootlogin no\n")
		}
	}
	return false
}

func readColons(path string, fields int) ([][]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	rows := [][]string{}
	for line := range strings.Lines(string(raw)) {
		if row := strings.Split(strings.TrimSpace(line), ":"); len(row) >= fields {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func readKeys(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	keys := []string{}
	for line := range strings.Lines(string(raw)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			keys = append(keys, line)
		}
	}
	return keys
}

// readNetwork takes over the address the machine has right now. The memory
// system uses it unchanged, so it needs neither DHCP nor the old configuration.
func readNetwork(ctx context.Context) (network, error) {
	var n network
	var routes []struct {
		Gateway string `json:"gateway"`
		Dev     string `json:"dev"`
		Metric  int    `json:"metric"`
	}
	if err := ipJSON(ctx, &routes, "-4", "route", "show", "default"); err != nil {
		return n, err
	}
	routes = slices.DeleteFunc(routes, func(r struct {
		Gateway string `json:"gateway"`
		Dev     string `json:"dev"`
		Metric  int    `json:"metric"`
	}) bool {
		return r.Gateway == "" || r.Dev == ""
	})
	if len(routes) == 0 {
		return n, errors.New("this machine has no IPv4 connection to the internet, which a clean start needs")
	}
	best := routes[0]
	for _, r := range routes {
		if r.Metric < best.Metric {
			best = r
		}
	}
	class := filepath.Join("/sys/class/net", best.Dev)
	for _, wireless := range []string{"wireless", "phy80211"} {
		if _, err := os.Stat(filepath.Join(class, wireless)); err == nil {
			return n, errors.New("this machine is connected over Wi-Fi; connect a network cable for a clean start")
		}
	}
	if !networkCard(best.Dev) {
		return n, fmt.Errorf("the internet connection runs over %s, which is not a network card itself (a bridge, bond, VLAN or tunnel); a clean start cannot take that over", best.Dev)
	}
	var links []struct {
		Name      string `json:"ifname"`
		MTU       int    `json:"mtu"`
		Addresses []struct {
			Family  string `json:"family"`
			Local   string `json:"local"`
			Prefix  int    `json:"prefixlen"`
			Scope   string `json:"scope"`
			Dynamic bool   `json:"dynamic"`
		} `json:"addr_info"`
	}
	if err := ipJSON(ctx, &links, "-4", "addr", "show"); err != nil {
		return n, err
	}
	mac, err := os.ReadFile(filepath.Join(class, "address"))
	if err != nil {
		return n, err
	}
	cards, _ := filepath.Glob("/sys/class/net/*/upper_*")
	for _, card := range cards {
		if name := filepath.Base(filepath.Dir(card)); networkCard(name) {
			return n, fmt.Errorf("the network card %s carries a bridge, bond or VLAN (%s), which a clean start does not take over", name, strings.TrimPrefix(filepath.Base(card), "upper_"))
		}
	}
	n.Gateway, n.MAC = best.Gateway, strings.TrimSpace(string(mac))
	for _, link := range links {
		if link.Name != best.Dev {
			if networkCard(link.Name) && len(link.Addresses) > 0 {
				return n, fmt.Errorf("this machine uses a second network card (%s), whose settings a clean start does not take over; disconnect it first", link.Name)
			}
			continue
		}
		n.MTU = link.MTU
		for _, a := range link.Addresses {
			if a.Family == "inet" && a.Scope == "global" {
				n.Addresses = append(n.Addresses, address{CIDR: a.Local + "/" + strconv.Itoa(a.Prefix), Dynamic: a.Dynamic})
			}
		}
	}
	if n.MAC == "" || len(n.Addresses) == 0 {
		return n, fmt.Errorf("the network card %s has no usable IPv4 address", best.Dev)
	}
	for _, path := range []string{"/run/systemd/resolve/resolv.conf", "/run/NetworkManager/no-stub-resolv.conf", "/etc/resolv.conf"} {
		raw, _ := os.ReadFile(path)
		for line := range strings.Lines(string(raw)) {
			fields := strings.Fields(line)
			if len(fields) < 2 || fields[0] != "nameserver" {
				continue
			}
			ip := net.ParseIP(fields[1])
			if ip != nil && ip.To4() != nil && !ip.IsLoopback() && !slices.Contains(n.DNS, fields[1]) {
				n.DNS = append(n.DNS, fields[1])
			}
		}
		if len(n.DNS) > 0 {
			return n, nil
		}
	}
	return n, errors.New("no DNS server is known on this machine")
}

// networkCard tells a card from a bridge, tunnel or container interface.
func networkCard(name string) bool {
	_, err := os.Stat(filepath.Join("/sys/class/net", name, "device"))
	return err == nil
}

func ipJSON(ctx context.Context, into any, args ...string) error {
	raw, err := exec.CommandContext(ctx, "ip", append([]string{"-j"}, args...)...).Output()
	if err != nil {
		return fmt.Errorf("read the network configuration: %w", err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("read the network configuration: %w", err)
	}
	return nil
}

type systemDisk struct {
	identity diskIdentity
	model    string
	contents []string
	others   []string
}

// findSystemDisk finds the one disk the running system lives on. A system that
// shares its storage with other disks is refused, because erasing one disk
// would damage what lies on the others.
func findSystemDisk(ctx context.Context) (*systemDisk, error) {
	root, err := mountDisks(ctx, "/")
	if err != nil {
		return nil, err
	}
	if len(root) != 1 || !physicalDisk(root[0]) {
		return nil, errors.New("the running system does not lie on exactly one local disk; a clean start cannot replace it")
	}
	name := root[0]
	for _, mount := range []string{"/boot", "/boot/efi", "/efi"} {
		disks, err := mountDisks(ctx, mount)
		if errors.Is(err, errNotMounted) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(disks) != 1 || disks[0] != name {
			return nil, fmt.Errorf("%s lies on another disk than the system; a clean start cannot replace it", mount)
		}
	}
	entries, err := os.ReadDir("/sys/class/block")
	if err != nil {
		return nil, err
	}
	d := &systemDisk{identity: diskIdentity{Name: name}}
	for _, entry := range entries {
		disks := blockDisks(entry.Name())
		if len(disks) > 1 && slices.Contains(disks, name) {
			return nil, fmt.Errorf("%s spans this disk and others (%s); a clean start would destroy it", entry.Name(), strings.Join(disks, ", "))
		}
		if len(disks) == 1 && disks[0] == entry.Name() && entry.Name() != name && physicalDisk(entry.Name()) {
			size, _ := diskSize(entry.Name())
			d.others = append(d.others, entry.Name()+" ("+gigabytes(size)+")")
		}
	}
	if err := checkSharedFilesystems(name); err != nil {
		return nil, err
	}
	if block := sysValue(name, "queue/logical_block_size"); block != "512" {
		return nil, fmt.Errorf("the disk %s uses %s-byte sectors, which the image does not support", name, block)
	}
	if sysValue(name, "ro") == "1" {
		return nil, fmt.Errorf("the disk %s is read-only", name)
	}
	if d.identity, err = identifyDisk(name); err != nil {
		return nil, err
	}
	d.model = strings.TrimSpace(sysValue(name, "device/vendor") + " " + sysValue(name, "device/model"))
	d.contents, err = diskContents(ctx, name)
	return d, err
}

// checkSharedFilesystems covers file systems that span disks without a device
// mapper: btrfs lists its devices, ZFS members are recognised by diskContents.
func checkSharedFilesystems(disk string) error {
	filesystems, _ := filepath.Glob("/sys/fs/btrfs/*/devices")
	for _, devices := range filesystems {
		entries, _ := os.ReadDir(devices)
		here, elsewhere := false, false
		for _, entry := range entries {
			if slices.Contains(blockDisks(entry.Name()), disk) {
				here = true
			} else {
				elsewhere = true
			}
		}
		if here && elsewhere {
			return errors.New("a btrfs file system spans this disk and others; a clean start would destroy it")
		}
	}
	return nil
}

// checkVolumeGroups finds LVM groups that reach onto another disk, also when
// none of their volumes is in use.
func checkVolumeGroups(ctx context.Context, disk string) error {
	raw, err := exec.CommandContext(ctx, "pvs", "--noheadings", "--separator", "|", "-o", "vg_name,pv_name").Output()
	if err != nil {
		return fmt.Errorf("read the LVM groups: %w", err)
	}
	here, elsewhere := map[string]bool{}, map[string]bool{}
	for line := range strings.Lines(string(raw)) {
		group, volume, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok || group == "" {
			continue
		}
		// A missing member has no device and counts as another disk.
		disks := []string{}
		if device, err := filepath.EvalSymlinks(volume); err == nil {
			disks = blockDisks(filepath.Base(device))
		}
		if len(disks) == 1 && disks[0] == disk {
			here[group] = true
		} else {
			elsewhere[group] = true
		}
	}
	for group := range here {
		if elsewhere[group] {
			return fmt.Errorf("the LVM group %s spans this disk and others; a clean start would destroy it", group)
		}
	}
	return nil
}

func diskContents(ctx context.Context, disk string) ([]string, error) {
	raw, err := exec.CommandContext(ctx, "lsblk", "-J", "-b", "-o", "NAME,SIZE,FSTYPE,LABEL,MOUNTPOINT", "/dev/"+disk).Output()
	if err != nil {
		return nil, fmt.Errorf("read the partitions of %s: %w", disk, err)
	}
	type device struct {
		Name     string          `json:"name"`
		Size     json.RawMessage `json:"size"`
		FSType   string          `json:"fstype"`
		Label    string          `json:"label"`
		Mount    string          `json:"mountpoint"`
		Children []device        `json:"children"`
	}
	var tree struct {
		Devices []device `json:"blockdevices"`
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, fmt.Errorf("read the partitions of %s: %w", disk, err)
	}
	lines := []string{}
	var walk func(devices []device, depth int) error
	walk = func(devices []device, depth int) error {
		for _, d := range devices {
			switch d.FSType {
			case "zfs_member", "linux_raid_member", "mpath_member", "ddf_raid_member", "isw_raid_member":
				return fmt.Errorf("%s belongs to a storage group of several disks (%s); a clean start does not erase it", d.Name, d.FSType)
			case "LVM2_member":
				if err := checkVolumeGroups(ctx, disk); err != nil {
					return err
				}
			}
			if depth > 0 {
				// Older lsblk versions print the size as a string.
				size, _ := strconv.ParseInt(strings.Trim(string(d.Size), `"`), 10, 64)
				line := strings.Repeat("  ", depth) + d.Name + "  " + gigabytes(size)
				for _, detail := range []string{d.FSType, d.Label, d.Mount} {
					if detail != "" {
						line += "  " + detail
					}
				}
				var stat unix.Statfs_t
				if strings.HasPrefix(d.Mount, "/") && unix.Statfs(d.Mount, &stat) == nil {
					line += "  (" + gigabytes(int64(stat.Blocks-stat.Bfree)*stat.Bsize) + " in use)" // #nosec G115 -- a disk size.
				}
				lines = append(lines, line)
			}
			if err := walk(d.Children, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return lines, walk(tree.Devices, 0)
}

var errNotMounted = errors.New("not a mount point")

func mountDisks(ctx context.Context, mount string) ([]string, error) {
	_, _ = os.ReadDir(mount) // systemd mounts some boot partitions on first use
	raw, err := exec.CommandContext(ctx, "findmnt", "-n", "-r", "-o", "SOURCE", "-M", mount).Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", mount, errNotMounted)
	}
	// The last line is the mount on top; the one below it can be an automount.
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	source, _, _ := strings.Cut(lines[len(lines)-1], "[")
	device, err := filepath.EvalSymlinks(source)
	if err != nil || !strings.HasPrefix(device, "/dev/") {
		return nil, fmt.Errorf("%s does not lie on a local disk that a clean start can replace", mount)
	}
	return blockDisks(strings.ReplaceAll(strings.TrimPrefix(device, "/dev/"), "/", "!")), nil
}

// blockDisks resolves a block device to the whole disks below it, through
// partitions, LVM, encryption and software RAID.
func blockDisks(name string) []string {
	link, err := filepath.EvalSymlinks(filepath.Join("/sys/class/block", name))
	if err != nil {
		return nil
	}
	if _, err := os.Stat(filepath.Join(link, "partition")); err == nil {
		return blockDisks(filepath.Base(filepath.Dir(link)))
	}
	slaves, _ := os.ReadDir(filepath.Join(link, "slaves"))
	if len(slaves) == 0 {
		return []string{name}
	}
	disks := []string{}
	for _, slave := range slaves {
		for _, disk := range blockDisks(slave.Name()) {
			if !slices.Contains(disks, disk) {
				disks = append(disks, disk)
			}
		}
	}
	return disks
}

func physicalDisk(name string) bool {
	_, err := os.Stat(filepath.Join("/sys/class/block", name, "device"))
	return err == nil && !strings.HasPrefix(name, "sr") && !strings.HasPrefix(name, "fd")
}

func sysValue(disk, file string) string {
	raw, _ := os.ReadFile(filepath.Join("/sys/class/block", disk, file))
	return strings.TrimSpace(string(raw))
}

func diskSize(name string) (int64, error) {
	sectors, err := strconv.ParseInt(sysValue(name, "size"), 10, 64)
	return sectors * 512, err
}

func identifyDisk(name string) (diskIdentity, error) {
	id := diskIdentity{Name: name, Serials: map[string]string{}}
	var err error
	if id.Size, err = diskSize(name); err != nil {
		return id, fmt.Errorf("read the size of %s: %w", name, err)
	}
	for _, file := range []string{"serial", "device/serial", "wwid", "device/wwid"} {
		if serial := sysValue(name, file); serial != "" {
			id.Serials[file] = serial
		}
	}
	device, err := os.Open("/dev/" + name)
	if err != nil {
		return id, err
	}
	defer device.Close()
	table := make([]byte, tableSize)
	if _, err := io.ReadFull(device, table); err != nil {
		return id, fmt.Errorf("read the partition table of %s: %w", name, err)
	}
	if table[510] != 0x55 || table[511] != 0xaa {
		return id, fmt.Errorf("the disk %s has no partition table", name)
	}
	digest := sha256.Sum256(table)
	id.TableSHA256 = hex.EncodeToString(digest[:])
	return id, nil
}

func describe(out io.Writer, p *plan, disk *systemDisk) {
	fmt.Fprintf(out, "\nClean start: Ubuntu %s (kombify %s) replaces the system on this machine.\n\n", ubuntuVersion, p.Release)
	fmt.Fprintf(out, "This disk will be erased completely:\n  %s  %s  %s\n", disk.identity.Name, gigabytes(disk.identity.Size), disk.model)
	for _, line := range disk.contents {
		fmt.Fprintln(out, line)
	}
	if len(disk.others) > 0 {
		fmt.Fprintf(out, "Not touched: %s\n", strings.Join(disk.others, ", "))
	}
	names := []string{}
	for _, a := range p.Accounts {
		names = append(names, a.Name)
	}
	fmt.Fprintf(out, "\nKept: the host name %s, the login of %s with SSH keys, the network settings.\n", p.Hostname, strings.Join(names, ", "))
	fmt.Fprintln(out, "Lost: every program, file, container and database on that disk. There is no way back.")
	fmt.Fprintln(out, "Do not switch the machine off until it answers again; that would leave it without a system.")
	fmt.Fprintln(out)
}

// confirm asks on the terminal, because the connect command is piped into the
// shell and standard input is that pipe.
func confirm(opts Options, disk string) error {
	if opts.EraseDisk != "" {
		if strings.TrimPrefix(opts.EraseDisk, "/dev/") != disk {
			return fmt.Errorf("--erase-disk names %s, but the system lies on %s; nothing was changed", opts.EraseDisk, disk)
		}
		return nil
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("there is no terminal to confirm the erase; nothing was changed. Without a terminal, confirm with --erase-disk %s", disk)
	}
	defer tty.Close()
	fmt.Fprintf(tty, "Type %s to erase it, or anything else to stop: ", disk)
	answer, err := bufio.NewReader(tty).ReadString('\n')
	if err != nil || strings.TrimSpace(answer) != disk {
		return errors.New("not confirmed; nothing was changed")
	}
	return nil
}

func gigabytes(bytes int64) string {
	if bytes < 1e9 {
		return strconv.FormatInt(bytes/1e6, 10) + " MB"
	}
	return strconv.FormatFloat(float64(bytes)/1e9, 'f', 1, 64) + " GB"
}

// start loads the memory system and hands over to a unit that survives the end
// of this session.
func start(ctx context.Context, out io.Writer, p *plan, manifest *Manifest) (err error) {
	if err := os.RemoveAll(workDir); err != nil {
		return err
	}
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = unix.KexecFileLoad(-1, -1, "", unix.KEXEC_FILE_UNLOAD)
			_ = os.RemoveAll(workDir)
		}
	}()
	fmt.Fprintf(out, "Downloading the system that runs in memory (%s)...\n", gigabytes(manifest.Kernel.Size+manifest.Initrd.Size))
	kernel, err := download(ctx, manifest, manifest.Kernel)
	if err != nil {
		return err
	}
	defer kernel.Close()
	base, err := download(ctx, manifest, manifest.Initrd)
	if err != nil {
		return err
	}
	defer base.Close()
	binary, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return err
	}
	if err := os.WriteFile(workDir+"/homelab", binary, 0o700); err != nil { // #nosec G306 G703 -- executable for root only, at a fixed path.
		return err
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return err
	}
	archive, err := os.OpenFile(workDir+"/initrd", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = writeArchive(archive, map[string][]byte{payloadRoot + "/homelab": binary, payloadRoot + "/plan.json": payload})
	if err == nil {
		_, err = io.Copy(archive, base)
	}
	if err = errors.Join(err, archive.Close()); err != nil {
		return err
	}
	initrd, err := os.Open(workDir + "/initrd")
	if err != nil {
		return err
	}
	defer initrd.Close()
	// A failure in memory ends in a panic, and a panic in a normal restart.
	const cmdline = "console=ttyS0,115200 console=tty0 panic=30"
	if err := unix.KexecFileLoad(int(kernel.Fd()), int(initrd.Fd()), cmdline, 0); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EKEYREJECTED) || errors.Is(err, unix.ENOKEY) {
			return fmt.Errorf("this system refuses the kernel of the clean start, usually because Secure Boot is on: %w; switch Secure Boot off in the firmware or use the USB installer", err)
		}
		return fmt.Errorf("this system cannot start another kernel: %w", err)
	}
	// The kernel holds its own copy now. The capability and the password hashes
	// must not stay on this disk if the switch never happens.
	for _, name := range []string{"initrd", "download-" + manifest.Kernel.Name, "download-" + manifest.Initrd.Name} {
		if err := os.Remove(filepath.Join(workDir, name)); err != nil {
			return err
		}
	}
	command := exec.CommandContext(ctx, "systemd-run", "--quiet", "--collect", "--unit=kombify-clean-start",
		"--property=DefaultDependencies=no", "--property=IgnoreOnIsolate=yes", "--property=KillMode=process",
		"--property=StandardOutput=journal+console", workDir+"/homelab", "clean-start", "switch")
	if message, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("start the switch to the memory system: %w: %s", err, strings.TrimSpace(string(message)))
	}
	fmt.Fprintf(out, "\nThe machine now starts the new system. This connection ends.\n")
	fmt.Fprintf(out, "It normally answers at the same address, with a new SSH host key, and connects to kombify by itself.\n")
	fmt.Fprintf(out, "This takes about as long as downloading %s; the machine's own screen can stay dark meanwhile.\n", gigabytes(manifest.Image.Size))
	fmt.Fprintf(out, "If the new system cannot be loaded before the erase begins, the old one comes back unchanged.\n")
	return nil
}

func download(ctx context.Context, manifest *Manifest, file File) (*os.File, error) {
	raw, err := get(ctx, releaseDownloads+manifest.Release+"/"+file.Name, file.Size)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", file.Name, err)
	}
	digest := sha256.Sum256(raw)
	if hex.EncodeToString(digest[:]) != file.SHA256 {
		return nil, fmt.Errorf("%s does not match the signed manifest", file.Name)
	}
	path := filepath.Join(workDir, "download-"+file.Name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return nil, err
	}
	// The kernel refuses to load a file that is still open for writing.
	return os.Open(path)
}

// Switch hands the machine to systemd, which ends every service and process,
// releases the disks and then starts the memory system. It runs as its own
// unit, because the session that asked for it ends with them.
func Switch(ctx context.Context) error {
	time.Sleep(3 * time.Second) // lets the session print its last lines
	// With these files systemd ends in the initramfs of dracut, which needs the
	// kexec program and without it restarts the old system. They are in memory.
	for _, name := range []string{".need_shutdown", "shutdown"} {
		_ = os.Remove("/run/initramfs/" + name)
	}
	ending := make(chan os.Signal, 1)
	signal.Notify(ending, unix.SIGTERM)
	for _, step := range []struct {
		wait time.Duration
		args []string
	}{
		// The target itself, because `systemctl kexec` gives way to a program that
		// blocks a shutdown.
		{5 * time.Minute, []string{"start", "--no-block", "--job-mode=replace-irreversibly", "kexec.target"}},
		// A service that does not stop must not hold the machine forever. This
		// skips the services; processes and disks still end in order.
		{2 * time.Minute, []string{"--force", "kexec"}},
	} {
		// Both commands return at once; one that hangs must not stop the next step.
		call, cancel := context.WithTimeout(ctx, 30*time.Second)
		output, err := exec.CommandContext(call, "systemctl", step.args...).CombinedOutput() // #nosec G204 -- the fixed commands above.
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "systemctl %s: %v: %s\n", step.args[0], err, strings.TrimSpace(string(output)))
			// It can also mean that the end has begun and systemd is gone.
			step.wait = 15 * time.Second
		}
		select {
		case <-ending:
			// This process is one of the last ones. The disk is still writable.
			return os.RemoveAll(workDir)
		case <-time.After(step.wait):
		}
	}
	// Systemd does not answer. This program stays on the disk: ext4 marks a file
	// system as damaged when it turns read-only while a running process still
	// holds a deleted file, and then the old system may not start again.
	signal.Stop(ending)
	fmt.Fprintln(os.Stderr, "systemd does not end the old system; starting the memory system directly")
	unix.Sync()
	_ = os.WriteFile("/proc/sysrq-trigger", []byte("u"), 0) // remount everything read-only
	time.Sleep(2 * time.Second)
	err := unix.Reboot(unix.LINUX_REBOOT_CMD_KEXEC)
	fmt.Fprintf(os.Stderr, "the memory system did not start: %v; restarting the old system\n", err)
	return unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART)
}
