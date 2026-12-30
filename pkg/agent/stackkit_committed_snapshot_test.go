package agent

import (
	"slices"
	"testing"
)

func TestStackKitChildEnvironmentStripsAllServiceAuthVars(t *testing.T) {
	input := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/tmp/home",
		"SERVICE_AUTH_SECRET=hs256-secret",
		"SERVICE_AUTH_SECRET_NEXT=hs256-next",
		"SERVICE_AUTH_ED25519_PRIVATE_KEY=homelab-1=seed",
		"SERVICE_AUTH_ED25519_PRIVATE_KEY_STAGED=homelab-2=seed",
		"SERVICE_AUTH_ED25519_PUBLIC_KEYS=cloud:c-1=pub",
		"SERVICE_AUTH_REQUIRE_ED25519=true",
		"service_auth_ed25519_private_key=lowercase-seed",
		"HOMELAB_ENCRYPTION_KEY=enc",
		"HOMELAB_GUARD_EXECUTOR=1",
		"homelab_guard_executor=1",
		"KOMBIFY_TOKEN=tok",
		"STACKKIT_ADMIN_TOKEN=adm",
	}
	got := stackKitChildEnvironment(input)
	want := []string{"PATH=/usr/bin:/bin", "HOME=/tmp/home"}
	if !slices.Equal(got, want) {
		t.Fatalf("stackKitChildEnvironment = %v, want %v", got, want)
	}
}
