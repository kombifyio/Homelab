package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultManagedDailyCreateLimit and DefaultManagedNewAccountRampWindow are
	// the Pre-Beta values of D-2026-12-03-04 section 6.1: one Managed VPS
	// creation per account per day, and no second server on an account whose
	// first Managed VPS is younger than seven days.
	DefaultManagedDailyCreateLimit      = 1
	DefaultManagedDailyCreateWindow     = 24 * time.Hour
	DefaultManagedNewAccountRampWindow  = 7 * 24 * time.Hour
	managedRuntimeResourceFreeTeardown  = "resource_free_teardown"
	managedRuntimeAbuseReasonDaily      = "managed_runtime_daily_create_limit"
	managedRuntimeAbuseReasonNewAccount = "managed_runtime_new_account_ramp"
	managedRuntimeAbuseReasonKillSwitch = "managed_runtime_create_disabled"
)

var (
	// ErrManagedRuntimeDailyCreateLimitReached is returned before any native
	// write when the owner already created the allowed number of Managed VPS
	// servers inside the rolling creation window.
	ErrManagedRuntimeDailyCreateLimitReached = errors.New("providercontrol: managed runtime daily create limit reached")
	// ErrManagedRuntimeNewAccountRamp is returned before any native write when an
	// owner who already holds a Managed VPS asks for another one while the first
	// reservation is younger than the new-account ramp window.
	ErrManagedRuntimeNewAccountRamp = errors.New("providercontrol: managed runtime new account ramp")
	// ErrManagedRuntimeCreateKillSwitchActive is returned for every fresh
	// commercial Managed VPS admission while the operator panic switch is on.
	// Replays, polling and cleanup are never affected.
	ErrManagedRuntimeCreateKillSwitchActive = errors.New("providercontrol: managed runtime create kill switch active")
)

// AbuseGuardrails is the commercial SaaS Managed VPS abuse policy enforced at
// the authoritative PostgreSQL admission boundary. The zero value disables
// every guardrail; production composition enables them explicitly. They apply
// only to admissions whose capacity decision source is the signed runtime
// budget, so selfhost-oss, customer substrates, exact idempotency replays and
// support replacements are never blocked by them.
type AbuseGuardrails struct {
	// DailyCreateLimit is the number of native SaaS admissions allowed per owner
	// inside DailyCreateWindow. Zero disables the limit.
	DailyCreateLimit int
	// DailyCreateWindow defaults to 24h when DailyCreateLimit is positive.
	DailyCreateWindow time.Duration
	// NewAccountRampWindow denies a further admission while the owner holds at
	// least one Managed VPS and their earliest reservation is younger than the
	// window. Zero disables the ramp.
	NewAccountRampWindow time.Duration
	// CreateDisabled is the operator panic switch for fresh SaaS creates.
	CreateDisabled bool
}

// DefaultAbuseGuardrails returns the section 6.1 production policy.
func DefaultAbuseGuardrails() AbuseGuardrails {
	return AbuseGuardrails{
		DailyCreateLimit:     DefaultManagedDailyCreateLimit,
		DailyCreateWindow:    DefaultManagedDailyCreateWindow,
		NewAccountRampWindow: DefaultManagedNewAccountRampWindow,
	}
}

func (g AbuseGuardrails) normalize() (AbuseGuardrails, error) {
	if g.DailyCreateLimit < 0 || g.DailyCreateLimit > managedRuntimeCapacityMaxLimit ||
		g.DailyCreateWindow < 0 || g.NewAccountRampWindow < 0 {
		return AbuseGuardrails{}, fmt.Errorf("%w: abuse guardrails must not be negative", ErrInvalidRequest)
	}
	if g.DailyCreateLimit > 0 && g.DailyCreateWindow == 0 {
		g.DailyCreateWindow = DefaultManagedDailyCreateWindow
	}
	return g, nil
}

func (g AbuseGuardrails) enabled() bool {
	return g.CreateDisabled || g.DailyCreateLimit > 0 || g.NewAccountRampWindow > 0
}

// ManagedRuntimeAbuseGuardrailError is the typed, bounded denial for the
// commercial Managed VPS abuse guardrails. It carries only public policy facts
// and survives the execution-custody JSON boundary unchanged.
type ManagedRuntimeAbuseGuardrailError struct {
	// Guardrail is one of "daily_create_limit", "new_account_ramp",
	// "create_kill_switch".
	Guardrail      string        `json:"guardrail"`
	TenantID       string        `json:"tenant_id"`
	OwnerSubjectID string        `json:"owner_subject_id"`
	Limit          int           `json:"limit,omitempty"`
	Window         time.Duration `json:"window,omitempty"`
	// RetryAt is database time at which the guardrail stops denying this owner.
	// It is the zero time for the kill switch, which has no known end.
	RetryAt time.Time `json:"retry_at,omitempty"`
}

const (
	abuseGuardrailDaily      = "daily_create_limit"
	abuseGuardrailNewAccount = "new_account_ramp"
	abuseGuardrailKillSwitch = "create_kill_switch"
)

func (e *ManagedRuntimeAbuseGuardrailError) Error() string {
	if e == nil {
		return "providercontrol: managed runtime abuse guardrail"
	}
	return e.Unwrap().Error()
}

// Unwrap maps the typed denial back to its sentinel, including after a custody
// round trip that only restores the exported fields.
func (e *ManagedRuntimeAbuseGuardrailError) Unwrap() error {
	if e != nil {
		switch e.Guardrail {
		case abuseGuardrailDaily:
			return ErrManagedRuntimeDailyCreateLimitReached
		case abuseGuardrailNewAccount:
			return ErrManagedRuntimeNewAccountRamp
		case abuseGuardrailKillSwitch:
			return ErrManagedRuntimeCreateKillSwitchActive
		}
	}
	return errors.New("providercontrol: managed runtime abuse guardrail")
}

// StatusCode is the HTTP status clients receive: 429 for the creation rate,
// 403 for the new-account ramp and 503 for the operator kill switch.
func (e *ManagedRuntimeAbuseGuardrailError) StatusCode() int {
	switch e.Guardrail {
	case abuseGuardrailDaily:
		return http.StatusTooManyRequests
	case abuseGuardrailKillSwitch:
		return http.StatusServiceUnavailable
	default:
		return http.StatusForbidden
	}
}

// ReasonCode is the stable machine-readable denial reason.
func (e *ManagedRuntimeAbuseGuardrailError) ReasonCode() string {
	switch e.Guardrail {
	case abuseGuardrailDaily:
		return managedRuntimeAbuseReasonDaily
	case abuseGuardrailKillSwitch:
		return managedRuntimeAbuseReasonKillSwitch
	default:
		return managedRuntimeAbuseReasonNewAccount
	}
}

// Retryable reports whether waiting alone resolves the denial.
func (e *ManagedRuntimeAbuseGuardrailError) Retryable() bool {
	return e.Guardrail != abuseGuardrailKillSwitch
}

// PublicMessage is the short customer-facing title.
func (e *ManagedRuntimeAbuseGuardrailError) PublicMessage() string {
	switch e.Guardrail {
	case abuseGuardrailDaily:
		return "Managed server creation limit reached for today"
	case abuseGuardrailKillSwitch:
		return "New managed servers are temporarily unavailable"
	default:
		return "Additional managed servers are not yet available for this new account"
	}
}

// PublicDetails returns the bounded, customer-safe response details.
func (e *ManagedRuntimeAbuseGuardrailError) PublicDetails() map[string]any {
	details := map[string]any{
		"reason_code": e.ReasonCode(),
		"retryable":   e.Retryable(),
		"guardrail":   e.Guardrail,
	}
	if e.Limit > 0 {
		details["limit"] = e.Limit
	}
	if e.Window > 0 {
		details["window_seconds"] = int64(e.Window / time.Second)
	}
	if !e.RetryAt.IsZero() {
		details["retry_at"] = e.RetryAt.UTC().Format(time.RFC3339)
	}
	var body string
	var steps []string
	switch e.Guardrail {
	case abuseGuardrailDaily:
		body = "To protect the platform, an account can create a limited number of managed servers per day."
		steps = []string{"Retry after the time shown in retry_at.", "Contact kombify support if you need an exception."}
	case abuseGuardrailKillSwitch:
		body = "New managed server creation is paused while kombify handles an incident. Existing servers are not affected."
		steps = []string{"Retry later.", "Contact kombify support if this persists."}
	default:
		body = "To protect the platform, additional managed servers unlock after the first managed server of an account is seven days old."
		steps = []string{"Retry after the time shown in retry_at.", "Contact kombify support if you need an exception."}
	}
	details["user_guidance"] = map[string]any{"title": e.PublicMessage(), "body": body, "next_steps": steps}
	return details
}

// requireManagedRuntimeAbuseGuardrailsTx enforces the daily creation limit and
// the new-account ramp for one fresh commercial SaaS admission. held is the
// owner's current unreleased reservation count. It only reads, so the
// read-only preflight and the locked admission transaction share it.
func requireManagedRuntimeAbuseGuardrailsTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	grant normalizedCapacityGrant,
	guardrails AbuseGuardrails,
	held int,
) error {
	if guardrails.DailyCreateLimit > 0 {
		var recent int
		var oldest sql.NullTime
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*), min(reservation.reserved_at)
			FROM managed_runtime_capacity_reservations AS reservation
			WHERE reservation.tenant_id = $1
			  AND reservation.owner_subject_id = $2
			  AND reservation.reservation_origin = $3
			  AND reservation.policy_source = $4
			  AND reservation.reserved_at > clock_timestamp() - make_interval(secs => $5::double precision)
			  AND NOT EXISTS (
			      SELECT 1
			      FROM managed_runtime_capacity_release_facts AS release
			      WHERE release.tenant_id = reservation.tenant_id
			        AND release.lease_id = reservation.lease_id
			        AND release.resource_generation_id = reservation.resource_generation_id
			        AND release.release_authority = $6
			  )
		`, tenantID, grant.ScopeID, managedRuntimeCapacityOrigin, CapacityDecisionSourceSignedRuntimeBudget,
			guardrails.DailyCreateWindow.Seconds(), managedRuntimeResourceFreeTeardown,
		).Scan(&recent, &oldest); err != nil {
			return fmt.Errorf("providercontrol: count recent managed runtime creates: %w", err)
		}
		if recent >= guardrails.DailyCreateLimit {
			denial := &ManagedRuntimeAbuseGuardrailError{
				Guardrail: abuseGuardrailDaily, TenantID: tenantID, OwnerSubjectID: grant.ScopeID,
				Limit: guardrails.DailyCreateLimit, Window: guardrails.DailyCreateWindow,
			}
			if oldest.Valid {
				denial.RetryAt = oldest.Time.Add(guardrails.DailyCreateWindow)
			}
			return denial
		}
	}
	if guardrails.NewAccountRampWindow > 0 && held >= 1 {
		var earliest sql.NullTime
		if err := tx.QueryRowContext(ctx, `
			SELECT min(reservation.reserved_at)
			FROM managed_runtime_capacity_reservations AS reservation
			WHERE reservation.tenant_id = $1 AND reservation.owner_subject_id = $2
		`, tenantID, grant.ScopeID).Scan(&earliest); err != nil {
			return fmt.Errorf("providercontrol: read managed runtime account age: %w", err)
		}
		if earliest.Valid {
			var young bool
			if err := tx.QueryRowContext(ctx, `
				SELECT $1::timestamptz > clock_timestamp() - make_interval(secs => $2::double precision)
			`, earliest.Time, guardrails.NewAccountRampWindow.Seconds()).Scan(&young); err != nil {
				return fmt.Errorf("providercontrol: compare managed runtime account age: %w", err)
			}
			if young {
				return &ManagedRuntimeAbuseGuardrailError{
					Guardrail: abuseGuardrailNewAccount, TenantID: tenantID, OwnerSubjectID: grant.ScopeID,
					Window: guardrails.NewAccountRampWindow, RetryAt: earliest.Time.Add(guardrails.NewAccountRampWindow),
				}
			}
		}
	}
	return nil
}

// appliesTo reports whether the abuse guardrails govern this grant.
func (g AbuseGuardrails) appliesTo(grant normalizedCapacityGrant) bool {
	return g.enabled() && strings.TrimSpace(grant.DecisionSource) == CapacityDecisionSourceSignedRuntimeBudget
}

// RetryAfterSeconds is the whole number of seconds until RetryAt, rounded up,
// or zero when the end of the denial is unknown or already past.
func (e *ManagedRuntimeAbuseGuardrailError) RetryAfterSeconds() int64 {
	if e == nil || e.RetryAt.IsZero() {
		return 0
	}
	remaining := time.Until(e.RetryAt)
	if remaining <= 0 {
		return 0
	}
	return int64((remaining + time.Second - 1) / time.Second)
}
