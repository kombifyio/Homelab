package httpguard

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
)

func collectHost(ctx context.Context, configuredPublicIP string) (Host, error) {
	info, err := host.InfoWithContext(ctx)
	if err != nil {
		return Host{}, fmt.Errorf("host info: %w", err)
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return Host{}, fmt.Errorf("memory info: %w", err)
	}
	root := "/"
	if runtime.GOOS == "windows" {
		root = filepath.VolumeName(os.Getenv("SystemRoot")) + `\`
	}
	du, err := disk.UsageWithContext(ctx, root)
	if err != nil {
		return Host{}, fmt.Errorf("disk info: %w", err)
	}
	cores, err := cpu.CountsWithContext(ctx, true)
	if err != nil {
		cores = runtime.NumCPU()
	}
	// A failed reading stays absent. Zero is an idle host.
	var cpuPercent *float64
	if values, percentErr := cpu.PercentWithContext(ctx, 200*time.Millisecond, false); percentErr == nil && len(values) > 0 {
		cpuPercent = &values[0]
	}
	publicIP, privateIP, localIP, publicIPs, check := observedHostIPs(configuredPublicIP)
	return Host{
		Hostname:         strings.TrimSpace(info.Hostname),
		OS:               firstNonEmpty(info.Platform, info.OS, runtime.GOOS),
		OSVersion:        strings.TrimSpace(info.PlatformVersion),
		ObservedOS:       observeHostOS(),
		Arch:             runtime.GOARCH,
		PublicIP:         publicIP,
		PublicIPs:        publicIPs,
		PrivateIP:        privateIP,
		LocalIP:          localIP,
		AddressCheck:     &check,
		CPUCores:         cores,
		RAMMB:            safeInt(vm.Total / (1024 * 1024)),
		DiskGB:           safeInt(du.Total / (1024 * 1024 * 1024)),
		CPUPercent:       cpuPercent,
		MemoryUsedBytes:  safeInt64(vm.Used),
		MemoryTotalBytes: safeInt64(vm.Total),
		DiskUsedBytes:    safeInt64(du.Used),
		DiskTotalBytes:   safeInt64(du.Total),
		UptimeSeconds:    float64(info.Uptime),
		SSHHostKeys:      observedSSHHostKeys(),
		Network:          collectNetwork(ctx, firstNonEmpty(localIP, privateIP, publicIP)),
		Volumes:          ObserveDataVolumes(ctx),
		Drives:           ObserveHostDrives(ctx),
		StorageCapacity:  ObserveDataRootStorageCapacity(ctx),
	}, nil
}

func observedSSHHostKeys() []string {
	result := make([]string, 0, 3)
	for _, path := range []string{
		"/etc/ssh/ssh_host_ed25519_key.pub",
		"/etc/ssh/ssh_host_ecdsa_key.pub",
		"/etc/ssh/ssh_host_rsa_key.pub",
	} {
		data, err := os.ReadFile(path)
		if err != nil || len(data) > 16*1024 {
			continue
		}
		fields := strings.Fields(string(data))
		if len(fields) < 2 || len(fields[0]) > 128 || len(fields[1]) > 16*1024 {
			continue
		}
		if !strings.HasPrefix(fields[0], "ssh-") && !strings.HasPrefix(fields[0], "ecdsa-") && !strings.HasPrefix(fields[0], "sk-") {
			continue
		}
		result = append(result, fields[0]+" "+fields[1])
	}
	return result
}

func observedHostIPs(configuredPublicIP string) (publicIP, privateIP, localIP string, publicIPs []string, check HostAddressCheck) {
	primary := routeSelectedIP()
	check.RouteSelected = primary != nil
	check.RouteOnLink = isFederationLinkIP(primary)
	publicIP, privateIP, localIP = classifyPrimaryIP(primary)
	public, private := observedInterfaceIPs(&check)
	publicIP = firstCandidate(publicIP, public)
	privateIP = firstCandidate(privateIP, private)
	localIP = firstNonEmpty(localIP, privateIP, publicIP)
	configuredPublicIP = strings.TrimSpace(configuredPublicIP)
	check.OverridePresent = configuredPublicIP != ""
	if configured := net.ParseIP(configuredPublicIP); configured != nil && configured.IsGlobalUnicast() && !configured.IsPrivate() {
		publicIP = configured.String()
		check.OverrideUsed = true
	}
	return publicIP, privateIP, localIP, public, check
}

// federationLinkPrefix is the internal WireGuard link subnet (RFC 2544) used
// between a homelab's Home and Cloud servers; it is never a server's public or
// private host address.
var federationLinkPrefix = netip.MustParsePrefix("198.18.0.0/15")

func isFederationLinkIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	return ok && federationLinkPrefix.Contains(addr.Unmap())
}

func classifyPrimaryIP(primary net.IP) (publicIP, privateIP, localIP string) {
	if primary == nil || isFederationLinkIP(primary) {
		return "", "", ""
	}
	localIP = primary.String()
	if primary.IsPrivate() {
		return "", localIP, localIP
	}
	return localIP, "", localIP
}

func observedInterfaceIPs(check *HostAddressCheck) (public, private []string) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, nil
	}
	check.InterfacesListed = true
	for _, iface := range interfaces {
		if !isObservedInterface(iface) {
			continue
		}
		addresses, addrErr := iface.Addrs()
		if addrErr != nil {
			check.InterfaceReadFailed = true
			continue
		}
		for _, address := range addresses {
			ip := observedAddressIP(address)
			if ip == nil {
				continue
			}
			if ip.IsPrivate() {
				private = append(private, ip.String())
			} else {
				public = append(public, ip.String())
			}
		}
	}
	slices.Sort(public)
	slices.Sort(private)
	return public, private
}

func isObservedInterface(iface net.Interface) bool {
	if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
		return false
	}
	name := strings.ToLower(iface.Name)
	return !strings.HasPrefix(name, "docker") &&
		!strings.HasPrefix(name, "br-") &&
		!strings.HasPrefix(name, "veth")
}

func observedAddressIP(address net.Addr) net.IP {
	raw := address.String()
	if slash := strings.IndexByte(raw, '/'); slash >= 0 {
		raw = raw[:slash]
	}
	ip := net.ParseIP(raw)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast() || isFederationLinkIP(ip) {
		return nil
	}
	return ip
}

func firstCandidate(current string, candidates []string) string {
	if current != "" || len(candidates) == 0 {
		return current
	}
	return candidates[0]
}

func routeSelectedIP() net.IP {
	connection, err := net.DialTimeout("udp", "1.1.1.1:53", 250*time.Millisecond)
	if err != nil {
		return nil
	}
	defer func() { _ = connection.Close() }()
	address, ok := connection.LocalAddr().(*net.UDPAddr)
	if !ok || address.IP == nil || !address.IP.IsGlobalUnicast() {
		return nil
	}
	return address.IP
}

func safeInt64(value uint64) int64 {
	const maxInt64 = uint64(^uint64(0) >> 1)
	if value > maxInt64 {
		return int64(maxInt64)
	}
	return int64(value)
}

func safeInt(value uint64) int {
	const maxInt = int(^uint(0) >> 1)
	if value > uint64(maxInt) {
		return maxInt
	}
	return int(value)
}

// readHostBootID returns the kernel boot id, or "" when it is unreadable or
// not a boot id (a non-Linux host).
func readHostBootID(path string) string {
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed procfs path.
	if err != nil {
		return ""
	}
	value := strings.TrimSpace(string(raw))
	if len(value) != 36 || strings.Trim(value, "0123456789abcdef-") != "" {
		return ""
	}
	return value
}
