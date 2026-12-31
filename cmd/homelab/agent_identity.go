package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/hostidentity"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/guardlayout"
	"github.com/kombifyio/homelab/pkg/privatechannel"
	"github.com/kombifyio/homelab/pkg/sdnotify"
)

const (
	guardStateDirEnv        = "HOMELAB_GUARD_STATE_DIR"
	enrollCapabilityVersion = guardcompat.EnrollCapabilityVersion
	defaultEnrollmentFile   = guardlayout.EnrollmentFile
	identityRetryCap        = 30 * time.Second
	identityHoldInterval    = 10 * time.Minute
)

// defaultGuardStateDir is where the identity key and enrollment state live.
func defaultGuardStateDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(envDefault("ProgramData", `C:\ProgramData`), "kombify", "guard")
	}
	return guardlayout.GuardStateDir
}

func resolveGuardStateDir(configured string) string {
	return firstCLIValue(configured, os.Getenv(guardStateDirEnv), defaultGuardStateDir())
}

// isAgentEnroll reports whether the arguments after `agent` select enrollment.
func isAgentEnroll(args []string) bool { return len(args) > 0 && args[0] == "enroll" }

// runAgentEnroll implements `homelab agent enroll`: it redeems a one-time
// pairing capability with a host-generated key, persists the enrollment and
// confirms the binding. install.sh runs it as root after the Guard binary is in
// place; it is also safe to repeat, resuming an interrupted enrollment.
func runAgentEnroll(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("homelab agent enroll", flag.ContinueOnError)
	check := flags.Bool("check", false, "print the enroll capability marker and exit")
	resumable := flags.Bool("resumable", false, "print whether an interrupted enrollment holds this capability, without redeeming it")
	server := flags.String("server", "", "control-plane base URL")
	tokenFile := flags.String("token-file", "", "file holding the one-time pairing capability (deleted after use; - reads it from stdin)")
	enrollmentFile := flags.String("enrollment-file", defaultEnrollmentFile, "where to persist the enrollment response")
	stateDir := flags.String("state-dir", "", "Guard state directory (env "+guardStateDirEnv+")")
	hostname := flags.String("hostname", "", "hostname to register (default: this host)")
	substrate := flags.Bool("substrate", false, "enroll this Proxmox host as a substrate Guard")
	lanPin := flags.String("lan-pin", "", "key pin (sha256//...) of a private LAN bridge --server, from the install command")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *check {
		_, _ = fmt.Fprintln(stdout, enrollCapabilityVersion)
		return nil
	}
	if strings.TrimSpace(*server) == "" || strings.TrimSpace(*tokenFile) == "" {
		return errors.New("--server and --token-file are required")
	}
	token, err := readSecretInput(*tokenFile)
	if err != nil {
		return fmt.Errorf("read pairing capability: %w", err)
	}
	dir := resolveGuardStateDir(*stateDir)
	// On the privilege-split layout only the daemon user may open the custody,
	// so root pairs through a child running as that user. The capability file
	// stays root's: it goes once the child consumed it, and a failed child keeps
	// it for a repeated run.
	if handled, err := enrollAsCustodyOwner(ctx, flags, dir, *enrollmentFile, *resumable, token, stdout); handled {
		if err == nil && !*resumable {
			removeSecretInput(*tokenFile)
		}
		return err
	}
	manager, err := hostidentity.Open(dir)
	if err != nil {
		return err
	}
	if *resumable {
		// The installer asks before it downloads anything: a capability the
		// control plane already claimed cannot authorize a download, but it can
		// still resume the redemption it was claimed for.
		_, _ = fmt.Fprintf(stdout, "GUARD_ENROLL_RESUMABLE=%t\n", manager.CanResume(*server, string(token)))
		return nil
	}
	name := strings.TrimSpace(*hostname)
	if name == "" {
		if name, _ = os.Hostname(); strings.TrimSpace(name) == "" {
			name = "worker"
		}
	}
	bootstrap := hostidentity.Bootstrap{
		Server: strings.TrimRight(strings.TrimSpace(*server), "/"), Token: strings.TrimSpace(string(token)),
		Hostname: name, OS: runtime.GOOS, Arch: unameArch(runtime.GOARCH),
	}
	if pin := strings.TrimSpace(*lanPin); pin != "" {
		if err := privatechannel.InstallProcessPin(bootstrap.Server, pin); err != nil {
			return fmt.Errorf("pin the private LAN bridge: %w", err)
		}
		bootstrap.LANPin = pin
	}
	if *substrate {
		bootstrap.Extra = map[string]any{"type": "substrate", "provider": "proxmox"}
	}
	// A bound Guard refuses the redemption anyway. Refuse before the
	// prior-custody declaration, which needs the journal its running service
	// holds, so a replay is answered "already bound" and never "stop the
	// service".
	if manager.Bound(*enrollmentFile) {
		return hostidentity.ErrAlreadyBound
	}
	if err := declarePriorCustody(manager, &bootstrap); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	result, err := hostidentity.Enroll(ctx, hostidentity.EnrollOptions{
		Manager: manager, Bootstrap: bootstrap, EnrollmentPath: *enrollmentFile, Logger: log,
	})
	if err != nil {
		if errors.Is(err, hostidentity.ErrRecoveryNeeded) || errors.Is(err, hostidentity.ErrRevoked) {
			// Definitively rejected, expired or refused: the capability can
			// never be redeemed again, so its file goes as well. Transient
			// failures keep it for the same attempt.
			removeSecretInput(*tokenFile)
		}
		return err
	}
	// RIL is an additive capability; an unavailable public key source leaves
	// it closed without undoing a successfully confirmed Guard enrollment.
	if rilErr := installHostedRILBootstrap(ctx, bootstrap.Server, result.EnrollmentPath, result); rilErr != nil {
		log.Warn("ril_bootstrap_pending", "reason", rilErr.Error())
	}
	// The capability is consumed: the file it came from must not outlive it.
	removeSecretInput(*tokenFile)
	clearHandoffReceipts(manager)
	binding := "legacy_bearer"
	if result.Mode == hostidentity.ModeHostKey {
		binding = "host_key"
	}
	_, _ = fmt.Fprintf(stdout, "GUARD_ENROLLED accepted=%t identity_binding=%s enrollment_file=%s\n", result.Accepted, binding, result.EnrollmentPath)
	return nil
}

// readSecretInput reads a one-time secret (a pairing capability or a handoff
// confirmation) from its owner-only file, or from stdin for "-" (how root hands
// it to the daemon-user child).
func readSecretInput(path string) ([]byte, error) {
	if path != "-" {
		return readSecretFile(path)
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxAgentSecretFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAgentSecretFileBytes {
		return nil, fmt.Errorf("the secret on stdin exceeds the %d-byte secret limit", maxAgentSecretFileBytes)
	}
	return data, nil
}

// removeSecretInput deletes a consumed secret's file; stdin leaves nothing.
func removeSecretInput(path string) {
	if path != "-" {
		_ = os.Remove(path)
	}
}

// unameArch keeps the architecture spelling the installer always reported.
func unameArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	}
	return goarch
}

// resumeBootstrapEnrollment completes an enrollment that was started but not
// finished (a first boot that restarted mid-way, or a managed image that
// carries a capability for the instance). It is a no-op without a persisted
// capability.
func resumeBootstrapEnrollment(ctx context.Context, manager *hostidentity.Manager, enrollmentFile string, log *slog.Logger) {
	bootstrap, err := manager.LoadBootstrap()
	if err != nil {
		log.Warn("guard_bootstrap_capability_unreadable", "error", err.Error())
		return
	}
	if bootstrap == nil {
		return
	}
	record := manager.Record()
	located := hostidentity.LocateEnrollment(enrollmentFile, manager.Dir())
	if _, statErr := os.Stat(located); statErr == nil && record.State == hostidentity.StateBound { // #nosec G703 -- Stat of the enrollment file located under the agent's own configured enrollment/state directory
		// Bound already: only the leftover capability needs to go.
		_ = manager.RemoveBootstrap()
		return
	}
	if bootstrap.LANPin != "" {
		if err := privatechannel.InstallProcessPin(bootstrap.Server, bootstrap.LANPin); err != nil {
			log.Error("guard_enrollment_resume_failed", "error", err.Error())
			return
		}
	}
	log.Info("guard_enrollment_resuming", "state", string(record.State))
	if err := declarePriorCustody(manager, bootstrap); err != nil {
		log.Error("guard_enrollment_resume_failed", "error", err.Error())
		return
	}
	if _, err := hostidentity.Enroll(ctx, hostidentity.EnrollOptions{
		Manager: manager, Bootstrap: *bootstrap, EnrollmentPath: enrollmentFile, Logger: log,
	}); err != nil {
		log.Error("guard_enrollment_resume_failed", "error", err.Error())
		return
	}
	clearHandoffReceipts(manager)
}

// guardIdentityRuntime is the identity the running Guard authenticates with.
type guardIdentityRuntime struct {
	client *hostidentity.Client
	// held is set when the identity is revoked or needs recovery: the Guard
	// executes nothing until it is paired again.
	held error
	// offline is set when a key-bound Guard started without an answer from the
	// control plane; settleOfflineIdentity finishes establishing it.
	offline bool
}

// identityNotUsableGuidance is the owner guidance for a revoked identity or one
// that needs recovery.
const identityNotUsableGuidance = "this server no longer has a valid kombify Guard identity; pair it again from the kombify dashboard"

// establishGuardIdentity brings the host identity up before any work starts. A
// control plane without host identity, or a server whose state directory cannot
// be used, keeps the legacy bearer mode; revoked and recovery-needed identities
// hold the Guard idle instead of executing.
func establishGuardIdentity(
	ctx context.Context,
	manager *hostidentity.Manager,
	enrollment agentEnrollment,
	log *slog.Logger,
	progress func(),
) guardIdentityRuntime {
	if manager == nil {
		return guardIdentityRuntime{}
	}
	endpoints := hostidentity.Endpoints{
		TokenURL:  firstCLIValue(enrollment.IdentityTokenURL, enrollment.ChannelBootstrap.IdentityTokenURL),
		BindURL:   firstCLIValue(enrollment.IdentityBindURL, enrollment.ChannelBootstrap.IdentityBindURL),
		RotateURL: firstCLIValue(enrollment.IdentityRotateURL, enrollment.ChannelBootstrap.IdentityRotateURL),
	}
	advertised := endpoints.TokenURL != ""
	if !advertised {
		endpoints = hostidentity.DeriveEndpoints(enrollment.HeartbeatURL)
	}
	if endpoints.TokenURL == "" {
		return guardIdentityRuntime{}
	}
	client, err := hostidentity.NewClient(hostidentity.ClientConfig{
		Manager: manager, Endpoints: endpoints, AgentToken: enrollment.AgentToken,
		TenantID: firstCLIValue(enrollment.TenantID, enrollment.ChannelBootstrap.TenantID),
		Logger:   log, Probe: !advertised,
	})
	if err != nil {
		log.Warn("guard_identity_unavailable", "error", err.Error())
		return guardIdentityRuntime{}
	}
	delay := time.Second
	for {
		if progress != nil {
			progress()
		}
		mode, err := client.Establish(ctx)
		switch {
		case err == nil:
			log.Info("guard_identity_established", "mode", modeName(mode), "state", string(manager.Record().State))
			return guardIdentityRuntime{client: client}
		case errors.Is(err, hostidentity.ErrTenantRebindReady):
			log.Warn("guard_tenant_rebind_ready", "guidance", "the control plane moved this server to its canonical tenant; the Guard restarts and applies the stored tenant rebind")
			return guardIdentityRuntime{client: client, held: err}
		case errors.Is(err, hostidentity.ErrRevoked), errors.Is(err, hostidentity.ErrRecoveryNeeded):
			log.Error("guard_identity_not_usable", "state", string(manager.Record().State), "reason", manager.Record().Reason,
				"guidance", identityNotUsableGuidance)
			return guardIdentityRuntime{client: client, held: err}
		case ctx.Err() != nil:
			return guardIdentityRuntime{client: client, held: ctx.Err()}
		case offlineBoundIdentity(manager, err):
			// A key-bound Guard that starts while the control plane is unreachable
			// runs on: every request stays key-bound and exchanges its token
			// lazily, so nothing is admitted until the control plane answers, and
			// the Guard still observes the host meanwhile (G07). Establishing
			// continues in the background.
			if useErr := client.UseHostKey(); useErr == nil {
				log.Warn("guard_identity_offline_bound", "error", err.Error(), "state", string(manager.Record().State))
				return guardIdentityRuntime{client: client, offline: true}
			}
		}
		log.Warn("guard_identity_establish_failed", "error", err.Error(), "retry_in", delay.String())
		if !waitWithProgress(ctx, delay, progress) {
			return guardIdentityRuntime{client: client, held: ctx.Err()}
		}
		if delay *= 2; delay > identityRetryCap {
			delay = identityRetryCap
		}
	}
}

// offlineBoundIdentity reports an exchange that got no answer at all (no
// connection, no TLS, no HTTP response) for an identity already bound to its
// key with no key rotation staged. Any answer of the control plane, a local key
// problem or a staged rotation keeps the Guard establishing.
func offlineBoundIdentity(manager *hostidentity.Manager, err error) bool {
	var noAnswer *url.Error
	staged, stagedErr := manager.PendingRotation()
	return errors.As(err, &noAnswer) && manager.Record().State == hostidentity.StateBound && staged == nil && stagedErr == nil
}

// settleOfflineIdentity keeps establishing an identity the Guard started
// offline until the control plane answers. Established, it maintains the key
// from then on; no rotation is staged before that. Revoked or needing recovery,
// it hands the error to hold, which stops execution as a start with the control
// plane reachable would have.
func settleOfflineIdentity(ctx context.Context, client *hostidentity.Client, log *slog.Logger, hold func(error)) {
	delay := time.Second
	for waitWithProgress(ctx, delay, nil) {
		mode, err := client.Establish(ctx)
		switch {
		case err == nil:
			log.Info("guard_identity_established", "mode", modeName(mode), "after", "offline_start")
			client.Maintain(ctx, identityMaintenanceInterval)
			return
		case errors.Is(err, hostidentity.ErrRevoked), errors.Is(err, hostidentity.ErrRecoveryNeeded):
			log.Error("guard_identity_not_usable", "error", err.Error(), "guidance", identityNotUsableGuidance)
			hold(err)
			return
		case ctx.Err() != nil:
			return
		}
		if delay *= 2; delay > identityRetryCap {
			delay = identityRetryCap
		}
	}
}

func modeName(mode hostidentity.Mode) string {
	if mode == hostidentity.ModeHostKey {
		return "host_key"
	}
	return "legacy_bearer"
}

// waitWithProgress sleeps for delay while reporting progress, so a Guard that
// is merely waiting for the control plane is not mistaken for a hung one.
func waitWithProgress(ctx context.Context, delay time.Duration, progress func()) bool {
	deadline := time.NewTimer(delay)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return true
		case <-tick.C:
			if progress != nil {
				progress()
			}
		}
	}
}

// holdUntilStopped keeps a revoked or unrecoverable Guard alive but idle.
func holdUntilStopped(ctx context.Context, cause error, log *slog.Logger, progress func()) error {
	sdnotify.Status("identity " + strings.TrimPrefix(cause.Error(), "kombify Guard ") + "; waiting for a new pairing")
	for waitWithProgress(ctx, identityHoldInterval, progress) {
		log.Warn("guard_execution_stopped", "reason", cause.Error())
	}
	return nil
}

// identityHTTPClient returns an HTTP client whose requests to the control plane
// carry the host-key proofs when the identity is key-bound.
func (r guardIdentityRuntime) httpClient(timeout time.Duration) *http.Client {
	client := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if r.client != nil {
		client.Transport = r.client.Transport(http.DefaultTransport)
	}
	return client
}

// guardIdentityRevoked reports whether the control plane revoked this identity.
func guardIdentityRevoked(manager *hostidentity.Manager) bool {
	return manager != nil && manager.Record().State == hostidentity.StateRevoked
}

// watchIdentityRevocation cancels the Guard's work once the identity transport
// observes that the control plane revoked it.
func watchIdentityRevocation(ctx context.Context, manager *hostidentity.Manager, stop context.CancelFunc) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if guardIdentityRevoked(manager) {
				stop()
				return
			}
		}
	}
}
