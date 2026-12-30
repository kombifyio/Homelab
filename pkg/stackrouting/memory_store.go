package stackrouting

import (
	"strings"
)

func normalizeFinishedRollout(jobID, terminalStatus, reasonCode string) (string, string, string, error) {
	jobID = strings.TrimSpace(jobID)
	terminalStatus = strings.TrimSpace(terminalStatus)
	reasonCode = strings.TrimSpace(reasonCode)
	if jobID == "" || (terminalStatus != RolloutCompleted && terminalStatus != RolloutFailed) {
		return "", "", "", ErrInvalid
	}
	if terminalStatus == RolloutCompleted {
		reasonCode = ""
	}
	return jobID, terminalStatus, reasonCode, nil
}

func sameDesiredRouting(left, right DesiredState) bool {
	return left.TenantID == right.TenantID &&
		left.StackID == right.StackID &&
		left.OwnerSubjectID == right.OwnerSubjectID &&
		left.ServerID == right.ServerID &&
		left.LeaseID == right.LeaseID &&
		left.Mode == right.Mode &&
		left.Domain == right.Domain &&
		sameAdditionalDomains(left.AdditionalDomains, right.AdditionalDomains) &&
		sameStringSlice(left.RemovedAdditionalDomains, right.RemovedAdditionalDomains) &&
		left.Provenance == right.Provenance && expectationsEqual(left.Expectations, right.Expectations)
}

func sameAdditionalDomains(left, right []AdditionalDomain) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func sameStringSlice(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
