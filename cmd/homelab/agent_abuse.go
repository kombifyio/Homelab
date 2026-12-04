package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/guardtelemetry"
)

const (
	guardAbuseAgentEnv         = "HOMELAB_GUARD_ABUSE_DETECTION_ENABLED"
	guardAbuseIntervalEnv      = "HOMELAB_GUARD_ABUSE_INTERVAL"
	guardAbuseCPUThresholdEnv  = "HOMELAB_GUARD_ABUSE_CPU_THRESHOLD_PERCENT"
	guardAbuseSustainedEnv     = "HOMELAB_GUARD_ABUSE_SUSTAINED_WINDOW"
	guardAbuseConsecutiveEnv   = "HOMELAB_GUARD_ABUSE_CONSECUTIVE_DAYS"
	guardAbusePortScanPairsEnv = "HOMELAB_GUARD_ABUSE_PORT_SCAN_DEST_PAIRS"
	guardAbusePortScanHostsEnv = "HOMELAB_GUARD_ABUSE_PORT_SCAN_HOSTS_PER_PORT"
	guardAbusePortScanSYNEnv   = "HOMELAB_GUARD_ABUSE_PORT_SCAN_SYN_SENT"
)

// startGuardAbuse runs the Guard-side §6.1 abuse detector (crypto-mining and
// outbound port-scan / attack traffic) and reports state transitions over the
// Guard's authenticated posture channel. It defaults to ON only for Managed
// VPS Guards (enrolled with a Kombify VM lease) and OFF for self-hosted
// homelabs unless explicitly opted in via HOMELAB_GUARD_ABUSE_DETECTION_ENABLED.
func startGuardAbuse(ctx context.Context, custodyRoot *os.Root, enrollment agentEnrollment, identity guardIdentityRuntime, execution guardExecution, log *slog.Logger) {
	if !guardAbuseEnabled(enrollment) {
		return
	}
	url := derivedAgentControlURL(enrollment.HeartbeatURL, "posture")
	if url == "" {
		return
	}
	cfg := guardAbuseConfig()
	var detector *guardtelemetry.AbuseDetector
	if custodyRoot != nil {
		var err error
		detector, err = guardtelemetry.OpenAbuseDetectorRoot(custodyRoot, "abuse-detector", cfg)
		if err != nil {
			log.Warn("guard_abuse_custody_fallback", "error", err.Error())
		}
	}
	if detector == nil {
		detector = guardtelemetry.NewAbuseDetector(cfg)
	}
	detector.SetLogger(log)
	reporter := abusePostureReporter{
		url:    url,
		client: identity.httpClient(30 * time.Second),
		token:  enrollment.AgentToken,
		tenant: enrollment.TenantID,
		signed: execution.signedUpdates,
	}
	interval := durationEnv(guardAbuseIntervalEnv, guardtelemetry.DefaultAbuseInterval)
	monitor, err := guardtelemetry.NewAbuseMonitor(guardtelemetry.AbuseMonitorConfig{
		Detector: detector,
		Probe:    guardtelemetry.NewHostAbuseProbe(),
		Report:   reporter.Report,
		Interval: interval,
		Logger:   log,
	})
	if err != nil {
		_ = detector.Close()
		log.Warn("guard_abuse_disabled", "reason", err.Error())
		return
	}
	go func() {
		defer func() { _ = detector.Close() }()
		monitor.Run(ctx)
	}()
	log.Info("guard_abuse_monitor_started", "interval", interval.String())
}

func guardAbuseEnabled(enrollment agentEnrollment) bool {
	return envBoolDefault(guardAbuseAgentEnv, isManagedVPSGuard(enrollment))
}

func isManagedVPSGuard(enrollment agentEnrollment) bool {
	if strings.EqualFold(strings.TrimSpace(enrollment.GuardRole), "substrate") {
		return false
	}
	return strings.TrimSpace(firstCLIValue(
		enrollment.LeaseID,
		enrollment.ChannelBootstrap.LeaseID,
		os.Getenv("HOMELAB_LEASE_ID"),
	)) != ""
}

func guardAbuseConfig() guardtelemetry.AbuseConfig {
	cfg := guardtelemetry.DefaultAbuseConfig()
	cfg.CPUThresholdPercent = floatEnv(guardAbuseCPUThresholdEnv, cfg.CPUThresholdPercent)
	cfg.SustainedCPUWindow = durationEnv(guardAbuseSustainedEnv, cfg.SustainedCPUWindow)
	cfg.ConsecutiveDays = intEnvPositive(guardAbuseConsecutiveEnv, cfg.ConsecutiveDays)
	cfg.MaxDistinctDestPortPairsPerMinute = intEnvPositive(guardAbusePortScanPairsEnv, cfg.MaxDistinctDestPortPairsPerMinute)
	cfg.MaxDistinctHostsSinglePortPerMinute = intEnvPositive(guardAbusePortScanHostsEnv, cfg.MaxDistinctHostsSinglePortPerMinute)
	cfg.MaxOutboundSYNSent = intEnvPositive(guardAbusePortScanSYNEnv, cfg.MaxOutboundSYNSent)
	return cfg.Normalize()
}

func intEnvPositive(name string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// abusePostureReporter sends one Guard abuse evaluation over the authenticated
// posture endpoint without interfering with security or backup cursors.
type abusePostureReporter struct {
	url    string
	client *http.Client
	token  string
	tenant string
	signed func() bool
}

func (r abusePostureReporter) Report(ctx context.Context, eval guardtelemetry.AbuseEvaluation) error {
	abuse := &guardposture.AbuseReport{
		SchemaVersion: guardposture.AbuseReportSchema,
		SourceEpoch:   eval.Epoch,
		Sequence:      eval.Sequence,
		ObservedAt:    eval.ObservedAt,
		CryptoMining: &guardposture.CryptoMiningObservation{
			Detected:              eval.CryptoMining.Detected,
			ReasonCode:            eval.CryptoMining.ReasonCode,
			CPUPercent:            eval.CryptoMining.CPUPercent,
			CPUThresholdPercent:   eval.CryptoMining.CPUThresholdPercent,
			SustainedSeconds:      eval.CryptoMining.SustainedSeconds,
			RequiredSustainedSecs: eval.CryptoMining.RequiredSustainedSecs,
			ConsecutiveDays:       eval.CryptoMining.ConsecutiveDays,
			RequiredDays:          eval.CryptoMining.RequiredDays,
			MatchedProcesses:      eval.CryptoMining.MatchedProcesses,
			MatchedStratumPorts:   eval.CryptoMining.MatchedStratumPorts,
			StratumConnectionCnt:  eval.CryptoMining.StratumConnectionCnt,
			StratumRPCDetected:    eval.CryptoMining.StratumRPCDetected,
		},
		PortScan: &guardposture.PortScanObservation{
			Detected:                 eval.PortScan.Detected,
			ReasonCode:               eval.PortScan.ReasonCode,
			WindowSeconds:            eval.PortScan.WindowSeconds,
			DistinctDestPortPairs:    eval.PortScan.DistinctDestPortPairs,
			DestPortPairsThreshold:   eval.PortScan.DestPortPairsThreshold,
			MaxHostsSinglePort:       eval.PortScan.MaxHostsSinglePort,
			HostsSinglePortThreshold: eval.PortScan.HostsSinglePortThreshold,
			TopScannedPort:           eval.PortScan.TopScannedPort,
			OutboundSYNSent:          eval.PortScan.OutboundSYNSent,
			SYNSentThreshold:         eval.PortScan.SYNSentThreshold,
		},
	}
	report := guardposture.Report{
		SchemaVersion: guardposture.ReportSchema,
		SourceEpoch:   eval.Epoch,
		Sequence:      eval.Sequence,
		ObservedAt:    eval.ObservedAt,
		GuardVersion:  version,
		GuardSigned:   r.signed != nil && r.signed(),
		Abuse:         abuse,
	}
	body, err := json.Marshal(report)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if token := strings.TrimSpace(r.token); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if tenant := strings.TrimSpace(r.tenant); tenant != "" {
		request.Header.Set("X-Kombify-Tenant-ID", tenant)
	}
	response, err := r.client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 16<<10))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("the control plane refused the abuse report (HTTP %d)", response.StatusCode)
	}
	return nil
}
