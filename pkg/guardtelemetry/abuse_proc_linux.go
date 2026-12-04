//go:build linux

package guardtelemetry

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxProcStatLineBytes  = 4096
	maxProcCommReadBytes  = 64
	maxProcScanEntries    = 8192
	maxUniqueComms        = 1024
	maxNetNamespaces      = 128
	maxSocketScanLines    = 16384
	maxEndpointsPerSample = 4096
	bridgeRefreshInterval = 5 * time.Minute

	tcpStateEstablished = 0x01
	tcpStateSYNSent     = 0x02
	tcpStateListen      = 0x0A
)

type procAbuseProbe struct {
	procRoot string

	mu                sync.Mutex
	hasPrevCPU        bool
	prevCPUTotal      uint64
	prevCPUBusy       uint64
	bridgePrefixes    []netip.Prefix
	bridgeRefreshedAt time.Time
}

// NewHostAbuseProbe returns the Linux procfs-backed AbuseProbe.
func NewHostAbuseProbe() AbuseProbe {
	return NewProcAbuseProbe("/proc")
}

// NewProcAbuseProbe returns a Linux procfs AbuseProbe rooted at procRoot
// (defaulting to "/proc"). It reads only /proc/stat, /proc/net/tcp*,
// /proc/[pid]/ns/net, /proc/[pid]/net/tcp*, and /proc/[pid]/comm with bounded
// allocations and zero external binary calls.
func NewProcAbuseProbe(procRoot string) AbuseProbe {
	procRoot = strings.TrimSpace(procRoot)
	if procRoot == "" {
		procRoot = "/proc"
	}
	return &procAbuseProbe{procRoot: procRoot}
}

func (p *procAbuseProbe) Sample(ctx context.Context) (AbuseRawSample, error) {
	if err := ctx.Err(); err != nil {
		return AbuseRawSample{}, err
	}
	if _, err := os.Stat(p.procRoot); err != nil {
		// /proc unavailable (restricted container or test sandbox): fail soft.
		return AbuseRawSample{Supported: false}, nil
	}

	sample := AbuseRawSample{Supported: true}

	if total, busy, ok := readProcStatCPU(filepath.Join(p.procRoot, "stat")); ok {
		p.mu.Lock()
		if p.hasPrevCPU && total > p.prevCPUTotal {
			deltaTotal := total - p.prevCPUTotal
			var deltaBusy uint64
			if busy >= p.prevCPUBusy {
				deltaBusy = busy - p.prevCPUBusy
			}
			if deltaBusy > deltaTotal {
				deltaBusy = deltaTotal
			}
			sample.CPUPercent = clampPercent(float64(deltaBusy) / float64(deltaTotal) * 100.0)
			sample.HasCPU = true
		}
		p.prevCPUTotal = total
		p.prevCPUBusy = busy
		p.hasPrevCPU = true
		p.mu.Unlock()
	}

	bridges := p.localBridgePrefixes()
	comms, endpoints, synSent := scanProcHostAndNamespaces(p.procRoot, bridges)
	sample.ProcessComms = comms
	sample.OutboundEndpoints = endpoints
	sample.OutboundSYNSent = synSent

	return sample, nil
}

func (p *procAbuseProbe) localBridgePrefixes() []netip.Prefix {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !p.bridgeRefreshedAt.IsZero() && now.Sub(p.bridgeRefreshedAt) < bridgeRefreshInterval {
		return p.bridgePrefixes
	}
	p.bridgePrefixes = discoverLocalBridgePrefixes()
	p.bridgeRefreshedAt = now
	return p.bridgePrefixes
}

func discoverLocalBridgePrefixes() []netip.Prefix {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, iface := range ifaces {
		if !isLocalContainerInterface(iface.Name) {
			continue
		}
		addrs, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			ones, _ := ipNet.Mask.Size()
			prefix := netip.PrefixFrom(addr.Unmap(), ones).Masked()
			if prefix.IsValid() {
				out = append(out, prefix)
			}
		}
	}
	return out
}

func isLocalContainerInterface(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	switch {
	case name == "lo":
		return true
	case strings.HasPrefix(name, "docker"):
		return true
	case strings.HasPrefix(name, "br-"):
		return true
	case strings.HasPrefix(name, "veth"):
		return true
	case strings.HasPrefix(name, "cni"):
		return true
	case strings.HasPrefix(name, "podman"):
		return true
	case strings.HasPrefix(name, "virbr"):
		return true
	case strings.HasPrefix(name, "flannel"):
		return true
	case strings.HasPrefix(name, "weave"):
		return true
	default:
		return false
	}
}

// readProcStatCPU parses the aggregate "cpu " line of /proc/stat.
// Linux includes guest in user and guest_nice in nice, so total sums only the
// first 8 counters (user, nice, system, idle, iowait, irq, softirq, steal).
// Busy CPU is user + nice + system + irq + softirq, explicitly excluding idle,
// iowait, and steal so hypervisor contention never inflates guest CPU.
func readProcStatCPU(statPath string) (total uint64, busy uint64, ok bool) {
	f, err := os.Open(statPath)
	if err != nil {
		return 0, 0, false
	}
	defer func() { _ = f.Close() }()

	reader := bufio.NewReaderSize(io.LimitReader(f, maxProcStatLineBytes), maxProcStatLineBytes)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return 0, 0, false
	}
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	limit := min(len(fields)-1, 8)
	var vals [8]uint64
	for i := 0; i < limit; i++ {
		v, parseErr := strconv.ParseUint(fields[i+1], 10, 64)
		if parseErr != nil {
			return 0, 0, false
		}
		vals[i] = v
		total += v
	}
	busy = vals[0] + vals[1] + vals[2] + vals[5] + vals[6] // user + nice + system + irq + softirq
	return total, busy, total > 0
}

type nsDestKey struct {
	netNS string
	addr  netip.Addr
	port  uint16
}

// scanProcHostAndNamespaces reads /proc/<pid>/comm (never cmdline or environ)
// and scans /proc/net/tcp{,6} plus one /proc/<pid>/net/tcp{,6} per distinct
// network namespace (bounded to maxNetNamespaces) so workloads inside Docker /
// container network namespaces are observed alongside the host namespace.
func scanProcHostAndNamespaces(procRoot string, bridges []netip.Prefix) ([]string, []OutboundEndpoint, int) {
	seenNetNS := make(map[string]bool, 16)
	nsRetries := make(map[string]int, 8)
	seenEndpoints := make(map[nsDestKey]int, 64)
	endpoints := make([]OutboundEndpoint, 0, 64)
	synSent := 0

	// Always scan the host/self network namespace first and record its netns ID
	// when readable so we do not re-scan it for every host PID.
	hostNS := "host"
	if target, err := os.Readlink(filepath.Join(procRoot, "self", "ns", "net")); err == nil && strings.TrimSpace(target) != "" {
		hostNS = strings.TrimSpace(target)
		seenNetNS[hostNS] = true
	}
	synSent += scanProcNetNamespace(filepath.Join(procRoot, "net"), hostNS, bridges, seenEndpoints, &endpoints).synSent

	dir, err := os.Open(procRoot)
	if err != nil {
		return nil, endpoints, synSent
	}
	defer func() { _ = dir.Close() }()

	names, err := dir.Readdirnames(maxProcScanEntries)
	if err != nil && len(names) == 0 {
		return nil, endpoints, synSent
	}
	seenComms := make(map[string]struct{}, 64)
	var comms []string
	for _, name := range names {
		if !isASCIIUint(name) {
			continue
		}
		if len(comms) < maxUniqueComms {
			if comm := readBoundedComm(filepath.Join(procRoot, name, "comm")); comm != "" {
				if _, exists := seenComms[comm]; !exists {
					seenComms[comm] = struct{}{}
					comms = append(comms, comm)
				}
			}
		}
		if len(seenNetNS) >= maxNetNamespaces {
			continue
		}
		nsID, linkErr := os.Readlink(filepath.Join(procRoot, name, "ns", "net"))
		if linkErr != nil {
			continue
		}
		nsID = strings.TrimSpace(nsID)
		if nsID == "" || seenNetNS[nsID] {
			continue
		}
		res := scanProcNetNamespace(filepath.Join(procRoot, name, "net"), nsID, bridges, seenEndpoints, &endpoints)
		synSent += res.synSent
		if res.openedAny || res.permissionDenied || nsRetries[nsID] >= 1 {
			seenNetNS[nsID] = true
		} else {
			nsRetries[nsID]++
		}
	}
	return comms, endpoints, synSent
}

func isASCIIUint(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func readBoundedComm(commPath string) string {
	f, err := os.Open(commPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	var buf [maxProcCommReadBytes]byte
	n, _ := io.ReadFull(f, buf[:])
	if n == 0 {
		return ""
	}
	return SanitizeProcessComm(string(buf[:n]))
}

type parsedSocketRow struct {
	localPort uint16
	remAddr   netip.Addr
	remPort   uint16
	state     uint8
	inode     uint64
}

type netNamespaceScanResult struct {
	synSent          int
	openedAny        bool
	permissionDenied bool
}

// scanProcNetNamespace reads tcp and tcp6 inside one network namespace's net
// directory in two phases: first collecting every local LISTEN port across both
// IPv4 and dual-stack IPv6 sockets in that namespace, then emitting only
// non-local outbound SYN_SENT and ESTABLISHED endpoints (excluding inbound
// connections to that namespace's own LISTEN ports and private/LAN ranges).
func scanProcNetNamespace(netDir, nsID string, bridges []netip.Prefix, seen map[nsDestKey]int, endpoints *[]OutboundEndpoint) netNamespaceScanResult {
	listenPorts := make(map[uint16]struct{}, 32)
	var active []parsedSocketRow
	var res netNamespaceScanResult

	opened4, perm4 := readProcNetFile(filepath.Join(netDir, "tcp"), false, listenPorts, &active)
	opened6, perm6 := readProcNetFile(filepath.Join(netDir, "tcp6"), true, listenPorts, &active)
	res.openedAny = opened4 || opened6
	res.permissionDenied = perm4 || perm6
	if !res.openedAny {
		return res
	}

	for _, row := range active {
		if row.state == tcpStateEstablished {
			if _, isInbound := listenPorts[row.localPort]; isInbound {
				continue
			}
		}
		addr := row.remAddr.Unmap()
		if isIgnoredDestination(addr, bridges) || row.remPort == 0 {
			continue
		}
		isSYN := row.state == tcpStateSYNSent
		if isSYN {
			res.synSent++
		}
		key := nsDestKey{netNS: nsID, addr: addr, port: row.remPort}
		if idx, exists := seen[key]; exists {
			if isSYN {
				(*endpoints)[idx].SYNSent = true
			}
			if row.inode > 0 && ((*endpoints)[idx].Inode == 0 || row.inode < (*endpoints)[idx].Inode) {
				(*endpoints)[idx].Inode = row.inode
			}
			continue
		}
		if len(*endpoints) >= maxEndpointsPerSample {
			continue
		}
		seen[key] = len(*endpoints)
		*endpoints = append(*endpoints, OutboundEndpoint{
			Addr:    addr,
			Port:    row.remPort,
			SYNSent: isSYN,
			NetNS:   nsID,
			Inode:   row.inode,
		})
	}
	return res
}

func readProcNetFile(path string, ipv6 bool, listenPorts map[uint16]struct{}, active *[]parsedSocketRow) (opened bool, permissionDenied bool) {
	f, err := os.Open(path)
	if err != nil {
		return false, errors.Is(err, os.ErrPermission)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 8<<10), 64<<10)
	first := true
	lines := 0
	for scanner.Scan() {
		if first {
			first = false
			continue // skip header row
		}
		lines++
		if lines > maxSocketScanLines {
			break
		}
		row, ok := parseProcNetTCPLine(scanner.Text(), ipv6)
		if !ok {
			continue
		}
		switch row.state {
		case tcpStateListen:
			if row.localPort > 0 {
				listenPorts[row.localPort] = struct{}{}
			}
		case tcpStateEstablished, tcpStateSYNSent:
			if len(*active) < 2*maxSocketScanLines {
				*active = append(*active, row)
			}
		}
	}
	return true, false
}

func parseProcNetTCPLine(line string, ipv6 bool) (parsedSocketRow, bool) {
	fields := strings.Fields(line)
	if len(fields) < 4 {
		return parsedSocketRow{}, false
	}
	_, localPort, ok := parseProcHexAddrPort(fields[1], ipv6)
	if !ok {
		return parsedSocketRow{}, false
	}
	remAddr, remPort, ok := parseProcHexAddrPort(fields[2], ipv6)
	if !ok {
		return parsedSocketRow{}, false
	}
	stateVal, err := strconv.ParseUint(fields[3], 16, 8)
	if err != nil {
		return parsedSocketRow{}, false
	}
	var inode uint64
	if len(fields) > 9 {
		if parsed, parseErr := strconv.ParseUint(fields[9], 10, 64); parseErr == nil {
			inode = parsed
		}
	}
	return parsedSocketRow{
		localPort: localPort,
		remAddr:   remAddr,
		remPort:   remPort,
		state:     uint8(stateVal),
		inode:     inode,
	}, true
}

func parseProcHexAddrPort(token string, ipv6 bool) (netip.Addr, uint16, bool) {
	addrHex, portHex, found := strings.Cut(token, ":")
	if !found {
		return netip.Addr{}, 0, false
	}
	portVal, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return netip.Addr{}, 0, false
	}
	if !ipv6 {
		if len(addrHex) != 8 {
			return netip.Addr{}, 0, false
		}
		word, err := strconv.ParseUint(addrHex, 16, 32)
		if err != nil {
			return netip.Addr{}, 0, false
		}
		var b [4]byte
		binary.NativeEndian.PutUint32(b[:], uint32(word))
		return netip.AddrFrom4(b), uint16(portVal), true
	}
	if len(addrHex) != 32 {
		return netip.Addr{}, 0, false
	}
	var b [16]byte
	for i := 0; i < 4; i++ {
		word, err := strconv.ParseUint(addrHex[i*8:(i+1)*8], 16, 32)
		if err != nil {
			return netip.Addr{}, 0, false
		}
		binary.NativeEndian.PutUint32(b[i*4:], uint32(word))
	}
	return netip.AddrFrom16(b), uint16(portVal), true
}

func isIgnoredDestination(addr netip.Addr, bridges []netip.Prefix) bool {
	if isPrivateOrLocalDest(addr) {
		return true
	}
	addr = addr.Unmap()
	for _, prefix := range bridges {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
