package stackkitcommand

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// MinWalletAIProviderRelease is the first StackKits release whose CLI binds an
// external AI provider key to a delivered Wallet item (`stackkit setup
// ai-provider`, StackKits #2037). The Wallet item and host delivery recipient
// commands are older; the three ship to a node together.
const MinWalletAIProviderRelease = "v0.53.0"

const (
	maxAuthorityKeyIDBytes = 128
	maxAIProviderURLBytes  = 512
)

// MeRegistrationWorkload marks a Wallet item import that stores the home's own
// kombify.me registration.
const MeRegistrationWorkload = "kombify-me"

var (
	walletItemRefPattern = regexp.MustCompile(`^itm_[a-z2-7]{26}$`)
	authorityKeyIDRegexp = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
)

// IsWalletItemDeliveryOperation reports the operations that bring a kombify
// Wallet item to the node and bind it to the external AI provider. They carry
// public values and ciphertext only: the Wallet seals the value to the node.
func IsWalletItemDeliveryOperation(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
		return true
	default:
		return false
	}
}

// NormalizeAIProviderBaseURL mirrors StackKits: an https base URL without
// credentials, query or fragment, of safe ASCII, without a trailing slash.
func NormalizeAIProviderBaseURL(raw string) (string, error) {
	invalid := fmt.Errorf("the external provider needs an https base URL without credentials, query or fragment")
	value := strings.TrimRight(strings.TrimSpace(raw), "/")
	if value == "" || len(value) > maxAIProviderURLBytes {
		return "", invalid
	}
	for _, c := range value {
		if c <= 0x20 || c >= 0x7f || strings.ContainsRune(`"\<>&$'`+"`", c) {
			return "", invalid
		}
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" {
		return "", invalid
	}
	return value, nil
}

// ValidWalletItemRef reports a kombify Wallet item id.
func ValidWalletItemRef(value string) bool { return walletItemRefPattern.MatchString(value) }

// validateWalletItemDeliveryFields keeps each input on the operation that
// consumes it.
func validateWalletItemDeliveryFields(command *agentpb.StackKitCommand) error {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT &&
		(command.DeliveryAuthorityKey != "" || command.DeliveryAuthorityKeyId != "") {
		return fmt.Errorf("StackKit delivery authority is only valid for host delivery recipient")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP &&
		(command.AiProviderBaseUrl != "" || command.AiProviderDisable) {
		return fmt.Errorf("StackKit AI provider fields are only valid for AI provider setup")
	}
	if command.WalletItemRef != "" && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP && !IsWorkloadRelocationOperation(command.Operation) {
		if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT || !ValidWalletItemRef(command.WalletItemRef) {
			return fmt.Errorf("StackKit Wallet item reference does not belong to this operation")
		}
	}
	return nil
}

func validateWalletItemDeliveryCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit Wallet item delivery requires Owner approval")
	}
	if !ReleaseAtLeast(command.Release.Version, MinWalletAIProviderRelease) {
		return fmt.Errorf("StackKit Wallet item delivery requires StackKits %s or newer", MinWalletAIProviderRelease)
	}
	if len(command.InventoryJson) != 0 || len(command.CandidateSpecJson) != 0 || len(command.AdvancedCapability) != 0 || command.DryRun || command.Offline {
		return fmt.Errorf("StackKit Wallet item delivery takes no Inventory, candidate, capability, dry run or offline mode")
	}
	if command.WorkloadRef != "" && (command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT ||
		(command.WorkloadRef != "paperwork" && command.WorkloadRef != "paperwork-move" && command.WorkloadRef != MeRegistrationWorkload) || !ValidWalletItemRef(command.WalletItemRef)) {
		return fmt.Errorf("StackKit Wallet delivery workload must name a known import and its exact item")
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT:
		challenge := command.RecipientChallenge
		if challenge == "" || challenge != strings.TrimSpace(challenge) || len(challenge) > MaxRecipientChallengeBytes {
			return fmt.Errorf("StackKit host delivery recipient requires a bare challenge within %d bytes", MaxRecipientChallengeBytes)
		}
		if (command.DeliveryAuthorityKey == "") != (command.DeliveryAuthorityKeyId == "") {
			return fmt.Errorf("StackKit delivery authority needs both its key and key id")
		}
		if command.DeliveryAuthorityKey != "" {
			key, err := base64.RawStdEncoding.Strict().DecodeString(command.DeliveryAuthorityKey)
			if err != nil || len(key) != 32 || !authorityKeyIDRegexp.MatchString(command.DeliveryAuthorityKeyId) {
				return fmt.Errorf("StackKit delivery authority must be an Ed25519 public key and a bare key id")
			}
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
		tenant := command.DeliveryTenantRef
		if len(command.SealedDelivery) == 0 || len(command.SealedDelivery) > MaxSealedDeliveryBytes || tenant == "" || tenant != strings.TrimSpace(tenant) || len(tenant) > MaxDeliveryTenantRefBytes {
			return fmt.Errorf("%s requires one sealed delivery within %d bytes and its tenant", walletItemDeliveryCommandName(command.Operation), MaxSealedDeliveryBytes)
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP:
		if command.AiProviderDisable {
			if command.AiProviderBaseUrl != "" || command.WalletItemRef != "" || command.DeliveryTenantRef != "" {
				return fmt.Errorf("StackKit AI provider removal takes no provider, item or tenant")
			}
			return nil
		}
		if normalized, err := NormalizeAIProviderBaseURL(command.AiProviderBaseUrl); err != nil || normalized != command.AiProviderBaseUrl {
			return fmt.Errorf("StackKit AI provider setup requires a normalized https base URL")
		}
		tenant := command.DeliveryTenantRef
		if !ValidWalletItemRef(command.WalletItemRef) || tenant == "" || tenant != strings.TrimSpace(tenant) || len(tenant) > MaxDeliveryTenantRefBytes {
			return fmt.Errorf("StackKit AI provider setup requires a Wallet item and its tenant")
		}
	}
	return nil
}

// WalletItemDeliveryArgs is the argv of one Wallet item delivery operation.
// No value ever reaches it: the envelope travels on stdin.
func WalletItemDeliveryArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if err := validateWalletItemDeliveryCommand(command); err != nil {
		return nil, err
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT:
		args := []string{"host", "delivery", "recipient", "--challenge", command.RecipientChallenge}
		if command.DeliveryAuthorityKey != "" {
			args = append(args, "--authority-key", command.DeliveryAuthorityKey, "--authority-key-id", command.DeliveryAuthorityKeyId)
		}
		return append(args, "--owner-approve"), nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT:
		args := []string{"wallet-item", "import", "--tenant-ref", command.DeliveryTenantRef, "--owner-approve"}
		if command.WalletItemRef != "" {
			flag := "--wiki-registry-item"
			switch command.WorkloadRef {
			case "paperwork-move":
				flag = "--paperwork-move-item"
			case "paperwork":
				flag = "--paperwork-registry-item"
			case MeRegistrationWorkload:
				flag = "--me-registration-item"
			}
			args = append(args, flag, command.WalletItemRef)
		}
		return args, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
		return []string{"host", "ssh", "apply", "--tenant-ref", command.DeliveryTenantRef, "--owner-approve"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP:
		if command.AiProviderDisable {
			return []string{"setup", "ai-provider", "--disable", "--json"}, nil
		}
		return []string{"setup", "ai-provider", "--base-url", command.AiProviderBaseUrl, "--tenant-ref", command.DeliveryTenantRef, "--wallet-item", command.WalletItemRef, "--json"}, nil
	default:
		return nil, fmt.Errorf("unsupported StackKit Wallet item operation %s", command.Operation.String())
	}
}

func walletItemDeliveryCommandName(operation agentpb.StackKitOperation) string {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT:
		return "stackkit host delivery recipient"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT:
		return "stackkit wallet-item import"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP:
		return "stackkit setup ai-provider"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
		return "stackkit host ssh apply"
	default:
		return ""
	}
}

// HostDeliveryStatement is the node's owner-signed recipient statement, still
// unverified here: the Wallet verifies its signature against the owner key the
// item's host target names before it seals anything to the key.
type HostDeliveryStatement struct {
	Statement      json.RawMessage
	SiteRef        string
	NodeRef        string
	OwnerPublicKey string
}

func decodeWalletItemEnvelope(command *agentpb.StackKitCommand, result *agentpb.StackKitResult, operation agentpb.StackKitOperation) (json.RawMessage, error) {
	if command == nil || result == nil || !result.Success || command.Operation != operation {
		return nil, fmt.Errorf("successful StackKit %s evidence is required", walletItemDeliveryCommandName(operation))
	}
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return nil, fmt.Errorf("decode StackKit %s evidence: %w", walletItemDeliveryCommandName(operation), err)
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != walletItemDeliveryCommandName(operation) || envelope.Status != commandResultStatusSuccess {
		return nil, fmt.Errorf("StackKit %s evidence identity is invalid", walletItemDeliveryCommandName(operation))
	}
	return envelope.Data, nil
}

// MemberRecipientStatementAPIVersion is the apiVersion of the recipient
// statement the Cloud member of a Modern Homelab prints: signed by its member
// key, plain Site and node, no Owner public key. Home countersigns it before
// any authority seals to it.
const MemberRecipientStatementAPIVersion = "stackkit.member-recipient-statement/v1"

// ParseHostDeliveryStatement admits a recipient statement that answers the
// dispatched challenge and names the node's Site and node. A member statement
// (Modern Cloud) carries no Owner public key; its OwnerPublicKey is empty and
// callers that seal to an Owner-signed statement must countersign it first.
func ParseHostDeliveryStatement(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (HostDeliveryStatement, error) {
	data, err := decodeWalletItemEnvelope(command, result, agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT)
	if err != nil {
		return HostDeliveryStatement{}, err
	}
	var statement struct {
		APIVersion  string `json:"apiVersion"`
		Challenge   string `json:"challenge"`
		SiteRef     string `json:"siteRef"`
		NodeRef     string `json:"nodeRef"`
		OwnerPublic string `json:"ownerPublicKey"`
	}
	if json.Unmarshal(data, &statement) != nil || statement.Challenge != command.RecipientChallenge ||
		statement.SiteRef == "" || statement.NodeRef == "" ||
		(statement.OwnerPublic == "" && statement.APIVersion != MemberRecipientStatementAPIVersion) {
		return HostDeliveryStatement{}, fmt.Errorf("StackKit host delivery recipient evidence does not answer the dispatched challenge")
	}
	return HostDeliveryStatement{Statement: data, SiteRef: statement.SiteRef, NodeRef: statement.NodeRef, OwnerPublicKey: statement.OwnerPublic}, nil
}

// WalletItemImportEvidence names the item and version the node now holds.
type WalletItemImportEvidence struct {
	ItemRef string
	Version uint64
}

// ParseWalletItemImportEvidence admits a successful import for the tenant the
// delivery was addressed to.
func ParseWalletItemImportEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (WalletItemImportEvidence, error) {
	data, err := decodeWalletItemEnvelope(command, result, agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT)
	if err != nil {
		return WalletItemImportEvidence{}, err
	}
	var receipt struct {
		TenantRef string `json:"tenantRef"`
		ItemRef   string `json:"itemRef"`
		Version   uint64 `json:"version"`
	}
	if json.Unmarshal(data, &receipt) != nil || receipt.TenantRef != command.DeliveryTenantRef || !ValidWalletItemRef(receipt.ItemRef) || receipt.Version == 0 {
		return WalletItemImportEvidence{}, fmt.Errorf("StackKit Wallet item import evidence is invalid")
	}
	if command.WalletItemRef != "" && receipt.ItemRef != command.WalletItemRef {
		return WalletItemImportEvidence{}, fmt.Errorf("StackKit Wallet item import does not match the dispatched item")
	}
	return WalletItemImportEvidence{ItemRef: receipt.ItemRef, Version: receipt.Version}, nil
}

// AIProviderEvidence is the secret-free outcome of AI provider setup.
type AIProviderEvidence struct {
	Enabled  bool
	BaseURL  string
	ItemRef  string
	SpecHash string
}

// ParseAIProviderEvidence admits a setup result that matches the dispatched
// provider and item, or a removal.
func ParseAIProviderEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (AIProviderEvidence, error) {
	data, err := decodeWalletItemEnvelope(command, result, agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP)
	if err != nil {
		return AIProviderEvidence{}, err
	}
	var outcome struct {
		WorkloadRef string `json:"workloadRef"`
		Provider    string `json:"provider"`
		BaseURL     string `json:"baseUrl"`
		ItemRef     string `json:"itemRef"`
		SpecHash    string `json:"specHash"`
	}
	if json.Unmarshal(data, &outcome) != nil || outcome.WorkloadRef != "ai" || !specHashPattern.MatchString(outcome.SpecHash) {
		return AIProviderEvidence{}, fmt.Errorf("StackKit AI provider evidence is invalid")
	}
	if command.AiProviderDisable {
		if outcome.Provider != "disabled" {
			return AIProviderEvidence{}, fmt.Errorf("StackKit AI provider evidence does not confirm the removal")
		}
		return AIProviderEvidence{SpecHash: outcome.SpecHash}, nil
	}
	if outcome.Provider != "enabled" || outcome.BaseURL != command.AiProviderBaseUrl || outcome.ItemRef != command.WalletItemRef {
		return AIProviderEvidence{}, fmt.Errorf("StackKit AI provider evidence does not match the dispatched provider")
	}
	return AIProviderEvidence{Enabled: true, BaseURL: outcome.BaseURL, ItemRef: outcome.ItemRef, SpecHash: outcome.SpecHash}, nil
}

func validateWalletItemDeliveryResult(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	var err error
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT:
		_, err = ParseHostDeliveryStatement(command, result)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT:
		if command.WorkloadRef == "paperwork-move" {
			_, err = ParsePaperworkMoveEvidence(command, result)
		} else {
			_, err = ParseWalletItemImportEvidence(command, result)
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP:
		_, err = ParseAIProviderEvidence(command, result)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
		_, err = ParseSSHApplyEvidence(command, result)
	}
	return err
}

// SSHApplyEvidence is the secret-free outcome of `stackkit host ssh apply`:
// the SSH delivery the node applied and the state its sshd is now in.
type SSHApplyEvidence struct {
	Operation      string   `json:"operation"`
	State          string   `json:"state"`
	TrustedCAKeys  int      `json:"trusted_ca_keys"`
	Users          []string `json:"users,omitempty"`
	CleanupPending []string `json:"cleanup_pending,omitempty"`
	// WithheldLogins are the agent logins the node could not prove, with its reason.
	WithheldLogins map[string]string `json:"withheld_logins,omitempty"`
}

// RepairLogin is the agent login that repairs a server (StackKits ADR-0058).
const RepairLogin = "stackkit-operate"

var sshApplyStates = map[string]map[string]bool{
	"ssh-ca-trust":         {"trusted": true, "revoked": true},
	"ssh-ca-revoke":        {"revoked": true},
	"ssh-host-certificate": {"installed": true},
}

// ParseSSHApplyEvidence admits a successful SSH delivery: a known operation in
// a state that operation can reach, and a CA trust that names its users.
func ParseSSHApplyEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (SSHApplyEvidence, error) {
	data, err := decodeWalletItemEnvelope(command, result, agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY)
	if err != nil {
		return SSHApplyEvidence{}, err
	}
	var outcome struct {
		Operation      string   `json:"operation"`
		State          string   `json:"state"`
		TrustedCAKeys  int      `json:"trustedCaKeys"`
		Users          []string `json:"users"`
		CleanupPending []string `json:"cleanupPending"`
		ObserveFailure string   `json:"observeFailure"`
		OperateFailure string   `json:"operateFailure"`
		AgentLogins    []string `json:"agentLogins"`
	}
	if json.Unmarshal(data, &outcome) != nil || !sshApplyStates[outcome.Operation][outcome.State] || outcome.TrustedCAKeys < 0 ||
		(outcome.State == "trusted" && (outcome.TrustedCAKeys == 0 || len(outcome.Users) == 0)) {
		return SSHApplyEvidence{}, fmt.Errorf("StackKit host ssh apply evidence is invalid")
	}
	evidence := SSHApplyEvidence{
		Operation: outcome.Operation, State: outcome.State, TrustedCAKeys: outcome.TrustedCAKeys,
		Users: outcome.Users, CleanupPending: outcome.CleanupPending, WithheldLogins: map[string]string{},
	}
	for login, reason := range map[string]string{"stackkit-observe": outcome.ObserveFailure, "stackkit-operate": outcome.OperateFailure} {
		if reason != "" {
			evidence.WithheldLogins[login] = reason
		}
	}
	// A StackKits release before the repair login takes it for an ordinary user
	// name without an account and lists it. Only the node's own word that it
	// installed and proved the login counts.
	evidence.Users = slices.DeleteFunc(evidence.Users, func(user string) bool {
		if user != RepairLogin || slices.Contains(outcome.AgentLogins, RepairLogin) {
			return false
		}
		if evidence.WithheldLogins[RepairLogin] == "" {
			evidence.WithheldLogins[RepairLogin] = "the StackKits release on this server does not know the repair login; update it and deliver the trust again"
		}
		return true
	})
	return evidence, nil
}
