package homeassistant

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
)

// The grant in the owner file covers a Home Assistant kombify only observes.
// Taking the installation over changes who acts on it, so from then on backup
// and isolated restore need the owner's own approval of exactly this scope. It
// follows from no observation, adoption or restart right, and ends with a
// withdrawal or any change of the scope.

// BackupApprovalWindow bounds how long an offered approval may be given.
const BackupApprovalWindow = 30 * time.Minute

const (
	ManagementObserved = "observed"
	ManagementAdopted  = "adopted"
	// ManagementUnclear is a source nobody can tell apart from a Home Assistant
	// kombify operates.
	ManagementUnclear = "unclear"

	BackupApprovalFileGrant = "file_grant"
	BackupApprovalRequired  = "required"
	BackupApprovalGiven     = "given"
	backupApprovalWithdrawn = "withdrawn"
	// backupUndecided only counts on: the grant of the owner file stays as it is,
	// but no offer from before can be approved.
	backupUndecided = "undecided"

	BackupApprovalMissing    = "backup_approval_missing"
	BackupApprovalSuperseded = "backup_approval_superseded"
	BackupApprovalWithdrawn  = "backup_approval_withdrawn"
	// BackupSourceUnclear refuses any approval and any effect while it is not
	// certain which container the copy would be made of.
	BackupSourceUnclear = "backup_source_unclear"
)

var (
	// ErrBackupApprovalChanged keeps an unfinished backup to the approval it began
	// under.
	ErrBackupApprovalChanged = errors.New("this backup began under another approval")
	ErrBackupOfferChanged    = errors.New("the offered backup approval is no longer current")
	ErrBackupOfferExpired    = errors.New("the time to approve this backup has run out")
)

// BackupNotApproved refuses a backup or restore the owner has not approved.
type BackupNotApproved struct{ Reason string }

func (e *BackupNotApproved) Error() string {
	return "the owner has not approved this backup: " + e.Reason
}

// ManagedInstallation is one Home Assistant kombify operates.
type ManagedInstallation struct {
	StackID, ServiceID, ContainerID, AdoptionID string
}

type BackupRestoreScope struct {
	BindingRef  string `json:"binding_ref"`
	ContainerID string `json:"container_id"`
}

// BackupScope is everything an approval depends on.
type BackupScope struct {
	StackID              string `json:"stack_id"`
	BindingRef           string `json:"binding_ref"`
	Address              string `json:"address"`
	ContainerID          string `json:"container_id,omitempty"`
	InstallationIdentity string `json:"installation_identity,omitempty"`
	Management           string `json:"management"`
	ServiceID            string `json:"service_id,omitempty"`
	AdoptionID           string `json:"adoption_id,omitempty"`
	// OtherServices are the operated Home Assistants an unclear source may be. One
	// in another person's stack is counted without naming it.
	OtherServices []string            `json:"other_services,omitempty"`
	BackupAgent   string              `json:"backup_agent"`
	Store         string              `json:"store"`
	StoreTarget   string              `json:"store_target"`
	RestoreTarget *BackupRestoreScope `json:"restore_target,omitempty"`
	Rights        []string            `json:"rights"`
}

// BackupApproval is the document a person approves.
type BackupApproval struct {
	BackupScope
	DecidedBy string `json:"decided_by"`
	// Revision counts the earlier decisions, withdrawals and disconnections, so no
	// offer from before one of them can be approved after it.
	Revision  int64      `json:"revision"`
	ApproveBy time.Time  `json:"approve_by"`
	Digest    string     `json:"digest"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// BackupApprovalState answers what is approved, or what could be.
type BackupApprovalState struct {
	Status   string         `json:"status"`
	Reason   string         `json:"reason_code,omitempty"`
	Approval BackupApproval `json:"approval"`
}

type backupDecision struct {
	Status   string          `json:"status"`
	Revision int64           `json:"revision"`
	Approval *BackupApproval `json:"approval,omitempty"`
}

func (a BackupApproval) digest() string {
	a.Digest, a.DecidedAt = "", nil
	raw, _ := json.Marshal(a)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// BindFiles takes over the operator file entries and holds the backup grant of
// each to the owner's approval and active installation identity proof.
func (s *EnrollmentStore) BindFiles(files []OwnerBinding) {
	s.Files = files
	for i := range files {
		b := &files[i]
		if b.Instance != nil && b.Instance.requiresObservedInstallation() && b.Instance.verifyInstallationFn == nil && s != nil && s.DB != nil {
			bound := *b
			b.Instance.verifyInstallationFn = func(ctx context.Context) (string, error) {
				return verifyBindingInstallation(ctx, s.DB, &bound, bound.OwnerID, "")
			}
		}
		if b.Instance != nil && b.Instance.Recovery != nil {
			b.Instance.Recovery.Approval = func(ctx context.Context, store ArchiveStore) (string, string, error) {
				return s.approvedBackup(ctx, b, store)
			}
			b.Instance.Recovery.Retained = func(ctx context.Context, store ArchiveStore) error {
				_, err := s.decidedBackup(ctx, b, store)
				return err
			}
		}
	}
}

// backupScope answers what the approval depends on and every operated
// installation that decides about it. ownedScope checks those before anything of
// this may be shown or used.
func (s *EnrollmentStore) backupScope(ctx context.Context, b *OwnerBinding, store ArchiveStore) (BackupScope, []ManagedInstallation, error) {
	if s.Managed == nil {
		return BackupScope{}, nil, errors.New("operated installations cannot be read")
	}
	managed, err := s.Managed(ctx, b.TenantID)
	if err != nil {
		return BackupScope{}, nil, err
	}
	r := b.Instance.Recovery
	out := BackupScope{StackID: b.StackID, BindingRef: b.Instance.BindingRef, Address: b.Instance.Core.Endpoint(), ContainerID: r.ContainerID, Management: ManagementObserved,
		BackupAgent: r.Source.AgentID, Store: r.Store, StoreTarget: store.Target(), Rights: []string{"backup"}}
	if r.Target != nil {
		out.RestoreTarget = &BackupRestoreScope{BindingRef: r.Target.BindingRef, ContainerID: r.Target.ContainerID}
		out.Rights = append(out.Rights, "isolated_restore")
	}
	for _, m := range managed {
		if r.ContainerID != "" && m.ContainerID == r.ContainerID {
			if m.AdoptionID == "" {
				// Operated, but nothing says since which takeover: no approval could
				// end with it.
				out.Management = ManagementUnclear
				return out, []ManagedInstallation{m}, nil
			}
			out.Management, out.ServiceID, out.AdoptionID = ManagementAdopted, m.ServiceID, m.AdoptionID
			return out, []ManagedInstallation{m}, nil
		}
		out.Management = ManagementUnclear
	}
	return out, managed, nil
}

// confirmSource asks Docker whether exactly the named container still exists.
func (r *IndependentRecovery) confirmSource(ctx context.Context) error {
	if r.Container != nil && r.ContainerID != "" {
		if parts, err := r.Container.Parts(ctx); err == nil && parts.ContainerID == r.ContainerID {
			return nil
		}
	}
	return &BackupNotApproved{Reason: BackupSourceUnclear}
}

// backupApprovalKey names one connection by its stack and its reference, like
// detachmentKey. A decision never reaches another connection.
func backupApprovalKey(stack, ref string) string {
	return "backup-approval/" + operationName(stack+"\x00"+ref)
}

func readBackupDecision(ctx context.Context, tx *sql.Tx, tenant, stack, ref string) (*backupDecision, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT receipt FROM home_assistant_operations WHERE tenant_id=$1 AND operation_key=$2`, tenant, backupApprovalKey(stack, ref)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out backupDecision
	return &out, json.Unmarshal(raw, &out)
}

func writeBackupDecision(ctx context.Context, tx *sql.Tx, tenant, stack, ref string, d backupDecision) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO home_assistant_operations(tenant_id,operation_key,receipt) VALUES($1,$2,$3::jsonb) ON CONFLICT(tenant_id,operation_key) DO UPDATE SET receipt=EXCLUDED.receipt,updated_at=now()`, tenant, backupApprovalKey(stack, ref), raw)
	return err
}

// end records a decision of its own each time, also after an earlier
// withdrawal: an approval still on its way then answers an offer that is gone.
func (d *backupDecision) end(ctx context.Context, tx *sql.Tx, tenant, stack, ref, status string) error {
	next := backupDecision{Status: status, Revision: 1}
	if d != nil {
		next.Revision = d.Revision + 1
	}
	return writeBackupDecision(ctx, tx, tenant, stack, ref, next)
}

// endBackupApproval belongs to a disconnection: connecting again later must
// bring back neither an approval nor an offer from before. Without any decision
// the grant of the owner file stays.
func endBackupApproval(ctx context.Context, tx *sql.Tx, tenant, stack, ref string) error {
	decision, err := readBackupDecision(ctx, tx, tenant, stack, ref)
	if err != nil {
		return err
	}
	status := backupApprovalWithdrawn
	if decision.undecided() {
		status = backupUndecided
	}
	return decision.end(ctx, tx, tenant, stack, ref, status)
}

// ownsStack asks for the owner of today, not the one in the file. Nobody owns a
// removed homelab: its row stays, its ID is never given out again.
func ownsStack(ctx context.Context, tx *sql.Tx, tenant, stack, owner string) (bool, error) {
	var owned bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stacks WHERE tenant_id=$1 AND id=$2 AND owner_subject_id=$3 AND deleted_at IS NULL)`, tenant, stack, owner).Scan(&owned)
	return owned && owner != "", err
}

// ConfirmOwner refuses a former owner of this operator file entry before
// anything else about it is answered or looked up.
func (s *EnrollmentStore) ConfirmOwner(ctx context.Context, b *OwnerBinding) error {
	tx, err := s.tenantTransaction(ctx, b.TenantID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return stillOwned(ctx, tx, b)
}

// stillOwned refuses a former owner who is only left in the operator file.
func stillOwned(ctx context.Context, tx *sql.Tx, b *OwnerBinding) error {
	owned, err := ownsStack(ctx, tx, b.TenantID, b.StackID, b.OwnerID)
	if err == nil && !owned {
		err = ErrUnauthorized
	}
	return err
}

// ownedScope completes a scope for the person of this entry. They have to own
// the stack and the adopted installation. An installation in another person's
// stack still counts, but only under a reference that does not name it.
func ownedScope(ctx context.Context, tx *sql.Tx, b *OwnerBinding, scope BackupScope, operated []ManagedInstallation) (BackupScope, error) {
	if err := stillOwned(ctx, tx, b); err != nil {
		return BackupScope{}, err
	}
	for _, m := range operated {
		owned, err := ownsStack(ctx, tx, b.TenantID, m.StackID, b.OwnerID)
		if err != nil {
			return BackupScope{}, err
		}
		switch {
		case scope.Management == ManagementAdopted && !owned:
			return BackupScope{}, ErrUnauthorized
		case scope.Management == ManagementAdopted:
		case owned:
			scope.OtherServices = append(scope.OtherServices, m.ServiceID)
		default:
			sum := sha256.Sum256([]byte(b.TenantID + "\x00" + b.OwnerID + "\x00" + m.StackID + "\x00" + m.ServiceID))
			scope.OtherServices = append(scope.OtherServices, "undisclosed:"+hex.EncodeToString(sum[:8]))
		}
	}
	slices.Sort(scope.OtherServices)
	return scope, nil
}

func (d *backupDecision) undecided() bool { return d == nil || d.Status == backupUndecided }

// judge says under which approval this scope may be used, or why not.
func (d *backupDecision) judge(b *OwnerBinding, scope BackupScope) (string, error) {
	switch {
	case scope.Management == ManagementUnclear || scope.ContainerID == "" || !installationID.MatchString(scope.InstallationIdentity):
		return "", &BackupNotApproved{Reason: BackupSourceUnclear}
	case d.undecided() && scope.Management == ManagementObserved:
		return "", nil
	case d.undecided():
		return "", &BackupNotApproved{Reason: BackupApprovalMissing}
	case d.Status == backupApprovalWithdrawn:
		return "", &BackupNotApproved{Reason: BackupApprovalWithdrawn}
	}
	a := d.Approval
	if d.Status != BackupApprovalGiven || a == nil || a.DecidedAt == nil || a.Digest != a.digest() || a.DecidedBy != b.OwnerID || !reflect.DeepEqual(a.BackupScope, scope) {
		return "", &BackupNotApproved{Reason: BackupApprovalSuperseded}
	}
	return a.Digest, nil
}

// approvedBackup is asked at the time of every effect. The empty answer is the
// grant of the owner file, which holds only while kombify does not operate the
// installation and nobody decided otherwise. No grant covers a source that is
// disconnected, not exactly identified in active inventory, or fails to prove
// that installation live.
func (s *EnrollmentStore) approvedBackup(ctx context.Context, b *OwnerBinding, store ArchiveStore) (string, string, error) {
	approval, installation, err := s.decidedBackupWithInstallation(ctx, b, store)
	if err != nil {
		return "", "", err
	}
	if err = b.Instance.Recovery.confirmSource(ctx); err != nil {
		return "", "", err
	}
	proved, err := b.Instance.Core.proveInstallation(ctx, installation)
	if err != nil {
		return "", "", err
	}
	return approval, proved, nil
}

// decidedBackup is the owner's decision alone. Whether the source still exists
// is not asked, so it covers no effect on a source or a target.
func (s *EnrollmentStore) decidedBackup(ctx context.Context, b *OwnerBinding, store ArchiveStore) (string, error) {
	approval, _, err := s.decidedBackupWithInstallation(ctx, b, store)
	return approval, err
}

func (s *EnrollmentStore) decidedBackupWithInstallation(ctx context.Context, b *OwnerBinding, store ArchiveStore) (string, string, error) {
	scope, operated, err := s.backupScope(ctx, b, store)
	if err != nil {
		return "", "", err
	}
	tx, err := s.tenantTransaction(ctx, b.TenantID)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	// The grant of the file, too, is only good for the owner of today.
	if scope, err = ownedScope(ctx, tx, b, scope, operated); err != nil {
		return "", "", err
	}
	if err = connected(ctx, tx, b); err != nil {
		return "", "", err
	}
	activeID, err := activeInventoryInstallationTx(ctx, tx, bindingInventoryScope(b, b.OwnerID))
	if err != nil && !errors.Is(err, ErrInstallationUnproven) {
		return "", "", err
	}
	if err == nil {
		scope.InstallationIdentity = activeID
	}
	decision, err := readBackupDecision(ctx, tx, b.TenantID, b.StackID, b.Instance.BindingRef)
	if err != nil {
		return "", "", err
	}
	approval, err := decision.judge(b, scope)
	return approval, scope.InstallationIdentity, err
}

// connected refuses while the owner has disconnected this entry.
func connected(ctx context.Context, tx *sql.Tx, b *OwnerBinding) error {
	detached, err := fileDetached(ctx, tx, b)
	if err == nil && detached {
		err = ErrDetached
	}
	return err
}

// BackupApproval shows the approval in force or offers the one that is needed.
func (s *EnrollmentStore) BackupApproval(ctx context.Context, b *OwnerBinding, now time.Time) (BackupApprovalState, error) {
	return s.decideBackup(ctx, b, "", now.Add(BackupApprovalWindow), now)
}

// ApproveBackup records the owner's answer to exactly the offered document.
func (s *EnrollmentStore) ApproveBackup(ctx context.Context, b *OwnerBinding, digest string, approveBy, now time.Time) (BackupApprovalState, error) {
	if digest == "" || approveBy.After(now.Add(BackupApprovalWindow)) {
		return BackupApprovalState{}, ErrBackupOfferChanged
	}
	return s.decideBackup(ctx, b, digest, approveBy, now)
}

func (s *EnrollmentStore) decideBackup(ctx context.Context, b *OwnerBinding, digest string, approveBy, now time.Time) (BackupApprovalState, error) {
	empty := BackupApprovalState{}
	if s == nil || b == nil || b.Instance == nil || b.Instance.Recovery == nil {
		return empty, ErrUnauthorized
	}
	store, err := b.Instance.Archives.Bind(ctx)
	if err != nil {
		return empty, err
	}
	scope, operated, err := s.backupScope(ctx, b, store)
	if err != nil {
		return empty, err
	}
	tx, err := s.tenantTransaction(ctx, b.TenantID)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	if err = lockStackAttachments(ctx, tx, b.TenantID, b.StackID); err != nil {
		return empty, err
	}
	if scope, err = ownedScope(ctx, tx, b, scope, operated); err != nil {
		return empty, err
	}
	activeID, err := activeInventoryInstallationTx(ctx, tx, bindingInventoryScope(b, b.OwnerID))
	if err != nil && !errors.Is(err, ErrInstallationUnproven) {
		return empty, err
	}
	if err == nil {
		scope.InstallationIdentity = activeID
	}
	if digest != "" {
		// Under the lock of a disconnection, so neither can overtake the other.
		if err = connected(ctx, tx, b); err != nil {
			return empty, err
		}
	}
	decision, err := readBackupDecision(ctx, tx, b.TenantID, b.StackID, b.Instance.BindingRef)
	if err != nil {
		return empty, err
	}
	current, refused := decision.judge(b, scope)
	var missing *BackupNotApproved
	if digest != "" && errors.As(refused, &missing) && missing.Reason == BackupSourceUnclear {
		return empty, refused
	}
	if current != "" && (digest == "" || digest == current) {
		return BackupApprovalState{Status: BackupApprovalGiven, Approval: *decision.Approval}, nil
	}
	offer := BackupApproval{BackupScope: scope, DecidedBy: b.OwnerID, ApproveBy: approveBy.UTC().Truncate(time.Second)}
	if decision != nil {
		offer.Revision = decision.Revision
	}
	offer.Digest = offer.digest()
	if digest == "" {
		out := BackupApprovalState{Status: BackupApprovalFileGrant, Approval: offer}
		if errors.As(refused, &missing) {
			out.Status, out.Reason = BackupApprovalRequired, missing.Reason
		}
		return out, nil
	}
	if digest != offer.Digest {
		return empty, ErrBackupOfferChanged
	}
	if now.After(offer.ApproveBy) {
		return empty, ErrBackupOfferExpired
	}
	if err = b.Instance.Recovery.confirmSource(ctx); err != nil {
		return empty, err
	}
	if _, err = b.Instance.Core.proveInstallation(ctx, scope.InstallationIdentity); err != nil {
		return empty, err
	}
	decided := now.UTC()
	offer.DecidedAt = &decided
	if err = writeBackupDecision(ctx, tx, b.TenantID, b.StackID, b.Instance.BindingRef, backupDecision{Status: BackupApprovalGiven, Revision: offer.Revision + 1, Approval: &offer}); err != nil {
		return empty, err
	}
	return BackupApprovalState{Status: BackupApprovalGiven, Approval: offer}, tx.Commit()
}

// WithdrawBackup ends the approval, or the grant of the owner file, until the owner
// approves again. It needs neither the store nor the installation, so it also works without them.
func (s *EnrollmentStore) WithdrawBackup(ctx context.Context, b *OwnerBinding) error {
	if b == nil || b.Instance == nil || b.Instance.Recovery == nil {
		return ErrUnauthorized
	}
	tx, err := s.tenantTransaction(ctx, b.TenantID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockStackAttachments(ctx, tx, b.TenantID, b.StackID); err != nil {
		return err
	}
	if err = stillOwned(ctx, tx, b); err != nil {
		return err
	}
	decision, err := readBackupDecision(ctx, tx, b.TenantID, b.StackID, b.Instance.BindingRef)
	if err != nil {
		return err
	}
	if err = decision.end(ctx, tx, b.TenantID, b.StackID, b.Instance.BindingRef, backupApprovalWithdrawn); err != nil {
		return err
	}
	return tx.Commit()
}

// approvedStore asks again before the copy leaves for the store: a download may
// take long enough for the owner to withdraw. The store writes nothing before it
// has read the whole copy, so the end of that reading is the time to ask.
type approvedStore struct {
	ArchiveStore
	still func(context.Context) error
}

func (a approvedStore) Put(ctx context.Context, operationID string, encrypted io.Reader) (backupstore.ArchiveReceipt, error) {
	if err := a.still(ctx); err != nil {
		return backupstore.ArchiveReceipt{}, err
	}
	return a.ArchiveStore.Put(ctx, operationID, &approvedReader{Reader: encrypted, still: func() error { return a.still(ctx) }})
}

// approvedReader ends only while the approval is in force. Otherwise the reader
// fails, and with it the write that would follow.
type approvedReader struct {
	io.Reader
	still func() error
}

func (r *approvedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		if refused := r.still(); refused != nil {
			return n, refused
		}
	}
	return n, err
}

// approved answers the approval this call runs under and the check that it still
// is the same one.
func (r *IndependentRecovery) approved(ctx context.Context, store ArchiveStore) (string, string, func(context.Context) error, error) {
	approval, installation, err := r.Approval(ctx, store)
	if err != nil {
		return "", "", nil, err
	}
	return approval, installation, func(ctx context.Context) error {
		now, nowInstallation, err := r.Approval(ctx, store)
		if err == nil && (now != approval || nowInstallation != installation) {
			err = ErrBackupApprovalChanged
		}
		return err
	}, nil
}
