package stackkitcommand

import (
	"encoding/json"
	"errors"
	"time"
)

// RestoreProof is what a passed restore test leaves behind: the receipt the
// server signed for the restored backup. It says the same as the receipt the
// Guard reports later, only sooner.
type RestoreProof struct {
	Receipt string `json:"receipt"`
	// VerifiedAt is when the server had verified what came back.
	VerifiedAt time.Time `json:"verified_at"`
}

const restoreProofClockSkew = 5 * time.Minute

var errNoRestoreProof = errors.New("the restore test names no verified restore of the backup it was given")

// Verified reports a proof that names a receipt and a time that has passed.
func (p RestoreProof) Verified(now time.Time) bool {
	return specHashPattern.MatchString(p.Receipt) && !p.VerifiedAt.IsZero() && !p.VerifiedAt.After(now.Add(restoreProofClockSkew))
}

// ParseRestoreProof reads the proof from the report of a restore drill. A drill
// that ended well is not enough: it must name its receipt, the backup it was
// given, a verified restore and that the copy is gone again.
func ParseRestoreProof(report json.RawMessage, anchorID string, now time.Time) (RestoreProof, error) {
	var drill struct {
		SchemaVersion   string `json:"schemaVersion"`
		Status          string `json:"status"`
		AnchorID        string `json:"anchorId"`
		RestoreResultID string `json:"restoreResultId"`
		StagingRemoved  bool   `json:"stagingRemoved"`
		Phases          []struct {
			Name      string    `json:"name"`
			Status    string    `json:"status"`
			StartedAt time.Time `json:"startedAt"`
		} `json:"phases"`
	}
	if err := json.Unmarshal(report, &drill); err != nil {
		return RestoreProof{}, err
	}
	proof := RestoreProof{Receipt: drill.RestoreResultID}
	for _, phase := range drill.Phases {
		if phase.Name == "verify-staged-restore" && phase.Status == restoreDrillStatusSucceeded {
			proof.VerifiedAt = phase.StartedAt.UTC()
		}
	}
	if drill.SchemaVersion != restoreDrillReportVersion || drill.Status != restoreDrillStatusSucceeded || !drill.StagingRemoved ||
		anchorID == "" || drill.AnchorID != anchorID || !proof.Verified(now) {
		return RestoreProof{}, errNoRestoreProof
	}
	return proof, nil
}

// StoredRestoreProof reads the proof a scheduled restore test kept in the
// result of its job, nil when there is none.
func StoredRestoreProof(raw []byte, now time.Time) *RestoreProof {
	var stored struct {
		Status string       `json:"status"`
		Proof  RestoreProof `json:"proof"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &stored) != nil || stored.Status != "passed" || !stored.Proof.Verified(now) {
		return nil
	}
	return &stored.Proof
}
