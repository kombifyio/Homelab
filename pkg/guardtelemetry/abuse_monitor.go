package guardtelemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"
)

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
