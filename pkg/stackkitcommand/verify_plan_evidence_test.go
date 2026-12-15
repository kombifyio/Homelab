package stackkitcommand

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"strings"
	"testing"
)

func TestVerifyPlanEvidenceBindsAppliedPlan(t *testing.T) {
	hash := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	pin := &agentpb.StackKitReleasePin{Version: "v0.55.5", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64)}
	cmd := &agentpb.StackKitCommand{Release: pin, CommandId: "exec-001", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY, ExpectedPlanHash: hash, Offline: true}
	makeResult := func(plan, applied, resultHash string, offline string) *agentpb.StackKitResult {
		raw := []byte(fmt.Sprintf(`{"schemaVersion":"stackkit.command-result/v1","command":"stackkit verify","status":"success","data":{"schemaVersion":"stackkit.verify-result/v1","offline":%s,"planHash":%q,"apply":{"planHash":%q,"resultHash":%q,"evidenceBundleHash":%q}}}`, offline, plan, applied, resultHash, hash))
		sum := sha256.Sum256(raw)
		return &agentpb.StackKitResult{CommandId: cmd.CommandId, Release: pin, Success: true, CommandResultJson: raw, PinnedCliEvidenceVerified: true, PinnedCliEvidenceSha256: "sha256:" + hex.EncodeToString(sum[:])}
	}
	good := makeResult(hash, hash, hash, "true")
	if _, err := ParseVerifyPlanEvidence(cmd, good); err != nil {
		t.Fatal(err)
	}
	cases := []*agentpb.StackKitResult{makeResult(other, hash, hash, "true"), makeResult(hash, other, hash, "true"), makeResult(hash, hash, "", "true"), makeResult(hash, hash, hash, "false")}
	missing := makeResult(hash, hash, hash, "true")
	missing.PinnedCliEvidenceVerified = false
	cases = append(cases, missing)
	tampered := makeResult(hash, hash, hash, "true")
	tampered.CommandResultJson = append(tampered.CommandResultJson, ' ')
	cases = append(cases, tampered)
	wrongRelease := makeResult(hash, hash, hash, "true")
	wrongRelease.Release = &agentpb.StackKitReleasePin{Version: "v0.55.4", PlatformOs: pin.PlatformOs, PlatformArch: pin.PlatformArch, ArchiveSha256: pin.ArchiveSha256, ReleaseIndexSha256: pin.ReleaseIndexSha256}
	cases = append(cases, wrongRelease)
	badExit := makeResult(hash, hash, hash, "true")
	badExit.ExitCode = 1
	cases = append(cases, badExit)
	for _, result := range cases {
		if _, err := ParseVerifyPlanEvidence(cmd, result); err == nil {
			t.Fatal("accepted mismatched or unattested verify result")
		}
	}
}

func TestGovernedRestartEvidenceBindsServiceAndLocalReceipt(t *testing.T) {
	pin := &agentpb.StackKitReleasePin{Version: "v0.64.14", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64)}
	command := &agentpb.StackKitCommand{CommandId: "restart-1", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART,
		Release: pin, WorkingDirectory: "/opt/stackkit", StackkitInstanceId: "lab", ServiceKey: "coolify", OwnerApproved: true}
	// Captured controller payload before the evidence reference is attached.
	const receipt = `{"apiVersion":"stackkit.service-action-result/v1","action":"restart","serviceKey":"coolify",` +
		`"desiredState":"running","observedState":"running","revision":0,"checks":[{"name":"owner_approval","status":"ok"},` +
		`{"name":"runtime_action","status":"ok"},{"name":"runtime_observation","status":"ok","detail":"running"}],"retryable":false}`
	resultFor := func(payload, hashed string) *agentpb.StackKitResult {
		output := fmt.Sprintf(`%s,"evidenceRef":"stackkit-evidence://service-control/sha256:%x"}`, strings.TrimSuffix(payload, "}"), sha256.Sum256([]byte(hashed)))
		raw := []byte(fmt.Sprintf(`{"schemaVersion":%q,"command":%q,"status":"success","data":{"output":%q}}`, CommandResultVersion, ResultCommandName(command.Operation), output))
		return &agentpb.StackKitResult{CommandId: command.CommandId, Release: pin, Success: true, CommandResultJson: raw,
			CommandResultSchemaVersion: CommandResultVersion, EventsSchemaVersion: RolloutEventVersion,
			PinnedCliEvidenceVerified: true, PinnedCliEvidenceSha256: fmt.Sprintf("sha256:%x", sha256.Sum256(raw))}
	}
	if _, err := ParseServiceActionEvidence(command, resultFor(receipt, receipt)); err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{
		{"coolify", "another"}, {"restart", "start"}, {`"revision":0,`, ""}, {`"retryable":false`, `"retryable":true`},
		{`"desiredState":"running"`, `"desiredState":"stopped"`}, {`"observedState":"running"`, `"observedState":"stopped"`},
		{"runtime_action", "owner_approval"}, {"runtime_observation", "other"}, {`"status":"ok"`, `"status":"failed"`},
	} {
		changed := strings.Replace(receipt, change[0], change[1], 1)
		if _, err := ParseServiceActionEvidence(command, resultFor(changed, changed)); err == nil {
			t.Fatalf("accepted invalid restart field %q despite matching digests", change[0])
		}
	}
	unattested := resultFor(receipt, receipt)
	unattested.PinnedCliEvidenceVerified = false
	changed := resultFor(receipt, receipt)
	changed.CommandResultJson = append(changed.CommandResultJson, ' ')
	for _, r := range []*agentpb.StackKitResult{unattested, changed, resultFor(receipt, "different local receipt")} {
		if _, err := ParseServiceActionEvidence(command, r); err == nil {
			t.Fatal("accepted unbound restart evidence")
		}
	}
}

func TestValidateRestoreActivationAdmitsCloudKitAndBasementKit(t *testing.T) {
	pin := &agentpb.StackKitReleasePin{
		Version:            "v0.61.11",
		PlatformOs:         "linux",
		PlatformArch:       "amd64",
		ArchiveSha256:      strings.Repeat("a", 64),
		ReleaseIndexSha256: strings.Repeat("b", 64),
	}
	digest := "sha256:" + strings.Repeat("c", 64)
	for _, tc := range []struct {
		name    string
		kit     string
		site    string
		node    string
		chanRef string
	}{
		{name: "cloud-kit", kit: "cloud-kit", site: "cloud", node: "cloud-main", chanRef: "host-channel-cloud-main"},
		{name: "basement-kit", kit: "basement-kit", site: "home", node: "main", chanRef: "local-home-main"},
	} {
		cmd := &agentpb.StackKitCommand{
			CommandId:                "sr-1-final-sync",
			Operation:                agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
			WorkingDirectory:         "/opt/stackkit",
			Release:                  pin,
			OwnerApproved:            true,
			Stackkit:                 tc.kit,
			StackkitInstanceId:       "stack-1",
			ExpectedPlanHash:         digest,
			RestoreResultId:          digest,
			ActivationOperationId:    "sr-1-activate",
			LocalSiteRef:             tc.site,
			LocalNodeRef:             tc.node,
			LocalExecutionChannelRef: tc.chanRef,
		}
		if err := ValidateCommand(cmd); err != nil {
			t.Fatalf("%s ValidateCommand failed: %v", tc.name, err)
		}
	}

	missingChannel := &agentpb.StackKitCommand{
		CommandId:             "sr-1-bad",
		Operation:             agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		WorkingDirectory:      "/opt/stackkit",
		Release:               pin,
		OwnerApproved:         true,
		Stackkit:              "cloud-kit",
		StackkitInstanceId:    "stack-1",
		ExpectedPlanHash:      digest,
		RestoreResultId:       digest,
		ActivationOperationId: "sr-1-activate",
	}
	if err := ValidateCommand(missingChannel); err == nil {
		t.Fatal("expected ValidateCommand to reject cloud-kit restore activation without local placement")
	}

	cloudRecover := &agentpb.StackKitCommand{
		CommandId:                "sr-1-recover",
		Operation:                agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER,
		WorkingDirectory:         "/opt/stackkit",
		Release:                  pin,
		OwnerApproved:            true,
		Stackkit:                 "cloud-kit",
		StackkitInstanceId:       "stack-1",
		ExpectedPlanHash:         digest,
		RestoreResultId:          digest,
		ActivationOperationId:    "sr-1-activate",
		LocalSiteRef:             "cloud",
		LocalNodeRef:             "cloud-main",
		LocalExecutionChannelRef: "host-channel-cloud-main",
	}
	if err := ValidateCommand(cloudRecover); err == nil {
		t.Fatal("expected ValidateCommand to reject cloud-kit BACKUP_RESTORE_RECOVER")
	}

	oldCloudPin := &agentpb.StackKitReleasePin{
		Version:            "v0.61.10",
		PlatformOs:         "linux",
		PlatformArch:       "amd64",
		ArchiveSha256:      strings.Repeat("a", 64),
		ReleaseIndexSha256: strings.Repeat("b", 64),
	}
	oldCloudActivate := &agentpb.StackKitCommand{
		CommandId:                "sr-1-old-pin",
		Operation:                agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		WorkingDirectory:         "/opt/stackkit",
		Release:                  oldCloudPin,
		OwnerApproved:            true,
		Stackkit:                 "cloud-kit",
		StackkitInstanceId:       "stack-1",
		ExpectedPlanHash:         digest,
		RestoreResultId:          digest,
		ActivationOperationId:    "sr-1-activate",
		LocalSiteRef:             "cloud",
		LocalNodeRef:             "cloud-main",
		LocalExecutionChannelRef: "host-channel-cloud-main",
	}
	if err := ValidateCommand(oldCloudActivate); err == nil {
		t.Fatal("expected ValidateCommand to reject cloud-kit BACKUP_RESTORE_ACTIVATE below MinCloudRestoreActivationRelease")
	}

	wrongCloudSite := &agentpb.StackKitCommand{
		CommandId:                "sr-1-wrong-site",
		Operation:                agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		WorkingDirectory:         "/opt/stackkit",
		Release:                  pin,
		OwnerApproved:            true,
		Stackkit:                 "cloud-kit",
		StackkitInstanceId:       "stack-1",
		ExpectedPlanHash:         digest,
		RestoreResultId:          digest,
		ActivationOperationId:    "sr-1-activate",
		LocalSiteRef:             "home",
		LocalNodeRef:             "cloud-main",
		LocalExecutionChannelRef: "host-channel-cloud-main",
	}
	if err := ValidateCommand(wrongCloudSite); err == nil {
		t.Fatal("expected ValidateCommand to reject cloud-kit BACKUP_RESTORE_ACTIVATE outside cloud/cloud-main")
	}
}
