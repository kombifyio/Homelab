package managedstackkit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/stackkits/pkg/hostdelivery"
)

// ErrOwnerKeepsKey refuses to open copies whose key only the Owner has.
// Nothing is asked for then: kombify could not use it.
var ErrOwnerKeepsKey = errors.New("only the Owner holds the key of these copies; kombify cannot open them")

// ReadAccessIssuer mints read-only store access that ends by itself.
type ReadAccessIssuer interface {
	IssueReadAccess(ctx context.Context, bucket, endpoint string, lifetime time.Duration) (backupstore.ReadAccess, error)
	RevokeToken(ctx context.Context, tokenID string) error
}

// HomeRestoreStore is the store a lost home is read from.
type HomeRestoreStore struct {
	TenantID  string
	RestoreID string
	Bucket    string
	Endpoint  string
	// Password opens the copies. It stays in this process and in the sealed
	// delivery.
	Password     string
	OwnerHasKey  bool
	SiteRef      string
	NodeRef      string
	RecipientKey []byte
	Challenge    string
	Lifetime     time.Duration
}

// SealHomeRestore opens the copies of a lost home for one new server: read-only
// access to that store alone, which the provider ends by itself, sealed to the
// one-time key the server just made. The access is handed to issued before it
// is used, so that a caller can always revoke it. Only ciphertext is returned.
func SealHomeRestore(ctx context.Context, issuer ReadAccessIssuer, store HomeRestoreStore, issued func(tokenID string, expires time.Time) error) ([]byte, error) {
	if store.OwnerHasKey {
		return nil, ErrOwnerKeepsKey
	}
	if issuer == nil || issued == nil || store.TenantID == "" || store.RestoreID == "" || store.Password == "" || store.Challenge == "" || len(store.RecipientKey) == 0 {
		return nil, errors.New("the restore names no store, key or server")
	}
	access, err := issuer.IssueReadAccess(ctx, store.Bucket, store.Endpoint, store.Lifetime)
	if err != nil {
		return nil, fmt.Errorf("issue read access to the store of the home: %w", err)
	}
	if err := issued(access.TokenID, access.ExpiresAt); err != nil {
		return nil, errors.Join(fmt.Errorf("record the read access of the restore: %w", err), issuer.RevokeToken(context.WithoutCancel(ctx), access.TokenID))
	}
	if err := backupstore.AwaitReadAccess(ctx, store.Bucket, store.Endpoint, access); err != nil {
		return nil, err
	}
	payload, err := targetMaterial(backupstore.Credentials{
		Endpoint: store.Endpoint, Bucket: store.Bucket, AccessKeyID: access.AccessKeyID, SecretAccessKey: access.SecretAccessKey,
		RepositoryPassword: store.Password,
	}, nil, store.OwnerHasKey, false)
	if err != nil {
		return nil, err
	}
	defer clear(payload)
	now := time.Now().UTC()
	return hostdelivery.Seal(store.RecipientKey, hostdelivery.Context{
		TenantRef: stackkitcommand.DeliveryTenantRef(store.TenantID), DeliveryRef: stackkitcommand.HomeRestoreDeliveryPrefix + store.RestoreID, ItemVersion: backupTargetItemVersion,
		SiteRef: store.SiteRef, NodeRef: store.NodeRef, BindingGeneration: 1, Operation: hostdelivery.OperationBackupTargetImport,
		RecipientFingerprint: hostdelivery.Fingerprint(store.RecipientKey), OperationID: store.Challenge,
		IssuedAt: now.Format(time.RFC3339Nano), NotAfter: now.Add(deliveryLifetime).Format(time.RFC3339Nano),
	}, payload, now)
}
