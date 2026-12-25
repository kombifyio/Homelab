package agent

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/containerpackages"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const custodyFixture = `{"apiVersion":"stackkit.own-application-custody/v1","applications":{
 "blog":{"state":"running","bundle":{"application":{"name":"blog","adoptedFrom":{"containerId":"a"},"integrationOptions":{"securityObservability":true}},"installation":{"nodeRef":"node1"}}},
 "notes":{"state":"running","bundle":{"application":{"name":"notes","adoptedFrom":{"containerId":"b"},"integrationOptions":{"securityObservability":false}},"installation":{"nodeRef":"node1"}}},
 "gone":{"state":"removed","bundle":{"application":{"name":"gone","adoptedFrom":{"containerId":"c"},"integrationOptions":{"securityObservability":true}},"installation":{"nodeRef":"node1"}}},
 "own":{"state":"running","bundle":{"application":{"name":"own","integrationOptions":{"securityObservability":true}},"installation":{"nodeRef":"node1"}}},
 "mismatch":{"state":"running","bundle":{"application":{"name":"other","adoptedFrom":{"containerId":"d"},"integrationOptions":{"securityObservability":true}},"installation":{"nodeRef":"node1"}}}
}}`

func custodyWorkspace(t *testing.T, content string) string {
	t.Helper()
	workspace := t.TempDir()
	dir := filepath.Join(workspace, ".stackkit", "own-applications")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return workspace
}

func refusalCode(err error) string {
	var refusal *hostOperationRefusal
	if errors.As(err, &refusal) {
		return refusal.code
	}
	if err != nil {
		return "error"
	}
	return ""
}

// The Guard reads a container only for the exact Compose project of a stacked,
// not removed own application whose owner chose security observability.
func TestAdmitStackedOwnApplicationMatrix(t *testing.T) {
	workspace := custodyWorkspace(t, custodyFixture)
	for project, want := range map[string]string{
		"stackkit-own-blog-node1":         "",
		"stackkit-own-blog-staging-node1": hostCodeContainerNotStacked, // sibling with a shared name prefix
		"stackkit-own-blog-node2":         hostCodeContainerNotStacked, // another node's project
		"stackkit-own-notes-node1":        hostCodeObservabilityNotOpt, // opted out
		"stackkit-own-gone-node1":         hostCodeContainerNotStacked, // removed or restored to the original
		"stackkit-own-own-node1":          hostCodeContainerNotStacked, // own application, never stacked
		"stackkit-own-mismatch-node1":     hostCodeContainerNotStacked, // record key and name disagree
		"stackkit-own-unknown-node1":      hostCodeContainerNotStacked, // unknown application
		"immich":                          hostCodeContainerNotStacked, // portfolio or plain container
		"":                                hostCodeContainerNotStacked,
	} {
		if got := refusalCode(admitStackedOwnApplication(workspace, project)); got != want {
			t.Errorf("project %q: refusal %q, want %q", project, got, want)
		}
	}
	if got := refusalCode(admitStackedOwnApplication("", "stackkit-own-blog-node1")); got != hostCodeWorkspaceMissing {
		t.Errorf("without a workspace: %q", got)
	}
}

func TestAdmitStackedOwnApplicationRefusesUnsafeCustody(t *testing.T) {
	malformed := custodyWorkspace(t, "{")
	if got := refusalCode(admitStackedOwnApplication(malformed, "stackkit-own-blog-node1")); got != hostCodeContainerNotStacked {
		t.Errorf("malformed custody admitted: %q", got)
	}
	target := custodyWorkspace(t, custodyFixture)
	linked := t.TempDir()
	if err := os.MkdirAll(filepath.Join(linked, ".stackkit", "own-applications"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, ownApplicationCustodyPath), filepath.Join(linked, ownApplicationCustodyPath)); err != nil {
		t.Fatal(err)
	}
	if got := refusalCode(admitStackedOwnApplication(linked, "stackkit-own-blog-node1")); got != hostCodeContainerNotStacked {
		t.Errorf("symlinked custody admitted: %q", got)
	}
	large := custodyWorkspace(t, `{"applications":{},"pad":"`+strings.Repeat("x", ownApplicationCustodyLimit)+`"}`)
	if got := refusalCode(admitStackedOwnApplication(large, "stackkit-own-blog-node1")); got != hostCodeContainerNotStacked {
		t.Errorf("oversized custody admitted: %q", got)
	}
}

// The operation is closed: one full container ID, nothing else.
func TestContainerPackagesCommandIsClosed(t *testing.T) {
	id := strings.Repeat("a", 64)
	base := func() *agentpb.StackKitCommand {
		return &agentpb.StackKitCommand{CommandId: "pkg-1", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES, HostTarget: id,
			Release: &agentpb.StackKitReleasePin{Version: "v0.65.4", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64)}}
	}
	if err := stackkitcommand.ValidateCommand(base()); err != nil {
		t.Fatalf("valid read refused: %v", err)
	}
	for name, mutate := range map[string]func(*agentpb.StackKitCommand){
		"short id":       func(c *agentpb.StackKitCommand) { c.HostTarget = "zfx-blog" },
		"flag":           func(c *agentpb.StackKitCommand) { c.HostTarget = "-" + id[1:] },
		"upper hex":      func(c *agentpb.StackKitCommand) { c.HostTarget = strings.ToUpper(id) },
		"path":           func(c *agentpb.StackKitCommand) { c.HostTarget = id + ":/etc/shadow" },
		"action":         func(c *agentpb.StackKitCommand) { c.HostAction = "restart" },
		"limit":          func(c *agentpb.StackKitCommand) { c.HostListLimit = 5 },
		"owner approved": func(c *agentpb.StackKitCommand) { c.OwnerApproved = true },
		"workspace":      func(c *agentpb.StackKitCommand) { c.WorkingDirectory = "/opt/stackkit" },
		"service":        func(c *agentpb.StackKitCommand) { c.ServiceKey = "blog" },
	} {
		command := base()
		mutate(command)
		if err := stackkitcommand.ValidateCommand(command); err == nil {
			t.Errorf("%s: admitted", name)
		}
	}
	if stackkitcommand.IsMutatingCommand(base()) {
		t.Error("the package read is classified as mutating")
	}
	if !stackkitcommand.IsGuardHostOperation(agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES) ||
		stackkitcommand.IsGuardHostMutation(agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES) {
		t.Error("the package read is not a read-only Guard host operation")
	}
}

func TestCustodyRefusesALinkedDirectory(t *testing.T) {
	target := custodyWorkspace(t, custodyFixture)
	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(target, ".stackkit"), filepath.Join(linked, ".stackkit")); err != nil {
		t.Fatal(err)
	}
	if got := refusalCode(admitStackedOwnApplication(linked, "stackkit-own-blog-node1")); got != hostCodeContainerNotStacked {
		t.Errorf("custody behind a linked directory admitted: %q", got)
	}
}

func tarArchive(t *testing.T, entries ...*tar.Header) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for _, header := range entries {
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			if _, err := writer.Write(bytes.Repeat([]byte("x"), int(header.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = writer.Close()
	return buffer.Bytes()
}

// A link in the copied archive is never followed or read; a cut archive is
// unknown, never empty.
func TestReadTarFiles(t *testing.T) {
	archive := tarArchive(t,
		&tar.Header{Name: "os-release", Typeflag: tar.TypeSymlink, Linkname: "../usr/lib/os-release"},
		&tar.Header{Name: "status.d/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "status.d/base", Typeflag: tar.TypeReg, Size: 3, Mode: 0o644},
		&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Size: 2, Mode: 0o644},
	)
	files, complete := readTarFiles(bytes.NewReader(archive))
	if !complete || len(files) != 1 || string(files[0]) != "xxx" {
		t.Fatalf("files %q complete %v", files, complete)
	}
	if _, complete := readTarFiles(bytes.NewReader(archive[:600])); complete {
		t.Fatal("a cut archive must not count as complete")
	}
}

func TestCappedWriterStopsAtTheBound(t *testing.T) {
	stopped := false
	writer := &cappedWriter{buffer: &bytes.Buffer{}, limit: 4, stop: func() { stopped = true }}
	if n, err := writer.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatal("below the bound must pass")
	}
	if _, err := writer.Write([]byte("de")); err == nil || !writer.overflow || !stopped || writer.buffer.Len() != 3 {
		t.Fatalf("over the bound: overflow=%v stopped=%v kept=%d", writer.overflow, stopped, writer.buffer.Len())
	}
}

// A database counts only when it was read completely and yielded packages.
func TestPackageDatabaseParsing(t *testing.T) {
	dpkg := "Package: libssl3\nStatus: install ok installed\nVersion: 3.0.11-1~deb12u2\nSource: openssl\nDescription: x\n continued\n\n" +
		"Package: removed\nStatus: deinstall ok config-files\nVersion: 1\n\nPackage: bash\nStatus: install ok installed\nVersion: 5.2.15-2+b2\n"
	packages, valid := containerpackages.ParseDpkgStatus([]byte(dpkg))
	if !valid || len(packages) != 2 || packages[0].Source != "openssl" || packages[1].Name != "bash" {
		t.Fatalf("dpkg: %+v %v", packages, valid)
	}
	if _, longOK := containerpackages.ParseDpkgStatus([]byte("Package: a\nVersion: 1\nX: " + strings.Repeat("y", 70<<10) + "\n")); longOK {
		t.Error("a line over the bound must make the database unreadable")
	}
	if _, versionOK := containerpackages.ParseDpkgStatus([]byte("Package: a\nStatus: install ok installed\n")); versionOK {
		t.Error("a package without a version must make the database unreadable")
	}
	if garbage, garbageOK := containerpackages.ParseDpkgStatus([]byte("garbage\x00\x01\n\n")); !garbageOK || len(garbage) != 0 {
		t.Error("garbage yields no package")
	}
	many := strings.Repeat("Package: p\nVersion: 1\n\n", containerpackages.MaxPackages+50)
	if packages, _ := containerpackages.ParseDpkgStatus([]byte(many)); len(packages) != containerpackages.MaxPackages+1 ||
		!containerpackages.NewSet(containerpackages.ManagerDpkg, packages).Truncated {
		t.Errorf("the package bound: kept %d", len(packages))
	}
	apk, apkOK := containerpackages.ParseApkInstalled([]byte("C:Q1x\nP:musl\nV:1.2.5-r9\no:musl\n\nP:busybox\nV:1.37.0-r12\n"))
	if !apkOK || len(apk) != 2 || apk[0].Source != "musl" {
		t.Fatalf("apk: %+v %v", apk, apkOK)
	}
	// An empty database yields no package set at all.
	inventory := buildContainerInventory(map[string][][]byte{"/var/lib/dpkg/status": {[]byte("")}, "/etc/os-release": {[]byte("ID=debian\nVERSION_ID=12\n")}}, map[string]bool{})
	if len(inventory.Sets) != 1 || len(inventory.Sets[0].Packages) != 0 {
		t.Fatalf("inventory of an empty database: %+v", inventory)
	}
}

func TestInventoryValidationBoundsOSFields(t *testing.T) {
	good := containerpackages.Inventory{Schema: containerpackages.Schema, OS: containerpackages.ParseOSRelease([]byte("ID=debian\nID_LIKE=\"debian rhel\"\nVERSION_ID=12\n"))}
	if !good.Validate() || good.OS.IDLike != "debian rhel" {
		t.Fatalf("valid os-release refused: %+v", good.OS)
	}
	hostile := containerpackages.ParseOSRelease([]byte("ID=debian\nID_LIKE=\"debian <script>\"\n"))
	if hostile.IDLike != "debian" {
		t.Errorf("unsafe ID_LIKE token kept: %q", hostile.IDLike)
	}
	for _, osInfo := range []containerpackages.OS{{ID: "debian\nx"}, {VersionID: strings.Repeat("1", 200)}, {IDLike: "debian <x>"}} {
		if (containerpackages.Inventory{Schema: containerpackages.Schema, OS: osInfo}).Validate() {
			t.Errorf("unsafe os accepted: %+v", osInfo)
		}
	}
}

// Malformed integration options in the custody are no choice.
func TestCustodyWithMalformedOptionsIsRefused(t *testing.T) {
	workspace := custodyWorkspace(t, `{"applications":{"blog":{"state":"running","bundle":{"application":{"name":"blog","adoptedFrom":{"containerId":"a"},"integrationOptions":"yes"},"installation":{"nodeRef":"node1"}}}}}`)
	if got := refusalCode(admitStackedOwnApplication(workspace, "stackkit-own-blog-node1")); got != hostCodeContainerNotStacked {
		t.Errorf("malformed options admitted: %q", got)
	}
	missing := custodyWorkspace(t, `{"applications":{"blog":{"state":"running","bundle":{"application":{"name":"blog","adoptedFrom":{"containerId":"a"}},"installation":{"nodeRef":"node1"}}}}}`)
	if got := refusalCode(admitStackedOwnApplication(missing, "stackkit-own-blog-node1")); got != hostCodeObservabilityNotOpt {
		t.Errorf("missing options must mean not chosen: %q", got)
	}
}

// The dpkg status and the apk database are one file each; a directory of
// files at either path is unreadable, never a partial set.
func TestPackageDatabaseMustBeOneFile(t *testing.T) {
	osRelease := map[string][][]byte{"/etc/os-release": {[]byte("ID=alpine\nVERSION_ID=3.23.2\n")}}
	files := map[string][][]byte{"/lib/apk/db/installed": {[]byte("P:musl\nV:1.2.5-r9\n"), []byte("P:x\n" + strings.Repeat("y", 70<<10) + "\n")}}
	for k, v := range osRelease {
		files[k] = v
	}
	inventory := buildContainerInventory(files, map[string]bool{})
	if len(inventory.Sets) != 0 || len(inventory.Unreadable) != 1 || inventory.Unreadable[0] != containerpackages.ManagerApk {
		t.Errorf("apk directory: %+v", inventory)
	}
	dpkg := buildContainerInventory(map[string][][]byte{"/var/lib/dpkg/status": {[]byte("Package: a\nVersion: 1\n"), []byte("Package: b\nVersion: 1\n")}}, map[string]bool{})
	if len(dpkg.Sets) != 0 || len(dpkg.Unreadable) != 1 || dpkg.Unreadable[0] != containerpackages.ManagerDpkg {
		t.Errorf("dpkg status directory: %+v", dpkg)
	}
}

// fakeSystemd puts a systemctl and a journalctl on PATH that print fixed text
// and record the argv they were started with.
func fakeSystemd(t *testing.T, show, journal, usageNotice string) (argv func() string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the unit journal read runs on Linux nodes")
	}
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("show", show, 0o600)
	write("journal", journal, 0o600)
	write("systemctl", "#!/bin/sh\nwhile IFS= read -r line; do printf '%s\\n' \"$line\"; done < "+dir+"/show\n", 0o700)
	write("journalctl", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+dir+"/argv\nif [ \"$1\" = --disk-usage ]; then echo '"+usageNotice+"' >&2; exit 0; fi\nexec /bin/cat "+dir+"/journal\n", 0o700)
	t.Setenv("PATH", dir)
	return func() string {
		raw, _ := os.ReadFile(filepath.Join(dir, "argv"))
		return string(raw)
	}
}

func runJournal(t *testing.T, unit string, limit, since int32) (stackkitcommand.HostOperationData, string, *agentpb.StackKitResult) {
	t.Helper()
	command := &agentpb.StackKitCommand{CommandId: "journal-1", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL,
		HostTarget: unit, HostListLimit: limit, HostJournalSinceMinutes: since,
		Release: &agentpb.StackKitReleasePin{Version: "v0.65.4", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64)}}
	result := executeHostOperation(t.Context(), command, time.Now())
	if err := stackkitcommand.ValidateResult(result, command); err != nil {
		t.Fatalf("the control plane would refuse the result: %v", err)
	}
	if result.Success {
		data, err := stackkitcommand.ParseHostOperationResult(command, result)
		if err != nil {
			t.Fatal(err)
		}
		return data, "", result
	}
	var envelope struct {
		Data hostOperationProblem `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Data.Refusal != nil {
		return stackkitcommand.HostOperationData{}, envelope.Data.Refusal.Code, result
	}
	return stackkitcommand.HostOperationData{}, envelope.Data.Failure.Code, result
}

const loadedUnit = "Id=ssh.service\nNames=ssh.service sshd.service\nLoadState=loaded\nActiveState=failed\n"

func TestUnitJournalReadsRedactsAndBounds(t *testing.T) {
	secret := "ghp_" + strings.Repeat("A1b2", 10)
	// Newest first, as journalctl --reverse prints; the last line is cut off.
	argv := fakeSystemd(t, loadedUnit, strings.Join([]string{
		`{"__REALTIME_TIMESTAMP":"1798124654000009","MESSAGE":"Failed with result exit-code.","PRIORITY":"4","SYSLOG_IDENTIFIER":"systemd","_PID":"1"}`,
		`{"__REALTIME_TIMESTAMP":"1798124654000008","MESSAGE":null}`,
		`{"__REALTIME_TIMESTAMP":"1798124654000007","MESSAGE":[27,91,51,49,109,114,101,100,27,91,48,109,7]}`,
		`{"__REALTIME_TIMESTAMP":"1798124654000006","MESSAGE":["a","b"]}`,
		`{"__REALTIME_TIMESTAMP":"1798124654000005","MESSAGE":"c2hvcnQ=\n-----END PRIVATE KEY-----"}`,
		`{"__REALTIME_TIMESTAMP":"1798124654000004","MESSAGE":"MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"}`,
		`{"__REALTIME_TIMESTAMP":"1798124654000003","MESSAGE":"loaded -----BEGIN PRIVATE KEY-----"}`,
		`{"__REALTIME_TIMESTAMP":"1798124654000002","MESSAGE":"login with ` + secret[:8] + "\\u001b[0m" + secret[8:] + ` DB_PASSWORD=hunter2"}`,
		`{"__REALTIME_TIMESTAMP":"17981246540`,
	}, "\n"), "")
	data, code, result := runJournal(t, "sshd.service", 0, 0)
	if code != "" {
		t.Fatalf("read refused: %s", code)
	}
	// The alias is read under the unit's id, with nothing but fixed argv.
	if got, want := argv(), "--unit=ssh.service --since=-1440min --lines=101 --reverse --no-pager --output=json --output-fields=MESSAGE,PRIORITY,SYSLOG_IDENTIFIER,_PID\n"; got != want {
		t.Fatalf("argv %q", got)
	}
	journal := data.Journal
	if journal.Unit != "sshd.service" || journal.ActiveState != "failed" || len(journal.Entries) != 8 || !data.Truncated {
		t.Fatalf("journal %+v truncated %v", journal, data.Truncated)
	}
	for i, want := range []string{
		"login with ghp_[REDACTED] DB_PASSWORD=[REDACTED]", "loaded -----BEGIN PRIVATE KEY-----[REDACTED]", "[REDACTED]",
		"[REDACTED]-----END PRIVATE KEY-----", "a\nb", "red", "", "Failed with result exit-code.",
	} {
		if got := journal.Entries[i].Message; got != want {
			t.Errorf("entry %d: %q, want %q", i, got, want)
		}
	}
	last := journal.Entries[7]
	if last.Identifier != "systemd" || last.PID != 1 || last.Priority == nil || *last.Priority != 4 || last.Timestamp.UnixMicro() != 1798124654000009 {
		t.Errorf("newest entry %+v", last)
	}
	if !journal.Entries[6].Shortened {
		t.Error("a withheld message is not marked")
	}
	if strings.Contains(string(result.CommandResultJson), "hunter2") || strings.Contains(string(result.CommandResultJson), "MIIE") {
		t.Error("a secret left the node")
	}
}

func TestUnitJournalKeepsTheNewestWithinItsBounds(t *testing.T) {
	line := func(message string) string {
		return `{"__REALTIME_TIMESTAMP":"1798124654000000","MESSAGE":"` + message + `"}` + "\n"
	}
	argv := fakeSystemd(t, loadedUnit, line("newest")+line("middle")+line("oldest"), "")
	data, _, _ := runJournal(t, "ssh.service", 2, 15)
	if len(data.Journal.Entries) != 2 || data.Journal.Entries[1].Message != "newest" || !data.Truncated || !strings.Contains(argv(), "--since=-15min --lines=3 ") {
		t.Fatalf("%+v truncated %v argv %s", data.Journal, data.Truncated, argv())
	}
	fakeSystemd(t, loadedUnit, line("newest")+strings.Repeat(line(strings.Repeat("x", 5000)), 100), "")
	data, _, _ = runJournal(t, "ssh.service", 200, 0)
	entries := data.Journal.Entries
	if want := stackkitcommand.HostJournalTextMaxBytes / stackkitcommand.HostJournalMessageMaxBytes; len(entries) != want || entries[len(entries)-1].Message != "newest" || !entries[0].Shortened || !data.Truncated {
		t.Fatalf("%d entries, truncated %v", len(entries), data.Truncated)
	}
}

func TestUnitJournalRefusals(t *testing.T) {
	missing := "Id=nope.service\nLoadState=not-found\nActiveState=inactive\n"
	argv := fakeSystemd(t, missing, "", "")
	if _, code, result := runJournal(t, "nope.service", 0, 0); code != hostCodeUnitNotFound || result.ExitCode != hostOperationRefusedExit || argv() != "" {
		t.Errorf("missing unit: %q exit %d argv %q", code, result.ExitCode, argv())
	}
	fakeSystemd(t, loadedUnit, "", "No journal files were found.")
	if _, code, _ := runJournal(t, "ssh.service", 0, 0); code != hostCodeJournalUnavailable {
		t.Errorf("node without a journal: %q", code)
	}
	fakeSystemd(t, "Id=broken.service\nLoadState=bad-setting\nActiveState=inactive\n", "", "")
	if data, code, _ := runJournal(t, "broken.service", 0, 0); code != "" || data.Journal.LoadState != "bad-setting" || len(data.Journal.Entries) != 0 {
		t.Errorf("a quiet broken unit: %q %+v", code, data.Journal)
	}
	t.Setenv("PATH", t.TempDir())
	if _, code, _ := runJournal(t, "ssh.service", 0, 0); code != hostCodeJournalUnavailable {
		t.Errorf("node without systemd: %q", code)
	}
}

// A stopped template instance is started again only when this node knows it:
// systemd calls every instance of a template loaded, a made-up one too. Names
// systemctl quotes are read as the names they are.
func TestSystemdActionKnowsItsUnits(t *testing.T) {
	show := func(unit, state, more string) string {
		return "Id=" + unit + "\nNames=" + unit + "\nLoadState=loaded\nActiveState=" + state + "\n" + more
	}
	// Without a proof an admitted action ends at the proof check, so "" stands
	// for every rule before it passed.
	act := func(unit string) string {
		t.Helper()
		_, err := runSystemdAction(t.Context(), &agentpb.StackKitCommand{CommandId: "unit-1", HostTarget: unit, HostAction: "start",
			Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION})
		if err == nil {
			t.Fatalf("%s ran without a proof", unit)
		}
		var refusal *hostOperationRefusal
		if errors.As(err, &refusal) {
			return refusal.code
		}
		if !strings.Contains(err.Error(), "proof") {
			t.Fatalf("%s: %v", unit, err)
		}
		return ""
	}
	ran := `{"UNIT":"app@one.service"}` + "\n"
	for name, c := range map[string]struct{ unit, show, journal, code string }{
		"running":                 {"app@one.service", show("app@one.service", "active", ""), "", ""},
		"failed":                  {"app@one.service", show("app@one.service", "failed", ""), "", ""},
		"stopped, ran before":     {"app@one.service", show("app@one.service", "inactive", ""), ran, ""},
		"stopped, enabled":        {"app@one.service", show("app@one.service", "inactive", "WantedBy=multi-user.target\n"), "", ""},
		"made up":                 {"app@one.service", show("app@one.service", "inactive", "WantedBy=\nRequiredBy=\n"), "", hostCodeUnitInstance},
		"no journal":              {"app@one.service", show("app@one.service", "inactive", ""), "-- No entries --\n", hostCodeUnitInstance},
		"plain, never ran":        {"app.service", show("app.service", "inactive", ""), "", ""},
		"escaped":                 {`a\x2db.service`, show(`a\x2db.service`, "inactive", ""), "", ""},
		"quoted protected alias":  {`a\x2db.service`, show(`a\x2db.service`, "active", "Names=\"a\\\\x2db.service\" docker.service\n"), "", hostCodeUnitProtected},
		"quoted protected parent": {`a\x2db.service`, show(`a\x2db.service`, "active", "RequiredBy=\"docker\\\\x2dx.service\"\n"), "", hostCodeUnitProtected},
		"protected instance":      {"sshd@one.service", show("sshd@one.service", "active", ""), "", hostCodeUnitProtected},
	} {
		argv := fakeSystemd(t, c.show, c.journal, "")
		if got := act(c.unit); got != c.code {
			t.Errorf("%s: %q, want %q", name, got, c.code)
		}
		if name == "stopped, ran before" {
			if want := "--lines=1 --no-pager --output=json --output-fields=UNIT _PID=1 MESSAGE_ID=" + journalUnitStarted + " MESSAGE_ID=" + journalUnitStopped + " UNIT=app@one.service\n"; argv() != want {
				t.Errorf("argv %q", argv())
			}
		}
	}
}
