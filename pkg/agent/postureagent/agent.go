// Package postureagent is the Guard side of kombify Guard posture. On a fixed
// cadence it observes the host through the privileged executor's read-only
// StackKits operations (the host security baseline and the backup repository),
// reports what it saw to the control plane over the Guard's authenticated
// channel, and answers the control plane's request for an immediate observation.
//
// It sends what StackKits produced and nothing it judged itself: the control
// plane reads the evidence, recomputes the verdict and keeps the time. A
// StackKits release without the command is reported as unsupported, which the
// control plane shows as unknown, never as secure.
//
// With a LocalConfig it also holds the owner's signed local repair grant from
// the latest answer, and when an observation cannot reach the control plane it
// may repair drifted safe controls on its own under that grant (Guard G07):
// for at most the offline lifetime after the grant's issue, on a clock it
// still trusts, within the persisted bounds, and reported as evidence once the
// control plane is reachable again. Without a current grant it only observes.
package postureagent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// DefaultInterval is the routine observation cadence until the control
	// plane says otherwise.
	DefaultInterval = 15 * time.Minute
	// DefaultCheckIn is how often the Guard asks whether a fresh observation was
	// requested. A check-in carries no observation and costs one small request.
	DefaultCheckIn = time.Minute

	minInterval  = 5 * time.Minute
	maxInterval  = 6 * time.Hour
	errorBackoff = 5 * time.Minute
	responseMax  = 16 << 10

	hostSecurityCommand = "stackkit host security verify"
	backupStatusCommand = "stackkit backup status"
	driveStatusCommand  = "stackkit drive status"
	connectorCommand    = "stackkit connector status"
	commandResultSchema = "stackkit.command-result/v1"
)

// Observer is the executor's read-only observation surface.
type Observer interface {
	HostSecurityVerify(ctx context.Context) (guardexec.Observation, error)
	BackupStatus(ctx context.Context, params guardexec.BackupStatusParams) (guardexec.Observation, error)
	ConnectorStatus(ctx context.Context) (guardexec.Observation, error)
}

// Config configures an Agent.
type Config struct {
	// URL is the control plane's posture endpoint for this worker.
	URL string
	// HTTPClient carries the Guard's key-bound transport, or plain HTTPS for a
	// Guard still on the bearer credential.
	HTTPClient *http.Client
	// AgentToken and TenantID authenticate a bearer Guard; a key-bound transport
	// replaces the header.
	AgentToken string
	TenantID   string
	Observer   Observer
	// Version is the running Guard's version; Signed reports whether its update
	// path admits only signed releases.
	Version string
	Signed  func() bool
	// Local enables bounded repair under a local policy; nil is observe-only.
	Local *LocalConfig
	// Interval and CheckIn override the cadences. Tests only.
	Interval, CheckIn time.Duration
	Logger            *slog.Logger
	Now               func() time.Time
}

// Agent runs the observation loop.
type Agent struct {
	cfg      Config
	log      *slog.Logger
	epoch    string
	sequence int64

	// held is the local repair grant of the latest online answer, in memory
	// only; highestGeneration is the newest credential generation a grant
	// named. lastSecurity is the latest host security observation.
	held              *guardbinding.HeldLocalGrant
	highestGeneration int64
	lastSecurity      *guardposture.SecurityReport
}

// New validates the configuration.
func New(cfg Config) (*Agent, error) {
	if strings.TrimSpace(cfg.URL) == "" || cfg.HTTPClient == nil || cfg.Observer == nil {
		return nil, errors.New("kombify Guard posture needs the control plane URL, a client and an observer")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.CheckIn <= 0 {
		cfg.CheckIn = DefaultCheckIn
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if local := cfg.Local; local != nil {
		if local.Repairer == nil || local.Ledger == nil {
			return nil, errors.New("kombify Guard local repair needs a repairer and a ledger")
		}
		if local.Monotonic == nil {
			anchor := time.Now()
			local.Monotonic = func() time.Duration { return time.Since(anchor) }
		}
	}
	random := make([]byte, 12)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	return &Agent{cfg: cfg, log: logger.With("component", "guard-posture"), epoch: hex.EncodeToString(random)}, nil
}

// Run observes until the context ends. The first observation is immediate.
func (a *Agent) Run(ctx context.Context) {
	interval := a.cfg.Interval
	var lastObserved, lastBackup time.Time
	failures := 0
	requested := true
	// look asks the executor to read the backup itself: once after the start and
	// once for each request. A routine report is content with the last healthy
	// answer, which the executor gives again only while the home did not change.
	look := true
	// requestID is the token of the request the next observation answers. It is
	// learned from a directive, so the observation that carries it always starts
	// after the Guard heard of the request; one already in flight when the
	// request arrived finishes without it and the answer to that report is what
	// brings the token here.
	requestID := ""
	for ctx.Err() == nil {
		now := a.cfg.Now()
		var directive *guardposture.Directive
		var err error
		observed := false
		if requested || lastObserved.IsZero() || now.Sub(lastObserved) >= interval {
			withBackup := requested || lastBackup.IsZero() || now.Sub(lastBackup) >= 2*interval
			directive, err = a.report(ctx, withBackup, look, requestID)
			observed = true
			if withBackup {
				look = false
			}
			if err == nil {
				lastObserved = now
				if withBackup {
					lastBackup = now
				}
			}
		} else {
			directive, err = a.send(ctx, guardposture.Report{CheckIn: true})
		}
		wait := a.cfg.CheckIn
		var refused *statusError
		if err != nil && observed && (!errors.As(err, &refused) || refused.status >= 500) {
			// The control plane could not be reached with this observation:
			// repair under the held local policy, if it still admits anything.
			// An answer that refused the Guard is no outage.
			a.localRepair(ctx, a.lastSecurity)
		}
		if err == nil {
			a.receiveGrant(directive.LocalPolicy)
			a.deliverLocal(ctx)
		}
		if err != nil {
			failures++
			wait = backoff(failures, a.cfg.CheckIn)
			a.log.Warn("guard_posture_exchange_failed", "error", err.Error(), "retry_in", wait.String())
		} else {
			failures = 0
			requested = directive.VerifyRequested
			requestID = ""
			if requested {
				look, requestID = true, directive.VerifyRequestID
			}
			if seconds := time.Duration(directive.VerifyIntervalSeconds) * time.Second; seconds > 0 {
				interval = min(max(seconds, minInterval), maxInterval)
			}
			if requested {
				wait = 0
			}
		}
		if wait > 0 && !sleep(ctx, wait) {
			return
		}
	}
}

func backoff(failures int, base time.Duration) time.Duration {
	wait := base
	for i := 1; i < failures && wait < errorBackoff; i++ {
		wait *= 2
	}
	return min(wait, errorBackoff)
}

func sleep(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// report observes the host and sends the result, echoing the request token the
// observation answers.
func (a *Agent) report(ctx context.Context, withBackup, look bool, requestID string) (*guardposture.Directive, error) {
	report := guardposture.Report{VerifyRequestID: requestID}
	if observation, err := a.cfg.Observer.HostSecurityVerify(ctx); err != nil {
		report.Security = failedSecurity(err)
	} else {
		report.Security = SecurityReport(observation)
	}
	a.lastSecurity = report.Security
	if observation, err := a.cfg.Observer.ConnectorStatus(ctx); err != nil {
		report.Connector = &guardposture.ConnectorReport{Status: guardposture.ObservationFailed, ReasonCode: reasonFor(err)}
	} else {
		report.Connector = ConnectorReport(observation)
	}
	if withBackup {
		if observation, err := a.cfg.Observer.BackupStatus(ctx, guardexec.BackupStatusParams{Known: !look}); err != nil {
			report.Backup = &guardposture.BackupReport{Status: guardposture.ObservationFailed, ReasonCode: reasonFor(err)}
		} else {
			report.Backup = BackupReport(observation)
			if observation.NetworkWatch != "" {
				a.log.Warn("network_watch_does_not_run", "reason", boundedReason(observation.NetworkWatch))
			}
		}
	}
	return a.send(ctx, report)
}

func (a *Agent) send(ctx context.Context, report guardposture.Report) (*guardposture.Directive, error) {
	a.sequence++
	report.SchemaVersion = guardposture.ReportSchema
	report.SourceEpoch, report.Sequence, report.ObservedAt = a.epoch, a.sequence, a.cfg.Now()
	report.GuardVersion = a.cfg.Version
	if a.cfg.Signed != nil {
		report.GuardSigned = a.cfg.Signed()
	}
	body, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	status, payload, err := a.post(ctx, body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return nil, &statusError{status: status}
	}
	var envelope struct {
		Data struct {
			Posture struct {
				State string `json:"state"`
				guardposture.Directive
			} `json:"posture"`
		} `json:"data"`
	}
	if json.Unmarshal(payload, &envelope) != nil {
		return nil, errors.New("control plane returned an unusable posture answer")
	}
	if envelope.Data.Posture.State == "disabled" {
		// Posture is off here: check in rarely.
		return &guardposture.Directive{VerifyIntervalSeconds: int(maxInterval / time.Second)}, nil
	}
	return &envelope.Data.Posture.Directive, nil
}

// statusError is an answer of the control plane outside 2xx.
type statusError struct{ status int }

func (e *statusError) Error() string { return fmt.Sprintf("control plane answered HTTP %d", e.status) }

// post sends one body over the Guard's authenticated posture channel and
// returns the bounded answer.
func (a *Agent) post(ctx context.Context, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token := strings.TrimSpace(a.cfg.AgentToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if tenant := strings.TrimSpace(a.cfg.TenantID); tenant != "" {
		req.Header.Set("X-Kombify-Tenant-ID", tenant)
	}
	response, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(response.Body, responseMax))
	if err != nil {
		return 0, nil, err
	}
	return response.StatusCode, payload, nil
}

func reasonFor(err error) string {
	switch {
	case guardexec.IsCode(err, guardexec.CodeUnavailable):
		return "executor_unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "observation_timed_out"
	}
	return guardposture.ReasonObservationFailed
}

func failedSecurity(err error) *guardposture.SecurityReport {
	return &guardposture.SecurityReport{Status: guardposture.ObservationFailed, ReasonCode: reasonFor(err)}
}

// unwrap returns the data of a successful stackkit.command-result/v1 envelope
// for the named command. Anything else is not a document the Guard forwards.
func unwrap(stdout []byte, command string) (json.RawMessage, bool) {
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if json.Unmarshal(stdout, &envelope) != nil || envelope.SchemaVersion != commandResultSchema ||
		envelope.Command != command || envelope.Status != "success" || len(envelope.Data) == 0 {
		return nil, false
	}
	return envelope.Data, true
}

// SecurityReport turns the executor's observation into the report section. A
// CLI without the command is unsupported and a run that produced no readable
// success document is a failure; neither carries evidence.
func SecurityReport(observation guardexec.Observation) *guardposture.SecurityReport {
	switch observation.Reason {
	case guardexec.ReasonCLIUnsupported:
		return &guardposture.SecurityReport{Status: guardposture.ObservationUnsupported, ReasonCode: guardposture.ReasonCLIUnsupported}
	case "":
	default:
		return &guardposture.SecurityReport{Status: guardposture.ObservationUnavailable, ReasonCode: boundedReason(observation.Reason)}
	}
	if observation.ExitCode == 0 {
		if data, ok := unwrap(observation.Stdout, hostSecurityCommand); ok {
			return &guardposture.SecurityReport{Status: guardposture.ObservationObserved, Evidence: data}
		}
	}
	return &guardposture.SecurityReport{Status: guardposture.ObservationFailed, ReasonCode: guardposture.ReasonObservationFailed}
}

// BackupReport reduces `stackkit backup status` to receipt states, times and opaque photo references
// the control plane judges. Nothing else of the repository leaves the host.
func BackupReport(observation guardexec.Observation) *guardposture.BackupReport {
	if observation.Reason != "" {
		return &guardposture.BackupReport{Status: guardposture.ObservationUnavailable, ReasonCode: boundedReason(observation.Reason)}
	}
	if observation.ExitCode == 0 {
		if data, ok := unwrap(observation.Stdout, backupStatusCommand); ok {
			var status struct {
				AppliedPlanHash string `json:"appliedPlanHash"`
				Warning         *struct {
					ReasonCode string `json:"reasonCode"`
				} `json:"warning"`
				Ready   bool `json:"ready"`
				History *struct {
					PhotoLibraries []guardposture.PhotoLibrary `json:"photoLibraries"`
					Snapshot       receipt                     `json:"snapshot"`
					StagedRestore  receipt                     `json:"stagedRestore"`
				} `json:"history"`
			}
			if json.Unmarshal(data, &status) == nil && status.History != nil {
				var reason string
				if status.Warning != nil || status.AppliedPlanHash != "" {
					if status.Warning == nil || !stackkitcommand.IsRetainedBackupStatus(status.Warning.ReasonCode, status.AppliedPlanHash) {
						return &guardposture.BackupReport{Status: guardposture.ObservationFailed, ReasonCode: guardposture.ReasonObservationFailed}
					}
					reason = status.Warning.ReasonCode
				}
				// A refused description explains more than the missing schedule it causes.
				if observation.BackupSetupFailed && reason == "" {
					reason = stackkitcommand.BackupConfigurationStale
				}
				// A backup that never finished outweighs both: a warning about the last
				// good Apply or a missing schedule would let a fresh old snapshot stand
				// for it, and nobody would look at what blocks the next one.
				if observation.BackupRunFailed {
					reason = stackkitcommand.BackupRunFailed
				}
				return &guardposture.BackupReport{
					DriveCopy: driveCopy(observation.DriveStatus),
					Status:    guardposture.ObservationObserved, Ready: status.Ready, ReasonCode: reason,
					PhotoLibraries: guardposture.ForwardedPhotoLibraries(status.History.PhotoLibraries),
					SnapshotState:  status.History.Snapshot.State, LastSnapshotAt: status.History.Snapshot.RecordedAt,
					RestoreState: status.History.StagedRestore.State, LastRestoreAt: status.History.StagedRestore.RecordedAt,
				}
			}
		}
	} else if reason := stackkitcommand.BackupStatusRefusal(observation.Stdout); reason != "" {
		// StackKits named why there is nothing to read. It stays a failed
		// observation, so earlier receipts keep aging and nothing reads as fresh.
		return &guardposture.BackupReport{Status: guardposture.ObservationFailed, ReasonCode: reason}
	}
	return &guardposture.BackupReport{Status: guardposture.ObservationFailed, ReasonCode: guardposture.ReasonObservationFailed}
}

// driveCopy reduces `stackkit drive status` to the state and time of the copy.
// Anything unreadable is left out, which the control plane reads as not observed.
func driveCopy(stdout []byte) *guardposture.DriveCopy {
	data, ok := unwrap(stdout, driveStatusCommand)
	if !ok {
		return nil
	}
	var status stackkitcommand.DriveStatus
	if json.Unmarshal(data, &status) != nil || status.APIVersion != stackkitcommand.DriveStatusSchema ||
		!guardposture.KnownDriveCopyState(status.State) ||
		(status.Drive == nil && status.State != guardposture.DriveCopyNotSelected) {
		return nil
	}
	out := &guardposture.DriveCopy{State: status.State, Connected: status.Connected, Running: status.Running}
	if status.Drive != nil && status.Drive.LastCopy != nil {
		at, err := time.Parse(time.RFC3339, status.Drive.LastCopy.CompletedAt)
		if err != nil {
			return nil
		}
		out.LastCopyAt = &at
	}
	return out
}

// ConnectorReport reduces `stackkit connector status` to its health and two
// facts about it. Its version, and anything the Guard does not know, stay here.
func ConnectorReport(observation guardexec.Observation) *guardposture.ConnectorReport {
	switch observation.Reason {
	case "":
	case guardexec.ReasonCLIUnsupported:
		return &guardposture.ConnectorReport{Status: guardposture.ObservationUnsupported, ReasonCode: guardposture.ReasonCLIUnsupported}
	default:
		return &guardposture.ConnectorReport{Status: guardposture.ObservationUnavailable, ReasonCode: boundedReason(observation.Reason)}
	}
	if observation.ExitCode == 0 {
		if data, ok := unwrap(observation.Stdout, connectorCommand); ok {
			var status struct {
				Health   string `json:"health"`
				Verified bool   `json:"verified"`
				Paired   *bool  `json:"paired"`
			}
			if json.Unmarshal(data, &status) == nil && guardposture.KnownConnectorHealth(status.Health) {
				return &guardposture.ConnectorReport{
					Status: guardposture.ObservationObserved, Health: status.Health, Verified: status.Verified, Paired: status.Paired,
				}
			}
		}
	}
	return &guardposture.ConnectorReport{Status: guardposture.ObservationFailed, ReasonCode: guardposture.ReasonObservationFailed}
}

// boundedReason keeps a reason code a bounded token.
func boundedReason(reason string) string {
	if len(reason) == 0 || len(reason) > 64 || strings.ToLower(reason) != reason || strings.ContainsAny(reason, " \t\n-.:/") {
		return guardposture.ReasonObservationFailed
	}
	return reason
}

type receipt struct {
	State      string     `json:"state"`
	RecordedAt *time.Time `json:"recordedAt"`
}
