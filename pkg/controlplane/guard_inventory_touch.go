package controlplane

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/serverregistry"
)

const guardInventoryMaterialDigestKey = "guard_inventory_material_digest"

// GuardInventoryFreshnessTouch advances freshness timestamps for a Guard whose
// material inventory digest matches the accepted canonical snapshot, avoiding
// full JSONB snapshot, service, and satellite rewrites on idle hosts.
type GuardInventoryFreshnessTouch struct {
	TenantID       string
	ServerID       string
	SourceID       string
	SourceEpoch    string
	SourceSequence int64
	ObservedAt     time.Time
	ReceiptAt      time.Time
	MaterialDigest string
}

type GuardInventoryFreshnessResult struct {
	ServerGeneration    int64
	InventoryRevision   int64
	ObservedAt          time.Time
	Applied             bool
	FullRefreshRequired bool
}

// GuardInventoryFreshnessStore persists lightweight unchanged-inventory
// freshness touches when the Guard's material digest matches the canonical
// snapshot.
type GuardInventoryFreshnessStore interface {
	TouchGuardInventoryFreshness(context.Context, GuardInventoryFreshnessTouch) (*GuardInventoryFreshnessResult, error)
}

// IsValidInventoryMaterialDigest reports whether digest is a lowercase 64-char
// hex SHA-256 digest.
func IsValidInventoryMaterialDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func guardTouchLifecycleStopped(state string) bool {
	return state == string(serverregistry.LifecycleDecommissioning) ||
		state == string(serverregistry.LifecycleDecommissioned)
}

func normalizeGuardInventoryFreshnessTouch(command GuardInventoryFreshnessTouch) (GuardInventoryFreshnessTouch, error) {
	command.TenantID = strings.TrimSpace(command.TenantID)
	command.ServerID = strings.TrimSpace(command.ServerID)
	command.SourceID = strings.TrimSpace(command.SourceID)
	command.SourceEpoch = strings.TrimSpace(command.SourceEpoch)
	command.MaterialDigest = strings.ToLower(strings.TrimSpace(command.MaterialDigest))
	command.ObservedAt = command.ObservedAt.UTC()
	command.ReceiptAt = command.ReceiptAt.UTC()
	if command.ReceiptAt.IsZero() {
		command.ReceiptAt = time.Now().UTC()
	}
	if command.TenantID == "" || command.ServerID == "" || command.SourceID == "" ||
		command.SourceEpoch == "" || command.SourceSequence <= 0 || command.ObservedAt.IsZero() ||
		!IsValidInventoryMaterialDigest(command.MaterialDigest) {
		return GuardInventoryFreshnessTouch{}, fmt.Errorf("%w: Guard freshness touch payload is incomplete", ErrConflict)
	}
	return command, nil
}
