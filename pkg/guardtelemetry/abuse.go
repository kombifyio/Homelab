package guardtelemetry

import (
	"math"
	"net/netip"
	"time"
)

// Default Guard-side §6.1 abuse-detection bounds.
const (
	DefaultAbuseInterval = 20 * time.Second
	minAbuseInterval     = 10 * time.Second
	maxAbuseInterval     = time.Minute

	DefaultAbuseCPUThresholdPercent = 90.0
	DefaultAbuseSustainedCPUWindow  = 4 * time.Hour
	DefaultAbuseConsecutiveDays     = 3
	DefaultAbuseMinSamples          = 3
	DefaultAbuseTransientGap        = 2 * time.Minute
	DefaultAbuseMaxSampleStep       = 2 * time.Minute
	DefaultAbuseCryptoClearCooldown = 15 * time.Minute

	DefaultAbusePortScanWindow           = time.Minute
	DefaultAbuseMaxDestPortPairsPerMin   = 200
	DefaultAbuseMaxHostsSinglePortPerMin = 50
	DefaultAbuseMaxOutboundSYNSent       = 50
	DefaultAbusePortScanMinSYNSamples    = 2
	DefaultAbusePortScanClearCooldown    = 5 * time.Minute

	DefaultAbuseReportRefresh = 5 * time.Minute

	abuseStateFile             = "abuse-state.json"
	abuseStatePersistInterval  = 5 * time.Minute
	maxAbuseStateFileBytes     = 64 << 10
	maxAbuseHistorySnapshots   = 16
	maxAbuseAggregatedPairs    = 4096
	maxAbuseHostsPerPort       = 1024
	maxAbuseSeenSockets        = 16384
	maxAbuseReportedIndicators = 16
	maxAbuseCommBytes          = 32
	abuseReportMaxBackoff      = 5 * time.Minute
)

var privateOrLocalPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

// Reason codes emitted by the Guard abuse detector.
const (
	AbuseReasonCryptoMining         = "crypto_mining_detected"
	AbuseReasonPortScanDestPairs    = "port_scan_dest_port_pairs"
	AbuseReasonPortScanHostFanout   = "port_scan_host_fanout"
	AbuseReasonPortScanSYNSentBurst = "port_scan_syn_sent_burst"
)

// defaultKnownMinerProcesses lists sanitized lowercase executable/comm basenames
// of known cryptominers. Only names matching this allowlist (or configured
// extras) are ever reported; arbitrary customer process names never leave the
// host.
var defaultKnownMinerProcesses = []string{
	"bfgminer",
	"bzminer",
	"ccminer",
	"cgminer",
	"cpuminer",
	"cpuminer-multi",
	"cpuminer-opt",
	"ethminer",
	"gminer",
	"hellminer",
	"kawpowminer",
	"lolminer",
	"minerd",
	"nanominer",
	"nbminer",
	"nheqminer",
	"onezerominer",
	"phoenixminer",
	"rigel",
	"srbminer",
	"srbminer-multi",
	"t-rex",
	"teamredminer",
	"trexminer",
	"wildrig-multi",
	"xmr-stak",
	"xmrig",
	"xmrig-amd",
	"xmrig-cuda",
}

// defaultKnownStratumPorts lists well-known Stratum / mining-pool TCP ports.
var defaultKnownStratumPorts = []int{
	3333,
	3334,
	4444,
	5555,
	7777,
	8888,
	14433,
	14444,
	45700,
}

// AbuseConfig holds the configurable §6.1 detection thresholds and windows.
type AbuseConfig struct {
	CPUThresholdPercent   float64
	SustainedCPUWindow    time.Duration
	ConsecutiveDays       int
	MinConsecutiveSamples int
	TransientGapTolerance time.Duration
	MaxSampleStep         time.Duration
	CryptoClearCooldown   time.Duration

	PortScanWindow                      time.Duration
	MaxDistinctDestPortPairsPerMinute   int
	MaxDistinctHostsSinglePortPerMinute int
	MaxOutboundSYNSent                  int
	PortScanMinSYNSamples               int
	PortScanClearCooldown               time.Duration

	ReportRefreshInterval time.Duration

	ExtraMinerProcesses []string
	ExtraStratumPorts   []int
	KnownPoolIPs        []netip.Addr
}

// DefaultAbuseConfig returns the §6.1 Managed VPS abuse guardrail defaults.
func DefaultAbuseConfig() AbuseConfig {
	return AbuseConfig{
		CPUThresholdPercent:                 DefaultAbuseCPUThresholdPercent,
		SustainedCPUWindow:                  DefaultAbuseSustainedCPUWindow,
		ConsecutiveDays:                     DefaultAbuseConsecutiveDays,
		MinConsecutiveSamples:               DefaultAbuseMinSamples,
		TransientGapTolerance:               DefaultAbuseTransientGap,
		MaxSampleStep:                       DefaultAbuseMaxSampleStep,
		CryptoClearCooldown:                 DefaultAbuseCryptoClearCooldown,
		PortScanWindow:                      DefaultAbusePortScanWindow,
		MaxDistinctDestPortPairsPerMinute:   DefaultAbuseMaxDestPortPairsPerMin,
		MaxDistinctHostsSinglePortPerMinute: DefaultAbuseMaxHostsSinglePortPerMin,
		MaxOutboundSYNSent:                  DefaultAbuseMaxOutboundSYNSent,
		PortScanMinSYNSamples:               DefaultAbusePortScanMinSYNSamples,
		PortScanClearCooldown:               DefaultAbusePortScanClearCooldown,
		ReportRefreshInterval:               DefaultAbuseReportRefresh,
	}
}

// Normalize replaces non-positive values with safe §6.1 defaults.
func (c AbuseConfig) Normalize() AbuseConfig {
	d := DefaultAbuseConfig()
	if math.IsNaN(c.CPUThresholdPercent) || math.IsInf(c.CPUThresholdPercent, 0) || c.CPUThresholdPercent <= 0 || c.CPUThresholdPercent > 100 {
		c.CPUThresholdPercent = d.CPUThresholdPercent
	}
	if c.SustainedCPUWindow <= 0 {
		c.SustainedCPUWindow = d.SustainedCPUWindow
	}
	if c.ConsecutiveDays <= 0 {
		c.ConsecutiveDays = d.ConsecutiveDays
	}
	if c.MinConsecutiveSamples <= 0 {
		c.MinConsecutiveSamples = d.MinConsecutiveSamples
	}
	if c.TransientGapTolerance <= 0 {
		c.TransientGapTolerance = d.TransientGapTolerance
	}
	if c.MaxSampleStep <= 0 {
		c.MaxSampleStep = d.MaxSampleStep
	}
	if c.CryptoClearCooldown <= 0 {
		c.CryptoClearCooldown = d.CryptoClearCooldown
	}
	if c.PortScanWindow <= 0 {
		c.PortScanWindow = d.PortScanWindow
	}
	if c.MaxDistinctDestPortPairsPerMinute <= 0 {
		c.MaxDistinctDestPortPairsPerMinute = d.MaxDistinctDestPortPairsPerMinute
	}
	if c.MaxDistinctHostsSinglePortPerMinute <= 0 {
		c.MaxDistinctHostsSinglePortPerMinute = d.MaxDistinctHostsSinglePortPerMinute
	}
	if c.MaxOutboundSYNSent <= 0 {
		c.MaxOutboundSYNSent = d.MaxOutboundSYNSent
	}
	if c.PortScanMinSYNSamples <= 0 {
		c.PortScanMinSYNSamples = d.PortScanMinSYNSamples
	}
	if c.PortScanClearCooldown <= 0 {
		c.PortScanClearCooldown = d.PortScanClearCooldown
	}
	if c.ReportRefreshInterval <= 0 {
		c.ReportRefreshInterval = d.ReportRefreshInterval
	}
	return c
}
