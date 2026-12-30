package guardtelemetry

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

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
