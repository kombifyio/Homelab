package routes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/kombifywallet/walletfake"
	"github.com/kombifyio/homelab/pkg/specv2"
)

func nodeAccessProfile(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	value, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func errorDetails(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var envelope struct {
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, body)
	}
	return envelope.Error.Details
}

func kombifyWizardHandler(fake *walletfake.Fake, tester *fakeWizardRemoteSSHTester) wizardRouteHandlers {
	return wizardRouteHandlers{cfg: WizardRouteConfig{
		RemoteSSHTester: tester, KombifyWallet: fake.Client(),
	}}
}

// The connection test reads the key from the Wallet item the user picked and
// connects with it.
func TestWizardRemoteSSHTestInKombifyModeConnectsWithTheWalletItem(t *testing.T) {
	fake := walletfake.New(t)
	tester := &fakeWizardRemoteSSHTester{}
	itemID := fake.Grant("owner-1", kombifywallet.ItemTypeNodeAccess, "Box", "account",
		nodeAccessProfile(t, map[string]any{"host": "server.example.test", "user": "ubuntu", "privateKey": "WALLET-PRIVATE-KEY"}), "use")

	event, recorder := wizardRemoteSSHTestEvent(`{"host":"server.example.test","user":"ubuntu","auth_method":"ssh-key","ssh_wallet_item_id":"` + itemID + `"}`)
	if err := kombifyWizardHandler(fake, tester).testRemoteSSH(event); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"success":true`) {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if tester.lastKey != "WALLET-PRIVATE-KEY" || tester.lastHost != "server.example.test" {
		t.Fatalf("the probe did not use the delivered profile: host=%q key=%q", tester.lastHost, tester.lastKey)
	}
	if strings.Contains(recorder.Body.String(), "WALLET-PRIVATE-KEY") {
		t.Fatal("the response carries the key")
	}
}

// A typed secret or label is refused, and a Wallet item is used only for the
// host it was saved for, so a request cannot aim the item's credential at a
// server the owner never named in it.
func TestWizardRemoteSSHTestInKombifyModeRefusesTypedSecretsAndAForeignHost(t *testing.T) {
	fake := walletfake.New(t)
	tester := &fakeWizardRemoteSSHTester{}
	handler := kombifyWizardHandler(fake, tester)
	itemID := fake.Grant("owner-1", kombifywallet.ItemTypeNodeAccess, "Box", "account",
		nodeAccessProfile(t, map[string]any{"host": "server.example.test", "user": "ubuntu", "password": "WALLET-PASSWORD"}), "use")

	cases := map[string]struct {
		body   string
		status int
		reason string
	}{
		"typed password":  {`{"host":"server.example.test","user":"u","auth_method":"password","password":"typed"}`, http.StatusBadRequest, kombifywallet.ReasonItemRequired},
		"typed key":       {`{"host":"server.example.test","user":"u","auth_method":"ssh-key","private_key":"typed"}`, http.StatusBadRequest, kombifywallet.ReasonItemRequired},
		"label":           {`{"host":"server.example.test","user":"u","auth_method":"ssh-key","ssh_key_label":"main-key"}`, http.StatusBadRequest, kombifywallet.ReasonItemRequired},
		"typed beside id": {`{"host":"server.example.test","user":"u","auth_method":"password","password":"typed","ssh_wallet_item_id":"` + itemID + `"}`, http.StatusBadRequest, kombifywallet.ReasonItemRequired},
		"foreign host":    {`{"host":"attacker.example.test","user":"u","auth_method":"password","ssh_wallet_item_id":"` + itemID + `"}`, http.StatusConflict, kombifywallet.ReasonHostMismatch},
		"wrong method":    {`{"host":"server.example.test","user":"u","auth_method":"ssh-key","ssh_wallet_item_id":"` + itemID + `"}`, http.StatusUnprocessableEntity, kombifywallet.ReasonCredentialMismatch},
	}
	for name, tc := range cases {
		event, recorder := wizardRemoteSSHTestEvent(tc.body)
		if err := handler.testRemoteSSH(event); err != nil {
			t.Fatal(err)
		}
		if recorder.Code != tc.status || errorDetails(t, recorder.Body.Bytes())["reason_code"] != tc.reason {
			t.Fatalf("%s: status=%d body=%s, want %d %s", name, recorder.Code, recorder.Body.String(), tc.status, tc.reason)
		}
	}
	if tester.lastHost != "" || tester.lastPassword != "" || tester.lastKey != "" {
		t.Fatalf("a refused request still probed a host: %+v", tester)
	}
}

type fixedRemoteTargetStacks []controlplane.Stack

func (s fixedRemoteTargetStacks) GetStack(_ context.Context, tenantID, stackID string) (*controlplane.Stack, error) {
	for _, stack := range s {
		if stack.ID == stackID && stack.TenantID == tenantID {
			return &stack, nil
		}
	}
	return nil, controlplane.ErrNotFound
}

func (s fixedRemoteTargetStacks) ListStacksByTenant(context.Context, string) ([]controlplane.Stack, error) {
	return s, nil
}

// An agent's connection test reaches only the connect-remote target the person
// entered themselves (platform-x21l30): a target an agent stored, a planned
// Node or no stack at all is refused before the Wallet item is read, and a
// different host, port or login is refused even when the person entered one.
func TestWizardRemoteSSHTestBindsAnAgentCallToThePersonEnteredTarget(t *testing.T) {
	fake := walletfake.New(t)
	itemID := fake.Grant("owner-1", kombifywallet.ItemTypeNodeAccess, "Box", "account",
		nodeAccessProfile(t, map[string]any{"host": "server.example.test", "user": "ubuntu", "privateKey": "AGENT-BINDING-TEST-KEY"}), "use")
	stored := map[string]any{"server_remote_host": "server.example.test", "server_remote_user": "ubuntu"}
	entered := map[string]any{"server_remote_host": "server.example.test", "server_remote_user": "ubuntu",
		preenrollment.StackConfigKey: "server.example.test|22|ubuntu"}
	agentStored := controlplane.Stack{ID: "stk-agent", OwnerSubjectID: "owner-1", Config: stored}
	personEntered := controlplane.Stack{ID: "stk-person", OwnerSubjectID: "owner-1", Config: entered}
	foreignOwner := controlplane.Stack{ID: "stk-other", OwnerSubjectID: "owner-2", Config: entered}
	body := func(host string, port int) string {
		return `{"host":"` + host + `","port":` + strconv.Itoa(port) + `,"user":"ubuntu","auth_method":"ssh-key","ssh_wallet_item_id":"` + itemID + `"}`
	}

	cases := map[string]struct {
		stacks fixedRemoteTargetStacks
		body   string
		agent  bool
		status int
	}{
		"agent, no stack":               {nil, body("server.example.test", 22), true, http.StatusForbidden},
		"agent, target an agent stored": {fixedRemoteTargetStacks{agentStored}, body("server.example.test", 22), true, http.StatusForbidden},
		"agent, another owner's target": {fixedRemoteTargetStacks{foreignOwner}, body("server.example.test", 22), true, http.StatusForbidden},
		"agent, mismatched host":        {fixedRemoteTargetStacks{personEntered}, body("attacker.example.test", 22), true, http.StatusForbidden},
		"agent, mismatched port":        {fixedRemoteTargetStacks{personEntered}, body("server.example.test", 2222), true, http.StatusForbidden},
		"agent, person-entered target":  {fixedRemoteTargetStacks{personEntered}, body("server.example.test", 22), true, http.StatusOK},
		"person, no stack":              {nil, body("server.example.test", 22), false, http.StatusOK},
	}
	for name, tc := range cases {
		tester := &fakeWizardRemoteSSHTester{}
		handler := wizardRouteHandlers{cfg: WizardRouteConfig{RemoteSSHTester: tester, KombifyWallet: fake.Client(), Stacks: tc.stacks}}
		event, recorder := wizardRemoteSSHTestEvent(tc.body)
		if tc.agent {
			event.Request = event.Request.WithContext(preenrollment.MarkAgentCall(event.Request.Context()))
		}
		if err := handler.testRemoteSSH(event); err != nil {
			t.Fatal(err)
		}
		if recorder.Code != tc.status {
			t.Fatalf("%s: status=%d body=%s, want %d", name, recorder.Code, recorder.Body.String(), tc.status)
		}
		if tc.status == http.StatusForbidden {
			if errorDetails(t, recorder.Body.Bytes())["reason_code"] != preenrollment.ReasonUnauthorisedTarget {
				t.Fatalf("%s: body=%s", name, recorder.Body.String())
			}
			if tester.lastHost != "" || tester.lastKey != "" {
				t.Fatalf("%s: a refused agent call still connected: %+v", name, tester)
			}
		} else if tester.lastHost != "server.example.test" {
			t.Fatalf("%s: the admitted call did not connect: %+v", name, tester)
		}
	}
}

// Authorizing a server key from a Wallet item installs the item's public key,
// derived from the private key it holds, without any legacy wallet store, and
// never echoes the private key.
func TestServerSSHKeyAuthorizationInKombifyModeInstallsThePublicKeyOfTheWalletItem(t *testing.T) {
	store := controlplane.NewMemoryStore()
	now := time.Date(2026, 8, 24, 13, 0, 0, 0, time.UTC)
	if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
		ID: "server-1", TenantID: "tenant-1", StackID: "stack-1", OwnerSubjectID: "owner-1",
		LeaseID: "lease-1", ConnectionState: "connected", HealthState: "healthy",
	}); err != nil {
		t.Fatal(err)
	}
	userPublic, userPrivate, _ := ed25519.GenerateKey(rand.Reader)
	userKey, _ := ssh.NewPublicKey(userPublic)
	publicLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(userKey)))
	block, err := ssh.MarshalPrivateKey(userPrivate, "")
	if err != nil {
		t.Fatal(err)
	}
	privatePEM := string(pem.EncodeToMemory(block))

	fake := walletfake.New(t)
	itemID := fake.Grant("owner-1", kombifywallet.ItemTypeNodeAccess, "Laptop key", "account",
		nodeAccessProfile(t, map[string]any{"host": "laptop", "user": "me", "privateKey": privatePEM}), "use")
	hostPublic, _, _ := ed25519.GenerateKey(rand.Reader)
	hostKey, _ := ssh.NewPublicKey(hostPublic)
	installed := ""
	t.Setenv("HOMELAB_REAUTH_SECRET", "reauth-test-secret")
	h := serverTerminalHandlers{
		servers: store, kombify: fake.Client(), now: func() time.Time { return now },
		targets: jobs.NewStaticManagedRuntimeTargetResolver(jobs.ManagedRuntimeTarget{
			Host: "203.0.113.10", SSHUser: "kombify", SSHPort: 22,
			SSHPrivateKey: "managed-secret", SSHHostKey: string(ssh.MarshalAuthorizedKey(hostKey)),
		}),
		installKey: func(_ context.Context, _ *jobs.ManagedRuntimeTarget, _ string, publicKey string) error {
			installed = publicKey
			return nil
		},
	}
	timestamp := strconv.FormatInt(now.Unix(), 10)
	signature := hex.EncodeToString(signWalletAssertion(terminalReauthPurpose, "owner-1", "server-1", timestamp, "reauth-test-secret"))
	event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/servers/server-1/access/authorized-key", "owner-1", "tenant-1", map[string]any{
		"wallet_item_id": itemID, "confirm": true, "reauth_timestamp": timestamp, "reauth_signature": signature,
	})
	event.Request.SetPathValue("serverId", "server-1")
	if err := h.authorizeUserKey(event); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK || installed != publicLine {
		t.Fatalf("status=%d installed=%q want=%q body=%s", recorder.Code, installed, publicLine, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "PRIVATE KEY") {
		t.Fatalf("the response carries the private key: %s", recorder.Body.String())
	}

	// An item the owner never shared with Homelab is a structured denial.
	unshared := fake.Grant("owner-1", kombifywallet.ItemTypeNodeAccess, "Other", "account", nodeAccessProfile(t, map[string]any{"privateKey": privatePEM}), "read")
	denied, deniedRecorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/servers/server-1/access/authorized-key", "owner-1", "tenant-1", map[string]any{
		"wallet_item_id": unshared, "confirm": true, "reauth_timestamp": timestamp, "reauth_signature": signature,
	})
	denied.Request.SetPathValue("serverId", "server-1")
	installed = ""
	if err := h.authorizeUserKey(denied); err != nil {
		t.Fatal(err)
	}
	details := errorDetails(t, deniedRecorder.Body.Bytes())
	if deniedRecorder.Code != http.StatusForbidden || details["reason_code"] != kombifywallet.ReasonRightMissing || details["required_right"] != "use" || installed != "" {
		t.Fatalf("unshared item: status=%d details=%v installed=%q", deniedRecorder.Code, details, installed)
	}
}

// The system accounts are PocketBase operator accounts, not Wallet owners.
func TestSystemAccountResetIsRefusedWhereCredentialsLiveInTheKombifyWallet(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/system-accounts/admin/reset", strings.NewReader(`{"confirm":"admin"}`))
	req.SetPathValue("role", "admin")
	req = req.WithContext(identity.NewContext(context.Background(), &identity.Identity{UserID: "auth0|user-1"}))
	recorder := httptest.NewRecorder()
	event := &httpx.Event{Request: req, Response: recorder}

	if err := refuseSystemAccountReset(event); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusConflict || errorDetails(t, recorder.Body.Bytes())["reason_code"] != kombifywallet.ReasonSelfHostedOnly {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

type previewRelease struct{}

func (previewRelease) Seed(slug string) (map[string]any, error) {
	if !specv2.IsKnownKitSlug(slug) {
		return nil, fmt.Errorf("unknown kit %q", slug)
	}
	return map[string]any{
		"apiVersion": specv2.NativeSpecAPIVersion, "kind": "StackSpec",
		"kit": map[string]any{"slug": slug}, "metadata": map[string]any{"name": "home"},
		"network": map[string]any{"domain": map[string]any{"base": "lab.home"}},
		"routes":  map[string]any{"app": map[string]any{"exposure": "public", "serviceRef": "app"}},
		"sites":   []any{map[string]any{"id": "home", "kind": "home"}},
		"nodes":   []any{map[string]any{"id": "main", "siteRef": "home", "roles": []any{"controller", "worker"}}},
	}, nil
}

func (previewRelease) AuthorGoals(_ context.Context, _, _, _, _ string, selection specv2.GoalSelection) (specv2.GoalAuthoring, error) {
	workloads := map[string]any{}
	for _, goal := range selection.Goals {
		if goal == "media" {
			workloads[goal] = map[string]any{"alternative": "jellyfin"}
		}
	}
	return specv2.GoalAuthoring{Workloads: workloads}, nil
}

func (previewRelease) ValidateSpec(_ context.Context, spec map[string]any) error {
	return specv2.RequireCanonicalV2(spec)
}

func TestWizardPreviewDeploymentIsolation(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })
	release := previewRelease{}
	stored, _ := release.Seed(specv2.KitSlugCloud)
	stored["workloads"] = map[string]any{"smart-home": map[string]any{"alternative": "home-assistant"}, "wiki": map[string]any{"enabled": true}}
	otherKit, _ := release.Seed(specv2.KitSlugBasement)
	claimedWiki, _ := release.Seed(specv2.KitSlugBasement)
	claimedWiki["workloads"] = stored["workloads"]
	owned := controlplane.Stack{ID: "owned", TenantID: "tenant", OwnerSubjectID: "owner", Config: map[string]any{"stack_spec_v2": stored}}
	legacy := controlplane.Stack{ID: "legacy", TenantID: "tenant", OwnerSubjectID: "owner", Config: map[string]any{"stackkit_catalog_ref": "basement-kit"}}
	cloud := controlplane.Stack{ID: "cloud", TenantID: "tenant", OwnerSubjectID: "owner", Config: map[string]any{
		"user_config": map[string]any{"stackkit": "cloud", "domain": "owned.example.org"},
	}}
	unknown := controlplane.Stack{ID: "unknown", TenantID: "tenant", OwnerSubjectID: "owner"}
	router := httpx.NewRouter()
	RegisterWizardRoutes(router, WizardRouteConfig{
		Stacks: fixedRemoteTargetStacks{owned, legacy, cloud, unknown},
		Seeds:  release, Projector: specv2.NewReleaseProjector(release), Validator: release,
	})
	mux := router.BuildMux()
	for _, tc := range []struct {
		name, mode, id, tenant, owner string
		base                          map[string]any
		status                        int
		kit                           string
	}{
		{"canonical", "extend", "owned", "tenant", "owner", nil, 200, "cloud-kit"},
		{"legacy cloud", "extend", "cloud", "tenant", "owner", nil, 200, "cloud-kit"},
		{"legacy", "extend", "legacy", "tenant", "owner", nil, 200, "basement-kit"},
		{"other tenant", "extend", "owned", "elsewhere", "owner", nil, 404, ""},
		{"other owner with base", "extend", "owned", "tenant", "other", stored, 404, ""},
		{"not found", "extend", "missing", "tenant", "owner", nil, 404, ""},
		{"no id", "extend", "", "tenant", "owner", stored, 404, ""},
		{"no tenant", "extend", "owned", "", "owner", nil, 403, ""},
		{"no deployed kit", "extend", "unknown", "tenant", "owner", nil, 409, ""},
		{"unadmitted wiki in base", "extend", "legacy", "tenant", "owner", claimedWiki, 403, ""},
		{"wrong kit in base", "extend", "owned", "tenant", "owner", otherKit, 400, ""},
		{"legacy with base", "extend", "legacy", "tenant", "owner", otherKit, 200, "basement-kit"},
		{"supplied base", "extend", "owned", "tenant", "owner", stored, 200, "cloud-kit"},
		{"found", "found", "", "tenant", "owner", nil, 200, "basement-kit"},
		{"join", "join", "owned", "tenant", "owner", stored, 200, "cloud-kit"},
		{"join needs base", "join", "owned", "tenant", "owner", nil, 400, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assignment := specv2.KitAssignment{Mode: tc.mode, KitDeploymentID: tc.id}
			if tc.mode == "found" {
				assignment.KitSlug = tc.kit
			}
			goals := []string{"media"}
			checkExisting := tc.id == "owned" && tc.status == http.StatusOK
			if checkExisting || tc.name == "unadmitted wiki in base" {
				goals = append(goals, "smart-home", "wiki")
			}
			body, err := json.Marshal(wizardPreviewRequest{Intent: specv2.WizardIntent{
				Schema: specv2.WizardIntentSchema, RunKind: specv2.RunKindExpansion, Name: "home", KitAssignment: assignment, Goals: goals,
				Access: specv2.AccessIntent{Mode: specv2.AccessModeLocal},
			}, BaseSpec: tc.base})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/wizard/preview", strings.NewReader(string(body)))
			req = req.WithContext(identity.NewContext(req.Context(), &identity.Identity{OrgID: tc.tenant, UserID: tc.owner}))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("preview = %d %s, want %d", rec.Code, rec.Body.String(), tc.status)
			}
			if tc.status != 200 {
				if strings.Contains(rec.Body.String(), "cloud-kit") || strings.Contains(rec.Body.String(), "basement-kit") {
					t.Fatal("kit leaked in refusal")
				}
				return
			}
			var response struct {
				Data struct {
					Valid     bool
					Kit       string `json:"kit_slug"`
					Spec      map[string]any
					SmartHome specv2.SmartHomeRecommendation `json:"smart_home_recommendation"`
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			data := response.Data
			workloads, _ := data.Spec["workloads"].(map[string]any)
			if tc.id == "cloud" && !strings.Contains(rec.Body.String(), "app.owned.example.org") {
				t.Fatalf("legacy address not restored: %s", rec.Body.String())
			}
			if checkExisting && data.SmartHome.ManagementScope != "observed" {
				t.Fatalf("existing Smart Home not recognized: %s", rec.Body.String())
			}
			if !data.Valid || data.Kit != tc.kit || previewKitSlug(data.Spec) != tc.kit || workloads["media"] == nil {
				t.Fatalf("unexpected preview: %s", rec.Body.String())
			}
		})
	}
	if stored["workloads"].(map[string]any)["media"] != nil {
		t.Fatal("preview mutated deployment")
	}
}
