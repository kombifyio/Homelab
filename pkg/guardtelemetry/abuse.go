package guardtelemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/netip"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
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

func isPrivateOrLocalDest(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return true
	}
	for _, prefix := range privateOrLocalPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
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

// OutboundEndpoint is one non-local outbound TCP destination observed on the
// host or a container network namespace. Addresses and socket identifiers stay
// strictly inside the Guard's in-memory sliding window and are never serialized
// into findings or reports.
type OutboundEndpoint struct {
	Addr    netip.Addr
	Port    uint16
	SYNSent bool
	NetNS   string
	Inode   uint64
}

// AbuseRawSample is one local host probe reading.
type AbuseRawSample struct {
	Supported          bool
	HasCPU             bool
	CPUPercent         float64
	ProcessComms       []string
	OutboundEndpoints  []OutboundEndpoint
	OutboundSYNSent    int
	StratumRPCDetected bool
}

// AbuseProbe reads host CPU, sanitized process comm names, and outbound TCP
// socket endpoints from the operating system.
type AbuseProbe interface {
	Sample(ctx context.Context) (AbuseRawSample, error)
}

// CryptoMiningResult is the privacy-safe crypto-mining evaluation of one cycle.
type CryptoMiningResult struct {
	Detected              bool
	ReasonCode            string
	CPUPercent            float64
	CPUThresholdPercent   float64
	SustainedSeconds      int64
	RequiredSustainedSecs int64
	ConsecutiveDays       int
	RequiredDays          int
	MatchedProcesses      []string
	MatchedStratumPorts   []int
	StratumConnectionCnt  int
	StratumRPCDetected    bool
}

// PortScanResult is the privacy-safe port-scan evaluation of one cycle.
type PortScanResult struct {
	Detected                 bool
	ReasonCode               string
	WindowSeconds            int64
	DistinctDestPortPairs    int
	DestPortPairsThreshold   int
	MaxHostsSinglePort       int
	HostsSinglePortThreshold int
	TopScannedPort           int
	OutboundSYNSent          int
	SYNSentThreshold         int
}

// AbuseEvaluation is one detector evaluation ready for optional posture
// reporting.
type AbuseEvaluation struct {
	Epoch        string
	Sequence     int64
	ObservedAt   time.Time
	Supported    bool
	CryptoMining CryptoMiningResult
	PortScan     PortScanResult
}

type portScanSnapshot struct {
	at        time.Time
	endpoints []OutboundEndpoint
	synSent   int
}

type persistedAbuseState struct {
	Epoch               string   `json:"epoch"`
	Sequence            int64    `json:"sequence"`
	CurrentDay          string   `json:"current_day,omitempty"`
	DaySustainedSeconds int64    `json:"day_sustained_seconds,omitempty"`
	QualifiedDays       []string `json:"qualified_days,omitempty"`
	CryptoMiningActive  bool     `json:"crypto_mining_active,omitempty"`
	PortScanActive      bool     `json:"port_scan_active,omitempty"`
}

type socketKey struct {
	netNS string
	inode uint64
}

type legacySocketKey struct {
	netNS string
	addr  netip.Addr
	port  uint16
}

// AbuseDetector evaluates sliding windows and multi-day streaks for §6.1
// Managed VPS crypto-mining and port-scan / outbound attack-traffic detection.
type AbuseDetector struct {
	mu           sync.Mutex
	cfg          AbuseConfig
	root         *os.Root
	log          *slog.Logger
	minerSet     map[string]bool
	stratumPorts map[uint16]bool
	poolIPs      map[netip.Addr]bool

	epoch    string
	sequence int64

	lastPersistedAt time.Time

	// Crypto-mining state.
	currentDay             string
	daySustainedDur        time.Duration
	highCPUStreakDur       time.Duration
	qualifiedDays          map[string]bool
	highCPUStreakSamples   int
	highCPULastSeenAt      time.Time
	highCPUPrevWasHigh     bool
	indicatorStreakSamples int
	indicatorLastSeenAt    time.Time
	matchedProcesses       map[string]bool
	matchedStratumPorts    map[int]bool
	lastStratumConns       int
	lastStratumRPC         bool
	cryptoActive           bool
	cryptoClearSince       time.Time

	// Port-scan state.
	hasSocketBaseline  bool
	seenSockets        map[socketKey]time.Time
	seenLegacyPairs    map[legacySocketKey]time.Time
	portScanHistory    []portScanSnapshot
	highSYNSentSamples int
	portScanActive     bool
	portScanReason     string
	portScanClearSince time.Time

	// Reporting state.
	initialReportPending bool
	reportedCryptoActive bool
	reportedPortActive   bool
	hasReported          bool
	lastReportedAt       time.Time
	reportDirty          bool
}

// NewAbuseDetector creates an in-memory AbuseDetector with the given config.
func NewAbuseDetector(cfg AbuseConfig) *AbuseDetector {
	return newAbuseDetector(nil, cfg)
}

// OpenAbuseDetectorRoot creates an AbuseDetector backed by an admitted child
// custody directory so multi-day crypto-mining streak counters survive Guard
// restarts without leaking sensitive host data.
func OpenAbuseDetectorRoot(custody *os.Root, name string, cfg AbuseConfig) (*AbuseDetector, error) {
	if custody == nil || strings.TrimSpace(name) == "" {
		return nil, errors.New("guardtelemetry: custody root and name are required")
	}
	root, err := privatefs.OpenChild(custody, name)
	if err != nil {
		return nil, err
	}
	d := newAbuseDetector(root, cfg)
	if err := d.loadState(); err != nil {
		_ = root.Close()
		return nil, err
	}
	return d, nil
}

// OpenAbuseDetector opens or creates a private custody directory at dir for an
// AbuseDetector.
func OpenAbuseDetector(dir string, cfg AbuseConfig) (*AbuseDetector, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("guardtelemetry: an abuse detector directory is required")
	}
	root, err := privatefs.Open(dir)
	if err != nil {
		return nil, err
	}
	d := newAbuseDetector(root, cfg)
	if err := d.loadState(); err != nil {
		_ = root.Close()
		return nil, err
	}
	return d, nil
}

func newAbuseDetector(root *os.Root, cfg AbuseConfig) *AbuseDetector {
	cfg = cfg.Normalize()
	minerSet := make(map[string]bool, len(defaultKnownMinerProcesses)+len(cfg.ExtraMinerProcesses))
	for _, name := range defaultKnownMinerProcesses {
		if clean := SanitizeProcessComm(name); clean != "" {
			minerSet[clean] = true
		}
	}
	for _, name := range cfg.ExtraMinerProcesses {
		if clean := SanitizeProcessComm(name); clean != "" {
			minerSet[clean] = true
		}
	}
	stratumPorts := make(map[uint16]bool, len(defaultKnownStratumPorts)+len(cfg.ExtraStratumPorts))
	for _, p := range defaultKnownStratumPorts {
		if p >= 1 && p <= 65535 {
			stratumPorts[uint16(p)] = true
		}
	}
	for _, p := range cfg.ExtraStratumPorts {
		if p >= 1 && p <= 65535 {
			stratumPorts[uint16(p)] = true
		}
	}
	poolIPs := make(map[netip.Addr]bool, len(cfg.KnownPoolIPs))
	for _, addr := range cfg.KnownPoolIPs {
		if addr.IsValid() {
			poolIPs[addr.Unmap()] = true
		}
	}
	return &AbuseDetector{
		cfg:                  cfg,
		root:                 root,
		minerSet:             minerSet,
		stratumPorts:         stratumPorts,
		poolIPs:              poolIPs,
		epoch:                newProcessEpoch(),
		qualifiedDays:        map[string]bool{},
		matchedProcesses:     map[string]bool{},
		matchedStratumPorts:  map[int]bool{},
		seenSockets:          map[socketKey]time.Time{},
		seenLegacyPairs:      map[legacySocketKey]time.Time{},
		initialReportPending: true,
	}
}

func newProcessEpoch() string {
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("%016x-%s", time.Now().UTC().UnixNano(), hex.EncodeToString(buf))
}

// SetLogger attaches a structured logger for persistence warnings.
func (d *AbuseDetector) SetLogger(log *slog.Logger) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.log = log
	d.mu.Unlock()
}

func (d *AbuseDetector) warnPersistLocked(err error) {
	if err == nil {
		return
	}
	logger := d.log
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("guard_abuse_state_persist_failed", "error", err.Error())
}

// Close releases the optional private custody root.
func (d *AbuseDetector) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.root == nil {
		return nil
	}
	err := d.root.Close()
	d.root = nil
	return err
}

func (d *AbuseDetector) loadState() error {
	if d.root == nil {
		return nil
	}
	f, err := privatefs.OpenFile(d.root, abuseStateFile, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return d.persistStateLocked(time.Now().UTC(), true)
		}
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxAbuseStateFileBytes+1))
	_ = f.Close()
	if readErr != nil {
		return readErr
	}
	if len(raw) > maxAbuseStateFileBytes {
		return d.persistStateLocked(time.Now().UTC(), true)
	}
	var st persistedAbuseState
	if json.Unmarshal(raw, &st) != nil {
		return d.persistStateLocked(time.Now().UTC(), true)
	}
	// Never restore a persisted epoch or sequence: every Guard process start
	// mints a fresh monotonic timestamp-based epoch with sequence starting at 1
	// and emits one initial baseline report so stale server findings clear.
	d.currentDay = strings.TrimSpace(st.CurrentDay)
	if st.DaySustainedSeconds > 0 {
		d.daySustainedDur = time.Duration(st.DaySustainedSeconds) * time.Second
	}
	for _, day := range st.QualifiedDays {
		if _, parseErr := time.Parse("2006-01-02", day); parseErr == nil {
			d.qualifiedDays[day] = true
		}
	}
	d.cryptoActive = st.CryptoMiningActive
	d.portScanActive = st.PortScanActive
	d.reportedCryptoActive = st.CryptoMiningActive
	d.reportedPortActive = st.PortScanActive
	return nil
}

func (d *AbuseDetector) persistStateLocked(now time.Time, force bool) error {
	if d.root == nil {
		return nil
	}
	if !force && !d.lastPersistedAt.IsZero() && now.Sub(d.lastPersistedAt) < abuseStatePersistInterval {
		return nil
	}
	days := make([]string, 0, len(d.qualifiedDays))
	for day := range d.qualifiedDays {
		days = append(days, day)
	}
	sort.Strings(days)
	raw, err := json.Marshal(persistedAbuseState{
		Epoch:               d.epoch,
		Sequence:            d.sequence,
		CurrentDay:          d.currentDay,
		DaySustainedSeconds: int64(d.daySustainedDur / time.Second),
		QualifiedDays:       days,
		CryptoMiningActive:  d.cryptoActive,
		PortScanActive:      d.portScanActive,
	})
	if err != nil {
		return err
	}
	if err := privatefs.Replace(d.root, abuseStateFile, raw, 0o600); err != nil {
		return err
	}
	d.lastPersistedAt = now
	return nil
}

// SanitizeProcessComm normalizes a Linux /proc/[pid]/comm value into a bounded,
// lowercase ASCII token without path components, arguments, or control bytes.
func SanitizeProcessComm(raw string) string {
	raw = strings.TrimSpace(strings.TrimRight(raw, "\x00\r\n"))
	if raw == "" {
		return ""
	}
	// Strip any path prefix defensively (comm never carries argv, only basename).
	raw = path.Base(strings.ReplaceAll(raw, "\\", "/"))
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(min(len(raw), maxAbuseCommBytes))
	for i := 0; i < len(raw) && b.Len() < maxAbuseCommBytes; i++ {
		ch := raw[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		}
	}
	clean := b.String()
	if clean == "" {
		return ""
	}
	first := clean[0]
	if !((first >= 'a' && first <= 'z') || (first >= '0' && first <= '9')) {
		return ""
	}
	return clean
}

// Evaluate folds one raw host sample into the sliding-window and multi-day
// state machines and reports whether the resulting evaluation should be sent
// to the control plane.
func (d *AbuseDetector) Evaluate(now time.Time, raw AbuseRawSample) (AbuseEvaluation, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	now = now.UTC()
	eval := AbuseEvaluation{
		Epoch:      d.epoch,
		ObservedAt: now,
		Supported:  raw.Supported,
	}
	if !raw.Supported {
		return eval, false
	}

	prevCryptoActive := d.cryptoActive
	prevPortActive := d.portScanActive
	prevQualified := d.qualifiedDays[now.Format("2006-01-02")]

	eval.CryptoMining = d.evaluateCryptoMiningLocked(now, raw)
	eval.PortScan = d.evaluatePortScanLocked(now, raw)

	transitioned := d.cryptoActive != prevCryptoActive || d.portScanActive != prevPortActive
	if transitioned {
		d.reportDirty = true
	}

	stateChangedForReport := d.cryptoActive != d.reportedCryptoActive || d.portScanActive != d.reportedPortActive
	refreshDue := (d.cryptoActive || d.portScanActive) &&
		(!d.hasReported || now.Sub(d.lastReportedAt) >= d.cfg.ReportRefreshInterval)
	shouldReport := d.initialReportPending || d.reportDirty || stateChangedForReport || refreshDue

	if shouldReport {
		d.sequence++
		eval.Sequence = d.sequence
	}

	nowQualified := d.qualifiedDays[now.Format("2006-01-02")]
	if err := d.persistStateLocked(now, transitioned || nowQualified != prevQualified); err != nil {
		d.warnPersistLocked(err)
	}

	return eval, shouldReport
}

// MarkReported records that eval was accepted by the control plane so
// subsequent identical cycles do not resend until state changes or refresh is
// due.
func (d *AbuseDetector) MarkReported(eval AbuseEvaluation, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.initialReportPending = false
	d.reportedCryptoActive = eval.CryptoMining.Detected
	d.reportedPortActive = eval.PortScan.Detected
	d.hasReported = true
	d.lastReportedAt = at.UTC()
	if d.cryptoActive == eval.CryptoMining.Detected && d.portScanActive == eval.PortScan.Detected {
		d.reportDirty = false
	}
	if err := d.persistStateLocked(at.UTC(), true); err != nil {
		d.warnPersistLocked(err)
	}
}

func (d *AbuseDetector) resetHighCPUStreakLocked() {
	d.highCPUStreakSamples = 0
	d.highCPUStreakDur = 0
	d.highCPULastSeenAt = time.Time{}
	d.highCPUPrevWasHigh = false
}

func (d *AbuseDetector) evaluateCryptoMiningLocked(now time.Time, raw AbuseRawSample) CryptoMiningResult {
	dayKey := now.Format("2006-01-02")
	if d.currentDay != dayKey {
		d.currentDay = dayKey
		d.daySustainedDur = 0
		d.highCPUStreakDur = 0
		d.pruneQualifiedDaysLocked(now)
	}

	cpuPct := clampPercent(raw.CPUPercent)
	if !raw.HasCPU {
		// Unobserved CPU delta (e.g. cold-start first /proc/stat read): never
		// accumulate duration across a missing sample.
		if !d.highCPULastSeenAt.IsZero() && now.Sub(d.highCPULastSeenAt) > d.cfg.MaxSampleStep {
			d.resetHighCPUStreakLocked()
		} else {
			d.highCPUPrevWasHigh = false
		}
	} else if cpuPct >= d.cfg.CPUThresholdPercent {
		consecutive := d.highCPUPrevWasHigh &&
			!d.highCPULastSeenAt.IsZero() &&
			now.After(d.highCPULastSeenAt) &&
			now.Sub(d.highCPULastSeenAt) <= d.cfg.MaxSampleStep
		if consecutive {
			d.highCPUStreakSamples++
			d.highCPUStreakDur += now.Sub(d.highCPULastSeenAt)
		} else {
			d.highCPUStreakSamples = 1
			d.highCPUStreakDur = 0
		}
		d.highCPULastSeenAt = now
		d.highCPUPrevWasHigh = true
		if d.highCPUStreakSamples >= d.cfg.MinConsecutiveSamples && d.highCPUStreakDur > d.daySustainedDur {
			d.daySustainedDur = d.highCPUStreakDur
		}
	} else {
		// Any low-CPU sample resets the active high-CPU streak so intermittent
		// duty-cycle spikes cannot accumulate into a sustained window.
		d.resetHighCPUStreakLocked()
	}

	if d.daySustainedDur >= d.cfg.SustainedCPUWindow {
		d.qualifiedDays[dayKey] = true
	}

	// Match allowlisted miner process names and Stratum / pool connections.
	var curProcs []string
	seenProc := map[string]bool{}
	for _, comm := range raw.ProcessComms {
		clean := SanitizeProcessComm(comm)
		if clean != "" && d.minerSet[clean] && !seenProc[clean] {
			seenProc[clean] = true
			curProcs = append(curProcs, clean)
		}
	}
	var curStratumPorts []int
	seenPort := map[int]bool{}
	stratumConns := 0
	for _, ep := range raw.OutboundEndpoints {
		isStratumPort := d.stratumPorts[ep.Port]
		isPoolIP := ep.Addr.IsValid() && d.poolIPs[ep.Addr.Unmap()]
		if isStratumPort || isPoolIP {
			stratumConns++
			if isStratumPort && !seenPort[int(ep.Port)] {
				seenPort[int(ep.Port)] = true
				curStratumPorts = append(curStratumPorts, int(ep.Port))
			}
		}
	}

	hasIndicator := len(curProcs) > 0 || stratumConns > 0 || raw.StratumRPCDetected
	if hasIndicator {
		if !d.indicatorLastSeenAt.IsZero() && now.Sub(d.indicatorLastSeenAt) > d.cfg.TransientGapTolerance {
			d.indicatorStreakSamples = 0
			d.matchedProcesses = map[string]bool{}
			d.matchedStratumPorts = map[int]bool{}
		}
		d.indicatorStreakSamples++
		d.indicatorLastSeenAt = now
		for _, p := range curProcs {
			if len(d.matchedProcesses) < maxAbuseReportedIndicators {
				d.matchedProcesses[p] = true
			}
		}
		for _, port := range curStratumPorts {
			if len(d.matchedStratumPorts) < maxAbuseReportedIndicators {
				d.matchedStratumPorts[port] = true
			}
		}
		d.lastStratumConns = stratumConns
		d.lastStratumRPC = raw.StratumRPCDetected
	} else if d.indicatorLastSeenAt.IsZero() || now.Sub(d.indicatorLastSeenAt) > d.cfg.TransientGapTolerance {
		d.indicatorStreakSamples = 0
		d.matchedProcesses = map[string]bool{}
		d.matchedStratumPorts = map[int]bool{}
		d.lastStratumConns = 0
		d.lastStratumRPC = false
	}

	consecutiveDays := d.consecutiveQualifiedDaysLocked(now)
	indicatorConfirmed := d.indicatorStreakSamples >= d.cfg.MinConsecutiveSamples
	todayQualified := d.qualifiedDays[dayKey]
	highCPUConfirmed := d.highCPUStreakSamples >= d.cfg.MinConsecutiveSamples

	// §6.1: sustained CPU >= 90% for 4h on 3 consecutive days together with a
	// miner process name, stratum JSON-RPC (mining.subscribe), or known pool
	// connection. Keep active across UTC midnight rollover while high CPU +
	// indicator remain active so alerts do not flap at 00:00 UTC.
	triggered := consecutiveDays >= d.cfg.ConsecutiveDays && indicatorConfirmed && (todayQualified || highCPUConfirmed)
	if triggered {
		d.cryptoActive = true
		d.cryptoClearSince = time.Time{}
	} else if d.cryptoActive {
		if d.cryptoClearSince.IsZero() {
			d.cryptoClearSince = now
		} else if now.Sub(d.cryptoClearSince) >= d.cfg.CryptoClearCooldown {
			d.cryptoActive = false
			d.cryptoClearSince = time.Time{}
		}
	}

	matchedProcs := sortedStringKeys(d.matchedProcesses, maxAbuseReportedIndicators)
	matchedPorts := sortedIntKeys(d.matchedStratumPorts, maxAbuseReportedIndicators)

	reason := ""
	if d.cryptoActive {
		reason = AbuseReasonCryptoMining
	}

	return CryptoMiningResult{
		Detected:              d.cryptoActive,
		ReasonCode:            reason,
		CPUPercent:            cpuPct,
		CPUThresholdPercent:   d.cfg.CPUThresholdPercent,
		SustainedSeconds:      int64(d.daySustainedDur / time.Second),
		RequiredSustainedSecs: int64(d.cfg.SustainedCPUWindow / time.Second),
		ConsecutiveDays:       consecutiveDays,
		RequiredDays:          d.cfg.ConsecutiveDays,
		MatchedProcesses:      matchedProcs,
		MatchedStratumPorts:   matchedPorts,
		StratumConnectionCnt:  d.lastStratumConns,
		StratumRPCDetected:    d.lastStratumRPC,
	}
}

func (d *AbuseDetector) pruneQualifiedDaysLocked(now time.Time) {
	keepAfter := now.UTC().AddDate(0, 0, -(d.cfg.ConsecutiveDays + 4))
	for day := range d.qualifiedDays {
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil || parsed.Before(keepAfter) {
			delete(d.qualifiedDays, day)
		}
	}
}

func (d *AbuseDetector) consecutiveQualifiedDaysLocked(now time.Time) int {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	anchor := today
	if !d.qualifiedDays[anchor.Format("2006-01-02")] {
		yesterday := today.AddDate(0, 0, -1)
		if !d.qualifiedDays[yesterday.Format("2006-01-02")] {
			return 0
		}
		anchor = yesterday
	}
	count := 0
	for cursor := anchor; d.qualifiedDays[cursor.Format("2006-01-02")]; cursor = cursor.AddDate(0, 0, -1) {
		count++
		if count >= 365 {
			break
		}
	}
	return count
}

type destPair struct {
	addr netip.Addr
	port uint16
}

func (d *AbuseDetector) pruneSeenSocketsLocked(now time.Time) {
	ttl := max(2*d.cfg.PortScanWindow, 2*time.Minute)
	cutoff := now.Add(-ttl)
	for k, seenAt := range d.seenSockets {
		if seenAt.Before(cutoff) {
			delete(d.seenSockets, k)
		}
	}
	for k, seenAt := range d.seenLegacyPairs {
		if seenAt.Before(cutoff) {
			delete(d.seenLegacyPairs, k)
		}
	}
}

func (d *AbuseDetector) recordSeenSocketLocked(sk socketKey, now time.Time) {
	if _, exists := d.seenSockets[sk]; exists {
		d.seenSockets[sk] = now
		return
	}
	if len(d.seenSockets) >= maxAbuseSeenSockets {
		for k, seenAt := range d.seenSockets {
			if seenAt.Before(now) {
				delete(d.seenSockets, k)
				if len(d.seenSockets) < maxAbuseSeenSockets/2 {
					break
				}
			}
		}
	}
	if len(d.seenSockets) < maxAbuseSeenSockets {
		d.seenSockets[sk] = now
	}
}

func (d *AbuseDetector) recordSeenLegacyLocked(lk legacySocketKey, now time.Time) {
	if _, exists := d.seenLegacyPairs[lk]; exists {
		d.seenLegacyPairs[lk] = now
		return
	}
	if len(d.seenLegacyPairs) >= maxAbuseSeenSockets {
		for k, seenAt := range d.seenLegacyPairs {
			if seenAt.Before(now) {
				delete(d.seenLegacyPairs, k)
				if len(d.seenLegacyPairs) < maxAbuseSeenSockets/2 {
					break
				}
			}
		}
	}
	if len(d.seenLegacyPairs) < maxAbuseSeenSockets {
		d.seenLegacyPairs[lk] = now
	}
}

func (d *AbuseDetector) evaluatePortScanLocked(now time.Time, raw AbuseRawSample) PortScanResult {
	cutoff := now.Add(-d.cfg.PortScanWindow)
	kept := d.portScanHistory[:0]
	for _, snap := range d.portScanHistory {
		if !snap.at.Before(cutoff) {
			kept = append(kept, snap)
		}
	}
	d.portScanHistory = kept
	d.pruneSeenSocketsLocked(now)

	isBaseline := !d.hasSocketBaseline
	d.hasSocketBaseline = true

	var newEndpoints []OutboundEndpoint
	for _, ep := range raw.OutboundEndpoints {
		if !ep.Addr.IsValid() || ep.Port == 0 || isPrivateOrLocalDest(ep.Addr) {
			continue
		}
		addr := ep.Addr.Unmap()
		ep.Addr = addr
		if ep.SYNSent {
			if ep.Inode > 0 {
				d.recordSeenSocketLocked(socketKey{netNS: ep.NetNS, inode: ep.Inode}, now)
			} else {
				d.recordSeenLegacyLocked(legacySocketKey{netNS: ep.NetNS, addr: addr, port: ep.Port}, now)
			}
			if len(newEndpoints) < maxAbuseAggregatedPairs {
				newEndpoints = append(newEndpoints, ep)
			}
			continue
		}
		// ESTABLISHED sockets count toward the 1-minute port-scan window only
		// when their (netns, inode) is newly observed after the cold-start
		// baseline snapshot, so steady-state long-lived connections never
		// trigger port-scan false positives.
		var alreadySeen bool
		if ep.Inode > 0 {
			sk := socketKey{netNS: ep.NetNS, inode: ep.Inode}
			_, alreadySeen = d.seenSockets[sk]
			d.recordSeenSocketLocked(sk, now)
		} else {
			lk := legacySocketKey{netNS: ep.NetNS, addr: addr, port: ep.Port}
			_, alreadySeen = d.seenLegacyPairs[lk]
			d.recordSeenLegacyLocked(lk, now)
		}
		if !isBaseline && !alreadySeen && len(newEndpoints) < maxAbuseAggregatedPairs {
			newEndpoints = append(newEndpoints, ep)
		}
	}

	d.portScanHistory = append(d.portScanHistory, portScanSnapshot{
		at:        now,
		endpoints: newEndpoints,
		synSent:   max(raw.OutboundSYNSent, 0),
	})
	if len(d.portScanHistory) > maxAbuseHistorySnapshots {
		d.portScanHistory = d.portScanHistory[len(d.portScanHistory)-maxAbuseHistorySnapshots:]
	}

	if raw.OutboundSYNSent > d.cfg.MaxOutboundSYNSent {
		d.highSYNSentSamples++
	} else {
		d.highSYNSentSamples = 0
	}

	destPairs := make(map[destPair]struct{})
	hostsByPort := make(map[uint16]map[netip.Addr]struct{})
	maxSYNSent := 0
	for _, snap := range d.portScanHistory {
		if snap.synSent > maxSYNSent {
			maxSYNSent = snap.synSent
		}
		for _, ep := range snap.endpoints {
			if !ep.Addr.IsValid() || ep.Port == 0 {
				continue
			}
			addr := ep.Addr.Unmap()
			if len(destPairs) < maxAbuseAggregatedPairs {
				destPairs[destPair{addr: addr, port: ep.Port}] = struct{}{}
			}
			hosts := hostsByPort[ep.Port]
			if hosts == nil {
				if len(hostsByPort) >= maxAbuseAggregatedPairs {
					continue
				}
				hosts = make(map[netip.Addr]struct{})
				hostsByPort[ep.Port] = hosts
			}
			if len(hosts) < maxAbuseHostsPerPort {
				hosts[addr] = struct{}{}
			}
		}
	}

	maxHostsSinglePort := 0
	topScannedPort := 0
	for port, hosts := range hostsByPort {
		n := len(hosts)
		if n > maxHostsSinglePort || (n == maxHostsSinglePort && n > 0 && int(port) < topScannedPort) {
			maxHostsSinglePort = n
			topScannedPort = int(port)
		}
	}
	distinctPairs := len(destPairs)

	reason := ""
	switch {
	case distinctPairs > d.cfg.MaxDistinctDestPortPairsPerMinute:
		reason = AbuseReasonPortScanDestPairs
	case maxHostsSinglePort > d.cfg.MaxDistinctHostsSinglePortPerMinute:
		reason = AbuseReasonPortScanHostFanout
	case d.highSYNSentSamples >= d.cfg.PortScanMinSYNSamples:
		reason = AbuseReasonPortScanSYNSentBurst
	}

	if reason != "" {
		d.portScanActive = true
		d.portScanReason = reason
		d.portScanClearSince = time.Time{}
	} else if d.portScanActive {
		if d.portScanClearSince.IsZero() {
			d.portScanClearSince = now
		} else if now.Sub(d.portScanClearSince) >= d.cfg.PortScanClearCooldown {
			d.portScanActive = false
			d.portScanReason = ""
			d.portScanClearSince = time.Time{}
		}
	}

	return PortScanResult{
		Detected:                 d.portScanActive,
		ReasonCode:               d.portScanReason,
		WindowSeconds:            int64(d.cfg.PortScanWindow / time.Second),
		DistinctDestPortPairs:    distinctPairs,
		DestPortPairsThreshold:   d.cfg.MaxDistinctDestPortPairsPerMinute,
		MaxHostsSinglePort:       maxHostsSinglePort,
		HostsSinglePortThreshold: d.cfg.MaxDistinctHostsSinglePortPerMinute,
		TopScannedPort:           topScannedPort,
		OutboundSYNSent:          maxSYNSent,
		SYNSentThreshold:         d.cfg.MaxOutboundSYNSent,
	}
}

func clampPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*10) / 10
}

func sortedStringKeys(set map[string]bool, limit int) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func sortedIntKeys(set map[int]bool, limit int) []int {
	if len(set) == 0 {
		return nil
	}
	out := make([]int, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Ints(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// AbuseReporter delivers one abuse evaluation to the control plane.
type AbuseReporter func(ctx context.Context, eval AbuseEvaluation) error

// AbuseMonitorConfig wires an AbuseMonitor loop on the Guard.
type AbuseMonitorConfig struct {
	Detector *AbuseDetector
	Probe    AbuseProbe
	Report   AbuseReporter
	Interval time.Duration
	Logger   *slog.Logger
	Now      func() time.Time
}

// AbuseMonitor samples host abuse indicators on a bounded interval and reports
// state transitions and active refreshes to the control plane.
type AbuseMonitor struct {
	cfg      AbuseMonitorConfig
	log      *slog.Logger
	failures int
	retryAt  time.Time
}

// NewAbuseMonitor validates cfg and creates an AbuseMonitor.
func NewAbuseMonitor(cfg AbuseMonitorConfig) (*AbuseMonitor, error) {
	if cfg.Detector == nil || cfg.Report == nil {
		return nil, errors.New("guardtelemetry: an abuse monitor needs a detector and a reporter")
	}
	if cfg.Probe == nil {
		cfg.Probe = NewHostAbuseProbe()
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultAbuseInterval
	}
	if cfg.Interval < minAbuseInterval {
		cfg.Interval = minAbuseInterval
	}
	if cfg.Interval > maxAbuseInterval {
		cfg.Interval = maxAbuseInterval
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	} else {
		cfg.Detector.SetLogger(logger)
	}
	return &AbuseMonitor{cfg: cfg, log: logger.With("component", "guard-abuse")}, nil
}

// Step runs one probe-evaluate-report cycle.
func (m *AbuseMonitor) Step(ctx context.Context) (AbuseEvaluation, bool, error) {
	raw, err := m.cfg.Probe.Sample(ctx)
	if err != nil {
		return AbuseEvaluation{}, false, err
	}
	now := m.cfg.Now().UTC()
	eval, shouldReport := m.cfg.Detector.Evaluate(now, raw)
	if !shouldReport {
		return eval, false, nil
	}
	if !m.retryAt.IsZero() && now.Before(m.retryAt) {
		return eval, false, nil
	}
	if err := m.cfg.Report(ctx, eval); err != nil {
		m.failures++
		backoff := min(time.Duration(m.failures)*m.cfg.Interval, abuseReportMaxBackoff)
		m.retryAt = now.Add(backoff)
		return eval, false, err
	}
	m.failures = 0
	m.retryAt = time.Time{}
	m.cfg.Detector.MarkReported(eval, now)
	return eval, true, nil
}

// Run executes Step on the configured interval until ctx is canceled.
func (m *AbuseMonitor) Run(ctx context.Context) {
	ticker := time.NewTicker(m.cfg.Interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if _, _, err := m.Step(ctx); err != nil {
			m.log.Warn("guard_abuse_step_failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
