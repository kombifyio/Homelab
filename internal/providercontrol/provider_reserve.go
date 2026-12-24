package providercontrol

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const (
	// MinimumAvailableProviders is the reserve every deployment keeps, so one
	// full or broken provider never stops new managed servers.
	MinimumAvailableProviders = 2

	providerReserveInterval = 15 * time.Minute
	providerReserveLock     = "homelab/provider-reserve"
)

// ProviderReserveState names one provider and why it cannot take a server.
type ProviderReserveState struct {
	ProviderID string
	State      string
	ReasonCode string
}

// ProviderReserve is one reading over every managed provider for one server
// size.
type ProviderReserve struct {
	OfferingID string
	Available  []string
	Missing    []ProviderReserveState
}

// Low reports whether the deployment depends on fewer providers than it must.
func (r ProviderReserve) Low() bool { return len(r.Available) < MinimumAvailableProviders }

// Summary lists the providers that cannot take a server, with their reasons.
func (r ProviderReserve) Summary() string {
	parts := make([]string, 0, len(r.Missing))
	for _, item := range r.Missing {
		parts = append(parts, item.ProviderID+"="+item.ReasonCode)
	}
	return strings.Join(parts, ",")
}

// ReadProviderReserve checks whether each managed provider can take one more
// server of this size in the default location now. Only a confirmed reading
// counts as available.
func (r *Runtime) ReadProviderReserve(ctx context.Context, offeringID string) ProviderReserve {
	return r.readProviderReserveAt(ctx, offeringID, "", "")
}

// RequireLocationReserve refuses a server of this size at the location of the
// provider's region while fewer than MinimumAvailableProviders there confirm a
// free one, the rule by which the wizard closes a location. The default
// location is never closed: a full provider there is skipped or says so itself.
func (r *Runtime) RequireLocationReserve(ctx context.Context, provider, region, offeringID string) error {
	region, err := monthlyruntime.CanonicalOrderRegion(provider, region)
	if err != nil || region == "" {
		return err
	}
	if r.readProviderReserveAt(ctx, offeringID, provider, region).Low() {
		return ProviderCreateBlockedError{ProviderID: provider, ReasonCode: ProviderCreateReasonLocationUnavailable}
	}
	return nil
}

// readProviderReserveAt reads the reserve at the location of the ordered
// provider and region; without them that is the default location. A provider
// that does not build there is left out.
func (r *Runtime) readProviderReserveAt(ctx context.Context, offeringID, orderedProvider, orderedRegion string) ProviderReserve {
	reserve := ProviderReserve{OfferingID: offeringID}
	if r == nil || r.registry == nil {
		return reserve
	}
	for _, provider := range providercatalog.ManagedProviderIDs() {
		requested, builds := monthlyruntime.RegionBesides(orderedProvider, orderedRegion, provider)
		if !builds {
			continue
		}
		availability := r.unavailablePolicyAvailability(ctx, provider)
		if availability == nil {
			region, err := r.registry.CanonicalCreateRegion(provider, offeringID, requested)
			if err != nil {
				availability = &ProviderAvailability{
					State: ProviderAvailabilityUnavailable, ReasonCode: "provider_not_configured",
				}
			} else {
				availability = r.readProviderAvailability(ctx, provider, region, offeringID)
			}
		}
		if availability.State == ProviderAvailabilityAvailable {
			reserve.Available = append(reserve.Available, provider)
			continue
		}
		reserve.Missing = append(reserve.Missing, ProviderReserveState{
			ProviderID: provider, State: availability.State, ReasonCode: availability.ReasonCode,
		})
	}
	return reserve
}

// NextProvider returns the first provider of the offering's order that can take
// the tenant's server now, leaving out the ones already tried. A provider whose
// check gives no answer comes after every confirmed one. The server stays in the
// location of the ordered provider and region: one that does not build there is
// left out.
func (r *Runtime) NextProvider(
	ctx context.Context, tenantID, offeringID, orderedProvider, orderedRegion string, tried []string,
) string {
	unconfirmed := ""
	for _, provider := range monthlyruntime.DefaultProviderOrder(offeringID) {
		if slices.Contains(tried, provider) {
			continue
		}
		region, ok := monthlyruntime.RegionBesides(orderedProvider, orderedRegion, provider)
		if !ok {
			continue
		}
		protection, err := r.ReadCreateProtectionForOffering(ctx, tenantID, provider, region, offeringID)
		if err != nil || protection.State != "ready" || protection.ProviderAvailability == nil {
			continue
		}
		switch protection.ProviderAvailability.State {
		case ProviderAvailabilityAvailable:
			return provider
		case ProviderAvailabilityUnknown:
			if unconfirmed == "" {
				unconfirmed = provider
			}
		}
	}
	return unconfirmed
}

// providerReserveOfferings are the sizes a customer can order.
var providerReserveOfferings = []serverruntime.RuntimeOfferingID{
	serverruntime.RuntimeOfferingStandard,
	serverruntime.RuntimeOfferingPremium,
	serverruntime.RuntimeOfferingLarge,
}

// WatchProviderReserve reports a low reserve per size when it starts and once
// a day while it lasts, and reports its recovery.
func (r *Runtime) WatchProviderReserve(
	lock *backgroundlock.Locker, report func(reserve ProviderReserve, recovered bool),
) func(context.Context) {
	return func(ctx context.Context) {
		ticker := time.NewTicker(providerReserveInterval)
		defer ticker.Stop()
		reportedAt := make(map[string]time.Time, len(providerReserveOfferings))
		for {
			_, _ = lock.Run(ctx, providerReserveLock, func(passCtx context.Context) {
				for _, offering := range providerReserveOfferings {
					reserve := r.ReadProviderReserve(passCtx, string(offering))
					if passCtx.Err() != nil {
						return
					}
					now := r.nowUTC()
					last, reported := reportedAt[reserve.OfferingID]
					switch {
					case reserve.Low() && (!reported || now.Sub(last) >= 24*time.Hour):
						reportedAt[reserve.OfferingID] = now
						report(reserve, false)
					case !reserve.Low() && reported:
						delete(reportedAt, reserve.OfferingID)
						report(reserve, true)
					}
				}
			})
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}
}
