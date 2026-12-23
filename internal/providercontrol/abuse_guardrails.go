package providercontrol

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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

	// MaxManagedDailyCreateExceptionLimit bounds the daily creation limit of an
	// operator-named account (D-2026-12-21-03): enough for the IONOS and the
	// Centron go-live journey plus one retry each on one shared account.
	MaxManagedDailyCreateExceptionLimit = 4
	// MaxManagedDailyCreateExceptions bounds how many accounts operator
	// configuration may name.
	MaxManagedDailyCreateExceptions       = 4
	maxManagedDailyCreateExceptionIDBytes = 256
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
	// DailyCreateExceptions give exactly named accounts a bounded higher
	// DailyCreateLimit (D-2026-12-21-03). They come only from operator
	// configuration at composition, match the tenant and owner subject
	// exactly, never lower the limit and leave the kill switch and the
	// new-account ramp untouched.
	DailyCreateExceptions []ManagedDailyCreateException
}

// ManagedDailyCreateException names one exact account, a tenant and an owner
// subject, whose rolling daily Managed VPS creation limit is DailyCreateLimit.
type ManagedDailyCreateException struct {
	TenantID         string `json:"tenant_id"`
	OwnerSubjectID   string `json:"owner_subject_id"`
	DailyCreateLimit int    `json:"daily_create_limit"`
}

// ParseManagedDailyCreateExceptions reads the operator configuration of the
// named-account exceptions: a JSON array of objects with exactly tenant_id,
// owner_subject_id and daily_create_limit, each once and in this order. Empty
// input or "[]" means no exception; anything malformed is an error, so
// composition fails boot. The input must equal its canonical encoding apart
// from insignificant whitespace, because encoding/json accepts duplicate and
// case-variant keys that could otherwise name another account.
func ParseManagedDailyCreateExceptions(raw string) ([]ManagedDailyCreateException, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	shapeErr := fmt.Errorf("%w: daily create exceptions must be one canonical JSON array of {tenant_id, owner_subject_id, daily_create_limit}", ErrInvalidRequest)
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.DisallowUnknownFields()
	var entries []ManagedDailyCreateException
	if err := decoder.Decode(&entries); err != nil || entries == nil {
		return nil, shapeErr
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, shapeErr
	}
	var compact, canonical bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		return nil, shapeErr
	}
	encoder := json.NewEncoder(&canonical)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(entries); err != nil ||
		!bytes.Equal(compact.Bytes(), bytes.TrimSuffix(canonical.Bytes(), []byte("\n"))) {
		return nil, shapeErr
	}
	if err := validateManagedDailyCreateExceptions(entries); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return entries, nil
}

func validateManagedDailyCreateExceptions(entries []ManagedDailyCreateException) error {
	if len(entries) > MaxManagedDailyCreateExceptions {
		return fmt.Errorf("%w: at most %d daily create exceptions are allowed", ErrInvalidRequest, MaxManagedDailyCreateExceptions)
	}
	seen := make(map[[2]string]struct{}, len(entries))
	for index, entry := range entries {
		if !validManagedDailyCreateExceptionID(entry.TenantID) || !validManagedDailyCreateExceptionID(entry.OwnerSubjectID) {
			return fmt.Errorf("%w: daily create exception %d needs an exact non-empty tenant_id and owner_subject_id", ErrInvalidRequest, index)
		}
		if entry.DailyCreateLimit < 2 || entry.DailyCreateLimit > MaxManagedDailyCreateExceptionLimit {
			return fmt.Errorf("%w: daily create exception %d daily_create_limit must be from 2 to %d", ErrInvalidRequest, index, MaxManagedDailyCreateExceptionLimit)
		}
		key := [2]string{entry.TenantID, entry.OwnerSubjectID}
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("%w: daily create exception %d repeats an account", ErrInvalidRequest, index)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func validManagedDailyCreateExceptionID(value string) bool {
	if value == "" || len(value) > maxManagedDailyCreateExceptionIDBytes || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r == utf8.RuneError || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return utf8.ValidString(value)
}

// dailyCreateLimitFor is the rolling daily creation limit of one exact
// account: the operator-named exception when it is higher than the global
// limit, the global limit otherwise. A disabled global limit stays disabled.
func (g AbuseGuardrails) dailyCreateLimitFor(tenantID, ownerSubjectID string) int {
	limit := g.DailyCreateLimit
	if limit <= 0 {
		return limit
	}
	for _, exception := range g.DailyCreateExceptions {
		if exception.TenantID == tenantID && exception.OwnerSubjectID == ownerSubjectID &&
			exception.DailyCreateLimit > limit {
			return exception.DailyCreateLimit
		}
	}
	return limit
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
	if err := validateManagedDailyCreateExceptions(g.DailyCreateExceptions); err != nil {
		return AbuseGuardrails{}, err
	}
	g.DailyCreateExceptions = append([]ManagedDailyCreateException(nil), g.DailyCreateExceptions...)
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
//
// The daily limit counts servers, not attempts: a released order whose
// provision failed never became a server, whatever the release was recorded as.
// The order that gives way to this one, if any, is left out as well.
func requireManagedRuntimeAbuseGuardrailsTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID, givesWay string,
	grant normalizedCapacityGrant,
	guardrails AbuseGuardrails,
	held int,
) error {
	if dailyLimit := guardrails.dailyCreateLimitFor(tenantID, grant.ScopeID); dailyLimit > 0 {
		var recent int
		var oldest sql.NullTime
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*), min(reservation.reserved_at)
			FROM managed_runtime_capacity_reservations AS reservation
			WHERE reservation.tenant_id = $1
			  AND reservation.owner_subject_id = $2
			  AND reservation.reservation_origin = $3
			  AND reservation.policy_source = $4
			  AND reservation.lease_id <> $7
			  AND reservation.reserved_at > clock_timestamp() - make_interval(secs => $5::double precision)
			  AND NOT EXISTS (
			      SELECT 1
			      FROM managed_runtime_capacity_release_facts AS release
			      WHERE release.tenant_id = reservation.tenant_id
			        AND release.lease_id = reservation.lease_id
			        AND release.resource_generation_id = reservation.resource_generation_id
			        AND (release.release_authority = $6 OR EXISTS (
			            SELECT 1
			            FROM provider_operations AS provision
			            WHERE provision.tenant_id = reservation.tenant_id
			              AND provision.operation_id = reservation.operation_id
			              AND provision.operation = 'provision'
			              AND provision.status = 'failed'
			              AND provision.phase = 'failed'
			        ))
			  )
		`, tenantID, grant.ScopeID, managedRuntimeCapacityOrigin, CapacityDecisionSourceSignedRuntimeBudget,
			guardrails.DailyCreateWindow.Seconds(), managedRuntimeResourceFreeTeardown, givesWay,
		).Scan(&recent, &oldest); err != nil {
			return fmt.Errorf("providercontrol: count recent managed runtime creates: %w", err)
		}
		if recent >= dailyLimit {
			denial := &ManagedRuntimeAbuseGuardrailError{
				Guardrail: abuseGuardrailDaily, TenantID: tenantID, OwnerSubjectID: grant.ScopeID,
				Limit: dailyLimit, Window: guardrails.DailyCreateWindow,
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
