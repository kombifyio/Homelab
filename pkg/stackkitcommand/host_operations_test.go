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
