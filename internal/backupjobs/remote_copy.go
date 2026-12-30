package backupjobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// PlanState is what an owner's plan says about the remote copy of a home.
type PlanState string

const (
	// PlanIncluded: the plan comes with the copy.
	PlanIncluded PlanState = "included"
	// PlanPaused: the plan is on hold, for example over an open payment. No new
	// copy is made and nothing is removed.
	PlanPaused PlanState = "paused"
	// PlanNone: no plan, or none that comes with the copy.
	PlanNone PlanState = "none"
)

// Copy states of a home, as stack_backup_schedules keeps them.
const (
	copyUnknown  = "unknown"
	copyNone     = string(PlanNone)
	copyIncluded = string(PlanIncluded)
	copyPaused   = string(PlanPaused)
	copyEnded    = "ended"
)

const (
	// CopyKeptAfterEnd is how long the copies stay readable once the plan
	// ended: the 30 days of terms 17.2 (D-2026-12-03-04, section 6.5).
	CopyKeptAfterEnd = 30 * 24 * time.Hour
	// EarlierStoreKept is how long the Owner can still open a store whose server
	// has lost its key; longer while the home has no other complete copy.
	EarlierStoreKept = 30 * 24 * time.Hour
	// CopyWaitsForRestore keeps new copies away from a home that is not on its
	// new server yet; a finished restore sets the next one itself.
	CopyWaitsForRestore = 365 * 24 * time.Hour
	// longestRhythm is the longest pause between two copies in any rhythm, with a
	// day for clocks that differ. Only CopyWaitsForRestore puts one off for longer.
	longestRhythm = 8 * 24 * time.Hour
	// termsMaxAge ends copies whose terms nobody could confirm any more.
	termsMaxAge = 7 * 24 * time.Hour

	// Copies start between 00:00 and 01:29 UTC, before the home's own backup
	// at 02:00 UTC.
	copySlotMinutes = 90

	runningCheckMin = 15 * time.Minute
	runningCheckMax = 2 * time.Hour

	// unreachableRetry bounds the wait of a Cloud server for its home server's
	// store (startWaitingCopies). Offline servers back off through copyPauses
	// (2h, 4h, 8h, then nextNight) using neverStartedCopies so they still retry
	// during the day without hammering the queue every two hours forever.
	unreachableRetry = 2 * time.Hour

	// denialNotIncluded denies a copy for a home whose plan has none.
	denialNotIncluded = "remote_copy_not_included"

	copyErrorWaitingForRelease = "waiting_for_release"
	copyErrorWaitingForHome    = "waiting_for_home"
	copyErrorServerUnreachable = "server_unreachable"
	maximumCopyError           = 1000
)

// copyPauses are the waits after the first, second and third failed (or
// never-started, on its own disjoint budget) copy since the last night slot.
// After the next failure in that budget the night slot comes, so each budget
// retries at most three times until then.
var copyPauses = [...]time.Duration{2 * time.Hour, 4 * time.Hour, 8 * time.Hour}

// Terms are the plan's terms for the remote copy.
type Terms struct {
	State       PlanState
	Cadence     Cadence
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	KeepYearly  int
	Photos      bool
	// MaxBytes is the optional fixed off-site storage cap in bytes
	// (D-2026-12-25-02: Pro 200 GB Beta / 500 GB regular). 0 means uncapped
	// (retention-limited).
	MaxBytes int64
}

// RemoteCopyTermsPayload is Cloud's wire response from
// GET /api/v1/internal/entitlements/budgets (scope entitlements.remote-copy:read).
type RemoteCopyTermsPayload struct {
	Subject           string                 `json:"subject"`
	RequestedTenantID string                 `json:"requested_tenant_id"`
	RequestID         string                 `json:"request_id"`
	State             string                 `json:"state"`
	Copy              *RemoteCopyTermsDetail `json:"copy"`
}

// RemoteCopyTermsDetail carries the included remote-copy policy from Cloud.
type RemoteCopyTermsDetail struct {
	Cadence     string `json:"cadence"`
	KeepDaily   int    `json:"keep_daily"`
	KeepWeekly  int    `json:"keep_weekly"`
	KeepMonthly int    `json:"keep_monthly"`
	KeepYearly  int    `json:"keep_yearly"`
	Photos      bool   `json:"photos"`
	MaxBytes    *int64 `json:"max_bytes,omitempty"`
}

// DecodeRemoteCopyTerms strictly decodes Cloud's remote-copy terms payload with
// DisallowUnknownFields so wire drift fails closed.
func DecodeRemoteCopyTerms(r io.Reader) (RemoteCopyTermsPayload, error) {
	var answer RemoteCopyTermsPayload
	decoder := json.NewDecoder(io.LimitReader(r, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&answer); err != nil {
		return RemoteCopyTermsPayload{}, fmt.Errorf("cloud remote copy terms answer is invalid: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return RemoteCopyTermsPayload{}, errors.New("cloud remote copy terms answer has trailing data")
	}
	return answer, nil
}

// ToTerms converts Cloud's wire payload into validated runtime Terms.
func (p RemoteCopyTermsPayload) ToTerms() (Terms, error) {
	terms := Terms{State: PlanState(p.State)}
	if terms.State != PlanIncluded {
		if err := terms.validate(); err != nil {
			return Terms{}, err
		}
		return terms, nil
	}
	if p.Copy == nil {
		return Terms{}, errors.New("cloud names no terms for the included remote copy")
	}
	terms.Cadence, terms.Photos = Cadence(p.Copy.Cadence), p.Copy.Photos
	terms.KeepDaily, terms.KeepWeekly, terms.KeepMonthly, terms.KeepYearly = p.Copy.KeepDaily, p.Copy.KeepWeekly, p.Copy.KeepMonthly, p.Copy.KeepYearly
	if p.Copy.MaxBytes != nil {
		if *p.Copy.MaxBytes < 0 {
			return Terms{}, errors.New("remote copy max_bytes cannot be negative")
		}
		terms.MaxBytes = *p.Copy.MaxBytes
	}
	if err := terms.validate(); err != nil {
		return Terms{}, err
	}
	return terms, nil
}

func (t Terms) validate() error {
	switch t.State {
	case PlanPaused, PlanNone:
		return nil
	case PlanIncluded:
	default:
		return fmt.Errorf("remote copy plan state %q is unknown", t.State)
	}
	if t.Cadence != CadenceDaily && t.Cadence != CadenceWeekly {
		return fmt.Errorf("remote copy cadence %q is not admissible", t.Cadence)
	}
	if t.KeepDaily < 0 || t.KeepWeekly < 0 || t.KeepMonthly < 0 || t.KeepYearly < 0 || t.KeepDaily+t.KeepWeekly+t.KeepMonthly+t.KeepYearly == 0 {
		return errors.New("remote copy retention keeps no copy")
	}
	if t.MaxBytes < 0 {
		return errors.New("remote copy max_bytes cannot be negative")
	}
	return nil
}
