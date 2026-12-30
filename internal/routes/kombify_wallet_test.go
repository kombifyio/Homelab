package routes

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/kombifywallet/walletfake"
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
