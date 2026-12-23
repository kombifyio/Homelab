//go:build linux

package nodeproof

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

// AcquireHostedProfile admits the applied profile and holds the shared
// activation lock until release. Apply holds the exclusive lock while changing
// the profile.
func AcquireHostedProfile(ctx context.Context) (func(), error) {
	release, err := holdActivation(ctx, syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	if err = admitHostedProfile(authorityDirectory); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// changeActivation takes the exclusive side of the activation lock: it waits
// for the connections admitted under the current record.
func changeActivation(ctx context.Context) (func(), error) {
	return holdActivation(ctx, syscall.LOCK_EX)
}

func holdActivation(ctx context.Context, side int) (func(), error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("RIL profile requires root")
	}
	parent, err := openTrustedDirectory("/run")
	if err != nil {
		return nil, err
	}
	root, err := privatefs.OpenChild(parent, "homelab-ril")
	parent.Close()
	if err != nil {
		return nil, err
	}
	file, err := privatefs.OpenFile(root, "activation.lock", os.O_CREATE|os.O_RDWR, 0o600)
	root.Close()
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(file.Fd()), side|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN && err != syscall.EINTR {
			file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return sync.OnceFunc(func() { _ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN); _ = file.Close() }), nil
}

// WithHostedProfileDial holds admission until the connection closes.
func WithHostedProfileDial(ctx context.Context, network, address string, dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	release, err := AcquireHostedProfile(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := dial(ctx, network, address)
	if err != nil {
		release()
		return nil, err
	}
	return &profileConnection{Conn: conn, release: release}, nil
}

type profileConnection struct {
	net.Conn
	release func()
	once    sync.Once
}

func (c *profileConnection) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }
