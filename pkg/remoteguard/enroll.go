package remoteguard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/guardbootstrap"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/discovery"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/secrets"
	"golang.org/x/crypto/ssh"
)

const (
	StepConnectSSH        = "remote_ssh_connect"
	StepRunInstaller      = "remote_ssh_install"
	StepAwaitRegistration = "remote_ssh_await_registration"

	ReasonSSHNotReady = "remote_ssh_not_ready"
	ReasonSSHAuth     = "remote_ssh_auth_failed"
	ReasonInstall     = "remote_ssh_install_failed"
	ReasonTimeout     = "remote_ssh_timeout"
	ReasonCanceled    = "remote_ssh_canceled"
	// ReasonUnreachable: the SSH session works, but the server gets no
	// connection back to this Homelab.
	ReasonUnreachable = "remote_ssh_homelab_unreachable"
	// ReasonSudo: the user may sign in, but may not administer the server.
	ReasonSudo = "remote_ssh_sudo_refused"
	// ReasonHostKey: another host key answers than at the first connection.
	ReasonHostKey = "remote_ssh_host_key_changed"
)

type Credentials struct {
	Host       string
	Port       int
	User       string
	Password   string
	PrivateKey string
	// UseSudo records the person's choice. Every user but root gets sudo either way.
	UseSudo bool
}

type Request struct {
	Credentials
	ControlPlaneURL string
	// LANPin is set when ControlPlaneURL is the private-LAN bridge of a
	// Homelab at home, whose self-signed key only this pin makes trustworthy.
	LANPin string
	// BinaryPins carries the verified HOMELAB_BINARY_SHA256 pin string
	// ("amd64=<sha256>,arm64=<sha256>") so install.sh refuses any unpinned
	// Guard binary on the remote host.
	BinaryPins   string
	PairingToken string
}

type Progress func(step, message string, progress int)

type Enroller struct {
	timeout  time.Duration
	hostKeys *discovery.HostKeyStore
	workers  controlplane.WorkerStore
	dial     func(network, addr string, config *ssh.ClientConfig) (*ssh.Client, error)
}

type Config struct {
	Timeout  time.Duration
	HostKeys *discovery.HostKeyStore
	Workers  controlplane.WorkerStore
	Dial     func(network, addr string, config *ssh.ClientConfig) (*ssh.Client, error)
}

func NewEnroller(cfg Config) *Enroller {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	dial := cfg.Dial
	if dial == nil {
		dial = ssh.Dial
	}
	hostKeys := cfg.HostKeys
	if hostKeys == nil {
		hostKeys = discovery.NewHostKeyStore("")
	}
	return &Enroller{
		timeout:  timeout,
		hostKeys: hostKeys,
		workers:  cfg.Workers,
		dial:     dial,
	}
}

func (e *Enroller) Enroll(ctx context.Context, tenantID string, req Request, progress Progress) error {
	if e == nil {
		return errors.New("remote guard enroller is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	emit := func(step, message string, pct int) {
		if progress != nil {
			progress(step, message, pct)
		}
	}

	host := strings.TrimSpace(req.Host)
	user := strings.TrimSpace(req.User)
	if host == "" || user == "" {
		return errors.New("remote SSH host and user are required")
	}
	port := req.Port
	if port <= 0 {
		port = 22
	}

	installCommand, err := guardbootstrap.RenderInstallerCommandWithPins(req.ControlPlaneURL, req.LANPin, req.BinaryPins)
	if err != nil {
		return err
	}
	// The pairing capability travels on the session's standard input, never in
	// the remote command line.
	capability, err := guardbootstrap.InstallerStdin(req.PairingToken)
	if err != nil {
		return err
	}
	remoteCommand := wrapRemoteCommand(installCommand, user, req.Password != "")

	emit(StepConnectSSH, "Connecting to your Node over SSH…", 10)

	authMethods, err := sshAuthMethods(req.Credentials)
	if err != nil {
		return err
	}
	if len(authMethods) == 0 {
		return errors.New("remote SSH credentials are required")
	}

	hostAddr := fmt.Sprintf("%s:%d", host, port)
	clientConfig := &ssh.ClientConfig{
		User: user,
		Auth: authMethods,
		// Pin the host key per tenant: one tenant's trust decision never
		// blocks another tenant at a reused address.
		HostKeyCallback: e.hostKeys.GetScopedCallback(tenantID, hostAddr),
		Timeout:         30 * time.Second,
	}

	client, err := e.dial("tcp", hostAddr, clientConfig)
	if err != nil {
		if strings.Contains(err.Error(), "host key for") {
			return fmt.Errorf("%w: %v", errHostKey, err)
		}
		return fmt.Errorf("%w: %v", errSSHNotReady, err)
	}
	defer client.Close()

	emit(StepRunInstaller, "Installing and enrolling the Guard over SSH…", 35)

	output, runErr := runSSHCommand(ctx, client, remoteCommand, remoteInput(req.Credentials, user, capability))
	if runErr != nil {
		cause := errInstallFailed
		if req.LANPin != "" && homelabUnreachable(runErr) {
			cause = errUnreachable
		} else if exitStatus(runErr) == sudoRefusedStatus {
			cause = errSudo
		}
		return fmt.Errorf("%w: %v\n%s", cause, runErr, secrets.Redact(output))
	}

	emit(StepAwaitRegistration, "Waiting for Guard registration…", 75)

	parsed, parseErr := pairingtoken.Parse(req.PairingToken)
	if parseErr != nil {
		return parseErr
	}
	if err := e.waitForTokenRedemption(ctx, tenantID, parsed.TokenHash); err != nil {
		return err
	}

	emit("remote_ssh_enrolled", "Guard enrolled over SSH", 100)
	return nil
}

// reachCheckBudget bounds the reach check, its own SSH session included.
const reachCheckBudget = 14 * time.Second

// CheckReach reports over SSH whether the server gets a connection to the
// private-LAN bridge of this Homelab. It changes nothing on the server. A nil
// answer is proof; errUnreachable says the server got no connection; any other
// error leaves the question open.
func (e *Enroller) CheckReach(ctx context.Context, tenantID string, req Request) error {
	command, err := guardbootstrap.RenderReachCheck(req.ControlPlaneURL, req.LANPin)
	if err != nil {
		return err
	}
	authMethods, err := sshAuthMethods(req.Credentials)
	if err != nil {
		return err
	}
	port := req.Port
	if port <= 0 {
		port = 22
	}
	hostAddr := fmt.Sprintf("%s:%d", strings.TrimSpace(req.Host), port)
	// The page waits 30 s for the whole connection test.
	ctx, cancel := context.WithTimeout(ctx, reachCheckBudget)
	defer cancel()
	client, err := e.dial("tcp", hostAddr, &ssh.ClientConfig{
		User: strings.TrimSpace(req.User), Auth: authMethods,
		HostKeyCallback: e.hostKeys.GetScopedCallback(tenantID, hostAddr), Timeout: 5 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", errSSHNotReady, err)
	}
	defer client.Close()
	output, runErr := runSSHCommand(ctx, client, command, "")
	if runErr == nil {
		return nil
	}
	if homelabUnreachable(runErr) {
		return fmt.Errorf("%w: %v", errUnreachable, runErr)
	}
	return fmt.Errorf("reach check: %v\n%s", runErr, secrets.Redact(output))
}

// IsUnreachable reports whether err says the server got no connection back.
func IsUnreachable(err error) bool { return errors.Is(err, errUnreachable) }

// homelabUnreachable reads curl's exit status of a command that starts with
// it: 6 no name, 7 no connection, 28 no answer in time.
func homelabUnreachable(err error) bool {
	switch exitStatus(err) {
	case 6, 7, 28:
		return true
	}
	return false
}

// exitStatus is the remote command's exit status, or -1 when err is none.
func exitStatus(err error) int {
	var exit *ssh.ExitError
	if !errors.As(err, &exit) {
		return -1
	}
	return exit.ExitStatus()
}

var (
	errSSHNotReady   = errors.New(ReasonSSHNotReady)
	errUnreachable   = errors.New(ReasonUnreachable)
	errSudo          = errors.New(ReasonSudo)
	errHostKey       = errors.New(ReasonHostKey)
	errInstallFailed = errors.New(ReasonInstall)
	errAwaitTimeout  = errors.New(ReasonTimeout)
	errAwaitCanceled = errors.New(ReasonCanceled)
)

func ClassifyEnrollmentError(err error) (reasonCode, message string, retryable bool) {
	if err == nil {
		return "", "", false
	}
	switch {
	case errors.Is(err, errHostKey):
		return ReasonHostKey, "Another host key answers at this address than at the first connection.", false
	case errors.Is(err, errSudo):
		return ReasonSudo, "This user may not administer the server with sudo.", true
	case errors.Is(err, errSSHNotReady) && strings.Contains(err.Error(), "unable to authenticate"):
		return ReasonSSHAuth, "SSH authentication failed. Check the username, password, or SSH key.", true
	case errors.Is(err, errUnreachable):
		return ReasonUnreachable, "The server cannot reach this Homelab. Both must be in the same network, and the computer must accept the connection.", true
	case errors.Is(err, errSSHNotReady):
		return ReasonSSHNotReady, "Could not reach the server over SSH. Check host, port, firewall, and that SSH is running.", true
	case errors.Is(err, errInstallFailed):
		return ReasonInstall, "The remote installer did not complete successfully. Review SSH access and try again.", true
	case errors.Is(err, errAwaitTimeout):
		return ReasonTimeout, "The installer finished but Guard registration did not complete in time.", true
	case errors.Is(err, errAwaitCanceled):
		return ReasonCanceled, "Remote enrollment was canceled.", false
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unable to authenticate") || strings.Contains(msg, "permission denied"):
		return ReasonSSHAuth, "SSH authentication failed. Check the username, password, or SSH key.", true
	case strings.Contains(msg, "host key"):
		return ReasonSSHAuth, err.Error(), true
	default:
		return ReasonInstall, err.Error(), true
	}
}

func sshAuthMethods(creds Credentials) ([]ssh.AuthMethod, error) {
	methods := []ssh.AuthMethod{}
	if key := strings.TrimSpace(creds.PrivateKey); key != "" {
		signer, err := ssh.ParsePrivateKey([]byte(key))
		if err != nil {
			return nil, fmt.Errorf("parse SSH private key: %w", err)
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}
	if password := strings.TrimSpace(creds.Password); password != "" {
		methods = append(methods, ssh.Password(password))
	}
	return methods, nil
}

// sudoRefusedStatus is the exit status of the remote command when the person's
// user may not administer the server. curl and the installer never use it.
const sudoRefusedStatus = 86

// wrapRemoteCommand runs the installer as root. Any other user needs sudo, and
// on a plain Ubuntu sudo asks for the user's password. A session without a
// terminal cannot ask, so with a password login its first input line is that
// password (remoteInput): it reaches sudo on standard input only, never an
// argument list. The installer's own exit status stays the command's.
func wrapRemoteCommand(installCommand, user string, password bool) string {
	installCommand = strings.TrimSpace(installCommand)
	if user == "root" {
		return installCommand
	}
	inner := "'" + strings.ReplaceAll(installCommand, "'", `'\''`) + "'"
	refused := fmt.Sprintf("{ echo 'this user may not administer the server with sudo' >&2; exit %d; }", sudoRefusedStatus)
	if !password {
		return fmt.Sprintf(`if [ "$(id -u)" = 0 ]; then %s; else sudo -n true 2>/dev/null || %s; sudo -n bash -lc %s; fi`,
			installCommand, refused, inner)
	}
	return fmt.Sprintf(`IFS= read -r KOMBI_SUDO || exit 1; if [ "$(id -u)" = 0 ]; then %s; elif sudo -n true 2>/dev/null; then sudo -n bash -lc %s; else printf '%%s\n' "$KOMBI_SUDO" | sudo -k -S -p '' true 2>/dev/null || %s; { printf '%%s\n' "$KOMBI_SUDO"; cat; } | sudo -k -S -p '' bash -lc %s; fi`,
		installCommand, inner, refused, inner)
}

// remoteInput is what the session sends: the password line wrapRemoteCommand
// reads for a user other than root, then the pairing capability.
func remoteInput(credentials Credentials, user, capability string) string {
	if user == "root" || credentials.Password == "" {
		return capability
	}
	return credentials.Password + "\n" + capability
}

func runSSHCommand(ctx context.Context, client *ssh.Client, command, stdin string) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	session.Stdin = strings.NewReader(stdin)

	type result struct {
		output []byte
		err    error
	}
	done := make(chan result, 1)
	go func() {
		output, runErr := session.CombinedOutput(command)
		done <- result{output: output, err: runErr}
	}()

	select {
	case <-ctx.Done():
		_ = session.Close()
		return "", ctx.Err()
	case res := <-done:
		return string(res.output), res.err
	}
}

func (e *Enroller) waitForTokenRedemption(ctx context.Context, tenantID, tokenHash string) error {
	if e.workers == nil {
		return nil
	}
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		token, err := e.workers.GetPairingTokenByHash(ctx, tenantID, tokenHash)
		if err == nil && token != nil && strings.EqualFold(strings.TrimSpace(token.Status), "used") {
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return errAwaitTimeout
			}
			return errAwaitCanceled
		case <-ticker.C:
		}
	}
}
