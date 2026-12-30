package homeassistant

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

var (
	// ErrLocalReadConnected: the application has a confirmed local read. It is removed
	// before another one begins, so an offer never ends a working connection.
	ErrLocalReadConnected = errors.New("home Assistant local read is already connected")
	// ErrLocalReadNoOffer: there is no code of this owner for this installation.
	ErrLocalReadNoOffer = errors.New("home Assistant local read was not begun for this installation")
	// ErrLocalReadExpired: the offered code ran past its lifetime before connecting.
	ErrLocalReadExpired = errors.New("home Assistant local read offer has expired")
	// ErrLocalReadElsewhere: this Home Assistant already belongs to another application.
	ErrLocalReadElsewhere = errors.New("this Home Assistant is connected to another application")
	// ErrLocalReadIdentity: the server has not reported which Home Assistant this
	// application is, so nothing can prove that the code comes from it.
	ErrLocalReadIdentity = errors.New("the identity of this Home Assistant is not known")
	// ErrLocalReadOtherHome: the code comes from another Home Assistant than this application.
	ErrLocalReadOtherHome = errors.New("this code comes from another Home Assistant")
	// ErrLocalReadCode: the code is not whole, not for this connection or names no target.
	ErrLocalReadCode = errLocalReadCode
)

// LocalReadState is what the owner may see of a local read. It holds no key.
type LocalReadState struct {
	Offered  bool
	Expired  bool
	Endpoint string
	// Grant is set once this Home Assistant has given a signed answer.
	Grant *LocalReadGrant
}

type storedLocalRead struct {
	owner, server, container, keyEnc string
	endpoint, installation, grantRaw sql.NullString
	mark                             string
	narrow                           bool
	createdAt                        time.Time
	private                          ed25519.PrivateKey
	grant                            LocalReadGrant
}

// The offer and its eventual grant belong to the same decision. Keep the
// binding inside the encrypted value so it cannot survive a change of worker,
// installation, owner or adoption, even before Home Assistant has answered.
type localReadScope struct {
	Tenant, Owner, Stack, Service, Server, Worker, Container, Installation string
	Plan, DecidedAt                                                        string
}

type localReadOfferKey struct {
	Scope localReadScope
	PEM   string
}

// localReadScopeTx pins the live rows for one short decision. In particular,
// no transaction is held while asking Home Assistant over the network.
func localReadScopeTx(ctx context.Context, tx *sql.Tx, t AdoptedTarget) (localReadScope, error) {
	if t.TenantID == "" || t.OwnerID == "" || t.StackID == "" || t.ServiceID == "" ||
		t.ServerID == "" || t.WorkerID == "" || t.ContainerID == "" || !installationID.MatchString(t.InstallationIdentity) {
		return localReadScope{}, ErrLocalReadIdentity
	}
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT v.metadata_json FROM services v
		JOIN stacks st ON st.tenant_id = v.tenant_id AND st.id = v.stack_id
		JOIN servers s ON s.tenant_id = v.tenant_id AND s.id = v.server_id AND s.stack_id = st.id
		JOIN workers w ON w.tenant_id = s.tenant_id AND w.id = s.worker_id AND w.stack_id = st.id
		WHERE v.tenant_id=$1 AND v.id=$2 AND st.id=$3 AND s.id=$4 AND w.id=$5
			AND st.owner_subject_id=$6 AND s.owner_subject_id=$6 AND w.owner_subject_id=$6
			AND st.deleted_at IS NULL AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked')
			AND v.management_state='managed'
			AND v.metadata_json->'application_adoption'->>'status'='verified'
			AND v.metadata_json->'application_adoption'->>'profileRef'=$7
		FOR SHARE OF st, s, w, v NOWAIT`, t.TenantID, t.ServiceID, t.StackID, t.ServerID, t.WorkerID,
		t.OwnerID, stackkitcommand.HomeAssistantAdoptionProfile).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return localReadScope{}, ErrLocalReadNoOffer
	}
	if err != nil {
		return localReadScope{}, err
	}
	svc := &controlplane.ServiceRuntime{ID: t.ServiceID, TenantID: t.TenantID, StackID: t.StackID, ServerID: t.ServerID}
	if json.Unmarshal(raw, &svc.Metadata) != nil || !jobs.ApplicationConsentAllows(svc, t.TenantID, t.OwnerID, "verify") {
		return localReadScope{}, ErrLocalReadNoOffer
	}
	consent := jobs.ServiceApplicationConsent(svc)
	id, err := activeInventoryInstallationTx(ctx, tx, targetInventoryScope(t))
	if errors.Is(err, ErrInstallationUnproven) {
		return localReadScope{}, ErrLocalReadIdentity
	}
	if err != nil {
		return localReadScope{}, err
	}
	if id != t.InstallationIdentity || consent.InstallationIdentity != id || consent.ContainerID != t.ContainerID {
		return localReadScope{}, ErrLocalReadOtherHome
	}
	return localReadScope{Tenant: t.TenantID, Owner: t.OwnerID, Stack: t.StackID, Service: t.ServiceID,
		Server: t.ServerID, Worker: t.WorkerID, Container: t.ContainerID, Installation: id,
		Plan: consent.PlanDigest, DecidedAt: consent.DecidedAt.UTC().Format(time.RFC3339Nano)}, nil
}

// connected: Home Assistant has proven at this address that it holds the grant
// with intact installation identity and target binding.
func (r *storedLocalRead) connected() bool {
	return r != nil && r.keyEnc != "" && r.grantRaw.Valid && r.mark != "" &&
		r.endpoint.Valid && strings.TrimSpace(r.endpoint.String) != "" &&
		r.installation.Valid && installationID.MatchString(r.installation.String) &&
		r.grant.Installation == r.installation.String && r.grant.Grant != "" && r.grant.Key != "" && r.grant.named()
}

// provenanceMatches verifies both live binding provenance and exact Home
// Assistant installation identity (and endpoint when pinned on target).
func (r *storedLocalRead) provenanceMatches(t AdoptedTarget) bool {
	if !r.connected() || r.private == nil {
		return false
	}
	if !installationID.MatchString(t.InstallationIdentity) || r.installation.String != t.InstallationIdentity {
		return false
	}
	if wantEndpoint := strings.TrimSpace(t.Endpoint); wantEndpoint != "" && !SameEndpoint(r.endpoint.String, wantEndpoint) {
		return false
	}
	return true
}

func (r *storedLocalRead) offerExpired(now time.Time) bool {
	return r != nil && !r.connected() && r.keyEnc != "" && !r.createdAt.IsZero() &&
		!now.UTC().Before(r.createdAt.Add(localReadOfferLifetime))
}

// Keep the narrow-access tombstone visible even if the original decision
// has disappeared. Only an offer for the current installation yields a key.
func (s *EnrollmentStore) localReadTx(ctx context.Context, tx *sql.Tx, t AdoptedTarget, forUpdate bool) (*storedLocalRead, error) {
	// Lock for writes up front so two readers cannot deadlock upgrading
	// their shared locks when they both try to advance the same answer.
	lock := " FOR SHARE NOWAIT"
	if forUpdate {
		lock = " FOR UPDATE NOWAIT"
	}
	var r storedLocalRead
	err := tx.QueryRowContext(ctx, `SELECT owner_subject_id,server_id,container_id,key_enc,
		endpoint,installation,grant_json::text,mark,narrow_since IS NOT NULL,created_at
		FROM home_assistant_local_reads WHERE tenant_id=$1 AND service_id=$2`+lock,
		t.TenantID, t.ServiceID).Scan(&r.owner, &r.server, &r.container, &r.keyEnc,
		&r.endpoint, &r.installation, &r.grantRaw, &r.mark, &r.narrow, &r.createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.grantRaw.Valid {
		if err = json.Unmarshal([]byte(r.grantRaw.String), &r.grant); err != nil {
			return nil, err
		}
	}
	if r.keyEnc == "" || r.owner != t.OwnerID || r.server != t.ServerID || r.container != t.ContainerID {
		return &r, nil
	}
	scope, err := localReadScopeTx(ctx, tx, t)
	if errors.Is(err, ErrLocalReadNoOffer) || errors.Is(err, ErrLocalReadOtherHome) || errors.Is(err, ErrLocalReadIdentity) {
		return &r, nil
	}
	if err != nil {
		return nil, err
	}
	plain, err := s.Encryptor.Decrypt(r.keyEnc)
	if err != nil {
		return nil, err
	}
	var offer localReadOfferKey
	if json.Unmarshal([]byte(plain), &offer) != nil || offer.Scope != scope {
		return &r, nil
	}
	r.private, err = guardidentity.DecodePrivateKeyPEM([]byte(offer.PEM))
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *EnrollmentStore) localRead(ctx context.Context, target AdoptedTarget) (*storedLocalRead, error) {
	tx, err := s.transaction(ctx, target.TenantID)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return s.localReadTx(ctx, tx, target, false)
}

// OfferLocalRead begins a local read for exactly this installation and answers the code
// its owner takes to Home Assistant. It replaces an offer that led to nothing and one for
// another owner, server or container, which is not used any more.
func (s *EnrollmentStore) OfferLocalRead(ctx context.Context, target AdoptedTarget, now time.Time) (code string, until time.Time, err error) {
	if target.OwnerID == "" || target.StackID == "" || target.ServerID == "" || target.ServiceID == "" || target.ContainerID == "" {
		return "", time.Time{}, ErrUnauthorized
	}
	tx, err := s.transaction(ctx, target.TenantID)
	if err != nil {
		return "", time.Time{}, err
	}
	defer tx.Rollback()
	// Excludes the removal of the home, which clears the same row.
	if err = controlplane.LockLiveStackTx(ctx, tx, target.TenantID, target.StackID); err != nil {
		return "", time.Time{}, err
	}
	scope, err := localReadScopeTx(ctx, tx, target)
	if err != nil {
		return "", time.Time{}, err
	}
	existing, err := s.localReadTx(ctx, tx, target, true)
	if err != nil {
		return "", time.Time{}, err
	}
	previous := ""
	if existing != nil {
		if existing.provenanceMatches(target) {
			return "", time.Time{}, ErrLocalReadConnected
		}
		previous = existing.keyEnc
	}
	key, code, err := NewLocalReadOffer(now)
	if err != nil {
		return "", time.Time{}, err
	}
	pem, err := guardidentity.EncodePrivateKeyPEM(key)
	if err != nil {
		return "", time.Time{}, err
	}
	sealed, err := json.Marshal(localReadOfferKey{Scope: scope, PEM: string(pem)})
	if err != nil {
		return "", time.Time{}, err
	}
	encrypted, err := s.Encryptor.Encrypt(string(sealed))
	if err != nil {
		return "", time.Time{}, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO home_assistant_local_reads AS r(tenant_id,service_id,owner_subject_id,server_id,container_id,key_enc,created_at)
 VALUES($1,$2,$3,$4,$5,$6,$7)
 ON CONFLICT(tenant_id,service_id) DO UPDATE SET owner_subject_id=EXCLUDED.owner_subject_id,server_id=EXCLUDED.server_id,container_id=EXCLUDED.container_id,key_enc=EXCLUDED.key_enc,endpoint=NULL,installation=NULL,grant_json=NULL,mark='',created_at=EXCLUDED.created_at
 WHERE r.key_enc=$8`,
		target.TenantID, target.ServiceID, target.OwnerID, target.ServerID, target.ContainerID, encrypted, now.UTC(), previous)
	if err != nil {
		return "", time.Time{}, err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return "", time.Time{}, err
	} else if changed == 0 {
		return "", time.Time{}, ErrLocalReadNoOffer
	}
	return code, now.Add(localReadOfferLifetime), tx.Commit()
}

// AcceptLocalRead takes the code Home Assistant showed and asks at the address once. Only
// a signed answer of the Home Assistant that made the code connects it; until then the
// same code can be given again. The answer itself is not used.
//
// installation is what the server itself read from the adopted container. A person can have
// several homes with the same names, addresses and account; only this tells them apart.
func (s *EnrollmentStore) AcceptLocalRead(ctx context.Context, target AdoptedTarget, installation, endpoint, code string) (*LocalReadGrant, error) {
	if !installationID.MatchString(installation) || !installationID.MatchString(target.InstallationIdentity) {
		return nil, ErrLocalReadIdentity
	}
	if target.InstallationIdentity != installation {
		return nil, ErrLocalReadOtherHome
	}
	stored, err := s.localRead(ctx, target)
	if err != nil {
		return nil, err
	}
	if stored == nil || stored.private == nil {
		return nil, ErrLocalReadNoOffer
	}
	if !stored.connected() && stored.offerExpired(s.now()) {
		return nil, ErrLocalReadExpired
	}
	grant, err := AcceptLocalReadGrant(code, stored.private)
	if err != nil {
		return nil, err
	}
	if !grant.named() {
		return nil, ErrLocalReadCode
	}
	if grant.Installation != installation {
		return nil, ErrLocalReadOtherHome
	}
	client, err := NewLocalReadClient(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	if stored.connected() && (!stored.provenanceMatches(target) || stored.grant.Grant != grant.Grant ||
		!SameEndpoint(stored.endpoint.String, client.Endpoint())) {
		return nil, ErrLocalReadConnected
	}
	if target.Endpoint != "" && !SameEndpoint(target.Endpoint, client.Endpoint()) {
		return nil, ErrLocalReadOtherHome
	}
	// A code by itself proves no address. Store the grant and the first mark
	// together, only after an authenticated answer from this installation.
	marks := localReadMarks{store: s, target: target, grant: grant, endpoint: client.Endpoint(), keyEnc: stored.keyEnc}
	if _, err = client.ReadEffect(ctx, grant, stored.private, marks, localReadCheck("connect", grant.Grant)); err != nil {
		return nil, err
	}
	return &grant, nil
}

// RemoveLocalRead ends the local read on this side for good: key, address and mark go.
// It contacts nobody; the owner removes the entry in Home Assistant there. What stays of
// one that was connected is that no access token takes its place, see tokenClosedTx. Such a
// token keeps its rights in Home Assistant; only its owner can end it there.
func (s *EnrollmentStore) RemoveLocalRead(ctx context.Context, tenant, service string) error {
	tx, err := s.transaction(ctx, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = controlplane.EndHomeAssistantLocalReadTx(ctx, tx, tenant, service); err != nil {
		return err
	}
	return tx.Commit()
}

// tokenClosedTx reports that the owner once chose the local read for this application.
// Ending it asks for less access, so it never brings back a token that can do more.
func tokenClosedTx(ctx context.Context, tx *sql.Tx, target AdoptedTarget) (closed bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM home_assistant_local_reads WHERE tenant_id=$1 AND narrow_since IS NOT NULL AND (service_id=$2 OR (container_id=$3 AND $3<>'')))`, target.TenantID, target.ServiceID, target.ContainerID).Scan(&closed)
	return closed, err
}

// ReadLocalReadState shows what is stored for this installation. One that was begun for
// another owner, server, container, or installation identity, or whose offer expired,
// shows nothing and is not used either.
func (s *EnrollmentStore) ReadLocalReadState(ctx context.Context, target AdoptedTarget) (LocalReadState, error) {
	stored, err := s.localRead(ctx, target)
	if err != nil || stored == nil || stored.private == nil {
		return LocalReadState{}, err
	}
	if !stored.connected() {
		if stored.offerExpired(s.now()) {
			return LocalReadState{Expired: true}, nil
		}
		return LocalReadState{Offered: true}, nil
	}
	if !stored.provenanceMatches(target) {
		return LocalReadState{}, nil
	}
	return LocalReadState{Endpoint: stored.endpoint.String, Grant: &stored.grant}, nil
}

// LocalReadConnectionTx names the connected local read of target, and keeps it as it is
// until tx ends. It answers "" when there is none and never was one. One that is removed
// or bound to another owner, stack, server, worker, container or installation fails closed:
// nothing may stand in for it.
func (s *EnrollmentStore) LocalReadConnectionTx(ctx context.Context, tx *sql.Tx, target AdoptedTarget) (string, error) {
	stored, err := s.localReadTx(ctx, tx, target, false)
	if err != nil || stored == nil || (!stored.connected() && !stored.narrow) {
		return "", err
	}
	if !stored.provenanceMatches(target) {
		return "", ErrUnauthorized
	}
	// A new connection is another ciphertext. The mark changes with every read.
	sum := sha256.Sum256([]byte(strings.Join([]string{
		target.ServiceID, target.StackID, stored.owner, stored.server,
		target.WorkerID, stored.container, stored.installation.String,
		stored.keyEnc, stored.endpoint.String, stored.grantRaw.String,
	}, "\x00")))
	return "local-read:" + hex.EncodeToString(sum[:]), nil
}

// CheckLocalRead asks over the local read of target whether its expected effect has come
// again. It reports false when there never was a local read. Otherwise its result
// stands, also once it was removed: a broader connection never answers in its place.
//
// check names the case. Home Assistant remembers where each check began, so the first
// answer of a case is always no.
func (s *EnrollmentStore) CheckLocalRead(ctx context.Context, target AdoptedTarget, want *ExpectedEffect, check string) (FunctionalCheckResult, bool) {
	started := s.now()
	result := func(status FunctionalCheckStatus, class, reason string) (FunctionalCheckResult, bool) {
		at := s.now()
		return FunctionalCheckResult{Status: status, Classification: class, ReasonCode: reason, CheckedAt: at, DurationMS: at.Sub(started).Milliseconds(), ReadOnly: true}, true
	}
	if s == nil || s.DB == nil || s.Encryptor == nil || target.TenantID == "" || target.ServiceID == "" {
		return FunctionalCheckResult{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultFunctionalCheckTimeout)
	defer cancel()
	stored, err := s.localRead(ctx, target)
	switch {
	case err != nil:
		return lookupFailedResult(s.now()), true
	case stored == nil || (!stored.connected() && !stored.narrow):
		return FunctionalCheckResult{}, false
	case !stored.connected() || !stored.provenanceMatches(target):
		return result(FunctionalCheckNotRun, FunctionalCheckClassNotConfigured, "read_only_connection_unavailable")
	case !want.complete():
		return result(FunctionalCheckPending, FunctionalCheckClassUnproven, "home_assistant_no_expected_effect")
	case !stored.grant.covers(want):
		return result(FunctionalCheckPending, FunctionalCheckClassUnproven, "expected_effect_changed")
	}
	client, err := NewLocalReadClient(ctx, stored.endpoint.String)
	if err != nil {
		return result(FunctionalCheckPending, FunctionalCheckClassUnreachable, "home_assistant_unreachable")
	}
	defer client.Close()
	id := localReadCheck("case", check)
	shown, err := client.ReadEffect(ctx, stored.grant, stored.private, localReadMarks{store: s, target: target, grant: stored.grant, endpoint: stored.endpoint.String, keyEnc: stored.keyEnc}, id)
	switch {
	case errors.Is(err, ErrLocalReadConfirm):
		return result(FunctionalCheckPending, FunctionalCheckClassUnproven, "home_assistant_confirm_again")
	case errors.Is(err, ErrLocalReadLater):
		return result(FunctionalCheckPending, FunctionalCheckClassUnproven, "home_assistant_read_paused")
	case errors.Is(err, ErrLocalReadUnproven):
		return result(FunctionalCheckPending, FunctionalCheckClassUnproven, "home_assistant_answer_unproven")
	case err != nil:
		return result(FunctionalCheckPending, FunctionalCheckClassUnreachable, "home_assistant_unreachable")
	}
	res, _ := result(FunctionalCheckPending, FunctionalCheckClassUnproven, "home_assistant_effect_start_recorded")
	switch {
	case want.Start == nil:
		// First read of this case only establishes the durable start baseline.
	case shown:
		res.Status, res.Classification, res.ReasonCode = FunctionalCheckPassed, FunctionalCheckClassPassed, "functional_check_passed"
	default:
		res.ReasonCode = "home_assistant_no_effect_since_failure"
	}
	// Home Assistant keeps the real starting point to itself. This one only says that the
	// check of this case has begun there.
	res.Trace = &EffectTrace{Trigger: id, Automation: id, Device: id, At: res.CheckedAt}
	return res, true
}

// localReadCheck names one check without telling Home Assistant what it is about.
func localReadCheck(kind, of string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + of))
	return hex.EncodeToString(sum[:16])
}

// Value is the number of the granted target and what it measures.
func (g LocalReadGrant) Value() *EffectValue {
	if g.Amount == nil {
		return nil
	}
	return &EffectValue{Kind: effectDevices[entityDomain(g.DeviceEntityID)].value, Amount: *g.Amount}
}

// named reports whether the grant names a target Homelab itself would accept.
func (g LocalReadGrant) named() bool {
	return g.TriggerEntityID != g.DeviceEntityID && entityDomain(g.TriggerEntityID) != automationDomain &&
		entityDomain(g.AutomationEntityID) == automationDomain && effectDevices[entityDomain(g.DeviceEntityID)].accepts(g.State, g.Value())
}

func (g LocalReadGrant) covers(want *ExpectedEffect) bool {
	if g.TriggerEntityID != want.TriggerEntityID || g.AutomationEntityID != want.AutomationEntityID || g.DeviceEntityID != want.DeviceEntityID || g.State != want.State {
		return false
	}
	value := g.Value()
	if value == nil {
		return len(want.Attributes) == 0
	}
	return len(want.Attributes) == 1 && want.Attributes[value.Kind] == any(value.Amount)
}

type localReadMarks struct {
	store            *EnrollmentStore
	target           AdoptedTarget
	grant            LocalReadGrant
	endpoint, keyEnc string
}

func (m localReadMarks) current(r *storedLocalRead) error {
	if r == nil || r.private == nil || r.keyEnc != m.keyEnc || m.grant.Installation != m.target.InstallationIdentity {
		return ErrLocalReadNoOffer
	}
	if r.connected() {
		if !r.provenanceMatches(m.target) || r.grant.Grant != m.grant.Grant || r.grant.Key != m.grant.Key ||
			!SameEndpoint(r.endpoint.String, m.endpoint) {
			return ErrLocalReadNoOffer
		}
	} else if r.offerExpired(m.store.now()) {
		return ErrLocalReadExpired
	}
	return nil
}

func (m localReadMarks) Mark(ctx context.Context) (string, error) {
	stored, err := m.store.localRead(ctx, m.target)
	if err != nil {
		return "", err
	}
	if err = m.current(stored); err != nil {
		return "", err
	}
	return stored.mark, nil
}

func (m localReadMarks) Advance(ctx context.Context, from, to string) (bool, error) {
	tx, err := m.store.transaction(ctx, m.target.TenantID)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	stored, err := m.store.localReadTx(ctx, tx, m.target, true)
	if err != nil {
		return false, err
	}
	if err = m.current(stored); err != nil {
		return false, err
	}
	if stored.mark != from || to == "" || to == from {
		return false, nil
	}
	raw, err := json.Marshal(m.grant)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE home_assistant_local_reads SET
		endpoint=$5, installation=$6, grant_json=$7::jsonb, mark=$8, narrow_since=COALESCE(narrow_since,now())
		WHERE tenant_id=$1 AND service_id=$2 AND key_enc=$3 AND mark=$4`,
		m.target.TenantID, m.target.ServiceID, m.keyEnc, from, m.endpoint, m.grant.Installation, string(raw), to)
	if unique := (*pgconn.PgError)(nil); errors.As(err, &unique) && unique.Code == "23505" {
		return false, ErrLocalReadElsewhere
	}
	if err != nil {
		return false, err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
