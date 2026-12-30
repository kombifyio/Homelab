package orchestrator

import (
	"context"
	"errors"
	"time"

	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// AutomaticUpdatePass counts attempts that may start now. PendingWake is
// the subset of committed jobs left for durable recovery. An empty cursor
// after a complete page means the next pass starts a new sweep.
type AutomaticUpdatePass struct {
	NextServiceID                        string
	Committed, PendingWake, Held, Failed int
}

// ScheduleAutomaticApplicationUpdates processes one bounded page in an
// already scoped tenant. Keep the returned cursor per tenant even on a
// partial failure. Discovery releases its connection before any reservation.
func (o *Orchestrator) ScheduleAutomaticApplicationUpdates(ctx context.Context, tenant, afterServiceID string) (AutomaticUpdatePass, error) {
	pass := AutomaticUpdatePass{NextServiceID: afterServiceID}
	if o == nil || o.cfg.AutomaticUpdates == nil {
		return pass, ErrStackKitLifecycleUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	page, err := o.cfg.AutomaticUpdates.Candidates(ctx, tenant, afterServiceID)
	if err != nil {
		return pass, err
	}
	var failures []error
	for _, c := range page.Candidates {
		if err := ctx.Err(); err != nil {
			return pass, errors.Join(append(failures, err)...)
		}
		id, err := o.ScheduleAutomaticApplicationUpdate(ctx, c.OwnerID, c.Target)
		pass.NextServiceID = c.ServiceID
		switch {
		case id != "":
			pass.Committed++
			if err != nil {
				pass.PendingWake++
				failures = append(failures, err)
			}
		case errors.Is(err, appupdateauthority.ErrNotAuthorized), errors.Is(err, jobs.ErrAutomaticPolicyReleaseTooOld):
			pass.Held++
		default:
			pass.Failed++
			if err == nil {
				err = ErrStackKitLifecycleUnavailable
			}
			failures = append(failures, err)
		}
	}
	pass.NextServiceID = page.NextServiceID
	return pass, errors.Join(failures...)
}
