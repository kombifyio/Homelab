package guardtelemetry

import (
	"context"
	"log/slog"
	"net/netip"
	"os"
	"sync"
	"time"
)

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
