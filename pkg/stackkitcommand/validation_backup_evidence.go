package stackkitcommand

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"strings"
	"time"
)

// BackupRunEvidence is the minimum native-v2 snapshot identity the control
// plane admits after the Agent attests the pinned CLI's locally verified bytes.
type BackupRunEvidence struct {
	SnapshotAnchorID string
	OperationID      string
	OwnerRef         string
	PlanHash         string
	// WarningReason names what a backup made from the last finished Apply leaves
	// open (RetainedBackupWarning).
	WarningReason string
}

// BackupRestoreEvidence is the staged-restore identity admitted for managed
// rollout promotion after the authenticated Agent binds the locally verified
// pinned-CLI evidence. Activation is intentionally absent: the drill proves
// recoverability in isolated staging without replacing live volumes.
type BackupRestoreEvidence struct {
	RestoreResultID  string
	SnapshotAnchorID string
	OperationID      string
	OwnerRef         string
	PlanHash         string
	VerifiedAt       time.Time
}

type backupAuthorityLineage struct {
	Binding struct {
		PlanHash string `json:"planHash"`
	} `json:"binding"`
}

// requirePinnedCLIEvidenceAttestation verifies only the authority Homelab
// actually owns: an authenticated Agent attestation bound to the exact result
// bytes. StackKits verifies the local Owner signature before its pinned CLI
// returns; the Owner public key never leaves that local custody boundary.
func requirePinnedCLIEvidenceAttestation(result *agentpb.StackKitResult) error {
	if result == nil || !result.PinnedCliEvidenceVerified {
		return fmt.Errorf("StackKits result lacks pinned-CLI local evidence attestation")
	}
	digest := sha256.Sum256(result.CommandResultJson)
	want := "sha256:" + hex.EncodeToString(digest[:])
	if strings.TrimSpace(result.PinnedCliEvidenceSha256) != want {
		return fmt.Errorf("StackKits pinned-CLI evidence attestation does not bind the exact result")
	}
	return nil
}

// ParseBackupConfigurationEvidence accepts only a successful owner-bound
// repository configuration for the dispatched configure command.
func ParseBackupConfigurationEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE {
		return fmt.Errorf("successful StackKit backup configuration evidence is required")
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion string `json:"apiVersion"`
			OwnerRef   string `json:"ownerRef"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return fmt.Errorf("decode StackKit backup configuration evidence: %w", err)
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		envelope.Data.APIVersion != "stackkit.local-backup-configuration/v1" || strings.TrimSpace(envelope.Data.OwnerRef) == "" {
		return fmt.Errorf("StackKit backup configuration evidence identity is invalid")
	}
	return nil
}

// ParseBackupRunEvidence rejects a successful-looking snapshot result unless
// its operation and current plan match the dispatched typed command.
func ParseBackupRunEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (BackupRunEvidence, error) {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN {
		return BackupRunEvidence{}, fmt.Errorf("successful StackKit backup run evidence is required")
	}
	if err := requirePinnedCLIEvidenceAttestation(result); err != nil {
		return BackupRunEvidence{}, err
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion  string                 `json:"apiVersion"`
			ID          string                 `json:"id"`
			OwnerRef    string                 `json:"ownerRef"`
			OperationID string                 `json:"operationId"`
			Lineage     backupAuthorityLineage `json:"lineage"`
			Warning     struct {
				ReasonCode string `json:"reasonCode"`
			} `json:"warning"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return BackupRunEvidence{}, fmt.Errorf("decode StackKit backup run evidence: %w", err)
	}
	evidence := BackupRunEvidence{
		SnapshotAnchorID: strings.TrimSpace(envelope.Data.ID),
		OperationID:      strings.TrimSpace(envelope.Data.OperationID),
		OwnerRef:         strings.TrimSpace(envelope.Data.OwnerRef),
		PlanHash:         strings.TrimSpace(envelope.Data.Lineage.Binding.PlanHash),
		WarningReason:    envelope.Data.Warning.ReasonCode,
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		envelope.Data.APIVersion != "stackkit.local-backup-snapshot-anchor/v1" ||
		!specHashPattern.MatchString(evidence.SnapshotAnchorID) || !specHashPattern.MatchString(evidence.PlanHash) || evidence.OwnerRef == "" ||
		evidence.OperationID != strings.TrimSpace(command.CommandId) ||
		(evidence.WarningReason != "" && !RetainedBackupWarning(evidence.WarningReason)) {
		return BackupRunEvidence{}, fmt.Errorf("StackKit backup run evidence identity is invalid")
	}
	if expected := strings.TrimSpace(command.ExpectedPlanHash); expected != "" && evidence.PlanHash != expected {
		return BackupRunEvidence{}, fmt.Errorf("StackKit backup run evidence does not match expected plan")
	}
	return evidence, nil
}

// ParseBackupRestoreEvidence rejects cross-snapshot, cross-operation, or stale
// plan evidence before it can promote a managed rollout to verified.
func ParseBackupRestoreEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (BackupRestoreEvidence, error) {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE {
		return BackupRestoreEvidence{}, fmt.Errorf("successful StackKit backup restore evidence is required")
	}
	if err := requirePinnedCLIEvidenceAttestation(result); err != nil {
		return BackupRestoreEvidence{}, err
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion           string                 `json:"apiVersion"`
			ID                   string                 `json:"id"`
			OwnerRef             string                 `json:"ownerRef"`
			SnapshotAnchorID     string                 `json:"snapshotAnchorId"`
			OperationID          string                 `json:"operationId"`
			AuthorizationLineage backupAuthorityLineage `json:"authorizationLineage"`
			SnapshotLineage      backupAuthorityLineage `json:"snapshotLineage"`
			RecoveryAnchor       struct {
				SnapshotAnchorID string `json:"snapshotAnchorId"`
				OperationID      string `json:"operationId"`
			} `json:"recoveryAnchor"`
			Request struct {
				SnapshotAnchorID string `json:"snapshotAnchorId"`
				OperationID      string `json:"operationId"`
			} `json:"request"`
			Receipt struct {
				OperationID               string `json:"operationId"`
				RepositoryContentVerified bool   `json:"repositoryContentVerified"`
			} `json:"receipt"`
			Verification struct {
				PlanHash         string    `json:"planHash"`
				ServicesVerified bool      `json:"servicesVerified"`
				VerifiedAt       time.Time `json:"verifiedAt"`
			} `json:"verification"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return BackupRestoreEvidence{}, fmt.Errorf("decode StackKit backup restore evidence: %w", err)
	}
	evidence := BackupRestoreEvidence{
		RestoreResultID:  strings.TrimSpace(envelope.Data.ID),
		SnapshotAnchorID: strings.TrimSpace(envelope.Data.SnapshotAnchorID),
		OperationID:      strings.TrimSpace(envelope.Data.OperationID),
		OwnerRef:         strings.TrimSpace(envelope.Data.OwnerRef),
		PlanHash:         strings.TrimSpace(envelope.Data.AuthorizationLineage.Binding.PlanHash),
		VerifiedAt:       envelope.Data.Verification.VerifiedAt,
	}
	expectedSnapshot := strings.TrimSpace(command.SnapshotAnchorId)
	expectedOperation := strings.TrimSpace(command.CommandId)
	expectedPlan := strings.TrimSpace(command.ExpectedPlanHash)
	snapshotPlan := strings.TrimSpace(envelope.Data.SnapshotLineage.Binding.PlanHash)
	planBound := evidence.PlanHash == expectedPlan && snapshotPlan == expectedPlan
	if expectedPlan == "" {
		// The content-addressed snapshot anchor names what is restored. The
		// node authorizes it from its last signed Apply, whose plan can be
		// newer than the one the snapshot was taken under.
		planBound = specHashPattern.MatchString(evidence.PlanHash) && specHashPattern.MatchString(snapshotPlan)
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		envelope.Data.APIVersion != "stackkit.local-backup-restore-result/v1" ||
		!specHashPattern.MatchString(evidence.RestoreResultID) || evidence.OwnerRef == "" ||
		evidence.SnapshotAnchorID != expectedSnapshot || evidence.OperationID != expectedOperation ||
		!planBound || envelope.Data.Verification.PlanHash != evidence.PlanHash ||
		envelope.Data.RecoveryAnchor.SnapshotAnchorID != expectedSnapshot || envelope.Data.RecoveryAnchor.OperationID != expectedOperation ||
		envelope.Data.Request.SnapshotAnchorID != expectedSnapshot || envelope.Data.Request.OperationID != expectedOperation ||
		envelope.Data.Receipt.OperationID != expectedOperation || !envelope.Data.Receipt.RepositoryContentVerified ||
		!envelope.Data.Verification.ServicesVerified || evidence.VerifiedAt.IsZero() {
		return BackupRestoreEvidence{}, fmt.Errorf("StackKit backup restore evidence does not match dispatched plan, snapshot, and operation authority")
	}
	return evidence, nil
}

// RestoreActivationEvidence projects only a terminal result verified by the
// pinned node CLI. Owner custody and its signature stay on the node.
type RestoreActivationEvidence struct {
	OperationID          string
	RestoreResultID      string
	SafetySnapshotID     string
	PlanHash             string
	ManagedVolumeSetHash string
	OwnerRef             string
	Status               string
	VerifiedAt           time.Time
}

func ParseRestoreActivationEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (RestoreActivationEvidence, error) {
	if command == nil || result == nil || !result.Success || !IsRestoreActivationOperation(command.Operation) {
		return RestoreActivationEvidence{}, fmt.Errorf("successful restore activation evidence is required")
	}
	if result.CommandId != command.CommandId || result.ExitCode != 0 {
		return RestoreActivationEvidence{}, fmt.Errorf("restore activation receipt differs from dispatched command")
	}
	if err := requireMatchingRelease(result.Release, command.Release); err != nil {
		return RestoreActivationEvidence{}, err
	}
	if err := requirePinnedCLIEvidenceAttestation(result); err != nil {
		return RestoreActivationEvidence{}, err
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion              string `json:"apiVersion"`
			OriginalRecoveryRelease *struct {
				Version  string `json:"version"`
				Platform struct {
					OS   string `json:"os"`
					Arch string `json:"arch"`
				} `json:"platform"`
				ArchiveSHA256      string `json:"archiveSha256"`
				ReleaseIndexSHA256 string `json:"releaseIndexSha256"`
			} `json:"originalRecoveryRelease"`
			OperationID          string `json:"operationId"`
			RestoreResultID      string `json:"restoreResultId"`
			SafetySnapshotID     string `json:"safetySnapshotId"`
			PlanHash             string `json:"planHash"`
			ManagedVolumeSetHash string `json:"managedVolumeSetHash"`
			Status               string `json:"status"`
			Verification         struct {
				APIVersion         string    `json:"apiVersion"`
				OwnerRef           string    `json:"ownerRef"`
				OwnerBindingDigest string    `json:"ownerBindingDigest"`
				PocketIDSubject    string    `json:"pocketIdSubject"`
				PlanHash           string    `json:"planHash"`
				ServicesVerified   bool      `json:"servicesVerified"`
				VerifiedAt         time.Time `json:"verifiedAt"`
			} `json:"verification"`
			Signature struct {
				OwnerRef string `json:"ownerRef"`
				KeyID    string `json:"keyId"`
				Value    string `json:"value"`
			} `json:"signature"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return RestoreActivationEvidence{}, err
	}
	d := envelope.Data
	if original := command.OriginalRecoveryRelease; original != nil {
		proof := d.OriginalRecoveryRelease
		if proof == nil || proof.Version != original.Version || proof.Platform.OS != original.PlatformOs || proof.Platform.Arch != original.PlatformArch ||
			proof.ArchiveSHA256 != original.ArchiveSha256 || proof.ReleaseIndexSHA256 != original.ReleaseIndexSha256 {
			return RestoreActivationEvidence{}, fmt.Errorf("recovery evidence differs from the original verified release")
		}
	} else if d.OriginalRecoveryRelease != nil {
		return RestoreActivationEvidence{}, fmt.Errorf("unexpected historical release recovery evidence")
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		d.APIVersion != "stackkit.restore-activation-result/v1" || d.OperationID != command.ActivationOperationId ||
		d.RestoreResultID != command.RestoreResultId || !specHashPattern.MatchString(d.RestoreResultID) ||
		d.PlanHash != command.ExpectedPlanHash || !specHashPattern.MatchString(d.PlanHash) ||
		!specHashPattern.MatchString(d.SafetySnapshotID) || !specHashPattern.MatchString(d.ManagedVolumeSetHash) ||
		(d.Status != "activated" && d.Status != "recovered") ||
		d.Verification.APIVersion != "stackkit.local-backup-restore-verification/v1" || d.Verification.OwnerRef == "" ||
		d.Signature.OwnerRef != d.Verification.OwnerRef || d.Signature.KeyID == "" || d.Signature.Value == "" ||
		!specHashPattern.MatchString(d.Verification.OwnerBindingDigest) || d.Verification.PocketIDSubject == "" ||
		d.Verification.PlanHash != d.PlanHash || !d.Verification.ServicesVerified || d.Verification.VerifiedAt.IsZero() {
		return RestoreActivationEvidence{}, fmt.Errorf("restore activation evidence differs from original operation, result, plan or verified owner")
	}
	return RestoreActivationEvidence{OperationID: d.OperationID, RestoreResultID: d.RestoreResultID, SafetySnapshotID: d.SafetySnapshotID, PlanHash: d.PlanHash, ManagedVolumeSetHash: d.ManagedVolumeSetHash, OwnerRef: d.Verification.OwnerRef, Status: d.Status, VerifiedAt: d.Verification.VerifiedAt}, nil
}

func requireMatchingRelease(actual, expected *agentpb.StackKitReleasePin) error {
	if actual == nil || expected == nil || actual.Version != expected.Version || actual.PlatformOs != expected.PlatformOs || actual.PlatformArch != expected.PlatformArch || actual.ArchiveSha256 != expected.ArchiveSha256 || actual.ReleaseIndexSha256 != expected.ReleaseIndexSha256 {
		return fmt.Errorf("StackKit result release does not match dispatched release")
	}
	return nil
}
