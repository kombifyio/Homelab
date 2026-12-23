package backupstore

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const repositoryPasswordBytes = 32

type StoreProvisioner interface {
	// Provision makes the store a StoreRef names, for one server of the stack.
	Provision(ctx context.Context, storeRef, nodeRef string) (*Store, error)
	RevokeToken(ctx context.Context, tokenID string) error
}

type CustodyRepository interface {
	Upsert(ctx context.Context, credentials Credentials) (CustodyEvidence, error)
	Evidence(ctx context.Context, tenantID, stackID, nodeRef string) (CustodyEvidence, error)
	StoreNodes(ctx context.Context, tenantID, stackID string) ([]string, error)
	LegacyStackKeyStands(ctx context.Context, table string) (bool, error)
	// RetainedPassword is the password of a store whose token was revoked while
	// its copies are still kept. It returns ErrStoreEmptying once they are being
	// removed.
	RetainedPassword(ctx context.Context, tenantID, stackID, nodeRef string) (password string, retained bool, err error)
	// CurrentStoreRef names the store this server of the stack uses.
	CurrentStoreRef(ctx context.Context, tenantID, stackID, nodeRef string) (string, error)
}

// Custodian makes provisioning and durable encrypted custody one fail-closed
// admission step. It never returns raw credentials to Inventory callers.
type Custodian struct {
	provisioner StoreProvisioner
	repository  CustodyRepository
	password    func() (string, error)
}

func NewCustodian(provisioner StoreProvisioner, repository CustodyRepository) (*Custodian, error) {
	if provisioner == nil || repository == nil {
		return nil, errors.New("managed backup custodian requires provisioner and custody repository")
	}
	return &Custodian{provisioner: provisioner, repository: repository, password: generateRepositoryPassword}, nil
}

func (c *Custodian) Ensure(ctx context.Context, tenantID, stackID, nodeRef string) (CustodyEvidence, error) {
	tenantID, stackID, nodeRef = strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(nodeRef)
	if tenantID == "" || stackID == "" {
		return CustodyEvidence{}, fmt.Errorf("%w: tenant id and stack id are required", ErrInvalidCustody)
	}
	existing, err := c.repository.Evidence(ctx, tenantID, stackID, nodeRef)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, ErrCustodyNotFound) {
		return CustodyEvidence{}, fmt.Errorf("inspect managed backup custody: %w", err)
	}
	// While the old (tenant, stack) key stands, no row with a node_ref may
	// be written at all (an old program must never see one): both servers of
	// a Modern Homelab wait for the contract step. Refuse a named node
	// before provisioning a bucket that could not be stored, and let the
	// caller report it as not available yet instead of failing it. The
	// catalog decides, so the same code goes on after the contract step.
	if nodeRef != "" {
		legacy, err := c.repository.LegacyStackKeyStands(ctx, "stack_backup_stores")
		if err != nil {
			return CustodyEvidence{}, fmt.Errorf("inspect managed backup store key contract: %w", err)
		}
		if legacy {
			return CustodyEvidence{}, ErrStoreNotYetAvailable
		}
	}

	password, err := c.repositoryPassword(ctx, tenantID, stackID, nodeRef)
	if err != nil {
		return CustodyEvidence{}, fmt.Errorf("managed backup repository password: %w", err)
	}
	storeRef, err := c.repository.CurrentStoreRef(ctx, tenantID, stackID, nodeRef)
	if err != nil {
		return CustodyEvidence{}, fmt.Errorf("name managed backup target: %w", err)
	}
	provisioned, err := c.provisioner.Provision(ctx, storeRef, nodeRef)
	if err != nil {
		return CustodyEvidence{}, fmt.Errorf("provision managed backup target: %w", err)
	}
	if provisioned == nil {
		return CustodyEvidence{}, errors.New("provision managed backup target: provider returned no store")
	}
	evidence, err := c.repository.Upsert(ctx, Credentials{
		TenantID: tenantID, StackID: stackID, NodeRef: nodeRef, Bucket: provisioned.Bucket, Endpoint: provisioned.Endpoint,
		TokenID: provisioned.TokenID, AccessKeyID: provisioned.AccessKeyID,
		SecretAccessKey: provisioned.SecretAccessKey, RepositoryPassword: password,
	})
	if err == nil {
		return evidence, nil
	}
	revokeErr := c.provisioner.RevokeToken(ctx, provisioned.TokenID)
	return CustodyEvidence{}, errors.Join(fmt.Errorf("persist managed backup custody: %w", err), revokeFailure(revokeErr))
}

// repositoryPassword keeps the password of copies that are still in the bucket:
// a new one could not open them, and the copies would end there for good.
func (c *Custodian) repositoryPassword(ctx context.Context, tenantID, stackID, nodeRef string) (string, error) {
	password, retained, err := c.repository.RetainedPassword(ctx, tenantID, stackID, nodeRef)
	if err != nil || retained {
		return password, err
	}
	return c.password()
}

func generateRepositoryPassword() (string, error) {
	random := make([]byte, repositoryPasswordBytes)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(random), nil
}

func revokeFailure(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("revoke unpersisted managed backup token: %w", err)
}

var _ StoreProvisioner = (*Client)(nil)
var _ CustodyRepository = (*PostgresCustodyStore)(nil)
