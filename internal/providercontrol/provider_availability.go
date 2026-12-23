package providercontrol

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

const (
	ProviderAvailabilityAvailable   = "available"
	ProviderAvailabilityUnavailable = "unavailable"
	ProviderAvailabilityUnknown     = "unknown"

	ProviderAvailabilityReasonCapacityExhausted = "provider_capacity_exhausted"
	ProviderAvailabilityReasonCreateDisabled    = "managed_runtime_create_disabled"
	ProviderAvailabilityReasonCheckUnavailable  = "provider_capacity_check_unavailable"
	ProviderAvailabilityReasonUnreachable       = "provider_unreachable"

	defaultProviderQuotaLatchTTL = 15 * time.Minute
	// A provider that refuses creates for too many recent requests names no end
	// (IONOS VDC-5-1091), and no read shows it. New servers go elsewhere for this
	// long; then one create may try again.
	providerThrottleLatchTTL = time.Hour
)

// ProviderAvailability reports provider-wide managed server creation
// availability (kill switches, live provider contract headroom and recent
// cross-tenant quota exhaustion) separately from per-tenant failure pauses.
type ProviderAvailability struct {
	State      string     `json:"state"`
	ReasonCode string     `json:"reason_code,omitempty"`
	CheckedAt  *time.Time `json:"checked_at,omitempty"`
	RetryAt    *time.Time `json:"retry_at,omitempty"`
}

// ProviderCapacityRequirement describes the provider footprint needed for one
// managed server create in the requested offering and region.
type ProviderCapacityRequirement struct {
	OfferingID string
	Region     string
	VCPUs      int
	MemoryMB   int
	DiskGB     int
	DynamicIPs int
}

// ProviderCapacityProbeResult is one live read-only capacity check outcome.
type ProviderCapacityProbeResult struct {
	Available  bool
	ReasonCode string
	CheckedAt  time.Time
	// ReachabilityOnly marks a probe that proves the provider API answers but
	// not that a server fits. It never clears a recorded quota rejection.
	ReachabilityOnly bool
}

// ProviderCapacityChecker performs a bounded, read-only headroom check against
// the provider's contract/quota API. Adapters that lack a quota API omit this
// interface and rely on policy switches plus the reactive quota latch.
type ProviderCapacityChecker interface {
	CheckCreateCapacity(ctx context.Context, req ProviderCapacityRequirement) (ProviderCapacityProbeResult, error)
}

// ProviderCapacityCacheInvalidator clears any cached headroom snapshot after a
// real provider.quota rejection so the wizard reflects exhaustion immediately.
// region is the one the provider was full in.
type ProviderCapacityCacheInvalidator interface {
	InvalidateCapacityCache(region string)
}

type providerQuotaLatchEntry struct {
	recordedAt time.Time
	expiresAt  time.Time
	// throttled marks a refusal for too many recent requests. Free capacity
	// proves nothing about it, so only time ends it.
	throttled bool
}

// ProviderCapacityLatch records recent cross-tenant provider.quota rejections
// in memory so other tenants see unavailability immediately even when the
// provider offers no contract quota API. An entry holds for one region: a full
// one says nothing about another. An entry without a region holds everywhere.
type ProviderCapacityLatch struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[providerLatchScope]providerQuotaLatchEntry
}

type providerLatchScope struct{ provider, region string }

func latchScope(providerID, region string) providerLatchScope {
	return providerLatchScope{
		provider: strings.ToLower(strings.TrimSpace(providerID)),
		region:   strings.ToLower(strings.TrimSpace(region)),
	}
}

func newProviderCapacityLatch(ttl time.Duration) *ProviderCapacityLatch {
	if ttl <= 0 {
		ttl = defaultProviderQuotaLatchTTL
	}
	return &ProviderCapacityLatch{
		ttl:     ttl,
		entries: make(map[providerLatchScope]providerQuotaLatchEntry),
	}
}

// RecordQuotaExhausted marks providerID unavailable in the region until at+ttl.
func (l *ProviderCapacityLatch) RecordQuotaExhausted(providerID, region string, at time.Time) {
	if l != nil {
		l.record(latchScope(providerID, region), at, l.ttl, false)
	}
}

// RecordThrottled marks providerID unavailable while it refuses creates for too
// many recent requests. It counts them, and checks the credential, for the
// whole account, so the mark holds in every region.
func (l *ProviderCapacityLatch) RecordThrottled(providerID string, at time.Time) {
	if l != nil {
		l.record(latchScope(providerID, ""), at, providerThrottleLatchTTL, true)
	}
}

func (l *ProviderCapacityLatch) record(scope providerLatchScope, at time.Time, ttl time.Duration, throttled bool) {
	if scope.provider == "" {
		return
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC()
	entry := providerQuotaLatchEntry{recordedAt: at, expiresAt: at.Add(ttl), throttled: throttled}
	l.mu.Lock()
	defer l.mu.Unlock()
	if existing, ok := l.entries[scope]; ok && at.Before(existing.expiresAt) {
		// Neither refusal ends the other one early.
		entry.throttled = entry.throttled || existing.throttled
		if existing.expiresAt.After(entry.expiresAt) {
			entry.expiresAt = existing.expiresAt
		}
		if existing.recordedAt.After(entry.recordedAt) {
			entry.recordedAt = existing.recordedAt
		}
	}
	l.entries[scope] = entry
}

// ClearBefore removes the quota latch of the region if it was recorded before
// checkedAt.
func (l *ProviderCapacityLatch) ClearBefore(providerID, region string, checkedAt time.Time) {
	if l == nil || checkedAt.IsZero() {
		return
	}
	checkedAt = checkedAt.UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, scope := range []providerLatchScope{latchScope(providerID, region), latchScope(providerID, "")} {
		if existing, ok := l.entries[scope]; ok && !existing.throttled && checkedAt.After(existing.recordedAt) {
			delete(l.entries, scope)
		}
	}
}

// Active reports whether an unexpired refusal holds in the region: its own or
// the one of the whole provider. With both it returns the stronger of each part.
func (l *ProviderCapacityLatch) Active(providerID, region string, now time.Time) (providerQuotaLatchEntry, bool) {
	if l == nil {
		return providerQuotaLatchEntry{}, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	var active providerQuotaLatchEntry
	for _, scope := range []providerLatchScope{latchScope(providerID, region), latchScope(providerID, "")} {
		entry, ok := l.entries[scope]
		if !ok {
			continue
		}
		if !now.Before(entry.expiresAt) {
			delete(l.entries, scope)
			continue
		}
		active.throttled = active.throttled || entry.throttled
		if entry.expiresAt.After(active.expiresAt) {
			active.expiresAt = entry.expiresAt
		}
		if entry.recordedAt.After(active.recordedAt) {
			active.recordedAt = entry.recordedAt
		}
	}
	return active, !active.expiresAt.IsZero()
}

// RecordProviderQuotaExhausted invalidates any cached live headroom snapshot
// first and then records a cross-tenant provider.quota latch so no in-flight
// probe started before the rejection can survive and clear the new latch.
func (r *Runtime) RecordProviderQuotaExhausted(providerID, region string, at time.Time) {
	if r == nil {
		return
	}
	providerID = strings.ToLower(strings.TrimSpace(providerID))
	if providerID == "" {
		return
	}
	if r.registry != nil {
		r.registry.invalidateCapacityCache(providerID, region)
	}
	if r.capacityLatch != nil {
		r.capacityLatch.RecordQuotaExhausted(providerID, region, at)
	}
}

// ObserveTerminalProvisionFailure inspects a terminal provision failure receipt
// in a provider-neutral, selfhost-safe way. A full provider trips the quota
// latch and cache invalidation of the region; one that refuses for too many recent requests
// or rejects the platform's credential is skipped until it can recover.
func (r *Runtime) ObserveTerminalProvisionFailure(
	record OperationRecord,
	next providerexecutor.Receipt,
	requests *AsyncRequestStore,
) {
	command := record.Command
	if r == nil || command.Operation != providerexecutor.OperationProvision ||
		next.Status != providerexecutor.StatusFailed || next.Reason == nil {
		return
	}
	reasonCode := strings.TrimSpace(next.Reason.Code)
	if reasonCode == providerexecutor.ReasonCodeProviderCleanupRequired && requests != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		request, ok, err := requests.Load(ctx, command.TenantID, command.OperationID)
		cancel()
		if err == nil && ok && request.FailureCode != "" {
			reasonCode = request.FailureCode
		}
	}
	occurredAt := next.IssuedAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = r.nowUTC()
	}
	switch reasonCode {
	case providerexecutor.ReasonCodeProviderQuota:
		r.RecordProviderQuotaExhausted(command.ProviderID, record.CreateRegion, occurredAt)
	case providerexecutor.ReasonCodeProviderRateLimit, providerexecutor.ReasonCodeProviderAuth:
		r.capacityLatch.RecordThrottled(command.ProviderID, occurredAt)
	}
}

// ReadCreateProtectionForOffering returns the tenant's create protection plus
// provider-wide managed server creation availability for the selected offering.
func (r *Runtime) ReadCreateProtectionForOffering(
	ctx context.Context,
	tenant, provider, region, offeringID string,
) (CreateProtection, error) {
	if r == nil || r.ledger == nil {
		return CreateProtection{}, ErrAdapterNotRegistered
	}
	_, provider, region, err := canonicalCreateScope(tenant, provider, region)
	if err != nil {
		return CreateProtection{}, err
	}
	offeringID = canonicalAvailabilityOffering(offeringID)

	configured := r.registry != nil && r.registry.hasPrimaryCreateRegion(provider)
	if !configured {
		if availability := r.unavailablePolicyAvailability(ctx, provider); availability != nil {
			return CreateProtection{
				ProviderID:           provider,
				Region:               region,
				State:                "ready",
				ReasonCode:           "create_ready",
				Recovery:             "none",
				Policy:               defaultCreateProtectionPolicy(),
				ProviderAvailability: availability,
			}, nil
		}
		return CreateProtection{}, ErrProfileUnavailable
	}

	resolvedRegion, err := r.registry.CanonicalCreateRegion(provider, offeringID, region)
	if err != nil {
		return CreateProtection{}, err
	}
	protection, err := ReadCreateProtection(ctx, r.ledger.db, tenant, provider, resolvedRegion)
	if err != nil {
		return CreateProtection{}, err
	}
	protection.ProviderAvailability = r.readProviderAvailability(ctx, provider, resolvedRegion, offeringID)
	return protection, nil
}

func defaultCreateProtectionPolicy() CreateProtectionPolicy {
	return CreateProtectionPolicy{
		Threshold:       createFailureThreshold,
		WindowSeconds:   int(createFailureWindow / time.Second),
		CooldownSeconds: int(createPauseDuration / time.Second),
	}
}

func canonicalAvailabilityOffering(offeringID string) string {
	offeringID = strings.TrimSpace(offeringID)
	if offeringID == "" {
		return string(serverruntime.RuntimeOfferingStandard)
	}
	return offeringID
}

func resolveAvailabilityPackage(provider, offeringID string) (monthlyruntime.ProviderPackage, error) {
	if provider == monthlyruntime.ProviderIONOS && offeringID == monthlyruntime.IONOSStandardMemoryExecutionOfferingID {
		return monthlyruntime.PackageForRecordedSKU(
			monthlyruntime.ProviderIONOS,
			string(serverruntime.RuntimeOfferingStandard),
			"Memory Cube S",
		)
	}
	return monthlyruntime.PackageForProvider(provider, offeringID)
}

func (r *Runtime) nowUTC() time.Time {
	if r != nil && r.now != nil {
		return r.now().UTC()
	}
	return time.Now().UTC()
}

// unavailablePolicyAvailability returns an unavailable projection only when a
// known managed provider is disabled by global kill switch or static boot
// policy (for example missing provider custody), while leaving unknown provider
// names to return ErrProfileUnavailable.
func (r *Runtime) unavailablePolicyAvailability(ctx context.Context, provider string) *ProviderAvailability {
	now := r.nowUTC()
	if r.abuseGuardrails.CreateDisabled {
		if r.isKnownManagedProvider(provider) {
			return &ProviderAvailability{
				State:      ProviderAvailabilityUnavailable,
				ReasonCode: ProviderAvailabilityReasonCreateDisabled,
				CheckedAt:  &now,
			}
		}
	}
	if r.providerCreates != nil {
		if err := r.providerCreates.RequireProviderCreate(ctx, provider); err != nil {
			var blocked ProviderCreateBlockedError
			if errors.As(err, &blocked) && r.isKnownManagedProvider(provider) {
				return &ProviderAvailability{
					State:      ProviderAvailabilityUnavailable,
					ReasonCode: publicProviderCreateReason(blocked.ReasonCode),
					CheckedAt:  &now,
				}
			}
		}
	}
	return nil
}

func (r *Runtime) isKnownManagedProvider(provider string) bool {
	if _, ok := AdapterDescriptorForProvider(provider); ok {
		return true
	}
	if static, ok := r.providerCreates.(StaticProviderCreatePolicy); ok {
		_, exists := static[provider]
		return exists
	}
	return false
}

func (r *Runtime) readProviderAvailability(
	ctx context.Context,
	provider, region, offeringID string,
) *ProviderAvailability {
	now := r.nowUTC()
	if r.abuseGuardrails.CreateDisabled {
		return &ProviderAvailability{
			State:      ProviderAvailabilityUnavailable,
			ReasonCode: ProviderAvailabilityReasonCreateDisabled,
			CheckedAt:  &now,
		}
	}
	if r.providerCreates != nil {
		if err := r.providerCreates.RequireProviderCreate(ctx, provider); err != nil {
			var blocked ProviderCreateBlockedError
			if errors.As(err, &blocked) {
				return &ProviderAvailability{
					State:      ProviderAvailabilityUnavailable,
					ReasonCode: publicProviderCreateReason(blocked.ReasonCode),
					CheckedAt:  &now,
				}
			}
		}
	}

	if checker := r.registry.capacityChecker(provider); checker != nil {
		pkg, pkgErr := resolveAvailabilityPackage(provider, offeringID)
		if pkgErr == nil {
			req := ProviderCapacityRequirement{
				OfferingID: offeringID,
				Region:     region,
				VCPUs:      pkg.VCPUs,
				MemoryMB:   pkg.MemoryMB,
				DiskGB:     pkg.DiskGB,
				DynamicIPs: 1,
			}
			result, probeErr := checker(ctx, req)
			if probeErr == nil {
				checkedAt := result.CheckedAt.UTC()
				if checkedAt.IsZero() {
					checkedAt = now
				}
				if !result.Available {
					reason := strings.TrimSpace(result.ReasonCode)
					if reason == "" {
						reason = ProviderAvailabilityReasonCapacityExhausted
					}
					return &ProviderAvailability{
						State:      ProviderAvailabilityUnavailable,
						ReasonCode: reason,
						CheckedAt:  &checkedAt,
					}
				}
				// A live probe strictly newer than the last quota failure proves
				// provider headroom recovered (for example after a quota increase).
				if entry, latched := r.capacityLatch.Active(provider, region, now); latched {
					if result.ReachabilityOnly || entry.throttled || !checkedAt.After(entry.recordedAt) {
						retryAt := entry.expiresAt
						return &ProviderAvailability{
							State:      ProviderAvailabilityUnavailable,
							ReasonCode: ProviderAvailabilityReasonCapacityExhausted,
							CheckedAt:  &checkedAt,
							RetryAt:    &retryAt,
						}
					}
					r.capacityLatch.ClearBefore(provider, region, checkedAt)
				}
				return &ProviderAvailability{
					State:     ProviderAvailabilityAvailable,
					CheckedAt: &checkedAt,
				}
			}
			if entry, latched := r.capacityLatch.Active(provider, region, now); latched {
				retryAt := entry.expiresAt
				return &ProviderAvailability{
					State:      ProviderAvailabilityUnavailable,
					ReasonCode: ProviderAvailabilityReasonCapacityExhausted,
					CheckedAt:  &now,
					RetryAt:    &retryAt,
				}
			}
			return &ProviderAvailability{
				State:      ProviderAvailabilityUnknown,
				ReasonCode: ProviderAvailabilityReasonCheckUnavailable,
				CheckedAt:  &now,
			}
		}
	}

	if entry, latched := r.capacityLatch.Active(provider, region, now); latched {
		retryAt := entry.expiresAt
		return &ProviderAvailability{
			State:      ProviderAvailabilityUnavailable,
			ReasonCode: ProviderAvailabilityReasonCapacityExhausted,
			CheckedAt:  &now,
			RetryAt:    &retryAt,
		}
	}
	return &ProviderAvailability{
		State:     ProviderAvailabilityUnknown,
		CheckedAt: &now,
	}
}
