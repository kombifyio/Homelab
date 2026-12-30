package homeassistant

import (
	"context"
	"database/sql"
	"errors"
)

// ErrDetached refuses a read-only connection its owner disconnected here.
var ErrDetached = errors.New("this Home Assistant connection is disconnected here")

// ErrPersonalDecision refuses to end the owner's backup approval for anyone but
// the owner in person.
var ErrPersonalDecision = errors.New("only the owner in person ends this backup approval")

const (
	ConnectionOperatorFile = "operator_file"
)

// Connection is one read-only access to a Home Assistant, without its token.
type Connection struct {
	Source     string `json:"source"`
	StackID    string `json:"stack_id"`
	BindingRef string `json:"binding_ref,omitempty"`
	Address    string `json:"address"`
	Detached   bool   `json:"detached"`
}

// Admit refuses a connection from the operator file while it is disconnected
// here or when a non-fresh installation cannot be proven against the current
// active inventory. The file is the operator's and is never changed, so the
// decision is kept in the operation journal and read before every use: it holds
// without a restart and after one. When it cannot be read, the connection is
// refused. Only fresh managed bootstrap (origin="new", scope="managed") needs
// no active inventory installation check here.
func (s *EnrollmentStore) Admit(ctx context.Context, b *OwnerBinding) error {
	if b == nil || b.Instance == nil || b.Instance.Core == nil {
		return ErrUnauthorized
	}
	if !b.Instance.requiresObservedInstallation() {
		return nil
	}
	if s == nil || s.DB == nil {
		return ErrUnauthorized
	}
	_, err := verifyBindingInstallation(ctx, s.DB, b, b.OwnerID, "")
	return err
}

// detachmentKey names one entry of the operator file. It leaves out the address:
// correcting it in the file does not reconnect what the owner disconnected.
func detachmentKey(stack, ref string) string {
	return "detached/" + operationName(stack+"\x00"+ref)
}

func fileDetached(ctx context.Context, tx *sql.Tx, b *OwnerBinding) (bool, error) {
	var detached bool
	err := tx.QueryRowContext(ctx, `SELECT receipt->'detached' IS DISTINCT FROM 'false'::jsonb FROM home_assistant_operations WHERE tenant_id=$1 AND operation_key=$2`, b.TenantID, detachmentKey(b.StackID, b.Instance.BindingRef)).Scan(&detached)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return detached, err
}

// ownedFiles answers the operator file entries of this person, of one stack or
// of all. The database decides who owns the stack today: an entry that still
// names a former owner is nobody's until the file is corrected, and one that
// names no owner belongs to the owner of its stack.
func (s *EnrollmentStore) ownedFiles(ctx context.Context, tx *sql.Tx, tenant, owner, stack string) ([]*OwnerBinding, error) {
	var out []*OwnerBinding
	for i := range s.Files {
		b := &s.Files[i]
		if owner == "" || b.TenantID != tenant || b.Instance == nil || b.Instance.Core == nil || (stack != "" && b.StackID != stack) {
			continue
		}
		if b.OwnerID != "" && b.OwnerID != owner {
			continue
		}
		owned, err := ownsStack(ctx, tx, tenant, b.StackID, owner)
		if err != nil {
			return nil, err
		}
		if owned {
			out = append(out, b)
		}
	}
	return out, nil
}

// namedFile reports whether the operator file names this entry for the person,
// and refuses a managed one.
func (s *EnrollmentStore) namedFile(ctx context.Context, tx *sql.Tx, tenant, owner, stack, ref string) (bool, error) {
	files, err := s.ownedFiles(ctx, tx, tenant, owner, stack)
	if err != nil {
		return false, err
	}
	named := false
	for _, b := range files {
		if b.Instance.BindingRef != ref {
			continue
		}
		if b.Instance.ManagementScope != "observed" {
			return false, ErrManagedAttachment
		}
		named = true
	}
	return named, nil
}

// carriesBackupApproval reports whether disconnecting this operator file entry
// touches the owner's own decision about its backup: the entry has the separate
// backup grant, or an approval is still recorded for it.
func (s *EnrollmentStore) carriesBackupApproval(ctx context.Context, tx *sql.Tx, tenant, stack, ref string) (bool, error) {
	for i := range s.Files {
		b := &s.Files[i]
		if b.TenantID == tenant && b.StackID == stack && b.Instance != nil && b.Instance.BindingRef == ref && b.Instance.Recovery != nil {
			return true, nil
		}
	}
	decision, err := readBackupDecision(ctx, tx, tenant, stack, ref)
	return decision != nil && decision.Status == BackupApprovalGiven, err
}

// Reattach ends the disconnection of exactly one operator file entry.
// Local reads require their own confirmation and cannot be reattached here.
func (s *EnrollmentStore) Reattach(ctx context.Context, tenant, owner, stack, ref string) error {
	tx, err := s.tenantTransaction(ctx, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockStackAttachments(ctx, tx, tenant, stack); err != nil {
		return err
	}
	named, err := s.namedFile(ctx, tx, tenant, owner, stack, ref)
	if err != nil {
		return err
	}
	if !named {
		return ErrUnauthorized
	}
	if _, err = tx.ExecContext(ctx, `UPDATE home_assistant_operations SET receipt='{"detached":false}'::jsonb,updated_at=now() WHERE tenant_id=$1 AND operation_key=$2`, tenant, detachmentKey(stack, ref)); err != nil {
		return err
	}
	return tx.Commit()
}

// Connections lists the explicitly configured operator-file read-only
// connections of this person across their stacks. DB-backed observed tokens
// are never returned or used, and managed instances are not listed.
func (s *EnrollmentStore) Connections(ctx context.Context, tenant, owner string) ([]Connection, error) {
	tx, err := s.tenantTransaction(ctx, tenant)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := []Connection{}
	files, err := s.ownedFiles(ctx, tx, tenant, owner, "")
	if err != nil {
		return nil, err
	}
	for _, b := range files {
		if b.Instance.ManagementScope != "observed" {
			continue
		}
		detached, err := fileDetached(ctx, tx, b)
		if err != nil {
			return nil, err
		}
		out = append(out, Connection{Source: ConnectionOperatorFile, StackID: b.StackID, BindingRef: b.Instance.BindingRef, Address: b.Instance.Core.Endpoint(), Detached: detached})
	}
	return out, nil
}
