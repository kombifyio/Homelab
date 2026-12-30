package homerestore

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// modernHomeServer returns the home server of a Modern Homelab, or a synthetic
// gone server when its server row is already absent while its copy exists.
func (f *facts) modernHomeServer() *server {
	for i := range f.servers {
		if f.servers[i].node == modernHomeNodeRef || (f.homeServerID != "" && f.servers[i].id == f.homeServerID) {
			return &f.servers[i]
		}
	}
	if f.homeServerID != "" || f.copyToOpen() {
		return &server{id: f.homeServerID, gone: true}
	}
	return nil
}

// copyToOpen says whether there is a copy an access file of the Owner opens.
func (f *facts) copyToOpen() bool {
	return f.earlier != nil || f.lastCopy.Valid && f.record.Valid && f.hasStore
}

// leftByOwner: the Owner detached this server. The machine was left alone, so
// its home may still be running and is not lost.
func (f *facts) leftByOwner(lost *server) bool { return lost != nil && lost.detached }

// copyOfRentedServer: the Owner replaced a rented server by this own one, which
// has made no copy yet. The present copies then have the key of kombify, and no
// recovery key opens them.
func (f *facts) copyOfRentedServer(lost *server) bool {
	return lost != nil && !f.ownKey && f.earlier == nil && slices.ContainsFunc(f.servers, func(s server) bool {
		return s.lease != "" && (f.record.Time.Before(lost.created) || f.record.Time.Before(s.ended.Time))
	})
}

// lost is the server a restore replaces: the home's only one that is still
// listed, or else the one it had last.
func (f *facts) lost() (*server, string) {
	if f.modern {
		return f.modernHomeServer(), ReasonOwnHardware
	}
	var found *server
	present := 0
	for i := range f.servers {
		if !f.servers[i].gone {
			present++
			found = &f.servers[i]
		}
	}
	if present > 1 {
		return found, ReasonSeveralServers
	}
	if found == nil && len(f.servers) > 0 {
		found = &f.servers[0]
	}
	if found == nil && (f.serverKey || f.ownKey) && f.copyToOpen() {
		// The server row is already absent while its copy exists.
		found = &server{gone: true}
	}
	if f.serverKey || found == nil || found.lease == "" {
		return found, ReasonOwnHardware
	}
	return found, ""
}

// refusal says why a restore cannot start. The order is the one that helps the
// Owner most: what can never work comes before what may change.
func (f *facts) refusal(now time.Time) (lost *server, reason string) {
	lost, reason = f.lost()
	if f.modern || (f.serverKey || f.ownKey) && reason == ReasonOwnHardware {
		// kombify never restores the Owner's own hardware. When that server is
		// lost and its copy exists, surface owner_holds_key so HomeRestore offers
		// the Owner's access file.
		ownerOpens := f.copyToOpen() && (f.modern || !f.leftByOwner(lost) && !f.copyOfRentedServer(lost))
		away := lost != nil && (lost.gone || !lost.off && !lost.answers(now) && lost.silentFor(now) >= lostAfter)
		if ownerOpens && away {
			return lost, ReasonOwnerHoldsKey
		}
		return lost, ReasonOwnHardware
	}
	if reason != "" {
		return lost, reason
	}
	// The Owner's own key is news once the server is lost and a copy is there to
	// open. Until then the state of the server says what helps.
	ownerOpens := f.ownKey && f.copyToOpen()
	away := lost.gone || !lost.off && !lost.answers(now) && !f.starting(now) && lost.silentFor(now) >= lostAfter
	switch {
	case f.run != nil && f.run.state == stateOpen:
		return lost, ReasonRestoreRunning
	case ownerOpens && away:
		return lost, ReasonOwnerHoldsKey
	case f.never != "":
		return lost, f.never
	case lost.held:
		return lost, ReasonSubscriptionPaused
	case !lost.gone && lost.off:
		return lost, ReasonServerSwitchedOff
	case lost.answers(now):
		return lost, ReasonOldServerAnswers
	case !lost.gone && f.starting(now):
		return lost, ReasonServerStarting
	case !lost.gone && lost.silentFor(now) < lostAfter:
		return lost, ReasonServerRecentlySeen
	case f.run != nil && f.run.state == stateEnded && !f.lastCopy.Valid:
		return lost, ReasonNoCopy // also after a new plan: that copy does not come back
	case planStops(f.copyState) != "":
		return lost, planStops(f.copyState)
	case !f.lastCopy.Valid || !f.hasStore:
		return lost, ReasonNoCopy
	case !f.record.Valid:
		return lost, ReasonCopyWithoutRecord
	case f.ownKey: // whatever else holds, kombify never starts with this key
		return lost, ReasonOwnerHoldsKey
	case f.busy:
		return lost, ReasonServerSetupRunning
	case f.notNow != "":
		return lost, f.notNow
	case f.oldRelease:
		return lost, ReasonReleaseTooOld
	}
	return lost, ""
}

// withServer asks whether kombify could order the present server once more. It
// reads only what Homelab recorded and changes nothing.
func (s *Service) withServer(ctx context.Context, home Home, f *facts) {
	lost, reason := f.lost()
	if s.runtime == nil || reason != "" || f.run != nil && f.run.state == stateOpen {
		return
	}
	_, err := s.runtime.ReplacementIntent(ctx, monthlyruntime.RecreateRequest{TenantID: home.TenantID, UserID: home.OwnerID, LeaseID: vmlease.LeaseID(lost.lease)})
	switch {
	case err == nil:
	case errors.Is(err, monthlyruntime.ErrCustomerOperatedRuntime):
		f.never = ReasonOwnHardware
	case errors.Is(err, monthlyruntime.ErrRecreateNotReady):
		f.notNow = ReasonServerSetupRunning
	case errors.Is(err, monthlyruntime.ErrBillingSuspended):
		f.notNow = ReasonSubscriptionPaused
	case errors.Is(err, monthlyruntime.ErrCleanupReadbackUnavailable):
		f.notNow = ReasonRestoreNotConfigured
	default:
		slog.WarnContext(ctx, "home_restore_server_not_replaceable", "stack_id", home.StackID, "error", err)
		f.never = ReasonNotReplaceable
	}
}

// withStart asks about starting the silent server of the home: the present one,
// or the new one of an open restore.
func (s *Service) withStart(ctx context.Context, home Home, f *facts) {
	if s.runtime == nil {
		return
	}
	silent, _ := f.lost()
	lives := (*server).answers
	if f.run != nil && f.run.state == stateOpen {
		// progressWithServer asks for a start as soon as it takes no set-up.
		silent, lives = f.newServer(), (*server).takesSetUp
	}
	if silent == nil || silent.gone || silent.lease == "" || silent.createFailed || !silent.off && lives(silent, time.Now()) {
		return
	}
	// "failed" is also a server that was delivered and went silent too early.
	if silent.lifecycle != "active" && silent.lifecycle != string(serverregistry.LifecycleFailed) {
		return
	}
	f.start = s.runtime.StartState(ctx, home.TenantID, home.OwnerID, vmlease.LeaseID(silent.lease))
}

// starting: the server was started moments ago and may still be booting.
func (f *facts) starting(now time.Time) bool {
	return !f.start.LastAt.IsZero() && now.Sub(f.start.LastAt) < bootTime
}

// withRelease checks the release a deploy of this home would use now, the same
// one the job judges again.
func (s *Service) withRelease(ctx context.Context, home Home, fresh bool, f *facts) {
	f.oldRelease = !s.releaseAtLeast(ctx, home, fresh, stackkitcommand.MinHomeRestoreRelease)
}

func (s *Service) releaseAtLeast(ctx context.Context, home Home, fresh bool, minimum string) bool {
	if s.release == nil {
		return false
	}
	version, err := s.release(ctx, home.TenantID, home.StackID, fresh)
	if err != nil {
		slog.WarnContext(ctx, "home_restore_release_unreadable", "stack_id", home.StackID, "error", err)
	}
	return err == nil && stackkitcommand.ReleaseAtLeast(version, minimum)
}

// unpaid says what the plan lacks as far as the last hourly look at it knows.
// mayOrder decides about an order; this only tells the Owner early.
func (f *facts) unpaid() string {
	for _, s := range f.servers {
		if s.held && (!s.gone || s.id == f.run.oldServer && readOrder(f.run.order).Request == nil) {
			return ReasonSubscriptionPaused
		}
	}
	return planStops(f.copyState)
}

// ordered says whether this restore itself ordered the server: the order left
// its mark in the lease. A server without it is the Owner's and is never given
// back, wherever it stands and whatever became of an order.
func (f *facts) ordered(s *server) bool {
	return f.run != nil && s.restore != "" && s.restore == f.run.id
}

// failed says whether an order of this restore ended without a server.
func (f *facts) failed(s *server, now time.Time) bool {
	return s.createFailed && !s.answers(now) && f.ordered(s)
}

// newServer is the server that takes the place of the lost one, once there is one.
func (f *facts) newServer() *server {
	for i := range f.servers {
		if s := &f.servers[i]; s.id != f.run.oldServer && s.lease != "" && !s.gone && s.lifecycle != "decommissioning" && !f.failed(s, time.Now()) {
			return s
		}
	}
	return nil
}

// failedServer is the ordered server whose creation ended without one. It keeps
// its place until it is given back.
func (f *facts) failedServer() *server {
	for i := range f.servers {
		if s := &f.servers[i]; s.id != f.run.oldServer && !s.gone && s.lifecycle != "decommissioning" && f.failed(s, time.Now()) {
			return s
		}
	}
	return nil
}
