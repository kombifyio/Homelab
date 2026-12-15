// Journey D's fresh-tenant Guard admission reader (platform-7rni.6.17.1.4).
//
// The paid journey registers a new person and organization each run, so the
// standing shared Guard a runtime-RIL journey selects can never execute it. The
// product's own answer is a Guard admitted to that fresh tenant: a managed
// runtime admission of the tenant, the Guard serving it, and the decisions taken
// through it. Cloud cancels and deletes the customer, so nothing tenant-scoped
// survives for the reader; this file keeps the product's own observation of that
// admission under the correlation the person's own read declared, and serves it
// after the deletion.
//
// The observation is addressed by the runtime server the terminal run actually
// executed on, never by "the tenant's newest target", so it can never describe a
// different executor.
//
// The payload is a closed, field-by-field projection. It carries the opaque
// references Cloud signed, Homelab's own opaque lease/Guard/server references,
// closed state names and counts - never a tenant identifier, a host name, an
// address, a credential or anything a deleted tenant could be reconstructed
// from. It asserts no cleanup: the target's lease validity is an authorization
// bound, and the one release it reports is the decommission the product
// observed.
package journal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/secrets"
)

const (
	// GuardObservationKind identifies the stored Guard admission payload.
	GuardObservationKind = "homelab.journey-d-guard-admission/v1"
)

// GuardAdmission is the product's own record of the Guard its fresh paid tenant
// executed through.
type GuardAdmission struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	Revision      string `json:"revision"`
	CorrelationID string `json:"correlation_id"`
	// ManagedRuntime is true when the executed server is backed by that
	// person's own managed runtime admission. Any other shape is not recorded.
	ManagedRuntime bool `json:"managed_runtime"`
	// StandingTenant is always false: an admission whose lease belongs to
	// another subject is refused, so no standing tenant is ever observed.
	StandingTenant bool            `json:"standing_tenant"`
	Target         GuardTarget     `json:"target"`
	Guard          GuardEnrollment `json:"guard"`
	Native         GuardNative     `json:"native"`
	Release        GuardRelease    `json:"release"`
}

// GuardTarget is the managed runtime admission the Guard serves.
type GuardTarget struct {
	RunRef string `json:"run_ref,omitempty"`
	// Ref is Opaque of the admitted lease id.
	Ref      string `json:"ref"`
	Offering string `json:"offering"`
	State    string `json:"state"`
	// AdmittedAt is the lease's own creation time.
	AdmittedAt string `json:"admitted_at"`
	// ValidUntil is the lease's authorization bound. It is not a cleanup
	// commitment: the product renews a managed lease while it serves.
	ValidUntil string `json:"valid_until,omitempty"`
}

// GuardEnrollment is the Guard the product serves that target with.
type GuardEnrollment struct {
	// Ref is Opaque of the Guard (worker) identity the runtime reports.
	Ref string `json:"ref"`
	// ServerRef is Opaque of the runtime server the executed run named.
	ServerRef       string `json:"server_ref"`
	Enrolled        bool   `json:"enrolled"`
	ConnectionState string `json:"connection_state"`
	LifecycleState  string `json:"lifecycle_state"`
}

// GuardNative counts the governed decisions that went through this tenant.
type GuardNative struct {
	// Approved counts the cards that reached a terminal status.
	Approved int `json:"approved"`
	// DeniedNoSideEffect counts the natively denied cards with no executing
	// transition: a denial that produced no side effect.
	DeniedNoSideEffect int `json:"denied_no_side_effect"`
	// Executions and Completions are the person's own transition-audit counts.
	Executions  int `json:"executions"`
	Completions int `json:"completions"`
}

// GuardRelease is the release the product observed, if any.
type GuardRelease struct {
	CapacityReleased bool   `json:"capacity_released"`
	AbsenceRef       string `json:"absence_ref,omitempty"`
	// Observed is true only when the runtime server itself reports the
	// decommission, with its own evidence time.
	Observed   bool   `json:"observed"`
	ReleasedAt string `json:"released_at,omitempty"`
}

// GuardRecord is one correlation's Guard admission.
type GuardRecord struct {
	Binding    Binding         `json:"binding"`
	Guard      json.RawMessage `json:"guard,omitempty"`
	ObservedAt time.Time       `json:"observed_at"`
	ExpiresAt  time.Time       `json:"expires_at"`
}

// ObserveGuard records the Guard admission of the live correlation of the
// tenant's own person, for the runtime server one terminal run executed on. A
// tenant without a binding, or a server without an admission of that person's
// own, records nothing: the journal never invents an admission and never
// substitutes a standing tenant.
func (s *Store) ObserveGuard(ctx context.Context, tenantID, ownerID, serverID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	tenantID, ownerID, serverID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID), strings.TrimSpace(serverID)
	if tenantID == "" || ownerID == "" || serverID == "" {
		return nil
	}
	binding, err := s.bindingFor(ctx, Opaque(ownerID), Opaque(tenantID))
	if err != nil || binding == nil {
		return err
	}
	return s.observeGuard(ctx, binding, tenantID, ownerID, serverID)
}

func (s *Store) observeGuard(ctx context.Context, binding *Binding, tenantID, ownerID, serverID string) error {
	admission, err := s.projectGuardAdmission(ctx, tenantID, ownerID, serverID, binding.CorrelationID)
	if err != nil {
		return err
	}
	// The executed server carries no admission of this person's own: the
	// correlation has no executor evidence, and a snapshot of another target
	// must not survive as if it were this run's executor.
	if admission == nil {
		_, err = s.db.ExecContext(ctx, `DELETE FROM journey_d_guard_admissions WHERE correlation_id = $1`, binding.CorrelationID)
		return err
	}
	return s.saveGuardAdmission(ctx, binding, admission)
}

// ObserveGuardCleanup retains only the product's confirmed absence reference
// after native reconciliation, before tenant erasure can remove its ledger.
func (s *Store) ObserveGuardCleanup(ctx context.Context, tenantID, ownerID, serverID, absenceRef string) error {
	if s == nil || s.db == nil || !strings.HasPrefix(absenceRef, "provider-evidence://") {
		return nil
	}
	binding, err := s.bindingFor(ctx, Opaque(ownerID), Opaque(tenantID))
	if err != nil || binding == nil {
		return err
	}
	admission, err := s.projectGuardAdmission(ctx, tenantID, ownerID, serverID, binding.CorrelationID)
	if err != nil || admission == nil {
		return err
	}
	if !admission.Release.Observed {
		return errors.New("journey journal: native release not observed")
	}
	admission.Release.CapacityReleased = true
	admission.Release.AbsenceRef = Opaque(absenceRef)
	return s.saveGuardAdmission(ctx, binding, admission)
}

func (s *Store) saveGuardAdmission(ctx context.Context, binding *Binding, admission *GuardAdmission) error {
	payload, err := json.Marshal(admission)
	if err != nil {
		return err
	}
	// The payload is secret-scanned before it is stored, so a secret-shaped
	// identifier refuses the observation rather than reaching the table, the
	// response or an artifact.
	if scanned := secrets.Redact(string(payload)); scanned != string(payload) {
		return errors.New("journey journal: the guard admission is secret-shaped")
	}
	now := s.now()
	if _, err = s.db.ExecContext(ctx, `
		INSERT INTO journey_d_guard_admissions
			(correlation_id, candidate_id, cloud_run_id, person_ref, tenant_ref, observed_at, expires_at, payload_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (correlation_id) DO UPDATE SET
			observed_at = EXCLUDED.observed_at, expires_at = EXCLUDED.expires_at,
   payload_json = CASE
    WHEN journey_d_guard_admissions.payload_json #>> '{target,ref}' = EXCLUDED.payload_json #>> '{target,ref}'
      AND journey_d_guard_admissions.payload_json #>> '{release,capacity_released}' = 'true'
    THEN jsonb_set(EXCLUDED.payload_json, '{release}', (EXCLUDED.payload_json -> 'release') ||
      jsonb_build_object('capacity_released', true, 'absence_ref', journey_d_guard_admissions.payload_json #>> '{release,absence_ref}'))
    ELSE EXCLUDED.payload_json END`,
		binding.CorrelationID, binding.CandidateID, binding.CloudRunID,
		binding.PersonRef, binding.TenantRef, now, now.Add(s.retention), payload); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM journey_d_guard_admissions WHERE expires_at <= $1`, now)
	return err
}

// ReadGuard returns the live Guard admission of one correlation. Selectors
// other than the correlation are verified against the stored binding, so a
// reader cannot address another person's evidence with a guessed correlation.
func (s *Store) ReadGuard(ctx context.Context, selector Binding) (*GuardRecord, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("journey journal: database not configured")
	}
	stored, err := s.bindingByCorrelation(ctx, selector.CorrelationID)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, nil
	}
	if stored.CandidateID != selector.CandidateID || stored.PersonRef != selector.PersonRef ||
		stored.TenantRef != selector.TenantRef || !sameCloudRun(stored.CloudRunID, selector.CloudRunID) {
		return nil, ErrBindingMismatch
	}
	record := &GuardRecord{Binding: *stored}
	// The admission is addressed by the binding's own identity selectors as well
	// as the correlation, so a later holder of the correlation can never read an
	// earlier person's admission.
	var payload []byte
	err = s.db.QueryRowContext(ctx,
		`SELECT observed_at, expires_at, payload_json FROM journey_d_guard_admissions
		 WHERE correlation_id = $1 AND expires_at > $2
		   AND person_ref = $3 AND tenant_ref = $4 AND candidate_id = $5`,
		selector.CorrelationID, s.now(),
		stored.PersonRef, stored.TenantRef, stored.CandidateID).Scan(&record.ObservedAt, &record.ExpiresAt, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return record, nil
	}
	if err != nil {
		return nil, err
	}
	record.Guard = json.RawMessage(payload)
	return record, nil
}

// projectGuardAdmission reads the admission of the exact runtime server one
// terminal run executed on, inside that person's own tenant transaction. It
// returns nil when that server carries no admission of the person's own.
func (s *Store) projectGuardAdmission(
	ctx context.Context, tenantID, ownerID, serverID, correlationID string,
) (*GuardAdmission, error) {
	tx, err := tenantcontext.Begin(ctx, s.db, nil, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var workerID, leaseID, lifecycleState, connectionState string
	var decommissionedAt sql.NullTime
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(worker_id, ''), COALESCE(lease_id, ''), lifecycle_state, connection_state, decommissioned_at
		FROM servers
		WHERE tenant_id = $1 AND owner_subject_id = $2 AND id = $3`,
		tenantID, ownerID, serverID).
		Scan(&workerID, &leaseID, &lifecycleState, &connectionState, &decommissionedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if leaseID == "" {
		// A server with no lease of its own was never an admission.
		return nil, nil
	}

	var subjectID, offering, leaseState, leaseValidity, runID string
	var leaseCreated time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT subject_id,
		       COALESCE(NULLIF(lease_json #>> '{metadata,runtime_offering_id}', ''), ''),
		       desired_state, created_at,
		       COALESCE(NULLIF(lease_json ->> 'valid_until', ''), ''),
 COALESCE(lease_json #>> '{metadata,managed_run_id}', '')
		FROM techstack_vm_leases
		WHERE tenant_id = $1 AND id = $2`, tenantID, leaseID).
		Scan(&subjectID, &offering, &leaseState, &leaseCreated, &leaseValidity, &runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// An admission whose lease does not belong to the person the correlation
	// binds is never observed: a fresh paid customer executes on its own target,
	// never on a standing one.
	if subjectID != ownerID || offering == "" || runID != correlationID {
		return nil, nil
	}

	native, err := s.guardNative(ctx, tx, tenantID, ownerID)
	if err != nil {
		return nil, err
	}

	admission := &GuardAdmission{
		SchemaVersion:  1,
		Kind:           GuardObservationKind,
		Revision:       s.revision,
		CorrelationID:  correlationID,
		ManagedRuntime: true,
		// Reaching this point already refused every lease of another subject.
		StandingTenant: false,
		Target: GuardTarget{
			Ref:        Opaque(leaseID),
			RunRef:     Opaque(runID),
			Offering:   offering,
			State:      leaseState,
			AdmittedAt: leaseCreated.UTC().Format(time.RFC3339Nano),
			ValidUntil: leaseValidity,
		},
		Guard: GuardEnrollment{
			Ref:             opaqueOrEmpty(workerID),
			ServerRef:       Opaque(serverID),
			Enrolled:        workerID != "",
			ConnectionState: connectionState,
			LifecycleState:  lifecycleState,
		},
		Native: native,
		Release: GuardRelease{
			// Only the server's own decommission, with its own evidence time,
			// counts as an observed release.
			Observed: lifecycleState == "decommissioned" && decommissionedAt.Valid,
		},
	}
	if admission.Release.Observed {
		admission.Release.ReleasedAt = decommissionedAt.Time.UTC().Format(time.RFC3339Nano)
	}
	return admission, nil
}

// guardNative counts the person's governed decisions from the append-only card
// audit: an approval that reached a terminal status, a native denial that never
// executed, and the executions and completions themselves.
func (s *Store) guardNative(ctx context.Context, tx *sql.Tx, tenantID, ownerID string) (GuardNative, error) {
	var native GuardNative
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE status IN ('completed', 'failed')),
		       COUNT(*) FILTER (WHERE status = 'denied' AND NOT EXISTS (
		           SELECT 1 FROM ril_action_transition_audit a
		           WHERE a.tenant_id = c.tenant_id AND a.action_card_id = c.id AND a.to_status = 'executing'))
		FROM ril_action_cards c
		WHERE c.tenant_id = $1 AND c.owner_subject_id = $2`, tenantID, ownerID).
		Scan(&native.Approved, &native.DeniedNoSideEffect); err != nil {
		return GuardNative{}, err
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE a.to_status = 'executing'),
		       COUNT(*) FILTER (WHERE a.to_status IN ('completed', 'failed'))
		FROM ril_action_transition_audit a
		JOIN ril_action_cards c ON c.tenant_id = a.tenant_id AND c.id = a.action_card_id
		WHERE c.tenant_id = $1 AND c.owner_subject_id = $2`, tenantID, ownerID).
		Scan(&native.Executions, &native.Completions); err != nil {
		return GuardNative{}, err
	}
	return native, nil
}

// opaqueOrEmpty redacts an identifier, leaving an absent one absent.
func opaqueOrEmpty(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return Opaque(strings.TrimSpace(value))
}
