package kombifywallet_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/kombifywallet/walletfake"
)

const owner = "auth0|synthetic-owner"

func nodeProfile(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	value, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func denialOf(t *testing.T, err error) *kombifywallet.Denial {
	t.Helper()
	denial, ok := kombifywallet.AsDenial(err)
	if !ok {
		t.Fatalf("expected a Wallet denial, got %v", err)
	}
	return denial
}

// A kombify source must fail the boot, never run on a legacy fallback.
func TestBootFailsClosedWhenTheKombifyWalletIsNotFullyConfigured(t *testing.T) {
	fake := walletfake.New(t)
	complete := fake.Env()
	boot := func(mode config.DeploymentMode, mutate func(map[string]string)) error {
		env := map[string]string{}
		for name, value := range complete {
			env[name] = value
		}
		mutate(env)
		client, _, err := kombifywallet.Boot(mode, func(name string) string { return env[name] })
		if err == nil && client == nil {
			t.Fatal("a kombify source booted without a client")
		}
		return err
	}
	cases := map[string]struct {
		mode   config.DeploymentMode
		mutate func(map[string]string)
		names  string
	}{
		"self-hosted":       {config.ModeSelfHosted, func(map[string]string) {}, kombifywallet.EnvSource},
		"no recipient key":  {config.ModeSaaS, func(env map[string]string) { delete(env, kombifywallet.EnvRecipientKey) }, kombifywallet.EnvRecipientKey},
		"no generation":     {config.ModeSaaS, func(env map[string]string) { delete(env, kombifywallet.EnvRecipientGeneration) }, kombifywallet.EnvRecipientGeneration},
		"no service secret": {config.ModeSaaS, func(env map[string]string) { delete(env, kombifywallet.EnvServiceSecret) }, kombifywallet.EnvServiceSecret},
		"shared secret": {config.ModeSaaS, func(env map[string]string) {
			env["SERVICE_AUTH_SECRET"] = env[kombifywallet.EnvServiceSecret]
		}, "SERVICE_AUTH_SECRET"},
		"shared next secret": {config.ModeSaaS, func(env map[string]string) {
			env["SERVICE_AUTH_SECRET_NEXT"] = env[kombifywallet.EnvServiceSecret]
		}, "SERVICE_AUTH_SECRET_NEXT"},
		"unknown source": {config.ModeSaaS, func(env map[string]string) { env[kombifywallet.EnvSource] = "wallet" }, kombifywallet.EnvSource},
	}
	for name, tc := range cases {
		err := boot(tc.mode, tc.mutate)
		if err == nil {
			t.Fatalf("%s: boot succeeded", name)
		}
		if !strings.Contains(err.Error(), tc.names) {
			t.Fatalf("%s: error %q does not name %s", name, err, tc.names)
		}
		for _, secret := range []string{walletfake.ServiceSecret, complete[kombifywallet.EnvRecipientKey]} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("%s: error leaks configuration", name)
			}
		}
	}
	if err := boot(config.ModeSaaS, func(map[string]string) {}); err != nil {
		t.Fatalf("complete configuration: %v", err)
	}
	client, source, err := kombifywallet.Boot(config.ModeSelfHosted, func(string) string { return "" })
	if err != nil || client != nil || source != kombifywallet.SourceLegacy {
		t.Fatalf("an unset source must stay legacy, got source=%q client=%v err=%v", source, client, err)
	}
}

// A node access item is bound to its node: its credential must not be sent to
// a host the owner never saved it for.
func TestNodeAccessProfileBoundToAnotherHostIsRefused(t *testing.T) {
	fake := walletfake.New(t)
	client := fake.Client()
	id := fake.Grant(owner, kombifywallet.ItemTypeNodeAccess, "Prod box", "account", nodeProfile(t, map[string]any{"host": "Prod.example.test", "user": "root", "password": "p"}), "use")

	access, err := client.NodeAccess(context.Background(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	defer access.Wipe()
	if err := access.RequireHost("prod.example.test"); err != nil {
		t.Fatalf("the bound host was refused: %v", err)
	}
	denial := denialOf(t, access.RequireHost("attacker.example.test"))
	if denial.Reason != kombifywallet.ReasonHostMismatch {
		t.Fatalf("reason = %s", denial.Reason)
	}
}

func TestAWalletOutageIsARetryableDenialNotAFallback(t *testing.T) {
	fake := walletfake.New(t)
	client := fake.Client()
	id := fake.Grant(owner, kombifywallet.ItemTypeNodeAccess, "Box", "account", nodeProfile(t, map[string]any{"host": "h", "user": "u", "password": "p"}), "use")
	fake.Outage(true)

	_, err := client.NodeAccess(context.Background(), owner, id)
	denial := denialOf(t, err)
	if denial.Status != http.StatusServiceUnavailable || denial.Reason != kombifywallet.ReasonUnavailable || !denial.Retryable {
		t.Fatalf("denial = %+v", denial)
	}
	var again *kombifywallet.Denial
	if !errors.As(err, &again) {
		t.Fatal("the denial must unwrap with errors.As")
	}
}
