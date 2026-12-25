package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

const selectedWiki = `{"nodes":[{"id":"home","siteRef":"personal"},{"id":"other","siteRef":"personal"}],"workloads":{"wiki":{"enabled":true,"placement":{"nodeRefs":["home"]},"secretRefs":{"registry-auth":"secret://stackkits/wiki/registry-auth"}}}}`
const noWiki = `{"nodes":[{"id":"home"}],"workloads":{}}`

func wikiRequest() StackKitLifecycleRequest {
	return StackKitLifecycleRequest{TenantID: "tenant", OwnerID: "owner", StackID: "stack", AgentID: "agent", NodeRef: "home", Operation: StackKitLifecycleApply, CandidateSpecJSON: []byte(selectedWiki)}
}

func TestManagedWikiAdditionNeedsTheActingOwnerAndTenantAtCommit(t *testing.T) {
	for _, ctx := range []context.Context{t.Context(), WithManagedWikiInstallAdmission(t.Context(), "other", "owner"), WithManagedWikiInstallAdmission(t.Context(), "tenant", "other")} {
		if _, err := PrepareManagedWikiChange(ctx, "tenant", "owner", "stack", []byte(noWiki), []byte(selectedWiki), false); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
			t.Fatalf("unsigned or foreign addition: %v", err)
		}
	}
	admission, err := PrepareManagedWikiChange(WithManagedWikiInstallAdmission(t.Context(), "tenant", "owner"), "tenant", "owner", "stack", []byte(noWiki), []byte(selectedWiki), false)
	if err != nil {
		t.Fatal(err)
	}
	request := wikiRequest()
	request.WikiInstallAdmission = admission
	if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), request); err != nil {
		t.Fatalf("committed addition: %v", err)
	}
	if err := ValidateManagedWikiInstallCheckpoint([]byte(noWiki), request); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("uncommitted candidate self-authorized: %v", err)
	}
}

func TestManagedWikiCommittedSelectionNeedsNoNewDecision(t *testing.T) {
	for _, operation := range []string{StackKitLifecycleApply, StackKitLifecycleAdvancedChangeSet, StackKitLifecycleDriftReconcile, StackKitLifecycleApplicationUpdate} {
		request := wikiRequest()
		request.Operation, request.UseCase = operation, ManagedWikiWorkload
		if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki)); err != nil {
			t.Fatalf("%s: %v", operation, err)
		}
		if request.WikiInstallAdmission == "" {
			t.Fatal("committed digest was not carried")
		}
		if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), request); err != nil {
			t.Fatal(err)
		}
	}
	request := wikiRequest()
	request.Operation, request.UseCase, request.CandidateSpecJSON = StackKitLifecycleApplicationUpdate, "paperwork", nil
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki)); err != nil {
		t.Fatalf("unrelated application update on a Wiki stack: %v", err)
	}
	if request.WikiInstallAdmission == "" {
		t.Fatal("Paperwork update lost committed Wiki digest")
	}
	if err := ValidateManagedWikiExecution(t.Context(), StackKitLifecycleConfig{CustomerRegistrySpec: func(context.Context, StackKitLifecycleRequest) ([]byte, error) { return []byte(selectedWiki), nil }}, request); err != nil {
		t.Fatalf("Paperwork renewal refused committed Wiki: %v", err)
	}
}

func TestManagedWikiRemovalMustBeExplicit(t *testing.T) {
	if _, err := PrepareManagedWikiChange(t.Context(), "tenant", "owner", "stack", []byte(selectedWiki), []byte(noWiki), false); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("implicit removal: %v", err)
	}
	receipt, err := PrepareManagedWikiChange(t.Context(), "tenant", "owner", "stack", []byte(selectedWiki), []byte(noWiki), true)
	if err != nil {
		t.Fatal(err)
	}
	request := wikiRequest()
	request.CandidateSpecJSON, request.WikiInstallAdmission = []byte(noWiki), receipt
	if err := ValidateManagedWikiInstallCheckpoint([]byte(noWiki), request); err != nil {
		t.Fatalf("explicit committed removal: %v", err)
	}
}

func TestManagedWikiDurableDigestBindsTheCurrentCommittedSpec(t *testing.T) {
	request := wikiRequest()
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki)); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var recovered StackKitLifecycleRequest
	if err := json.Unmarshal(encoded, &recovered); err != nil {
		t.Fatal(err)
	}
	if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), recovered); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*StackKitLifecycleRequest){
		func(r *StackKitLifecycleRequest) { r.TenantID = "other" },
		func(r *StackKitLifecycleRequest) { r.OwnerID = "other" },
		func(r *StackKitLifecycleRequest) { r.StackID = "other" },
		func(r *StackKitLifecycleRequest) { r.CandidateSpecJSON = []byte(noWiki) },
		func(r *StackKitLifecycleRequest) {
			r.CandidateSpecJSON = []byte(strings.Replace(selectedWiki, `"workloads":{`, `"workloads":{"photos":{"enabled":true},`, 1))
		},
		func(r *StackKitLifecycleRequest) { r.WikiInstallAdmission = "fabricated" },
	} {
		changed := recovered
		change(&changed)
		if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), changed); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
			t.Fatalf("changed checkpoint: %v", err)
		}
	}
	changedSpec := strings.Replace(selectedWiki, `"workloads":{`, `"workloads":{"photos":{"enabled":true},`, 1)
	if err := ValidateManagedWikiInstallCheckpoint([]byte(changedSpec), recovered); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("digest ignored a newer committed spec: %v", err)
	}
}

func TestManagedWikiRollbackUsesCommittedTargetWithoutACurrentFlag(t *testing.T) {
	request := wikiRequest()
	request.Operation, request.CandidateSpecJSON, request.RollbackTargetRef = StackKitLifecycleRollback, nil, "snapshot-a"
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki)); err != nil {
		t.Fatalf("committed Wiki rollback: %v", err)
	}
	request.RollbackTargetRef = "snapshot-b"
	if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), request); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("changed target: %v", err)
	}
	request.WikiInstallAdmission = ""
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(noWiki)); err != nil {
		t.Fatalf("attributed Wiki-free target with flag off: %v", err)
	}
	if err := ValidateManagedWikiInstallCheckpoint([]byte(noWiki), request); err != nil {
		t.Fatal(err)
	}
	request.WikiInstallAdmission = ""
	if err := BindManagedWikiLifecycle(t.Context(), &request, nil); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("unattributed target: %v", err)
	}
	request.WikiInstallAdmission = ""
	if err := BindManagedWikiLifecycle(WithManagedWikiInstallAdmission(t.Context(), "tenant", "owner"), &request, nil); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("flag authorized opaque target: %v", err)
	}
	ordinary := wikiRequest()
	if err := BindManagedWikiLifecycle(t.Context(), &ordinary, []byte(selectedWiki)); err != nil {
		t.Fatal(err)
	}
	ordinary.Operation, ordinary.RollbackTargetRef = StackKitLifecycleRollback, "snapshot"
	if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), ordinary); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("ordinary digest replayed as rollback: %v", err)
	}
}

func TestManagedWikiRegistryComparesCommittedSpecBeforeIssuing(t *testing.T) {
	for _, offline := range []bool{false, true} {
		request := wikiRequest()
		request.Offline = offline
		if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki)); err != nil {
			t.Fatal(err)
		}
		cfg := StackKitLifecycleConfig{
			CustomerRegistrySpec: func(context.Context, StackKitLifecycleRequest) ([]byte, error) { return []byte(noWiki), nil },
			CustomerRegistryRenew: func(context.Context, StackKitLifecycleRequest, string, WalletHostTarget) (string, error) {
				t.Fatal("uncommitted Wiki reached registry issuance")
				return "", nil
			},
		}
		if err := renewCustomerRegistryPull(t.Context(), cfg, "job", request, stackkitrelease.Release{}, nil); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
			t.Fatalf("offline=%t: %v", offline, err)
		}
	}
}

func TestManagedWikiParseErrorIsNotAnAdmissionDenial(t *testing.T) {
	_, err := PrepareManagedWikiChange(t.Context(), "tenant", "owner", "stack", []byte(noWiki), []byte(`{"workloads":`), false)
	if err == nil || errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("parse error classified as admission denial: %v", err)
	}
}

func TestManagedWikiExecutionCannotStripANewerCommittedSelection(t *testing.T) {
	request := wikiRequest()
	request.CandidateSpecJSON = []byte(noWiki)
	cfg := StackKitLifecycleConfig{CustomerRegistrySpec: func(context.Context, StackKitLifecycleRequest) ([]byte, error) {
		return []byte(selectedWiki), nil
	}}
	if err := ValidateManagedWikiExecution(t.Context(), cfg, request); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("stale Wiki-free job could strip committed Wiki: %v", err)
	}
	cfg.CustomerRegistrySpec = func(context.Context, StackKitLifecycleRequest) ([]byte, error) { return []byte(noWiki), nil }
	if err := ValidateManagedWikiExecution(t.Context(), cfg, request); err != nil {
		t.Fatalf("unrelated Wiki-free job: %v", err)
	}
	request.CandidateSpecJSON = []byte(selectedWiki)
	if err := ValidateManagedWikiExecution(t.Context(), cfg, request); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("unadmitted detached Wiki candidate: %v", err)
	}
}

func TestManagedWikiDryRunDoesNotGrantAdmission(t *testing.T) {
	request := wikiRequest()
	request.DryRun = true
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(noWiki)); err != nil || request.WikiInstallAdmission != "" {
		t.Fatalf("dry run granted admission: %q %v", request.WikiInstallAdmission, err)
	}
}

func TestManagedWikiRollbackExecutionUsesTargetSnapshotDigest(t *testing.T) {
	request := wikiRequest()
	request.Operation, request.CandidateSpecJSON, request.RollbackTargetRef = StackKitLifecycleRollback, nil, "snapshot"
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki)); err != nil {
		t.Fatal(err)
	}
	cfg := StackKitLifecycleConfig{CustomerRegistrySpec: func(context.Context, StackKitLifecycleRequest) ([]byte, error) { return []byte(selectedWiki), nil }}
	if err := ValidateManagedWikiExecution(t.Context(), cfg, request); err != nil {
		t.Fatal(err)
	}
	cfg.CustomerRegistrySpec = func(context.Context, StackKitLifecycleRequest) ([]byte, error) { return []byte(noWiki), nil }
	if err := ValidateManagedWikiExecution(t.Context(), cfg, request); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("changed rollback snapshot: %v", err)
	}
}

func TestManagedWikiCanonicalCandidateNeedsBoundSource(t *testing.T) {
	canonical := []byte(strings.Replace(selectedWiki, `"enabled":true`, `"enabled":true,"replicas":1`, 1))
	request := wikiRequest()
	request.CandidateSpecJSON = canonical
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki)); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("unbound normalization: %v", err)
	}
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki), canonical); err != nil {
		t.Fatalf("bound normalization: %v", err)
	}
	if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), request); err != nil {
		t.Fatal(err)
	}
	request.CandidateSpecJSON = []byte(strings.Replace(string(canonical), `"replicas":1`, `"replicas":2`, 1))
	if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), request); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("altered normalization: %v", err)
	}
}

func TestManagedWikiOldCheckpointShapeFailsClosed(t *testing.T) {
	request := wikiRequest()
	if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(selectedWiki)); err != nil {
		t.Fatal(err)
	}
	var old map[string]any
	if err := json.Unmarshal([]byte(request.WikiInstallAdmission), &old); err != nil {
		t.Fatal(err)
	}
	delete(old, "kind")
	delete(old, "source_sha256")
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	request.WikiInstallAdmission = string(raw)
	if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), request); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("old checkpoint fabricated admission: %v", err)
	}
}

func TestManagedWikiExistingEditCarriesItsSourceAndResult(t *testing.T) {
	candidate := []byte(strings.Replace(selectedWiki, `"enabled":true`, `"enabled":true,"replicas":2`, 1))
	admission, err := PrepareManagedWikiChange(t.Context(), "tenant", "owner", "stack", []byte(selectedWiki), candidate, false)
	if err != nil {
		t.Fatal(err)
	}
	request := wikiRequest()
	request.CandidateSpecJSON = candidate
	request.WikiInstallAdmission = admission
	if err := ValidateManagedWikiInstallCheckpoint(candidate, request); err != nil {
		t.Fatalf("existing edit rejected after commit: %v", err)
	}
	if err := ValidateManagedWikiInstallCheckpoint([]byte(selectedWiki), request); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("uncommitted edit accepted: %v", err)
	}
}

// The pinned catalog offers the Wiki only with an admitted installation and
// keeps every other use case either way.
func TestManagedWikiIsOfferedOnlyWhenAdmitted(t *testing.T) {
	catalog, err := stackkitrelease.PinnedUseCaseCatalog()
	if err != nil {
		t.Fatal(err)
	}
	ids := func(catalog stackkitrelease.UseCaseCatalog) map[string]bool {
		present := map[string]bool{}
		for _, useCase := range catalog.UseCases {
			present[useCase.ID] = true
		}
		return present
	}
	full, offered, admitted := ids(catalog), ids(OfferedUseCaseCatalog(catalog, false)), ids(OfferedUseCaseCatalog(catalog, true))
	if !full[ManagedWikiWorkload] || !admitted[ManagedWikiWorkload] {
		t.Fatal("the pinned catalog or an admitted person lost the Wiki")
	}
	for id := range full {
		needsWiki := id == ManagedWikiWorkload
		for _, slug := range catalog.UseCasesForModule(ManagedWikiModule) {
			needsWiki = needsWiki || slug == id
		}
		if offered[id] == needsWiki {
			t.Fatalf("use case %q offered=%v without admission", id, offered[id])
		}
	}
	if len(ids(catalog)) != len(full) {
		t.Fatal("offering changed the shared catalog")
	}
	if !SelectsManagedWiki([]string{"photos", " WIKI "}) || SelectsManagedWiki([]string{"photos", "wiki-graph"}) {
		t.Fatal("Wiki goal spelling not read as goal authoring reads it")
	}
}

func TestAddressNodeStackKitReleaseRefusesPreCutoverNodeCLI(t *testing.T) {
	pin := func(version string) *agentpb.StackKitReleasePin {
		return &agentpb.StackKitReleasePin{Version: version, PlatformOs: "linux", PlatformArch: "amd64"}
	}
	installNode := func(installed, available string) {
		SetNodeStackKitReleaseReader(func(context.Context, string, string) (NodeStackKitRelease, error) {
			return NodeStackKitRelease{Installed: pin(installed), UpdateAvailable: available}, nil
		})
	}
	t.Cleanup(func() { SetNodeStackKitReleaseReader(nil) })

	// A withheld cutover release would re-point the command at the node's
	// pre-cutover CLI, which cannot read install.bootstrapLevel: fail closed.
	installNode("v0.62.10", BootstrapLevelCutoverStackKitsRelease)
	command := &agentpb.StackKitCommand{Release: pin(BootstrapLevelCutoverStackKitsRelease)}
	if err := AddressNodeStackKitRelease(t.Context(), "tenant", "agent", command); !errors.Is(err, ErrNodeStackKitPreBootstrapLevelCutover) {
		t.Fatalf("pre-cutover node: got %v, want ErrNodeStackKitPreBootstrapLevelCutover", err)
	}
	if command.Release.Version != BootstrapLevelCutoverStackKitsRelease {
		t.Fatalf("a refused command must keep its target pin, got %s", command.Release.Version)
	}

	// A node already on the cutover CLI keeps the existing addressing.
	installNode("v0.62.11", "v0.62.12")
	command = &agentpb.StackKitCommand{Release: pin("v0.62.12")}
	if err := AddressNodeStackKitRelease(t.Context(), "tenant", "agent", command); err != nil || command.Release.Version != "v0.62.11" {
		t.Fatalf("post-cutover node: err=%v pin=%s, want re-pointed to v0.62.11", err, command.Release.Version)
	}

	// Pre-cutover installed CLI is refused even when the target pin is pre-cutover
	// or UpdateAvailable is empty (no release-addressing shortcut bypass).
	installNode("v0.62.9", "v0.62.10")
	command = &agentpb.StackKitCommand{Release: pin("v0.62.10")}
	if err := AddressNodeStackKitRelease(t.Context(), "tenant", "agent", command); !errors.Is(err, ErrNodeStackKitPreBootstrapLevelCutover) {
		t.Fatalf("pre-cutover installed + pre-cutover target must fail closed: got %v", err)
	}
	installNode("v0.62.10", "")
	command = &agentpb.StackKitCommand{Release: pin(BootstrapLevelCutoverStackKitsRelease)}
	if err := AddressNodeStackKitRelease(t.Context(), "tenant", "agent", command); !errors.Is(err, ErrNodeStackKitPreBootstrapLevelCutover) {
		t.Fatalf("pre-cutover installed + empty UpdateAvailable must fail closed: got %v", err)
	}

	// An unreadable installed version counts as pre-cutover.
	installNode("unknown", BootstrapLevelCutoverStackKitsRelease)
	command = &agentpb.StackKitCommand{Release: pin(BootstrapLevelCutoverStackKitsRelease)}
	if err := AddressNodeStackKitRelease(t.Context(), "tenant", "agent", command); !errors.Is(err, ErrNodeStackKitPreBootstrapLevelCutover) {
		t.Fatalf("unreadable installed version: got %v", err)
	}
}

// Homelab derives the brand wordmark for its pinned release; a command
// re-pointed at the node's installed CLI from before the wordmark carries the
// projection without it, and one that stays on the pin keeps it.
func TestAddressNodeStackKitReleaseFitsBrandWordmarkToAddressedCLI(t *testing.T) {
	pin := func(version string) *agentpb.StackKitReleasePin {
		return &agentpb.StackKitReleasePin{Version: version, PlatformOs: "linux", PlatformArch: "amd64"}
	}
	t.Cleanup(func() { SetNodeStackKitReleaseReader(nil) })
	candidate := []byte(`{"brandProjection":{"source":"stack_identity.v2","displayName":"Den","mark":{"kind":"monogram","letters":"D"},"wordmark":{"face":"inter","case":"upper"}}}`)
	wordmark := func(command *agentpb.StackKitCommand) bool {
		t.Helper()
		var spec struct {
			BrandProjection map[string]json.RawMessage `json:"brandProjection"`
		}
		if err := json.Unmarshal(command.CandidateSpecJson, &spec); err != nil || spec.BrandProjection["mark"] == nil {
			t.Fatalf("candidate = %s, %v", command.CandidateSpecJson, err)
		}
		_, ok := spec.BrandProjection["wordmark"]
		return ok
	}

	SetNodeStackKitReleaseReader(func(context.Context, string, string) (NodeStackKitRelease, error) {
		return NodeStackKitRelease{Installed: pin("v0.63.9"), UpdateAvailable: "v0.64.0"}, nil
	})
	command := &agentpb.StackKitCommand{Release: pin("v0.64.0"), CandidateSpecJson: candidate}
	if err := AddressNodeStackKitRelease(t.Context(), "tenant", "agent", command); err != nil || command.Release.Version != "v0.63.9" || wordmark(command) {
		t.Fatalf("re-pointed at v0.63.9: err=%v pin=%s candidate=%s", err, command.Release.Version, command.CandidateSpecJson)
	}

	SetNodeStackKitReleaseReader(func(context.Context, string, string) (NodeStackKitRelease, error) {
		return NodeStackKitRelease{Installed: pin("v0.64.0"), UpdateAvailable: ""}, nil
	})
	command = &agentpb.StackKitCommand{Release: pin("v0.64.0"), CandidateSpecJson: candidate}
	if err := AddressNodeStackKitRelease(t.Context(), "tenant", "agent", command); err != nil || string(command.CandidateSpecJson) != string(candidate) {
		t.Fatalf("on the wordmark release the candidate must keep its bytes: err=%v candidate=%s", err, command.CandidateSpecJson)
	}
}

func TestManagedWikiDokuWikiAdmissionAndRegistry(t *testing.T) {
	const spec = `{"nodes":[{"id":"home"}],"workloads":{"wiki":{"alternative":"dokuwiki","placement":{"nodeRefs":["home"]}}},"modules":{"stackkits-dokuwiki-runtime":{"computeProfile":"small"}}}`
	if _, err := PrepareManagedWikiChange(t.Context(), "tenant", "owner", "stack", []byte(noWiki), []byte(spec), false); !errors.Is(err, ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("new DokuWiki without admission: %v", err)
	}
	if same, err := SameManagedWikiSelection([]byte(spec), []byte(strings.Replace(spec, "small", "large", 1))); err != nil || same {
		t.Fatalf("DokuWiki module change: same=%v err=%v", same, err)
	}
	for _, operation := range []string{StackKitLifecycleApply, StackKitLifecycleApplicationUpdate} {
		request := wikiRequest()
		request.CandidateSpecJSON = []byte(spec)
		request.Operation = operation
		if operation == StackKitLifecycleApplicationUpdate {
			request.UseCase = ManagedWikiWorkload
		}
		if err := BindManagedWikiLifecycle(t.Context(), &request, []byte(spec)); err != nil {
			t.Fatal(err)
		}
		cfg := StackKitLifecycleConfig{CustomerRegistrySpec: func(context.Context, StackKitLifecycleRequest) ([]byte, error) { return []byte(spec), nil }}
		if err := renewCustomerRegistryPull(t.Context(), cfg, "job", request, stackkitrelease.Release{}, nil); err != nil {
			t.Fatalf("%s unexpectedly required registry renewal: %v", operation, err)
		}
	}
	for _, invalid := range []string{strings.Replace(spec, `"placement"`, `"secretRefs":{"registry-auth":"invalid"},"placement"`, 1), strings.Replace(spec, "dokuwiki", "unknown", 1)} {
		if _, err := customerRegistrySelected([]byte(invalid), "other", "wiki"); err == nil {
			t.Fatal("accepted invalid Wiki registry selection")
		}
	}
	if selection, err := customerRegistrySelected([]byte(selectedWiki), "home", "wiki"); err != nil || selection != registryCustomerImage {
		t.Fatalf("native Wiki renewal: %v, %v", selection, err)
	}
	if selection, err := customerRegistrySelected([]byte(spec), "other", "wiki"); err != nil || selection != registryAbsent {
		t.Fatalf("DokuWiki on wrong node: %v, %v", selection, err)
	}
}

func TestManagedWikiDokuWikiMultipleSiteNodes(t *testing.T) {
	const spec = `{"nodes":[{"id":"home-main","siteRef":"home"},{"id":"cloud-edge","siteRef":"cloud"},{"id":"disabled","siteRef":"home","enabled":false}],"workloads":{"wiki":{"alternative":"dokuwiki","placement":{"siteRefs":["home","cloud"]}}}}`
	for node, want := range map[string]registrySelection{"home-main": registryPublicImage, "cloud-edge": registryPublicImage, "disabled": registryAbsent, "other": registryAbsent} {
		if got, err := customerRegistrySelected([]byte(spec), node, "wiki"); err != nil || got != want {
			t.Errorf("%s: selection=%v err=%v", node, got, err)
		}
	}
}

type testStackKitCommandSender func(context.Context, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error)

func (f testStackKitCommandSender) SendStackKitCommand(ctx context.Context, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	return f(ctx, agentID, command)
}

func TestRoutingAdditionalDomainsPreApplyReplacesNodeSpecForFirstAndSecondDomainAndRefusesForeignEdits(t *testing.T) {
	baseBoundDoc := func(addresses []any, signInKey string, extraWorkload bool) []byte {
		hub := map[string]any{
			"serviceRef": "base", "moduleRef": "stackkits-cloud-core-standalone-runtime",
			"exposure": "public", "host": "base.abc.kombify.me",
		}
		if len(addresses) > 0 {
			hub["addresses"] = addresses
		}
		doc := map[string]any{
			"apiVersion": "stackkit.kombify.dev/v2alpha2",
			"kind":       "StackSpec",
			"metadata":   map[string]any{"name": "home-1"},
			"kit":        map[string]any{"slug": "cloud-kit"},
			"network":    map[string]any{"domain": map[string]any{"base": "abc.kombify.me"}},
			"routes": map[string]any{
				"cloud-hub-public":      hub,
				"cloud-pocketid-public": map[string]any{"serviceRef": "id", "exposure": "public", "host": "id.abc.kombify.me"},
			},
		}
		if signInKey != "" {
			doc["identity"] = map[string]any{"signInOwnerKey": signInKey}
		}
		if extraWorkload {
			doc["workloads"] = map[string]any{"foreign": map[string]any{"enabled": true}}
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// Verify applyAdditionalDomainsToSpecFile aligns addresses after address bind.
	specFile := filepath.Join(t.TempDir(), "stack-spec.address-bound.v2.json")
	if err := os.WriteFile(specFile, baseBoundDoc(nil, "", false), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := applyAdditionalDomainsToSpecFile(specFile, []string{"own.example", "registered.example"}); err != nil {
		t.Fatalf("applyAdditionalDomainsToSpecFile: %v", err)
	}
	boundWithTwo, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(boundWithTwo), `"own.example"`) || !strings.Contains(string(boundWithTwo), `"registered.example"`) || !strings.Contains(string(boundWithTwo), `"base.abc.kombify.me"`) {
		t.Fatalf("bound spec missing expected addresses: %s", string(boundWithTwo))
	}

	planReceipt := func(specHash, planHash string, baseline []byte) []byte {
		inner, _ := json.Marshal(map[string]any{
			"apiVersion":      "stackkit.plan-inspection/v1",
			"kind":            "PlanInspection",
			"verifiedPhase":   "generation",
			"executorInvoked": false,
			"binding":         map[string]any{"planHash": planHash, "specHash": specHash},
			"readiness":       map[string]any{"generation": map[string]any{"status": "ready", "blockers": []string{}}},
		})
		env := map[string]any{
			"schemaVersion": "stackkit.command-result/v1",
			"command":       "stackkit plan",
			"status":        "success",
			"data":          map[string]any{"output": string(inner)},
		}
		if len(baseline) > 0 {
			env["homelab_committed_baseline"] = json.RawMessage(baseline)
		}
		out, _ := json.Marshal(env)
		return out
	}

	const hash1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const hash2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	const planHash = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	const ownerKey = "owner-ed25519-key-1"

	runCaseWithLifecycle := func(t *testing.T, lifecycle StackKitLifecycleConfig, nodeDoc, candidate []byte, currentHash string) ([]*agentpb.StackKitCommand, string, error) {
		t.Helper()
		var sent []*agentpb.StackKitCommand
		sender := testStackKitCommandSender(func(_ context.Context, _ string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
			sent = append(sent, command)
			switch command.Operation {
			case agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN:
				return &agentpb.StackKitResult{Success: true, CommandResultJson: planReceipt(currentHash, planHash, nodeDoc)}, nil
			case agentpb.StackKitOperation_STACKKIT_OPERATION_INIT:
				if command.ExpectedSpecHash != currentHash {
					return &agentpb.StackKitResult{Success: false, ExitCode: 1, Stderr: "ErrCASRequired: current spec hash: " + currentHash}, nil
				}
				return &agentpb.StackKitResult{Success: true, WorkspaceRevision: hash2, CommandResultJson: []byte(`{"status":"success"}`)}, nil
			default:
				return &agentpb.StackKitResult{Success: true, CommandResultJson: typedStackKitFakeSuccessResult(command)}, nil
			}
		})
		req := StackKitLifecycleRequest{
			StackID: "s1", TenantID: "t1", OwnerID: "auth0|owner", AgentID: "agent-1",
			WorkingDirectory: "/var/lib/stackkit/home", SpecPath: "stack-spec.address-bound.v2.json",
			StackKit: "cloud-kit", StackName: "home-1", Domain: "abc.kombify.me",
			OwnerApproved: true, CandidateSpecJSON: candidate,
			AdvancedTrustBundle:      []byte(testAdvancedTrustBundle),
			inspectCurrentIntent:     true,
			routingAdditionalDomains: true,
		}
		gotPlan, err := runTypedStackKitPreApplySequence(t.Context(), lifecycle, sender, "job-1", req, stackkitrelease.Release{}, nil)
		return sent, gotPlan, err
	}
	runCase := func(t *testing.T, nodeDoc, candidate []byte, currentHash string) ([]*agentpb.StackKitCommand, string, error) {
		return runCaseWithLifecycle(t, StackKitLifecycleConfig{}, nodeDoc, candidate, currentHash)
	}

	// 1. First additional domain over a normally founded zone-bound home.
	cand1 := baseBoundDoc([]any{
		map[string]any{"host": "base.abc.kombify.me", "primary": true},
		map[string]any{"host": "own.example", "primary": false},
		map[string]any{"host": "base.own.example", "primary": false},
	}, "", false)
	sent, gotPlan, err := runCase(t, baseBoundDoc(nil, ownerKey, false), cand1, hash1)
	if err != nil || gotPlan != planHash {
		t.Fatalf("first additional domain pre-apply failed: plan=%q err=%v", gotPlan, err)
	}
	if len(sent) < 2 || sent[1].Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_INIT || sent[1].ExpectedSpecHash != hash1 {
		t.Fatalf("INIT did not receive verified CAS hash: %#v", sent)
	}
	if !strings.Contains(string(sent[1].CandidateSpecJson), ownerKey) {
		t.Fatalf("INIT lost node signInOwnerKey: %s", string(sent[1].CandidateSpecJson))
	}

	// 2. Second additional domain over a home already holding the first domain.
	nodeWithOne := baseBoundDoc([]any{
		map[string]any{"host": "base.abc.kombify.me", "primary": true},
		map[string]any{"host": "own.example", "primary": false},
		map[string]any{"host": "base.own.example", "primary": false},
	}, ownerKey, false)
	sent2, gotPlan2, err := runCase(t, nodeWithOne, boundWithTwo, hash2)
	if err != nil || gotPlan2 != planHash || len(sent2) < 2 || sent2[1].ExpectedSpecHash != hash2 {
		t.Fatalf("second additional domain pre-apply failed: plan=%q err=%v sent=%d", gotPlan2, err, len(sent2))
	}

	// 3. Foreign edit on the node is refused before INIT is ever dispatched.
	sent3, _, err := runCase(t, baseBoundDoc(nil, ownerKey, true), cand1, hash1)
	if err == nil {
		t.Fatal("foreign edit on node was overwritten instead of refused")
	}
	for _, cmd := range sent3 {
		if cmd.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_INIT {
			t.Fatal("INIT was dispatched despite foreign edit on node")
		}
	}

	// 4. Older Guard returns no baseline and Homelab has no SavedSpec for hash:
	// fail closed before INIT so foreign edits can never be overwritten unchecked.
	sent4, _, err := runCase(t, nil, cand1, hash1)
	if err == nil {
		t.Fatal("missing baseline without SavedSpec was allowed to replace node setup unchecked")
	}
	for _, cmd := range sent4 {
		if cmd.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_INIT {
			t.Fatal("INIT was dispatched despite missing baseline and no SavedSpec")
		}
	}

	// 5. Older Guard returns no baseline, but Homelab's SavedSpec recognizes
	// the node's exact spec hash: verify against SavedSpec and preserve sign-in key.
	savedBaseline := baseBoundDoc(nil, ownerKey, false)
	savedLifecycle := StackKitLifecycleConfig{
		SavedSpec: func(_ context.Context, _ StackKitLifecycleRequest, specHash string) ([]byte, error) {
			if specHash == hash1 {
				return savedBaseline, nil
			}
			return nil, nil
		},
	}
	sent5, gotPlan5, err := runCaseWithLifecycle(t, savedLifecycle, nil, cand1, hash1)
	if err != nil || gotPlan5 != planHash {
		t.Fatalf("missing baseline with matching SavedSpec failed: plan=%q err=%v", gotPlan5, err)
	}
	if len(sent5) < 2 || sent5[1].Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_INIT || sent5[1].ExpectedSpecHash != hash1 {
		t.Fatalf("INIT via SavedSpec fallback did not carry verified CAS hash: %#v", sent5)
	}
	if !strings.Contains(string(sent5[1].CandidateSpecJson), ownerKey) {
		t.Fatalf("INIT via SavedSpec fallback lost node signInOwnerKey: %s", string(sent5[1].CandidateSpecJson))
	}

	// 6. Unbound custom-domain home with real hosted telemetry output
	// (applyFirstPartyTelemetryToStackSpec prepends telemetry-collection and
	// omits agentBudget; the node sorts capabilities.enable, fills the exact
	// single-node agentBudget, and materializes access.*.ownerRemoteOptIn: false).
	t.Setenv("KOMBIFY_EDITION", "saas")
	t.Setenv("HOMELAB_STACKKIT_OTLP_ENDPOINT", "https://otlp.kombify.internal")
	unboundBaseDoc := func(withNodeDefaults bool, addresses []any, mutate func(map[string]any)) []byte {
		hub := map[string]any{"serviceRef": "base", "exposure": "public", "host": "base.home.example"}
		if len(addresses) > 0 {
			hub["addresses"] = addresses
		}
		adminPolicy := map[string]any{"exposure": "local-only", "authentication": "human+device", "privilege": "admin"}
		if withNodeDefaults {
			adminPolicy["ownerRemoteOptIn"] = false
		}
		doc := map[string]any{
			"apiVersion":   "stackkits.kombify.io/v2alpha2",
			"kind":         "StackSpec",
			"metadata":     map[string]any{"name": "home-1"},
			"kit":          map[string]any{"slug": "basement-kit"},
			"network":      map[string]any{"domain": map[string]any{"base": "home.example"}},
			"capabilities": map[string]any{"enable": []any{"internal-pki"}},
			"access":       map[string]any{"admin": adminPolicy},
			"workloads":    map[string]any{"vaultwarden": map[string]any{"enabled": true}},
			"nodes":        []any{map[string]any{"id": "n1"}},
			"routes": map[string]any{
				"cloud-hub-public":      hub,
				"cloud-pocketid-public": map[string]any{"serviceRef": "id", "exposure": "public", "host": "id.home.example"},
			},
		}
		applyFirstPartyTelemetryToStackSpec(doc)
		if withNodeDefaults {
			// Simulate CUE normalization: sorted capabilities.enable, empty disable,
			// exact single-node agentBudget, and node-pinned signInOwnerKey.
			caps := doc["capabilities"].(map[string]any)
			caps["enable"] = []any{"internal-pki", "telemetry-collection"}
			caps["disable"] = []any{}
			obs := doc["observability"].(map[string]any)
			obs["agentBudget"] = map[string]any{"cpuMilli": 200, "memoryMiB": 256, "ephemeralMiB": 512}
			doc["identity"] = map[string]any{"signInOwnerKey": ownerKey}
		}
		if mutate != nil {
			mutate(doc)
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	unboundCand := unboundBaseDoc(false, []any{
		map[string]any{"host": "base.home.example", "primary": true},
		map[string]any{"host": "second.example", "primary": false},
		map[string]any{"host": "base.second.example", "primary": false},
	}, nil)
	runBasementCase := func(t *testing.T, nodeDoc []byte) ([]*agentpb.StackKitCommand, string, error) {
		t.Helper()
		var sent []*agentpb.StackKitCommand
		sender := testStackKitCommandSender(func(_ context.Context, _ string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
			sent = append(sent, command)
			switch command.Operation {
			case agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN:
				return &agentpb.StackKitResult{Success: true, CommandResultJson: planReceipt(hash1, planHash, nodeDoc)}, nil
			case agentpb.StackKitOperation_STACKKIT_OPERATION_INIT:
				if command.ExpectedSpecHash != hash1 {
					return &agentpb.StackKitResult{Success: false, ExitCode: 1, Stderr: "ErrCASRequired: current spec hash: " + hash1}, nil
				}
				return &agentpb.StackKitResult{Success: true, WorkspaceRevision: hash2, CommandResultJson: []byte(`{"status":"success"}`)}, nil
			default:
				return &agentpb.StackKitResult{Success: true, CommandResultJson: typedStackKitFakeSuccessResult(command)}, nil
			}
		})
		req := StackKitLifecycleRequest{
			StackID: "s1", TenantID: "t1", OwnerID: "auth0|owner", AgentID: "agent-1",
			WorkingDirectory: "/var/lib/stackkit/home", SpecPath: "stack-spec.v2.json",
			StackKit: "basement-kit", StackName: "home-1", Domain: "home.example",
			OwnerApproved: true, CandidateSpecJSON: unboundCand,
			AdvancedTrustBundle:      []byte(testAdvancedTrustBundle),
			inspectCurrentIntent:     true,
			routingAdditionalDomains: true,
		}
		gotPlan, err := runTypedStackKitPreApplySequence(t.Context(), StackKitLifecycleConfig{}, sender, "job-1", req, stackkitrelease.Release{}, nil)
		return sent, gotPlan, err
	}
	sent6, gotPlan6, err := runBasementCase(t, unboundBaseDoc(true, nil, nil))
	if err != nil || gotPlan6 != planHash || len(sent6) < 2 || sent6[1].ExpectedSpecHash != hash1 {
		t.Fatalf("unbound custom-domain home with real hosted telemetry was falsely refused: plan=%q err=%v", gotPlan6, err)
	}

	// 7. Deny-by-default: foreign edits anywhere in the node spec (storage,
	// system, policy, nodes, tampered agentBudget, extra capability, access
	// opt-in, workload fields, identity overrides) are all refused before INIT.
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"storage.external", func(d map[string]any) {
			d["storage"] = map[string]any{"external": map[string]any{"mountPoint": "/mnt/big"}}
		}},
		{"system.timezone", func(d map[string]any) { d["system"] = map[string]any{"timezone": "Europe/Berlin"} }},
		{"driftPolicy.enabled", func(d map[string]any) { d["driftPolicy"] = map[string]any{"enabled": true} }},
		{"nodes[].labels", func(d map[string]any) {
			d["nodes"].([]any)[0].(map[string]any)["labels"] = map[string]any{"rack": "a1"}
		}},
		{"metadata.fleetRef", func(d map[string]any) { d["metadata"].(map[string]any)["fleetRef"] = "fleet-1" }},
		{"tampered agentBudget", func(d map[string]any) {
			d["observability"].(map[string]any)["agentBudget"] = map[string]any{"cpuMilli": 999, "memoryMiB": 256, "ephemeralMiB": 512}
		}},
		{"extra capability private-remote-access", func(d map[string]any) {
			d["capabilities"].(map[string]any)["enable"] = []any{"internal-pki", "private-remote-access", "telemetry-collection"}
		}},
		{"access ownerRemoteOptIn=true", func(d map[string]any) {
			d["access"].(map[string]any)["admin"].(map[string]any)["ownerRemoteOptIn"] = true
		}},
		{"workload extra field", func(d map[string]any) {
			d["workloads"].(map[string]any)["vaultwarden"].(map[string]any)["image"] = "custom/vault:latest"
		}},
		{"identity signInDomainOverride", func(d map[string]any) {
			d["identity"].(map[string]any)["signInDomainOverride"] = "id.other.example"
		}},
	} {
		sentForeign, _, err := runBasementCase(t, unboundBaseDoc(true, nil, tc.mutate))
		if err == nil {
			t.Fatalf("foreign edit (%s) was overwritten instead of refused", tc.name)
		}
		for _, cmd := range sentForeign {
			if cmd.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_INIT {
				t.Fatalf("INIT was dispatched despite foreign edit (%s)", tc.name)
			}
		}
	}
}
