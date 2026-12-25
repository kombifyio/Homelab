package stackkitcommand

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

const (
	// MinHomeRestoreRelease is the first StackKits release with `stackkit backup
	// target restore`.
	MinHomeRestoreRelease = "v0.69.15"
	// MinOwnerKeyRelease is the first StackKits release that makes a key only
	// the Owner holds (`ownerKey` of `stackkit backup target import`).
	MinOwnerKeyRelease = "v0.69.17"
	// HomeRestoreKeyLifetime is how long a new server keeps the one-time key a
	// restore is sealed to.
	HomeRestoreKeyLifetime = 15 * time.Minute
	// HomeRestoreAlreadyHere is how StackKits refuses to restore onto a server
	// that is a home already.
	HomeRestoreAlreadyHere = "this workspace already holds a home"
	// HomeRestoreDeliveryPrefix marks the sealed delivery of a restore, before the
	// id of the restore. The Guard opens nothing else for one.
	HomeRestoreDeliveryPrefix = "home-restore/"
)

// IsHomeRestoreOperation reports the two operations that bring a lost home back
// onto a new, empty server.
func IsHomeRestoreOperation(operation agentpb.StackKitOperation) bool {
	return operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT ||
		operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE
}

func validateHomeRestoreCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return errors.New("StackKit home restore requires Owner approval")
	}
	if !ReleaseAtLeast(command.Release.Version, MinHomeRestoreRelease) {
		return fmt.Errorf("StackKit home restore needs StackKits %s or newer", MinHomeRestoreRelease)
	}
	if len(command.InventoryJson) != 0 || len(command.CandidateSpecJson) != 0 || len(command.AdvancedCapability) != 0 || command.DryRun {
		return errors.New("StackKit home restore takes no Inventory, candidate or capability: the copy holds the home")
	}
	challenge := strings.TrimSpace(command.RecipientChallenge)
	if challenge == "" || challenge != command.RecipientChallenge || len(challenge) > MaxRecipientChallengeBytes {
		return fmt.Errorf("StackKit home restore requires a bare challenge within %d bytes", MaxRecipientChallengeBytes)
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT {
		return nil
	}
	tenant := strings.TrimSpace(command.DeliveryTenantRef)
	if len(command.SealedDelivery) == 0 || len(command.SealedDelivery) > MaxSealedDeliveryBytes || tenant == "" || tenant != command.DeliveryTenantRef || len(tenant) > MaxDeliveryTenantRefBytes {
		return fmt.Errorf("StackKit home restore requires one sealed delivery within %d bytes and its tenant", MaxSealedDeliveryBytes)
	}
	return nil
}

// HomeRestoreRecipient is the one-time public key of a new server.
type HomeRestoreRecipient struct {
	RecipientKey string    `json:"recipientKey"`
	Challenge    string    `json:"challenge"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

// ParseHomeRestoreRecipient reads the public key a new server made for the
// dispatched challenge.
func ParseHomeRestoreRecipient(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) ([]byte, error) {
	var recipient HomeRestoreRecipient
	if err := homeRestoreData(command, result, agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT, &recipient); err != nil {
		return nil, err
	}
	public, err := base64.RawStdEncoding.Strict().DecodeString(recipient.RecipientKey)
	if err != nil || len(public) != 32 || recipient.Challenge != command.RecipientChallenge {
		return nil, errors.New("StackKit home restore recipient does not answer the dispatched challenge")
	}
	return public, nil
}

// HomeRestoreEvidence is what a finished restore brought back. It names no
// secret and no person.
type HomeRestoreEvidence struct {
	State string `json:"state"`
	Copy  struct {
		ID               string    `json:"id"`
		At               time.Time `json:"at"`
		StackKitsVersion string    `json:"stackkitsVersion"`
	} `json:"copy"`
	Data         []HomeRestoreItem    `json:"data"`
	Photos       []HomeRestoreItem    `json:"photos"`
	Missing      []HomeRestoreMissing `json:"missing"`
	DevicesEnded int                  `json:"devicesEnded"`
	// PeopleSuspended are the accounts the Owner has to admit again. Homelab
	// keeps their number only.
	PeopleSuspended []json.RawMessage `json:"peopleSuspended"`
	DeliverAgain    []json.RawMessage `json:"deliverAgain"`
}

// HomeRestoreItem is one app whose data or photos came back.
type HomeRestoreItem struct {
	App   string    `json:"app"`
	At    time.Time `json:"at"`
	Bytes int64     `json:"bytes"`
}

// HomeRestoreMissing is one app whose photos the copy does not hold.
type HomeRestoreMissing struct {
	App    string `json:"app"`
	Reason string `json:"reason"`
}

// ParseHomeRestoreEvidence reads what a finished restore brought back.
func ParseHomeRestoreEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (HomeRestoreEvidence, error) {
	var evidence HomeRestoreEvidence
	if err := homeRestoreData(command, result, agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE, &evidence); err != nil {
		return HomeRestoreEvidence{}, err
	}
	if evidence.State != "restored" || evidence.Copy.At.IsZero() {
		return HomeRestoreEvidence{}, errors.New("StackKit home restore names no restored copy")
	}
	return evidence, nil
}

func homeRestoreData(command *agentpb.StackKitCommand, result *agentpb.StackKitResult, operation agentpb.StackKitOperation, data any) error {
	if command == nil || result == nil || !result.Success || command.Operation != operation {
		return errors.New("successful StackKit home restore evidence is required")
	}
	envelope := struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          any    `json:"data"`
	}{Data: data}
	if len(result.CommandResultJson) > maxResultBytes || json.Unmarshal(result.CommandResultJson, &envelope) != nil ||
		envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(operation) || envelope.Status != commandResultStatusSuccess {
		return errors.New("StackKit home restore evidence is invalid")
	}
	return nil
}
