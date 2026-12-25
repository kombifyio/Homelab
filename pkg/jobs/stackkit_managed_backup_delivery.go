package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// ManagedBackupRecipient is a node recipient key the control plane admitted for
// sealing. It is opaque to the job layer. Statement and Challenge are the
// node's statement and the challenge it answers, which the kombify Wallet
// verifies again before it seals in Wallet mode.
type ManagedBackupRecipient struct {
	Public      []byte
	Fingerprint string
	Generation  uint64
	SiteRef     string
	NodeRef     string
	Statement   []byte
	Challenge   string
	// AgentID is the server's Agent, under which the Wallet records the
	// delivery so a detach withdraws the node.
	AgentID string
}

// ManagedBackupNodeBinding holds the references the node issued for its own
// backup custody.
type ManagedBackupNodeBinding struct {
	BackupTargetRef       string
	CustodyAttestationRef string
}

// ManagedBackupDeliveryScope names the stack a delivery is for and the place of
// its server in the kit's StackSpec. OwnerID is the stack owner whose Wallet
// holds the target in Wallet mode.
type ManagedBackupDeliveryScope struct {
	TenantID string
	StackID  string
	OwnerID  string
	SiteRef  string
	NodeRef  string
	// StoreNodeRef is the store row's server within the stack: '' for its
	// one server, the kit node name beside it.
	StoreNodeRef string
	// RemoteCopy is set when the store comes with the owner's plan and is added
	// to a running server; nil when the server's own StackSpec selected it.
	RemoteCopy *RemoteCopyPolicy
}

// ManagedBackupTargetDelivery moves the managed off-site backup credentials to
// the node that owns them. The node proves its recipient key, opens a delivery
// sealed to it into its own encrypted custody and issues its own backup-target
// binding. The control plane builds no binding and sends no credential in the
// clear: everything it dispatches is ciphertext or public.
type ManagedBackupTargetDelivery interface {
	NewChallenge() (string, error)
	// DeliveryAuthority is the kombify Wallet's public delivering key the node
	// pins before a delivery when the Wallet delivers (Wallet mode); both are
	// empty when Homelab seals itself. In Wallet mode without a configured
	// Wallet it fails closed.
	DeliveryAuthority() (key, keyID string, err error)
	AdmitRecipient(ctx context.Context, scope ManagedBackupDeliveryScope, challenge string, statement []byte) (ManagedBackupRecipient, error)
	// Seal returns the sealed envelope for backup_target_import or
	// backup_target_rebind.
	Seal(ctx context.Context, scope ManagedBackupDeliveryScope, recipient ManagedBackupRecipient, operation string) ([]byte, error)
	RecordNodeBinding(ctx context.Context, tenantID, stackID, nodeRef string, binding ManagedBackupNodeBinding) error
	NodeBinding(ctx context.Context, tenantID, stackID, nodeRef string) (ManagedBackupNodeBinding, error)
	// AttestTarget verifies the provisioned target read/write/delete with the
	// credentials Core holds and returns the opaque reference of that fresh
	// observation.
	AttestTarget(ctx context.Context, tenantID, stackID, nodeRef string) (string, error)
}

// ManagedBackupReplacementScope identifies an authorized replacement destination
// node staging its own recipient pin and node binding prior to cutover.
type ManagedBackupReplacementScope struct {
	TenantID                      string
	StackID                       string
	OwnerID                       string
	ReplacementID                 string
	DestinationLeaseID            string
	DestinationServerID           string
	DestinationResourceGeneration string
	// StoreNodeRef is the destination store's node within the stack (''
	// for a Cloud Kit destination, cloud-edge for a Modern Cloud server).
	StoreNodeRef string
}

// ManagedBackupReplacementDelivery extends ManagedBackupTargetDelivery for
// replacement-scoped staging, pre-cutover rollback discard, and post-write
// custody promotion. Non-replacement flows continue using AdmitRecipient and
// RecordNodeBinding strictly.
type ManagedBackupReplacementDelivery interface {
	AdmitReplacementRecipient(ctx context.Context, scope ManagedBackupReplacementScope, challenge string, statement []byte) (ManagedBackupRecipient, error)
	SealReplacement(ctx context.Context, scope ManagedBackupReplacementScope, recipient ManagedBackupRecipient, operation string) ([]byte, error)
	RecordReplacementNodeBinding(ctx context.Context, scope ManagedBackupReplacementScope, binding ManagedBackupNodeBinding) error
	ReplacementNodeBinding(ctx context.Context, tenantID, stackID, replacementID string) (ManagedBackupNodeBinding, error)
	CommitReplacementCustody(ctx context.Context, tenantID, stackID, replacementID string) error
	DiscardReplacementCustody(ctx context.Context, tenantID, stackID, replacementID string) error
}

// ManagedBackupDeliveryProvider is implemented by an Inventory authority that
// can also deliver the backup credentials to the node. It returns nil when the
// control plane has no backup custody configured.
type ManagedBackupDeliveryProvider interface {
	BackupDelivery() ManagedBackupTargetDelivery
}

// ManagedBackupOwnerKeyProvider resolves the pinned Ed25519 public key of the
// node's Owner custody so signed node receipts can be verified fail-closed.
type ManagedBackupOwnerKeyProvider interface {
	NodeOwnerPublicKey(ctx context.Context, tenantID, stackID, nodeRef string) ([]byte, error)
}

// managedBackupDeliveryOf returns the delivery authority behind the Inventory
// authority, or nil when there is none.
func managedBackupDeliveryOf(builder ManagedStackKitInventoryBuilder) ManagedBackupTargetDelivery {
	provider, ok := builder.(ManagedBackupDeliveryProvider)
	if !ok {
		return nil
	}
	return provider.BackupDelivery()
}

// deliverManagedBackupTarget runs one sealed delivery against the node: prove
// the recipient key, seal the provisioned credentials to it, let the node open
// them into its own custody, and record the binding the node issued. operation
// is StackKitLifecycleBackupTargetImport or StackKitLifecycleBackupTargetRebind.
// A rebind must reproduce the references already recorded: the node refuses
// different credentials, and a different reference would mean it custodies a
// different target than the one Core provisioned.
func deliverManagedBackupTarget(ctx context.Context, sender StackKitCommandSender, jobID string, base StackKitLifecycleRequest, release stackkitrelease.Release, delivery ManagedBackupTargetDelivery, operation string) (ManagedBackupNodeBinding, error) {
	if delivery == nil {
		return ManagedBackupNodeBinding{}, errors.New("managed backup delivery authority is not configured")
	}
	place, err := localExecutionBindingForNode(base.StackKit, base.NodeRef)
	if err != nil {
		return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: jobID + "-" + operation, Err: err}
	}
	scope := ManagedBackupDeliveryScope{
		TenantID: base.TenantID, StackID: base.StackID, OwnerID: base.OwnerID,
		SiteRef: place.SiteRef, NodeRef: place.NodeRef, RemoteCopy: base.remoteCopy,
		StoreNodeRef: storageNodeRefFor(base.StackKit, place.NodeRef),
	}
	challenge, err := delivery.NewChallenge()
	if err != nil {
		return ManagedBackupNodeBinding{}, err
	}
	authorityKey, authorityKeyID, err := delivery.DeliveryAuthority()
	if err != nil {
		return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: jobID + "-" + operation, Err: err}
	}
	if authorityKey != "" {
		// The Wallet signs what it delivers and seals only to a node that
		// pinned its key. Pinning the same key again is a no-op on the node.
		if version := AddressedStackKitVersion(ctx, base.TenantID, base.AgentID, release); !stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinWalletAIProviderRelease) {
			return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: jobID + "-" + operation,
				Err: fmt.Errorf("managed backup delivery through the kombify Wallet needs StackKits %s or newer; this server runs %s", stackkitcommand.MinWalletAIProviderRelease, version)}
		}
		pin := deliveryRequest(base, stackKitStepHostDeliveryRecipient)
		pin.RecipientChallenge, pin.DeliveryAuthorityKey, pin.DeliveryAuthorityKeyID = challenge, authorityKey, authorityKeyID
		var pinCommand *agentpb.StackKitCommand
		pinResult, pinCommandID, err := dispatchManagedDelivery(ctx, sender, jobID, pin, release, &pinCommand)
		if err != nil {
			return ManagedBackupNodeBinding{}, err
		}
		if _, err := stackkitcommand.ParseHostDeliveryStatement(pinCommand, pinResult); err != nil {
			return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: stackKitStepHostDeliveryRecipient, CommandID: pinCommandID, Err: err}
		}
	}
	recipientRequest := deliveryRequest(base, StackKitLifecycleBackupTargetRecipient)
	recipientRequest.RecipientChallenge = challenge
	var recipientCommand *agentpb.StackKitCommand
	result, commandID, err := dispatchManagedDelivery(ctx, sender, jobID, recipientRequest, release, &recipientCommand)
	if err != nil {
		return ManagedBackupNodeBinding{}, err
	}
	// The server may have answered this step to an earlier process already.
	challenge = recipientCommand.RecipientChallenge
	statement, err := stackkitcommand.ParseBackupTargetRecipientEvidence(recipientCommand, result)
	if err != nil {
		return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: StackKitLifecycleBackupTargetRecipient, CommandID: commandID, Err: err}
	}
	if isMemberRecipientStatement(statement.Statement) {
		// The Cloud member of a Modern Homelab holds no Owner key: Home
		// countersigns its statement before any authority seals to it. From
		// here on the delivery is the ordinary one, against the
		// countersigned statement.
		countersigned, err := countersignModernMemberRecipient(ctx, sender, jobID, base, release, challenge, statement.Statement)
		if err != nil {
			return ManagedBackupNodeBinding{}, err
		}
		statement.Statement = countersigned
	}
	var recipient ManagedBackupRecipient
	var repDelivery ManagedBackupReplacementDelivery
	if base.replacementBackupCustody != nil {
		var ok bool
		repDelivery, ok = delivery.(ManagedBackupReplacementDelivery)
		if !ok {
			return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: StackKitLifecycleBackupTargetRecipient, CommandID: commandID,
				Err: errors.New("managed backup delivery authority does not support replacement recipient handoff")}
		}
		recipient, err = repDelivery.AdmitReplacementRecipient(ctx, *base.replacementBackupCustody, challenge, statement.Statement)
	} else {
		recipient, err = delivery.AdmitRecipient(ctx, scope, challenge, statement.Statement)
	}
	if err != nil {
		return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: StackKitLifecycleBackupTargetRecipient, CommandID: commandID, Err: notTheServer{err}}
	}
	recipient.AgentID = base.AgentID
	var sealed []byte
	if base.replacementBackupCustody != nil {
		sealed, err = repDelivery.SealReplacement(ctx, *base.replacementBackupCustody, recipient, operation)
	} else {
		sealed, err = delivery.Seal(ctx, scope, recipient, operation)
	}
	if err != nil {
		return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: jobID + "-" + operation, Err: notTheServer{err}}
	}
	importRequest := deliveryRequest(base, operation)
	importRequest.SealedDelivery, importRequest.DeliveryTenantRef = sealed, stackkitcommand.DeliveryTenantRef(base.TenantID)
	var importCommand *agentpb.StackKitCommand
	result, commandID, err = dispatchManagedDelivery(ctx, sender, jobID, importRequest, release, &importCommand)
	if err != nil {
		return ManagedBackupNodeBinding{}, err
	}
	issued, err := stackkitcommand.ParseBackupTargetImportEvidence(importCommand, result)
	if err != nil {
		return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: err}
	}
	binding := ManagedBackupNodeBinding{BackupTargetRef: issued.BackupTargetRef, CustodyAttestationRef: issued.CustodyAttestationRef}
	if base.replacementBackupCustody != nil {
		if err := repDelivery.RecordReplacementNodeBinding(ctx, *base.replacementBackupCustody, binding); err != nil {
			return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: fmt.Errorf("the node-issued replacement backup binding does not match the recorded one: %w", err)}
		}
	} else if err := delivery.RecordNodeBinding(ctx, base.TenantID, base.StackID, scope.StoreNodeRef, binding); err != nil {
		return ManagedBackupNodeBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: notTheServer{fmt.Errorf("the node-issued backup binding does not match the recorded one: %w", err)}}
	}
	return binding, nil
}

// deliveryRequest is a delivery operation for the same stack: Owner-approved,
// bound to the generated spec, and carrying no Inventory because the node
// issues its own binding.
func deliveryRequest(base StackKitLifecycleRequest, operation string) StackKitLifecycleRequest {
	request := base
	request.Operation = operation
	request.OwnerApproved = true
	request.ExpectedSpecHash = ""
	request.InventoryJSON = nil
	request.CandidateSpecJSON = nil
	if request.BoundSpecPath != "" {
		request.SpecPath = request.BoundSpecPath
	}
	return request
}

func dispatchManagedDelivery(ctx context.Context, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release, dispatched **agentpb.StackKitCommand) (*agentpb.StackKitResult, string, error) {
	normalized, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return nil, "", err
	}
	return dispatchTypedStackKitOperation(ctx, sender, jobID, normalized, release, func(command *agentpb.StackKitCommand) { *dispatched = command })
}
