package guardposture

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// AbuseReportSchema is the wire version of one Guard abuse-detection report
// (Managed VPS §6.1: crypto-mining and port-scan / outbound attack traffic).
const AbuseReportSchema = "kombify.guard-abuse/v1"

// Finding keys for §6.1 Managed VPS abuse guardrails. They live under
// ScopeSecurity with the disjoint "abuse:" prefix so they satisfy the existing
// guard_posture_findings scope constraint without colliding with "control:*"
// security baseline findings.
const (
	FindingKeyCryptoMining = "abuse:crypto_mining"
	FindingKeyPortScan     = "abuse:port_scan"
)

// Abuse finding states.
const (
	AbuseStateClear    = "clear"
	AbuseStateDetected = "detected"
)

// Bounded abuse reason codes.
const (
	AbuseReasonCryptoMining         = "crypto_mining_detected"
	AbuseReasonPortScanDestPairs    = "port_scan_dest_port_pairs"
	AbuseReasonPortScanHostFanout   = "port_scan_host_fanout"
	AbuseReasonPortScanSYNSentBurst = "port_scan_syn_sent_burst"
)

const (
	maxAbuseReportAge    = 24 * time.Hour
	maxAbuseIndicators   = 16
	maxAbuseWindowSecs   = 3600
	maxAbuseProcessBytes = 32
)

var abuseProcessToken = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// AbuseReport is one bounded abuse-detection observation from a Guard.
//
// Privacy and custody hygiene: reports carry only structured counts, matched
// allowlisted miner indicator tokens, and matched well-known Stratum port
// numbers. They never carry customer payloads, command-line arguments,
// environment variables, arbitrary process names, or destination IP addresses.
type AbuseReport struct {
	SchemaVersion string    `json:"schema_version"`
	SourceEpoch   string    `json:"source_epoch"`
	Sequence      int64     `json:"sequence"`
	ObservedAt    time.Time `json:"observed_at"`

	CryptoMining *CryptoMiningObservation `json:"crypto_mining,omitempty"`
	PortScan     *PortScanObservation     `json:"port_scan,omitempty"`
}

// CryptoMiningObservation is the Guard's §6.1 crypto-mining evaluation snapshot.
type CryptoMiningObservation struct {
	Detected              bool     `json:"detected"`
	ReasonCode            string   `json:"reason_code,omitempty"`
	CPUPercent            float64  `json:"cpu_percent"`
	CPUThresholdPercent   float64  `json:"cpu_threshold_percent"`
	SustainedSeconds      int64    `json:"sustained_seconds"`
	RequiredSustainedSecs int64    `json:"required_sustained_seconds"`
	ConsecutiveDays       int      `json:"consecutive_days"`
	RequiredDays          int      `json:"required_days"`
	MatchedProcesses      []string `json:"matched_processes,omitempty"`
	MatchedStratumPorts   []int    `json:"matched_stratum_ports,omitempty"`
	StratumConnectionCnt  int      `json:"stratum_connection_count,omitempty"`
	StratumRPCDetected    bool     `json:"stratum_rpc_detected,omitempty"`
}

// PortScanObservation is the Guard's §6.1 outbound port-scan and attack-traffic
// evaluation snapshot.
type PortScanObservation struct {
	Detected                 bool   `json:"detected"`
	ReasonCode               string `json:"reason_code,omitempty"`
	WindowSeconds            int64  `json:"window_seconds"`
	DistinctDestPortPairs    int    `json:"distinct_dest_port_pairs"`
	DestPortPairsThreshold   int    `json:"dest_port_pairs_threshold"`
	MaxHostsSinglePort       int    `json:"max_hosts_single_port"`
	HostsSinglePortThreshold int    `json:"hosts_single_port_threshold"`
	TopScannedPort           int    `json:"top_scanned_port,omitempty"`
	OutboundSYNSent          int    `json:"outbound_syn_sent"`
	SYNSentThreshold         int    `json:"syn_sent_threshold"`
}

// Validate checks the schema, bounds, and privacy hygiene of an abuse report.
func (r *AbuseReport) Validate(now time.Time) error {
	if r == nil {
		return fmt.Errorf("missing abuse report")
	}
	if r.SchemaVersion != AbuseReportSchema {
		return fmt.Errorf("schema %q is not %s", r.SchemaVersion, AbuseReportSchema)
	}
	r.SourceEpoch = strings.TrimSpace(r.SourceEpoch)
	if r.SourceEpoch == "" || len(r.SourceEpoch) > 64 || r.Sequence < 0 {
		return fmt.Errorf("source epoch or sequence is invalid")
	}
	if r.ObservedAt.IsZero() || r.ObservedAt.After(now.Add(maxClockSkew)) || now.Sub(r.ObservedAt) > maxAbuseReportAge {
		return fmt.Errorf("observation time is missing, stale, or in the future")
	}
	if r.CryptoMining == nil && r.PortScan == nil {
		return fmt.Errorf("abuse report carries no observations")
	}
	if r.CryptoMining != nil {
		if err := r.CryptoMining.validate(); err != nil {
			return fmt.Errorf("crypto_mining: %w", err)
		}
	}
	if r.PortScan != nil {
		if err := r.PortScan.validate(); err != nil {
			return fmt.Errorf("port_scan: %w", err)
		}
	}
	return nil
}

func (c *CryptoMiningObservation) validate() error {
	if c.ReasonCode != "" && !reasonToken.MatchString(c.ReasonCode) {
		return fmt.Errorf("reason_code is not a bounded token")
	}
	if math.IsNaN(c.CPUPercent) || math.IsInf(c.CPUPercent, 0) || c.CPUPercent < 0 || c.CPUPercent > 100 {
		return fmt.Errorf("cpu_percent out of bounds")
	}
	if math.IsNaN(c.CPUThresholdPercent) || math.IsInf(c.CPUThresholdPercent, 0) || c.CPUThresholdPercent < 0 || c.CPUThresholdPercent > 100 {
		return fmt.Errorf("cpu_threshold_percent out of bounds")
	}
	if c.SustainedSeconds < 0 || c.RequiredSustainedSecs < 0 || c.ConsecutiveDays < 0 || c.RequiredDays < 0 || c.StratumConnectionCnt < 0 {
		return fmt.Errorf("negative counter")
	}
	if len(c.MatchedProcesses) > maxAbuseIndicators {
		return fmt.Errorf("too many matched processes")
	}
	for i, name := range c.MatchedProcesses {
		clean := strings.ToLower(strings.TrimSpace(name))
		if len(clean) == 0 || len(clean) > maxAbuseProcessBytes || !abuseProcessToken.MatchString(clean) {
			return fmt.Errorf("matched process token is invalid")
		}
		c.MatchedProcesses[i] = clean
	}
	if len(c.MatchedStratumPorts) > maxAbuseIndicators {
		return fmt.Errorf("too many matched stratum ports")
	}
	for _, port := range c.MatchedStratumPorts {
		if port < 1 || port > 65535 {
			return fmt.Errorf("stratum port %d out of bounds", port)
		}
	}
	return nil
}

func (p *PortScanObservation) validate() error {
	if p.ReasonCode != "" && !reasonToken.MatchString(p.ReasonCode) {
		return fmt.Errorf("reason_code is not a bounded token")
	}
	if p.WindowSeconds < 0 || p.WindowSeconds > maxAbuseWindowSecs {
		return fmt.Errorf("window_seconds out of bounds")
	}
	if p.DistinctDestPortPairs < 0 || p.DestPortPairsThreshold < 0 ||
		p.MaxHostsSinglePort < 0 || p.HostsSinglePortThreshold < 0 ||
		p.OutboundSYNSent < 0 || p.SYNSentThreshold < 0 {
		return fmt.Errorf("negative counter")
	}
	if p.TopScannedPort < 0 || p.TopScannedPort > 65535 {
		return fmt.Errorf("top_scanned_port out of bounds")
	}
	return nil
}

// AbuseReconciliation derives the abuse findings of one accepted AbuseReport.
// It uses ScopeSecurity with disjoint "abuse:*" keys so findings persist in
// guard_posture_findings and trigger transactional alerts without touching
// StackKits "control:*" findings.
func AbuseReconciliation(report *AbuseReport) Reconciliation {
	r := newReconciliation(ScopeSecurity)
	if report == nil {
		return r
	}
	if obs := report.CryptoMining; obs != nil {
		if obs.Detected {
			r.Desired[FindingKeyCryptoMining] = Desired{
				Key:        FindingKeyCryptoMining,
				Severity:   "critical",
				State:      AbuseStateDetected,
				Expected:   clip(formatCryptoMiningExpected(obs)),
				Observed:   clip(formatCryptoMiningObserved(obs)),
				ReasonCode: firstNonEmpty(boundedToken(obs.ReasonCode), AbuseReasonCryptoMining),
				Capability: RemediationManual,
			}
		} else {
			r.Clear[FindingKeyCryptoMining] = true
		}
	}
	if obs := report.PortScan; obs != nil {
		if obs.Detected {
			r.Desired[FindingKeyPortScan] = Desired{
				Key:        FindingKeyPortScan,
				Severity:   "critical",
				State:      AbuseStateDetected,
				Expected:   clip(formatPortScanExpected(obs)),
				Observed:   clip(formatPortScanObserved(obs)),
				ReasonCode: firstNonEmpty(boundedToken(obs.ReasonCode), defaultPortScanReason(obs)),
				Capability: RemediationManual,
			}
		} else {
			r.Clear[FindingKeyPortScan] = true
		}
	}
	return r
}

func formatCryptoMiningExpected(obs *CryptoMiningObservation) string {
	threshold := obs.CPUThresholdPercent
	if threshold <= 0 {
		threshold = 90
	}
	reqSecs := obs.RequiredSustainedSecs
	if reqSecs <= 0 {
		reqSecs = int64((4 * time.Hour) / time.Second)
	}
	reqDays := obs.RequiredDays
	if reqDays <= 0 {
		reqDays = 3
	}
	return fmt.Sprintf("CPU below %.0f%% without miner or stratum indicators (sustained %ds across %d consecutive days)", threshold, reqSecs, reqDays)
}

func formatCryptoMiningObserved(obs *CryptoMiningObservation) string {
	parts := []string{
		fmt.Sprintf("cpu=%.1f%%", obs.CPUPercent),
		fmt.Sprintf("sustained_s=%d", obs.SustainedSeconds),
		fmt.Sprintf("consecutive_days=%d", obs.ConsecutiveDays),
	}
	if len(obs.MatchedProcesses) > 0 {
		parts = append(parts, "processes="+strings.Join(obs.MatchedProcesses, ","))
	}
	if len(obs.MatchedStratumPorts) > 0 {
		ports := make([]string, 0, len(obs.MatchedStratumPorts))
		for _, p := range obs.MatchedStratumPorts {
			ports = append(ports, strconv.Itoa(p))
		}
		parts = append(parts, "stratum_ports="+strings.Join(ports, ","))
	}
	if obs.StratumConnectionCnt > 0 {
		parts = append(parts, fmt.Sprintf("stratum_conns=%d", obs.StratumConnectionCnt))
	}
	if obs.StratumRPCDetected {
		parts = append(parts, "stratum_rpc=true")
	}
	parts = append(parts, "recommended_action=stop_workload_and_suspend_server")
	return strings.Join(parts, " ")
}

func formatPortScanExpected(obs *PortScanObservation) string {
	pairsLimit := obs.DestPortPairsThreshold
	if pairsLimit <= 0 {
		pairsLimit = 200
	}
	hostsLimit := obs.HostsSinglePortThreshold
	if hostsLimit <= 0 {
		hostsLimit = 50
	}
	synLimit := obs.SYNSentThreshold
	if synLimit <= 0 {
		synLimit = 50
	}
	return fmt.Sprintf("at most %d distinct destination port pairs/min, %d hosts on one port/min, and %d outbound SYN_SENT sockets", pairsLimit, hostsLimit, synLimit)
}

func formatPortScanObserved(obs *PortScanObservation) string {
	windowSecs := obs.WindowSeconds
	if windowSecs <= 0 {
		windowSecs = 60
	}
	parts := []string{
		fmt.Sprintf("window_s=%d", windowSecs),
		fmt.Sprintf("distinct_dest_port_pairs=%d", obs.DistinctDestPortPairs),
		fmt.Sprintf("max_hosts_single_port=%d", obs.MaxHostsSinglePort),
	}
	if obs.TopScannedPort > 0 {
		parts = append(parts, fmt.Sprintf("top_port=%d", obs.TopScannedPort))
	}
	parts = append(parts, fmt.Sprintf("outbound_syn_sent=%d", obs.OutboundSYNSent))
	parts = append(parts, "recommended_action=quarantine_outbound_keep_management")
	return strings.Join(parts, " ")
}

func defaultPortScanReason(obs *PortScanObservation) string {
	if obs.DestPortPairsThreshold > 0 && obs.DistinctDestPortPairs > obs.DestPortPairsThreshold {
		return AbuseReasonPortScanDestPairs
	}
	if obs.HostsSinglePortThreshold > 0 && obs.MaxHostsSinglePort > obs.HostsSinglePortThreshold {
		return AbuseReasonPortScanHostFanout
	}
	if obs.SYNSentThreshold > 0 && obs.OutboundSYNSent > obs.SYNSentThreshold {
		return AbuseReasonPortScanSYNSentBurst
	}
	return AbuseReasonPortScanDestPairs
}
