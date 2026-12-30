package jobs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/guardbootstrap"
	"github.com/kombifyio/homelab/pkg/fulllocal"
	"golang.org/x/crypto/ssh"
)

// runtimeTargetBootstrapLogins is the ordered set of logins one bootstrap may
// use on a managed node, all authenticated by the same key.
//
// A managed host changes which login answers over its own lifetime: a fresh
// node only has the provider login, and Cloud host-security disables root as
// part of the hardening it exists to enforce. Both ends of that transition
// have to be reachable, so the channel login and the provider logins are
// candidates in every direction rather than a one-way migration.
func runtimeTargetBootstrapLogins(configured string) []string {
	logins := []string{configured}
	for _, candidate := range []string{guardbootstrap.ExecutionChannelUser, "ubuntu", "root"} {
		if candidate != configured {
			logins = append(logins, candidate)
		}
	}
	return logins
}

// dial returns a session on the first login that authenticates and reports the
// login it used, so the rest of the rollout addresses the node the same way.
func (b *SSHRuntimeTargetBootstrapper) dial(ctx context.Context, target *RuntimeActionTarget, auth []ssh.AuthMethod) (*ssh.Client, string, error) {
	var lastErr error
	for _, login := range runtimeTargetBootstrapLogins(target.User) {
		client, err := b.dialAs(ctx, target, login, auth)
		if err == nil {
			return client, login, nil
		}
		lastErr = err
		// Only a rejected login is worth another identity. Anything else is a
		// property of the node or the network and would repeat unchanged.
		if classifyRuntimeTargetBootstrapError(err, "") != RuntimeTargetBootstrapSSHAuth {
			return nil, "", err
		}
	}
	return nil, "", lastErr
}

// bootstrapHostKeyCallback returns the host-key policy for managed target
// bootstrap: the first contact pins and every later contact must match. The
// pin is bound to the managed lease the context names (WithRuntimeHostKeyBinding).
// Without a pin store the handshake is rejected.
func (b *SSHRuntimeTargetBootstrapper) bootstrapHostKeyCallback(ctx context.Context) ssh.HostKeyCallback {
	if b == nil || b.hostKeys == nil {
		return rejectUnverifiableRuntimeHostKey()
	}
	store := b.hostKeys
	binding := runtimeHostKeyBindingFrom(ctx)
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if remote == nil {
			return runtimeHostKeyUnverifiable(hostname, "no remote address")
		}
		return store.VerifyAndPin(remote.String(), key, binding)
	}
}

func (b *SSHRuntimeTargetBootstrapper) dialAs(ctx context.Context, target *RuntimeActionTarget, login string, auth []ssh.AuthMethod) (*ssh.Client, error) {
	config := &ssh.ClientConfig{
		User:            login,
		Auth:            auth,
		HostKeyCallback: b.bootstrapHostKeyCallback(ctx),
		Timeout:         minDuration(b.timeout, 10*time.Second),
	}
	addr := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	var lastErr error
	attempts := 0
	for {
		attempts++
		client, err := b.dialOnce(ctx, addr, config)
		if err == nil {
			return client, nil
		}
		// A context expiration from dialOnce is the observation boundary, not
		// a replacement for the last concrete readiness failure.
		if ctx.Err() == nil || lastErr == nil {
			lastErr = err
		}
		if !isRuntimeTargetSSHReadinessError(err) {
			return nil, fmt.Errorf("ssh bootstrap dial %s@%s failed: %w", login, addr, err)
		}
		if waitErr := waitForRuntimeTargetSSHRetry(ctx, b.dialRetryInterval); waitErr != nil {
			reason := fmt.Sprintf("timeout %s", b.timeout)
			if ctx.Err() != context.DeadlineExceeded {
				reason = "context cancellation"
			}
			if errors.Is(lastErr, waitErr) {
				return nil, fmt.Errorf("ssh bootstrap dial %s@%s was not ready before %s after %d attempts: %w", login, addr, reason, attempts, waitErr)
			}
			return nil, fmt.Errorf("ssh bootstrap dial %s@%s was not ready before %s after %d attempts: %w; last dial: %w", login, addr, reason, attempts, waitErr, lastErr)
		}
	}
}

func (b *SSHRuntimeTargetBootstrapper) dialOnce(ctx context.Context, addr string, config *ssh.ClientConfig) (*ssh.Client, error) {
	if b.dialSSH == nil {
		return fulllocal.DialSSH(ctx, addr, config)
	}
	type dialResult struct {
		client *ssh.Client
		err    error
	}
	done := make(chan dialResult)
	go func() {
		client, err := b.dialSSH("tcp", addr, config)
		select {
		case done <- dialResult{client: client, err: err}:
		case <-ctx.Done():
			if client != nil {
				_ = client.Close()
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		if err := ctx.Err(); err != nil {
			if result.client != nil {
				_ = result.client.Close()
			}
			return nil, err
		}
		return result.client, result.err
	}
}

func waitForRuntimeTargetSSHRetry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		delay = time.Millisecond
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isRuntimeTargetSSHReadinessError(err error) bool {
	if err == nil {
		return false
	}
	if err == context.DeadlineExceeded || err == context.Canceled {
		return true
	}
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection refused",
		"connect: cannot assign requested address",
		"connection reset by peer",
		"connection timed out",
		"i/o timeout",
		"no route to host",
		"network is unreachable",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
