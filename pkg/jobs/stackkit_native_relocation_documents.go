package jobs

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// transferDocuments are the signed documents a native move carries.
type transferDocuments struct {
	admission  json.RawMessage
	receipt    json.RawMessage
	outcome    json.RawMessage
	plan       string // receiving plan hash the destination admitted
	workloads  []string
	nonce      string
	destFP     string
	sourceFP   string
	transferID string
	archive    string
	operation  string
	// entryBytes are the archived member sizes the signed export manifest
	// names; they bound a presigned upload.
	entryBytes []int64
	// portableConfiguration is the source projection the receiving candidate
	// was authored from; its digest binds the destination admission and the
	// activated outcome.
	portableConfiguration       map[string]stackkitcommand.ApplicationTransferWorkloadConfiguration
	portableConfigurationDigest string
}

// readReceipt admits the source's signed export receipt: its Owner must be
// the source's trust-bound Owner and it names the transfer and ciphertext.
// The source signing fingerprint comes from that receipt, received over the
// source node's authenticated channel.
func (docs *transferDocuments) readReceipt(sourceOwner string) error {
	var receipt struct {
		APIVersion string `json:"apiVersion"`
		Export     struct {
			ArchiveSHA256 string `json:"archiveSHA256"`
			Manifest      struct {
				Entries []struct {
					Bytes int64 `json:"bytes"`
				} `json:"entries"`
				ApplicationTransfer *struct {
					ID                    string                                                              `json:"id"`
					Mode                  string                                                              `json:"mode"`
					PortableConfiguration map[string]stackkitcommand.ApplicationTransferWorkloadConfiguration `json:"portableConfiguration"`
					Runtimes              []struct {
						WorkloadRef string `json:"workloadRef"`
					} `json:"runtimes"`
				} `json:"applicationTransfer"`
			} `json:"manifest"`
		} `json:"export"`
		SourceOperationID string `json:"sourceOperationId"`
		State             string `json:"state"`
		Signature         struct {
			OwnerRef  string `json:"ownerRef"`
			PublicKey string `json:"publicKey"`
		} `json:"signature"`
	}
	if json.Unmarshal(docs.receipt, &receipt) != nil || receipt.APIVersion != "stackkit.application-transfer-export-receipt/v1" ||
		receipt.Export.Manifest.ApplicationTransfer == nil || receipt.Export.Manifest.ApplicationTransfer.Mode != "migrate" ||
		receipt.Signature.OwnerRef != sourceOwner || receipt.SourceOperationID != docs.operation || len(receipt.Export.ArchiveSHA256) != 64 {
		return fmt.Errorf("the source export receipt differs from the admitted source custody")
	}
	if !reflect.DeepEqual(receipt.Export.Manifest.ApplicationTransfer.PortableConfiguration, docs.portableConfiguration) {
		return fmt.Errorf("the source export carries another portable application configuration than the receiving candidate admitted")
	}
	public, err := base64.RawStdEncoding.DecodeString(receipt.Signature.PublicKey)
	if err != nil || len(public) != 32 {
		return fmt.Errorf("the source export receipt has no signing key")
	}
	fingerprint := sha256.Sum256(public)
	docs.sourceFP = "sha256:" + hex.EncodeToString(fingerprint[:])
	docs.transferID = receipt.Export.Manifest.ApplicationTransfer.ID
	docs.workloads = docs.workloads[:0]
	for _, runtime := range receipt.Export.Manifest.ApplicationTransfer.Runtimes {
		docs.workloads = append(docs.workloads, runtime.WorkloadRef)
	}
	docs.archive = "sha256:" + receipt.Export.ArchiveSHA256
	docs.entryBytes = docs.entryBytes[:0]
	for _, entry := range receipt.Export.Manifest.Entries {
		docs.entryBytes = append(docs.entryBytes, entry.Bytes)
	}
	return nil
}

func (docs transferDocuments) receiptOperation() string { return docs.operation }

// addedTransferWorkloads names the workloads the receiving candidate adds to
// the destination's previous intent.
func addedTransferWorkloads(previous, candidate json.RawMessage) ([]string, error) {
	var before, after struct {
		Workloads map[string]json.RawMessage `json:"workloads"`
	}
	if json.Unmarshal(previous, &before) != nil || json.Unmarshal(candidate, &after) != nil {
		return nil, fmt.Errorf("the receiving candidate lacks its previous and new intent")
	}
	added := []string{}
	for workload := range after.Workloads {
		if _, ok := before.Workloads[workload]; !ok {
			added = append(added, workload)
		}
	}
	if len(added) == 0 || len(after.Workloads) != len(before.Workloads)+len(added) {
		return nil, fmt.Errorf("the receiving candidate must only add applications")
	}
	slices.Sort(added)
	return added, nil
}

func sameWorkloads(a, b []string) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

// verifyOutcome admits the destination's signed outcome of this transfer.
func (docs transferDocuments) verifyOutcome(state string) (map[string]interface{}, error) {
	var outcome struct {
		APIVersion                  string `json:"apiVersion"`
		TransferID                  string `json:"transferId"`
		State                       string `json:"state"`
		ActivationID                string `json:"activationId"`
		ReadbackDigest              string `json:"readbackDigest"`
		PortableConfigurationDigest string `json:"portableConfigurationDigest"`
		Destination                 struct {
			SigningFingerprint string `json:"signingFingerprint"`
			PlanHash           string `json:"planHash"`
		} `json:"destination"`
	}
	if json.Unmarshal(docs.outcome, &outcome) != nil || outcome.APIVersion != "stackkit.application-transfer-outcome/v1" || outcome.TransferID != docs.transferID ||
		outcome.State != state || outcome.Destination.SigningFingerprint != docs.destFP || outcome.Destination.PlanHash != docs.plan {
		return nil, fmt.Errorf("the destination outcome differs from this transfer")
	}
	if state == "activated" && (outcome.ActivationID == "" || !strings.HasPrefix(outcome.ReadbackDigest, "sha256:")) {
		return nil, fmt.Errorf("the destination activation lacks its data readback")
	}
	if state == "activated" && outcome.PortableConfigurationDigest != docs.portableConfigurationDigest {
		return nil, fmt.Errorf("the destination activation did not verify the source portable application configuration")
	}
	return map[string]interface{}{"activation_id": outcome.ActivationID, "readback_digest": outcome.ReadbackDigest, "state": outcome.State,
		"portable_configuration_digest": outcome.PortableConfigurationDigest}, nil
}
