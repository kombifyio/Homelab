package managedstackkit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/stackkits/pkg/backupbinding"
	"github.com/kombifyio/stackkits/pkg/hostdelivery"
)

const (
	// recipientStatementMaxAge bounds how stale a recipient statement may be.
	recipientStatementMaxAge = 2 * time.Minute
	// deliveryLifetime is how long one sealed delivery stays openable.
	deliveryLifetime = 5 * time.Minute
	// backupTargetItemVersion is the version of the sealed backup target payload.
	backupTargetItemVersion = 1
	// backupTargetRegion is the S3 region the managed object store addresses.
	backupTargetRegion = "auto"
)

// rolloutCustodian provisions the per-server bucket and scoped token.
type rolloutCustodian interface {
	Ensure(context.Context, string, string, string) (backupstore.CustodyEvidence, error)
}

// DeliveryCustody is the durable state host delivery needs: the credentials
// Core provisioned, the node's pinned recipient and the binding the node issued.
type DeliveryCustody interface {
	Get(context.Context, string, string, string) (backupstore.Credentials, error)
	Evidence(context.Context, string, string, string) (backupstore.CustodyEvidence, error)
	RecordAttestation(context.Context, string, string, string, backupstore.CustodyEvidence) (backupstore.CustodyEvidence, error)
	PinRecipient(context.Context, backupstore.RecipientPin) error
	Recipient(context.Context, string, string, string) (backupstore.RecipientPin, bool, error)
	RecordNodeBinding(context.Context, string, string, string, backupstore.NodeBinding) error
	NodeBinding(context.Context, string, string, string) (backupstore.NodeBinding, error)
	StageReplacementRecipient(context.Context, backupstore.ReplacementRecipientPin) error
	ReplacementRecipient(context.Context, string, string, string) (backupstore.ReplacementRecipientPin, bool, error)
	RecordReplacementNodeBinding(context.Context, string, string, string, backupstore.NodeBinding) error
	ReplacementNodeBinding(context.Context, string, string, string) (backupstore.NodeBinding, error)
	CommitReplacementCustody(context.Context, string, string, string) error
	DiscardReplacementCustody(context.Context, string, string, string) error
}

// BackupDelivery moves the managed off-site backup credentials Core provisioned
// to the node that owns them. It seals to a recipient key the node proved, hands
// the sealed bytes to the transport, and records the references the node issued.
// It never builds a backup-target binding: the node issues its own.
type BackupDelivery struct {
	custodian rolloutCustodian
	custody   DeliveryCustody
	attest    targetAttestor
	now       func() time.Time
	// walletMode routes every delivery through the kombify Wallet; wallet is
	// nil when that mode lacks its client or delivering key, and then every
	// delivery fails closed. Homelab never seals itself in Wallet mode.
	walletMode bool
	wallet     BackupWallet
}

// BackupDeliveryOption configures a BackupDelivery.
type BackupDeliveryOption func(*BackupDelivery)

// WithWallet selects Wallet host delivery (HOMELAB_WALLET_SOURCE=kombify).
// A nil wallet keeps the mode and fails every delivery closed.
func WithWallet(wallet BackupWallet) BackupDeliveryOption {
	return func(d *BackupDelivery) { d.walletMode, d.wallet = true, wallet }
}

func NewBackupDelivery(custodian rolloutCustodian, custody DeliveryCustody, options ...BackupDeliveryOption) (*BackupDelivery, error) {
	if custodian == nil || custody == nil {
		return nil, errors.New("managed backup delivery requires provider custody and the durable delivery state")
	}
	delivery := &BackupDelivery{
		custodian: custodian, custody: custody, now: time.Now,
		attest: func(ctx context.Context, credentials backupstore.Credentials, evidence backupstore.CustodyEvidence) (backupstore.CustodyEvidence, error) {
			verifier, err := backupstore.NewTargetVerifier(ctx, credentials)
			if err != nil {
				return backupstore.CustodyEvidence{}, err
			}
			evidence.AttestationEvidence = nil
			return verifier.Verify(ctx, credentials, evidence)
		},
	}
	for _, option := range options {
		option(delivery)
	}
	return delivery, nil
}

// DeliveryScope names the stack a delivery is for. SiteRef and NodeRef are the
// place of its server in the kit's StackSpec: only that server may receive the
// delivery. OwnerID is the stack owner whose Wallet holds the backup target in
// Wallet mode.
type DeliveryScope struct {
	TenantID string
	StackID  string
	OwnerID  string
	SiteRef  string
	NodeRef  string
	// CopyPolicy delivers the store as an addition to a running server: the
	// local backup stays the first repository and finished copies go to this
	// one, kept as the policy says. Without it the store is the target the
	// server's own StackSpec selected.
	CopyPolicy map[string]any
	// ServerKey leaves the repository password out, so the server makes its
	// own key and kombify cannot open what it stores (targetMaterial).
	ServerKey bool
	// OwnerKey has the server make a key for this store that only the Owner's
	// recovery key opens (targetMaterial).
	OwnerKey bool
	// StoreNodeRef is the store row's server within the stack: '' for the
	// stack's one server, the kit node name (home-main, cloud-edge) beside it.
	StoreNodeRef string
}

// Recipient is a node recipient key admitted for sealing. Statement and
// Challenge are the node's owner-signed statement and the challenge it
// answers; the Wallet verifies them again before it seals.
type Recipient struct {
	Public      []byte
	Fingerprint string
	Generation  uint64
	SiteRef     string
	NodeRef     string
	Statement   json.RawMessage
	Challenge   string
	// PlacementRef names the server in the Wallet's delivery record (Wallet
	// mode only).
	PlacementRef string
}

// NewChallenge returns the fresh value the node must echo in its statement.
func (d *BackupDelivery) NewChallenge() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", errors.New("managed backup delivery cannot draw a challenge")
	}
	return hex.EncodeToString(random), nil
}

// AdmitRecipient provisions the stack's custody if needed, then admits the
// node's recipient key. At first enrollment the owner key that signed the
// statement is pinned; afterwards only a statement signed by the pinned owner
// key, for the pinned recipient and generation, is accepted. A substituted key
// is refused here and never sealed to. Under the Owner's key a server that was
// set up anew is told apart from a false statement (ErrRecipientSubstituted): its
// home needs a new store.
func (d *BackupDelivery) AdmitRecipient(ctx context.Context, scope DeliveryScope, challenge string, statementJSON []byte) (Recipient, error) {
	scope.TenantID, scope.StackID = strings.TrimSpace(scope.TenantID), strings.TrimSpace(scope.StackID)
	if d == nil || scope.TenantID == "" || scope.StackID == "" || challenge == "" {
		return Recipient{}, errors.New("managed backup delivery requires the exact tenant, stack and challenge")
	}
	var statement hostdelivery.Statement
	if err := json.Unmarshal(statementJSON, &statement); err != nil {
		return Recipient{}, errors.New("managed backup recipient statement is invalid")
	}
	// The Cloud server of a Modern Homelab admits only the statement Home
	// countersigned for it: its Owner key must be the one already pinned for
	// the home-main store, and Home must have that store first. A self-signed
	// host statement for cloud-edge (whose Owner key is nobody's pinned key)
	// is never taken as first enrollment. Until Home is pinned this is not
	// available yet, never a failure of the person.
	cloudScope := scope.SiteRef == modernCloudSite && scope.NodeRef == modernCloudNode
	if cloudScope {
		homePin, homePinned, err := d.custody.Recipient(ctx, scope.TenantID, scope.StackID, modernHomeNode)
		if errors.Is(err, backupstore.ErrCustodyNotFound) || (err == nil && !homePinned) {
			return Recipient{}, backupstore.ErrStoreNotYetAvailable
		}
		if err != nil {
			return Recipient{}, err
		}
		if statement.OwnerPublic != homePin.OwnerKey {
			return Recipient{}, backupstore.ErrRecipientSubstituted
		}
	}
	if _, err := d.custodian.Ensure(ctx, scope.TenantID, scope.StackID, scope.StoreNodeRef); err != nil {
		return Recipient{}, fmt.Errorf("ensure managed backup custody: %w", err)
	}
	pin, pinned, err := d.custody.Recipient(ctx, scope.TenantID, scope.StackID, scope.StoreNodeRef)
	if err != nil {
		return Recipient{}, err
	}
	ownerKey := statement.OwnerPublic
	setUpAnew := pinned && scope.OwnerKey && !cloudScope && statement.OwnerPublic != pin.OwnerKey
	if pinned && !setUpAnew {
		ownerKey = pin.OwnerKey
	}
	owner, err := base64.RawStdEncoding.Strict().DecodeString(ownerKey)
	if err != nil || len(owner) != ed25519.PublicKeySize {
		return Recipient{}, errors.New("managed backup recipient owner key is invalid")
	}
	if err := hostdelivery.VerifyStatement(statement, ed25519.PublicKey(owner), challenge, d.now(), recipientStatementMaxAge); err != nil {
		return Recipient{}, err
	}
	if cloudScope {
		// Only the plain form Home countersigns: an identity-form statement
		// for cloud-edge was signed by the member's own key chain, not Home.
		if statement.SiteRef != modernCloudSite || statement.NodeRef != modernCloudNode {
			return Recipient{}, errors.New("managed backup recipient statement names a different Site or node")
		}
	} else if err = requireRecipientPlace(statement, owner, scope.SiteRef, scope.NodeRef); err != nil {
		return Recipient{}, err
	}
	if setUpAnew || pinned && (pin.Fingerprint != statement.Fingerprint || pin.Generation != statement.Generation || pin.SiteRef != statement.SiteRef || pin.NodeRef != statement.NodeRef) {
		return Recipient{}, backupstore.ErrRecipientSubstituted
	}
	if err := d.custody.PinRecipient(ctx, backupstore.RecipientPin{
		TenantID: scope.TenantID, StackID: scope.StackID, StoreNodeRef: scope.StoreNodeRef, OwnerKey: statement.OwnerPublic, OwnerKeyID: statement.OwnerKeyID,
		Fingerprint: statement.Fingerprint, Generation: statement.Generation, SiteRef: statement.SiteRef, NodeRef: statement.NodeRef,
	}); err != nil {
		return Recipient{}, err
	}
	public, err := base64.RawStdEncoding.Strict().DecodeString(statement.RecipientKey)
	if err != nil {
		return Recipient{}, errors.New("managed backup recipient key is invalid")
	}
	return Recipient{
		Public: public, Fingerprint: statement.Fingerprint, Generation: statement.Generation, SiteRef: statement.SiteRef, NodeRef: statement.NodeRef,
		Statement: append(json.RawMessage(nil), statementJSON...), Challenge: challenge,
	}, nil
}

// The Cloud node of a Modern Homelab. Its member holds no Owner key: Home
// countersigns the member's recipient statement with Home's Owner key and
// copies the member's plain Site and node into it, so the countersigned
// statement names the plain node, never an identity reference.
const (
	modernCloudSite = "cloud"
	modernCloudNode = "cloud-edge"
	modernHomeNode  = "home-main"
)

// requireRecipientPlace refuses a statement of any node but the one the
// delivery is for. A node reports its StackSpec name with a suffix of its own
// Owner key (hostdelivery.NodeIdentityRef), never the plain name. The one
// exception is the Cloud node of a Modern Homelab: the statement Home
// countersigned for it names the plain node, and only that node.
func requireRecipientPlace(statement hostdelivery.Statement, owner []byte, siteRef, nodeRef string) error {
	if siteRef == "" || nodeRef == "" || statement.SiteRef != siteRef {
		return errors.New("managed backup recipient statement names a different Site or node")
	}
	if statement.NodeRef == hostdelivery.NodeIdentityRef(nodeRef, owner) {
		return nil
	}
	if siteRef == modernCloudSite && nodeRef == modernCloudNode && statement.NodeRef == modernCloudNode {
		return nil
	}
	return errors.New("managed backup recipient statement names a different Site or node")
}

// Seal verifies the provisioned target is usable, then seals its credentials to
// the admitted recipient for one operation (backup-target-import or -rebind).
// In Wallet mode the credentials are stored as the stack's Wallet item and the
// Wallet seals and signs the delivery; otherwise Homelab seals it itself.
// The result is ciphertext: it is the only form that leaves this process.
func (d *BackupDelivery) Seal(ctx context.Context, scope DeliveryScope, recipient Recipient, operation string) ([]byte, error) {
	if err := d.validateSealInputs(recipient, operation); err != nil {
		return nil, err
	}
	pin, pinned, err := d.custody.Recipient(ctx, scope.TenantID, scope.StackID, scope.StoreNodeRef)
	if err != nil {
		return nil, err
	}
	if !pinned {
		return nil, errors.New("managed backup delivery requires an enrolled pinned recipient")
	}
	if !recipientMatchesPin(recipient, pin) {
		return nil, backupstore.ErrRecipientSubstituted
	}
	return d.sealVerifiedRecipient(ctx, scope, recipient, operation)
}

// SealReplacement verifies the replacement destination's staged recipient pin
// in stack_backup_replacement_handoffs and seals the backup credentials to it.
func (d *BackupDelivery) SealReplacement(ctx context.Context, scope ReplacementScope, recipient Recipient, operation string) ([]byte, error) {
	if err := d.validateSealInputs(recipient, operation); err != nil {
		return nil, err
	}
	pin, staged, err := d.custody.ReplacementRecipient(ctx, scope.TenantID, scope.StackID, scope.ReplacementID)
	if err != nil {
		return nil, err
	}
	if !staged {
		return nil, errors.New("managed backup replacement delivery requires a staged replacement recipient")
	}
	if (scope.DestinationLeaseID != "" && pin.DestinationLeaseID != scope.DestinationLeaseID) ||
		(scope.DestinationServerID != "" && pin.DestinationServerID != scope.DestinationServerID) ||
		(scope.DestinationResourceGeneration != "" && pin.DestinationResourceGeneration != scope.DestinationResourceGeneration) ||
		!recipientMatchesPin(recipient, pin.RecipientPin) {
		return nil, backupstore.ErrRecipientSubstituted
	}
	return d.sealVerifiedRecipient(ctx, DeliveryScope{
		TenantID:     scope.TenantID,
		StackID:      scope.StackID,
		OwnerID:      scope.OwnerID,
		StoreNodeRef: pin.StoreNodeRef,
	}, recipient, operation)
}

func (d *BackupDelivery) validateSealInputs(recipient Recipient, operation string) error {
	if d == nil || len(recipient.Public) == 0 {
		return errors.New("managed backup delivery requires an admitted recipient")
	}
	if operation != hostdelivery.OperationBackupTargetImport && operation != hostdelivery.OperationBackupTargetRebind {
		return errors.New("managed backup delivery supports only target import and rebind")
	}
	if d.walletMode && d.wallet == nil {
		return ErrBackupWalletUnavailable
	}
	return nil
}

func recipientMatchesPin(recipient Recipient, pin backupstore.RecipientPin) bool {
	return pin.Fingerprint == recipient.Fingerprint &&
		pin.Generation == recipient.Generation &&
		pin.SiteRef == recipient.SiteRef &&
		pin.NodeRef == recipient.NodeRef &&
		hostdelivery.Fingerprint(recipient.Public) == pin.Fingerprint
}

// targetMaterial builds the store access a server receives. It is the one place
// that decides who holds the key of a home's copies. With serverKey or ownerKey
// the password kombify keeps is left out, the server encrypts with a key of its
// own, and kombify can never open what it stores. On the Owner's own hardware
// that is the server's own key. For an Owner who keeps the key alone on a server
// that kombify operates it is a new one, because copies kombify could open hold
// the server's own.
func targetMaterial(credentials backupstore.Credentials, copyPolicy map[string]any, serverKey, ownerKey bool) ([]byte, error) {
	material := map[string]any{
		"endpoint": credentials.Endpoint, "bucket": credentials.Bucket, "prefix": "", "region": backupTargetRegion,
		"accessKeyId": credentials.AccessKeyID, "secretAccessKey": credentials.SecretAccessKey,
	}
	if copyPolicy != nil {
		material["copyPolicy"] = copyPolicy
	}
	if ownerKey {
		material["ownerKey"] = true
	}
	if !serverKey && !ownerKey {
		material["passphrase"] = credentials.RepositoryPassword
	}
	payload, err := json.Marshal(material)
	if err != nil {
		return nil, errors.New("encode managed backup target material")
	}
	return payload, nil
}

func (d *BackupDelivery) sealVerifiedRecipient(ctx context.Context, scope DeliveryScope, recipient Recipient, operation string) ([]byte, error) {
	if (scope.CopyPolicy != nil || scope.ServerKey || scope.OwnerKey) && operation != hostdelivery.OperationBackupTargetImport {
		return nil, errors.New("a remote copy is delivered only by a target import")
	}
	credentials, err := d.custody.Get(ctx, scope.TenantID, scope.StackID, scope.StoreNodeRef)
	if err != nil {
		return nil, fmt.Errorf("load managed backup custody: %w", err)
	}
	evidence, err := d.custodian.Ensure(ctx, scope.TenantID, scope.StackID, scope.StoreNodeRef)
	if err != nil {
		return nil, fmt.Errorf("ensure managed backup custody: %w", err)
	}
	verified, err := d.attest(ctx, credentials, evidence)
	if err != nil {
		return nil, fmt.Errorf("attest managed backup target: %w", err)
	}
	if _, err := d.custody.RecordAttestation(ctx, scope.TenantID, scope.StackID, scope.StoreNodeRef, verified); err != nil {
		return nil, fmt.Errorf("persist managed backup target attestation: %w", err)
	}
	payload, err := targetMaterial(credentials, scope.CopyPolicy, scope.ServerKey, scope.OwnerKey)
	if err != nil {
		return nil, err
	}
	defer clear(payload)
	if d.walletMode {
		return d.deliverThroughWallet(ctx, scope, recipient, operation, payload)
	}
	now := d.now().UTC()
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, errors.New("managed backup delivery cannot draw an operation id")
	}
	return hostdelivery.Seal(recipient.Public, hostdelivery.Context{
		TenantRef: stackkitcommand.DeliveryTenantRef(scope.TenantID), DeliveryRef: "backup-target/" + scope.StackID, ItemVersion: backupTargetItemVersion,
		SiteRef: recipient.SiteRef, NodeRef: recipient.NodeRef, BindingGeneration: recipient.Generation, Operation: operation,
		RecipientFingerprint: recipient.Fingerprint, OperationID: hex.EncodeToString(random),
		IssuedAt: now.Format(time.RFC3339Nano), NotAfter: now.Add(deliveryLifetime).Format(time.RFC3339Nano),
	}, payload, now)
}

// RecordNodeBinding stores the references the node issued after an import, or
// checks that a rebind reproduced exactly the ones already recorded.
func (d *BackupDelivery) RecordNodeBinding(ctx context.Context, scope DeliveryScope, binding backupstore.NodeBinding) error {
	return d.custody.RecordNodeBinding(ctx, scope.TenantID, scope.StackID, scope.StoreNodeRef, binding)
}

// NodeBinding returns the references the node issued for its own custody.
func (d *BackupDelivery) NodeBinding(ctx context.Context, scope DeliveryScope) (backupstore.NodeBinding, error) {
	return d.custody.NodeBinding(ctx, scope.TenantID, scope.StackID, scope.StoreNodeRef)
}

// ReplacementScope identifies a customer-accepted, zero-charge Memory Cube S
// support replacement destination allowed to stage its own recipient key and
// node binding before cutover without disturbing the live source node's custody.
type ReplacementScope struct {
	TenantID                      string
	StackID                       string
	OwnerID                       string
	ReplacementID                 string
	DestinationLeaseID            string
	DestinationServerID           string
	DestinationResourceGeneration string
	// StoreNodeRef is the store row the destination's pin belongs to,
	// derived by the caller from the destination's kit node ('' for a Cloud
	// Kit destination, cloud-edge for a Modern Cloud server). A statement
	// naming another store node is refused.
	StoreNodeRef string
}

// AdmitReplacementRecipient admits and stages a replacement destination node's
// recipient key in stack_backup_replacement_handoffs without touching the
// source node's active pin in stack_backup_stores.
func (d *BackupDelivery) AdmitReplacementRecipient(ctx context.Context, scope ReplacementScope, challenge string, statementJSON []byte) (Recipient, error) {
	scope.TenantID = strings.TrimSpace(scope.TenantID)
	scope.StackID = strings.TrimSpace(scope.StackID)
	scope.ReplacementID = strings.TrimSpace(scope.ReplacementID)
	scope.DestinationLeaseID = strings.TrimSpace(scope.DestinationLeaseID)
	scope.DestinationServerID = strings.TrimSpace(scope.DestinationServerID)
	scope.DestinationResourceGeneration = strings.TrimSpace(scope.DestinationResourceGeneration)
	if d == nil || scope.TenantID == "" || scope.StackID == "" || scope.ReplacementID == "" ||
		scope.DestinationLeaseID == "" || scope.DestinationServerID == "" || scope.DestinationResourceGeneration == "" ||
		challenge == "" {
		return Recipient{}, errors.New("managed backup replacement delivery requires exact tenant, stack, replacement, destination identity, and challenge")
	}
	var statement hostdelivery.Statement
	if err := json.Unmarshal(statementJSON, &statement); err != nil {
		return Recipient{}, errors.New("managed backup recipient statement is invalid")
	}
	stagedPin, staged, err := d.custody.ReplacementRecipient(ctx, scope.TenantID, scope.StackID, scope.ReplacementID)
	if err != nil {
		return Recipient{}, err
	}
	ownerKey := statement.OwnerPublic
	if staged {
		ownerKey = stagedPin.OwnerKey
	}
	owner, err := base64.RawStdEncoding.Strict().DecodeString(ownerKey)
	if err != nil || len(owner) != ed25519.PublicKeySize {
		return Recipient{}, errors.New("managed backup recipient owner key is invalid")
	}
	if err := hostdelivery.VerifyStatement(statement, ed25519.PublicKey(owner), challenge, d.now(), recipientStatementMaxAge); err != nil {
		return Recipient{}, err
	}
	// The destination is the Cloud Kit node (cloud-main, its identity form)
	// or the Cloud server of a Modern Homelab (cloud-edge, the plain form
	// Home countersigned for its member). The statement was just dispatched
	// to the destination agent and verified, so its node names the store
	// row the staged pin belongs to.
	storeNodeRef := ""
	if err = requireRecipientPlace(statement, owner, cloudOperationsSite, cloudOperationsNode); err != nil {
		if statement.SiteRef == modernCloudSite && statement.NodeRef == modernCloudNode {
			storeNodeRef = modernCloudNode
		} else {
			return Recipient{}, err
		}
	}
	if storeNodeRef != strings.TrimSpace(scope.StoreNodeRef) {
		return Recipient{}, backupstore.ErrRecipientSubstituted
	}
	if storeNodeRef == modernCloudNode {
		// The same rule as AdmitRecipient: only Home's countersigned
		// statement, with the Owner key already pinned for home-main, and
		// only once Home has its store.
		homePin, homePinned, err := d.custody.Recipient(ctx, scope.TenantID, scope.StackID, modernHomeNode)
		if errors.Is(err, backupstore.ErrCustodyNotFound) || (err == nil && !homePinned) {
			return Recipient{}, backupstore.ErrStoreNotYetAvailable
		}
		if err != nil {
			return Recipient{}, err
		}
		if statement.OwnerPublic != homePin.OwnerKey {
			return Recipient{}, backupstore.ErrRecipientSubstituted
		}
	}
	if _, err := d.custodian.Ensure(ctx, scope.TenantID, scope.StackID, storeNodeRef); err != nil {
		return Recipient{}, fmt.Errorf("ensure managed backup custody: %w", err)
	}
	if staged && (stagedPin.Fingerprint != statement.Fingerprint || stagedPin.Generation != statement.Generation || stagedPin.SiteRef != statement.SiteRef || stagedPin.NodeRef != statement.NodeRef || stagedPin.StoreNodeRef != storeNodeRef) {
		return Recipient{}, backupstore.ErrRecipientSubstituted
	}
	if err := d.custody.StageReplacementRecipient(ctx, backupstore.ReplacementRecipientPin{
		RecipientPin: backupstore.RecipientPin{
			TenantID:     scope.TenantID,
			StackID:      scope.StackID,
			StoreNodeRef: storeNodeRef,
			OwnerKey:     statement.OwnerPublic,
			OwnerKeyID:   statement.OwnerKeyID,
			Fingerprint:  statement.Fingerprint,
			Generation:   statement.Generation,
			SiteRef:      statement.SiteRef,
			NodeRef:      statement.NodeRef,
		},
		ReplacementID:                 scope.ReplacementID,
		DestinationLeaseID:            scope.DestinationLeaseID,
		DestinationServerID:           scope.DestinationServerID,
		DestinationResourceGeneration: scope.DestinationResourceGeneration,
	}); err != nil {
		return Recipient{}, err
	}
	public, err := base64.RawStdEncoding.Strict().DecodeString(statement.RecipientKey)
	if err != nil {
		return Recipient{}, errors.New("managed backup recipient key is invalid")
	}
	return Recipient{
		Public: public, Fingerprint: statement.Fingerprint, Generation: statement.Generation, SiteRef: statement.SiteRef, NodeRef: statement.NodeRef,
		Statement: append(json.RawMessage(nil), statementJSON...), Challenge: challenge,
	}, nil
}

// RecordReplacementNodeBinding records the destination node's binding on the
// staged replacement handoff row.
func (d *BackupDelivery) RecordReplacementNodeBinding(ctx context.Context, scope ReplacementScope, binding backupstore.NodeBinding) error {
	return d.custody.RecordReplacementNodeBinding(ctx, scope.TenantID, scope.StackID, scope.ReplacementID, binding)
}

// ReplacementNodeBinding returns the node binding recorded on the staged or
// committed replacement handoff row.
func (d *BackupDelivery) ReplacementNodeBinding(ctx context.Context, tenantID, stackID, replacementID string) (backupstore.NodeBinding, error) {
	return d.custody.ReplacementNodeBinding(ctx, tenantID, stackID, replacementID)
}

// CommitReplacementCustody promotes the staged replacement pin and binding into
// stack_backup_stores after destination writes are observed at cutover.
func (d *BackupDelivery) CommitReplacementCustody(ctx context.Context, tenantID, stackID, replacementID string) error {
	return d.custody.CommitReplacementCustody(ctx, tenantID, stackID, replacementID)
}

// DiscardReplacementCustody marks any staged replacement handoff as rolled_back
// on pre-cutover rollback, leaving stack_backup_stores intact for the source node.
func (d *BackupDelivery) DiscardReplacementCustody(ctx context.Context, tenantID, stackID, replacementID string) error {
	return d.custody.DiscardReplacementCustody(ctx, tenantID, stackID, replacementID)
}

// AttestTarget re-verifies the provisioned target with the credentials Core
// holds and returns the opaque reference of the fresh observation. The custody
// must not change while it runs.
func (d *BackupDelivery) AttestTarget(ctx context.Context, tenantID, stackID, storeNodeRef string) (string, error) {
	credentials, err := d.custody.Get(ctx, tenantID, stackID, storeNodeRef)
	if err != nil {
		return "", err
	}
	evidence, err := d.custody.Evidence(ctx, tenantID, stackID, storeNodeRef)
	if err != nil {
		return "", err
	}
	input := evidence
	input.AttestationEvidence = nil
	fresh, err := d.attest(ctx, credentials, input)
	if err != nil {
		return "", fmt.Errorf("managed backup target attestation failed")
	}
	if fresh.ObservedAt.IsZero() || d.now().Sub(fresh.ObservedAt) > time.Minute || fresh.ObservedAt.After(d.now().Add(time.Minute)) ||
		!bytes.Equal(fresh.TargetEvidence, evidence.TargetEvidence) || !bytes.Equal(fresh.BindingEvidence, evidence.BindingEvidence) {
		return "", errors.New("managed backup target evidence differs")
	}
	after, err := d.custody.Evidence(ctx, tenantID, stackID, storeNodeRef)
	if err != nil || !bytes.Equal(after.TargetEvidence, evidence.TargetEvidence) || !bytes.Equal(after.BindingEvidence, evidence.BindingEvidence) {
		return "", errors.New("managed backup custody changed during attestation")
	}
	return backupbinding.OpaqueReference("backup-custody-attestation", fresh.AttestationEvidence)
}

// NodeOwnerPublicKey returns the pinned Ed25519 Owner public key for the
// enrolled node of (tenantID, stackID), failing closed when absent or invalid.
func (d *BackupDelivery) NodeOwnerPublicKey(ctx context.Context, tenantID, stackID, storeNodeRef string) ([]byte, error) {
	if d == nil || d.custody == nil {
		return nil, errors.New("managed backup custody is not configured")
	}
	pin, pinned, err := d.custody.Recipient(ctx, tenantID, stackID, storeNodeRef)
	if err != nil {
		return nil, err
	}
	if !pinned {
		return nil, errors.New("managed backup node owner key is not enrolled")
	}
	owner, err := base64.RawStdEncoding.Strict().DecodeString(pin.OwnerKey)
	if err != nil || len(owner) != ed25519.PublicKeySize {
		return nil, errors.New("managed backup node owner key is invalid")
	}
	return owner, nil
}
