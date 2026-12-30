package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"

	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const (
	runtimeOfferingMetadataKey = monthlyruntime.MetadataKeyRuntimeOfferingID
	ionosMemoryRuntimeProfile  = "ionos-memory-cube-s-standard"
)

var (
	catalogIdentifierPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	custodyRefPattern        = regexp.MustCompile(`^custody://[A-Za-z0-9][A-Za-z0-9._~/-]*$`)
	connectionRefPattern     = regexp.MustCompile(`^provider-connection://[A-Za-z0-9][A-Za-z0-9._~/-]*$`)
)

// PostgresCatalogExecutionProfileResolver resolves immutable execution
// profiles from migration 027's active catalog and tenant-scoped credential
// handles. It reads only opaque references and public capability data; raw
// provider credentials are neither selected nor returned.
type PostgresCatalogExecutionProfileResolver struct {
	db *sql.DB
}

type transactionalExecutionProfileResolver interface {
	ExecutionProfileResolver
	ResolveExecutionProfileTx(context.Context, *sql.Tx, ProfileRequest) (ExecutionProfile, error)
}

var _ transactionalExecutionProfileResolver = (*PostgresCatalogExecutionProfileResolver)(nil)

// NewPostgresCatalogExecutionProfileResolver creates a fail-closed profile
// resolver. Catalog, lease selection, and credential custody are read in one
// repeatable-read transaction with tenant RLS set transaction-locally.
func NewPostgresCatalogExecutionProfileResolver(db *sql.DB) (*PostgresCatalogExecutionProfileResolver, error) {
	if db == nil {
		return nil, fmt.Errorf("%w: provider catalog database is required", ErrInvalidRequest)
	}
	return &PostgresCatalogExecutionProfileResolver{db: db}, nil
}

// ResolveExecutionProfile returns one canonical catalog profile and one exact,
// unrevoked credential handle. Missing or ambiguous authority data always
// returns ErrProfileUnavailable.
func (r *PostgresCatalogExecutionProfileResolver) ResolveExecutionProfile(
	ctx context.Context,
	request ProfileRequest,
) (ExecutionProfile, error) {
	request, err := normalizeCatalogProfileRequest(request)
	if err != nil {
		return ExecutionProfile{}, err
	}
	if r == nil || r.db == nil {
		return ExecutionProfile{}, fmt.Errorf("%w: provider catalog resolver is unavailable", ErrProfileUnavailable)
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ExecutionProfile{}, unavailableProfile("begin catalog transaction", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, execErr := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, request.TenantID); execErr != nil {
		return ExecutionProfile{}, unavailableProfile("set tenant context", execErr)
	}
	profile, err := r.resolveExecutionProfileTx(ctx, tx, request)
	if err != nil {
		return ExecutionProfile{}, err
	}
	if err := tx.Commit(); err != nil {
		return ExecutionProfile{}, unavailableProfile("commit catalog transaction", err)
	}
	return profile, nil
}

// ResolveExecutionProfileTx resolves a profile inside the caller's existing
// transaction. It neither begins nor commits a transaction and does not set
// tenant context; admission callers must establish tenant RLS before calling.
func (r *PostgresCatalogExecutionProfileResolver) ResolveExecutionProfileTx(
	ctx context.Context,
	tx *sql.Tx,
	request ProfileRequest,
) (ExecutionProfile, error) {
	request, err := normalizeCatalogProfileRequest(request)
	if err != nil {
		return ExecutionProfile{}, err
	}
	if r == nil || r.db == nil || tx == nil {
		return ExecutionProfile{}, fmt.Errorf("%w: provider catalog transaction is required", ErrInvalidRequest)
	}
	return r.resolveExecutionProfileTx(ctx, tx, request)
}

func (r *PostgresCatalogExecutionProfileResolver) resolveExecutionProfileTx(
	ctx context.Context,
	tx *sql.Tx,
	request ProfileRequest,
) (ExecutionProfile, error) {
	selection, err := loadLeaseProfileSelection(ctx, tx, request)
	if err != nil {
		return ExecutionProfile{}, err
	}
	if selection.ProviderID == "proxmox" {
		return resolveSubstrateExecutionProfileTx(ctx, tx, request, selection)
	}
	catalogVersion, err := loadActiveCatalogVersion(ctx, tx)
	if err != nil {
		return ExecutionProfile{}, err
	}
	profileRow, err := loadCatalogProfile(ctx, tx, catalogVersion, selection)
	if err != nil {
		return ExecutionProfile{}, err
	}
	handle, err := loadCredentialHandle(ctx, tx, request.TenantID, selection, profileRow.CredentialMode)
	if err != nil {
		return ExecutionProfile{}, err
	}
	profile, err := assembleCatalogExecutionProfile(request.TenantID, profileRow, handle)
	if err != nil {
		return ExecutionProfile{}, err
	}
	if _, _, err := normalizeExecutionProfile(profile); err != nil {
		return ExecutionProfile{}, unavailableProfile("catalog profile is invalid", err)
	}
	return profile, nil
}

func normalizeCatalogProfileRequest(request ProfileRequest) (ProfileRequest, error) {
	request.TenantID = strings.TrimSpace(request.TenantID)
	request.LeaseID = strings.TrimSpace(request.LeaseID)
	request.RuntimeServerID = strings.TrimSpace(request.RuntimeServerID)
	request.ResourceGenerationID = strings.TrimSpace(request.ResourceGenerationID)
	if request.TenantID == "" || request.LeaseID == "" || request.LeaseRevision == 0 ||
		request.LeaseRevision > providerexecutor.MaxJSONSafeInteger ||
		request.RuntimeServerID == "" || !validOperation(request.Operation) {
		return ProfileRequest{}, fmt.Errorf("%w: complete lease authority context is required", ErrInvalidRequest)
	}
	generationID, err := uuid.Parse(request.ResourceGenerationID)
	if err != nil || generationID == uuid.Nil || generationID.String() != request.ResourceGenerationID {
		return ProfileRequest{}, fmt.Errorf("%w: resource generation must be a canonical UUID", ErrInvalidRequest)
	}
	return request, nil
}

func unavailableProfile(reason string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if err == nil {
		return fmt.Errorf("%w: %s", ErrProfileUnavailable, reason)
	}
	return fmt.Errorf("%w: %s: %v", ErrProfileUnavailable, reason, err)
}
