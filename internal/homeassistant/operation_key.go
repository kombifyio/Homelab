package homeassistant

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
)

var (
	// ErrOperationIDUsed refuses an operation ID that was used before records named
	// their homelab. Such a record may belong to another entry, so it is neither
	// read nor continued, and nothing is dispatched again under its ID.
	ErrOperationIDUsed = errors.New("this operation ID was used before records named their homelab")
	// ErrOutcomeUncertain refuses an update or restore while an earlier one may
	// still act on the same instance, or after a later one took its place.
	ErrOutcomeUncertain = errors.New("an earlier order may still be running")
)

// encoded joins parts so that none can run into the next.
func encoded(parts ...string) string {
	raw, _ := json.Marshal(parts)
	return operationName(string(raw))
}

// operationKey names one operation of exactly this entry, and through it the
// object of a copy. Another homelab or binding never reaches it. The entry of an
// independent recovery also names its owner: whoever finds a receipt under it is
// the person the copy was made for, also after the homelab changed hands.
func (b *InstanceBinding) operationKey(kind, operationID string) string {
	return kind + "/" + encoded(append(append([]string{}, b.Entry...), operationID)...)
}

func (b *InstanceBinding) backupKey(operationID string) string {
	return b.operationKey("instance-backup", operationID)
}

func (b *InstanceBinding) updateOrders() orders {
	return orders{b.Custody, func(n int) string { return b.operationKey("instance-update-order", strconv.Itoa(n)) }}
}

// unused refuses an ID whose earlier record carries only binding and operation.
// It looks whether that record exists and never at what it says.
func (b *InstanceBinding) unused(ctx context.Context, kind, operationID string) error {
	if _, begun, err := b.Custody.Lookup(ctx, b.operationKey(kind, operationID)); err != nil || begun {
		return err
	}
	_, used, err := b.Custody.Lookup(ctx, kind+"/"+operationName(b.BindingRef+"/"+operationID))
	if err == nil && used {
		err = ErrOperationIDUsed
	}
	return err
}

// retainedBackup answers a completed backup of this entry.
func (b *InstanceBinding) retainedBackup(ctx context.Context, operationID string) (map[string]any, error) {
	receipt, _, err := b.Custody.Lookup(ctx, b.backupKey(operationID))
	if err != nil || receipt["complete"] == true {
		return receipt, err
	}
	if err = b.unused(ctx, "instance-backup", operationID); err != nil {
		return nil, err
	}
	return nil, errors.New("completed retained backup required")
}
