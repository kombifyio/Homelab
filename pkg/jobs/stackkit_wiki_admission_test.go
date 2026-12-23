package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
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
