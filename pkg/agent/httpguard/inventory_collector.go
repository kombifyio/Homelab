package httpguard

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/servermaintenance"
	gopsutilnet "github.com/shirou/gopsutil/v4/net"
)

// SystemCollectorConfig configures honest host and StackKit observations.
type SystemCollectorConfig struct {
	AccessManifestFiles []string
	// HomeAccessManifest names the access manifest of the home installed on
	// this host, empty when there is none. It is read before the files above.
	HomeAccessManifest func(context.Context) string
	// ReadManifest reads an access manifest; nil reads the file directly. An
	// unprivileged Guard reads root-only manifests through the privileged
	// executor.
	ReadManifest     func(path string) ([]byte, error)
	PublicIP         string
	ProbeTimeout     time.Duration
	ProbeBudget      time.Duration
	ProbeConcurrency int
	ProbeClient      *http.Client
	// Discovery bounds unmanaged service discovery. The zero value enables it
	// with the documented defaults.
	Discovery DiscoveryConfig
	// HostHardware observes the machine's own hardware facts. It is called with
	// every host snapshot, so an implementation caches. Nil sends none.
	HostHardware func(context.Context) *HostHardware
}

// SystemCollector reads the host, the services actually running on it, and,
// when present, the StackKit access manifest. Service status is derived from a
// live HTTP probe or a measured runtime state, never copied from the manifest's
// desired/running placeholder.
type SystemCollector struct {
	cfg         SystemCollectorConfig
	probeClient *http.Client
	// routerClient asks the home's own router on this host; see newHomeRouterClient.
	routerClient *http.Client
	discovery    *hostDiscovery
	routeStarts  routeStarts
	connections  func(context.Context, string) ([]gopsutilnet.ConnectionStat, error)
}

func NewSystemCollector(cfg SystemCollectorConfig) *SystemCollector {
	if len(cfg.AccessManifestFiles) == 0 {
		cfg.AccessManifestFiles = defaultAccessManifestFiles()
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 5 * time.Second
	}
	if cfg.ProbeBudget <= 0 {
		cfg.ProbeBudget = 10 * time.Second
	}
	if cfg.ProbeConcurrency <= 0 {
		cfg.ProbeConcurrency = 8
	}
	if cfg.ProbeConcurrency > 32 {
		cfg.ProbeConcurrency = 32
	}
	client := cfg.ProbeClient
	routerClient := client
	if client == nil {
		client = &http.Client{
			Timeout: cfg.ProbeTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		routerClient = newHomeRouterClient(cfg.ProbeTimeout)
	}
	return &SystemCollector{
		cfg: cfg, probeClient: client, routerClient: routerClient, discovery: newHostDiscovery(cfg.Discovery),
		connections: gopsutilnet.ConnectionsWithContext,
	}
}

// newHomeRouterClient builds the client for names that exist only inside the home,
// such as vault.lab.home. The server itself usually cannot look such a name up (the
// household's DNS serves the other devices), and the certificate comes from the
// home's own authority, which the server does not trust. Both would report a running
// application as down. The home's router listens on this host, so it is asked
// directly.
func newHomeRouterClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
			},
			// The connection never leaves this host, sends no secret and only the
			// status code of the answer is used.
			// #nosec G402 -- loopback only; the home's own authority signs the certificate.
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *SystemCollector) Collect(ctx context.Context) (Snapshot, error) {
	snapshot, err := c.CollectHostSnapshot(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	return c.CollectInventory(ctx, snapshot)
}

// CollectHostSnapshot is intentionally independent from access-manifest IO and
// service probes so the client can publish server liveness first.
func (c *SystemCollector) CollectHostSnapshot(ctx context.Context) (Snapshot, error) {
	hostInventory, err := collectHost(ctx, c.cfg.PublicIP)
	if err != nil {
		return Snapshot{}, err
	}
	if c.cfg.HostHardware != nil {
		hostInventory.Hardware = c.cfg.HostHardware(ctx)
	}
	snapshot := Snapshot{
		Hostname: hostInventory.Hostname,
		OS:       hostInventory.OS,
		Arch:     hostInventory.Arch,
		Host:     hostInventory,
		Services: []Service{},
		HostMaintenanceFacts: HostMaintenanceFacts{
			HostBootID:          readHostBootID("/proc/sys/kernel/random/boot_id"),
			HostMachineIDSHA256: servermaintenance.LocalMachineIDDigest(""),
		},
	}
	snapshot.OpenPorts, snapshot.PortsObserved = c.collectOpenPorts(ctx)
	return snapshot, nil
}

func (c *SystemCollector) collectOpenPorts(ctx context.Context) ([]string, bool) {
	if c.connections == nil {
		return nil, false
	}
	connections, err := c.connections(ctx, "inet")
	if err != nil {
		return nil, false
	}
	seen := make(map[string]struct{})
	for _, connection := range connections {
		transport := ""
		switch connection.Type {
		case 1: // SOCK_STREAM on the supported agent operating systems.
			if !strings.EqualFold(connection.Status, "LISTEN") {
				continue
			}
			transport = "tcp"
		case 2: // Connected UDP sockets are outbound traffic, not listeners.
			if connection.Raddr.Port != 0 || (connection.Raddr.IP != "" && connection.Raddr.IP != "0.0.0.0" && connection.Raddr.IP != "::") {
				continue
			}
			transport = "udp"
		default:
			continue
		}
		if connection.Laddr.Port == 0 || connection.Laddr.Port > 65535 {
			continue
		}
		address := strings.TrimSpace(connection.Laddr.IP)
		if address == "" {
			address = "0.0.0.0"
		}
		listener := transport + "://" + net.JoinHostPort(address, strconv.FormatUint(uint64(connection.Laddr.Port), 10))
		seen[listener] = struct{}{}
	}
	result := make([]string, 0, len(seen))
	for listener := range seen {
		result = append(result, listener)
	}
	sort.Strings(result)
	return result, true
}

// CollectInventory enriches a previously collected host snapshot with the two
// halves of the service model: the managed half declared by a StackKit access
// manifest, and the unmanaged half discovered on the host itself.
//
// Discovery runs whether or not a manifest exists. Gating the whole service set
// on the manifest is what made every non-StackKit host report zero services
// while the control plane faithfully projected that empty set.
func (c *SystemCollector) CollectInventory(ctx context.Context, snapshot Snapshot) (Snapshot, error) {
	snapshot, err := c.collectManifestServices(ctx, snapshot)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot = c.appendDiscoveredServices(ctx, snapshot)
	c.routeStarts.settle(snapshot.Services, time.Now(), func() map[string]containerStart {
		return c.discovery.containerStarts(ctx)
	})
	return snapshot, nil
}
