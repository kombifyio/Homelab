package stacks

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/kombifywallet/walletfake"
	"github.com/kombifyio/homelab/pkg/specv2"
)

const walletTestOwner = "auth0|user-1"

func walletProfile(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	value, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// kombifyJoinFixture is a connect-remote join against an existing stack, on a
// deployment that reads the kombify Wallet.
func kombifyJoinFixture(t *testing.T) (*controlplane.MemoryStore, wizardRunHandlers, *walletfake.Fake) {
	t.Helper()
	store := controlplane.NewMemoryStore()
	h := newWizardRunTestHandlers(store, &wizardRunFakeValidator{})
	fake := walletfake.New(t)
	client := fake.Client()
	h.cfg.KombifyWallet, h.crud.kombifyWallet = client, client
	wizardRunSeedV2Stack(t, store, "stack-v2", walletTestOwner, map[string]any{
		stackConfigKeySpecV2: wizardRunTestSeed(specv2.KitSlugBasement),
	})
	return store, h, fake
}

func joinRemoteRun(t *testing.T, h wizardRunHandlers, key string, remote *wizardRunRemoteParams) (int, map[string]any) {
	t.Helper()
	intent := wizardRunJoinIntent("stack-v2")
	intent.Server.Transport = specv2.TransportConnectRemote
	event, recorder := wizardRunTestEvent(t, wizardRunRequest{Intent: intent, Remote: remote}, key)
	if err := h.createWizardRun(event); err != nil {
		t.Fatalf("createWizardRun: %v", err)
	}
	if recorder.Code >= http.StatusBadRequest {
		_, details := decodeWizardRunError(t, recorder)
		return recorder.Code, details
	}
	return recorder.Code, decodeWizardRunSuccess(t, recorder)
}

// A deployment that reads the kombify Wallet takes the SSH credential from a
// Wallet item and nowhere else: a label or a password typed into the request is
// refused before anything is saved.
func TestWizardRunInKombifyModeRefusesLabelsAndPlaintextPasswords(t *testing.T) {
	store, h, fake := kombifyJoinFixture(t)
	validItem := fake.Grant(walletTestOwner, kombifywallet.ItemTypeNodeAccess, "Box", "account", walletProfile(t, map[string]any{"host": "node.example.test", "user": "u", "password": "p"}), "use")

	cases := map[string]struct {
		remote *wizardRunRemoteParams
		reason string
	}{
		"label only":           {&wizardRunRemoteParams{Host: "node.example.test", User: "u", AuthMethod: "ssh-key", SSHKeyLabel: "homelab-key"}, kombifywallet.ReasonItemRequired},
		"plaintext password":   {&wizardRunRemoteParams{Host: "node.example.test", User: "u", AuthMethod: "password", Password: "hunter2"}, kombifywallet.ReasonItemRequired},
		"item with a password": {&wizardRunRemoteParams{Host: "node.example.test", User: "u", AuthMethod: "password", Password: "hunter2", SSHWalletItemID: validItem}, kombifywallet.ReasonItemRequired},
		"item with a label":    {&wizardRunRemoteParams{Host: "node.example.test", User: "u", AuthMethod: "ssh-key", SSHKeyLabel: "homelab-key", SSHWalletItemID: validItem}, kombifywallet.ReasonItemRequired},
		"not a Wallet item id": {&wizardRunRemoteParams{Host: "node.example.test", User: "u", AuthMethod: "ssh-key", SSHWalletItemID: "wallet-1234"}, kombifywallet.ReasonItemInvalid},
	}
	for name, tc := range cases {
		status, details := joinRemoteRun(t, h, "refuse-"+name, tc.remote)
		if status != http.StatusBadRequest || details["reason_code"] != tc.reason {
			t.Fatalf("%s: status=%d details=%v, want 400 %s", name, status, details, tc.reason)
		}
	}
	stack, err := store.GetStack(context.Background(), "tenant-1", "stack-v2")
	if err != nil {
		t.Fatal(err)
	}
	if _, bound := stack.Config["server_remote_host"]; bound {
		t.Fatalf("a refused request persisted a connection: %v", stack.Config)
	}
	if items, _ := store.ListWalletItems(context.Background(), "tenant-1", ""); len(items) != 0 {
		t.Fatalf("a refused request wrote to the legacy wallet: %d items", len(items))
	}
	if requests := fake.Requests(); len(requests) != 0 {
		t.Fatalf("a refused request reached the Wallet: %d calls", len(requests))
	}
}

// A node access item is saved for one host. A stack whose persisted target is
// another host never receives its credential.
func TestStackConnectionNeverSendsAWalletItemToAHostItWasNotSavedFor(t *testing.T) {
	_, h, fake := kombifyJoinFixture(t)
	itemID := fake.Grant(walletTestOwner, kombifywallet.ItemTypeNodeAccess, "Box", "account",
		walletProfile(t, map[string]any{"host": "node.example.test", "user": "u", "password": "WALLET-PASSWORD"}), "use")
	stack := &controlplane.Stack{ID: "stack-v2", Config: map[string]any{
		"server_remote_host": "attacker.example.test", "server_remote_user": "u", "server_remote_auth_method": "password",
		stackConfigKeyRemoteCredentialItemID: itemID,
	}}

	creds, err := h.credentialsFromStackConfig(context.Background(), "tenant-1", walletTestOwner, stack)
	denial, ok := kombifywallet.AsDenial(err)
	if !ok || denial.Reason != kombifywallet.ReasonHostMismatch {
		t.Fatalf("err = %v, want a host mismatch", err)
	}
	if creds.Password != "" {
		t.Fatalf("the password was handed to the wrong host: %+v", creds)
	}
}
