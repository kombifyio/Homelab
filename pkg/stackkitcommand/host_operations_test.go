package stackkitcommand

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// TestIsManagedContainerLabelClasses pins which containers the Guard treats as
// StackKits-managed. A managed container is never started, stopped or
// restarted through HOST_CONTAINER_ACTION, so a false negative lets a host
// action bypass the managed service actions and a false positive takes an
// owner's own container away from them. The label sets are the ones the
// StackKits renderer and its helpers actually emit.
func TestIsManagedContainerLabelClasses(t *testing.T) {
	cases := []struct {
		name    string
		labels  map[string]string
		managed bool
	}{
		{"rendered catalog workload (modules/jellyfin golden)", map[string]string{
			"com.docker.compose.project": "stackkit-media-main", "com.docker.compose.service": "jellyfin",
			"io.stackkit.health-failure": "blocking", "io.stackkit.lifecycle": "daemon",
			"io.stackkit.route.id": "media-remote-private", "traefik.enable": "true",
		}, true},
		{"rendered one-shot init container (modules/immich golden)", map[string]string{
			"com.docker.compose.project": "stackkit-photos-main", "io.stackkit.lifecycle": "one-shot",
		}, true},
		{"stacked own application", map[string]string{
			"com.docker.compose.project": "stackkit-own-notes-main", "io.stackkit.health-failure": "blocking",
			"io.stackkit.lifecycle": "daemon", "io.stackkit.own-egress": "v1",
		}, true},
		{"core service with only the remote listener label", map[string]string{
			"com.docker.compose.project": "stackkit-basement-core", "io.stackkit.remote-listener": "true",
		}, true},
		{"Coolify-provider workload (Compose project is Coolify's id)", map[string]string{
			"com.docker.compose.project": "x4k2m9q7c1v8b3n6", "io.stackkit.coolify-recipe-digest": "sha256:00",
			"io.stackkit.lifecycle": "daemon",
		}, true},
		{"restore helper", map[string]string{"io.stackkit.restore.operation": "op-1", "io.stackkit.restore.plan": "sha256:00"}, true},
		{"adoption helper", map[string]string{"io.stackkit.own-adoption": "copy"}, true},
		{"label key in upper case", map[string]string{"IO.STACKKIT.LIFECYCLE": "daemon"}, true},
		{"legacy layer label", map[string]string{"stackkit.layer": "3-application"}, true},
		{"native host owner label", map[string]string{"stackkit.owner.workload": "marketplace"}, true},
		{"legacy kombify label", map[string]string{"com.kombify.stackkits.module": "x"}, true},
		{"legacy managed-by", map[string]string{"managed-by": " Kombistack "}, true},

		{"owner's own compose container", map[string]string{
			"com.docker.compose.project": "media", "com.docker.compose.service": "plex", "traefik.enable": "true",
		}, false},
		{"container without labels", nil, false},
		{"similar but foreign prefix io.stackkits", map[string]string{"io.stackkits.lifecycle": "daemon"}, false},
		{"similar but foreign prefix iostackkit", map[string]string{"iostackkit.lifecycle": "daemon"}, false},
		{"label value naming StackKits is not a key", map[string]string{"org.opencontainers.image.vendor": "io.stackkit.vendor"}, false},
		{"managed-by of another tool", map[string]string{"managed-by": "coolify"}, false},
	}
	for _, tc := range cases {
		if got := IsManagedContainer(tc.labels); got != tc.managed {
			t.Errorf("%s: IsManagedContainer = %v, want %v", tc.name, got, tc.managed)
		}
	}
}

func journalCommand() *agentpb.StackKitCommand {
	return &agentpb.StackKitCommand{CommandId: "journal-1", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL, HostTarget: "nginx.service",
		Release: &agentpb.StackKitReleasePin{Version: "v0.65.4", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64)}}
}

// The journal read is closed: one .service unit, a bounded entry count and a
// bounded window, nothing else, and no other operation takes the window.
func TestUnitJournalCommandIsClosed(t *testing.T) {
	for name, mutate := range map[string]func(*agentpb.StackKitCommand){
		"defaults":       func(*agentpb.StackKitCommand) {},
		"upper bounds":   func(c *agentpb.StackKitCommand) { c.HostListLimit, c.HostJournalSinceMinutes = 200, 10080 },
		"instance":       func(c *agentpb.StackKitCommand) { c.HostTarget = "wg-quick@wg0.service" },
		"protected unit": func(c *agentpb.StackKitCommand) { c.HostTarget = "docker.service" },
	} {
		command := journalCommand()
		mutate(command)
		if err := ValidateCommand(command); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	for name, mutate := range map[string]func(*agentpb.StackKitCommand){
		"no unit":         func(c *agentpb.StackKitCommand) { c.HostTarget = "" },
		"flag":            func(c *agentpb.StackKitCommand) { c.HostTarget = "--file=/etc/shadow.service" },
		"wildcard":        func(c *agentpb.StackKitCommand) { c.HostTarget = "*.service" },
		"two units":       func(c *agentpb.StackKitCommand) { c.HostTarget = "a.service b.service" },
		"shell":           func(c *agentpb.StackKitCommand) { c.HostTarget = "a;id.service" },
		"path":            func(c *agentpb.StackKitCommand) { c.HostTarget = "../a.service" },
		"padded":          func(c *agentpb.StackKitCommand) { c.HostTarget = " nginx.service" },
		"other unit type": func(c *agentpb.StackKitCommand) { c.HostTarget = "docker.socket" },
		"limit over":      func(c *agentpb.StackKitCommand) { c.HostListLimit = 201 },
		"limit negative":  func(c *agentpb.StackKitCommand) { c.HostListLimit = -1 },
		"window over":     func(c *agentpb.StackKitCommand) { c.HostJournalSinceMinutes = 10081 },
		"window negative": func(c *agentpb.StackKitCommand) { c.HostJournalSinceMinutes = -1 },
		"action":          func(c *agentpb.StackKitCommand) { c.HostAction = "restart" },
		"owner approved":  func(c *agentpb.StackKitCommand) { c.OwnerApproved = true },
		"proof":           func(c *agentpb.StackKitCommand) { c.RilExecutionProof = &agentpb.RILExecutionProof{} },
		"workspace":       func(c *agentpb.StackKitCommand) { c.WorkingDirectory = "/opt/stackkit" },
		"window on a list": func(c *agentpb.StackKitCommand) {
			c.Operation, c.HostTarget, c.HostJournalSinceMinutes = agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES, "", 60
		},
	} {
		command := journalCommand()
		mutate(command)
		if err := ValidateCommand(command); err == nil {
			t.Errorf("%s: admitted", name)
		}
	}
	command := journalCommand()
	if IsMutatingCommand(command) || IsGuardHostMutation(command.Operation) || !IsGuardHostOperation(command.Operation) {
		t.Error("the journal read is not a read-only Guard host operation")
	}
	if required := RequiredAgentCapabilities(command); !slices.Contains(required, HostUnitJournalCapability) || slices.Contains(required, HostOperateCapability) {
		t.Errorf("required capabilities %v", required)
	}
	if !slices.Contains(ObservedStackKitCapabilities, HostUnitJournalCapability) {
		t.Error("the control plane would drop the reported capability")
	}
}

// The control plane admits only a journal inside what it asked for.
func TestUnitJournalResultStaysInsideTheRead(t *testing.T) {
	decode := func(command *agentpb.StackKitCommand, data HostOperationData) error {
		t.Helper()
		data.SchemaVersion = HostOperationsSchema
		raw, err := json.Marshal(map[string]any{"data": data})
		if err != nil {
			t.Fatal(err)
		}
		_, err = decodeHostOperationData(command, &agentpb.StackKitResult{CommandResultJson: raw})
		return err
	}
	journal := func(entries int, message string) *HostUnitJournal {
		return &HostUnitJournal{Unit: "nginx.service", SinceMinutes: HostJournalDefaultSinceMinutes, Entries: slices.Repeat([]HostJournalEntry{{Message: message}}, entries)}
	}
	if err := decode(journalCommand(), HostOperationData{Journal: journal(HostJournalDefaultLimit, "ok")}); err != nil {
		t.Fatalf("valid journal refused: %v", err)
	}
	other, window := journal(1, "ok"), journal(1, "ok")
	other.Unit, window.SinceMinutes = "ssh.service", 5
	for name, data := range map[string]HostOperationData{
		"no journal":      {},
		"other unit":      {Journal: other},
		"other window":    {Journal: window},
		"too many":        {Journal: journal(HostJournalDefaultLimit+1, "ok")},
		"message too big": {Journal: journal(1, strings.Repeat("x", HostJournalMessageMaxBytes+1))},
		"text too big":    {Journal: journal(HostJournalDefaultLimit, strings.Repeat("x", HostJournalMessageMaxBytes))},
		"foreign member":  {Journal: journal(1, "ok"), Containers: []HostContainer{{ID: "a"}}},
	} {
		if err := decode(journalCommand(), data); err == nil {
			t.Errorf("%s: admitted", name)
		}
	}
	list := journalCommand()
	list.Operation, list.HostTarget = agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES, ""
	if err := decode(list, HostOperationData{Journal: journal(1, "ok")}); err == nil {
		t.Error("a process list carried a journal")
	}
}

// The states of an action reach the card as closed codes and are read back
// from them; what the node made up does not.
func TestHostActionStateCodesAreClosed(t *testing.T) {
	codes := HostActionReceipt{StateBefore: "active", StateAfter: "inactive"}.StateCodes()
	if !slices.Equal(codes, []string{"state-before-active", "state-after-inactive"}) {
		t.Errorf("codes %v", codes)
	}
	if before, after, ok := HostStatesFromCodes(codes); !ok || before != "active" || after != "inactive" {
		t.Errorf("read back %q %q %v", before, after, ok)
	}
	if codes := (HostActionReceipt{StateBefore: "rm -rf /", StateAfter: "running"}).StateCodes(); codes[0] != "state-before-unknown" {
		t.Errorf("a made-up state became %v", codes)
	}
	if _, _, ok := HostStatesFromCodes([]string{"host-unit-stop-succeeded"}); ok {
		t.Error("a card without states read as recorded")
	}
	for state, want := range map[string][2]bool{"active": {true, true}, "exited": {false, true}, "paused": {false, false}, "unknown": {false, false}} {
		if running, known := HostStateRuns(state); running != want[0] || known != want[1] {
			t.Errorf("%s: running %v, known %v", state, running, known)
		}
	}
}

// TestParseSSHApplyEvidenceCountsOnlyAProvenRepairLogin: a server on a release
// before the repair login names it among the users it trusts, because to that
// release it is an ordinary name. Homelab must not report such a server as one
// that accepts repairs (StackKits ADR-0058).
func TestParseSSHApplyEvidenceCountsOnlyAProvenRepairLogin(t *testing.T) {
	command := &agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY}
	parse := func(more string) SSHApplyEvidence {
		t.Helper()
		result := `{"schemaVersion":"` + CommandResultVersion + `","command":"` + walletItemDeliveryCommandName(command.Operation) + `","status":"success","data":{` +
			`"operation":"ssh-ca-trust","state":"trusted","trustedCaKeys":1,"users":["deploy","stackkit-operate"]` + more + `}}`
		evidence, err := ParseSSHApplyEvidence(command, &agentpb.StackKitResult{Success: true, CommandResultJson: []byte(result)})
		if err != nil {
			t.Fatal(err)
		}
		return evidence
	}
	if evidence := parse(`,"agentLogins":["stackkit-operate"]`); !slices.Equal(evidence.Users, []string{"deploy", RepairLogin}) || len(evidence.WithheldLogins) != 0 {
		t.Errorf("a proven repair login was not reported: %+v", evidence)
	}
	for name, more := range map[string]string{
		"older release":                "",
		"only the diagnosis login":     `,"agentLogins":["stackkit-observe"]`,
		"withheld with its own reason": `,"operateFailure":"the fence was not proven"`,
	} {
		evidence := parse(more)
		if !slices.Equal(evidence.Users, []string{"deploy"}) || evidence.WithheldLogins[RepairLogin] == "" {
			t.Errorf("%s: %+v", name, evidence)
		}
		if strings.Contains(more, "proven") && evidence.WithheldLogins[RepairLogin] != "the fence was not proven" {
			t.Errorf("%s: the server's reason was replaced: %+v", name, evidence)
		}
	}
}

func TestHomeReachFailureNamesLocalBackupRunning(t *testing.T) {
	state, reason := HomeReachFailure(HomeReachAway, "acquire exclusive lifecycle mutation lock: a local backup is running (confinedfs output lock busy)", "lab.home")
	if state != HomeReachStateNotChanged || reason != HomeReachReasonLocalBackup {
		t.Fatalf("local backup lock -> (%q, %q), want (%q, %q)", state, reason, HomeReachStateNotChanged, HomeReachReasonLocalBackup)
	}
	if !ValidHomeReachReason(HomeReachReasonLocalBackup) {
		t.Fatalf("HomeReachReasonLocalBackup must be valid")
	}
	state, reason = HomeReachFailure(HomeReachAway, "acquire exclusive lifecycle mutation lock: confinedfs output lock busy", "lab.home")
	if state != HomeReachStateNotChanged || reason != HomeReachReasonServerBusy {
		t.Fatalf("generic lock busy -> (%q, %q), want (%q, %q)", state, reason, HomeReachStateNotChanged, HomeReachReasonServerBusy)
	}
}

// A unit name systemd itself allows is admitted, instances and escapes too,
// and nothing that systemctl could read as an option, a path or a second word.
// Every instance of a protected template stays protected.
func TestHostUnitNames(t *testing.T) {
	for _, unit := range []string{"app@one.service", "app@.service", "a:b.service", `mnt-data\x2dhome.service`, `app@dev-disk\x2dby.service`, "a" + strings.Repeat("b", 118) + ".service"} {
		if !ValidHostUnit(unit) || ProtectedHostUnit(unit) {
			t.Errorf("%s: valid %v, protected %v", unit, ValidHostUnit(unit), ProtectedHostUnit(unit))
		}
	}
	for _, unit := range []string{"", "-app@one.service", "--now.service", "@one.service", ":a.service", `\x2dapp.service`, "app@../one.service", "app@a/b.service",
		"app@a b.service", "app@a\tb.service", "app@a\n.service", `app\one.service`, `app\x2.service`, `app\x2D.service`, `app\.service`, "app@one.socket", "app@one",
		"app@one.service\n", "app@*.service", "app@$(id).service", "a" + strings.Repeat("b", 119) + ".service", "a" + strings.Repeat(`\x2d`, 40) + ".service"} {
		if ValidHostUnit(unit) {
			t.Errorf("%q admitted", unit)
		}
	}
	for _, unit := range []string{"sshd@10.0.0.1:22.service", "ssh@a.service", "docker@x.service", "docker:x.service", `docker\x2dx.service`, "getty@tty1.service",
		"serial-getty@ttyS0.service", "wg-quick@wg0.service", "user@1000.service", "systemd-fsck@dev.service", "homelab-guard-executor@1.service"} {
		if !ValidHostUnit(unit) || !ProtectedHostUnit(unit) {
			t.Errorf("%s: valid %v, protected %v", unit, ValidHostUnit(unit), ProtectedHostUnit(unit))
		}
	}
	required := func(operation agentpb.StackKitOperation, target string) bool {
		return slices.Contains(RequiredAgentCapabilities(&agentpb.StackKitCommand{Operation: operation, HostTarget: target}), HostUnitNamesCapability)
	}
	action, journal := agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION, agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL
	if required(action, "nginx.service") || !required(action, "app@1.service") || !required(action, "a:b.service") || !required(action, `a\x2db.service`) ||
		required(journal, "app@1.service") || !required(journal, `a\x2db.service`) || !slices.Contains(ObservedStackKitCapabilities, HostUnitNamesCapability) {
		t.Error("an earlier Guard is not told apart")
	}
}
